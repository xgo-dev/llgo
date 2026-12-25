package gcshadow_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func hasLPadShadowStore(fn *lir.Func, lpadBID ssa.BlockID, wantVal ssa.ValueID, tlsSet map[ssa.ValueID]bool) bool {
	b := fn.Block(lpadBID)
	seenLPad := false
	for vi := range b.NumValues() {
		v := b.Value(vi)
		if v.Op == lir.OpLandingPad {
			seenLPad = true
			continue
		}
		if !seenLPad {
			continue
		}
		if v.Op == lir.OpStore && v.NumArgs() == 2 && tlsSet[v.ArgID(0)] && v.ArgID(1) == wantVal {
			return true
		}
		if v.Op == lir.OpCall || v.Op == lir.OpCallIndirect {
			// Restore must precede any call in the landingpad.
			return false
		}
	}
	return false
}

func findEntryTLSAndSavedTop(fn *lir.Func, isResume bool) (tlsSet map[ssa.ValueID]bool, savedTop ssa.ValueID) {
	tlsSet = make(map[ssa.ValueID]bool)
	b0 := fn.Block(0)
	for vi := range b0.NumValues() {
		v := b0.Value(vi)
		if isResume && v.Op == lir.OpParam && v.AuxInt == 0 {
			tlsSet[v.ID] = true
		}
		if v.Op == lir.OpCall && v.AuxSym == "runtime.tlsPtr" {
			tlsSet[v.ID] = true
		}
		if v.Op == lir.OpLoad && v.NumArgs() == 1 && tlsSet[v.ArgID(0)] && savedTop == ssa.NoValue {
			savedTop = v.ID
		}
	}
	return tlsSet, savedTop
}

func TestApplyDeferNoShadowFrameSavesAndRestoresShadowTop(t *testing.T) {
	for _, isResume := range []bool{false, true} {
		name := "NormalFunc"
		sym := "example.com/lpad.NoFrame"
		if isResume {
			name = "ResumeFunc"
			sym = "example.com/lpad.NoFrame$resume"
		}
		t.Run(name, func(t *testing.T) {
			cgu := lir.NewCGU("example.com/lpad", 8)
			ty := newTestCGUTypes(cgu, 8)
			var params []lir.ParamSpec
			if isResume {
				params = []lir.ParamSpec{{TypeID: ty.PtrT}}
			}
			fn := cgu.AddFunc(lir.FuncSpec{
				Sym:     sym,
				Linkage: lir.LinkExternal,
				Sig:     lir.FuncSig{Params: params},
			})
			b0 := fn.AddBlock()
			bNorm := fn.AddBlock()
			bLPad := fn.AddBlock()
			inv := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "callee.NonDeferPanic")
			fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bLPad})
			fn.SetBlock(bNorm, lir.BlockRet, nil, nil)
			lp := fn.AddValue(bLPad, lir.OpLandingPad, ty.PtrT, 0, "__llgo_eh_personality")
			_ = fn.AddValue(bLPad, lir.OpCall, ty.VoidT, 0, "defer.Run")
			_ = fn.AddValue(bLPad, lir.OpResume, ty.VoidT, 0, "", lp)
			fn.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)

			in := gcshadow.Input{
				RootInput: liveness.RootInput{
					Safepoints: map[ssa.ValueID]bool{inv: true},
				},
				HasDefer: true,
			}
			if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
				t.Fatalf("gcshadow.Apply: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			got := cgu.Funcs[0]
			if findShadowFrameVal(got) != ssa.NoValue {
				t.Fatal("function without GC roots must not allocate gc_shadow_frame")
			}
			if isResume && countCallSym(got, "runtime.tlsPtr") != 0 {
				t.Fatalf("$resume must reuse Param(0) instead of calling runtime.tlsPtr, got %d", countCallSym(got, "runtime.tlsPtr"))
			}
			if !isResume && countCallSym(got, "runtime.tlsPtr") != 1 {
				t.Fatalf("expected 1 runtime.tlsPtr in entry block, got %d", countCallSym(got, "runtime.tlsPtr"))
			}
			tlsSet, savedTop := findEntryTLSAndSavedTop(got, isResume)
			if savedTop == ssa.NoValue {
				t.Fatal("entry block missing OpLoad saving caller tls.gcFrame")
			}
			if !hasLPadShadowStore(got, bLPad, savedTop, tlsSet) {
				t.Fatal("landingpad missing OpStore restoring entry-saved tls.gcFrame before defer.Run")
			}
		})
	}
}

func TestApplyDeferWithShadowFrameRestoresFrameOrSavedTopPerRegion(t *testing.T) {
	t.Run("LandingPadInsideRegionRestoresFrameVal", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/lpad_active", 8)
		ty := newTestCGUTypes(cgu, 8)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/lpad_active.WithFrame",
			Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ty.PtrT}},
				Results: []lir.TypeID{ty.PtrT},
			},
		})
		b0 := fn.AddBlock()
		bNorm := fn.AddBlock()
		bLPad := fn.AddBlock()
		bDrain := fn.AddBlock()

		p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
		ehSlot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 64, "eh_slot")
		inv := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "callee.MayPanic")
		fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bLPad})

		call2 := fn.AddValue(bNorm, lir.OpCall, ty.VoidT, 0, "callee.Check")
		fn.SetBlock(bNorm, lir.BlockRet, []ssa.ValueID{p0}, nil)

		ex1 := fn.AddValue(bLPad, lir.OpLandingPad, ty.PtrT, 0, "__llgo_eh_personality")
		fn.SetBlock(bLPad, lir.BlockPlain, nil, []ssa.BlockID{bDrain})

		exPhi := fn.AddValue(bDrain, lir.OpPhi, ty.PtrT, 0, "", ex1)
		_ = fn.AddValue(bDrain, lir.OpCall, ty.VoidT, 0, "defer.Run")
		_ = fn.AddValue(bDrain, lir.OpResume, ty.VoidT, 0, "", exPhi)
		fn.SetBlock(bDrain, lir.BlockUnreachable, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p0: true},
				Safepoints: map[ssa.ValueID]bool{inv: true, call2: true},
			},
			HasDefer:        true,
			EHSlot:          ehSlot,
			DeferDrainBlk:   bDrain,
			DeferDrainExPhi: exPhi,
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		frameVal := findShadowFrameVal(got)
		if frameVal == ssa.NoValue {
			t.Fatal("missing gc_shadow_frame")
		}
		tlsSet, _ := findEntryTLSAndSavedTop(got, false)
		// Both pre-existing bLPad and synthesized deferLPadBlk must restore *tls = frameVal.
		lpadCount := 0
		for bi := range got.NumBlocks() {
			bid := ssa.BlockID(bi)
			b := got.Block(bid)
			for vi := range b.NumValues() {
				if b.Value(vi).Op == lir.OpLandingPad {
					lpadCount++
					if !hasLPadShadowStore(got, bid, frameVal, tlsSet) {
						t.Fatalf("landingpad %s missing OpStore(tls, frameVal) before calls", bid)
					}
					break
				}
			}
		}
		if lpadCount != 2 {
			t.Fatalf("expected 2 landingpads (pre-existing + synthesized deferLPadBlk), got %d", lpadCount)
		}
	})

	t.Run("LandingPadIsPushBlockRestoresSavedTopBeforePush", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/lpad_pushblk", 8)
		ty := newTestCGUTypes(cgu, 8)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/lpad_pushblk.PushInLPad",
			Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ty.PtrT}},
				Results: []lir.TypeID{ty.PtrT},
			},
		})
		b0 := fn.AddBlock()
		bNorm := fn.AddBlock()
		bLPad := fn.AddBlock()

		p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
		inv := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "callee.MayPanic")
		fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bLPad})
		fn.SetBlock(bNorm, lir.BlockRet, []ssa.ValueID{p0}, nil)

		// Safepoint with live p0 exists ONLY inside bLPad -> pushBlock == bLPad!
		lp := fn.AddValue(bLPad, lir.OpLandingPad, ty.PtrT, 0, "__llgo_eh_personality")
		sp := fn.AddValue(bLPad, lir.OpCall, ty.VoidT, 0, "defer.Work")
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		_ = fn.AddValue(bLPad, lir.OpLoad, ty.WordT, 8, "", p0)
		_ = fn.AddValue(bLPad, lir.OpResume, ty.VoidT, 0, "", lp)
		fn.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p0: true},
				Safepoints: map[ssa.ValueID]bool{sp: true},
			},
			HasDefer: true,
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		tlsSet, savedTop := findEntryTLSAndSavedTop(got, false)
		if savedTop == ssa.NoValue {
			t.Fatal("missing entry savedTop load when pushBlock == bLPad")
		}
		if !hasLPadShadowStore(got, bLPad, savedTop, tlsSet) {
			t.Fatal("bLPad == pushBlock must restore savedTop BEFORE emitting gcPush1")
		}
	})

	t.Run("TrapOnlyWithPreExistingLandingPadStillRestoresTop", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/lpad_trap", 8)
		ty := newTestCGUTypes(cgu, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/lpad_trap.CAndTrap",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}}},
		})
		b0 := fn.AddBlock()
		bTrap := fn.AddBlock()
		bNorm := fn.AddBlock()
		bLPad := fn.AddBlock()
		p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
		cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
		inv := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "C.blocking")
		fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bLPad})

		fn.SetBlock(bNorm, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bTrap, bNorm})
		_ = fn.AddValue(bTrap, lir.OpCall, ty.VoidT, 0, "runtime.gopanic", p0)
		fn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)

		lp := fn.AddValue(bLPad, lir.OpLandingPad, ty.PtrT, 0, "__llgo_eh_personality")
		_ = fn.AddValue(bLPad, lir.OpResume, ty.VoidT, 0, "", lp)
		fn.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)

		// Safepoint only on gopanic trap (produces 0 shadow regions), yet pre-existing
		// bLPad must STILL save and restore tls.gcFrame!
		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p0: true},
				Safepoints: map[ssa.ValueID]bool{fn.Block(bTrap).ValueID(0): true},
			},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		tlsSet, savedTop := findEntryTLSAndSavedTop(got, false)
		if savedTop == ssa.NoValue || !hasLPadShadowStore(got, bLPad, savedTop, tlsSet) {
			t.Fatal("trap-only function with pre-existing landingpad must still save/restore tls.gcFrame")
		}
	})

	t.Run("UnreachableLandingPadSkipsRestoreCleanly", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/lpad_dead", 8)
		ty := newTestCGUTypes(cgu, 8)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/lpad_dead.DeadLPad",
			Linkage: lir.LinkExternal,
		})
		b0 := fn.AddBlock()
		bDead := fn.AddBlock()
		bDeadNorm := fn.AddBlock()
		bDeadLP := fn.AddBlock()
		fn.SetBlock(b0, lir.BlockRet, nil, nil)

		inv := fn.AddValue(bDead, lir.OpCall, ty.VoidT, 0, "callee.Dead")
		fn.SetBlock(bDead, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bDeadNorm, bDeadLP})
		fn.SetBlock(bDeadNorm, lir.BlockUnreachable, nil, nil)
		lp := fn.AddValue(bDeadLP, lir.OpLandingPad, ty.PtrT, 0, "__llgo_eh_personality")
		_ = fn.AddValue(bDeadLP, lir.OpResume, ty.VoidT, 0, "", lp)
		fn.SetBlock(bDeadLP, lir.BlockUnreachable, nil, nil)

		if err := gcshadow.Apply(cgu, 0, ty, gcshadow.Input{}, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		if countCallSym(cgu.Funcs[0], "runtime.tlsPtr") != 0 {
			t.Fatalf("unreachable landingpad must not force entry tlsPtr, got %d", countCallSym(cgu.Funcs[0], "runtime.tlsPtr"))
		}
	})

	t.Run("NoSplitRuntimeCatchBoundaryRestoresShadowTopWithoutPushingFrame", func(t *testing.T) {
		cgu := lir.NewCGU("runtime", 8)
		ty := newTestCGUTypes(cgu, 8)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "runtime.rtStepGResume",
			Linkage: lir.LinkInternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}}},
		})
		b0 := fn.AddBlock()
		bNorm := fn.AddBlock()
		bLPad := fn.AddBlock()
		p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
		inv := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "runtime.rtCallResume", p0)
		fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bLPad})
		fn.SetBlock(bNorm, lir.BlockRet, nil, nil)
		lp := fn.AddValue(bLPad, lir.OpLandingPad, ty.PtrT, 0, "__llgo_eh_personality")
		_ = fn.AddValue(bLPad, lir.OpCall, ty.VoidT, 0, "runtime.ehCatchStepResume")
		_ = fn.AddValue(bLPad, lir.OpResume, ty.VoidT, 0, "", lp)
		fn.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p0: true},
				Safepoints: map[ssa.ValueID]bool{inv: true},
			},
			HasDefer:               true,
			RestoreShadowTopOnLPad: true,
		}
		// //go:nosplit runtime catch boundary receives caps.NeedsShadowRoots == false
		// (must NOT push a shadow frame), yet RestoreShadowTopOnLPad == true MUST
		// save and restore tls.gcFrame on entry / landingpad!
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: false}, nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		if findShadowFrameVal(got) != ssa.NoValue || countCallSym(got, "runtime.gcPush1") != 0 || countCallSym(got, "runtime.gcPop") != 0 {
			t.Fatal("nosplit runtime catch boundary must never allocate/push/pop a shadow frame")
		}
		tlsSet, savedTop := findEntryTLSAndSavedTop(got, false)
		if savedTop == ssa.NoValue || !hasLPadShadowStore(got, bLPad, savedTop, tlsSet) {
			t.Fatal("nosplit runtime catch boundary missing entry savedTop save or landingpad restore before ehCatchStepResume")
		}
	})
}
