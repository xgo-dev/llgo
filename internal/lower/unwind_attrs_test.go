package lower_test

import (
	"strings"
	"testing"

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
		for bi := range faultFn.NumBlocks() {
			b := faultFn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := faultFn.Value(b.ValueID(vi))
				if v.Op == lir.OpStackAlloc && v.AuxSym == "defer_mask" {
					deferMaskSlot = v.ID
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

		volMaskOps, volNamedNOps := 0, 0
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
		} else if volNamedNOps != 0 {
			t.Fatalf("expected 0 volatile ops on named return slot n when SetPanicOnFault unreachable, got %d", volNamedNOps)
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
