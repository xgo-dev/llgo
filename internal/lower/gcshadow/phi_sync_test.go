package gcshadow_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestGCShadowColdWBOutliningPreservesHotInline(t *testing.T) {
	cgu := lir.NewCGU("example.com/wboutline", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/wboutline.Mixed",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
	})
	b0 := fn.AddBlock()
	dst := fn.AddValue(b0, lir.OpParam, ptrT, 0, "dst")
	val := fn.AddValue(b0, lir.OpParam, ptrT, 1, "val")
	wbHot := fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", dst, val)
	wbCold := fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", dst, val)
	fn.Value(wbCold).AddFlags(lir.FlagCold)
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	coldFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/wboutline.Cold$resume",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrCold | lir.AttrMinSize,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
	})
	cb0 := coldFn.AddBlock()
	cdst := coldFn.AddValue(cb0, lir.OpParam, ptrT, 0, "dst")
	cval := coldFn.AddValue(cb0, lir.OpParam, ptrT, 1, "val")
	wbColdFn := coldFn.AddValue(cb0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", cdst, cval)
	coldFn.SetBlock(cb0, lir.BlockRet, nil, nil)

	if err := gcshadow.AttachRuntimeInlineHooks(cgu, 8); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks: %v", err)
	}
	if fn.Value(wbHot).AuxSym != "__llgo.inline.gcWriteBarrier" {
		t.Fatalf("hot WB = %q, want __llgo.inline.gcWriteBarrier", fn.Value(wbHot).AuxSym)
	}
	if fn.Value(wbCold).AuxSym != "runtime.gcWriteBarrier" {
		t.Fatalf("FlagCold WB = %q, want direct runtime.gcWriteBarrier", fn.Value(wbCold).AuxSym)
	}
	if coldFn.Value(wbColdFn).AuxSym != "runtime.gcWriteBarrier" {
		t.Fatalf("AttrCold func WB = %q, want direct runtime.gcWriteBarrier", coldFn.Value(wbColdFn).AuxSym)
	}
}

func TestGCShadowPhiEdgeTranslationAndLoopVariantSoundness(t *testing.T) {
	cgu := lir.NewCGU("example.com/phisync", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	ty := gcshadow.Types{VoidT: voidT, I8T: i8T, I32T: i32T, WordT: i64T, PtrT: ptrT, WordSize: 8, AddrSize: 8}

	// Loop with a loop-variant pointer Phi `p = phi(initPtr, next)`:
	// back-edge carries old `p` in slot 0 while next iteration assigns `next`,
	// so loop header MUST re-store `p` before the safepoint call (soundness!).
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/phisync.LoopVariant",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i1T}}, Results: []lir.TypeID{ptrT}},
	})
	b0 := fn.AddBlock()
	bLoop := fn.AddBlock()
	bExit := fn.AddBlock()

	initPtr := fn.AddValue(b0, lir.OpParam, ptrT, 0, "initPtr")
	cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
	sp0 := fn.AddValue(b0, lir.OpCall, voidT, 0, "example.com/phisync.tick", initPtr)
	fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

	phi := fn.AddValue(bLoop, lir.OpPhi, ptrT, 0, "")
	sp1 := fn.AddValue(bLoop, lir.OpCall, ptrT, 0, "example.com/phisync.step", phi)
	// Keep phi live across sp1 so liveness assigns it a shadow slot at sp1.
	_ = fn.AddValue(bLoop, lir.OpCall, voidT, 0, "example.com/phisync.observe", phi)
	fn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bLoop, bExit})
	fn.SetValueArgs(phi, initPtr, sp1)

	fn.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{phi}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{initPtr: true, phi: true, sp1: true},
			Safepoints: map[ssa.ValueID]bool{sp0: true, sp1: true},
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.ProfilePrecise.Caps(), nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	// Verify bLoop stores phi into shadow frame before calling step (not wrongly elided).
	postFn := cgu.Func("example.com/phisync.LoopVariant")
	bLoopPost := postFn.Block(1)
	storesBeforeStep := 0
	for vi := range bLoopPost.NumValues() {
		v := bLoopPost.Value(vi)
		if v.Op == lir.OpCall && v.AuxSym == "example.com/phisync.step" {
			break
		}
		if v.Op == lir.OpStore {
			storesBeforeStep++
		}
	}
	if storesBeforeStep == 0 {
		t.Fatal("loop-variant OpPhi store before safepoint was unsoundly elided")
	}
}

func TestGCShadowDiamondPhiColdEdgeSyncElidesJoinSpill(t *testing.T) {
	cgu := lir.NewCGU("example.com/phisync2", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	ty := gcshadow.Types{VoidT: voidT, I8T: i8T, I32T: i32T, WordT: i64T, PtrT: ptrT, WordSize: 8, AddrSize: 8}

	// Single-slot diamond:
	//   b0 (sp0 keeps a live in slot 0) -> {bHot (spHot keeps a in slot 0), bCold (0-safepoint loads b)} -> bJoin(phi(a,b), spJoin).
	// Cold edge bCold must sync slot 0 = b so bJoin elides spilling phi before spJoin.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/phisync2.Diamond",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i1T}}, Results: []lir.TypeID{ptrT}},
	})
	b0 := fn.AddBlock()
	bHot := fn.AddBlock()
	bCold := fn.AddBlock()
	bJoin := fn.AddBlock()

	a := fn.AddValue(b0, lir.OpParam, ptrT, 0, "a")
	cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
	sp0 := fn.AddValue(b0, lir.OpCall, voidT, 0, "example.com/phisync2.enter", a)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bHot, bCold})

	spHot := fn.AddValue(bHot, lir.OpCall, voidT, 0, "example.com/phisync2.hot", a)
	fn.SetBlock(bHot, lir.BlockPlain, nil, []ssa.BlockID{bJoin})

	gAddr := fn.AddValue(bCold, lir.OpSymAddr, ptrT, 0, "example.com/phisync2.alt")
	b := fn.AddValue(bCold, lir.OpLoad, ptrT, 8, "", gAddr)
	fn.SetBlock(bCold, lir.BlockPlain, nil, []ssa.BlockID{bJoin})

	phi := fn.AddValue(bJoin, lir.OpPhi, ptrT, 0, "")
	spJoin := fn.AddValue(bJoin, lir.OpCall, voidT, 0, "example.com/phisync2.join", phi)
	fn.SetBlock(bJoin, lir.BlockRet, []ssa.ValueID{phi}, nil)
	fn.SetValueArgs(phi, a, b)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{a: true, b: true, phi: true},
			Safepoints: map[ssa.ValueID]bool{sp0: true, spHot: true, spJoin: true},
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.ProfilePrecise.Caps(), nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	postFn := cgu.Func("example.com/phisync2.Diamond")
	bColdPost := postFn.Block(2)
	coldStores := 0
	for vi := range bColdPost.NumValues() {
		if bColdPost.Value(vi).Op == lir.OpStore {
			coldStores++
		}
	}
	if coldStores == 0 {
		t.Fatal("expected cold-edge sync store in bCold")
	}
	bJoinPost := postFn.Block(3)
	storesBeforeJoin := 0
	for vi := range bJoinPost.NumValues() {
		v := bJoinPost.Value(vi)
		if v.Op == lir.OpCall && v.AuxSym == "example.com/phisync2.join" {
			break
		}
		if v.Op == lir.OpStore {
			storesBeforeJoin++
		}
	}
	if storesBeforeJoin != 0 {
		t.Fatalf("expected bJoin to elide phi spill via cold-edge sync, got %d stores", storesBeforeJoin)
	}
}

func TestGCShadowFullOverwriteElidesRedundantEntryZero(t *testing.T) {
	cgu := lir.NewCGU("example.com/fullover", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	ty := gcshadow.Types{VoidT: voidT, I8T: i8T, I32T: i32T, WordT: i64T, PtrT: ptrT, WordSize: 8, AddrSize: 8}

	// Slot is 24B, overwritten in full via OpMemmove before any read or safepoint,
	// so entry block must skip redundant prologue OpMemset zeroing of slot.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/fullover.LoadAndCall",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}, Results: []lir.TypeID{ptrT}},
	})
	b0 := fn.AddBlock()
	src := fn.AddValue(b0, lir.OpParam, ptrT, 0, "src")
	slot := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 24, "agg_slot")
	sz := fn.AddValue(b0, lir.OpConstInt, i64T, 24, "")
	_ = fn.AddValue(b0, lir.OpMemmove, voidT, 8, "", slot, src, sz)
	sp := fn.AddValue(b0, lir.OpCall, voidT, 0, "example.com/fullover.tick", slot)
	loaded := fn.AddValue(b0, lir.OpLoad, ptrT, 8, "", slot)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{loaded}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{src: true, loaded: true},
			Safepoints: map[ssa.ValueID]bool{sp: true},
		},
		StackRanges: []gcshadow.StackRange{{Slot: slot, Offset: 0, RTTISym: "rtti.agg24"}},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.ProfilePrecise.Caps(), nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	postFn := cgu.Func("example.com/fullover.LoadAndCall")
	b0Post := postFn.Block(0)
	for vi := range b0Post.NumValues() {
		if b0Post.Value(vi).Op == lir.OpMemset {
			t.Fatal("full-overwrite StackRange slot emitted redundant prologue OpMemset")
		}
	}
}

func TestGCShadowHoistsLoopInvariantRootToPreheader(t *testing.T) {
	cgu := lir.NewCGU("example.com/hoistroot", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	ty := gcshadow.Types{VoidT: voidT, I8T: i8T, I32T: i32T, WordT: i64T, PtrT: ptrT, WordSize: 8, AddrSize: 8}

	// b0 (no safepoint, BlockPlain -> bLoop) -> bLoop (safepoint keeping invRoot live) -> {bLoop, bExit}.
	// invRoot must be hoisted onto b0 so bLoop executes zero per-iteration shadow root stores.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/hoistroot.LoopInv",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i1T}}, Results: []lir.TypeID{ptrT}},
	})
	b0 := fn.AddBlock()
	bLoop := fn.AddBlock()
	bExit := fn.AddBlock()

	invRoot := fn.AddValue(b0, lir.OpParam, ptrT, 0, "invRoot")
	cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
	fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

	sp := fn.AddValue(bLoop, lir.OpCall, voidT, 0, "example.com/hoistroot.tick", invRoot)
	fn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bLoop, bExit})

	fn.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{invRoot}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{invRoot: true},
			Safepoints: map[ssa.ValueID]bool{sp: true},
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.ProfilePrecise.Caps(), nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	postFn := cgu.Func("example.com/hoistroot.LoopInv")
	bLoopPost := postFn.Block(1)
	loopStores := 0
	for vi := range bLoopPost.NumValues() {
		if bLoopPost.Value(vi).Op == lir.OpStore {
			loopStores++
		}
	}
	if loopStores != 0 {
		t.Fatalf("loop-invariant shadow root still stored %d time(s) inside bLoop, want 0 (hoisted to b0)", loopStores)
	}
	b0Stores := 0
	for vi := range postFn.Block(0).NumValues() {
		if postFn.Block(0).Value(vi).Op == lir.OpStore {
			b0Stores++
		}
	}
	if b0Stores == 0 {
		t.Fatal("expected hoisted shadow root store in preheader b0")
	}
}
