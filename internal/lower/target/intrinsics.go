package targetlower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (e *Emitter) intTypeForBits(bits int) (lir.TypeID, string, bool) {
	switch bits {
	case 8:
		return e.I8T, "i8", true
	case 16:
		return e.I16T, "i16", true
	case 32:
		return e.I32T, "i32", true
	case 64:
		return e.I64T, "i64", true
	default:
		return 0, "", false
	}
}

func (e *Emitter) emitBitCountToWord(v goir.Value, prefix string, bits int, withUndefFlag bool) bool {
	if v.NumArgs() != 1 {
		return false
	}
	ty, suf, ok := e.intTypeForBits(bits)
	if !ok {
		return false
	}
	x := e.GetVal(v.ArgID(0))
	if e.LIRFn.Value(x).TypeID != ty {
		return false
	}
	sym := "llvm." + prefix + "." + suf
	var res ssa.ValueID
	if withUndefFlag {
		cFalse := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I1T, 0, "")
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, ty, 0, sym, x, cFalse)
	} else {
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, ty, 0, sym, x)
	}
	wordBits := int(e.WordSize * 8)
	switch {
	case bits < wordBits:
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, e.WordT, 0, "", res)
	case bits > wordBits:
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, e.WordT, 0, "", res)
	}
	e.Bind(v, res)
	return true
}

func (e *Emitter) emitUnaryIntIntrinsic(v goir.Value, prefix string, bits int) bool {
	if v.NumArgs() != 1 {
		return false
	}
	ty, suf, ok := e.intTypeForBits(bits)
	if !ok {
		return false
	}
	x := e.GetVal(v.ArgID(0))
	if e.LIRFn.Value(x).TypeID != ty {
		return false
	}
	res := e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, ty, 0, "llvm."+prefix+"."+suf, x)
	e.Bind(v, res)
	return true
}

func (e *Emitter) emitRotateLeft(v goir.Value, bits int) bool {
	if v.NumArgs() != 2 {
		return false
	}
	ty, suf, ok := e.intTypeForBits(bits)
	if !ok {
		return false
	}
	x := e.GetVal(v.ArgID(0))
	k := e.GetVal(v.ArgID(1))
	if e.LIRFn.Value(x).TypeID != ty {
		return false
	}
	kBits := int(e.LIRFn.Value(k).Type().Size() * 8)
	if kBits <= 0 {
		return false
	}
	// Two's-complement truncation or zero-extension preserves k mod bits for all
	// signed/unsigned k (including negative k) because bits is a power of two <= 64.
	kAmt := k
	switch {
	case kBits > bits:
		kAmt = e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, ty, 0, "", k)
	case kBits < bits:
		kAmt = e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, ty, 0, "", k)
	}
	res := e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, ty, 0, "llvm.fshl."+suf, x, x, kAmt)
	e.Bind(v, res)
	return true
}

func (e *Emitter) emitUnaryF64Intrinsic(v goir.Value, llvmSym string) bool {
	if v.NumArgs() != 1 {
		return false
	}
	x := e.GetVal(v.ArgID(0))
	if e.LIRFn.Value(x).TypeID != e.F64T {
		return false
	}
	res := e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, e.F64T, 0, llvmSym, x)
	e.Bind(v, res)
	return true
}

func (e *Emitter) emitUMulFull(v goir.Value, bits int) bool {
	if v.NumArgs() != 2 || !v.Type().IsTuple() {
		return false
	}
	resTypes := e.DataResultType(v)
	if len(resTypes) != 2 {
		return false
	}
	ty, _, ok := e.intTypeForBits(bits)
	if !ok {
		return false
	}
	x := e.GetVal(v.ArgID(0))
	y := e.GetVal(v.ArgID(1))
	if e.LIRFn.Value(x).TypeID != ty || e.LIRFn.Value(y).TypeID != ty {
		return false
	}
	if bits == 32 {
		x64 := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, e.I64T, 0, "", x)
		y64 := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, e.I64T, 0, "", y)
		prod := e.LIRFn.AddValue(e.CurBlk, lir.OpIMul, e.I64T, 0, "", x64, y64)
		sh32 := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I64T, 32, "")
		hi64 := e.LIRFn.AddValue(e.CurBlk, lir.OpLShr, e.I64T, 0, "", prod, sh32)
		hi := e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, e.I32T, 0, "", hi64)
		lo := e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, e.I32T, 0, "", prod)
		e.BindTuple(v, []ssa.ValueID{hi, lo})
		return true
	}
	if bits == 64 {
		pairT := e.U64Pair()
		pair := e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, pairT, int64(lir.HWUMulFull), "", x, y)
		hi := e.LIRFn.AddValue(e.CurBlk, lir.OpSelectN, e.I64T, 0, "", pair)
		lo := e.LIRFn.AddValue(e.CurBlk, lir.OpSelectN, e.I64T, 1, "", pair)
		e.BindTuple(v, []ssa.ValueID{hi, lo})
		return true
	}
	return false
}

// TryLowerStdIntrinsic lowers hot math, math/bits, and internal/runtime/sys
// calls directly to portable target-baseline LLVM hardware intrinsics.
func (e *Emitter) TryLowerStdIntrinsic(v goir.Value, sym string) bool {
	if e.GoFnSym == sym {
		return false
	}
	if e.PkgPath == "internal/runtime/maps" {
		if e.tryLowerMapsAESIntrinsic(v, sym) {
			return true
		}
	}
	wordBits := int(e.WordSize * 8)

	switch sym {
	// IEEE-754 hardware math intrinsics (zero libm dependency on target baseline).
	case "math.Sqrt":
		return e.emitUnaryF64Intrinsic(v, "llvm.sqrt.f64")
	case "math.Abs":
		return e.emitUnaryF64Intrinsic(v, "llvm.fabs.f64")
	case "math.Floor":
		if HasBaselineRoundFP(e.Target) {
			return e.emitUnaryF64Intrinsic(v, "llvm.floor.f64")
		}
	case "math.Ceil":
		if HasBaselineRoundFP(e.Target) {
			return e.emitUnaryF64Intrinsic(v, "llvm.ceil.f64")
		}
	case "math.Trunc":
		if HasBaselineRoundFP(e.Target) {
			return e.emitUnaryF64Intrinsic(v, "llvm.trunc.f64")
		}
	case "math.Round":
		if IsARM64(e.Target) {
			return e.emitUnaryF64Intrinsic(v, "llvm.round.f64")
		}
	case "math.RoundToEven":
		if IsARM64(e.Target) {
			return e.emitUnaryF64Intrinsic(v, "llvm.roundeven.f64")
		}
	case "math.FMA":
		if IsARM64(e.Target) && v.NumArgs() == 3 {
			x, y, z := e.GetVal(v.ArgID(0)), e.GetVal(v.ArgID(1)), e.GetVal(v.ArgID(2))
			if e.LIRFn.Value(x).TypeID == e.F64T &&
				e.LIRFn.Value(y).TypeID == e.F64T &&
				e.LIRFn.Value(z).TypeID == e.F64T {
				res := e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, e.F64T, 0, "llvm.fma.f64", x, y, z)
				e.Bind(v, res)
				return true
			}
		}
	case "math.Float64bits":
		if v.NumArgs() == 1 {
			x := e.GetVal(v.ArgID(0))
			if e.LIRFn.Value(x).TypeID == e.F64T {
				e.Bind(v, e.LIRFn.AddValue(e.CurBlk, lir.OpBitCast, e.I64T, 0, "", x))
				return true
			}
		}
	case "math.Float64frombits":
		if v.NumArgs() == 1 {
			x := e.GetVal(v.ArgID(0))
			if e.LIRFn.Value(x).TypeID == e.I64T {
				e.Bind(v, e.LIRFn.AddValue(e.CurBlk, lir.OpBitCast, e.F64T, 0, "", x))
				return true
			}
		}
	case "math.Float32bits":
		if v.NumArgs() == 1 {
			x := e.GetVal(v.ArgID(0))
			if e.LIRFn.Value(x).TypeID == e.F32T {
				e.Bind(v, e.LIRFn.AddValue(e.CurBlk, lir.OpBitCast, e.I32T, 0, "", x))
				return true
			}
		}
	case "math.Float32frombits":
		if v.NumArgs() == 1 {
			x := e.GetVal(v.ArgID(0))
			if e.LIRFn.Value(x).TypeID == e.I32T {
				e.Bind(v, e.LIRFn.AddValue(e.CurBlk, lir.OpBitCast, e.F32T, 0, "", x))
				return true
			}
		}

	// Bit count intrinsics.
	case "runtime.gcTrailingZeros64":
		if v.NumArgs() == 1 {
			x := e.GetVal(v.ArgID(0))
			if e.LIRFn.Value(x).TypeID == e.I64T {
				cFalse := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I1T, 0, "")
				res64 := e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, e.I64T, 0, "llvm.cttz.i64", x, cFalse)
				res16 := e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, e.I16T, 0, "", res64)
				e.Bind(v, res16)
				return true
			}
		}
	case "math/bits.TrailingZeros":
		return e.emitBitCountToWord(v, "cttz", wordBits, true)
	case "internal/runtime/sys.TrailingZeros64", "math/bits.TrailingZeros64":
		return e.emitBitCountToWord(v, "cttz", 64, true)
	case "internal/runtime/sys.TrailingZeros32", "math/bits.TrailingZeros32":
		return e.emitBitCountToWord(v, "cttz", 32, true)
	case "math/bits.TrailingZeros16":
		return e.emitBitCountToWord(v, "cttz", 16, true)
	case "internal/runtime/sys.TrailingZeros8", "math/bits.TrailingZeros8":
		return e.emitBitCountToWord(v, "cttz", 8, true)

	case "math/bits.LeadingZeros":
		return e.emitBitCountToWord(v, "ctlz", wordBits, true)
	case "internal/runtime/sys.LeadingZeros64", "math/bits.LeadingZeros64":
		return e.emitBitCountToWord(v, "ctlz", 64, true)
	case "internal/runtime/sys.LeadingZeros32", "math/bits.LeadingZeros32":
		return e.emitBitCountToWord(v, "ctlz", 32, true)
	case "math/bits.LeadingZeros16":
		return e.emitBitCountToWord(v, "ctlz", 16, true)
	case "internal/runtime/sys.LeadingZeros8", "math/bits.LeadingZeros8":
		return e.emitBitCountToWord(v, "ctlz", 8, true)

	case "math/bits.OnesCount":
		return e.emitBitCountToWord(v, "ctpop", wordBits, false)
	case "internal/runtime/sys.OnesCount64", "math/bits.OnesCount64":
		return e.emitBitCountToWord(v, "ctpop", 64, false)
	case "internal/runtime/sys.OnesCount32", "math/bits.OnesCount32":
		return e.emitBitCountToWord(v, "ctpop", 32, false)
	case "math/bits.OnesCount16":
		return e.emitBitCountToWord(v, "ctpop", 16, false)
	case "internal/runtime/sys.OnesCount8", "math/bits.OnesCount8":
		return e.emitBitCountToWord(v, "ctpop", 8, false)

	// Byte-swap and bit-reverse intrinsics.
	case "math/bits.ReverseBytes":
		return e.emitUnaryIntIntrinsic(v, "bswap", wordBits)
	case "internal/runtime/sys.Bswap64", "math/bits.ReverseBytes64":
		return e.emitUnaryIntIntrinsic(v, "bswap", 64)
	case "internal/runtime/sys.Bswap32", "math/bits.ReverseBytes32":
		return e.emitUnaryIntIntrinsic(v, "bswap", 32)
	case "math/bits.ReverseBytes16":
		return e.emitUnaryIntIntrinsic(v, "bswap", 16)

	case "math/bits.Reverse":
		return e.emitUnaryIntIntrinsic(v, "bitreverse", wordBits)
	case "math/bits.Reverse64":
		return e.emitUnaryIntIntrinsic(v, "bitreverse", 64)
	case "math/bits.Reverse32":
		return e.emitUnaryIntIntrinsic(v, "bitreverse", 32)
	case "math/bits.Reverse16":
		return e.emitUnaryIntIntrinsic(v, "bitreverse", 16)
	case "math/bits.Reverse8":
		return e.emitUnaryIntIntrinsic(v, "bitreverse", 8)

	// Funnel-shift left rotate intrinsics.
	case "math/bits.RotateLeft":
		return e.emitRotateLeft(v, wordBits)
	case "math/bits.RotateLeft64":
		return e.emitRotateLeft(v, 64)
	case "math/bits.RotateLeft32":
		return e.emitRotateLeft(v, 32)
	case "math/bits.RotateLeft16":
		return e.emitRotateLeft(v, 16)
	case "math/bits.RotateLeft8":
		return e.emitRotateLeft(v, 8)

	// Widening unsigned multiply intrinsics (hi, lo = x * y).
	case "math/bits.Mul":
		return e.emitUMulFull(v, wordBits)
	case "math/bits.Mul64":
		return e.emitUMulFull(v, 64)
	case "math/bits.Mul32":
		return e.emitUMulFull(v, 32)
	}
	return false
}
