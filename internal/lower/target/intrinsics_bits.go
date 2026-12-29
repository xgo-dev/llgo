package targetlower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (e *Emitter) emitBitCountToWord(v goir.Value, prefix string, bits int, withUndefFlag bool) bool {
	return e.emitBitCountOrLenToWord(v, prefix, bits, withUndefFlag, false)
}

func (e *Emitter) emitBitCountOrLenToWord(v goir.Value, prefix string, bits int, withUndefFlag, subFromBits bool) bool {
	ty, suf, ok := e.intTypeForBits(bits)
	if v.NumArgs() != 1 || !ok {
		return false
	}
	x := e.GetVal(v.ArgID(0))
	if e.LIRFn.Value(x).TypeID != ty {
		return false
	}
	sym := "llvm." + prefix + "." + suf
	var res ssa.ValueID
	if withUndefFlag {
		z := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I1T, 0, "")
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, ty, 0, sym, x, z)
	} else {
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, ty, 0, sym, x)
	}
	if subFromBits {
		cBits := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, ty, int64(bits), "")
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpISub, ty, 0, "", cBits, res)
	}
	if wordBits := int(e.WordSize * 8); bits < wordBits {
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, e.WordT, 0, "", res)
	} else if bits > wordBits {
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, e.WordT, 0, "", res)
	}
	e.Bind(v, res)
	return true
}

func (e *Emitter) emitAddSubCarry(v goir.Value, bits int, isSub bool) bool {
	ty, _, ok := e.intTypeForBits(bits)
	if v.NumArgs() != 3 || !v.Type().IsTuple() || len(e.DataResultType(v)) != 2 || !ok {
		return false
	}
	x, y, c := e.GetVal(v.ArgID(0)), e.GetVal(v.ArgID(1)), e.GetVal(v.ArgID(2))
	if e.LIRFn.Value(x).TypeID != ty || e.LIRFn.Value(y).TypeID != ty || e.LIRFn.Value(c).TypeID != ty {
		return false
	}
	var r1, o1, r2, o2 ssa.ValueID
	if !isSub {
		r1 = e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, ty, 0, "", x, y)
		o1 = e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpULT, "", r1, x)
		r2 = e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, ty, 0, "", r1, c)
		o2 = e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpULT, "", r2, r1)
	} else {
		r1 = e.LIRFn.AddValue(e.CurBlk, lir.OpISub, ty, 0, "", x, y)
		o1 = e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpULT, "", x, y)
		r2 = e.LIRFn.AddValue(e.CurBlk, lir.OpISub, ty, 0, "", r1, c)
		o2 = e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpULT, "", r1, c)
	}
	cOut1 := e.LIRFn.AddValue(e.CurBlk, lir.OpOr, e.I1T, 0, "", o1, o2)
	cOut := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, ty, 0, "", cOut1)
	e.BindTuple(v, []ssa.ValueID{r2, cOut})
	return true
}
