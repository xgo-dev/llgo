package simd

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (e *Emitter) tryLowerCmpMaskOp(cs callSpec) (ssa.ValueID, bool) {
	switch cs.name {
	case "Equal", "NotEqual", "Less", "LessEqual", "Greater", "GreaterEqual":
		return e.lowerCompare(cs)
	case "IsNaN":
		return e.lowerIsNaN(cs)
	case "IsZero":
		return e.lowerIsZero(cs)
	case "ToMask":
		return e.lowerToMask(cs)
	case "asMask":
		return e.lowerBitcastIdentity(cs)
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerCompare(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	x, y := cs.argVals[0], cs.argVals[1]
	condT := e.i1VecType(sh.lanes)
	var cond ssa.ValueID
	if sh.isFloat {
		var pred int64
		switch cs.name {
		case "Equal":
			pred = lir.FCmpOEQ
		case "NotEqual":
			pred = lir.FCmpUNE
		case "Less":
			pred = lir.FCmpOLT
		case "LessEqual":
			pred = lir.FCmpOLE
		case "Greater":
			pred = lir.FCmpOGT
		case "GreaterEqual":
			pred = lir.FCmpOGE
		default:
			return ssa.NoValue, false
		}
		cond = e.LIRFn.AddValue(e.CurBlk, lir.OpFCmp, condT, pred, "", x, y)
	} else {
		var pred int64
		switch cs.name {
		case "Equal":
			pred = lir.ICmpEQ
		case "NotEqual":
			pred = lir.ICmpNE
		case "Less":
			if sh.isUnsigned {
				pred = lir.ICmpULT
			} else {
				pred = lir.ICmpSLT
			}
		case "LessEqual":
			if sh.isUnsigned {
				pred = lir.ICmpULE
			} else {
				pred = lir.ICmpSLE
			}
		case "Greater":
			if sh.isUnsigned {
				pred = lir.ICmpUGT
			} else {
				pred = lir.ICmpSGT
			}
		case "GreaterEqual":
			if sh.isUnsigned {
				pred = lir.ICmpUGE
			} else {
				pred = lir.ICmpSGE
			}
		default:
			return ssa.NoValue, false
		}
		cond = e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, condT, pred, "", x, y)
	}
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSExt, dstT, 0, "", cond), true
}

func (e *Emitter) lowerIsNaN(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok || !sh.isFloat {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	cond := e.LIRFn.AddValue(e.CurBlk, lir.OpFCmp, e.i1VecType(sh.lanes), lir.FCmpUNO, "", cs.argVals[0], cs.argVals[0])
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSExt, dstT, 0, "", cond), true
}

func (e *Emitter) lowerIsZero(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok || sh.isFloat {
		return ssa.NoValue, false
	}
	x := cs.argVals[0]
	vecT := e.LIRFn.Value(x).TypeID
	// Reduce via OR across 64-bit lanes for minimal scalar test (VPTEST / ORR).
	v64 := e.intVecType(64, sh.totalBits/64)
	x64 := e.bitcast(x, v64)
	orVal := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, e.I64T, int64(lir.SIMDReduceOr), "", x64)
	_ = vecT
	zero64 := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I64T, 0, "")
	return e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpEQ, "", orVal, zero64), true
}

func (e *Emitter) lowerToMask(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok || sh.isFloat {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	cond := e.nonZeroMaskI1(cs.argVals[0], sh.lanes)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSExt, dstT, 0, "", cond), true
}

func (e *Emitter) lowerMaskToBits(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, dstT, int64(lir.SIMDMaskToBits), "", cs.argVals[0]), true
}

func (e *Emitter) lowerMaskFromBits(cs callSpec) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, dstT, int64(lir.SIMDMaskFromBits), "", cs.argVals[0]), true
}
