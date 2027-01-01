package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func countSymCalls(fn *lir.Func, sym string) int {
	if fn == nil {
		return 0
	}
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == sym {
				n++
			}
		}
	}
	return n
}

func countSymCallsWithFlag(fn *lir.Func, sym string, flag uint32) int {
	if fn == nil {
		return 0
	}
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == sym && v.HasFlag(flag) {
				n++
			}
		}
	}
	return n
}

func countEHPendingChecks(fn *lir.Func) int {
	if fn == nil {
		return 0
	}
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		if b.Kind() == lir.BlockIf && b.NumControls() == 1 {
			cond := fn.Value(b.Control(0))
			if cond.Op == lir.OpICmp && cond.AuxInt == lir.ICmpNE && cond.NumArgs() == 2 {
				ld := fn.Value(cond.ArgID(0))
				if ld.Op == lir.OpLoad && ld.NumArgs() >= 1 {
					ptr := fn.Value(ld.ArgID(0))
					if (ptr.Op == lir.OpFieldPtr && (ptr.AuxInt == 60 || ptr.AuxInt == 32)) ||
						(ptr.Op == lir.OpSymAddr && ptr.AuxSym == "runtime.gTLS" && (ptr.AuxInt == 60 || ptr.AuxInt == 32)) {
						n++
					}
				}
			}
		}
	}
	return n
}

func TestEmitPCLNElidesSingleBodyAndDeferUnwindEHWrap(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/pclneh", 8, 8)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	resSig := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)

	// Defined non-recovering user callee called from $sb$resume and $deferUnwind.
	fbWork := pkg.NewFuncBuilder("example.com/pclneh.Work", voidSig)
	fbWork.NewBlock().Set(goir.Ret())
	pkg.AddFunc(fbWork)
	symWork := pkg.AddSymbol("example.com/pclneh.Work")

	// External (conservatively may-recover) callee for RecOwner$deferUnwind.
	pkg.NewFunc("example.com/pclneh.ExtRecover", voidSig)
	symExtRecover := pkg.AddSymbol("example.com/pclneh.ExtRecover")

	fbOwner := pkg.NewFuncBuilder("example.com/pclneh.Owner", voidSig)
	fbOwner.NewBlock().Set(goir.Ret())
	pkg.AddFunc(fbOwner)

	fbSB := pkg.NewFuncBuilder("example.com/pclneh.Owner$sb$resume", resSig)
	fbSB.SetPolicy(goir.PolicyCoroResume)
	bsb := fbSB.NewBlock()
	_, _ = bsb.AddCall(fbSB.InitMem(), symWork, nil)
	bsb.Set(goir.Ret(bsb.AddConstInt(i32T, 0).ID()))
	pkg.AddFunc(fbSB)
	pkg.SetCoroFrameMeta("example.com/pclneh.Owner", goir.CoroFrameMeta{
		OrigSym:      "example.com/pclneh.Owner",
		ResumeSym:    "example.com/pclneh.Owner$sb$resume",
		Size:         32,
		IsSingleBody: true,
	})

	fbDU := pkg.NewFuncBuilder("example.com/pclneh.Owner$deferUnwind", voidSig)
	fbDU.SetPolicy(goir.PolicyWrapper)
	bdu := fbDU.NewBlock()
	_, _ = bdu.AddCall(fbDU.InitMem(), symWork, nil)
	bdu.Set(goir.Ret())
	pkg.AddFunc(fbDU)

	fbRecDU := pkg.NewFuncBuilder("example.com/pclneh.RecOwner$deferUnwind", voidSig)
	fbRecDU.SetPolicy(goir.PolicyWrapper)
	brec := fbRecDU.NewBlock()
	_, _ = brec.AddCall(fbRecDU.InitMem(), symExtRecover, nil)
	brec.Set(goir.Ret())
	pkg.AddFunc(fbRecDU)

	symDU := pkg.AddSymbol("example.com/pclneh.Owner$deferUnwind")
	symRecDU := pkg.AddSymbol("example.com/pclneh.RecOwner$deferUnwind")
	fbMain := pkg.NewFuncBuilder("example.com/pclneh.main", voidSig)
	bm := fbMain.NewBlock()
	_, m1 := bm.AddCall(fbMain.InitMem(), symDU, nil)
	_, _ = bm.AddCall(m1.ID(), symRecDU, nil)
	bm.Set(goir.Ret())
	pkg.AddFunc(fbMain)
	pkg.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
		EntryID:        "example.com/pclneh",
		KeepAllSafeStd: []string{"example.com/pclneh"},
	})

	cguNoPCLN, err := lower.Run(pkg, facts, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps(), EmitPCLN: false})
	if err != nil {
		t.Fatalf("lower.Run(EmitPCLN=false): %v", err)
	}
	if got := countSymCalls(cguNoPCLN.Func("example.com/pclneh.Owner$sb$resume"), "runtime.ehEnterWrap"); got != 1 {
		t.Fatalf("EmitPCLN=false $sb$resume ehEnterWrap = %d, want 1", got)
	}
	if got := countSymCalls(cguNoPCLN.Func("example.com/pclneh.Owner$deferUnwind"), "runtime.ehEnterWrap"); got != 1 {
		t.Fatalf("EmitPCLN=false $deferUnwind ehEnterWrap = %d, want 1", got)
	}

	cguPCLN, err := lower.Run(pkg, facts, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps(), EmitPCLN: true})
	if err != nil {
		t.Fatalf("lower.Run(EmitPCLN=true): %v", err)
	}
	sbFn := cguPCLN.Func("example.com/pclneh.Owner$sb$resume")
	duFn := cguPCLN.Func("example.com/pclneh.Owner$deferUnwind")
	recDUFn := cguPCLN.Func("example.com/pclneh.RecOwner$deferUnwind")
	if got := countSymCalls(sbFn, "runtime.ehEnterWrap") + countSymCalls(sbFn, "runtime.ehLeaveWrap"); got != 0 {
		t.Fatalf("EmitPCLN=true $sb$resume ehWrap calls = %d, want 0", got)
	}
	if got := countSymCalls(duFn, "runtime.ehEnterWrap") + countSymCalls(duFn, "runtime.ehLeaveWrap"); got != 0 {
		t.Fatalf("EmitPCLN=true non-recover $deferUnwind ehWrap calls = %d, want 0", got)
	}
	if got := countSymCalls(recDUFn, "runtime.ehEnterWrap"); got != 1 {
		t.Fatalf("EmitPCLN=true may-recover $deferUnwind ehEnterWrap = %d, want 1", got)
	}
	// Crucial Callers invariant: user call inside $sb$resume MUST retain FlagNoInline.
	if got := countSymCallsWithFlag(sbFn, "example.com/pclneh.Work", lir.FlagNoInline); got != 1 {
		t.Fatalf("EmitPCLN=true $sb$resume must keep FlagNoInline on callee Work, got %d", got)
	}
}

func TestReturnFlagPassThroughMultiRetAndShadowPop(t *testing.T) {
	const src = `package passthru

//go:noinline
func extMulti(x int) (int, error) {
	if x < 0 {
		panic("neg")
	}
	return x + 1, nil
}

//go:noinline
func ForwardMulti(x int) (int, error) {
	return extMulti(x)
}

//go:noinline
func BranchSharedRet(cond bool, x int) (int, error) {
	if cond {
		return extMulti(x)
	}
	return 0, nil
}

//go:noinline
func WithShadowBeforeRet(p *int, x int) (int, error) {
	a, err := extMulti(x)
	if err != nil {
		return 0, err
	}
	return extMulti(a + *p)
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	gpkg, _ := buildLowerFromGoSrc(t, "example.com/passthru", src, gc.ProfilePrecise)
	cgu, err := lower.Run(gpkg, nil, lower.Options{
		Target:   spec,
		GCCaps:   gc.ProfilePrecise.Caps(),
		EmitPCLN: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if got := countEHPendingChecks(cgu.Func("example.com/passthru.ForwardMulti")); got != 0 {
		t.Fatalf("ForwardMulti expected 0 ehPending checks (multi-ret pass-through), got %d", got)
	}
	if got := countEHPendingChecks(cgu.Func("example.com/passthru.BranchSharedRet")); got != 0 {
		t.Fatalf("BranchSharedRet expected 0 ehPending checks (BlockPlain->shared BlockRet), got %d", got)
	}
	// WithShadowBeforeRet has 2 calls: first checks ehPending, second passes straight through gcPop+ret.
	if got := countEHPendingChecks(cgu.Func("example.com/passthru.WithShadowBeforeRet")); got != 1 {
		t.Fatalf("WithShadowBeforeRet expected 1 ehPending check (eliding trailing call before gcPop+ret), got %d", got)
	}
}

func TestReturnFlagTightensB1AnchorWithoutNilFaultInvoke(t *testing.T) {
	const src = `package b1tight

var sink int

//go:noinline
func cleanWork(x int) int {
	sink = x
	return x + 1
}

//go:noinline
func deferCleanup() {
	sink = 0
}

//go:noinline
func DeferCleanOnly(x int) int {
	defer deferCleanup()
	return cleanWork(x)
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	gpkg, _ := buildLowerFromGoSrc(t, "example.com/b1tight", src, gc.ProfilePrecise)
	facts := ipa.Analyze([]*goir.RawSummary{gpkg.Summary()}, ipa.PlanOptions{EntryID: gpkg.PkgPath()})
	cgu, err := lower.Run(gpkg, facts, lower.Options{
		Target:   spec,
		GCCaps:   gc.ProfilePrecise.Caps(),
		EmitPCLN: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/b1tight.DeferCleanOnly")
	if got := countSymCalls(fn, "runtime.ehFaultAnchor") + countSymCalls(fn, "runtime.ehBridgeCatchNative"); got != 0 {
		t.Fatalf("DeferCleanOnly without nil-faulting invokes emitted %d B1 fault anchor/bridge calls, want 0", got)
	}
}

func TestFreshMapDistinctKeyWBsAndSafeMapSliceNoUnwind(t *testing.T) {
	const src = `package mapwb

type Pair struct {
	A *int
	B *int
}

//go:noinline
func BuildDistinct(p, q *int) map[string]Pair {
	m := make(map[string]Pair, 4)
	m["k1"] = Pair{A: p, B: q}
	m["k2"] = Pair{A: q, B: p}
	return m
}

//go:noinline
func BuildDuplicate(p, q *int) map[string]Pair {
	m := make(map[string]Pair, 4)
	m["dup"] = Pair{A: p, B: q}
	m["dup"] = Pair{A: q, B: p}
	return m
}

//go:noinline
func SafeSliceAndMapOps(m map[string]int) []int {
	delete(m, "a")
	clear(m)
	return make([]int, 8, 16)
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	gpkg, _ := buildLowerFromGoSrc(t, "example.com/mapwb", src, gc.ProfilePrecise)
	cgu, err := lower.Run(gpkg, nil, lower.Options{
		Target:       spec,
		GCCaps:       gc.ProfilePrecise.Caps(),
		OptimizeSize: true,
		EmitPCLN:     true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fnDist := cgu.Func("example.com/mapwb.BuildDistinct")
	// 2 distinct const-key inserts of 2-ptr struct: 1 post-only range WB each = 2 total (not 4).
	if got := countSymCalls(fnDist, "runtime.gcWriteBarrierRange"); got != 2 {
		t.Fatalf("BuildDistinct gcWriteBarrierRange = %d, want 2 (1 post-only per distinct fresh key)", got)
	}
	// Const-hint makemap + fresh-map mapassign_faststr elide Return-Flag ehPending checks
	// without stamping LLVM FlagNoUnwind (preserving formal unconditional-nounwind audits).
	if got := countEHPendingChecks(fnDist); got != 0 {
		t.Fatalf("BuildDistinct ehPending checks = %d, want 0", got)
	}
	if got := countSymCallsWithFlag(fnDist, "runtime.makemap", lir.FlagNoUnwind); got != 0 {
		t.Fatalf("BuildDistinct makemap must not carry FlagNoUnwind, got %d", got)
	}
	if got := countSymCallsWithFlag(fnDist, "runtime.mapassign_faststr", lir.FlagNoUnwind); got != 0 {
		t.Fatalf("BuildDistinct mapassign_faststr must not carry FlagNoUnwind, got %d", got)
	}

	fnDup := cgu.Func("example.com/mapwb.BuildDuplicate")
	// First insert is fresh (1 post-only range WB); second overwrites same key (2 range WBs) => 3 total.
	if got := countSymCalls(fnDup, "runtime.gcWriteBarrierRange"); got != 3 {
		t.Fatalf("BuildDuplicate gcWriteBarrierRange = %d, want 3 (1 fresh + 2 overwrite)", got)
	}

	fnOps := cgu.Func("example.com/mapwb.SafeSliceAndMapOps")
	if got := countSymCallsWithFlag(fnOps, "runtime.mapdelete_faststr", lir.FlagNoUnwind) +
		countSymCallsWithFlag(fnOps, "runtime.mapclear", lir.FlagNoUnwind) +
		countSymCallsWithFlag(fnOps, "runtime.makeslice", lir.FlagNoUnwind); got != 0 {
		t.Fatalf("panicking-reachable runtime helpers must not carry FlagNoUnwind, got %d", got)
	}
}

func TestSizeCoalescedNonFreshWBs(t *testing.T) {
	const src = `package wbcoal

type Quad struct {
	A *int
	B *int
	C *int
	D *int
}

//go:noinline
func StoreFour(q *Quad, a, b, c, d *int) {
	q.A = a
	q.B = b
	q.C = c
	q.D = d
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	gpkg, _ := buildLowerFromGoSrc(t, "example.com/wbcoal", src, gc.ProfilePrecise)

	cguOs, err := lower.Run(gpkg, nil, lower.Options{
		Target:       spec,
		GCCaps:       gc.ProfilePrecise.Caps(),
		OptimizeSize: true,
	})
	if err != nil {
		t.Fatalf("lower.Run(-Os): %v", err)
	}
	fnOs := cguOs.Func("example.com/wbcoal.StoreFour")
	// Store 0 (s.A) absorbs the implicit HW nil check (FlagVolatile) and stays
	// uncoalesced; the remaining 3 consecutive stores (s.B, s.C, s.D) coalesce
	// into 1 pre + 1 post gcWriteBarrierRange.
	if got := countSymCalls(fnOs, "runtime.gcWriteBarrier"); got != 1 {
		t.Fatalf("-Os StoreFour expected 1 individual gcWriteBarrier (implicit-nil first store), got %d", got)
	}
	if got := countSymCalls(fnOs, "runtime.gcWriteBarrierRange"); got != 2 {
		t.Fatalf("-Os StoreFour expected 2 coalesced range WBs (1 pre + 1 post), got %d", got)
	}

	cguO2, err := lower.Run(gpkg, nil, lower.Options{
		Target:       spec,
		GCCaps:       gc.ProfilePrecise.Caps(),
		OptimizeSize: false,
	})
	if err != nil {
		t.Fatalf("lower.Run(-O2): %v", err)
	}
	fnO2 := cguO2.Func("example.com/wbcoal.StoreFour")
	if got := countSymCalls(fnO2, "runtime.gcWriteBarrier"); got != 4 {
		t.Fatalf("-O2 StoreFour must keep 4 individual gcWriteBarrier calls (zero -O2 change), got %d", got)
	}
}

func TestExpandedImplicitHWNilCheckCrossBlockAndNoInBounds(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/hwcross", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	stT := pkg.AddStructType("example.com/hwcross.S", []goir.FieldDesc{
		{Name: "A", TypeID: i64T},
		{Name: "B", TypeID: i64T},
	})
	pStT := pkg.AddPointerType(stT)
	pI64T := pkg.AddPointerType(i64T)
	sig := pkg.AddFuncType([]goir.TypeID{pStT}, []goir.TypeID{i64T}, directive.CallConvGo, false)

	// Block 0: OpNilCheck(p) -> BlockPlain -> Block 1 (single pred): OpFieldAddr(p, 1) + OpLoad.
	fb := pkg.NewFuncBuilder("example.com/hwcross.CrossBlockFieldLoad", sig)
	b0 := fb.NewBlock()
	b1 := fb.NewBlock()
	p0 := fb.Param(0)
	_, m1 := b0.AddMemOp(goir.OpNilCheck, fb.InitMem(), 0, 0, 0, nil, p0)
	b0.Set(goir.Plain(b1.BlockID()))
	fp := b1.AddOp(goir.OpFieldAddr, pI64T, ssa.NoValue, 1, 0, 0, p0).ID()
	res, _ := b1.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64T}, fp)
	b1.Set(goir.Ret(res[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/hwcross.CrossBlockFieldLoad")
	if got := countSymCalls(fn, "runtime.panicNil"); got != 0 {
		t.Fatalf("CrossBlockFieldLoad expected 0 panicNil calls (implicit HW nil check across single-pred BlockPlain), got %d", got)
	}
	foundVolatileLoad := false
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpFieldPtr && v.HasFlag(lir.FlagInBounds) {
				t.Fatalf("derived OpFieldPtr on elided implicit-nil base must NOT carry FlagInBounds (avoids gep inbounds null poison)")
			}
			if v.Op == lir.OpLoad && v.HasFlag(lir.FlagVolatile) {
				foundVolatileLoad = true
			}
		}
	}
	if !foundVolatileLoad {
		t.Fatalf("CrossBlockFieldLoad missing FlagVolatile on implicit-nil guard load")
	}
}

func TestTransitiveCGUMayNilFaultKeepsFaultAnchorWithoutFacts(t *testing.T) {
	const src = `package transnil

type Box struct {
	A int
	B int
}

//go:noinline
func leafNilDeref(p *Box) int {
	return p.B
}

//go:noinline
func midForward(p *Box) int {
	return leafNilDeref(p)
}

//go:noinline
func CatchTransitive(p *Box) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = true
		}
	}()
	_ = midForward(p)
	return false
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	gpkg, _ := buildLowerFromGoSrc(t, "example.com/transnil", src, gc.ProfilePrecise)
	// Pass nil IPA facts to verify same-CGU transitive propagation catches
	// CatchTransitive -> midForward -> leafNilDeref (implicit HW nil check).
	cgu, err := lower.Run(gpkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	leaf := cgu.Func("example.com/transnil.leafNilDeref")
	if got := countSymCalls(leaf, "runtime.panicNil"); got != 0 {
		t.Fatalf("leafNilDeref expected implicit HW nil check (0 panicNil), got %d", got)
	}
	catcher := cgu.Func("example.com/transnil.CatchTransitive")
	if got := countSymCalls(catcher, "runtime.ehFaultAnchor"); got == 0 {
		t.Fatalf("CatchTransitive must retain ehFaultAnchor for transitive same-CGU implicit HW nil fault")
	}
}
