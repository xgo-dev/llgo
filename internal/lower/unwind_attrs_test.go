package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestRecoverDeferFramePreservationAttrs(t *testing.T) {
	const src = `package recattrs

type Box struct{ N int }

func (b *Box) Cleanup() {
	_ = recover()
}

func (b *Box) Read() int {
	return b.N
}

type Outer struct{ *Box }

func directDeferTarget() {
	_ = recover()
}

func localNoRecover(p *int) {
	*p++
}

func WithDirectDefer() {
	defer directDeferTarget()
	panic("boom")
}

func WithIndirectDefer(fn func()) {
	defer fn()
	panic("boom")
}

func WithNonRecoverDefer(p *int) {
	defer localNoRecover(p)
	*p += 2
}

func MethodExprCaller(o Outer) {
	fn := Outer.Cleanup
	defer fn(o)
	panic("boom")
}

func PlainExprCaller(o Outer) int {
	fn := Outer.Read
	return fn(o)
}

func TailFact(n, acc int) int {
	if n <= 1 {
		return acc
	}
	return TailFact(n-1, n*acc)
}

func TailEven(n int) bool {
	if n == 0 {
		return true
	}
	return TailOdd(n - 1)
}

func TailOdd(n int) bool {
	if n == 0 {
		return false
	}
	return TailEven(n - 1)
}

//go:noinline
func NoInlineDeep(n int) int {
	if n == 0 {
		panic("deep")
	}
	return 1 + NoInlineDeep(n-1)
}

//go:noinline
func NoInlineTailCaller() {
	NoInlineDeep(0)
}
`
	_, cgu := buildLowerFromGoSrc(t, "example.com/recattrs", src, gc.ProfilePrecise)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	findFunc := func(sym string) *lir.Func {
		t.Helper()
		for _, f := range cgu.Funcs {
			if f.Spec.Sym == sym {
				return f
			}
		}
		t.Fatalf("missing LIR function %q", sym)
		return nil
	}

	for _, sym := range []string{
		"example.com/recattrs.directDeferTarget",
		"example.com/recattrs.WithDirectDefer",
		"example.com/recattrs.WithIndirectDefer",
		"example.com/recattrs.MethodExprCaller",
		"example.com/recattrs.NoInlineDeep",
		"example.com/recattrs.NoInlineTailCaller",
	} {
		fn := findFunc(sym)
		if !fn.Spec.HasAttr(lir.AttrNoInline) {
			t.Errorf("%s missing AttrNoInline", sym)
		}
		if !fn.Spec.HasAttr(lir.AttrNoTailCalls) {
			t.Errorf("%s missing AttrNoTailCalls", sym)
		}
	}

	// Pure tail-recursive and mutually-tail-recursive functions (and plain
	// non-recovering defers) must NOT receive AttrNoTailCalls or AttrNoInline.
	for _, sym := range []string{
		"example.com/recattrs.TailFact",
		"example.com/recattrs.TailEven",
		"example.com/recattrs.TailOdd",
		"example.com/recattrs.localNoRecover",
		"example.com/recattrs.WithNonRecoverDefer",
	} {
		fn := findFunc(sym)
		if fn.Spec.HasAttr(lir.AttrNoTailCalls) {
			t.Errorf("%s unexpectedly stamped with AttrNoTailCalls", sym)
		}
		if fn.Spec.HasAttr(lir.AttrNoInline) {
			t.Errorf("%s unexpectedly stamped with AttrNoInline", sym)
		}
	}

	directCaller := findFunc("example.com/recattrs.WithDirectDefer")
	foundDirectNoInline := false
	for bi := range directCaller.NumBlocks() {
		b := directCaller.Block(ssa.BlockID(bi))
		if b.Kind() != lir.BlockInvoke || b.NumControls() == 0 {
			continue
		}
		cv := directCaller.Value(b.Control(0))
		if cv.Op == lir.OpCall && cv.AuxSym == "example.com/recattrs.directDeferTarget" {
			if !cv.HasFlag(lir.FlagNoInline) {
				t.Fatalf("deferred invoke to %s missing FlagNoInline", cv.AuxSym)
			}
			foundDirectNoInline = true
		}
	}
	if !foundDirectNoInline {
		t.Fatal("did not find deferred invoke to example.com/recattrs.directDeferTarget")
	}

	indirectCaller := findFunc("example.com/recattrs.WithIndirectDefer")
	foundIndirectNoInline := false
	for bi := range indirectCaller.NumBlocks() {
		b := indirectCaller.Block(ssa.BlockID(bi))
		if b.Kind() != lir.BlockInvoke || b.NumControls() == 0 {
			continue
		}
		cv := indirectCaller.Value(b.Control(0))
		if cv.Op == lir.OpCallIndirect {
			if !cv.HasFlag(lir.FlagNoInline) {
				t.Fatal("deferred OpCallIndirect missing FlagNoInline")
			}
			foundIndirectNoInline = true
		}
	}
	if !foundIndirectNoInline {
		t.Fatal("did not find deferred OpCallIndirect in WithIndirectDefer")
	}

	foundCleanupExpr := false
	foundReadExpr := false
	for _, fn := range cgu.Funcs {
		if !strings.HasSuffix(fn.Spec.Sym, "$expr") {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpCall && strings.HasSuffix(v.AuxSym, ".Cleanup") {
					if !v.HasFlag(lir.FlagNoInline) {
						t.Fatalf("recover-reaching $expr wrapper %s call to %s missing FlagNoInline", fn.Spec.Sym, v.AuxSym)
					}
					foundCleanupExpr = true
				}
				if v.Op == lir.OpCall && strings.HasSuffix(v.AuxSym, ".Read") {
					if v.HasFlag(lir.FlagNoInline) {
						t.Fatalf("plain non-recover $expr wrapper %s call to %s unexpectedly marked FlagNoInline", fn.Spec.Sym, v.AuxSym)
					}
					foundReadExpr = true
				}
			}
		}
	}
	if !foundCleanupExpr || !foundReadExpr {
		t.Fatalf("expected both Cleanup and Read $expr wrappers, got cleanup=%v read=%v", foundCleanupExpr, foundReadExpr)
	}
}

func TestDeferLiveSlotsVolatileGatedByPanicOnFault(t *testing.T) {
	const src = `package recvol

func FaultCopy(dst, src []byte) (n int, err error) {
	defer func() {
		if r, ok := recover().(error); ok {
			err = r
		}
	}()
	for i := 0; i < len(dst) && i < len(src); i++ {
		dst[i] = src[i]
		n++
	}
	return
}

func PlainCopy(dst, src []byte) (n int) {
	for i := 0; i < len(dst) && i < len(src); i++ {
		dst[i] = src[i]
		n++
	}
	return
}

func PureLeaf(x int) int {
	return x + 1
}
`
	pkg, _ := buildLowerFromGoSrc(t, "example.com/recvol", src, gc.ProfilePrecise)
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Build two IPA snapshots: one without SetPanicOnFault, one with SetPanicOnFault reachable.
	sum := pkg.Summary()
	factsNoFault := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{
		EntryID:        pkg.PkgPath(),
		KeepAllSafeStd: []string{pkg.PkgPath()},
	})
	if factsNoFault.HasPanicOnFault() {
		t.Fatal("expected HasPanicOnFault() == false when runtime/debug.SetPanicOnFault is unreachable")
	}
	faultTrigger := &goir.RawSummary{
		PkgPath: "example.com/faultmain",
		Funcs: []goir.FuncSummary{{
			Sym:         "example.com/faultmain.main",
			DirectCalls: []string{"runtime/debug.SetPanicOnFault", "example.com/recvol.FaultCopy", "example.com/recvol.PlainCopy", "example.com/recvol.PureLeaf"},
		}},
		Reach: &goir.ReachSummary{Imports: []string{"runtime/debug", pkg.PkgPath()}},
	}
	factsWithFault := ipa.Analyze([]*goir.RawSummary{faultTrigger, sum}, ipa.PlanOptions{
		EntryID: "example.com/faultmain",
	})
	if !factsWithFault.HasPanicOnFault() {
		t.Fatal("expected HasPanicOnFault() == true when runtime/debug.SetPanicOnFault is reachable")
	}

	inspectFaultCopy := func(t *testing.T, facts *ipa.ProgramFacts, wantNamedVolatile bool) {
		t.Helper()
		cgu, err := lower.Run(pkg, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		var faultFn, plainFn, leafFn *lir.Func
		for _, f := range cgu.Funcs {
			switch f.Spec.Sym {
			case "example.com/recvol.FaultCopy":
				faultFn = f
			case "example.com/recvol.PlainCopy":
				plainFn = f
			case "example.com/recvol.PureLeaf":
				leafFn = f
			}
		}
		if faultFn == nil || plainFn == nil || leafFn == nil {
			t.Fatalf("missing functions: fault=%v plain=%v leaf=%v", faultFn != nil, plainFn != nil, leafFn != nil)
		}
		if wantNamedVolatile {
			if leafFn.Spec.HasAttr(lir.AttrNoUnwind) || !leafFn.Spec.HasAttr(lir.AttrUWTableAsync) {
				t.Fatalf("PureLeaf must omit AttrNoUnwind and set AttrUWTableAsync when HasPanicOnFault() == true, got attr=%v", leafFn.Spec.Attr)
			}
			if !faultFn.Spec.HasAttr(lir.AttrUWTableAsync) {
				t.Fatalf("FaultCopy (defer-bearing) must also set AttrUWTableAsync when HasPanicOnFault() == true, got attr=%v", faultFn.Spec.Attr)
			}
		} else if !leafFn.Spec.HasAttr(lir.AttrNoUnwind) || leafFn.Spec.HasAttr(lir.AttrUWTableAsync) {
			t.Fatalf("PureLeaf must retain AttrNoUnwind without AttrUWTableAsync when HasPanicOnFault() == false, got attr=%v", leafFn.Spec.Attr)
		}

		// Locate exact defer_mask slot and the named-return `n` slot (first
		// control loaded on the recovered return block after __llgo_eh_end_catch).
		deferMaskSlot := ssa.NoValue
		namedNSlot := ssa.NoValue
		shadowSlot := ssa.NoValue
		for bi := range faultFn.NumBlocks() {
			b := faultFn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := faultFn.Value(b.ValueID(vi))
				if v.Op == lir.OpStackAlloc && v.AuxSym == "defer_mask" {
					deferMaskSlot = v.ID
				} else if v.Op == lir.OpStackAlloc && v.AuxSym == "gc_shadow_frame" {
					shadowSlot = v.ID
				}
			}
			if b.Kind() == lir.BlockRet && b.NumControls() >= 1 {
				ret0 := faultFn.Value(b.Control(0))
				if ret0.Op == lir.OpLoad && ret0.NumArgs() > 0 && faultFn.Value(ret0.Arg(0).ID).Op == lir.OpStackAlloc {
					namedNSlot = ret0.Arg(0).ID
				}
			}
		}
		if deferMaskSlot == ssa.NoValue || namedNSlot == ssa.NoValue {
			t.Fatalf("failed to locate slots: deferMask=%v namedN=%v", deferMaskSlot, namedNSlot)
		}

		volMaskOps, volNamedNOps, volShadowOps := 0, 0, 0
		for bi := range faultFn.NumBlocks() {
			b := faultFn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := faultFn.Value(b.ValueID(vi))
				if (v.Op != lir.OpLoad && v.Op != lir.OpStore) || v.NumArgs() == 0 {
					continue
				}
				dst := v.Arg(0).ID
				if dst == deferMaskSlot {
					if !v.HasFlag(lir.FlagVolatile) {
						t.Fatalf("defer_mask op %v missing FlagVolatile", v)
					}
					volMaskOps++
				} else if dst == namedNSlot && v.HasFlag(lir.FlagVolatile) {
					volNamedNOps++
				} else if shadowSlot != ssa.NoValue && (dst == shadowSlot || (faultFn.Value(dst).Op == lir.OpFieldPtr && faultFn.Value(dst).NumArgs() > 0 && faultFn.Value(dst).Arg(0).ID == shadowSlot)) && v.HasFlag(lir.FlagVolatile) {
					volShadowOps++
				}
			}
		}
		if volMaskOps < 4 {
			t.Fatalf("expected >=4 volatile ops on defer_mask, got %d", volMaskOps)
		}
		if wantNamedVolatile {
			if volNamedNOps < 2 {
				t.Fatalf("expected >=2 volatile ops on named return slot n when SetPanicOnFault reachable, got %d", volNamedNOps)
			}
			if shadowSlot != ssa.NoValue && volShadowOps == 0 {
				t.Fatalf("expected volatile gc_shadow_frame ops when SetPanicOnFault reachable, got 0")
			}
		} else {
			if volNamedNOps != 0 {
				t.Fatalf("expected 0 volatile ops on named return slot n when SetPanicOnFault unreachable, got %d", volNamedNOps)
			}
			if volShadowOps != 0 {
				t.Fatalf("expected 0 volatile gc_shadow_frame ops when SetPanicOnFault unreachable, got %d", volShadowOps)
			}
		}

		for bi := range plainFn.NumBlocks() {
			b := plainFn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := plainFn.Value(b.ValueID(vi))
				if v.HasFlag(lir.FlagVolatile) {
					t.Fatalf("defer-free PlainCopy unexpectedly emitted FlagVolatile on %v", v)
				}
			}
		}

		// Verify emitted LLVM IR reflects volatile vs non-volatile lowering
		// AND uwtable(async) retention on PureLeaf when HasPanicOnFault() == true.
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec})
		if err != nil {
			t.Fatalf("llvm.EmitIR: %v", err)
		}
		if !strings.Contains(ir, "store volatile") {
			t.Fatal("expected emitted LLVM IR to contain volatile defer_mask stores")
		}
		leafIdx := strings.Index(ir, `@"example.com/recvol.PureLeaf"(`)
		if leafIdx < 0 {
			t.Fatal("missing PureLeaf in emitted LLVM IR")
		}
		leafEnd := strings.IndexByte(ir[leafIdx:], '\n')
		leafDef := ir[leafIdx : leafIdx+leafEnd]
		hIdx := strings.LastIndexByte(leafDef, '#')
		if hIdx < 0 {
			t.Fatalf("PureLeaf missing attr group: %s", leafDef)
		}
		grp := strings.Fields(leafDef[hIdx:])[0]
		aIdx := strings.Index(ir, "attributes "+grp+" = {")
		if aIdx < 0 {
			t.Fatalf("missing attribute group %s in IR", grp)
		}
		aEnd := strings.IndexByte(ir[aIdx:], '\n')
		attrLine := ir[aIdx : aIdx+aEnd]
		if wantNamedVolatile {
			if !strings.Contains(attrLine, "uwtable(async)") || strings.Contains(attrLine, "uwtable(sync)") || strings.Contains(attrLine, "nounwind") {
				t.Fatalf("PureLeaf attrs with HasPanicOnFault=true must carry uwtable(async) without uwtable(sync)/nounwind, got: %s", attrLine)
			}
		} else if !strings.Contains(attrLine, "nounwind") || strings.Contains(attrLine, "uwtable(async)") {
			t.Fatalf("PureLeaf attrs with HasPanicOnFault=false must carry nounwind without uwtable(async), got: %s", attrLine)
		}
	}

	t.Run("SetPanicOnFaultUnreachable_NamedReturnNotVolatile", func(t *testing.T) {
		inspectFaultCopy(t, factsNoFault, false)
	})
	t.Run("SetPanicOnFaultReachable_NamedReturnVolatile", func(t *testing.T) {
		inspectFaultCopy(t, factsWithFault, true)
	})
}

func TestDualBodyDollarSBResumeUsesOwnerMayPanicAndRuntimeUWTableAsync(t *testing.T) {
	spec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Dual-body main.F$sb$resume must resolve owner "main.F$sb" (MayPanic=true),
	//    NOT "main.F" (MayPanic=false), keeping BlockInvoke on its child resume call.
	pkg := goir.NewPackage("main", 8, 8)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	resSig := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	fnPtrT := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)

	// Non-panicking main.F alongside panicking main.F$sb + main.F$sb$resume.
	fbF := pkg.NewFuncBuilder("main.F", voidSig)
	fbF.NewBlock().Set(goir.Ret())
	pkg.AddFunc(fbF)

	fbFSB := pkg.NewFuncBuilder("main.F$sb", voidSig)
	fbFSB.NewBlock().Set(goir.Ret())
	pkg.AddFunc(fbFSB)

	cleanupSym := pkg.AddSymbol("main.cleanup")
	fbClean := pkg.NewFuncBuilder("main.cleanup", voidSig)
	fbClean.NewBlock().Set(goir.Ret())
	pkg.AddFunc(fbClean)

	fbRes := pkg.NewFuncBuilder("main.F$sb$resume", resSig)
	fbRes.SetPolicy(goir.PolicyCoroResume)
	b0 := fbRes.NewBlock()
	_, m1 := b0.AddMemOp(goir.OpDeferPush, fbRes.InitMem(), 0, cleanupSym, 0, nil)
	fnVal := b0.AddOp(goir.OpConvert, fnPtrT, ssa.NoValue, 0, 0, fnPtrT, fbRes.Param(0)).ID()
	callRes, m2 := b0.AddMemOp(goir.OpCallIndirect, m1.ID(), 0, 0, 0, []goir.TypeID{i32T}, fnVal, fbRes.Param(0), fbRes.Param(1), fbRes.Param(2))
	callRes[0].AddFlags(goir.FlagDirectCall)
	_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
	b0.Set(goir.Ret(callRes[0].ID()))
	pkg.AddFunc(fbRes)
	pkg.SetCoroFrameMeta("main.F$sb", goir.CoroFrameMeta{OrigSym: "main.F$sb", ResumeSym: "main.F$sb$resume", Size: 64})
	pkg.Freeze()

	sum := &goir.RawSummary{
		PkgPath: "main",
		Funcs: []goir.FuncSummary{
			{Sym: "main.main", DirectCalls: []string{"main.F", "main.F$sb", "main.F$sb$resume"}},
			{Sym: "main.F"},
			{Sym: "main.F$sb", LocalMayPanic: true, LocalSuspend: true},
			{Sym: "main.F$sb$resume", LocalMayPanic: true, DirectCalls: []string{"main.cleanup"}},
			{Sym: "main.cleanup"},
		},
		Reach: &goir.ReachSummary{},
	}
	facts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: "main", KeepAllSafeStd: []string{"main"}})
	if facts.Func("main.F").MayPanic() || !facts.Func("main.F$sb").MayPanic() {
		t.Fatalf("unexpected MayPanic facts: F=%v F$sb=%v", facts.Func("main.F").MayPanic(), facts.Func("main.F$sb").MayPanic())
	}

	cgu, err := lower.Run(pkg, facts, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	resLIR := cgu.Func("main.F$sb$resume")
	if resLIR == nil {
		t.Fatal("missing main.F$sb$resume in LIR")
	}
	if resLIR.Spec.OwnerSym != "main.F$sb" {
		t.Fatalf("main.F$sb$resume OwnerSym = %q, want main.F$sb", resLIR.Spec.OwnerSym)
	}
	sawInvoke := false
	for bi := range resLIR.NumBlocks() {
		b := resLIR.Block(ssa.BlockID(bi))
		if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
			cv := resLIR.Value(b.Control(0))
			if cv.Op == lir.OpCallIndirect {
				if cv.HasFlag(lir.FlagNoUnwind) {
					t.Fatal("main.F$sb$resume child-resume OpCallIndirect wrongly stamped FlagNoUnwind from main.F")
				}
				sawInvoke = true
			}
		}
	}
	if !sawInvoke {
		t.Fatal("main.F$sb$resume missing BlockInvoke on panicking child-resume OpCallIndirect")
	}

	// 2. Runtime helpers (e.g. runtime.memequal) MUST also get AttrUWTableAsync
	//    and emit uwtable(async) when facts.HasPanicOnFault() is true.
	rtPkg := goir.NewPackage("runtime", 8, 8)
	rtUptrT := rtPkg.AddBasicType(goir.TypeUnsafePtr)
	boolT := rtPkg.AddBasicType(goir.TypeBool)
	eqSig := rtPkg.AddFuncType([]goir.TypeID{rtUptrT, rtUptrT, rtUptrT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbEq := rtPkg.NewFuncBuilder("runtime.memequal", eqSig)
	be := fbEq.NewBlock()
	be.Set(goir.Ret(be.AddConstInt(boolT, 1).ID()))
	rtPkg.AddFunc(fbEq)
	rtPkg.Freeze()

	faultFacts := ipa.Analyze([]*goir.RawSummary{
		{PkgPath: "main", Funcs: []goir.FuncSummary{{Sym: "main.main", DirectCalls: []string{"runtime/debug.SetPanicOnFault", "runtime.memequal"}}}, Reach: &goir.ReachSummary{Imports: []string{"runtime/debug"}}},
		{PkgPath: "runtime", Funcs: []goir.FuncSummary{{Sym: "runtime.memequal"}}},
	}, ipa.PlanOptions{EntryID: "main"})
	rtCGU, err := lower.Run(rtPkg, faultFacts, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(runtime): %v", err)
	}
	eqLIR := rtCGU.Func("runtime.memequal")
	if eqLIR == nil || !eqLIR.Spec.HasAttr(lir.AttrUWTableAsync) {
		t.Fatalf("runtime.memequal missing AttrUWTableAsync under HasPanicOnFault: %v", eqLIR)
	}
	rtIR, err := llvm.EmitIR(rtCGU, backend.Options{Target: spec})
	if err != nil {
		t.Fatalf("llvm.EmitIR(runtime): %v", err)
	}
	if !strings.Contains(rtIR, "uwtable(async)") {
		t.Fatalf("runtime.memequal IR missing uwtable(async):\n%s", rtIR)
	}

	// 3. Renamed defer-unwind resume (main.F$deferUnwind$c1$resume) colliding
	//    with unmarked user main.F$deferUnwind$resume must be classified by
	//    recorded owner provenance as ehWrapKindDeferUnwind (kind=1).
	uPkg := goir.NewPackage("main", 8, 8)
	uUptrT := uPkg.AddBasicType(goir.TypeUnsafePtr)
	uI32T := uPkg.AddBasicType(goir.TypeInt32)
	uVoidSig := uPkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	uResSig := uPkg.AddFuncType([]goir.TypeID{uUptrT, uUptrT, uUptrT}, []goir.TypeID{uI32T}, directive.CallConvGo, false)

	fbUserColl := uPkg.NewFuncBuilder("main.F$deferUnwind$resume", uVoidSig)
	fbUserColl.NewBlock().Set(goir.Ret())
	uPkg.AddFunc(fbUserColl)

	fbOwnerUnw := uPkg.NewFuncBuilder("main.F$deferUnwind", uVoidSig)
	fbOwnerUnw.SetPolicy(goir.PolicyWrapper | goir.PolicyNoInline)
	fbOwnerUnw.NewBlock().Set(goir.Ret())
	uPkg.AddFunc(fbOwnerUnw)

	fbRenamedRes := uPkg.NewFuncBuilder("main.F$deferUnwind$c1$resume", uResSig)
	fbRenamedRes.SetPolicy(goir.PolicyWrapper | goir.PolicyNoInline | goir.PolicyCoroResume)
	rb := fbRenamedRes.NewBlock()
	rb.Set(goir.Ret(rb.AddConstInt(uI32T, 0).ID()))
	uPkg.AddFunc(fbRenamedRes)
	uPkg.SetCoroFrameMeta("main.F$deferUnwind", goir.CoroFrameMeta{
		OrigSym:   "main.F$deferUnwind",
		ResumeSym: "main.F$deferUnwind$c1$resume",
		Size:      64,
	})
	uPkg.Freeze()

	uCGU, err := lower.Run(uPkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(renamed deferUnwind): %v", err)
	}
	ehEnterWrapKind := func(fn *lir.Func) int64 {
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpCall && v.AuxSym == "runtime.ehEnterWrap" && v.NumArgs() >= 1 {
					return v.Arg(0).AuxInt
				}
			}
		}
		return 0
	}
	if got := ehEnterWrapKind(uCGU.Func("main.F$deferUnwind$c1$resume")); got != 1 {
		t.Fatalf("main.F$deferUnwind$c1$resume ehEnterWrap kind = %d, want 1 (ehWrapKindDeferUnwind)", got)
	}
	if got := uCGU.Func("main.F$deferUnwind$c1$resume").Spec.OwnerSym; got != "main.F$deferUnwind" {
		t.Fatalf("main.F$deferUnwind$c1$resume OwnerSym = %q, want main.F$deferUnwind", got)
	}
	if got := ehEnterWrapKind(uCGU.Func("main.F$deferUnwind$resume")); got != 0 {
		t.Fatalf("unmarked user main.F$deferUnwind$resume got ehEnterWrap kind = %d, want 0", got)
	}
}

func TestDarwinArm64PanicOnFaultUsesUWTableSync(t *testing.T) {
	uPkg := goir.NewPackage("example.com/dfault", 8, 8)
	i64T := uPkg.AddBasicType(goir.TypeInt64)
	sig := uPkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := uPkg.NewFuncBuilder("example.com/dfault.Leaf", sig)
	b0 := fb.NewBlock()
	b0.Set(goir.Ret(fb.Param(0)))
	uPkg.AddFunc(fb)
	uPkg.Freeze()

	rtPkg := goir.NewPackage("runtime", 8, 8)
	rtUptr := rtPkg.AddBasicType(goir.TypeUnsafePtr)
	rtBool := rtPkg.AddBasicType(goir.TypeBool)
	eqSig := rtPkg.AddFuncType([]goir.TypeID{rtUptr, rtUptr, rtUptr}, []goir.TypeID{rtBool}, directive.CallConvGo, false)
	fbEq := rtPkg.NewFuncBuilder("runtime.memequal", eqSig)
	be := fbEq.NewBlock()
	be.Set(goir.Ret(be.AddConstInt(rtBool, 1).ID()))
	rtPkg.AddFunc(fbEq)
	rtPkg.Freeze()

	faultFacts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/dfault",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/dfault.Leaf", DirectCalls: []string{"runtime/debug.SetPanicOnFault", "runtime.memequal"}}},
			Reach:   &goir.ReachSummary{Imports: []string{"runtime/debug"}},
		},
		{PkgPath: "runtime", Funcs: []goir.FuncSummary{{Sym: "runtime.memequal"}}},
	}, ipa.PlanOptions{EntryID: "example.com/dfault", KeepAllSafeStd: []string{"example.com/dfault"}})

	darwinArm64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	darwinAmd64, err := target.Resolve("darwin", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxArm64, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Darwin ARM64 under HasPanicOnFault gets AttrUWTableSync + uwtable(sync)
	// (including AttrNoUnwind runtime helpers) while keeping non-runtime funcs
	// free of AttrNoUnwind.
	uCGU, err := lower.Run(uPkg, faultFacts, lower.Options{Target: darwinArm64, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(darwin/arm64 user): %v", err)
	}
	leaf := uCGU.Func("example.com/dfault.Leaf")
	if leaf == nil || !leaf.Spec.HasAttr(lir.AttrUWTableSync) || leaf.Spec.HasAttr(lir.AttrUWTableAsync) || leaf.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatalf("darwin/arm64 Leaf attrs = %v, want AttrUWTableSync without AttrUWTableAsync/AttrNoUnwind", leaf)
	}
	uIR, err := llvm.EmitIR(uCGU, backend.Options{Target: darwinArm64, AsyncUnwind: true, DisableShrinkWrap: true})
	if err != nil {
		t.Fatalf("EmitIR(darwin/arm64 user): %v", err)
	}
	if !strings.Contains(uIR, "uwtable(sync)") || strings.Contains(uIR, "uwtable(async)") {
		t.Fatalf("darwin/arm64 user IR want uwtable(sync) without uwtable(async):\n%s", uIR)
	}

	rtCGU, err := lower.Run(rtPkg, faultFacts, lower.Options{Target: darwinArm64, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run(darwin/arm64 runtime): %v", err)
	}
	eq := rtCGU.Func("runtime.memequal")
	if eq == nil || !eq.Spec.HasAttr(lir.AttrUWTableSync) || eq.Spec.HasAttr(lir.AttrUWTableAsync) {
		t.Fatalf("darwin/arm64 runtime.memequal attrs = %v, want AttrUWTableSync without AttrUWTableAsync", eq)
	}
	rtIR, err := llvm.EmitIR(rtCGU, backend.Options{Target: darwinArm64, AsyncUnwind: true, DisableShrinkWrap: true})
	if err != nil {
		t.Fatalf("EmitIR(darwin/arm64 runtime): %v", err)
	}
	if !strings.Contains(rtIR, "nounwind uwtable(sync)") || strings.Contains(rtIR, "uwtable(async)") {
		t.Fatalf("darwin/arm64 runtime IR want nounwind uwtable(sync) without uwtable(async):\n%s", rtIR)
	}

	// Non-Darwin-ARM64 targets (darwin/amd64, linux/arm64) retain AttrUWTableAsync + uwtable(async).
	for _, spec := range []*target.Spec{darwinAmd64, linuxArm64} {
		cgu, err := lower.Run(uPkg, faultFacts, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
		if err != nil {
			t.Fatalf("lower.Run(%s/%s): %v", spec.GOOS, spec.GOARCH, err)
		}
		fn := cgu.Func("example.com/dfault.Leaf")
		if fn == nil || !fn.Spec.HasAttr(lir.AttrUWTableAsync) || fn.Spec.HasAttr(lir.AttrUWTableSync) {
			t.Fatalf("%s/%s Leaf attrs = %v, want AttrUWTableAsync without AttrUWTableSync", spec.GOOS, spec.GOARCH, fn)
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, AsyncUnwind: true, DisableShrinkWrap: spec.IsDarwin()})
		if err != nil {
			t.Fatalf("EmitIR(%s/%s): %v", spec.GOOS, spec.GOARCH, err)
		}
		if !strings.Contains(ir, "uwtable(async)") || strings.Contains(ir, "uwtable(sync)") {
			t.Fatalf("%s/%s IR want uwtable(async) without uwtable(sync):\n%s", spec.GOOS, spec.GOARCH, ir)
		}
	}
}
