package gcshadow_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// verifyShadowBalance performs a complete CFG LIFO frame-identity balance check
// over postFn (matching defer_formal_test.go's verifyLIRShadowFrameBalance).
func verifyShadowBalance(t *testing.T, fn *lir.Func, rootedCalls map[string]bool) {
	t.Helper()
	inStack := make([][]ssa.ValueID, fn.NumBlocks())
	visited := make([]bool, fn.NumBlocks())
	entry := fn.EntryBlock()
	visited[entry] = true
	queue := []ssa.BlockID{entry}
	for head := 0; head < len(queue); head++ {
		bid := queue[head]
		b := fn.Block(bid)
		stack := slices.Clone(inStack[bid])
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpCall, lir.OpCallIndirect:
				switch {
				case strings.HasPrefix(v.AuxSym, "runtime.gcPush"):
					if v.NumArgs() != 2 {
						t.Fatalf("%s %s: %s args=%d, want 2", fn.Spec.Sym, bid, v.AuxSym, v.NumArgs())
					}
					stack = append(stack, v.ArgID(1))
				case v.AuxSym == "runtime.gcPop":
					if v.NumArgs() != 2 {
						t.Fatalf("%s %s: gcPop args=%d, want 2", fn.Spec.Sym, bid, v.NumArgs())
					}
					if len(stack) == 0 || stack[len(stack)-1] != v.ArgID(1) {
						t.Fatalf("%s %s: gcPop LIFO mismatch (stack=%v, pop=%s)", fn.Spec.Sym, bid, stack, v.ArgID(1))
					}
					stack = stack[:len(stack)-1]
				default:
					if rootedCalls[v.AuxSym] && len(stack) == 0 {
						t.Fatalf("%s %s: rooted call %s ran without shadow frame", fn.Spec.Sym, bid, v.AuxSym)
					}
				}
			case lir.OpResume:
				if len(stack) != 0 {
					t.Fatalf("%s %s: OpResume leaked shadow frame %v", fn.Spec.Sym, bid, stack)
				}
			}
		}
		if b.Kind() == lir.BlockRet && len(stack) != 0 {
			t.Fatalf("%s %s: BlockRet leaked shadow frame %v", fn.Spec.Sym, bid, stack)
		}
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if !visited[succ] {
				visited[succ] = true
				inStack[succ] = slices.Clone(stack)
				queue = append(queue, succ)
			} else if !slices.Equal(inStack[succ], stack) {
				t.Fatalf("%s %s->%s: shadow stack mismatch %v vs %v", fn.Spec.Sym, bid, succ, stack, inStack[succ])
			}
		}
	}
}

func blockHasCall(fn *lir.Func, bid ssa.BlockID, symPrefix string) bool {
	b := fn.Block(bid)
	for vi := range b.NumValues() {
		v := b.Value(vi)
		if v.Op == lir.OpCall && strings.HasPrefix(v.AuxSym, symPrefix) {
			return true
		}
	}
	return false
}

// TestApplyMultiRegionShrinkWrapMapAssignPattern builds a realistic
// mapassign_fast64-shaped CFG with cold panic/fatal traps, a cold growToSmall
// branch, a cold growToTable branch, and a cold full-table loop (with preheader
// back-edge and exclusive StackRange), verifying that the entire hot fast path
// executes ZERO tlsPtr, ZERO gcPush/gcPop, and ZERO cold-range zeroing.
func TestApplyMultiRegionShrinkWrapMapAssignPattern(t *testing.T) {
	cgu := lir.NewCGU("example.com/mapassign_mr", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/mapassign_mr.Assign",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}, {TypeID: i1T}, {TypeID: i1T}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bNil := fn.AddBlock()
	bCheckW := fn.AddBlock()
	bFatal := fn.AddBlock()
	bAfterHash := fn.AddBlock()
	bGrowSmall := fn.AddBlock()
	bDirLen := fn.AddBlock()
	bSmall := fn.AddBlock()
	bGrowTable := fn.AddBlock()
	bSmallDone := fn.AddBlock()
	bFullLoop := fn.AddBlock()
	bFullRet := fn.AddBlock()

	mPtr := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "m")
	cNil := fn.AddValue(b0, lir.OpParam, i1T, 1, "cNil")
	cWriting := fn.AddValue(b0, lir.OpParam, i1T, 2, "cWriting")
	cNeedSmall := fn.AddValue(b0, lir.OpParam, i1T, 3, "cNeedSmall")
	cIsSmall := fn.AddValue(b0, lir.OpParam, i1T, 4, "cIsSmall")
	cNeedGrow := fn.AddValue(b0, lir.OpParam, i1T, 5, "cNeedGrow")

	// Exclusive StackRange used ONLY inside bFullLoop (non-reenterable region).
	fullSlot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 16, "full_only_slot")
	// Shared StackRange used on hot spine AND inside cold regions (must stay in b0).
	sharedSlot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 16, "shared_slot")
	_ = fn.AddValue(b0, lir.OpStore, ty.VoidT, 8, "", sharedSlot, mPtr)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cNil}, []ssa.BlockID{bNil, bCheckW})

	// Cold nil panic trap (unreachable).
	pPanic := fn.AddValue(bNil, lir.OpCall, ty.VoidT, 0, "runtime.gopanic", mPtr)
	fn.SetBlock(bNil, lir.BlockUnreachable, nil, nil)

	fn.SetBlock(bCheckW, lir.BlockIf, []ssa.ValueID{cWriting}, []ssa.BlockID{bFatal, bAfterHash})

	// Cold maps.fatal trap (even with synthetic BlockPlain fallthrough!).
	pFatal := fn.AddValue(bFatal, lir.OpCall, ty.VoidT, 0, "internal/runtime/maps.fatal", mPtr)
	fn.SetBlock(bFatal, lir.BlockPlain, nil, []ssa.BlockID{bAfterHash})

	fn.SetBlock(bAfterHash, lir.BlockIf, []ssa.ValueID{cNeedSmall}, []ssa.BlockID{bGrowSmall, bDirLen})

	// Cold Region 1: growToSmall.
	spSmall := fn.AddValue(bGrowSmall, lir.OpCall, ty.VoidT, 0, "maps.growToSmall", mPtr)
	fn.SetBlock(bGrowSmall, lir.BlockPlain, nil, []ssa.BlockID{bDirLen})

	// Hot spine: check dirLen == 0 -> bSmall vs bFullLoop.
	fn.SetBlock(bDirLen, lir.BlockIf, []ssa.ValueID{cIsSmall}, []ssa.BlockID{bSmall, bFullLoop})

	// Hot spine: small map insert (no safepoint), cold bGrowTable if full.
	fn.SetBlock(bSmall, lir.BlockIf, []ssa.ValueID{cNeedGrow}, []ssa.BlockID{bGrowTable, bSmallDone})

	// Cold Region 2: growToTable.
	spTable := fn.AddValue(bGrowTable, lir.OpCall, ty.VoidT, 0, "maps.growToTable", mPtr)
	fn.SetBlock(bGrowTable, lir.BlockPlain, nil, []ssa.BlockID{bSmallDone})

	// Hot return.
	fn.SetBlock(bSmallDone, lir.BlockRet, []ssa.ValueID{mPtr}, nil)

	// Cold Region 3: full-table loop (bFullLoop is a loop header with 1 outside pred bDirLen!).
	_ = fn.AddValue(bFullLoop, lir.OpStore, ty.VoidT, 8, "", fullSlot, mPtr)
	spFull := fn.AddValue(bFullLoop, lir.OpCall, ty.VoidT, 0, "maps.grow", mPtr)
	fn.SetBlock(bFullLoop, lir.BlockIf, []ssa.ValueID{cNeedGrow}, []ssa.BlockID{bFullLoop, bFullRet})

	_ = fn.AddValue(bFullRet, lir.OpLoad, ty.PtrT, 8, "", fullSlot)
	fn.SetBlock(bFullRet, lir.BlockRet, []ssa.ValueID{mPtr}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots: map[ssa.ValueID]bool{mPtr: true},
			Safepoints: map[ssa.ValueID]bool{
				pPanic:  true,
				pFatal:  true,
				spSmall: true,
				spTable: true,
				spFull:  true,
			},
		},
		StackRanges: []gcshadow.StackRange{
			{Slot: fullSlot, Offset: 0, RTTISym: "rtti.full"},
			{Slot: sharedSlot, Offset: 0, RTTISym: "rtti.shared"},
		},
	}

	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	got := cgu.Funcs[0]
	verifyShadowBalance(t, got, map[string]bool{
		"maps.growToSmall": true,
		"maps.growToTable": true,
		"maps.grow":        true,
	})

	// Every block on the hot spine must have ZERO tlsPtr, ZERO gcPush*, ZERO gcPop!
	for _, hotBlk := range []ssa.BlockID{b0, bCheckW, bAfterHash, bDirLen, bSmall, bSmallDone} {
		for _, bad := range []string{"runtime.tlsPtr", "runtime.gcPush", "runtime.gcPop"} {
			if blockHasCall(got, hotBlk, bad) {
				t.Fatalf("hot spine block %s unexpectedly contains %s", hotBlk, bad)
			}
		}
	}

	// Verify 3 cold pushes (bGrowSmall, bGrowTable, bFullLoop preheader) and 3 region-local tlsPtr calls.
	if n := countCallSym(got, "runtime.gcPushN"); n != 3 {
		t.Fatalf("gcPushN count = %d, want 3 (one per disjoint cold region)", n)
	}
	if n := countCallSym(got, "runtime.tlsPtr"); n != 3 {
		t.Fatalf("tlsPtr count = %d, want 3 (region-local in cold regions)", n)
	}

	// Entry block b0 must zero ONLY sharedSlot (1 OpMemset), NOT fullSlot!
	b0Memsets := 0
	for vi := range got.Block(0).NumValues() {
		if got.Block(0).Value(vi).Op == lir.OpMemset {
			b0Memsets++
		}
	}
	if b0Memsets != 1 {
		t.Fatalf("b0 OpMemset count = %d, want 1 (fullSlot zeroing must be sunk into Region 3)", b0Memsets)
	}
}

func TestApplyTrapOnlyNoDeferElidesShadowFrameCompletely(t *testing.T) {
	cgu := lir.NewCGU("example.com/traponly", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/traponly.Check",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bTrap := fn.AddBlock()
	bOK := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
	cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bTrap, bOK})

	pPanic := fn.AddValue(bTrap, lir.OpCall, ty.VoidT, 0, "runtime.gopanic", p0)
	fn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)
	fn.SetBlock(bOK, lir.BlockRet, []ssa.ValueID{p0}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: map[ssa.ValueID]bool{pPanic: true},
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	got := cgu.Funcs[0]
	if countCallSym(got, "runtime.gcPush1") != 0 || countCallSym(got, "runtime.tlsPtr") != 0 {
		t.Fatalf("trap-only !HasDefer func unexpectedly emitted shadow frame push or tlsPtr")
	}
}

func TestApplyMultiRegionWithExistingTLSAndCrossRegionEdge(t *testing.T) {
	cgu := lir.NewCGU("example.com/crossreg", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	// Two disjoint cold regions where R1 can branch to R2's header, plus pre-existing tlsPtr calls.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/crossreg.Work",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bMid := fn.AddBlock()
	bR1 := fn.AddBlock()
	bR2 := fn.AddBlock()
	bRet := fn.AddBlock()

	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
	c1 := fn.AddValue(b0, lir.OpParam, i1T, 1, "c1")
	c2 := fn.AddValue(b0, lir.OpParam, i1T, 2, "c2")
	tls1 := fn.AddValue(b0, lir.OpCall, ty.PtrT, 0, "runtime.tlsPtr")
	fn.Value(tls1).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{c1}, []ssa.BlockID{bR1, bMid})

	fn.SetBlock(bMid, lir.BlockIf, []ssa.ValueID{c2}, []ssa.BlockID{bR2, bRet})

	sp1 := fn.AddValue(bR1, lir.OpCall, ty.VoidT, 0, "pkg.Cold1", tls1)
	fn.Value(sp1).AddFlags(lir.FlagNoUnwind)
	// Cross-region edge bR1 -> bR2 plus exit bR1 -> bRet!
	fn.SetBlock(bR1, lir.BlockIf, []ssa.ValueID{c2}, []ssa.BlockID{bR2, bRet})

	tls2 := fn.AddValue(bR2, lir.OpCall, ty.PtrT, 0, "runtime.tlsPtr")
	fn.Value(tls2).AddFlags(lir.FlagNoUnwind)
	sp2 := fn.AddValue(bR2, lir.OpCall, ty.VoidT, 0, "pkg.Cold2", tls2)
	fn.Value(sp2).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bR2, lir.BlockPlain, nil, []ssa.BlockID{bRet})

	fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{p0}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: map[ssa.ValueID]bool{sp1: true, sp2: true},
		},
		TLSCalls: []ssa.ValueID{tls1, tls2},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	got := cgu.Funcs[0]
	verifyShadowBalance(t, got, map[string]bool{"pkg.Cold1": true, "pkg.Cold2": true})
	// Single hoisted tlsPtr in b0 reused across both disjoint regions!
	if n := countCallSym(got, "runtime.tlsPtr"); n != 1 {
		t.Fatalf("tlsPtr count = %d, want 1", n)
	}
	if n := countCallSym(got, "runtime.gcPush1"); n != 2 {
		t.Fatalf("gcPush1 count = %d, want 2", n)
	}
}

func TestApplyMultiRegionFallbackOnMultiPredLoopHeader(t *testing.T) {
	cgu := lir.NewCGU("example.com/fallback", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	// Cold loop entered from TWO outside predecessors -> must fall back cleanly to single region.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/fallback.MultiPredLoop",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bA := fn.AddBlock()
	bB := fn.AddBlock()
	bLoop := fn.AddBlock()
	bRet := fn.AddBlock()

	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
	c1 := fn.AddValue(b0, lir.OpParam, i1T, 1, "c1")
	c2 := fn.AddValue(b0, lir.OpParam, i1T, 2, "c2")
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{c1}, []ssa.BlockID{bA, bB})
	fn.SetBlock(bA, lir.BlockIf, []ssa.ValueID{c2}, []ssa.BlockID{bLoop, bRet})
	fn.SetBlock(bB, lir.BlockIf, []ssa.ValueID{c2}, []ssa.BlockID{bLoop, bRet})
	sp := fn.AddValue(bLoop, lir.OpCall, ty.VoidT, 0, "pkg.Tick")
	fn.Value(sp).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{c1}, []ssa.BlockID{bLoop, bRet})
	fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{p0}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: map[ssa.ValueID]bool{sp: true},
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	got := cgu.Funcs[0]
	verifyShadowBalance(t, got, map[string]bool{"pkg.Tick": true})
	if n := countCallSym(got, "runtime.gcPush1"); n != 1 {
		t.Fatalf("fallback single-region gcPush1 count = %d, want 1", n)
	}
}

func TestAttachRuntimeInlineHooksManyWBsAndRelaxedPhase(t *testing.T) {
	cgu := lir.NewCGU("example.com/manywb", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/manywb.SixStores",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
	})
	b0 := fn.AddBlock()
	dst := fn.AddValue(b0, lir.OpParam, ptrT, 0, "dst")
	val := fn.AddValue(b0, lir.OpParam, ptrT, 1, "val")
	var wbs []ssa.ValueID
	for range 6 {
		wbs = append(wbs, fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", dst, val))
	}
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	if err := gcshadow.AttachRuntimeInlineHooks(cgu, 8); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks: %v", err)
	}
	for i, id := range wbs {
		if got := fn.Value(id).AuxSym; got != "__llgo.inline.gcWriteBarrier" {
			t.Fatalf("wb[%d] = %q, want inline wrapper (must not throttle >4 WBs)", i, got)
		}
	}
	wbFn := cgu.Func("__llgo.inline.gcWriteBarrier")
	if wbFn == nil || len(wbFn.Spec.Sig.Params) != 2 {
		t.Fatalf("inline gcWriteBarrier params = %v, want 2", wbFn)
	}
	sawPlainLoad, sawAtomicLoad, sawExpect := false, false, false
	b := wbFn.Block(0)
	for vi := range b.NumValues() {
		v := b.Value(vi)
		switch v.Op {
		case lir.OpLoad:
			sawPlainLoad = true
		case lir.OpAtomicLoad:
			sawAtomicLoad = true
		case lir.OpLLVMIntrinsic:
			if v.AuxSym == "llvm.expect.i1" {
				sawExpect = true
			}
		}
	}
	if !sawPlainLoad || sawAtomicLoad || !sawExpect {
		t.Fatalf("inline gcWriteBarrier ops: plainLoad=%v atomicLoad=%v expect=%v, want true false true",
			sawPlainLoad, sawAtomicLoad, sawExpect)
	}
}

func TestApplyMultiRegionEdgeCasesAndReenterableRange(t *testing.T) {
	t.Run("ReenterableRegionKeepsRangeZeroInEntry", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/reenter", 8)
		ty := newTestCGUTypes(cgu, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		// Outer spine loop wraps cold bCold: after bCold exits to bSpineLoop,
		// control can loop back into bCold (canReenter=true), so slot used only
		// inside bCold must stay zeroed in b0!
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/reenter.Work$resume",
			Linkage: lir.LinkInternal,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}},
				Results: []lir.TypeID{ty.PtrT},
			},
		})
		b0 := fn.AddBlock()
		bLoop := fn.AddBlock()
		bCold := fn.AddBlock()
		bNext := fn.AddBlock()
		bRet := fn.AddBlock()

		_ = fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "tls")
		p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 1, "p0")
		cCold := fn.AddValue(b0, lir.OpParam, i1T, 2, "cCold")
		cAgain := fn.AddValue(b0, lir.OpParam, i1T, 3, "cAgain")
		slot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 16, "reenter_slot")
		fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

		fn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{cCold}, []ssa.BlockID{bCold, bNext})

		_ = fn.AddValue(bCold, lir.OpStore, ty.VoidT, 8, "", slot, p0)
		sp := fn.AddValue(bCold, lir.OpCall, ty.VoidT, 0, "pkg.Slow")
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(bCold, lir.BlockPlain, nil, []ssa.BlockID{bNext})

		fn.SetBlock(bNext, lir.BlockIf, []ssa.ValueID{cAgain}, []ssa.BlockID{bLoop, bRet})
		fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{p0}, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p0: true},
				Safepoints: map[ssa.ValueID]bool{sp: true},
			},
			StackRanges: []gcshadow.StackRange{{Slot: slot, Offset: 0, RTTISym: "rtti.reenter"}},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		verifyShadowBalance(t, got, map[string]bool{"pkg.Slow": true})
		if countCallSym(got, "runtime.tlsPtr") != 0 {
			t.Fatalf("$resume must reuse Param(0) TLS, got %d tlsPtr calls", countCallSym(got, "runtime.tlsPtr"))
		}
		b0Memsets := 0
		for vi := range got.Block(0).NumValues() {
			if got.Block(0).Value(vi).Op == lir.OpMemset {
				b0Memsets++
			}
		}
		if b0Memsets != 1 {
			t.Fatalf("re-enterable region slot must remain zeroed in b0, got %d memsets", b0Memsets)
		}
	})

	t.Run("ManualPushPopSkipsMultiRegion", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/manual", 8)
		ty := newTestCGUTypes(cgu, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/manual.HasManual",
			Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}},
				Results: []lir.TypeID{ty.PtrT},
			},
		})
		b0 := fn.AddBlock()
		bCold := fn.AddBlock()
		bRet := fn.AddBlock()
		p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
		cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
		nested := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 24, "nested_sf")
		tls := fn.AddValue(b0, lir.OpCall, ty.PtrT, 0, "runtime.tlsPtr")
		fn.Value(tls).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bCold, bRet})

		p1 := fn.AddValue(bCold, lir.OpCall, ty.VoidT, 0, "runtime.gcPush1", tls, nested)
		fn.Value(p1).AddFlags(lir.FlagNoUnwind)
		sp := fn.AddValue(bCold, lir.OpCall, ty.VoidT, 0, "pkg.CallC")
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		p2 := fn.AddValue(bCold, lir.OpCall, ty.VoidT, 0, "runtime.gcPop", tls, nested)
		fn.Value(p2).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(bCold, lir.BlockPlain, nil, []ssa.BlockID{bRet})

		fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{p0}, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p0: true},
				Safepoints: map[ssa.ValueID]bool{sp: true},
			},
			TLSCalls: []ssa.ValueID{tls},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		verifyShadowBalance(t, cgu.Funcs[0], map[string]bool{"pkg.CallC": true})
	})

	t.Run("TrapOnlyWithTwoTLSCallsStillHoistsTLS", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/traptls", 8)
		ty := newTestCGUTypes(cgu, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/traptls.Check",
			Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}},
				Results: []lir.TypeID{ty.PtrT},
			},
		})
		b0 := fn.AddBlock()
		bTrap := fn.AddBlock()
		bOK := fn.AddBlock()
		p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
		cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
		t1 := fn.AddValue(b0, lir.OpCall, ty.PtrT, 0, "runtime.tlsPtr")
		fn.Value(t1).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bTrap, bOK})

		t2 := fn.AddValue(bTrap, lir.OpCall, ty.PtrT, 0, "runtime.tlsPtr")
		fn.Value(t2).AddFlags(lir.FlagNoUnwind)
		pPanic := fn.AddValue(bTrap, lir.OpCall, ty.VoidT, 0, "runtime.gopanic", t2)
		fn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)
		fn.SetBlock(bOK, lir.BlockRet, []ssa.ValueID{t1}, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p0: true},
				Safepoints: map[ssa.ValueID]bool{pPanic: true},
			},
			TLSCalls: []ssa.ValueID{t1, t2},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		got := cgu.Funcs[0]
		if countCallSym(got, "runtime.tlsPtr") != 1 || countCallSym(got, "runtime.gcPush1") != 0 {
			t.Fatalf("expected 1 hoisted tlsPtr and 0 gcPush1, got tls=%d push=%d",
				countCallSym(got, "runtime.tlsPtr"), countCallSym(got, "runtime.gcPush1"))
		}
	})

	t.Run("TightensPushPastColdLeadingNilCheckGuard", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/hotcold", 8)
		ty := newTestCGUTypes(cgu, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/hotcold.HotCold",
			Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}},
				Results: []lir.TypeID{ty.PtrT},
			},
		})
		b0 := fn.AddBlock()
		bGuard := fn.AddBlock()
		bTrap := fn.AddBlock()
		bAlloc := fn.AddBlock()
		bHot := fn.AddBlock()

		p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
		slow := fn.AddValue(b0, lir.OpParam, i1T, 1, "slow")
		isNil := fn.AddValue(b0, lir.OpParam, i1T, 2, "isNil")
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{slow}, []ssa.BlockID{bGuard, bHot})
		fn.SetBlock(bGuard, lir.BlockIf, []ssa.ValueID{isNil}, []ssa.BlockID{bTrap, bAlloc})

		zPtr := fn.AddValue(bTrap, lir.OpConstZero, ty.PtrT, 0, "")
		chk := fn.AddValue(bTrap, lir.OpCall, ty.VoidT, 0, "runtime.checkNil", zPtr)
		fn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)

		sp := fn.AddValue(bAlloc, lir.OpCall, ty.VoidT, 0, "runtime.gcAlloc", p0)
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(bAlloc, lir.BlockRet, []ssa.ValueID{p0}, nil)
		fn.SetBlock(bHot, lir.BlockRet, []ssa.ValueID{p0}, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p0: true},
				Safepoints: map[ssa.ValueID]bool{chk: true, sp: true},
			},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		verifyShadowBalance(t, got, map[string]bool{"runtime.gcAlloc": true})
		for _, bid := range []ssa.BlockID{b0, bGuard, bTrap, bHot} {
			for vi := range got.Block(bid).NumValues() {
				v := got.Block(bid).Value(vi)
				if v.Op == lir.OpCall && (v.AuxSym == "runtime.tlsPtr" || v.AuxSym == "runtime.gcPush1" || v.AuxSym == "runtime.gcPop") {
					t.Fatalf("block b%d must not emit %s after tightening push to bAlloc", bid, v.AuxSym)
				}
			}
		}
	})

	t.Run("ClimbsOutOfNestedColdLoopAndPreservesColdRangeZero", func(t *testing.T) {
		for _, withColdSlot := range []bool{false, true} {
			cgu := lir.NewCGU("example.com/nestedcold", 8)
			ty := newTestCGUTypes(cgu, 8)
			i1T := cgu.AddType(lir.PhysI1, 1, 1)

			fn := cgu.AddFunc(lir.FuncSpec{
				Sym:     "example.com/nestedcold.LoopAndSlot",
				Linkage: lir.LinkExternal,
				Sig: lir.FuncSig{
					Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}},
					Results: []lir.TypeID{ty.PtrT},
				},
			})
			b0 := fn.AddBlock()
			bColdHdr := fn.AddBlock()
			bLoop := fn.AddBlock()
			bBody := fn.AddBlock()
			bColdExit := fn.AddBlock()
			bHot := fn.AddBlock()

			p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
			slow := fn.AddValue(b0, lir.OpParam, i1T, 1, "slow")
			again := fn.AddValue(b0, lir.OpParam, i1T, 2, "again")
			var slot ssa.ValueID
			if withColdSlot {
				slot = fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 16, "cold_slot")
			}
			fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{slow}, []ssa.BlockID{bColdHdr, bHot})

			if withColdSlot {
				_ = fn.AddValue(bColdHdr, lir.OpStore, ty.VoidT, 8, "", slot, p0)
			}
			fn.SetBlock(bColdHdr, lir.BlockPlain, nil, []ssa.BlockID{bLoop})
			fn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{again}, []ssa.BlockID{bBody, bColdExit})

			spArg := p0
			if withColdSlot {
				spArg = slot
			}
			sp := fn.AddValue(bBody, lir.OpCall, ty.VoidT, 0, "pkg.ColdStep", spArg)
			fn.Value(sp).AddFlags(lir.FlagNoUnwind)
			fn.SetBlock(bBody, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

			fn.SetBlock(bColdExit, lir.BlockRet, []ssa.ValueID{p0}, nil)
			fn.SetBlock(bHot, lir.BlockRet, []ssa.ValueID{p0}, nil)

			in := gcshadow.Input{
				RootInput: liveness.RootInput{
					GCRoots:    map[ssa.ValueID]bool{p0: true},
					Safepoints: map[ssa.ValueID]bool{sp: true},
				},
			}
			if withColdSlot {
				in.StackRanges = []gcshadow.StackRange{{Slot: slot, Offset: 0, RTTISym: "rtti.cold"}}
			}
			if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
				t.Fatalf("withColdSlot=%v gcshadow.Apply: %v", withColdSlot, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("withColdSlot=%v cgu.Verify: %v", withColdSlot, err)
			}
			got := cgu.Funcs[0]
			verifyShadowBalance(t, got, map[string]bool{"pkg.ColdStep": true})
			for vi := range got.Block(b0).NumValues() {
				if got.Block(b0).Value(vi).Op == lir.OpMemset {
					t.Fatalf("withColdSlot=%v exclusive cold_slot memset must not stay in b0", withColdSlot)
				}
			}
			for vi := range got.Block(bBody).NumValues() {
				v := got.Block(bBody).Value(vi)
				if v.Op == lir.OpCall && (v.AuxSym == "runtime.gcPush" || v.AuxSym == "runtime.gcPush1") {
					t.Fatalf("withColdSlot=%v push must hoist out of nested cold loop body bBody, got %s", withColdSlot, v.AuxSym)
				}
			}
		}
	})
}
