package coro_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestSaveBufClearsDeadPtrSlotsBeforeGC verifies that single-body coroutines
// using the O(S+V) saveBuf hub zero dead pointer fields inside $sbPtr$frame on
// exact live->dead transitions before any subsequent GC safepoint (both
// intra-block last-uses, post-KeepAlive deaths, and live->dead branch edges),
// while never clearing still-live anchor pointers.
func TestSaveBufClearsDeadPtrSlotsBeforeGC(t *testing.T) {
	pkg := goir.NewPackage("example.com/sbclear", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrI64 := pkg.AddPointerType(i64T)
	sliceByte := pkg.AddSliceType(u8T)

	sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	sigUsePtr := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	sigUseSlice := pkg.AddFuncType([]goir.TypeID{sliceByte}, nil, directive.CallConvGo, false)

	yieldSym := pkg.AddSymbol("example.com/sbclear.yield")
	gcSym := pkg.AddSymbol("runtime.GC")
	usePtrSym := pkg.AddSymbol("example.com/sbclear.usePtr")
	useSliceSym := pkg.AddSymbol("example.com/sbclear.useSlice")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbclear.yield", sigVoid))
	pkg.AddFunc(pkg.NewFuncBuilder("runtime.GC", sigVoid))
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbclear.usePtr", sigUsePtr))
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbclear.useSlice", sigUseSlice))

	// Wide multi-site function forcing saveBuf under OptimizeSize:
	//   param 0: cond (bool)
	//   param 1: anchor (*int64, live across GC until return)
	//   param 2: deadSlice ([]byte, dies intra-block before runtime.GC)
	//   param 3: deadBranchPtr (*int64, live in then-branch, dead in else-branch before runtime.GC)
	//   params 4..13: filler i64 values live across 3 yields to engage saveBuf under OptimizeSize.
	params := []goir.TypeID{boolT, ptrI64, sliceByte, ptrI64}
	for range 22 {
		params = append(params, i64T)
	}
	sigFn := pkg.AddFuncType(params, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/sbclear.BurstAndGC", sigFn)
	b0 := fb.NewBlock()
	bThen := fb.NewBlock()
	bElse := fb.NewBlock()
	bJoin := fb.NewBlock()

	cond := fb.Param(0)
	anchor := fb.Param(1)
	deadSlice := fb.Param(2)
	deadBranchPtr := fb.Param(3)
	fillers := make([]ssa.ValueID, 22)
	for i := range fillers {
		fillers[i] = fb.Param(4 + i)
	}

	m := fb.InitMem()
	// Yield 1..3 keep anchor, deadSlice, deadBranchPtr, and fillers in saveBuf.
	for step := range 3 {
		for i := range fillers {
			c := b0.AddConstInt(i64T, int64(step*10+i+1))
			fillers[i] = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, fillers[i], c.ID()).ID()
		}
		_, mNext := b0.AddCall(m, yieldSym, nil)
		m = mNext.ID()
	}
	// Last use of deadSlice before runtime.GC (intra-block death).
	_, mUseS := b0.AddCall(m, useSliceSym, nil, deadSlice)
	m = mUseS.ID()
	// Branch: then uses deadBranchPtr; else drops deadBranchPtr and runs runtime.GC().
	b0.Set(goir.If(cond, bThen.BlockID(), bElse.BlockID()))

	_, mThen := bThen.AddCall(m, usePtrSym, nil, deadBranchPtr)
	bThen.Set(goir.Plain(bJoin.BlockID()))

	_, mGC := bElse.AddCall(m, gcSym, nil)
	_, mYield3 := bElse.AddCall(mGC.ID(), yieldSym, nil)
	bElse.Set(goir.Plain(bJoin.BlockID()))

	mJoin := fb.AddPhi(bJoin.BlockID(), fb.Value(fb.InitMem()).TypeID(), mThen.ID(), mYield3.ID())
	// Keep anchor and fillers live after join.
	sum := fillers[0]
	for i := 1; i < len(fillers); i++ {
		sum = bJoin.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sum, fillers[i]).ID()
	}
	_, mFinal := bJoin.AddMemOp(goir.OpStore, mJoin, 0, 0, 0, nil, anchor, sum)
	_ = mFinal
	bJoin.Set(goir.Ret(anchor))
	pkg.AddFunc(fb)
	pkg.Freeze()

	facts := makeFacts("example.com/sbclear",
		goir.FuncSummary{Sym: "example.com/sbclear.yield", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/sbclear.BurstAndGC", LocalSuspend: true},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{
		Mode:         coro.ModeStackless,
		OptimizeSize: true,
	})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	fn := out.Func("example.com/sbclear.BurstAndGC")
	if !fn.Valid() {
		t.Fatalf("missing lowered function BurstAndGC")
	}
	// Verify saveBuf hub was selected ($sbPtr$frame).
	var ptrBufAlloc ssa.ValueID
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpSelectN && v.Type().Kind() == goir.TypePointer &&
				strings.HasSuffix(v.Type().Elem().Name(), "$sbPtr$frame") {
				ptrBufAlloc = v.ID()
			}
		}
	}
	if ptrBufAlloc == ssa.NoValue {
		t.Fatalf("expected $sbPtr$frame saveBuf alloc in BurstAndGC:\n%s", fn.String())
	}

	// Verify deadSlice (24B slice -> 8B OpMemZero of pointer prefix) AND
	// deadBranchPtr (8B *int64 -> OpStore ConstNil before usePtr in bThen AND
	// on entry to bElse before runtime.GC) are both cleared in $sbPtr$frame,
	// while anchor (field 0, live across all calls) is NEVER cleared.
	zeroedSlicePrefix := 0
	zeroedSinglePtrByField := make(map[int64]int)
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpMemZero:
				if v.NumArgs() >= 1 && v.Arg(0).Op() == goir.OpFieldAddr && v.Arg(0).ArgID(0) == ptrBufAlloc {
					if v.AuxInt() != 8 {
						t.Fatalf("expected 8-byte pointer-prefix OpMemZero for dead slice in ptrBuf, got %d:\n%s", v.AuxInt(), fn.String())
					}
					zeroedSlicePrefix++
				}
			case goir.OpStore:
				if v.NumArgs() >= 2 && v.Arg(0).Op() == goir.OpFieldAddr && v.Arg(0).ArgID(0) == ptrBufAlloc &&
					v.Arg(1).Op() == goir.OpConstNil {
					zeroedSinglePtrByField[v.Arg(0).AuxInt()]++
				}
			}
		}
	}
	if zeroedSlicePrefix != 1 {
		t.Fatalf("expected exactly 1 pointer-prefix OpMemZero for deadSlice in $sbPtr$frame, got %d:\n%s", zeroedSlicePrefix, fn.String())
	}
	if len(zeroedSinglePtrByField) != 1 {
		t.Fatalf("expected nil OpStore on exactly 1 pointer field (deadBranchPtr, never live anchor), got %v:\n%s", zeroedSinglePtrByField, fn.String())
	}
	for fIdx, cnt := range zeroedSinglePtrByField {
		if cnt != 2 {
			t.Fatalf("expected 2 nil OpStores on deadBranchPtr field %d (before usePtr in bThen + entry of bElse before GC), got %d:\n%s", fIdx, cnt, fn.String())
		}
	}
}

// TestSaveBufRetainsBlockRetAndRematBase verifies two critical soundness
// invariants of saveBuf.ptrBuf dead-slot clearing:
//  1. A saveBuf pointer returned via BlockRet after a trailing call (e.g.
//     rows.initContextClose(); return rows) MUST stay live in $sbPtr$frame
//     across the trailing call so BlockRet never loads nil.
//  2. A base pointer whose last direct use is OpFieldAddr(base, 0) where the
//     derived field pointer is rematerialized across a suspend site MUST NOT
//     be cleared in $sbPtr$frame before the suspend site, and IS cleared once
//     the site completes before a subsequent runtime.GC().
func TestSaveBufRetainsBlockRetAndRematBase(t *testing.T) {
	pkg := goir.NewPackage("example.com/sbsound", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	pairT := pkg.AddStructType("example.com/sbsound.Pair", []goir.FieldDesc{
		{Name: "a", TypeID: i64T},
		{Name: "b", TypeID: i64T},
	})
	ptrPair := pkg.AddPointerType(pairT)
	ptrI64 := pkg.AddPointerType(i64T)

	sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	sigUsePair := pkg.AddFuncType([]goir.TypeID{ptrPair}, nil, directive.CallConvGo, false)
	sigUseI64Ptr := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)

	yieldSym := pkg.AddSymbol("example.com/sbsound.yield")
	gcSym := pkg.AddSymbol("runtime.GC")
	initCloseSym := pkg.AddSymbol("example.com/sbsound.initClose")
	useFieldSym := pkg.AddSymbol("example.com/sbsound.useField")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbsound.yield", sigVoid))
	pkg.AddFunc(pkg.NewFuncBuilder("runtime.GC", sigVoid))
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbsound.initClose", sigUsePair))
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbsound.useField", sigUseI64Ptr))

	// param 0: retRows (*Pair, passed to initClose then returned via BlockRet)
	// param 1: rematBase (*Pair, last direct use is FieldAddr(&rematBase.b) before yield,
	//          rematerialized across yield, used by useField, then dead before runtime.GC)
	// params 2..23: filler i64 values live across 4 yields to force saveBuf.
	params := []goir.TypeID{ptrPair, ptrPair}
	for range 26 {
		params = append(params, i64T)
	}
	sigFn := pkg.AddFuncType(params, []goir.TypeID{ptrPair}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/sbsound.QueryAndRemat", sigFn)
	b0 := fb.NewBlock()

	retRows := fb.Param(0)
	rematBase := fb.Param(1)
	fillers := make([]ssa.ValueID, 26)
	for i := range fillers {
		fillers[i] = fb.Param(2 + i)
	}

	m := fb.InitMem()
	// Derive two field pointers from rematBase before the yields so
	// pruneCondRemat consolidates them onto rematBase in site.LiveAcross and
	// puts both FieldAddrs in site.rematValues (no direct use of rematBase after!).
	fa := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, rematBase).ID()
	fbField := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 1, 0, 0, rematBase).ID()

	for step := range 4 {
		for i := range fillers {
			c := b0.AddConstInt(i64T, int64(step*10+i+1))
			fillers[i] = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, fillers[i], c.ID()).ID()
		}
		_, mNext := b0.AddCall(m, yieldSym, nil)
		m = mNext.ID()
	}
	// Use both rematerialized field pointers after all yields, then run GC.
	_, mU1 := b0.AddCall(m, useFieldSym, nil, fa)
	_, mU2 := b0.AddCall(mU1.ID(), useFieldSym, nil, fbField)
	_, mGC := b0.AddCall(mU2.ID(), gcSym, nil)
	// Final call takes retRows right before BlockRet returns retRows.
	sum := fillers[0]
	for i := 1; i < len(fillers); i++ {
		sum = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sum, fillers[i]).ID()
	}
	rField := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, retRows).ID()
	_, mSt := b0.AddMemOp(goir.OpStore, mGC.ID(), 0, 0, 0, nil, rField, sum)
	_, mInit := b0.AddCall(mSt.ID(), initCloseSym, nil, retRows)
	_ = mInit
	b0.Set(goir.Ret(retRows))
	pkg.AddFunc(fb)
	pkg.Freeze()

	facts := makeFacts("example.com/sbsound",
		goir.FuncSummary{Sym: "example.com/sbsound.yield", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/sbsound.QueryAndRemat", LocalSuspend: true},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{
		Mode:         coro.ModeStackless,
		OptimizeSize: true,
	})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	fn := out.Func("example.com/sbsound.QueryAndRemat")
	if !fn.Valid() {
		t.Fatalf("missing QueryAndRemat")
	}
	var ptrBufAlloc ssa.ValueID
	var retRowsField int64 = -1
	var rematBaseField int64 = -1
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpSelectN && v.Type().Kind() == goir.TypePointer &&
				strings.HasSuffix(v.Type().Elem().Name(), "$sbPtr$frame") {
				ptrBufAlloc = v.ID()
			}
		}
	}
	if ptrBufAlloc == ssa.NoValue {
		t.Fatalf("expected $sbPtr$frame saveBuf alloc in QueryAndRemat:\n%s", fn.String())
	}
	// Identify which $sbPtr$frame field stores Param(0) (retRows) vs Param(1) (rematBase).
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpStore && v.NumArgs() >= 2 &&
				v.Arg(0).Op() == goir.OpFieldAddr && v.Arg(0).ArgID(0) == ptrBufAlloc &&
				v.Arg(1).Op() == goir.OpParam {
				switch v.Arg(1).AuxInt() {
				case 0:
					retRowsField = v.Arg(0).AuxInt()
				case 1:
					rematBaseField = v.Arg(0).AuxInt()
				}
			}
		}
	}
	if retRowsField < 0 || rematBaseField < 0 || retRowsField == rematBaseField {
		t.Fatalf("could not identify distinct retRows/rematBase fields in $sbPtr$frame: ret=%d remat=%d\n%s",
			retRowsField, rematBaseField, fn.String())
	}

	// 1. retRowsField MUST NEVER be zeroed (it is returned by BlockRet after initClose).
	// 2. rematBaseField MUST NOT be zeroed before the yields (entry segment), and
	//    MUST be cleared after the final yield before runtime.GC (sync + childDone).
	rematNilStores := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		sawYieldInBlk := false
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && out.Symbol(v.AuxSym()) == "example.com/sbsound.yield" {
				sawYieldInBlk = true
			}
			if v.Op() == goir.OpStore && v.NumArgs() >= 2 &&
				v.Arg(0).Op() == goir.OpFieldAddr && v.Arg(0).ArgID(0) == ptrBufAlloc &&
				v.Arg(1).Op() == goir.OpConstNil {
				fIdx := v.Arg(0).AuxInt()
				if fIdx == retRowsField {
					t.Fatalf("retRows field %d in $sbPtr$frame was prematurely zeroed before BlockRet:\n%s", fIdx, fn.String())
				}
				if fIdx == rematBaseField {
					if sawYieldInBlk {
						t.Fatalf("rematBase field %d was cleared inside yield block before suspend check:\n%s", fIdx, fn.String())
					}
					rematNilStores++
				}
			}
		}
	}
	if rematNilStores == 0 {
		t.Fatalf("expected rematBase field %d to be cleared after final yield before runtime.GC:\n%s", rematBaseField, fn.String())
	}
}

// TestSaveBufRematerializesSaveBufBackedFieldAcrossSuspend verifies the exact
// pattern where a derived field pointer rv = OpFieldAddr(env, 1) is:
//   - rematerialized at site 0 (where env is live in site 0 LiveAcross and rv
//     is in site 0 rematValues & DeadPtrSlot, so suspending at site 0 zeroes
//     rv's slot in frame -> ptrBuf), AND
//   - spilled in saveBuf at a later site 1 (where env is dead, so rv itself is
//     in site 1 LiveAcross -> isSaveBufVal(rv) == true).
//
// On resume at site 0 (emitChildDone), rv MUST be rematerialized and stored
// back into $sbPtr$frame so downstream loads from $sbPtr$frame never see nil.
func TestSaveBufRematerializesSaveBufBackedFieldAcrossSuspend(t *testing.T) {
	pkg := goir.NewPackage("example.com/sbremat", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	envT := pkg.AddStructType("example.com/sbremat.Env", []goir.FieldDesc{
		{Name: "a", TypeID: i64T},
		{Name: "b", TypeID: i64T},
	})
	ptrEnv := pkg.AddPointerType(envT)
	ptrI64 := pkg.AddPointerType(i64T)

	sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	sigUsePtr := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	yieldSym := pkg.AddSymbol("example.com/sbremat.yield")
	usePtrSym := pkg.AddSymbol("example.com/sbremat.usePtr")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbremat.yield", sigVoid))
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbremat.usePtr", sigUsePtr))

	params := []goir.TypeID{ptrEnv}
	for range 26 {
		params = append(params, i64T)
	}
	sigFn := pkg.AddFuncType(params, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/sbremat.EnvRematThenSpill", sigFn)
	b0 := fb.NewBlock()

	env := fb.Param(0)
	fillers := make([]ssa.ValueID, 26)
	for i := range fillers {
		fillers[i] = fb.Param(1 + i)
	}

	m := fb.InitMem()
	// Derive both fields of env before yield 0:
	//   - Across yield 0: BOTH fa and fbField are live -> pruneCondRemat keeps
	//     env in site 0 LiveAcross and puts BOTH fa & fbField in site 0 rematValues.
	//   - After yield 0: fa is consumed (last use of fa -> env no longer needed
	//     for 2 fields!).
	//   - Across yield 1..3: ONLY fbField is live -> pruneCondRemat keeps fbField
	//     directly in LiveAcross -> fbField is saveBuf-backed ($sbPtr$frame)!
	fa := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, env).ID()
	fbField := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 1, 0, 0, env).ID()

	// Yield 0 (site 0: fa & fbField rematerialized from env).
	_, mY0 := b0.AddCall(m, yieldSym, nil)
	// Consume fa right after yield 0.
	_, mU0 := b0.AddCall(mY0.ID(), usePtrSym, nil, fa)
	m = mU0.ID()

	// Yields 1..3 (only fbField + fillers live across -> fbField is in saveBuf!).
	for step := range 3 {
		for i := range fillers {
			c := b0.AddConstInt(i64T, int64(step*10+i+1))
			fillers[i] = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, fillers[i], c.ID()).ID()
		}
		_, mNext := b0.AddCall(m, yieldSym, nil)
		m = mNext.ID()
	}

	// Read fbField after yields 1..3 (reloaded from $sbPtr$frame!).
	ldRes, mLd := b0.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{i64T}, fbField)
	_ = mLd
	sum := ldRes[0].ID()
	for _, f := range fillers {
		sum = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sum, f).ID()
	}
	b0.Set(goir.Ret(sum))
	pkg.AddFunc(fb)
	pkg.Freeze()

	facts := makeFacts("example.com/sbremat",
		goir.FuncSummary{Sym: "example.com/sbremat.yield", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/sbremat.EnvRematThenSpill", LocalSuspend: true},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{
		Mode:         coro.ModeStackless,
		OptimizeSize: true,
	})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	fn := out.Func("example.com/sbremat.EnvRematThenSpill")
	if !fn.Valid() {
		t.Fatalf("missing EnvRematThenSpill")
	}

	// Locate $sbPtr$frame and verify that OpFieldAddr [1] of env (fbField) is
	// stored into $sbPtr$frame BOTH on initial entry AND in a resume childDone
	// block (count >= 2), proving emitChildDone restores saveBuf-backed remats.
	var ptrBufAlloc ssa.ValueID
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpSelectN && v.Type().Kind() == goir.TypePointer &&
				strings.HasSuffix(v.Type().Elem().Name(), "$sbPtr$frame") {
				ptrBufAlloc = v.ID()
			}
		}
	}
	if ptrBufAlloc == ssa.NoValue {
		t.Fatalf("expected $sbPtr$frame saveBuf alloc in EnvRematThenSpill:\n%s", fn.String())
	}
	fbFieldStores := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpStore && v.NumArgs() >= 2 &&
				v.Arg(0).Op() == goir.OpFieldAddr && v.Arg(0).ArgID(0) == ptrBufAlloc &&
				v.Arg(1).Op() == goir.OpFieldAddr && v.Arg(1).AuxInt() == 1 &&
				v.Arg(1).Arg(0).Type().Kind() == goir.TypePointer &&
				v.Arg(1).Arg(0).Type().Elem().Name() == "example.com/sbremat.Env" {
				fbFieldStores++
			}
		}
	}
	if fbFieldStores < 2 {
		t.Fatalf("expected fbField (FieldAddr [1] of Env) stored into $sbPtr$frame in both entry and resume emitChildDone (>= 2), got %d:\n%s",
			fbFieldStores, fn.String())
	}
}
