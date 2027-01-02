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
