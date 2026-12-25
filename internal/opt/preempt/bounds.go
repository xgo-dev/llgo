package preempt

import (
	"math"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type ivRange struct {
	lo, hi int64
}

// findSmallBoundedInnerLoops identifies nested natural loops (L.Parent != nil)
// with a statically proven iteration bound <= maxUnpolledInnerTrips (including
// nested child-loop work) so tight inner kernels (e.g. nbody, mandelbrot) stay
// fully unrollable/vectorizable while the enclosing loop remains preemptible.
func findSmallBoundedInnerLoops(
	pkg *goir.Package,
	fn goir.Func,
	loops []*ssa.Loop,
	irred map[ssa.BlockID]bool,
) map[*ssa.Loop]bool {
	if len(loops) < 2 {
		return nil
	}
	children := make(map[*ssa.Loop][]*ssa.Loop, len(loops))
	for _, L := range loops {
		if L.Parent != nil {
			children[L.Parent] = append(children[L.Parent], L)
		}
	}

	// Process loops innermost-first (descending Depth) so parent loops know
	// whether all direct child loops are bounded and their total iteration budget.
	order := slices.Clone(loops)
	slices.SortFunc(order, func(a, b *ssa.Loop) int {
		if a.Depth != b.Depth {
			return b.Depth - a.Depth
		}
		return int(a.Header) - int(b.Header)
	})

	// Track simple loop IV ranges so a nested inner loop initialized from an
	// outer bounded IV (e.g. `for j := i + 1; j < 5; j++`) can also be proven.
	ivRanges := make(map[ssa.ValueID]ivRange)
	for i := len(order) - 1; i >= 0; i-- {
		L := order[i]
		if iv, lo, hi, _, ok := analyzeCountedLoop(pkg, fn, L, ivRanges); ok {
			ivRanges[iv] = ivRange{lo: lo, hi: hi}
		}
	}

	totalWork := make(map[*ssa.Loop]int64, len(loops))
	skip := make(map[*ssa.Loop]bool)
	for _, L := range order {
		if L.Parent == nil || irred[L.Header] {
			continue
		}
		_, _, _, trips, ok := analyzeCountedLoop(pkg, fn, L, ivRanges)
		if !ok || trips <= 0 || trips > maxUnpolledInnerTrips {
			continue
		}
		var childSum int64
		allChildrenBounded := true
		for _, ch := range children[L] {
			w := totalWork[ch]
			if w <= 0 || w > maxUnpolledInnerTrips {
				allChildrenBounded = false
				break
			}
			childSum += w
			if childSum > maxUnpolledInnerTrips {
				allChildrenBounded = false
				break
			}
		}
		if !allChildrenBounded {
			continue
		}
		perIter := max(int64(1), childSum)
		if trips > maxUnpolledInnerTrips/perIter {
			continue
		}
		totalWork[L] = trips * perIter
		skip[L] = true
	}
	return skip
}

// analyzeCountedLoop checks whether L has a simple header-tested integer
// induction variable proving a finite upper bound on trip count.
func analyzeCountedLoop(
	pkg *goir.Package,
	fn goir.Func,
	L *ssa.Loop,
	outerIVs map[ssa.ValueID]ivRange,
) (iv ssa.ValueID, minVal, maxVal, maxTrips int64, ok bool) {
	if len(L.Latches) != 1 {
		return ssa.NoValue, 0, 0, 0, false
	}
	hBlk := fn.Block(L.Header)
	if hBlk.Kind() != goir.BlockIf {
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
		op = invertCmpOp(op)
	}
	if op == goir.OpInvalid || cond.NumArgs() != 2 {
		return ssa.NoValue, 0, 0, 0, false
	}

	lhs := cond.Arg(0)
	rhs := cond.Arg(1)
	var ivVal goir.Value
	var boundVal goir.Value
	if lhs.Op() == goir.OpPhi && lhs.BlockID() == L.Header && rhs.Op() == goir.OpConstInt {
		ivVal, boundVal = lhs, rhs
	} else if rhs.Op() == goir.OpPhi && rhs.BlockID() == L.Header && lhs.Op() == goir.OpConstInt {
		ivVal, boundVal = rhs, lhs
		op = swapCmpOp(op)
	} else {
		return ssa.NoValue, 0, 0, 0, false
	}

	signed, bits, isInt := intTypeProps(pkg, ivVal.Type())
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
			st, okStep := extractConstStep(arg, ivVal.ID(), bits)
			if !okStep || st == 0 {
				return ssa.NoValue, 0, 0, 0, false
			}
			if hasStride && st != stride {
				return ssa.NoValue, 0, 0, 0, false
			}
			stride = st
			hasStride = true
		} else {
			lo, hi, okInit := evalInitRange(arg, signed, bits, outerIVs)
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
		return checkSignedTripBound(ivVal.ID(), op, initLo, initHi, signExtend(boundVal.AuxInt(), bits), stride, bits)
	}
	return checkUnsignedTripBound(ivVal.ID(), op, uint64(initLo), uint64(initHi), zeroExtend(boundVal.AuxInt(), bits), stride, bits)
}

func checkSignedTripBound(
	iv ssa.ValueID,
	op goir.Op,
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
		case goir.OpCmpLT:
			if initLo >= bound {
				return iv, initLo, initHi, 1, true
			}
			if bound > maxS-(stride-1) {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (uint64(bound)-uint64(initLo)-1)/uint64(stride) + 1
			if trips > uint64(maxUnpolledInnerTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, initLo, bound - 1, int64(trips), true
		case goir.OpCmpLE:
			if initLo > bound {
				return iv, initLo, initHi, 1, true
			}
			if bound > maxS-stride {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (uint64(bound)-uint64(initLo))/uint64(stride) + 1
			if trips > uint64(maxUnpolledInnerTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, initLo, bound, int64(trips), true
		case goir.OpCmpNE:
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
			if trips > uint64(maxUnpolledInnerTrips) {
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
		case goir.OpCmpGT:
			if initHi <= bound {
				return iv, initLo, initHi, 1, true
			}
			if uint64(bound)-uint64(minS) < step-1 {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (uint64(initHi)-uint64(bound)-1)/step + 1
			if trips > uint64(maxUnpolledInnerTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, bound + 1, initHi, int64(trips), true
		case goir.OpCmpGE:
			if initHi < bound {
				return iv, initLo, initHi, 1, true
			}
			if uint64(bound)-uint64(minS) < step {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (uint64(initHi)-uint64(bound))/step + 1
			if trips > uint64(maxUnpolledInnerTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, bound, initHi, int64(trips), true
		case goir.OpCmpNE:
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
			if trips > uint64(maxUnpolledInnerTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, bound + int64(step), initHi, int64(trips), true
		}
	}
	return ssa.NoValue, 0, 0, 0, false
}

func checkUnsignedTripBound(
	iv ssa.ValueID,
	op goir.Op,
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
		case goir.OpCmpLT:
			if initLo >= bound {
				return iv, int64(initLo), int64(initHi), 1, true
			}
			if bound > maxU-(step-1) {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (bound-initLo-1)/step + 1
			if trips > uint64(maxUnpolledInnerTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, int64(initLo), int64(bound - 1), int64(trips), true
		case goir.OpCmpLE:
			if initLo > bound {
				return iv, int64(initLo), int64(initHi), 1, true
			}
			if bound > maxU-step {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (bound-initLo)/step + 1
			if trips > uint64(maxUnpolledInnerTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, int64(initLo), int64(bound), int64(trips), true
		}
	case stride < 0:
		if stride == math.MinInt64 {
			return ssa.NoValue, 0, 0, 0, false
		}
		step := uint64(-stride)
		switch op {
		case goir.OpCmpGT:
			if initHi <= bound {
				return iv, int64(initLo), int64(initHi), 1, true
			}
			if bound < step-1 {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (initHi-bound-1)/step + 1
			if trips > uint64(maxUnpolledInnerTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, int64(bound + 1), int64(initHi), int64(trips), true
		case goir.OpCmpGE:
			if initHi < bound {
				return iv, int64(initLo), int64(initHi), 1, true
			}
			if bound < step {
				return ssa.NoValue, 0, 0, 0, false
			}
			trips := (initHi-bound)/step + 1
			if trips > uint64(maxUnpolledInnerTrips) {
				return ssa.NoValue, 0, 0, 0, false
			}
			return iv, int64(bound), int64(initHi), int64(trips), true
		}
	}
	return ssa.NoValue, 0, 0, 0, false
}

func extractConstStep(v goir.Value, ivID ssa.ValueID, bits int) (int64, bool) {
	if v.NumArgs() != 2 {
		return 0, false
	}
	a0, a1 := v.Arg(0), v.Arg(1)
	switch v.Op() {
	case goir.OpAdd:
		if a0.ID() == ivID && a1.Op() == goir.OpConstInt {
			return signExtend(a1.AuxInt(), bits), true
		}
		if a1.ID() == ivID && a0.Op() == goir.OpConstInt {
			return signExtend(a0.AuxInt(), bits), true
		}
	case goir.OpSub:
		if a0.ID() == ivID && a1.Op() == goir.OpConstInt {
			d := signExtend(a1.AuxInt(), bits)
			if d == math.MinInt64 {
				return 0, false
			}
			return -d, true
		}
	}
	return 0, false
}

func evalInitRange(
	v goir.Value,
	signed bool,
	bits int,
	outerIVs map[ssa.ValueID]ivRange,
) (lo, hi int64, ok bool) {
	if v.Op() == goir.OpConstInt {
		if signed {
			c := signExtend(v.AuxInt(), bits)
			return c, c, true
		}
		u := zeroExtend(v.AuxInt(), bits)
		return int64(u), int64(u), true
	}
	if !signed {
		return 0, 0, false
	}
	if r, found := outerIVs[v.ID()]; found {
		return r.lo, r.hi, true
	}
	if v.Op() == goir.OpAdd && v.NumArgs() == 2 {
		a0, a1 := v.Arg(0), v.Arg(1)
		if r, found := outerIVs[a0.ID()]; found && a1.Op() == goir.OpConstInt {
			off := signExtend(a1.AuxInt(), bits)
			if off >= -maxUnpolledInnerTrips && off <= maxUnpolledInnerTrips &&
				r.lo > math.MinInt64+maxUnpolledInnerTrips && r.hi < math.MaxInt64-maxUnpolledInnerTrips {
				return r.lo + off, r.hi + off, true
			}
		} else if r, found := outerIVs[a1.ID()]; found && a0.Op() == goir.OpConstInt {
			off := signExtend(a0.AuxInt(), bits)
			if off >= -maxUnpolledInnerTrips && off <= maxUnpolledInnerTrips &&
				r.lo > math.MinInt64+maxUnpolledInnerTrips && r.hi < math.MaxInt64-maxUnpolledInnerTrips {
				return r.lo + off, r.hi + off, true
			}
		}
	}
	return 0, 0, false
}

func intTypeProps(pkg *goir.Package, t goir.Type) (signed bool, bits int, ok bool) {
	switch t.Kind() {
	case goir.TypeInt8:
		return true, 8, true
	case goir.TypeInt16:
		return true, 16, true
	case goir.TypeInt32:
		return true, 32, true
	case goir.TypeInt64:
		return true, 64, true
	case goir.TypeInt:
		return true, int(pkg.WordSize() * 8), true
	case goir.TypeUint8:
		return false, 8, true
	case goir.TypeUint16:
		return false, 16, true
	case goir.TypeUint32:
		return false, 32, true
	case goir.TypeUint64:
		return false, 64, true
	case goir.TypeUint, goir.TypeUintptr:
		return false, int(pkg.WordSize() * 8), true
	default:
		return false, 0, false
	}
}

func signExtend(v int64, bits int) int64 {
	if bits >= 64 {
		return v
	}
	sh := uint(64 - bits)
	return (v << sh) >> sh
}

func zeroExtend(v int64, bits int) uint64 {
	if bits >= 64 {
		return uint64(v)
	}
	return uint64(v) & ((uint64(1) << bits) - 1)
}

func invertCmpOp(op goir.Op) goir.Op {
	switch op {
	case goir.OpCmpLT:
		return goir.OpCmpGE
	case goir.OpCmpLE:
		return goir.OpCmpGT
	case goir.OpCmpGT:
		return goir.OpCmpLE
	case goir.OpCmpGE:
		return goir.OpCmpLT
	case goir.OpCmpEQ:
		return goir.OpCmpNE
	case goir.OpCmpNE:
		return goir.OpCmpEQ
	default:
		return goir.OpInvalid
	}
}

func swapCmpOp(op goir.Op) goir.Op {
	switch op {
	case goir.OpCmpLT:
		return goir.OpCmpGT
	case goir.OpCmpLE:
		return goir.OpCmpGE
	case goir.OpCmpGT:
		return goir.OpCmpLT
	case goir.OpCmpGE:
		return goir.OpCmpLE
	case goir.OpCmpEQ, goir.OpCmpNE:
		return op
	default:
		return goir.OpInvalid
	}
}
