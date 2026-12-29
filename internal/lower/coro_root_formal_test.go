// Formal Verification (CoroRootChain -- Real Stage 5/6 Artifact Verification,
// Negative Mutation Tests, and Lean 4 Spec-Sync):
// Bridges verify/lean/CoroRootChain.lean directly to real coro.Lower + lower.Run
// LIR artifacts:
//  1. Spec-sync: parses Lean 4 ABI constants (frameHeaderChildOffset,
//     resumeUnmanagedParamMaxIdx, resumeUnwindUnmanagedParamMaxIdx) and asserts
//     exact match against internal/runtime/gc.CoroFrameABI and CoroFrameHeader.
//  2. Unmanaged pointer elision: simple wrapper $resume functions emit ZERO
//     gcPush*/gcPop calls, ZERO entry OpMemset for non-pointer transient retSlots,
//     and ZERO runtime.coroSuspend calls.
//  3. Real-LIR retOut post-write safepoint verifier + negative mutation tests:
//     verifies ZERO safepoints exist between any store through retOut (p2) and
//     BlockRet across pointer, struct, slice, interface, and multi-return $resume
//     functions, and proves both synthetic post-write safepoint injection and
//     genuine GC-heap root omission are rejected.
package lower_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func parseLeanNatConst(t *testing.T, src, name string) int64 {
	t.Helper()
	re := regexp.MustCompile(`def\s+` + regexp.QuoteMeta(name) + `\s*:\s*Nat\s*:=\s*(\d+)`)
	m := re.FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("missing Lean constant %q in CoroRootChain.lean", name)
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		t.Fatalf("parse Lean constant %q=%q: %v", name, m[1], err)
	}
	return v
}

// TestFormalCoroRootChain_SpecSyncWithLean ties Lean 4 constants in
// verify/lean/CoroRootChain.lean to real runtime/gc ABI descriptors and host
// CoroFrameHeader layout so formal proofs and Go lowering cannot drift apart.
func TestFormalCoroRootChain_SpecSyncWithLean(t *testing.T) {
	leanPath := filepath.Join("..", "..", "verify", "lean", "CoroRootChain.lean")
	raw, err := os.ReadFile(leanPath)
	if err != nil {
		t.Fatalf("read %s: %v", leanPath, err)
	}
	src := string(raw)

	leanChildOff := parseLeanNatConst(t, src, "frameHeaderChildOffset")
	leanResMax := parseLeanNatConst(t, src, "resumeUnmanagedParamMaxIdx")
	leanUnwMax := parseLeanNatConst(t, src, "resumeUnwindUnmanagedParamMaxIdx")

	for _, tc := range []struct {
		name     string
		ws, addr int64
	}{
		{"lp64", 8, 8},
		{"wasm32", 8, 4},
		{"ilp32", 4, 4},
	} {
		abi := gc.CoroFrameABIForTarget(tc.ws, tc.addr)
		if abi.ChildOffset != leanChildOff {
			t.Fatalf("%s CoroFrameABI.ChildOffset=%d != Lean frameHeaderChildOffset=%d",
				tc.name, abi.ChildOffset, leanChildOff)
		}
	}
	if hostOff := int64(unsafe.Offsetof(gc.CoroFrameHeader{}.Child)); hostOff != leanChildOff {
		t.Fatalf("host CoroFrameHeader.Child offset=%d != Lean frameHeaderChildOffset=%d",
			hostOff, leanChildOff)
	}
	// $resume(tls=p0, frame=p1, retOut=p2) and $resumeUnwind(tls=p0, frame=p1, st=p2).
	if leanResMax != 2 || leanUnwMax != 1 {
		t.Fatalf("unexpected Lean unmanaged param bounds: resume=%d unwind=%d, want 2/1",
			leanResMax, leanUnwMax)
	}
}

func isNonSafepointLIRCall(v *lir.Value) bool {
	if v.Op != lir.OpCall {
		return false
	}
	switch v.AuxSym {
	case "runtime.gcPop", "runtime.tlsPtr", "runtime.coroFreeFrame", "runtime.rtFreeCoroChain",
		"runtime.keepAlive", "runtime.gcWriteBarrier", "runtime.gcWriteBarrierRange":
		return true
	}
	return false
}

// verifyResumeRetOutNoPostWriteSafepoint checks on a real lowered $resume *lir.Func
// that NO GC safepoint (allocating call, user call, or indirect call) is reachable
// after any store through retOut (p2) before BlockRet.
func verifyResumeRetOutNoPostWriteSafepoint(fn *lir.Func) error {
	if fn == nil || fn.NumBlocks() == 0 {
		return fmt.Errorf("empty LIR function")
	}
	// Find p2 (retOut) param and compute forward derived-pointer set.
	p2 := ssa.NoValue
	b0 := fn.Block(0)
	for vi := range b0.NumValues() {
		v := b0.Value(vi)
		if v.Op == lir.OpParam && v.AuxInt == 2 {
			p2 = v.ID
			break
		}
	}
	if p2 == ssa.NoValue {
		return nil
	}

	derived := map[ssa.ValueID]bool{p2: true}
	changed := true
	for changed {
		changed = false
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if derived[v.ID] {
					continue
				}
				switch v.Op {
				case lir.OpFieldPtr, lir.OpGEP, lir.OpBitCast:
					if v.NumArgs() > 0 && derived[v.ArgID(0)] {
						derived[v.ID] = true
						changed = true
					}
				case lir.OpPhi:
					for ai := range v.NumArgs() {
						if derived[v.ArgID(ai)] {
							derived[v.ID] = true
							changed = true
							break
						}
					}
				}
			}
		}
	}

	// Locate every store / memmove / memset writing through a retOut-derived address.
	type writeSite struct {
		blk ssa.BlockID
		pos int
		vid ssa.ValueID
	}
	var writes []writeSite
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if (v.Op == lir.OpStore || v.Op == lir.OpMemmove || v.Op == lir.OpMemset) &&
				v.NumArgs() > 0 && derived[v.ArgID(0)] {
				writes = append(writes, writeSite{blk: bid, pos: vi, vid: v.ID})
			}
		}
	}

	// For every retOut write, verify zero safepoints occur later in the same block
	// or in any forward-reachable successor block up to BlockRet.
	for _, ws := range writes {
		b := fn.Block(ws.blk)
		for vi := ws.pos + 1; vi < b.NumValues(); vi++ {
			v := b.Value(vi)
			if (v.Op == lir.OpCall || v.Op == lir.OpCallIndirect) && !isNonSafepointLIRCall(v) {
				return fmt.Errorf("%s b%d: forbidden post-retOut-write safepoint %s (%s) after store %s",
					fn.Spec.Sym, ws.blk, v.ID, v.AuxSym, ws.vid)
			}
		}
		visited := make([]bool, fn.NumBlocks())
		queue := make([]ssa.BlockID, 0, 4)
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if !visited[s] {
				visited[s] = true
				queue = append(queue, s)
			}
		}
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			cb := fn.Block(cur)
			for vi := range cb.NumValues() {
				v := cb.Value(vi)
				if (v.Op == lir.OpCall || v.Op == lir.OpCallIndirect) && !isNonSafepointLIRCall(v) {
					return fmt.Errorf("%s b%d: forbidden post-retOut-write safepoint %s (%s) reachable from store %s in b%d",
						fn.Spec.Sym, cur, v.ID, v.AuxSym, ws.vid, ws.blk)
				}
			}
			for si := range cb.NumSuccs() {
				s := cb.Succ(si)
				if !visited[s] {
					visited[s] = true
					queue = append(queue, s)
				}
			}
		}
	}
	return nil
}

// verifyResumeHasShadowRootSpill checks that a lowered *lir.Func pushes a GC
// shadow frame and spills at least one live pointer into a shadow slot before
// the given safepoint call symbol (or OpCallIndirect when sym == "").
func verifyResumeHasShadowRootSpill(fn *lir.Func, wantCallSym string) error {
	var shadowFrame ssa.ValueID
	hasPush := false
	hasSpill := false
	hasCall := false
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpStackAlloc && v.AuxSym == "gc_shadow_frame" {
				shadowFrame = v.ID
			}
			if v.Op == lir.OpCall && strings.HasPrefix(v.AuxSym, "runtime.gcPush") {
				hasPush = true
			}
			if (wantCallSym == "" && v.Op == lir.OpCallIndirect) ||
				(wantCallSym != "" && v.Op == lir.OpCall && v.AuxSym == wantCallSym) {
				hasCall = true
			}
		}
	}
	if !hasCall {
		return fmt.Errorf("%s: missing expected safepoint call %q", fn.Spec.Sym, wantCallSym)
	}
	if shadowFrame == ssa.NoValue || !hasPush {
		return fmt.Errorf("%s: missing GC shadow frame / gcPush for live heap root across safepoint", fn.Spec.Sym)
	}
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpStore && v.NumArgs() == 2 {
				dst := fn.Value(v.ArgID(0))
				if dst.Op == lir.OpFieldPtr && dst.NumArgs() == 1 && dst.ArgID(0) == shadowFrame && dst.AuxInt >= 16 {
					hasSpill = true
				}
			}
		}
	}
	if !hasSpill {
		return fmt.Errorf("%s: shadow frame allocated but no live heap root spilled into slots", fn.Spec.Sym)
	}
	return nil
}

func lowerCoroTestPkg(t *testing.T, src *goir.Package, sums []goir.FuncSummary) *lir.CGU {
	t.Helper()
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: src.PkgPath(),
		Funcs:   sums,
	}}, [32]byte{7})
	coroPkg, err := coro.Lower(src, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if !cgu.IsFrozen() {
		t.Fatal("lower.Run must return a frozen CGU")
	}
	return cgu
}

// TestFormalCoroRootChain_ZeroShadowFrameForWrapperResume verifies that
// suspend-only wrapper $resume functions emit ZERO gcPush*/gcPop calls, ZERO
// entry OpMemset for non-pointer transient retSlots, and ZERO runtime.coroSuspend
// calls, while $resumeUnwind omits unmanaged p0/p1/frame.Child roots.
func TestFormalCoroRootChain_ZeroShadowFrameForWrapperResume(t *testing.T) {
	pkg := goir.NewPackage("formal.coro.wrap", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	innerSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("formal.coro.wrap.inner", innerSig)
	symInner := pkg.InternSymbol("formal.coro.wrap.inner")

	cleanSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("formal.coro.wrap.cleanup", cleanSig)
	symCleanup := pkg.InternSymbol("formal.coro.wrap.cleanup")

	// 1. wrapRecv(ch) int64 { return <-ch }
	fb1 := pkg.NewFuncBuilder("formal.coro.wrap.WrapRecv", innerSig)
	b0 := fb1.NewBlock()
	r1, _ := b0.AddMemOp(goir.OpChanRecv, fb1.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb1.Param(0))
	b0.Set(goir.Ret(r1[0].ID()))
	pkg.AddFunc(fb1)

	// 2. outerWrap(cond, ch) int64 { if cond { return inner(ch) }; return outerWrap(false, ch) }
	outerSig := pkg.AddFuncType([]goir.TypeID{boolT, uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	symOuter := pkg.InternSymbol("formal.coro.wrap.OuterWrap")
	fb2 := pkg.NewFuncBuilder("formal.coro.wrap.OuterWrap", outerSig)
	ob0, obLeaf, obRec := fb2.NewBlock(), fb2.NewBlock(), fb2.NewBlock()
	ob0.Set(goir.If(fb2.Param(0), obLeaf.BlockID(), obRec.BlockID()))
	ri, _ := obLeaf.AddCall(fb2.InitMem(), symInner, []goir.TypeID{i64}, fb2.Param(1))
	obLeaf.Set(goir.Ret(ri[0].ID()))
	cFalse := obRec.AddConstInt(boolT, 0)
	rr, _ := obRec.AddCall(fb2.InitMem(), symOuter, []goir.TypeID{i64}, cFalse.ID(), fb2.Param(1))
	obRec.Set(goir.Ret(rr[0].ID()))
	pkg.AddFunc(fb2)

	// 3. wrapWithDefer(ch) int64 { defer cleanup(); return <-ch }
	fb3 := pkg.NewFuncBuilder("formal.coro.wrap.WrapDefer", innerSig)
	db0 := fb3.NewBlock()
	_, dm1 := db0.AddMemOp(goir.OpDeferPush, fb3.InitMem(), 0, symCleanup, 0, nil)
	dr, dm2 := db0.AddMemOp(goir.OpChanRecv, dm1.ID(), 0, 0, 0, []goir.TypeID{i64}, fb3.Param(0))
	_, _ = db0.AddMemOp(goir.OpDeferRun, dm2.ID(), 0, 0, 0, nil)
	db0.Set(goir.Ret(dr[0].ID()))
	pkg.AddFunc(fb3)

	cgu := lowerCoroTestPkg(t, pkg, []goir.FuncSummary{
		{Sym: "formal.coro.wrap.inner", LocalSuspend: true, LocalSafepoint: true},
		{Sym: "formal.coro.wrap.cleanup", LocalSafepoint: true},
		{Sym: "formal.coro.wrap.WrapRecv", LocalSuspend: true, LocalSafepoint: true},
		{Sym: "formal.coro.wrap.OuterWrap", LocalSuspend: true, LocalSafepoint: true},
		{Sym: "formal.coro.wrap.WrapDefer", LocalSuspend: true, LocalSafepoint: true},
	})

	for _, sym := range []string{"formal.coro.wrap.WrapRecv$resume", "formal.coro.wrap.OuterWrap$resume"} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing lowered %s", sym)
		}
		if got := countCallPrefix(fn, "runtime.gcPush"); got != 0 {
			t.Fatalf("%s must emit 0 runtime.gcPush* calls (unmanaged ptrs only), got %d",
				sym, got)
		}
		if got := countLIRCalls(fn, "runtime.gcPop"); got != 0 {
			t.Fatalf("%s must emit 0 runtime.gcPop calls, got %d", sym, got)
		}
		if got := countLIROp(fn, lir.OpMemset); got != 0 {
			t.Fatalf("%s must skip entry OpMemset for non-pointer transient retSlot, got %d",
				sym, got)
		}
		if got := countLIRCalls(fn, "runtime.coroSuspend"); got != 0 {
			t.Fatalf("%s must emit 0 runtime.coroSuspend calls, got %d", sym, got)
		}
		if err := verifyResumeRetOutNoPostWriteSafepoint(fn); err != nil {
			t.Fatalf("%s failed post-write safepoint verifier: %v", sym, err)
		}
	}

	// Initial entry WrapRecv also emits 0 runtime.coroSuspend calls (header/TLS already stored).
	if fnInit := cgu.Func("formal.coro.wrap.WrapRecv"); fnInit != nil {
		if got := countLIRCalls(fnInit, "runtime.coroSuspend"); got != 0 {
			t.Fatalf("WrapRecv initial entry must emit 0 runtime.coroSuspend calls, got %d",
				got)
		}
	}

	// WrapDefer$resumeUnwind only needs at most 1 root (st), never p0/p1/frame.Child.
	if unw := cgu.Func("formal.coro.wrap.WrapDefer$resumeUnwind"); unw != nil {
		if got := countLIRCalls(unw, "runtime.gcPush2") + countLIRCalls(unw, "runtime.gcPush3") +
			countLIRCalls(unw, "runtime.gcPush4") + countLIRCalls(unw, "runtime.gcPushN"); got != 0 {
			t.Fatalf("WrapDefer$resumeUnwind must not spill unmanaged p0/p1/frame.Child (got %d multi-slot pushes)",
				got)
		}
	}
}

// TestFormalCoroRootChain_RetOutNoPostWriteSafepointAndMutants verifies real
// pointer/struct/slice/interface-returning $resume functions and proves our
// real-LIR verifiers catch BOTH:
//  1. A synthetic safepoint injected after a *retOut store before BlockRet; and
//  2. Dropping shadow-stack rooting for a genuine live Go GC-heap pointer.
func TestFormalCoroRootChain_RetOutNoPostWriteSafepointAndMutants(t *testing.T) {
	pkg := goir.NewPackage("formal.coro.ret", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	ptrI64 := pkg.AddPointerType(i64)
	slicePtr := pkg.AddSliceType(ptrI64)
	anyT := pkg.AddInterfaceType("any", nil)
	pairT := pkg.AddStructType("formal.coro.ret.Pair", []goir.FieldDesc{
		{Name: "P", TypeID: ptrI64},
		{Name: "N", TypeID: i64},
	})

	// 1. RetPtr(ch) *int64
	fbPtr := pkg.NewFuncBuilder("formal.coro.ret.RetPtr",
		pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{ptrI64}, directive.CallConvGo, false))
	pb0 := fbPtr.NewBlock()
	pr, _ := pb0.AddMemOp(goir.OpChanRecv, fbPtr.InitMem(), 0, 0, 0, []goir.TypeID{ptrI64}, fbPtr.Param(0))
	pb0.Set(goir.Ret(pr[0].ID()))
	pkg.AddFunc(fbPtr)

	// 2. RetPair(ch) Pair
	fbPair := pkg.NewFuncBuilder("formal.coro.ret.RetPair",
		pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{pairT}, directive.CallConvGo, false))
	sb0 := fbPair.NewBlock()
	sr, _ := sb0.AddMemOp(goir.OpChanRecv, fbPair.InitMem(), 0, 0, 0, []goir.TypeID{pairT}, fbPair.Param(0))
	sb0.Set(goir.Ret(sr[0].ID()))
	pkg.AddFunc(fbPair)

	// 3. RetSlice(ch) []*int64
	fbSl := pkg.NewFuncBuilder("formal.coro.ret.RetSlice",
		pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{slicePtr}, directive.CallConvGo, false))
	slb0 := fbSl.NewBlock()
	slr, _ := slb0.AddMemOp(goir.OpChanRecv, fbSl.InitMem(), 0, 0, 0, []goir.TypeID{slicePtr}, fbSl.Param(0))
	slb0.Set(goir.Ret(slr[0].ID()))
	pkg.AddFunc(fbSl)

	// 4. RetAny(ch) any
	fbAny := pkg.NewFuncBuilder("formal.coro.ret.RetAny",
		pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{anyT}, directive.CallConvGo, false))
	ab0 := fbAny.NewBlock()
	ar, _ := ab0.AddMemOp(goir.OpChanRecv, fbAny.InitMem(), 0, 0, 0, []goir.TypeID{anyT}, fbAny.Param(0))
	ab0.Set(goir.Ret(ar[0].ID()))
	pkg.AddFunc(fbAny)

	// 5. RetMulti(ch) (*int64, bool)
	fbMul := pkg.NewFuncBuilder("formal.coro.ret.RetMulti",
		pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{ptrI64, boolT}, directive.CallConvGo, false))
	mb0 := fbMul.NewBlock()
	mr, _ := mb0.AddMemOp(goir.OpChanRecv, fbMul.InitMem(), 0, 0, 0, []goir.TypeID{ptrI64, boolT}, fbMul.Param(0))
	mb0.Set(goir.Ret(mr[0].ID(), mr[1].ID()))
	pkg.AddFunc(fbMul)

	// 6. KeepHeapPtrAcrossSecondSuspend(ch, p *int64) int64:
	//    Site 1 suspends, then Site 2 suspends while genuine GC-heap pointer p stays live!
	fbLive := pkg.NewFuncBuilder("formal.coro.ret.LiveHeapPtr",
		pkg.AddFuncType([]goir.TypeID{uptr, ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false))
	lb0 := fbLive.NewBlock()
	lr1, lm1 := lb0.AddMemOp(goir.OpChanRecv, fbLive.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fbLive.Param(0))
	lr2, lm2 := lb0.AddMemOp(goir.OpChanRecv, lm1.ID(), 0, 0, 0, []goir.TypeID{i64}, fbLive.Param(0))
	lvp, _ := lb0.AddMemOp(goir.OpLoad, lm2.ID(), 0, 0, 0, []goir.TypeID{i64}, fbLive.Param(1))
	s1 := lb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, lr1[0].ID(), lr2[0].ID())
	lb0.Set(goir.Ret(lb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), lvp[0].ID()).ID()))
	pkg.AddFunc(fbLive)

	cgu := lowerCoroTestPkg(t, pkg, []goir.FuncSummary{
		{Sym: "formal.coro.ret.RetPtr", LocalSuspend: true, LocalSafepoint: true},
		{Sym: "formal.coro.ret.RetPair", LocalSuspend: true, LocalSafepoint: true},
		{Sym: "formal.coro.ret.RetSlice", LocalSuspend: true, LocalSafepoint: true},
		{Sym: "formal.coro.ret.RetAny", LocalSuspend: true, LocalSafepoint: true},
		{Sym: "formal.coro.ret.RetMulti", LocalSuspend: true, LocalSafepoint: true},
		{Sym: "formal.coro.ret.LiveHeapPtr", LocalSuspend: true, LocalSafepoint: true},
	})

	for _, sym := range []string{
		"formal.coro.ret.RetPtr$resume",
		"formal.coro.ret.RetPair$resume",
		"formal.coro.ret.RetSlice$resume",
		"formal.coro.ret.RetAny$resume",
		"formal.coro.ret.RetMulti$resume",
		"formal.coro.ret.LiveHeapPtr$resume",
	} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing %s", sym)
		}
		if err := verifyResumeRetOutNoPostWriteSafepoint(fn); err != nil {
			t.Fatalf("real artifact %s failed retOut verifier: %v", sym, err)
		}
		if err := verifyLIRShadowFrameBalance(fn, nil); err != nil {
			t.Fatalf("real artifact %s failed shadow frame balance: %v", sym, err)
		}
	}

	// Genuine live GC-heap pointer (p *int64) across second suspend MUST stay rooted!
	liveRes := cgu.Func("formal.coro.ret.LiveHeapPtr$resume")
	if err := verifyResumeHasShadowRootSpill(liveRes, "runtime.chanrecvGo"); err != nil {
		t.Fatalf("LiveHeapPtr$resume failed genuine heap-root preservation: %v", err)
	}

	// Negative Mutant 1: synthetic resume func with a safepoint AFTER *retOut store.
	t.Run("Mutant_InjectPostWriteSafepointRejected", func(t *testing.T) {
		mutCGU := lir.NewCGU("mutant.coro.ret", 8)
		voidT := mutCGU.AddType(lir.PhysVoid, 0, 1)
		ptrT := mutCGU.AddType(lir.PhysPtr, 8, 8)
		i32T := mutCGU.AddType(lir.PhysI32, 4, 4)
		mutFn := mutCGU.AddFunc(lir.FuncSpec{
			Sym: "mutant.coro.ret.RetPtr$resume",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}},
				Results: []lir.TypeID{i32T},
			},
		})
		b0 := mutFn.AddBlock()
		arg0 := mutFn.AddValue(b0, lir.OpParam, ptrT, 0, "")
		_ = mutFn.AddValue(b0, lir.OpParam, ptrT, 1, "")
		retOut := mutFn.AddValue(b0, lir.OpParam, ptrT, 2, "")
		_ = mutFn.AddValue(b0, lir.OpStore, voidT, 0, "", retOut, arg0)
		// Inject a forbidden allocating safepoint right after the *retOut store!
		_ = mutFn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcAllocNoScan")
		done := mutFn.AddValue(b0, lir.OpConstInt, i32T, 0, "")
		mutFn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{done}, nil)
		if err := verifyResumeRetOutNoPostWriteSafepoint(mutFn); err == nil {
			t.Fatal("negative mutant failed: post-retOut-write safepoint was NOT rejected by verifier!")
		}
	})

	// Negative Mutant 2: synthetic resume func omitting gcPush* before chanrecvGo.
	t.Run("Mutant_DroppedHeapRootPushRejected", func(t *testing.T) {
		mutCGU := lir.NewCGU("mutant.coro.root", 8)
		voidT := mutCGU.AddType(lir.PhysVoid, 0, 1)
		ptrT := mutCGU.AddType(lir.PhysPtr, 8, 8)
		i32T := mutCGU.AddType(lir.PhysI32, 4, 4)
		mutFn := mutCGU.AddFunc(lir.FuncSpec{
			Sym: "mutant.coro.root.LiveHeapPtr$resume",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}},
				Results: []lir.TypeID{i32T},
			},
		})
		b0 := mutFn.AddBlock()
		arg0 := mutFn.AddValue(b0, lir.OpParam, ptrT, 0, "")
		sf := mutFn.AddValue(b0, lir.OpStackAlloc, ptrT, 24, "gc_shadow_frame")
		slot := mutFn.AddValue(b0, lir.OpFieldPtr, ptrT, 16, "", sf)
		_ = mutFn.AddValue(b0, lir.OpStore, voidT, 0, "", slot, arg0)
		_ = mutFn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.keepAlive", sf)
		_ = mutFn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.chanrecvGo", arg0)
		done := mutFn.AddValue(b0, lir.OpConstInt, i32T, 0, "")
		mutFn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{done}, nil)
		if err := verifyResumeHasShadowRootSpill(mutFn, "runtime.chanrecvGo"); err == nil {
			t.Fatal("negative mutant failed: omitted GC-heap root push was NOT rejected by verifier!")
		}
	})
}

// TestLowerCoroRecoverLayoutAndOver64KRetSlot verifies:
//  1. Trailing zero-sized multi-result (int64, struct{}) emits a 16-byte recovery
//     OpMemset (matching goir.MultiResultLayout / buildStructRecord) rather than 8.
//  2. Non-pointer transient retSlot of 65536 bytes (> goir.CoroMaxEncodedRetBytes)
//     does NOT elide entry OpMemset.
//  3. Named result recovery in $resume emits rtWrapRecoveredSuspend,
//     rtWrapAddNamedResult, and OpMemmove from the frame's named slot into retOut.
func TestLowerCoroRecoverLayoutAndOver64KRetSlot(t *testing.T) {
	pkg := goir.NewPackage("formal.coro.layout", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	emptyStruct := pkg.AddStructType("formal.coro.layout.Empty", nil)
	arr8K := pkg.AddArrayType(i64, 8192) // 65536B > CoroMaxEncodedRetBytes (65535)

	cleanSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("formal.coro.layout.clean", cleanSig)
	symClean := pkg.InternSymbol("formal.coro.layout.clean")

	bigCalleeSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{arr8K}, directive.CallConvGo, false)
	pkg.NewFunc("formal.coro.layout.bigCallee", bigCalleeSig)
	symBigCallee := pkg.InternSymbol("formal.coro.layout.bigCallee")

	// 1. Named + trailing zero-sized result: (res int64, _ struct{}) with defer.
	trailSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64, emptyStruct}, directive.CallConvGo, false)
	fb1 := pkg.NewFuncBuilder("formal.coro.layout.TrailNamed", trailSig)
	b0 := fb1.NewBlock()
	rSlot, m0 := b0.AddMemOp(goir.OpAlloc, fb1.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	fb1.SetResultSlots([]ssa.ValueID{rSlot[0].ID(), ssa.NoValue})
	_, m1 := b0.AddMemOp(goir.OpDeferPush, m0.ID(), 0, symClean, 0, nil)
	r, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, fb1.Param(0))
	_, m3 := b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, rSlot[0].ID(), r[0].ID())
	_, m4 := b0.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil)
	rv, _ := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, rSlot[0].ID())
	z := b0.AddOp(goir.OpConstZero, emptyStruct, ssa.NoValue, 0, 0, 0)
	b0.Set(goir.Ret(rv[0].ID(), z.ID()))
	pkg.AddFunc(fb1)

	// 2. Caller receiving a 65536-byte non-pointer transient retSlot.
	callerSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{arr8K}, directive.CallConvGo, false)
	fb2 := pkg.NewFuncBuilder("formal.coro.layout.CallBig64K", callerSig)
	cb0 := fb2.NewBlock()
	bigRes, _ := cb0.AddCall(fb2.InitMem(), symBigCallee, []goir.TypeID{arr8K}, fb2.Param(0))
	cb0.Set(goir.Ret(bigRes[0].ID()))
	pkg.AddFunc(fb2)

	cgu := lowerCoroTestPkg(t, pkg, []goir.FuncSummary{
		{Sym: "formal.coro.layout.clean", LocalSafepoint: true},
		{Sym: "formal.coro.layout.bigCallee", LocalSuspend: true, LocalSafepoint: true},
		{Sym: "formal.coro.layout.TrailNamed", LocalSuspend: true, LocalSafepoint: true},
		{Sym: "formal.coro.layout.CallBig64K", LocalSuspend: true, LocalSafepoint: true},
	})

	trailFn := cgu.Func("formal.coro.layout.TrailNamed$resume")
	if trailFn == nil {
		t.Fatal("missing TrailNamed$resume")
	}
	foundMemset16 := false
	foundWrap := false
	foundAddNamed := false
	foundMemmove8 := false
	for bi := range trailFn.NumBlocks() {
		b := trailFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := trailFn.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpCall:
				if v.AuxSym == "runtime.rtWrapRecoveredSuspend" {
					foundWrap = true
				}
				if v.AuxSym == "runtime.rtWrapAddNamedResult" {
					foundAddNamed = true
				}
			case lir.OpMemset:
				if v.NumArgs() >= 3 && trailFn.Value(v.ArgID(2)).Op == lir.OpConstInt && trailFn.Value(v.ArgID(2)).AuxInt == 16 {
					foundMemset16 = true
				}
			case lir.OpMemmove:
				if v.NumArgs() >= 3 && trailFn.Value(v.ArgID(2)).Op == lir.OpConstInt && trailFn.Value(v.ArgID(2)).AuxInt == 8 {
					foundMemmove8 = true
				}
			}
		}
	}
	if !foundMemset16 || !foundWrap || !foundAddNamed || !foundMemmove8 {
		t.Fatalf("TrailNamed$resume missing expected recover lowering: memset16=%v wrap=%v addNamed=%v memmove8=%v",
			foundMemset16, foundWrap, foundAddNamed, foundMemmove8)
	}
	if err := verifyResumeRetOutNoPostWriteSafepoint(trailFn); err != nil {
		t.Fatalf("TrailNamed$resume post-write safepoint check failed: %v", err)
	}

	callBigFn := cgu.Func("formal.coro.layout.CallBig64K$resume")
	if callBigFn == nil {
		t.Fatal("missing CallBig64K$resume")
	}
	foundMemset64K := false
	for bi := range callBigFn.NumBlocks() {
		b := callBigFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := callBigFn.Value(b.ValueID(vi))
			if v.Op == lir.OpMemset && v.NumArgs() >= 3 && callBigFn.Value(v.ArgID(2)).Op == lir.OpConstInt && callBigFn.Value(v.ArgID(2)).AuxInt == 65536 {
				foundMemset64K = true
			}
		}
	}
	if !foundMemset64K {
		t.Fatal("CallBig64K$resume wrongly elided entry OpMemset for 65536-byte (>65535) transient retSlot")
	}
}
