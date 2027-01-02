package gcshadow_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func newTestCGUTypes(cgu *lir.CGU, wordSize int64) gcshadow.Types {
	wordT := cgu.AddType(lir.PhysI64, 8, 8)
	if wordSize == 4 {
		wordT = cgu.AddType(lir.PhysI32, 4, 4)
	}
	return gcshadow.Types{
		VoidT:    cgu.AddType(lir.PhysVoid, 0, 1),
		I8T:      cgu.AddType(lir.PhysI8, 1, 1),
		I32T:     cgu.AddType(lir.PhysI32, 4, 4),
		WordT:    wordT,
		PtrT:     cgu.AddType(lir.PhysPtr, cgu.AddrSize, cgu.AddrSize),
		WordSize: wordSize,
		AddrSize: cgu.AddrSize,
	}
}

func countCallSym(fn *lir.Func, sym string) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && v.AuxSym == sym {
				n++
			}
		}
	}
	return n
}

func countInvokes(fn *lir.Func) int {
	n := 0
	for bi := range fn.NumBlocks() {
		if fn.Block(ssa.BlockID(bi)).Kind() == lir.BlockInvoke {
			n++
		}
	}
	return n
}

func countSlotStores(fn *lir.Func, frameVal ssa.ValueID, slotOff int64) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpStore && v.NumArgs() == 2 {
				dst := v.Arg(0)
				if dst.Op == lir.OpFieldPtr && dst.AuxInt == slotOff && dst.NumArgs() == 1 && dst.ArgID(0) == frameVal {
					n++
				}
			}
		}
	}
	return n
}

func findShadowFrameVal(fn *lir.Func) ssa.ValueID {
	b0 := fn.Block(0)
	for vi := range b0.NumValues() {
		v := b0.Value(vi)
		if v.Op == lir.OpStackAlloc && v.AuxSym == "gc_shadow_frame" {
			return v.ID
		}
	}
	return ssa.NoValue
}

func TestApplyNormalAndUnwindCFGWithEntryShrinkWrap(t *testing.T) {
	cgu := lir.NewCGU("example.com/gcshadow_cfg", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	// Fast path (bFast) returns p0 immediately without safepoints.
	// Slow path (bSlow) calls an unwinding callee while p0 is live across it.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/gcshadow_cfg.FastSlow",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bFast := fn.AddBlock()
	bSlow := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
	cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bFast, bSlow})

	fn.SetBlock(bFast, lir.BlockRet, []ssa.ValueID{p0}, nil)

	call := fn.AddValue(bSlow, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_cfg.Work")
	fn.SetBlock(bSlow, lir.BlockRet, []ssa.ValueID{p0}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: map[ssa.ValueID]bool{call: true},
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	got := cgu.Funcs[0]
	// Entry b0 must stay free of runtime.tlsPtr and gcPush (entry shrink-wrapped to bSlow).
	for vi := range got.Block(0).NumValues() {
		v := got.Block(0).Value(vi)
		if v.Op == lir.OpCall && (v.AuxSym == "runtime.tlsPtr" || v.AuxSym == "runtime.gcPush1") {
			t.Fatalf("entry block b0 unexpectedly contains %q (entry shrink-wrap failed)", v.AuxSym)
		}
	}
	if countCallSym(got, "runtime.tlsPtr") != 1 {
		t.Fatalf("tlsPtr count = %d, want 1", countCallSym(got, "runtime.tlsPtr"))
	}
	if countCallSym(got, "runtime.gcPush1") != 1 {
		t.Fatalf("gcPush1 count = %d, want 1", countCallSym(got, "runtime.gcPush1"))
	}
	// Non-deferring function emits plain OpCall with ZERO BlockInvoke, ZERO
	// OpLandingPad, ZERO OpResume, and exact normal-return gcPop (1 total).
	if countInvokes(got) != 0 {
		t.Fatalf("BlockInvoke count = %d, want 0 (non-deferring function must elide cleanup EH)", countInvokes(got))
	}
	if countCallSym(got, "runtime.gcPop") != 1 {
		t.Fatalf("gcPop count = %d, want 1 (normal return only)", countCallSym(got, "runtime.gcPop"))
	}
	for bi := range got.NumBlocks() {
		b := got.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpLandingPad || v.Op == lir.OpResume {
				t.Fatalf("non-deferring function unexpectedly emitted %v", v.Op)
			}
		}
	}
}

func TestApplyDeferUnwindRoutesToDeferDrain(t *testing.T) {
	cgu := lir.NewCGU("example.com/gcshadow_defer", 8)
	ty := newTestCGUTypes(cgu, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/gcshadow_defer.WithDefer",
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
	invCall := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_defer.MayPanic1")
	fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{invCall}, []ssa.BlockID{bNorm, bLPad})

	// Second unwinding call (plain OpCall) inside bNorm must route to bDrain.
	call2 := fn.AddValue(bNorm, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_defer.MayPanic2")
	fn.SetBlock(bNorm, lir.BlockRet, []ssa.ValueID{p0}, nil)

	ex1 := fn.AddValue(bLPad, lir.OpLandingPad, ty.PtrT, 0, "__llgo_eh_personality")
	fn.SetBlock(bLPad, lir.BlockPlain, nil, []ssa.BlockID{bDrain})

	exPhi := fn.AddValue(bDrain, lir.OpPhi, ty.PtrT, 0, "", ex1)
	_ = fn.AddValue(bDrain, lir.OpResume, ty.VoidT, 0, "", exPhi)
	fn.SetBlock(bDrain, lir.BlockUnreachable, nil, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: map[ssa.ValueID]bool{invCall: true, call2: true},
		},
		HasDefer:        true,
		EHSlot:          ehSlot,
		DeferDrainBlk:   bDrain,
		DeferDrainExPhi: exPhi,
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply(defer): %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	got := cgu.Funcs[0]
	if countInvokes(got) != 2 {
		t.Fatalf("BlockInvoke count = %d, want 2", countInvokes(got))
	}
	if countCallSym(got, "__llgo_eh_enter_lpad") != 1 {
		t.Fatalf("__llgo_eh_enter_lpad count = %d, want 1", countCallSym(got, "__llgo_eh_enter_lpad"))
	}
	// bDrain's OpPhi must now merge 2 incoming exception values (original bLPad + synthesized defer lpad).
	drainPhi := got.Block(bDrain).Value(0)
	if drainPhi.Op != lir.OpPhi || drainPhi.NumArgs() != 2 {
		t.Fatalf("defer drain phi = %v (args=%d), want OpPhi with 2 args", drainPhi.Op, drainPhi.NumArgs())
	}
}

func TestApplyDynamicNSlotsPackingForFiveOrMoreSlots(t *testing.T) {
	cgu := lir.NewCGU("example.com/gcshadow_dyn", 8)
	ty := newTestCGUTypes(cgu, 8)

	// 6 pointer parameters: all 6 live across sp1, only 2 live across sp2.
	params := make([]lir.ParamSpec, 6)
	for i := range params {
		params[i] = lir.ParamSpec{TypeID: ty.PtrT}
	}
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/gcshadow_dyn.SixRoots",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: params, Results: []lir.TypeID{ty.PtrT}},
	})
	b0 := fn.AddBlock()
	roots := make([]ssa.ValueID, 6)
	rootMap := make(map[ssa.ValueID]bool, 6)
	for i := range roots {
		roots[i] = fn.AddValue(b0, lir.OpParam, ty.PtrT, int64(i), "")
		rootMap[roots[i]] = true
	}
	sp1 := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_dyn.SP1")
	fn.Value(sp1).AddFlags(lir.FlagNoUnwind)
	// Use roots[2..5] between sp1 and sp2 so they die before sp2.
	use := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_dyn.Consume", roots[2], roots[3], roots[4], roots[5])
	fn.Value(use).AddFlags(lir.FlagNoUnwind)
	sp2 := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_dyn.SP2")
	fn.Value(sp2).AddFlags(lir.FlagNoUnwind)
	use2 := fn.AddValue(b0, lir.OpCall, ty.PtrT, 0, "example.com/gcshadow_dyn.Pick", roots[0], roots[1])
	fn.Value(use2).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{use2}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    rootMap,
			Safepoints: map[ssa.ValueID]bool{sp1: true, sp2: true},
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply(dyn): %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	got := cgu.Funcs[0]
	if countCallSym(got, "runtime.gcPushN") != 1 {
		t.Fatalf("gcPushN count = %d, want 1", countCallSym(got, "runtime.gcPushN"))
	}
	// Dynamic NSlots packing must emit ZERO OpMemset and ZERO OpConstNull slot zeroing,
	// while writing nSlots values 0 (push), 6 (sp1), and 2 (sp2).
	sfLayout := gc.ShadowFrameLayoutForTarget(8)
	frameVal := findShadowFrameVal(got)
	if frameVal == ssa.NoValue {
		t.Fatal("missing gc_shadow_frame alloca")
	}
	var nSlotsWritten []int64
	for bi := range got.NumBlocks() {
		b := got.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpMemset {
				t.Fatal("dynamic NSlots packing unexpectedly emitted OpMemset")
			}
			if v.Op == lir.OpStore && v.NumArgs() == 2 {
				dst := v.Arg(0)
				val := v.Arg(1)
				if dst.Op == lir.OpFieldPtr && dst.NumArgs() == 1 && dst.ArgID(0) == frameVal {
					if dst.AuxInt == sfLayout.NSlotsOffset && val.Op == lir.OpConstInt {
						nSlotsWritten = append(nSlotsWritten, val.AuxInt)
					}
					if dst.AuxInt >= sfLayout.SlotOffset(0) && val.Op == lir.OpConstNull {
						t.Fatalf("dynamic NSlots packing emitted null-slot zeroing at offset %d", dst.AuxInt)
					}
				}
			}
		}
	}
	if len(nSlotsWritten) != 3 || nSlotsWritten[0] != 0 || nSlotsWritten[1] != 6 || nSlotsWritten[2] != 2 {
		t.Fatalf("dynamic nSlots stores = %v, want [0 6 2]", nSlotsWritten)
	}
}

func TestApplyForwardSpillElisionAcrossSafepoints(t *testing.T) {
	cgu := lir.NewCGU("example.com/gcshadow_elide", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	// Root p0 stays live across sp1 in b0 and sp2 after a diamond merge bJoin.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/gcshadow_elide.ForwardElide",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bL := fn.AddBlock()
	bR := fn.AddBlock()
	bJoin := fn.AddBlock()

	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
	cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
	sp1 := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_elide.SP1")
	fn.Value(sp1).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bL, bR})

	fn.SetBlock(bL, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
	fn.SetBlock(bR, lir.BlockPlain, nil, []ssa.BlockID{bJoin})

	sp2 := fn.AddValue(bJoin, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_elide.SP2")
	fn.Value(sp2).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bJoin, lir.BlockRet, []ssa.ValueID{p0}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: map[ssa.ValueID]bool{sp1: true, sp2: true},
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply(elide): %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	got := cgu.Funcs[0]
	sfLayout := gc.ShadowFrameLayoutForTarget(8)
	frameVal := findShadowFrameVal(got)
	// Slot 0 stores: 1 null init at push + 1 store of p0 before sp1 = 2 total (sp2 elided!).
	if stores := countSlotStores(got, frameVal, sfLayout.SlotOffset(0)); stores != 2 {
		t.Fatalf("slot 0 store count = %d, want 2 (init null + single spilled p0; sp2 must be elided)", stores)
	}
}

func TestApplyExitShrinkWrapAndPrePopTrapLowering(t *testing.T) {
	t.Run("ExitShrinkWrapTrimsTrailingBlock", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/gcshadow_exit", 8)
		ty := newTestCGUTypes(cgu, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/gcshadow_exit.ExitShrink",
			Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}},
				Results: []lir.TypeID{ty.PtrT},
			},
		})
		b0 := fn.AddBlock()
		bTail := fn.AddBlock()
		bDone := fn.AddBlock()

		p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
		cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
		sp := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_exit.NoUnwindSP")
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bTail, bDone})

		// Trailing block has no live-root safepoints, only an unwinding error call.
		_ = fn.AddValue(bTail, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_exit.PanicErr")
		fn.SetBlock(bTail, lir.BlockUnreachable, nil, nil)

		fn.SetBlock(bDone, lir.BlockRet, []ssa.ValueID{p0}, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p0: true},
				Safepoints: map[ssa.ValueID]bool{sp: true},
			},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply(exit): %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}

		got := cgu.Funcs[0]
		// Exit shrink-wrap pops at b0 exit before bTail, so PanicErr stays a plain
		// OpCall with ZERO BlockInvoke and ZERO cleanup landingpad!
		if countInvokes(got) != 0 {
			t.Fatalf("BlockInvoke count = %d, want 0 (bTail must be trimmed from shadow region)", countInvokes(got))
		}
		if countCallSym(got, "runtime.gcPop") != 1 {
			t.Fatalf("gcPop count = %d, want 1 (shared pop at b0 exit)", countCallSym(got, "runtime.gcPop"))
		}
	})

	t.Run("PrePopTrapAvoidsInvokeInRegion", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/gcshadow_trap", 8)
		ty := newTestCGUTypes(cgu, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/gcshadow_trap.TrapInRegion",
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
		sp0 := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_trap.SP0")
		fn.Value(sp0).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bTrap, bOK})

		// Mark checkBounds as a safepoint so bTrap stays inside the shadow region,
		// exercising pre-pop trap lowering directly.
		c0 := fn.AddValue(bTrap, lir.OpConstInt, ty.WordT, 0, "")
		c1 := fn.AddValue(bTrap, lir.OpConstInt, ty.WordT, 1, "")
		trap := fn.AddValue(bTrap, lir.OpCall, ty.VoidT, 0, "runtime.checkBounds", c0, c1)
		fn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)

		sp1 := fn.AddValue(bOK, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_trap.SP1")
		fn.Value(sp1).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(bOK, lir.BlockRet, []ssa.ValueID{p0}, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p0: true},
				Safepoints: map[ssa.ValueID]bool{sp0: true, trap: true, sp1: true},
				KeepAlives: map[ssa.ValueID][]ssa.ValueID{trap: {p0}},
			},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply(trap): %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}

		got := cgu.Funcs[0]
		if countInvokes(got) != 0 {
			t.Fatalf("BlockInvoke count = %d, want 0 (checkBounds must pre-pop instead of invoke)", countInvokes(got))
		}
		// Verify bTrap emits runtime.gcPop immediately before runtime.checkBounds.
		trapBlk := got.Block(bTrap)
		popPos, trapPos := -1, -1
		for vi := range trapBlk.NumValues() {
			v := trapBlk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.gcPop" {
				popPos = vi
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.checkBounds" {
				trapPos = vi
			}
		}
		if popPos < 0 || trapPos < 0 || popPos >= trapPos {
			t.Fatalf("expected runtime.gcPop before runtime.checkBounds in bTrap, got popPos=%d trapPos=%d", popPos, trapPos)
		}
	})
}

func TestAttachRuntimeInlineHooks64BitGCPush1To4(t *testing.T) {
	for _, wordSize := range []int64{8, 4} {
		name := "LP64"
		if wordSize == 4 {
			name = "ILP32"
		}
		t.Run(name, func(t *testing.T) {
			cgu := lir.NewCGU("example.com/gcpush_hooks", wordSize)
			voidT := cgu.AddType(lir.PhysVoid, 0, 1)
			ptrT := cgu.AddType(lir.PhysPtr, wordSize, wordSize)

			fn := cgu.AddFunc(lir.FuncSpec{
				Sym:     "example.com/gcpush_hooks.Caller",
				Linkage: lir.LinkExternal,
				Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
			})
			b0 := fn.AddBlock()
			tls := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
			frame := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 64, "sf")
			for _, sym := range []string{"runtime.gcPush1", "runtime.gcPush2", "runtime.gcPush3", "runtime.gcPush4"} {
				_ = fn.AddValue(b0, lir.OpCall, voidT, 0, sym, tls, frame)
				_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPop", tls, frame)
			}
			fn.SetBlock(b0, lir.BlockRet, nil, nil)

			if err := gcshadow.AttachRuntimeInlineHooks(cgu, wordSize); err != nil {
				t.Fatalf("AttachRuntimeInlineHooks(%d): %v", wordSize, err)
			}

			for idx, sym := range []string{"runtime.gcPush1", "runtime.gcPush2", "runtime.gcPush3", "runtime.gcPush4"} {
				wantNSlots := int64(idx + 1)
				hfn := cgu.Func(sym)
				if hfn == nil || hfn.NumBlocks() != 1 {
					t.Fatalf("missing inline body for %s", sym)
				}
				var i64Vals, i32Vals []int64
				b := hfn.Block(0)
				for vi := range b.NumValues() {
					v := hfn.Value(b.ValueID(vi))
					if v.Op == lir.OpStore && v.NumArgs() == 2 && v.Arg(1).Op == lir.OpConstInt {
						switch v.Arg(1).Type().Kind() {
						case lir.PhysI64:
							i64Vals = append(i64Vals, v.Arg(1).AuxInt)
						case lir.PhysI32:
							i32Vals = append(i32Vals, v.Arg(1).AuxInt)
						}
					}
				}
				if wordSize == 8 {
					if len(i64Vals) != 1 || i64Vals[0] != wantNSlots || len(i32Vals) != 0 {
						t.Fatalf("%s LP64 header stores: i64=%v i32=%v, want [%d] []", sym, i64Vals, i32Vals, wantNSlots)
					}
				} else {
					if len(i64Vals) != 0 || len(i32Vals) != 2 || i32Vals[0] != wantNSlots || i32Vals[1] != 0 {
						t.Fatalf("%s ILP32 header stores: i64=%v i32=%v, want [] [%d 0]", sym, i64Vals, i32Vals, wantNSlots)
					}
				}
			}
		})
	}
}

func TestApplyStackRangesResumeTLSAndStructExtractPaths(t *testing.T) {
	t.Run("StackRangesAndActiveFiltering", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/gcshadow_ranges", 8)
		ty := newTestCGUTypes(cgu, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/gcshadow_ranges.WithRanges",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}}},
		})
		b0 := fn.AddBlock()
		b1 := fn.AddBlock()
		p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
		_ = fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
		// Active range used across safepoint in b0 -> b1.
		activeSlot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 32, "active_slot")
		// Dead range used only strictly before the safepoint in predecessorless b0.
		deadSlot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 16, "dead_slot")
		_ = fn.AddValue(b0, lir.OpStore, ty.VoidT, 8, "", deadSlot, p0)
		derivedActive := fn.AddValue(b0, lir.OpFieldPtr, ty.PtrT, 8, "", activeSlot)
		_ = fn.AddValue(b0, lir.OpStore, ty.VoidT, 8, "", derivedActive, p0)
		sp := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_ranges.SP")
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{b1})

		_ = fn.AddValue(b1, lir.OpLoad, ty.PtrT, 8, "", derivedActive)
		fn.SetBlock(b1, lir.BlockRet, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{},
				BaseOf:     map[ssa.ValueID]ssa.ValueID{derivedActive: activeSlot},
				Safepoints: map[ssa.ValueID]bool{sp: true},
			},
			StackRanges: []gcshadow.StackRange{
				{Slot: activeSlot, Offset: 8, RTTISym: "rtti.type.active"},
				{Slot: deadSlot, Offset: 0, RTTISym: "rtti.type.dead"},
			},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply(ranges): %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		if countCallSym(got, "runtime.gcPushN") != 1 {
			t.Fatalf("expected gcPushN for active StackRange, got %d", countCallSym(got, "runtime.gcPushN"))
		}
		sawActiveRTTI, sawDeadRTTI := false, false
		for bi := range got.NumBlocks() {
			b := got.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpSymAddr {
					if v.AuxSym == "rtti.type.active" {
						sawActiveRTTI = true
					}
					if v.AuxSym == "rtti.type.dead" {
						sawDeadRTTI = true
					}
				}
			}
		}
		if !sawActiveRTTI || sawDeadRTTI {
			t.Fatalf("range filtering mismatch: active=%v dead=%v, want true false", sawActiveRTTI, sawDeadRTTI)
		}
	})

	t.Run("ResumeReusesTLSParam0AndMultiPtrStructExtract", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/gcshadow_resume", 8)
		ty := newTestCGUTypes(cgu, 8)
		pairT := cgu.AddStructType(16, 8, false, ty.PtrT, ty.PtrT)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/gcshadow_resume.Work$resume",
			Linkage: lir.LinkInternal,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: pairT}, {TypeID: i1T}},
				Results: []lir.TypeID{pairT},
			},
		})
		b0 := fn.AddBlock()
		bLoop := fn.AddBlock()
		bExit := fn.AddBlock()

		tlsP := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "tls")
		pairP := fn.AddValue(b0, lir.OpParam, pairT, 1, "pair")
		cond := fn.AddValue(b0, lir.OpParam, i1T, 2, "cond")
		redundantTLS := fn.AddValue(b0, lir.OpCall, ty.PtrT, 0, "runtime.tlsPtr")
		_ = tlsP
		fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

		// Loop with safepoint (forces pushBlock above loop header and exercises mixed exit trampoline).
		phi := fn.AddValue(bLoop, lir.OpPhi, pairT, 0, "", pairP)
		sp := fn.AddValue(bLoop, lir.OpCall, ty.VoidT, 0, "example.com/gcshadow_resume.Tick", redundantTLS)
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bLoop, bExit})
		fn.SetValueArgs(phi, pairP, phi)

		fn.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{phi}, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{pairP: true, phi: true},
				Safepoints: map[ssa.ValueID]bool{sp: true},
			},
			TLSCalls: []ssa.ValueID{redundantTLS},
			ExtractPaths: func(val ssa.ValueID) [][]int {
				if val == pairP || val == phi {
					return [][]int{{0}, {1}}
				}
				return nil
			},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
			t.Fatalf("gcshadow.Apply(resume): %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		if countCallSym(got, "runtime.tlsPtr") != 0 {
			t.Fatalf("$resume must reuse Param(0) instead of calling runtime.tlsPtr, got %d", countCallSym(got, "runtime.tlsPtr"))
		}
		// 2-pointer struct root expands to 2 physical slots -> runtime.gcPush2.
		if countCallSym(got, "runtime.gcPush2") != 1 {
			t.Fatalf("expected runtime.gcPush2 for 2-pointer struct root, got %d", countCallSym(got, "runtime.gcPush2"))
		}
		if countCallSym(got, "runtime.gcPop") != 1 {
			t.Fatalf("expected 1 runtime.gcPop on loop exit trampoline, got %d", countCallSym(got, "runtime.gcPop"))
		}
	})
}

func TestAttachRuntimeInlineHooksConsolidated(t *testing.T) {
	if err := gcshadow.AttachRuntimeInlineHooks(nil, 8); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks(nil): %v", err)
	}
	if err := gcshadow.AttachRuntimeInlineHooks(lir.NewCGU("bad", 8), 16); err == nil {
		t.Fatal("expected error for unsupported wordSize 16")
	}

	cgu := lir.NewCGU("example.com/hooks_all", 8)
	voidT, ptrT := cgu.AddType(lir.PhysVoid, 0, 1), cgu.AddType(lir.PhysPtr, 8, 8)
	i32T, i64T := cgu.AddType(lir.PhysI32, 4, 4), cgu.AddType(lir.PhysI64, 8, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/hooks_all.Hot", Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: i64T}}},
	})
	b0 := fn.AddBlock()
	dst, val, sz := fn.AddValue(b0, lir.OpParam, ptrT, 0, "dst"), fn.AddValue(b0, lir.OpParam, ptrT, 1, "val"), fn.AddValue(b0, lir.OpParam, i64T, 2, "sz")
	frame := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 64, "sf")
	tls := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.tlsPtr")
	ctx := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.getClosureCtx")
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.setClosureCtx", ctx)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPush", tls, frame)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPushN", tls, frame)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.coroSuspend", fn.AddValue(b0, lir.OpConstInt, i32T, 1, ""), frame)
	var wbs []ssa.ValueID
	for range 6 {
		wbs = append(wbs, fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", dst, val))
	}
	wbRange := fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrierRange", dst, sz)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPop", tls, frame)
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	initFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/hooks_all.init", Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
	})
	ib0 := initFn.AddBlock()
	initWB := initFn.AddValue(ib0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier",
		initFn.AddValue(ib0, lir.OpParam, ptrT, 0, "dst"), initFn.AddValue(ib0, lir.OpParam, ptrT, 1, "val"))
	initFn.SetBlock(ib0, lir.BlockRet, nil, nil)

	if err := gcshadow.AttachRuntimeInlineHooks(cgu, 0); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks: %v", err)
	}
	for _, sym := range []string{"runtime.tlsPtr", "runtime.getClosureCtx", "runtime.setClosureCtx", "runtime.gcPush", "runtime.gcPushN", "runtime.gcPop", "runtime.coroSuspend", "__llgo.inline.gcWriteBarrierCond", "__llgo.inline.gcWriteBarrierRangeCond"} {
		if hf := cgu.Func(sym); hf == nil || hf.NumBlocks() == 0 {
			t.Fatalf("missing attached inline hook %q", sym)
		}
	}
	for i, id := range wbs {
		if fn.Value(id).AuxSym != "__llgo.inline.gcWriteBarrierCond" {
			t.Fatalf("wb[%d] = %q, want coalesced inline wrapper", i, fn.Value(id).AuxSym)
		}
	}
	if fn.Value(wbRange).AuxSym != "__llgo.inline.gcWriteBarrierRangeCond" || initFn.Value(initWB).AuxSym != "runtime.gcWriteBarrier" {
		t.Fatalf("unexpected WB rewrite: range=%q init=%q", fn.Value(wbRange).AuxSym, initFn.Value(initWB).AuxSym)
	}
	sawPlain, sawAtomic, sawExpect := false, false, false
	for vi := range fn.Block(0).NumValues() {
		op := fn.Block(0).Value(vi).Op
		sawPlain, sawAtomic = sawPlain || op == lir.OpLoad, sawAtomic || op == lir.OpAtomicLoad
	}
	for vi := range cgu.Func("__llgo.inline.gcWriteBarrierCond").Block(0).NumValues() {
		v := cgu.Func("__llgo.inline.gcWriteBarrierCond").Block(0).Value(vi)
		sawExpect = sawExpect || (v.Op == lir.OpLLVMIntrinsic && v.AuxSym == "llvm.expect.i1")
	}
	if !sawPlain || sawAtomic || !sawExpect {
		t.Fatalf("inline gcWriteBarrier ops: plain=%v atomic=%v expect=%v", sawPlain, sawAtomic, sawExpect)
	}
}
