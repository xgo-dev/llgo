package goir

import (
	"math"

	"github.com/xgo-dev/llgo/internal/ssa"
)

type loopIVRange struct {
	lo, hi int64
}

func analyzeCountedLoop(
	pkg *Package,
	fn Func,
	L *ssa.Loop,
	outerIVs map[ssa.ValueID]loopIVRange,
) (iv ssa.ValueID, minVal, maxVal, maxTrips int64, ok bool) {
	if len(L.Latches) != 1 {
		return ssa.NoValue, 0, 0, 0, false
	}
	hBlk := fn.Block(L.Header)
	if hBlk.Kind() != BlockIf {
		return ssa.NoValue, 0, 0, 0, false
	}
	yesIn := L.Contains(hBlk.Succ(0))
	noIn := L.Contains(hBlk.Succ(1))
	if yesIn == noIn {
		return ssa.NoValue, 0, 0, 0, false
	}
	cond := fn.Value(hBlk.Control(0))
	op := cond.Op()
	if !yesIn {
		op = InvertCmpOp(op)
	}
	if op == OpInvalid || cond.NumArgs() != 2 {
		return ssa.NoValue, 0, 0, 0, false
	}

	lhs := cond.Arg(0)
	rhs := cond.Arg(1)
	var ivVal Value
	var boundVal Value
	if lhs.Op() == OpPhi && lhs.BlockID() == L.Header && rhs.Op() == OpConstInt {
		ivVal, boundVal = lhs, rhs
	} else if rhs.Op() == OpPhi && rhs.BlockID() == L.Header && lhs.Op() == OpConstInt {
		ivVal, boundVal = rhs, lhs
		op = SwapCmpOp(op)
	} else {
		return ssa.NoValue, 0, 0, 0, false
	}

	signed, bits, isInt := IntTypeProps(pkg, ivVal.Type())
	if !isInt {
		return ssa.NoValue, 0, 0, 0, false
	}

	var stride int64
	hasStride := false
	hasInit := false
	var initLo, initHi int64

	for pi := range hBlk.NumPreds() {
		pred := hBlk.Pred(pi)
		arg := ivVal.Arg(pi)
		if L.Contains(pred) {
			st, okStep := ExtractConstStep(arg, ivVal.ID(), bits)
			if !okStep || st == 0 {
				return ssa.NoValue, 0, 0, 0, false
			}
			if hasStride && st != stride {
				return ssa.NoValue, 0, 0, 0, false
			}
			stride = st
			hasStride = true
		} else {
			lo, hi, okInit := evalLoopInitRange(arg, signed, bits, outerIVs)
			if !okInit {
				return ssa.NoValue, 0, 0, 0, false
			}
			if !hasInit {
				initLo, initHi = lo, hi
				hasInit = true
			} else {
				initLo = min(initLo, lo)
				initHi = max(initHi, hi)
			}
		}
	}
	if !hasStride || !hasInit {
		return ssa.NoValue, 0, 0, 0, false
	}

	if signed {
		return checkSignedLoopBound(ivVal.ID(), op, initLo, initHi, signExtendInt(boundVal.AuxInt(), bits), stride, bits)
	}
	return checkUnsignedLoopBound(ivVal.ID(), op, uint64(initLo), uint64(initHi), zeroExtendInt(boundVal.AuxInt(), bits), stride, bits)
}

func checkSignedLoopBound(
	iv ssa.ValueID,
	op Op,
	initLo, initHi, bound, stride int64,
	bits int,
) (ssa.ValueID, int64, int64, int64, bool) {
	maxS := int64(math.MaxInt64)
	minS := int64(math.MinInt64)
	if bits < 64 {
		maxS = (int64(1) << (bits - 1)) - 1
		minS = -(int64(1) << (bits - 1))
	}
	switch {
	case stride > 0:
		switch op {
		case OpCmpLT:
			if initLo >= bound {
				return iv, initLo, initHi, 1, true
			}
			if bound > maxS-(stride-1) {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (uint64(bound)-uint64(initLo)-1)/uint64(stride) + 1
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, initLo, bound - 1, int64(trips), true
		case OpCmpLE:
			if initLo > bound {
				return iv, initLo, initHi, 1, true
			}
			if bound > maxS-stride {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (uint64(bound)-uint64(initLo))/uint64(stride) + 1
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, initLo, bound, int64(trips), true
		case OpCmpNE:
			if initLo != initHi || initLo > bound || bound > maxS-(stride-1) {
				return ssa.NoValue, 0, 0, 0, false
			}
			span := uint64(bound) - uint64(initLo)
			if span%uint64(stride) != 0 {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := span / uint64(stride)
			if trips == 0 {
				return iv, initLo, initHi, 1, true
			}
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, initLo, bound - stride, int64(trips), true
		}
	case stride < 0:
		if stride == math.MinInt64 {
			return ssa.NoValue, 0, 0, 0, false
		}
		step := uint64(-stride)
		switch op {
		case OpCmpGT:
			if initHi <= bound {
				return iv, initLo, initHi, 1, true
			}
			if uint64(bound)-uint64(minS) < step-1 {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (uint64(initHi)-uint64(bound)-1)/step + 1
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, bound + 1, initHi, int64(trips), true
		case OpCmpGE:
			if initHi < bound {
				return iv, initLo, initHi, 1, true
			}
			if uint64(bound)-uint64(minS) < step {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (uint64(initHi)-uint64(bound))/step + 1
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, bound, initHi, int64(trips), true
		case OpCmpNE:
			if initLo != initHi || initHi < bound || uint64(bound)-uint64(minS) < step-1 {
				return ssa.NoValue, 0, 0, 0, false
			}
			span := uint64(initHi) - uint64(bound)
			if span%step != 0 {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := span / step
			if trips == 0 {
				return iv, initLo, initHi, 1, true
			}
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, bound + int64(step), initHi, int64(trips), true
		}
	}
	return ssa.NoValue, 0, 0, 0, false
}

func checkUnsignedLoopBound(
	iv ssa.ValueID,
	op Op,
	initLo, initHi, bound uint64,
	stride int64,
	bits int,
) (ssa.ValueID, int64, int64, int64, bool) {
	maxU := ^uint64(0)
	if bits < 64 {
		maxU = (uint64(1) << bits) - 1
	}
	switch {
	case stride > 0:
		step := uint64(stride)
		switch op {
		case OpCmpLT:
			if initLo >= bound {
				return iv, int64(initLo), int64(initHi), 1, true
			}
			if bound > maxU-(step-1) {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (bound-initLo-1)/step + 1
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, int64(initLo), int64(bound - 1), int64(trips), true
		case OpCmpLE:
			if initLo > bound {
				return iv, int64(initLo), int64(initHi), 1, true
			}
			if bound > maxU-step {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (bound-initLo)/step + 1
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, int64(initLo), int64(bound), int64(trips), true
		case OpCmpNE:
			if initLo != initHi || initLo > bound || bound > maxU-(step-1) {
				return ssa.NoValue, 0, 0, 0, false
			}
			span := bound - initLo
			if span%step != 0 {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := span / step
			if trips == 0 {
				return iv, int64(initLo), int64(initHi), 1, true
			}
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, int64(initLo), int64(bound - step), int64(trips), true
		}
	case stride < 0:
		if stride == math.MinInt64 {
			return ssa.NoValue, 0, 0, 0, false
		}
		step := uint64(-stride)
		switch op {
		case OpCmpGT:
			if initHi <= bound {
				return iv, int64(initLo), int64(initHi), 1, true
			}
			if bound < step-1 {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (initHi-bound-1)/step + 1
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, int64(bound + 1), int64(initHi), int64(trips), true
		case OpCmpGE:
			if initHi < bound {
				return iv, int64(initLo), int64(initHi), 1, true
			}
			if bound < step {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (initHi-bound)/step + 1
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, int64(bound), int64(initHi), int64(trips), true
		case OpCmpNE:
			if initLo != initHi || initHi < bound || bound < step-1 {
				return ssa.NoValue, 0, 0, 0, false
			}
			span := initHi - bound
			if span%step != 0 {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := span / step
			if trips == 0 {
				return iv, int64(initLo), int64(initHi), 1, true
			}
			if trips > uint64(MaxUnpolledSmallLoopTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, int64(bound + step), int64(initHi), int64(trips), true
		}
	}
	return ssa.NoValue, 0, 0, 0, false
}

// ExtractConstStep extracts the constant additive step applied to ivID by v.
func ExtractConstStep(v Value, ivID ssa.ValueID, bits int) (int64, bool) {
	if v.NumArgs() != 2 {
		return 0, false
	}
	a0, a1 := v.Arg(0), v.Arg(1)
	switch v.Op() {
	case OpAdd:
		if a0.ID() == ivID && a1.Op() == OpConstInt {
			return signExtendInt(a1.AuxInt(), bits), true
		}
		if a1.ID() == ivID && a0.Op() == OpConstInt {
			return signExtendInt(a0.AuxInt(), bits), true
		}
	case OpSub:
		if a0.ID() == ivID && a1.Op() == OpConstInt {
			d := signExtendInt(a1.AuxInt(), bits)
			if d == math.MinInt64 {
				return 0, false
			}
			return -d, true
		}
	}
	return 0, false
}

func evalLoopInitRange(v Value, signed bool, bits int, outerIVs map[ssa.ValueID]loopIVRange) (lo, hi int64, ok bool) {
	if v.Op() == OpConstInt {
		if signed {
			c := signExtendInt(v.AuxInt(), bits)
			return c, c, true
		}
		u := zeroExtendInt(v.AuxInt(), bits)
		return int64(u), int64(u), true
	}
	if !signed {
		return 0, 0, false
	}
	if r, found := outerIVs[v.ID()]; found {
		return r.lo, r.hi, true
	}
	if v.Op() == OpAdd && v.NumArgs() == 2 {
		a0, a1 := v.Arg(0), v.Arg(1)
		if r, found := outerIVs[a0.ID()]; found && a1.Op() == OpConstInt {
			off := signExtendInt(a1.AuxInt(), bits)
			if off >= -MaxUnpolledSmallLoopTrips && off <= MaxUnpolledSmallLoopTrips &&
				r.lo > math.MinInt64+MaxUnpolledSmallLoopTrips && r.hi < math.MaxInt64-MaxUnpolledSmallLoopTrips {
				return r.lo + off, r.hi + off, true
			}
		} else if r, found := outerIVs[a1.ID()]; found && a0.Op() == OpConstInt {
			off := signExtendInt(a0.AuxInt(), bits)
			if off >= -MaxUnpolledSmallLoopTrips && off <= MaxUnpolledSmallLoopTrips &&
				r.lo > math.MinInt64+MaxUnpolledSmallLoopTrips && r.hi < math.MaxInt64-MaxUnpolledSmallLoopTrips {
				return r.lo + off, r.hi + off, true
			}
		}
	}
	return 0, 0, false
}

// IntTypeProps reports signedness and bit width for integer GoIR types.
func IntTypeProps(pkg *Package, t Type) (signed bool, bits int, ok bool) {
	switch t.Kind() {
	case TypeInt8:
		return true, 8, true
	case TypeInt16:
		return true, 16, true
	case TypeInt32:
		return true, 32, true
	case TypeInt64:
		return true, 64, true
	case TypeInt:
		return true, int(pkg.WordSize() * 8), true
	case TypeUint8:
		return false, 8, true
	case TypeUint16:
		return false, 16, true
	case TypeUint32:
		return false, 32, true
	case TypeUint64:
		return false, 64, true
	case TypeUint, TypeUintptr:
		return false, int(pkg.WordSize() * 8), true
	default:
		return false, 0, false
	}
}

func signExtendInt(v int64, bits int) int64 {
	if bits >= 64 {
		return v
	}
	sh := uint(64 - bits)
	return (v << sh) >> sh
}

func zeroExtendInt(v int64, bits int) uint64 {
	if bits >= 64 {
		return uint64(v)
	}
	return uint64(v) & ((uint64(1) << bits) - 1)
}

// InvertCmpOp returns the logical negation of comparison op.
func InvertCmpOp(op Op) Op {
	switch op {
	case OpCmpLT:
		return OpCmpGE
	case OpCmpLE:
		return OpCmpGT
	case OpCmpGT:
		return OpCmpLE
	case OpCmpGE:
		return OpCmpLT
	case OpCmpEQ:
		return OpCmpNE
	case OpCmpNE:
		return OpCmpEQ
	default:
		return OpInvalid
	}
}

// SwapCmpOp returns op with its operands swapped.
func SwapCmpOp(op Op) Op {
	switch op {
	case OpCmpLT:
		return OpCmpGT
	case OpCmpLE:
		return OpCmpGE
	case OpCmpGT:
		return OpCmpLT
	case OpCmpGE:
		return OpCmpLE
	case OpCmpEQ, OpCmpNE:
		return op
	default:
		return OpInvalid
	}
}
