package targetlower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TryLowerStdIntrinsicBody lowers the function body of a hardware-supported
// stdlib math intrinsic directly to its single target-baseline LLVM intrinsic
// instruction so indirect funcval, closure, interface, and reflect.Call
// invocations execute the same hardware instruction as direct calls.
func TryLowerStdIntrinsicBody(spec *target.Spec, lirFn *lir.Func, sym string, f64T lir.TypeID) bool {
	var llvmSym string
	wantParams := 1
	switch sym {
	case "math.Sqrt":
		llvmSym = "llvm.sqrt.f64"
	case "math.Abs":
		llvmSym = "llvm.fabs.f64"
	case "math.Floor":
		if !HasBaselineRoundFP(spec) {
			return false
		}
		llvmSym = "llvm.floor.f64"
	case "math.Ceil":
		if !HasBaselineRoundFP(spec) {
			return false
		}
		llvmSym = "llvm.ceil.f64"
	case "math.Trunc":
		if !HasBaselineRoundFP(spec) {
			return false
		}
		llvmSym = "llvm.trunc.f64"
	case "math.Round":
		if !IsARM64(spec) {
			return false
		}
		llvmSym = "llvm.round.f64"
	case "math.RoundToEven":
		if !IsARM64(spec) {
			return false
		}
		llvmSym = "llvm.roundeven.f64"
	case "math.FMA":
		if !IsARM64(spec) {
			return false
		}
		llvmSym = "llvm.fma.f64"
		wantParams = 3
	default:
		return false
	}
	if len(lirFn.Spec.Sig.Params) != wantParams || len(lirFn.Spec.Sig.Results) != 1 || lirFn.Spec.Sig.Results[0] != f64T {
		return false
	}
	for _, p := range lirFn.Spec.Sig.Params {
		if p.TypeID != f64T {
			return false
		}
	}
	b0 := lirFn.AddBlock()
	args := make([]ssa.ValueID, wantParams)
	for i := range wantParams {
		args[i] = lirFn.AddValue(b0, lir.OpParam, f64T, int64(i), "")
	}
	res := lirFn.AddValue(b0, lir.OpLLVMIntrinsic, f64T, 0, llvmSym, args...)
	lirFn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{res}, nil)
	lirFn.Spec.Attr |= lir.AttrNoUnwind
	return true
}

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
		cFalse := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I1T, 0, "")
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, ty, 0, sym, x, cFalse)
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

	case "math/bits.Len":
		return e.emitBitCountOrLenToWord(v, "ctlz", wordBits, true, true)
	case "math/bits.Len64":
		return e.emitBitCountOrLenToWord(v, "ctlz", 64, true, true)
	case "math/bits.Len32":
		return e.emitBitCountOrLenToWord(v, "ctlz", 32, true, true)
	case "math/bits.Len16":
		return e.emitBitCountOrLenToWord(v, "ctlz", 16, true, true)
	case "math/bits.Len8":
		return e.emitBitCountOrLenToWord(v, "ctlz", 8, true, true)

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
	case "math/bits.Add":
		return e.emitAddSubCarry(v, wordBits, false)
	case "math/bits.Add64":
		return e.emitAddSubCarry(v, 64, false)
	case "math/bits.Add32":
		return e.emitAddSubCarry(v, 32, false)
	case "math/bits.Sub":
		return e.emitAddSubCarry(v, wordBits, true)
	case "math/bits.Sub64":
		return e.emitAddSubCarry(v, 64, true)
	case "math/bits.Sub32":
		return e.emitAddSubCarry(v, 32, true)
	}
	return e.tryLowerRuntimeAtomicIntrinsic(v, sym)
}

func (e *Emitter) tryLowerRuntimeAtomicIntrinsic(v goir.Value, sym string) bool {
	if e.Target.IsFreestanding() {
		return false
	}
	emitLoad := func(ty lir.TypeID, ord int64, isPtr bool) bool {
		if v.NumArgs() != 1 {
			return false
		}
		p := e.GetVal(v.ArgID(0))
		res := e.LIRFn.AddValue(e.CurBlk, lir.OpAtomicLoad, ty, ord, "", p)
		if isPtr && e.DataResultType != nil && e.RegisterGCRoot != nil {
			resTypes := e.DataResultType(v)
			if len(resTypes) == 1 && resTypes[0].HasPointers() {
				e.RegisterGCRoot(res, resTypes[0].ID())
			}
		}
		e.Bind(v, res)
		return true
	}
	emitStore := func(ord int64) bool {
		if v.NumArgs() != 2 {
			return false
		}
		p := e.GetVal(v.ArgID(0))
		val := e.GetVal(v.ArgID(1))
		_ = e.LIRFn.AddValue(e.CurBlk, lir.OpAtomicStore, e.VoidT, ord, "", p, val)
		return true
	}
	emitCas := func() bool {
		if v.NumArgs() != 3 {
			return false
		}
		p := e.GetVal(v.ArgID(0))
		oldV := e.GetVal(v.ArgID(1))
		newV := e.GetVal(v.ArgID(2))
		ord := lir.PackCmpXchgOrder(lir.OrderSeqCst, lir.OrderAcquire)
		res := e.LIRFn.AddValue(e.CurBlk, lir.OpAtomicCmpXchg, e.I1T, ord, "", p, oldV, newV)
		e.Bind(v, res)
		return true
	}
	emitXadd := func(ty lir.TypeID) bool {
		if v.NumArgs() != 2 {
			return false
		}
		p := e.GetVal(v.ArgID(0))
		delta := e.GetVal(v.ArgID(1))
		packed := lir.PackAtomicRMW(lir.RMWAdd, lir.OrderSeqCst)
		oldV := e.LIRFn.AddValue(e.CurBlk, lir.OpAtomicRMW, ty, packed, "", p, delta)
		newV := e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, ty, 0, "", oldV, delta)
		e.Bind(v, newV)
		return true
	}
	emitXchg := func(ty lir.TypeID, isPtr bool) bool {
		if v.NumArgs() != 2 {
			return false
		}
		p := e.GetVal(v.ArgID(0))
		newV := e.GetVal(v.ArgID(1))
		packed := lir.PackAtomicRMW(lir.RMWXchg, lir.OrderSeqCst)
		oldV := e.LIRFn.AddValue(e.CurBlk, lir.OpAtomicRMW, ty, packed, "", p, newV)
		if isPtr && e.DataResultType != nil && e.RegisterGCRoot != nil {
			resTypes := e.DataResultType(v)
			if len(resTypes) == 1 && resTypes[0].HasPointers() {
				e.RegisterGCRoot(oldV, resTypes[0].ID())
			}
		}
		e.Bind(v, oldV)
		return true
	}

	switch sym {
	case "runtime.rtAtomicLoad32":
		return emitLoad(e.I32T, lir.AtomicAcquire, false)
	case "runtime.rtAtomicLoadSeq32":
		return emitLoad(e.I32T, lir.AtomicSeqCst, false)
	case "runtime.rtAtomicLoadRelaxed32":
		return emitLoad(e.I32T, lir.AtomicMonotonic, false)
	case "runtime.rtAtomicStore32":
		return emitStore(lir.AtomicRelease)
	case "runtime.rtAtomicStoreSeq32":
		return emitStore(lir.AtomicSeqCst)
	case "runtime.rtAtomicStoreRelaxed32":
		return emitStore(lir.AtomicMonotonic)
	case "runtime.rtAtomicCas32":
		return emitCas()
	case "runtime.rtAtomicXadd32":
		return emitXadd(e.I32T)
	case "runtime.rtAtomicXchg32":
		return emitXchg(e.I32T, false)

	case "runtime.rtAtomicLoad64":
		return emitLoad(e.I64T, lir.AtomicAcquire, false)
	case "runtime.rtAtomicLoadSeq64":
		return emitLoad(e.I64T, lir.AtomicSeqCst, false)
	case "runtime.rtAtomicLoadRelaxed64":
		return emitLoad(e.I64T, lir.AtomicMonotonic, false)
	case "runtime.rtAtomicStore64":
		return emitStore(lir.AtomicRelease)
	case "runtime.rtAtomicStoreSeq64":
		return emitStore(lir.AtomicSeqCst)
	case "runtime.rtAtomicStoreRelaxed64":
		return emitStore(lir.AtomicMonotonic)
	case "runtime.rtAtomicCas64":
		return emitCas()
	case "runtime.rtAtomicXadd64":
		return emitXadd(e.I64T)
	case "runtime.rtAtomicXchg64":
		return emitXchg(e.I64T, false)

	// Hot stdlib non-pointer integer atomics (sync/atomic and internal/runtime/atomic).
	// Pointer atomics remain out-of-line so GC write barriers stay intact; 64-bit
	// atomics require 64-bit word size so 32-bit targets preserve alignment checks.
	case "sync/atomic.LoadInt32", "sync/atomic.LoadUint32",
		"internal/runtime/atomic.Load", "internal/runtime/atomic.Loadint32":
		return emitLoad(e.I32T, lir.AtomicSeqCst, false)
	case "internal/runtime/atomic.LoadAcq":
		return emitLoad(e.I32T, lir.AtomicAcquire, false)
	case "sync/atomic.StoreInt32", "sync/atomic.StoreUint32",
		"internal/runtime/atomic.Store", "internal/runtime/atomic.Storeint32":
		return emitStore(lir.AtomicSeqCst)
	case "internal/runtime/atomic.StoreRel":
		return emitStore(lir.AtomicRelease)
	case "sync/atomic.AddInt32", "sync/atomic.AddUint32",
		"internal/runtime/atomic.Xadd", "internal/runtime/atomic.Xaddint32":
		return emitXadd(e.I32T)
	case "sync/atomic.SwapInt32", "sync/atomic.SwapUint32",
		"internal/runtime/atomic.Xchg", "internal/runtime/atomic.Xchgint32":
		return emitXchg(e.I32T, false)
	case "sync/atomic.CompareAndSwapInt32", "sync/atomic.CompareAndSwapUint32",
		"internal/runtime/atomic.Cas", "internal/runtime/atomic.Casint32", "internal/runtime/atomic.CasRel":
		return emitCas()

	case "sync/atomic.LoadInt64", "sync/atomic.LoadUint64",
		"internal/runtime/atomic.Load64", "internal/runtime/atomic.Loadint64":
		if e.WordSize == 8 {
			return emitLoad(e.I64T, lir.AtomicSeqCst, false)
		}
	case "internal/runtime/atomic.LoadAcq64":
		if e.WordSize == 8 {
			return emitLoad(e.I64T, lir.AtomicAcquire, false)
		}
	case "sync/atomic.StoreInt64", "sync/atomic.StoreUint64",
		"internal/runtime/atomic.Store64", "internal/runtime/atomic.Storeint64":
		if e.WordSize == 8 {
			return emitStore(lir.AtomicSeqCst)
		}
	case "internal/runtime/atomic.StoreRel64":
		if e.WordSize == 8 {
			return emitStore(lir.AtomicRelease)
		}
	case "sync/atomic.AddInt64", "sync/atomic.AddUint64",
		"internal/runtime/atomic.Xadd64", "internal/runtime/atomic.Xaddint64":
		if e.WordSize == 8 {
			return emitXadd(e.I64T)
		}
	case "sync/atomic.SwapInt64", "sync/atomic.SwapUint64",
		"internal/runtime/atomic.Xchg64", "internal/runtime/atomic.Xchgint64":
		if e.WordSize == 8 {
			return emitXchg(e.I64T, false)
		}
	case "sync/atomic.CompareAndSwapInt64", "sync/atomic.CompareAndSwapUint64",
		"internal/runtime/atomic.Cas64", "internal/runtime/atomic.Casint64":
		if e.WordSize == 8 {
			return emitCas()
		}

	case "sync/atomic.LoadUintptr", "internal/runtime/atomic.Loaduintptr", "internal/runtime/atomic.Loaduint":
		return emitLoad(e.WordT, lir.AtomicSeqCst, false)
	case "internal/runtime/atomic.LoadAcquintptr":
		return emitLoad(e.WordT, lir.AtomicAcquire, false)
	case "sync/atomic.StoreUintptr", "internal/runtime/atomic.Storeuintptr":
		return emitStore(lir.AtomicSeqCst)
	case "internal/runtime/atomic.StoreReluintptr":
		return emitStore(lir.AtomicRelease)
	case "sync/atomic.AddUintptr", "internal/runtime/atomic.Xadduintptr":
		return emitXadd(e.WordT)
	case "sync/atomic.SwapUintptr", "internal/runtime/atomic.Xchguintptr":
		return emitXchg(e.WordT, false)
	case "sync/atomic.CompareAndSwapUintptr", "internal/runtime/atomic.Casuintptr":
		return emitCas()

	case "sync/atomic.LoadPointer", "internal/runtime/atomic.Loadp":
		if e.Target != nil && e.Target.PtrSize() == e.WordSize {
			return emitLoad(e.PtrT, lir.AtomicSeqCst, true)
		}

	case "runtime.rtAtomicLoadPtr":
		return emitLoad(e.PtrT, lir.AtomicAcquire, true)
	case "runtime.rtAtomicStorePtr":
		return emitStore(lir.AtomicRelease)
	case "runtime.rtAtomicStoreRelaxedPtr":
		return emitStore(lir.AtomicMonotonic)
	case "runtime.rtAtomicCasPtr":
		return emitCas()
	case "runtime.rtAtomicXchgPtr":
		return emitXchg(e.PtrT, true)

	case "runtime.rtAtomicFence":
		if v.NumArgs() == 0 {
			_ = e.LIRFn.AddValue(e.CurBlk, lir.OpFence, e.VoidT, lir.AtomicSeqCst, "")
			return true
		}

	case "runtime.rtProcPause":
		if v.NumArgs() == 0 && e.Target != nil {
			var tmpl string
			switch e.Target.GOARCH {
			case "arm64":
				tmpl = "yield"
			case "amd64", "386":
				tmpl = "pause"
			}
			if tmpl != "" {
				asmID := e.LIRFn.AddValue(e.CurBlk, lir.OpInlineAsm, e.VoidT, 1, tmpl+"\x00~{memory}")
				e.LIRFn.Value(asmID).AddFlags(lir.FlagNoUnwind)
				return true
			}
		}

	case "runtime.rtFrameAddress":
		if v.NumArgs() == 0 {
			c0 := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, 0, "")
			fpPtr := e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, e.PtrT, 0, "llvm.frameaddress.p0", c0)
			fpWord := e.LIRFn.AddValue(e.CurBlk, lir.OpPtrToInt, e.WordT, 0, "", fpPtr)
			e.Bind(v, fpWord)
			return true
		}

	case "runtime.linuxCloneThread":
		return e.emitLinuxCloneThread(v)
	case "runtime.linuxSigreturnPtr":
		return e.emitLinuxSigreturnPtr(v)
	}
	return false
}

// emitLinuxSigreturnPtr lowers runtime.linuxSigreturnPtr() uintptr to the
// address of an inline, prologue-free SYS_rt_sigreturn trampoline on
// linux/amd64 (where the kernel requires SA_RESTORER). Other targets fall back
// to the Go body returning 0 so the kernel vDSO trampoline is used.
func (e *Emitter) emitLinuxSigreturnPtr(v goir.Value) bool {
	if v.NumArgs() != 0 || e.Target == nil || e.Target.GOOS != "linux" || e.Target.GOARCH != "amd64" {
		return false
	}
	// PC-relative address of the prologue-free rt_sigreturn trampoline (nr 15).
	// Local numeric labels stay safe across -fPIC, -fno-PIC, LTO, and -O0..-O3.
	// Declare rax/rcx/r11/memory clobbers and FlagSideEffect conservatively so
	// register allocation and memory passes never assume the asm block is pure.
	tmpl := "leaq 1f(%rip), $0\n\tjmp 2f\n1:\n\tmovq $$15, %rax\n\tsyscall\n2:"
	constraints := "=r,~{rax},~{rcx},~{r11},~{memory},~{dirflag},~{fpsr},~{flags}"
	asmID := e.LIRFn.AddValue(e.CurBlk, lir.OpInlineAsm, e.WordT, 1, tmpl+"\x00"+constraints)
	e.LIRFn.Value(asmID).AddFlags(lir.FlagSideEffect | lir.FlagNoUnwind)
	e.Bind(v, asmID)
	return true
}

// emitLinuxCloneThread lowers runtime.linuxCloneThread(flags, stackTop, tls) uintptr
// to a zero-libc Linux clone syscall trampoline on amd64 and arm64.
// The caller writes [fn @0, arg @8] at stackTop (16-byte aligned) before calling.
func (e *Emitter) emitLinuxCloneThread(v goir.Value) bool {
	if v.NumArgs() != 3 || e.Target == nil || e.Target.GOOS != "linux" {
		return false
	}
	flags := e.CoerceToWord(v.Arg(0), e.GetVal(v.ArgID(0)))
	stackTop := e.CoerceToWord(v.Arg(1), e.GetVal(v.ArgID(1)))
	tlsPtr := e.CoerceToWord(v.Arg(2), e.GetVal(v.ArgID(2)))
	zero := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.WordT, 0, "")

	var sysNr int64
	var tmpl, constraints string
	var args []ssa.ValueID
	switch e.Target.GOARCH {
	case "amd64":
		// clone(flags=rdi, stack=rsi, ptid=rdx, ctid=r10, tls=r8).
		// Push a 0 return address (SysV 16B-8 entry alignment + DWARF unwind
		// terminator) and tail-jump so libgcc_s unwinding a worker never walks
		// into the parent function's FDE with rbp=0.
		sysNr = 56
		tmpl = "syscall\n\ttestq %rax, %rax\n\tjnz 1f\n\txorl %ebp, %ebp\n\tpopq %rax\n\tpopq %rdi\n\tpushq $$0\n\tjmp *%rax\n1:"
		constraints = "={rax},{rax},{rdi},{rsi},{rdx},{r10},{r8},~{rcx},~{r11},~{memory},~{dirflag},~{fpsr},~{flags}"
		nrVal := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.WordT, sysNr, "")
		args = []ssa.ValueID{nrVal, flags, stackTop, zero, zero, tlsPtr}
	case "arm64":
		// clone(flags=x0, stack=x1, ptid=x2, tls=x3, ctid=x4).
		// Clear x29 and x30 (DWARF unwind terminator) and tail-branch so
		// libgcc_s unwinding a worker never walks into the parent's FDE with x29=0.
		sysNr = 220
		tmpl = "svc #0\n\tcbnz x0, 1f\n\tmov x29, #0\n\tmov x30, #0\n\tldp x1, x0, [sp], #16\n\tbr x1\n1:"
		constraints = "={x0},{x8},{x0},{x1},{x2},{x3},{x4},~{memory}"
		nrVal := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.WordT, sysNr, "")
		args = []ssa.ValueID{nrVal, flags, stackTop, zero, tlsPtr, zero}
	default:
		return false
	}

	asmID := e.LIRFn.AddValue(e.CurBlk, lir.OpInlineAsm, e.WordT, 1, tmpl+"\x00"+constraints, args...)
	e.LIRFn.Value(asmID).AddFlags(lir.FlagNoUnwind)
	e.Bind(v, asmID)
	return true
}
