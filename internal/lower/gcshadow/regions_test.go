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

func TestApplyMultiRegionReenterableRangeKeepsEntryZero(t *testing.T) {
	cgu := lir.NewCGU("example.com/reenter", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	// Outer spine loop wraps cold bCold: re-enterable region keeps slot zeroing in b0.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/reenter.Work$resume",
		Linkage: lir.LinkInternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0, bLoop, bCold, bNext, bRet := fn.AddBlock(), fn.AddBlock(), fn.AddBlock(), fn.AddBlock(), fn.AddBlock()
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
}

func TestApplyMultiRegionSixColdErrorBranches(t *testing.T) {
	cgu := lir.NewCGU("example.com/sixcold", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	params := make([]lir.ParamSpec, 7)
	params[0] = lir.ParamSpec{TypeID: ty.PtrT}
	for i := 1; i < 7; i++ {
		params[i] = lir.ParamSpec{TypeID: i1T}
	}
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/sixcold.Validate",
		Linkage: lir.LinkInternal,
		Sig:     lir.FuncSig{Params: params, Results: []lir.TypeID{ty.PtrT}},
	})
	b0 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
	conds := make([]ssa.ValueID, 6)
	for i := range 6 {
		conds[i] = fn.AddValue(b0, lir.OpParam, i1T, int64(i+1), "")
	}
	checks := make([]ssa.BlockID, 6)
	colds := make([]ssa.BlockID, 6)
	checks[0] = b0
	for i := 1; i < 6; i++ {
		checks[i] = fn.AddBlock()
	}
	for i := range 6 {
		colds[i] = fn.AddBlock()
	}
	bRet := fn.AddBlock()

	sps := make(map[ssa.ValueID]bool, 6)
	for i := range 6 {
		next := bRet
		if i+1 < 6 {
			next = checks[i+1]
		}
		fn.SetBlock(checks[i], lir.BlockIf, []ssa.ValueID{conds[i]}, []ssa.BlockID{colds[i], next})
		sp := fn.AddValue(colds[i], lir.OpCall, ty.VoidT, 0, "pkg.ColdErr")
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		sps[sp] = true
		fn.SetBlock(colds[i], lir.BlockRet, []ssa.ValueID{p0}, nil)
	}
	fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{p0}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: sps,
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	got := cgu.Funcs[0]
	verifyShadowBalance(t, got, map[string]bool{"pkg.ColdErr": true})
	// Entry block b0 is on the hot spine and must stay push-free.
	for vi := range got.Block(0).NumValues() {
		v := got.Block(0).Value(vi)
		if v.Op == lir.OpCall && strings.HasPrefix(v.AuxSym, "runtime.gcPush") {
			t.Fatalf("expected 0 gcPush calls in hot entry block b0, found %s", v.AuxSym)
		}
	}
	if n := countCallSym(got, "runtime.gcPush1"); n != 6 {
		t.Fatalf("expected 6 shrink-wrapped cold gcPush1 calls, got %d", n)
	}
}

func TestApplyMultiRegionAboveFourColdBranches(t *testing.T) {
	cgu := lir.NewCGU("example.com/manycold", 8)
	ty := newTestCGUTypes(cgu, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)

	// Switch with 6 cold safepoint arms plus a safepoint-free default fast path.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/manycold.Dispatch",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i32T}}, Results: []lir.TypeID{ty.PtrT}},
	})
	b0 := fn.AddBlock()
	bRet := fn.AddBlock()
	root := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "root")
	tag := fn.AddValue(b0, lir.OpParam, i32T, 1, "tag")

	const nCold = 6
	var switchSuccs []ssa.BlockID
	var switchCases []int64
	switchSuccs = append(switchSuccs, bRet) // default fast path
	sps := make(map[ssa.ValueID]bool, nCold)
	spSyms := make(map[string]bool, nCold)
	for i := range nCold {
		bc := fn.AddBlock()
		switchCases = append(switchCases, int64(i+1))
		switchSuccs = append(switchSuccs, bc)
		sym := "pkg.ColdArm"
		sp := fn.AddValue(bc, lir.OpCall, ty.VoidT, 0, sym, root)
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		sps[sp] = true
		spSyms[sym] = true
		fn.SetBlock(bc, lir.BlockPlain, nil, []ssa.BlockID{bRet})
	}
	fn.SetBlock(b0, lir.BlockSwitch, []ssa.ValueID{tag}, switchSuccs, switchCases...)
	fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{root}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{root: true},
			Safepoints: sps,
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	got := cgu.Funcs[0]
	verifyShadowBalance(t, got, spSyms)
	if n := countCallSym(got, "runtime.gcPush1"); n != nCold {
		t.Fatalf("gcPush1 count = %d, want %d (shrink-wrapped per cold switch arm)", n, nCold)
	}
}

func TestApplyMultiRegionRejectsCyclicCrossRegionTransition(t *testing.T) {
	cgu := lir.NewCGU("example.com/cycliccross", 8)
	ty := newTestCGUTypes(cgu, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	// Irreducible resume-like switch where b0 jumps to bRet (fast exit), bA, or bB,
	// and bA -> bB -> bA forms a cycle of consecutive safepoints. Multi-region must
	// fall back to a single enclosing shadow frame rather than pushing/popping on
	// every bA <-> bB loop iteration.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/cycliccross.ResumeLoop",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i32T}, {TypeID: i1T}}, Results: []lir.TypeID{ty.PtrT}},
	})
	b0 := fn.AddBlock()
	bA := fn.AddBlock()
	bB := fn.AddBlock()
	bRet := fn.AddBlock()

	root := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "root")
	state := fn.AddValue(b0, lir.OpParam, i32T, 1, "state")
	cont := fn.AddValue(b0, lir.OpParam, i1T, 2, "cont")
	fn.SetBlock(b0, lir.BlockSwitch, []ssa.ValueID{state}, []ssa.BlockID{bRet, bA, bB}, 1, 2)

	spA := fn.AddValue(bA, lir.OpCall, ty.VoidT, 0, "pkg.StepA", root)
	fn.Value(spA).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bA, lir.BlockPlain, nil, []ssa.BlockID{bB})

	spB := fn.AddValue(bB, lir.OpCall, ty.VoidT, 0, "pkg.StepB", root)
	fn.Value(spB).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bB, lir.BlockIf, []ssa.ValueID{cont}, []ssa.BlockID{bA, bRet})

	fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{root}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{root: true},
			Safepoints: map[ssa.ValueID]bool{spA: true, spB: true},
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	got := cgu.Funcs[0]
	verifyShadowBalance(t, got, map[string]bool{"pkg.StepA": true, "pkg.StepB": true})
	if n := countCallSym(got, "runtime.gcPush1"); n != 1 {
		t.Fatalf("cyclic cross-region CFG emitted %d gcPush1 calls, want 1 (single-region fallback)", n)
	}
}

func TestApplyIrreducibleAllIterSafepointLoopHoistsShadowPush(t *testing.T) {
	cgu := lir.NewCGU("example.com/irredloop", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	// Single-body coroutine shape: b0 branches to cold resume bDisp (jumping
	// into bAfter inside the loop) or bFastCheck (fast return on empty input).
	// Every iteration of bHdr -> bBody(SP) -> bAfter -> bHdr hits a safepoint,
	// so gcPush must be hoisted out of the irreducible loop (not pushed inside bBody).
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/irredloop.EvalLoop",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bDisp := fn.AddBlock()
	bFastCheck := fn.AddBlock()
	bHdr := fn.AddBlock()
	bBody := fn.AddBlock()
	bAfter := fn.AddBlock()
	bRet := fn.AddBlock()

	root := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "root")
	isRes := fn.AddValue(b0, lir.OpParam, i1T, 1, "isRes")
	empty := fn.AddValue(b0, lir.OpParam, i1T, 2, "empty")
	more := fn.AddValue(b0, lir.OpParam, i1T, 3, "more")
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{isRes}, []ssa.BlockID{bDisp, bFastCheck})
	fn.SetBlock(bDisp, lir.BlockPlain, nil, []ssa.BlockID{bAfter})
	fn.SetBlock(bFastCheck, lir.BlockIf, []ssa.ValueID{empty}, []ssa.BlockID{bRet, bHdr})
	fn.SetBlock(bHdr, lir.BlockIf, []ssa.ValueID{more}, []ssa.BlockID{bBody, bRet})
	sp := fn.AddValue(bBody, lir.OpCall, ty.VoidT, 0, "pkg.Step", root)
	fn.Value(sp).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bBody, lir.BlockPlain, nil, []ssa.BlockID{bAfter})
	fn.SetBlock(bAfter, lir.BlockPlain, nil, []ssa.BlockID{bHdr})
	fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{root}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{root: true},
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
	verifyShadowBalance(t, got, map[string]bool{"pkg.Step": true})
	// bBody must not contain gcPush/gcPop (hoisted out of the irreducible loop).
	for bi := range got.NumBlocks() {
		b := got.Block(ssa.BlockID(bi))
		hasStep, hasPush := false, false
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall {
				if v.AuxSym == "pkg.Step" {
					hasStep = true
				}
				if v.AuxSym == "runtime.gcPush1" || v.AuxSym == "runtime.gcPop" {
					hasPush = true
				}
			}
		}
		if hasStep && hasPush {
			t.Fatalf("gcPush/gcPop must not execute inside irreducible loop body b%d", bi)
		}
	}
}
