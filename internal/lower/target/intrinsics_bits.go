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

func maskConstBits(val int64, bits int) uint64 {
	if bits <= 0 || bits >= 64 {
		return uint64(val)
	}
	return uint64(val) & ((uint64(1) << uint(bits)) - 1)
}

func constUintBits(v goir.Value, bits int) (uint64, bool) {
	switch v.Op() {
	case goir.OpConstInt:
		return maskConstBits(v.AuxInt(), bits), true
	case goir.OpConstZero:
		return 0, true
	default:
		return 0, false
	}
}

func (e *Emitter) emitPanicGuard(cond ssa.ValueID, sym string, src goir.Value) {
	if e.EmitPanicGuard != nil {
		e.CurBlk = e.EmitPanicGuard(e.CurBlk, cond, sym, src)
		return
	}
	if e.LIRFn.Value(cond).Op != lir.OpConstInt {
		e.LIRFn.Value(cond).AddFlags(lir.FlagUnlikely)
	}
	bPanic := e.LIRFn.AddBlock()
	bCont := e.LIRFn.AddBlock()
	e.LIRFn.SetBlock(e.CurBlk, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bPanic, bCont})
	pCall := e.LIRFn.AddValue(bPanic, lir.OpCall, e.VoidT, 0, sym)
	e.LIRFn.Value(pCall).AddFlags(lir.FlagCold)
	e.LIRFn.SetBlock(bPanic, lir.BlockUnreachable, nil, nil)
	e.CurBlk = bCont
}

func (e *Emitter) bindUDivRemZero(v goir.Value, ty lir.TypeID, remOnly bool) {
	z := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, ty, 0, "")
	if remOnly {
		e.Bind(v, z)
		return
	}
	e.BindTuple(v, []ssa.ValueID{z, z})
}

// emitUDivRem lowers math/bits.{Div,Div64,Div32,Rem,Rem64,Rem32}:
//   - 32-bit (Div32/Rem32, and Div/Rem on 32-bit targets): portable 64-bit
//     widened udiv/urem after exact Go panic guards.
//   - 64-bit (Div64/Rem64, and Div/Rem on 64-bit targets): amd64-only hardware
//     128-by-64 `divq` via lir.HWUDivRemFull after exact Go panic guards (and
//     hi%y scaling for Rem64 when hi >= y). Non-amd64 64-bit targets return
//     false so Go's Knuth Div64/Rem64 avoids slow __udivti3 library calls.
func (e *Emitter) emitUDivRem(v goir.Value, bits int, remOnly bool) bool {
	if bits == 64 && !IsAMD64(e.Target) {
		return false
	}
	if bits != 32 && bits != 64 {
		return false
	}
	if v.NumArgs() != 3 {
		return false
	}
	resTypes := e.DataResultType(v)
	if remOnly {
		if len(resTypes) != 1 {
			return false
		}
	} else if !v.Type().IsTuple() || len(resTypes) != 2 {
		return false
	}
	ty, _, ok := e.intTypeForBits(bits)
	if !ok {
		return false
	}
	hi := e.GetVal(v.ArgID(0))
	lo := e.GetVal(v.ArgID(1))
	y := e.GetVal(v.ArgID(2))
	if e.LIRFn.Value(hi).TypeID != ty || e.LIRFn.Value(lo).TypeID != ty || e.LIRFn.Value(y).TypeID != ty {
		return false
	}

	hiConst, hiIsConst := constUintBits(v.Arg(0), bits)
	yConst, yIsConst := constUintBits(v.Arg(2), bits)

	// 1. Guard y == 0 -> runtime.panicdivide (must precede overflow check!).
	if yIsConst && yConst == 0 {
		always := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I1T, 1, "")
		e.emitPanicGuard(always, "runtime.panicdivide", v)
		e.bindUDivRemZero(v, ty, remOnly)
		return true
	}
	if !yIsConst {
		zero := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, ty, 0, "")
		isZero := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpEQ, "", y, zero)
		e.emitPanicGuard(isZero, "runtime.panicdivide", v)
	}

	// 2. For Div/Div64/Div32, guard hi >= y -> runtime.panicoverflow.
	// Once y != 0 holds, hi == 0 can never overflow (0 < y).
	knownNoOverflow := (hiIsConst && hiConst == 0) || (hiIsConst && yIsConst && hiConst < yConst)
	if !remOnly && !knownNoOverflow {
		if hiIsConst && yIsConst && hiConst >= yConst {
			always := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I1T, 1, "")
			e.emitPanicGuard(always, "runtime.panicoverflow", v)
			e.bindUDivRemZero(v, ty, remOnly)
			return true
		}
		isOv := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpUGE, "", hi, y)
		e.emitPanicGuard(isOv, "runtime.panicoverflow", v)
	}

	if bits == 32 {
		hi64 := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, e.I64T, 0, "", hi)
		sh32 := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I64T, 32, "")
		hiSh := e.LIRFn.AddValue(e.CurBlk, lir.OpShl, e.I64T, 0, "", hi64, sh32)
		lo64 := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, e.I64T, 0, "", lo)
		num := e.LIRFn.AddValue(e.CurBlk, lir.OpOr, e.I64T, 0, "", hiSh, lo64)
		y64 := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, e.I64T, 0, "", y)
		if remOnly {
			r64 := e.LIRFn.AddValue(e.CurBlk, lir.OpURem, e.I64T, 0, "", num, y64)
			r := e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, e.I32T, 0, "", r64)
			e.Bind(v, r)
			return true
		}
		q64 := e.LIRFn.AddValue(e.CurBlk, lir.OpUDiv, e.I64T, 0, "", num, y64)
		r64 := e.LIRFn.AddValue(e.CurBlk, lir.OpURem, e.I64T, 0, "", num, y64)
		q := e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, e.I32T, 0, "", q64)
		r := e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, e.I32T, 0, "", r64)
		e.BindTuple(v, []ssa.ValueID{q, r})
		return true
	}

	// 64-bit amd64 path.
	// When hi is statically zero, native 64-bit udiv/urem enables LLVM strength
	// reduction for constant divisors and fuses to a single divq otherwise.
	if hiIsConst && hiConst == 0 {
		if remOnly {
			r := e.LIRFn.AddValue(e.CurBlk, lir.OpURem, e.I64T, 0, "", lo, y)
			e.Bind(v, r)
			return true
		}
		q := e.LIRFn.AddValue(e.CurBlk, lir.OpUDiv, e.I64T, 0, "", lo, y)
		r := e.LIRFn.AddValue(e.CurBlk, lir.OpURem, e.I64T, 0, "", lo, y)
		e.BindTuple(v, []ssa.ValueID{q, r})
		return true
	}

	hiEff := hi
	if remOnly && !knownNoOverflow {
		// Rem64 never panics on hi >= y; reduce hi modulo y first so hiEff < y
		// holds before hardware 128-by-64 `divq`.
		needRed := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpUGE, "", hi, y)
		bPre := e.CurBlk
		bRed := e.LIRFn.AddBlock()
		bDiv := e.LIRFn.AddBlock()
		e.LIRFn.SetBlock(bPre, lir.BlockIf, []ssa.ValueID{needRed}, []ssa.BlockID{bRed, bDiv})
		hiRed := e.LIRFn.AddValue(bRed, lir.OpURem, e.I64T, 0, "", hi, y)
		e.LIRFn.SetBlock(bRed, lir.BlockPlain, nil, []ssa.BlockID{bDiv})
		hiEff = e.LIRFn.AddValue(bDiv, lir.OpPhi, e.I64T, 0, "", hi, hiRed)
		e.CurBlk = bDiv
	}
	pair := e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, e.U64Pair(), int64(lir.HWUDivRemFull), "", hiEff, lo, y)
	if remOnly {
		r := e.LIRFn.AddValue(e.CurBlk, lir.OpSelectN, e.I64T, 1, "", pair)
		e.Bind(v, r)
		return true
	}
	q := e.LIRFn.AddValue(e.CurBlk, lir.OpSelectN, e.I64T, 0, "", pair)
	r := e.LIRFn.AddValue(e.CurBlk, lir.OpSelectN, e.I64T, 1, "", pair)
	e.BindTuple(v, []ssa.ValueID{q, r})
	return true
}
