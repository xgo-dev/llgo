package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) targetHasBaselineRoundFP() bool {
	if fl.pl.opts.Target == nil {
		return false
	}
	return fl.pl.opts.Target.GOARCH == "arm64" || isWasmTarget(fl.pl.opts.Target)
}

func (fl *funcLowerer) targetIsARM64() bool {
	return fl.pl.opts.Target != nil && fl.pl.opts.Target.GOARCH == "arm64"
}

func (fl *funcLowerer) intTypeForBits(bits int) (lir.TypeID, string, bool) {
	switch bits {
	case 8:
		return fl.tl.i8T, "i8", true
	case 16:
		return fl.tl.i16T, "i16", true
	case 32:
		return fl.tl.i32T, "i32", true
	case 64:
		return fl.tl.i64T, "i64", true
	default:
		return 0, "", false
	}
}

func (fl *funcLowerer) emitBitCountToWord(v goir.Value, prefix string, bits int, withUndefFlag bool) bool {
	if v.NumArgs() != 1 {
		return false
	}
	ty, suf, ok := fl.intTypeForBits(bits)
	if !ok {
		return false
	}
	x := fl.getVal(v.ArgID(0))
	if fl.lirFn.Value(x).TypeID != ty {
		return false
	}
	sym := "llvm." + prefix + "." + suf
	var res ssa.ValueID
	if withUndefFlag {
		cFalse := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 0, "")
		res = fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, ty, 0, sym, x, cFalse)
	} else {
		res = fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, ty, 0, sym, x)
	}
	wordBits := int(fl.tl.wordSize * 8)
	switch {
	case bits < wordBits:
		res = fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, fl.tl.wordT, 0, "", res)
	case bits > wordBits:
		res = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, fl.tl.wordT, 0, "", res)
	}
	fl.bindSingleOrTuple(v, res)
	return true
}

func (fl *funcLowerer) emitUnaryIntIntrinsic(v goir.Value, prefix string, bits int) bool {
	if v.NumArgs() != 1 {
		return false
	}
	ty, suf, ok := fl.intTypeForBits(bits)
	if !ok {
		return false
	}
	x := fl.getVal(v.ArgID(0))
	if fl.lirFn.Value(x).TypeID != ty {
		return false
	}
	res := fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, ty, 0, "llvm."+prefix+"."+suf, x)
	fl.bindSingleOrTuple(v, res)
	return true
}

func (fl *funcLowerer) emitRotateLeft(v goir.Value, bits int) bool {
	if v.NumArgs() != 2 {
		return false
	}
	ty, suf, ok := fl.intTypeForBits(bits)
	if !ok {
		return false
	}
	x := fl.getVal(v.ArgID(0))
	k := fl.getVal(v.ArgID(1))
	if fl.lirFn.Value(x).TypeID != ty {
		return false
	}
	kBits := int(fl.lirFn.Value(k).Type().Size() * 8)
	if kBits <= 0 {
		return false
	}
	// Two's-complement truncation or zero-extension preserves k mod bits for all
	// signed/unsigned k (including negative k) because bits is a power of two <= 64.
	kAmt := k
	switch {
	case kBits > bits:
		kAmt = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, ty, 0, "", k)
	case kBits < bits:
		kAmt = fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, ty, 0, "", k)
	}
	res := fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, ty, 0, "llvm.fshl."+suf, x, x, kAmt)
	fl.bindSingleOrTuple(v, res)
	return true
}

func (fl *funcLowerer) emitUnaryF64Intrinsic(v goir.Value, llvmSym string) bool {
	if v.NumArgs() != 1 {
		return false
	}
	x := fl.getVal(v.ArgID(0))
	if fl.lirFn.Value(x).TypeID != fl.tl.f64T {
		return false
	}
	res := fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, fl.tl.f64T, 0, llvmSym, x)
	fl.bindSingleOrTuple(v, res)
	return true
}

// tryLowerStdIntrinsicCall lowers hot math, math/bits, and internal/runtime/sys
// calls directly to portable target-baseline LLVM hardware intrinsics.
func (fl *funcLowerer) tryLowerStdIntrinsicCall(v goir.Value, sym string) bool {
	if fl.goFn.Sym() == sym {
		return false
	}
	wordBits := int(fl.tl.wordSize * 8)

	switch sym {
	// IEEE-754 hardware math intrinsics (zero libm dependency on target baseline).
	case "math.Sqrt":
		return fl.emitUnaryF64Intrinsic(v, "llvm.sqrt.f64")
	case "math.Abs":
		return fl.emitUnaryF64Intrinsic(v, "llvm.fabs.f64")
	case "math.Floor":
		if fl.targetHasBaselineRoundFP() {
			return fl.emitUnaryF64Intrinsic(v, "llvm.floor.f64")
		}
	case "math.Ceil":
		if fl.targetHasBaselineRoundFP() {
			return fl.emitUnaryF64Intrinsic(v, "llvm.ceil.f64")
		}
	case "math.Trunc":
		if fl.targetHasBaselineRoundFP() {
			return fl.emitUnaryF64Intrinsic(v, "llvm.trunc.f64")
		}
	case "math.Round":
		if fl.targetIsARM64() {
			return fl.emitUnaryF64Intrinsic(v, "llvm.round.f64")
		}
	case "math.RoundToEven":
		if fl.targetIsARM64() {
			return fl.emitUnaryF64Intrinsic(v, "llvm.roundeven.f64")
		}
	case "math.FMA":
		if fl.targetIsARM64() && v.NumArgs() == 3 {
			x, y, z := fl.getVal(v.ArgID(0)), fl.getVal(v.ArgID(1)), fl.getVal(v.ArgID(2))
			if fl.lirFn.Value(x).TypeID == fl.tl.f64T &&
				fl.lirFn.Value(y).TypeID == fl.tl.f64T &&
				fl.lirFn.Value(z).TypeID == fl.tl.f64T {
				res := fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, fl.tl.f64T, 0, "llvm.fma.f64", x, y, z)
				fl.bindSingleOrTuple(v, res)
				return true
			}
		}
	case "math.Float64bits":
		if v.NumArgs() == 1 {
			x := fl.getVal(v.ArgID(0))
			if fl.lirFn.Value(x).TypeID == fl.tl.f64T {
				fl.bindSingleOrTuple(v, fl.lirFn.AddValue(fl.curBlk, lir.OpBitCast, fl.tl.i64T, 0, "", x))
				return true
			}
		}
	case "math.Float64frombits":
		if v.NumArgs() == 1 {
			x := fl.getVal(v.ArgID(0))
			if fl.lirFn.Value(x).TypeID == fl.tl.i64T {
				fl.bindSingleOrTuple(v, fl.lirFn.AddValue(fl.curBlk, lir.OpBitCast, fl.tl.f64T, 0, "", x))
				return true
			}
		}
	case "math.Float32bits":
		if v.NumArgs() == 1 {
			x := fl.getVal(v.ArgID(0))
			if fl.lirFn.Value(x).TypeID == fl.tl.f32T {
				fl.bindSingleOrTuple(v, fl.lirFn.AddValue(fl.curBlk, lir.OpBitCast, fl.tl.i32T, 0, "", x))
				return true
			}
		}
	case "math.Float32frombits":
		if v.NumArgs() == 1 {
			x := fl.getVal(v.ArgID(0))
			if fl.lirFn.Value(x).TypeID == fl.tl.i32T {
				fl.bindSingleOrTuple(v, fl.lirFn.AddValue(fl.curBlk, lir.OpBitCast, fl.tl.f32T, 0, "", x))
				return true
			}
		}

	// Bit count intrinsics.
	case "runtime.gcTrailingZeros64":
		if v.NumArgs() == 1 {
			x := fl.getVal(v.ArgID(0))
			if fl.lirFn.Value(x).TypeID == fl.tl.i64T {
				cFalse := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 0, "")
				res64 := fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, fl.tl.i64T, 0, "llvm.cttz.i64", x, cFalse)
				res16 := fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, fl.tl.i16T, 0, "", res64)
				fl.bindSingleOrTuple(v, res16)
				return true
			}
		}
	case "math/bits.TrailingZeros":
		return fl.emitBitCountToWord(v, "cttz", wordBits, true)
	case "internal/runtime/sys.TrailingZeros64", "math/bits.TrailingZeros64":
		return fl.emitBitCountToWord(v, "cttz", 64, true)
	case "internal/runtime/sys.TrailingZeros32", "math/bits.TrailingZeros32":
		return fl.emitBitCountToWord(v, "cttz", 32, true)
	case "math/bits.TrailingZeros16":
		return fl.emitBitCountToWord(v, "cttz", 16, true)
	case "internal/runtime/sys.TrailingZeros8", "math/bits.TrailingZeros8":
		return fl.emitBitCountToWord(v, "cttz", 8, true)

	case "math/bits.LeadingZeros":
		return fl.emitBitCountToWord(v, "ctlz", wordBits, true)
	case "internal/runtime/sys.LeadingZeros64", "math/bits.LeadingZeros64":
		return fl.emitBitCountToWord(v, "ctlz", 64, true)
	case "internal/runtime/sys.LeadingZeros32", "math/bits.LeadingZeros32":
		return fl.emitBitCountToWord(v, "ctlz", 32, true)
	case "math/bits.LeadingZeros16":
		return fl.emitBitCountToWord(v, "ctlz", 16, true)
	case "internal/runtime/sys.LeadingZeros8", "math/bits.LeadingZeros8":
		return fl.emitBitCountToWord(v, "ctlz", 8, true)

	case "math/bits.OnesCount":
		return fl.emitBitCountToWord(v, "ctpop", wordBits, false)
	case "internal/runtime/sys.OnesCount64", "math/bits.OnesCount64":
		return fl.emitBitCountToWord(v, "ctpop", 64, false)
	case "internal/runtime/sys.OnesCount32", "math/bits.OnesCount32":
		return fl.emitBitCountToWord(v, "ctpop", 32, false)
	case "math/bits.OnesCount16":
		return fl.emitBitCountToWord(v, "ctpop", 16, false)
	case "internal/runtime/sys.OnesCount8", "math/bits.OnesCount8":
		return fl.emitBitCountToWord(v, "ctpop", 8, false)

	// Byte-swap and bit-reverse intrinsics.
	case "math/bits.ReverseBytes":
		return fl.emitUnaryIntIntrinsic(v, "bswap", wordBits)
	case "internal/runtime/sys.Bswap64", "math/bits.ReverseBytes64":
		return fl.emitUnaryIntIntrinsic(v, "bswap", 64)
	case "internal/runtime/sys.Bswap32", "math/bits.ReverseBytes32":
		return fl.emitUnaryIntIntrinsic(v, "bswap", 32)
	case "math/bits.ReverseBytes16":
		return fl.emitUnaryIntIntrinsic(v, "bswap", 16)

	case "math/bits.Reverse":
		return fl.emitUnaryIntIntrinsic(v, "bitreverse", wordBits)
	case "math/bits.Reverse64":
		return fl.emitUnaryIntIntrinsic(v, "bitreverse", 64)
	case "math/bits.Reverse32":
		return fl.emitUnaryIntIntrinsic(v, "bitreverse", 32)
	case "math/bits.Reverse16":
		return fl.emitUnaryIntIntrinsic(v, "bitreverse", 16)
	case "math/bits.Reverse8":
		return fl.emitUnaryIntIntrinsic(v, "bitreverse", 8)

	// Funnel-shift left rotate intrinsics.
	case "math/bits.RotateLeft":
		return fl.emitRotateLeft(v, wordBits)
	case "math/bits.RotateLeft64":
		return fl.emitRotateLeft(v, 64)
	case "math/bits.RotateLeft32":
		return fl.emitRotateLeft(v, 32)
	case "math/bits.RotateLeft16":
		return fl.emitRotateLeft(v, 16)
	case "math/bits.RotateLeft8":
		return fl.emitRotateLeft(v, 8)
	}
	return false
}
