package simd

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (e *Emitter) tryLowerMemoryOp(cs callSpec) (ssa.ValueID, bool) {
	switch {
	case cs.name == "StoreArray":
		return e.lowerStoreArray(cs)
	case cs.name == "StoreArrayMasked":
		return e.lowerStoreArrayMasked(cs)
	case cs.name == "GetElem":
		return e.lowerGetElem(cs)
	case cs.name == "SetElem":
		return e.lowerSetElem(cs)
	case strings.HasPrefix(cs.name, "broadcast1To") && strings.HasSuffix(cs.name, "Masked"):
		return e.lowerBroadcastLane0Masked(cs)
	case strings.HasPrefix(cs.name, "broadcast1To"):
		return e.lowerBroadcastLane0(cs)
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerLoadArray(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	sh, ok := shapeOf(cs.resTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	ptr := cs.argVals[0]
	if e.EmitNilCheckPtr != nil {
		e.EmitNilCheckPtr(ptr)
	}
	elemAlign := max(int64(sh.elemBits/8), 1)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpLoad, dstT, elemAlign, "", ptr), true
}

// lowerLoadPart lowers amd64 simd/archsimd.Load<Vec>Part(s []T) (<Vec>, int)
// using llvm.masked.load on the partial branch so disabled lanes never fault
// across an adjacent guard page while full loads emit a direct vector load.
func (e *Emitter) lowerLoadPart(cs callSpec) ([]ssa.ValueID, bool) {
	if !e.isAMD64() || e.BindTuple == nil || len(cs.argVals) != 1 || len(cs.resTypes) != 2 {
		return nil, false
	}
	sh, ok := shapeOf(cs.resTypes[0])
	if !ok || sh.lanes <= 0 || sh.lanes > 64 {
		return nil, false
	}
	vecT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return nil, false
	}
	intT, err := e.LowerSSAType(cs.resTypes[1].ID())
	if err != nil {
		return nil, false
	}
	elemAlign := max(int64(sh.elemBits/8), 1)

	bEntry := e.CurBlk
	sVal := cs.argVals[0]
	ptr := e.LIRFn.AddValue(bEntry, lir.OpSelectN, e.PtrT, 0, "", sVal)
	slen := e.LIRFn.AddValue(bEntry, lir.OpSelectN, intT, 1, "", sVal)
	cZero := e.LIRFn.AddValue(bEntry, lir.OpConstInt, intT, 0, "")
	cLanes := e.LIRFn.AddValue(bEntry, lir.OpConstInt, intT, int64(sh.lanes), "")
	zVec := e.zeroVec(vecT)

	isFull := e.LIRFn.AddValue(bEntry, lir.OpICmp, e.I1T, lir.ICmpSGE, "", slen, cLanes)
	bFull := e.LIRFn.AddBlock()
	bNotFull := e.LIRFn.AddBlock()
	bEmpty := e.LIRFn.AddBlock()
	bPartial := e.LIRFn.AddBlock()
	bDone := e.LIRFn.AddBlock()

	e.LIRFn.SetBlock(bEntry, lir.BlockIf, []ssa.ValueID{isFull}, []ssa.BlockID{bFull, bNotFull})

	fullVec := e.LIRFn.AddValue(bFull, lir.OpLoad, vecT, elemAlign, "", ptr)
	e.LIRFn.SetBlock(bFull, lir.BlockPlain, nil, []ssa.BlockID{bDone})

	isEmpty := e.LIRFn.AddValue(bNotFull, lir.OpICmp, e.I1T, lir.ICmpSLE, "", slen, cZero)
	e.LIRFn.SetBlock(bNotFull, lir.BlockIf, []ssa.ValueID{isEmpty}, []ssa.BlockID{bEmpty, bPartial})

	e.LIRFn.SetBlock(bEmpty, lir.BlockPlain, nil, []ssa.BlockID{bDone})

	e.CurBlk = bPartial
	len64 := e.coerceIntScalar(slen, e.I64T, false)
	c64 := e.LIRFn.AddValue(bPartial, lir.OpConstInt, e.I64T, 64, "")
	shAmt := e.LIRFn.AddValue(bPartial, lir.OpISub, e.I64T, 0, "", c64, len64)
	allOnes := e.LIRFn.AddValue(bPartial, lir.OpConstInt, e.I64T, -1, "")
	mask64 := e.LIRFn.AddValue(bPartial, lir.OpLShr, e.I64T, 0, "", allOnes, shAmt)
	maskI1 := e.LIRFn.AddValue(bPartial, lir.OpSIMD, e.i1VecType(sh.lanes), int64(lir.SIMDMaskFromBits), "", mask64)
	partVec := e.LIRFn.AddValue(bPartial, lir.OpSIMD, vecT, int64(lir.SIMDMaskedLoad), "", ptr, maskI1, zVec)
	e.LIRFn.Value(partVec).AddFlags(lir.EncodeAlignFlag(elemAlign))
	e.LIRFn.SetBlock(bPartial, lir.BlockPlain, nil, []ssa.BlockID{bDone})

	resVec := e.LIRFn.AddValue(bDone, lir.OpPhi, vecT, 0, "", fullVec, zVec, partVec)
	resLen := e.LIRFn.AddValue(bDone, lir.OpPhi, intT, 0, "", cLanes, cZero, slen)
	e.CurBlk = bDone
	return []ssa.ValueID{resVec, resLen}, true
}

func (e *Emitter) lowerStoreArray(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 || len(cs.resTypes) != 0 {
		return ssa.NoValue, false
	}
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	ptr := cs.argVals[1]
	if e.EmitNilCheckPtr != nil {
		e.EmitNilCheckPtr(ptr)
	}
	elemAlign := max(int64(sh.elemBits/8), 1)
	_ = e.LIRFn.AddValue(e.CurBlk, lir.OpStore, e.VoidT, elemAlign, "", ptr, cs.argVals[0])
	return ssa.NoValue, true
}

func (e *Emitter) lowerStoreArrayMasked(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 3 || len(cs.resTypes) != 0 {
		return ssa.NoValue, false
	}
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	x, ptr, mask := cs.argVals[0], cs.argVals[1], cs.argVals[2]
	enabled := e.signBitMaskI1(mask, sh.lanes)
	if e.EmitNilCheckPtr != nil {
		anyActive := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, e.I1T, int64(lir.SIMDReduceOr), "", enabled)
		bCheck := e.LIRFn.AddBlock()
		bDone := e.LIRFn.AddBlock()
		e.LIRFn.SetBlock(e.CurBlk, lir.BlockIf, []ssa.ValueID{anyActive}, []ssa.BlockID{bCheck, bDone})
		e.CurBlk = bCheck
		e.EmitNilCheckPtr(ptr)
		e.LIRFn.SetBlock(e.CurBlk, lir.BlockPlain, nil, []ssa.BlockID{bDone})
		e.CurBlk = bDone
	}
	elemAlign := max(int64(sh.elemBits/8), 1)
	st := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, e.VoidT, int64(lir.SIMDMaskedStore), "", x, ptr, enabled)
	e.LIRFn.Value(st).AddFlags(lir.EncodeAlignFlag(elemAlign))
	return ssa.NoValue, true
}

func (e *Emitter) emitCheckedLaneIndex(idxVal ssa.ValueID, limit int) ssa.ValueID {
	if c, ok := e.constIntVal(idxVal); ok && c >= 0 && c < int64(limit) {
		return e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, c, "")
	}
	idxT := e.LIRFn.Value(idxVal).TypeID
	limV := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, idxT, int64(limit), "")
	oob := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpUGE, "", idxVal, limV)
	e.LIRFn.Value(oob).AddFlags(lir.FlagUnlikely)
	bPanic := e.LIRFn.AddBlock()
	bOK := e.LIRFn.AddBlock()
	e.LIRFn.SetBlock(e.CurBlk, lir.BlockIf, []ssa.ValueID{oob}, []ssa.BlockID{bPanic, bOK})

	e.CurBlk = bPanic
	pCall := e.LIRFn.AddValue(bPanic, lir.OpCall, e.VoidT, int64(lir.CCGo), "runtime.panicSimdImm")
	if e.FinishPanicBlock != nil {
		e.FinishPanicBlock(bPanic, pCall)
	} else {
		e.LIRFn.Value(pCall).AddFlags(lir.FlagCold)
		e.LIRFn.SetBlock(bPanic, lir.BlockUnreachable, nil, nil)
	}

	e.CurBlk = bOK
	return e.coerceIntScalar(idxVal, e.I32T, false)
}

func (e *Emitter) lowerGetElem(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	resT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	idx := e.emitCheckedLaneIndex(cs.argVals[1], sh.lanes)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, resT, int64(lir.SIMDExtract), "", cs.argVals[0], idx), true
}

func (e *Emitter) lowerSetElem(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 3 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	vecT := e.LIRFn.Value(cs.argVals[0]).TypeID
	idx := e.emitCheckedLaneIndex(cs.argVals[1], sh.lanes)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDInsert), "", cs.argVals[0], cs.argVals[2], idx), true
}

func (e *Emitter) lowerBroadcastScalar(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	if _, ok := shapeOf(cs.resTypes[0]); !ok {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, dstT, int64(lir.SIMDSplat), "", cs.argVals[0]), true
}

func (e *Emitter) lowerBroadcastLane0(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	resSh, ok := shapeOf(cs.resTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	srcVec := cs.argVals[0]
	srcT := e.LIRFn.Value(srcVec).TypeID
	if srcT == dstT {
		mask := make([]int, resSh.lanes)
		return e.shuffle(dstT, srcVec, e.undefVec(srcT), mask), true
	}
	elemT := e.CGU.Type(srcT).Elem().ID()
	c0 := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, 0, "")
	lane0 := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, elemT, int64(lir.SIMDExtract), "", srcVec, c0)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, dstT, int64(lir.SIMDSplat), "", lane0), true
}

func (e *Emitter) lowerBroadcastLane0Masked(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	resSh, ok := shapeOf(cs.resTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	maskSh, ok := shapeOf(cs.argTypes[1])
	if !ok {
		return ssa.NoValue, false
	}
	splatted, ok := e.lowerBroadcastLane0(callSpec{
		recv:     cs.recv,
		name:     cs.name,
		argTypes: cs.argTypes[:1],
		argVals:  cs.argVals[:1],
		resTypes: cs.resTypes,
	})
	if !ok {
		return ssa.NoValue, false
	}
	dstT := e.LIRFn.Value(splatted).TypeID
	maskVal := cs.argVals[1]
	cond := e.signBitMaskI1(maskVal, maskSh.lanes)
	if maskSh.lanes != resSh.lanes {
		// Extend or narrow mask lanes (zero-filling upper lanes if mask is narrower).
		condT := e.i1VecType(resSh.lanes)
		zeroCond := e.zeroVec(e.i1VecType(maskSh.lanes))
		shuf := make([]int, resSh.lanes)
		for i := range shuf {
			if i < maskSh.lanes {
				shuf[i] = i
			} else {
				shuf[i] = maskSh.lanes
			}
		}
		cond = e.shuffle(condT, cond, zeroCond, shuf)
	}
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, dstT, 0, "", cond, splatted, e.zeroVec(dstT)), true
}
