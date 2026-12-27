package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestCompressPreSplitAllocaAndCSE(t *testing.T) {
	t.Run("SingleStoreAndZeroStoreAllocaEliminated", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.SingleStore", sig)
		b0 := fb.NewBlock()
		m := fb.InitMem()
		ch := fb.Param(0)
		x := fb.Param(1)

		// Single-dominating-store alloca live across suspend.
		slot1, m1 := b0.AddMemOp(goir.OpAlloc, m, 0, 0, i64, []goir.TypeID{ptrI64})
		_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, slot1[0].ID(), x)
		// Zero-store alloca loaded across suspend.
		slotZero, m3 := b0.AddMemOp(goir.OpAlloc, m2.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
		// Dead alloca stored once and never read.
		slotDead, m4 := b0.AddMemOp(goir.OpAlloc, m3.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
		_, m5 := b0.AddMemOp(goir.OpStore, m4.ID(), 0, 0, 0, nil, slotDead[0].ID(), x)

		recv, m6 := b0.AddMemOp(goir.OpChanRecv, m5.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		v1, m7 := b0.AddMemOp(goir.OpLoad, m6.ID(), 0, 0, 0, []goir.TypeID{i64}, slot1[0].ID())
		vz, _ := b0.AddMemOp(goir.OpLoad, m7.ID(), 0, 0, 0, []goir.TypeID{i64}, slotZero[0].ID())
		s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, v1[0].ID(), vz[0].ID())
		sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), recv[0].ID())
		b0.Set(goir.Ret(sum.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.SingleStore", LocalSuspend: true})
		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		fl := layouts["demo.SingleStore"]
		if fl == nil {
			t.Fatal("expected FrameLayout for demo.SingleStore")
		}
		if len(fl.PromotedAllocs()) != 0 {
			t.Fatalf("expected 0 promoted heap allocs after single/zero/dead alloca compression, got %d", len(fl.PromotedAllocs()))
		}
		if got := countOp(out.Func("demo.SingleStore"), goir.OpHeapAlloc); got != 0 {
			t.Fatalf("expected 0 OpHeapAlloc in entry, got %d", got)
		}
		if len(fl.PtrSlots()) != 0 {
			t.Fatalf("expected 0 pointer slots (only scalar x spilled), got %d", len(fl.PtrSlots()))
		}
	})

	t.Run("ResultSlotPreservedAndSameSegmentCSE", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		pairT := pkg.AddStructType("demo.Pair", []goir.FieldDesc{
			{Name: "A", TypeID: i64},
			{Name: "B", TypeID: i64},
		})
		ptrPair := pkg.AddPointerType(pairT)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrPair, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.CSESegment", sig)
		b0 := fb.NewBlock()
		m := fb.InitMem()
		ch := fb.Param(0)
		p := fb.Param(1)
		x := fb.Param(2)

		// Named result slot must NOT be eliminated by pre-split alloca compression.
		resSlot, m1 := b0.AddMemOp(goir.OpAlloc, m, 0, 0, i64, []goir.TypeID{ptrI64})
		fb.SetResultSlots([]ssa.ValueID{resSlot[0].ID()})
		_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, resSlot[0].ID(), x)

		// Duplicate pure OpAdd and OpFieldAddr inside the same suspend-free segment.
		c7 := b0.AddConstInt(i64, 7)
		a1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, x, c7.ID())
		a2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, c7.ID(), x)
		f1 := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, p)
		f2 := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, p)
		l1, m3 := b0.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, f1.ID())
		l2, m4 := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, f2.ID())
		pre := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, a1.ID(), a2.ID())
		pre2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, l1[0].ID(), l2[0].ID())
		totPre := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, pre.ID(), pre2.ID())

		recv, m5 := b0.AddMemOp(goir.OpChanRecv, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		// Duplicate pure expression AFTER suspend must NOT be CSE'd across suspend.
		aPost := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, x, c7.ID())
		rv, _ := b0.AddMemOp(goir.OpLoad, m5.ID(), 0, 0, 0, []goir.TypeID{i64}, resSlot[0].ID())
		s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, totPre.ID(), recv[0].ID())
		s2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), aPost.ID())
		s3 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s2.ID(), rv[0].ID())
		b0.Set(goir.Ret(s3.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.CSESegment", LocalSuspend: true})
		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		fl := layouts["demo.CSESegment"]
		if len(fl.PromotedAllocs()) != 1 {
			t.Fatalf("named ResultSlot must NOT be eliminated by pre-split alloca compression, got %d promoted allocs", len(fl.PromotedAllocs()))
		}
		// f1 and f2 were deduplicated in entry before suspend (only 1 FieldAddr on p).
		entry := out.Func("demo.CSESegment")
		pFieldAddrs := 0
		for bi := range entry.NumBlocks() {
			b := entry.BlockAt(bi)
			for vi := range b.NumValues() {
				v := entry.Value(b.ValueID(vi))
				if v.Op() == goir.OpFieldAddr && v.Arg(0).Type().Identical(out.Type(ptrPair)) {
					pFieldAddrs++
				}
			}
		}
		if pFieldAddrs != 1 {
			t.Fatalf("expected same-segment CSE to collapse 2 FieldAddrs on *Pair to 1, got %d", pFieldAddrs)
		}
	})
}

func TestRematConsolidationAndUintptrEscapesSafety(t *testing.T) {
	t.Run("MultiFieldBaseConsolidationAndGlobalZeroSlots", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		recT := pkg.AddStructType("demo.Rec", []goir.FieldDesc{
			{Name: "A", TypeID: i64},
			{Name: "B", TypeID: i64},
			{Name: "C", TypeID: i64},
		})
		ptrRec := pkg.AddPointerType(recT)
		pkg.AddGlobal(goir.Global{Sym: "demo.globalRec", TypeID: recT, Align: 8})
		gRec := pkg.AddSymbol("demo.globalRec")

		sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrRec}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.MultiField", sig)
		b0 := fb.NewBlock()
		ch := fb.Param(0)
		r := fb.Param(1)

		// 3 field pointers derived from base pointer r + 1 from globalRec.
		fa := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, r)
		fbld := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 1, 0, 0, r)
		fc := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 2, 0, 0, r)
		ga := b0.AddOp(goir.OpGlobalAddr, ptrRec, ssa.NoValue, 0, gRec, 0)
		gf := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, ga.ID())

		recv, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch)
		la, m2 := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, fa.ID())
		lb, m3 := b0.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, fbld.ID())
		lc, m4 := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, fc.ID())
		lg, _ := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, gf.ID())

		s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, la[0].ID(), lb[0].ID())
		s2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, lc[0].ID(), lg[0].ID())
		s3 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), s2.ID())
		tot := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s3.ID(), recv[0].ID())
		b0.Set(goir.Ret(tot.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.MultiField", LocalSuspend: true})
		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower: %v", err)
		}
		fl := layouts["demo.MultiField"]
		if len(fl.Slots) != 1 {
			t.Fatalf("expected 3 field addrs + global field addr to consolidate into 1 base slot, got %d slots: %+v", len(fl.Slots), fl.Slots)
		}
		if !fl.Slots[0].Type.Identical(pkg.Type(ptrRec)) {
			t.Fatalf("expected consolidated slot type *demo.Rec, got %s", fl.Slots[0].Type)
		}
		if !out.Func("demo.MultiField$resume").Valid() {
			t.Fatal("missing $resume")
		}
	})

	t.Run("UintptrEscapesNeverRematsGCPtrAndScansUintptr", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		uiptr := pkg.AddBasicType(goir.TypeUintptr)

		sig := pkg.AddFuncType([]goir.TypeID{uptr, uiptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.UintptrEsc", sig)
		fb.SetPolicy(goir.PolicyUintptrEscapes)
		b0 := fb.NewBlock()
		ch := fb.Param(0)
		u := fb.Param(1)

		// Convert uintptr -> unsafe.Pointer -> *int64 before suspend; both u and p
		// are used after suspend. Remat MUST NOT discard p and recompute it from u!
		rawP := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, u)
		typedP := b0.AddOp(goir.OpConvert, ptrI64, ssa.NoValue, 0, 0, ptrI64, rawP.ID())

		recv, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch)
		lv, _ := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, typedP.ID())
		u64 := b0.AddOp(goir.OpConvert, i64, ssa.NoValue, 0, 0, i64, u)
		s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, lv[0].ID(), u64.ID())
		tot := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), recv[0].ID())
		b0.Set(goir.Ret(tot.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.UintptrEsc", LocalSuspend: true})
		layouts := make(map[string]*coro.FrameLayout)
		if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts}); err != nil {
			t.Fatalf("Lower: %v", err)
		}
		fl := layouts["demo.UintptrEsc"]
		if len(fl.PtrSlots()) < 2 {
			t.Fatalf("PolicyUintptrEscapes must keep BOTH uintptr and GC pointer in scanned PtrSlots (never remat GC ptr from uintptr), got %d PtrSlots: %+v", len(fl.PtrSlots()), fl.Slots)
		}
		// Every slot (both uintptr and *int64) must have its PtrBitmap bit set.
		for _, sl := range fl.Slots {
			word := sl.Offset / fl.ABI.WordSize
			if int(word/8) >= len(fl.PtrBitmap) || (fl.PtrBitmap[word/8]&(1<<uint(word%8))) == 0 {
				t.Fatalf("slot %+v word %d not set in PtrBitmap %x under PolicyUintptrEscapes", sl, word, fl.PtrBitmap)
			}
		}
	})
}

func TestColorCrossTypeScalarAndTightPtrData(t *testing.T) {
	t.Run("DisjointScalarsShareSlots", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		f64 := pkg.AddBasicType(goir.TypeFloat64)
		u32 := pkg.AddBasicType(goir.TypeUint32)
		i32 := pkg.AddBasicType(goir.TypeInt32)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, f64, i32, u32}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.ScalarColor", sig)
		b0 := fb.NewBlock()
		ch := fb.Param(0)
		vi64 := fb.Param(1)
		vf64 := fb.Param(2)
		vi32 := fb.Param(3)
		vu32 := fb.Param(4)

		// Site 1: vi64 and vi32 live across site 1 ONLY.
		// Site 2: vf64 and vu32 live across site 2 ONLY.
		// Wait: vf64/vu32 are params, so define them after site 1 via pure ops
		// so they do NOT interfere with vi64/vi32!
		r1, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch)
		vi32Ext := b0.AddOp(goir.OpConvert, i64, ssa.NoValue, 0, 0, i64, vi32)
		use1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, vi64, vi32Ext.ID())
		fval := b0.AddOp(goir.OpConvert, f64, ssa.NoValue, 0, 0, f64, use1.ID())
		uval := b0.AddOp(goir.OpConvert, u32, ssa.NoValue, 0, 0, u32, r1[0].ID())
		_ = vf64
		_ = vu32

		r2, _ := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		fi := b0.AddOp(goir.OpConvert, i64, ssa.NoValue, 0, 0, i64, fval.ID())
		ui := b0.AddOp(goir.OpConvert, i64, ssa.NoValue, 0, 0, i64, uval.ID())
		s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, fi.ID(), ui.ID())
		tot := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), r2[0].ID())
		b0.Set(goir.Ret(tot.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.ScalarColor", LocalSuspend: true})
		layouts := make(map[string]*coro.FrameLayout)
		if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts}); err != nil {
			t.Fatalf("Lower: %v", err)
		}
		fl := layouts["demo.ScalarColor"]
		// Disjoint (int64, float64) share 1 8B slot and disjoint (int32, uint32) share 1 4B slot -> 2 scalar slots total!
		scalarSlots := len(fl.Slots) - len(fl.PtrSlots())
		if scalarSlots != 2 {
			t.Fatalf("expected disjoint (int64+float64) and (int32+uint32) to pack into 2 scalar slots, got %d: %+v", scalarSlots, fl.Slots)
		}
	})

	t.Run("TightPtrDataTrailingNonPtrOrder", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		strT := pkg.AddBasicType(goir.TypeString)
		slT := pkg.AddSliceType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		// Pass slice first, string second, *int64 third to ensure sorting (not
		// ValueID order) places *int64 first, string second, []int64 last.
		sig := pkg.AddFuncType([]goir.TypeID{uptr, slT, strT, ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.TightPtrData", sig)
		b0 := fb.NewBlock()
		ch, sl, st, p := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3)

		r, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch)
		lp, _ := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, p)
		sLen := b0.AddOp(goir.OpStringLen, i64, ssa.NoValue, 0, 0, 0, st)
		slCap := b0.AddOp(goir.OpSliceCap, i64, ssa.NoValue, 0, 0, 0, sl)
		a := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, lp[0].ID(), sLen.ID())
		b := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, slCap.ID(), r[0].ID())
		tot := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, a.ID(), b.ID())
		b0.Set(goir.Ret(tot.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.TightPtrData", LocalSuspend: true})
		layouts := make(map[string]*coro.FrameLayout)
		if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts}); err != nil {
			t.Fatalf("Lower: %v", err)
		}
		fl := layouts["demo.TightPtrData"]
		// Header=24B, *int64 @24 (0 trailing), string @32 (8 trailing), []int64 @48 (16 trailing).
		// Last pointer word is []int64.Data @48 -> PtrData == 56 (vs 72 if []int64 came first!).
		if fl.PtrData != 56 {
			t.Fatalf("expected tight PtrData=56 (*int64@24, string@32, []int64@48), got %d (slots=%+v)", fl.PtrData, fl.Slots)
		}
	})
}

func TestTailSuspendPassthroughAndUnsafeAllocaPromo(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrI64 := pkg.AddPointerType(i64)
	calleeSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("demo.SuspCallee", calleeSig)
	symCallee := pkg.AddSymbol("demo.SuspCallee")
	pkg.NewFunc("demo.Clean", pkg.AddFuncType(nil, nil, directive.CallConvGo, false))
	symClean := pkg.AddSymbol("demo.Clean")

	// 1. Pure tail-suspend wrapper passing &local to tail callee -> NO $resume,
	//    0 OpCoroAllocFrame, AND local OpAlloc promoted to OpHeapAlloc!
	{
		wrapSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.TailLocalAddr", wrapSig)
		b0 := fb.NewBlock()
		loc, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
		_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, loc[0].ID(), fb.Param(0))
		res, _ := b0.AddCall(m2.ID(), symCallee, []goir.TypeID{i64}, loc[0].ID())
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
	}

	// 2. Early-exit pre-suspend tail site dropped while non-tail site stays.
	{
		mixSig := pkg.AddFuncType([]goir.TypeID{boolT, ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.EarlyTailAndMid", mixSig)
		b0 := fb.NewBlock()
		bTail := fb.NewBlock()
		bMid := fb.NewBlock()
		b0.Set(goir.If(fb.Param(0), bTail.BlockID(), bMid.BlockID()))

		rTail, _ := bTail.AddCall(fb.InitMem(), symCallee, []goir.TypeID{i64}, fb.Param(1))
		bTail.Set(goir.Ret(rTail[0].ID()))

		rMid, _ := bMid.AddCall(fb.InitMem(), symCallee, []goir.TypeID{i64}, fb.Param(1))
		c1 := bMid.AddConstInt(i64, 1)
		sum := bMid.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, rMid[0].ID(), c1.ID())
		bMid.Set(goir.Ret(sum.ID()))
		pkg.AddFunc(fb)
	}

	// 3. Negative control: function with defer MUST NOT use tail passthrough.
	{
		defSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.TailWithDefer", defSig)
		b0 := fb.NewBlock()
		_, m1 := b0.AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symClean, 0, nil)
		res, m2 := b0.AddCall(m1.ID(), symCallee, []goir.TypeID{i64}, fb.Param(0))
		_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
	}

	// 4. Negative control: large-aggregate / sret return (> 64B) MUST NOT use
	//    tail passthrough (avoids falling through to sret OpMemmove/OpStore on
	//    OpUndef suspend returns).
	arr16 := pkg.AddArrayType(i64, 16) // 128B > CoroCursorMaxRetBytes (64B)
	bigSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{arr16}, directive.CallConvGo, false)
	pkg.NewFunc("demo.BigCallee", bigSig)
	symBigCallee := pkg.AddSymbol("demo.BigCallee")
	{
		fb := pkg.NewFuncBuilder("demo.TailLargeSRet", bigSig)
		b0 := fb.NewBlock()
		res, _ := b0.AddCall(fb.InitMem(), symBigCallee, []goir.TypeID{arr16}, fb.Param(0))
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
	}

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.SuspCallee", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.BigCallee", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.Clean"},
		goir.FuncSummary{Sym: "demo.TailLocalAddr", DirectCalls: []string{"demo.SuspCallee"}},
		goir.FuncSummary{Sym: "demo.EarlyTailAndMid", DirectCalls: []string{"demo.SuspCallee"}},
		goir.FuncSummary{Sym: "demo.TailWithDefer", DirectCalls: []string{"demo.SuspCallee", "demo.Clean"}},
		goir.FuncSummary{Sym: "demo.TailLargeSRet", DirectCalls: []string{"demo.BigCallee"}},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}

	if out.Func("demo.TailLocalAddr$resume").Valid() {
		t.Fatal("TailLocalAddr must not emit $resume")
	}
	tailFn := out.Func("demo.TailLocalAddr")
	if got := countOp(tailFn, goir.OpCoroAllocFrame); got != 0 {
		t.Fatalf("TailLocalAddr expected 0 OpCoroAllocFrame, got %d", got)
	}
	if got := countOp(tailFn, goir.OpHeapAlloc); got != 1 {
		t.Fatalf("TailLocalAddr must promote unsafe &local via promoteAllocsOnly, got %d OpHeapAlloc", got)
	}

	if fl := layouts["demo.EarlyTailAndMid"]; fl == nil || len(fl.Sites) != 1 {
		t.Fatalf("EarlyTailAndMid expected 1 kept site (early tail dropped), got %+v", fl)
	}
	if !out.Func("demo.TailWithDefer$resume").Valid() {
		t.Fatal("TailWithDefer must retain $resume when defer is present")
	}
	if !out.Func("demo.TailLargeSRet$resume").Valid() {
		t.Fatal("TailLargeSRet must retain $resume for >64B sret return signature")
	}
}

func TestSafepointFreeTailClearElisionAndSharedSuspendBlocks(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	pkg.NewFunc("demo.Touch", pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false))
	symTouch := pkg.AddSymbol("demo.Touch")

	// 1. Safepoint-free tail after suspend: zero dead pointer clears in $resume!
	{
		sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.NoSafepointTail", sig)
		b0 := fb.NewBlock()
		r, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		lv, _ := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(1))
		sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), lv[0].ID())
		b0.Set(goir.Ret(sum.ID()))
		pkg.AddFunc(fb)
	}

	// 2. Negative control: post-resume call IS a safepoint -> MUST clear pointer slot!
	{
		sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.WithSafepointTail", sig)
		b0 := fb.NewBlock()
		r, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		tv, _ := b0.AddCall(m1.ID(), symTouch, []goir.TypeID{i64}, fb.Param(1))
		sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), tv[0].ID())
		b0.Set(goir.Ret(sum.ID()))
		pkg.AddFunc(fb)
	}

	// 3. Compact 4-site function: shared bSuspCommon (1 OpCoroAllocFrame in entry)
	//    and shared bResuspCommon (1 OpCoroSuspend in $resume).
	{
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.FourSites", sig)
		b0 := fb.NewBlock()
		ch, x := fb.Param(0), fb.Param(1)
		r1, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch)
		a1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r1[0].ID(), x)
		r2, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		a2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, a1.ID(), r2[0].ID())
		r3, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		a3 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, a2.ID(), r3[0].ID())
		r4, _ := b0.AddMemOp(goir.OpChanRecv, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		a4 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, a3.ID(), r4[0].ID())
		b0.Set(goir.Ret(a4.ID()))
		pkg.AddFunc(fb)
	}

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.Touch"},
		goir.FuncSummary{Sym: "demo.NoSafepointTail", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.WithSafepointTail", LocalSuspend: true, DirectCalls: []string{"demo.Touch"}},
		goir.FuncSummary{Sym: "demo.FourSites", LocalSuspend: true},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("Lower: %v", err)
	}

	countNilSlotStore := func(fn goir.Func) int {
		n := 0
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op() == goir.OpStore && v.NumArgs() >= 2 &&
					v.Arg(0).Op() == goir.OpFieldAddr && v.Arg(0).AuxInt() >= 4 &&
					v.Arg(1).Op() == goir.OpConstNil {
					n++
				}
			}
		}
		return n
	}

	if got := countNilSlotStore(out.Func("demo.NoSafepointTail$resume")); got != 0 {
		t.Fatalf("NoSafepointTail$resume expected 0 dead pointer-slot clears, got %d", got)
	}
	if got := countNilSlotStore(out.Func("demo.WithSafepointTail$resume")); got != 1 {
		t.Fatalf("WithSafepointTail$resume must preserve 1 pointer-slot clear before safepoint call, got %d", got)
	}
	if got := countOp(out.Func("demo.FourSites"), goir.OpCoroAllocFrame); got != 1 {
		t.Fatalf("FourSites entry expected 1 shared OpCoroAllocFrame across 4 sites, got %d", got)
	}
	if got := countOp(out.Func("demo.FourSites$resume"), goir.OpCoroSuspend); got != 1 {
		t.Fatalf("FourSites$resume expected 1 shared OpCoroSuspend across 3 re-suspend sites, got %d", got)
	}
}
