package prove

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// tryMarkUninitMakeCopy tags a pointer-free allocating OpSliceMake with
// goir.FlagNoZero when it is immediately overwritten in full by a dominating
// OpSliceCopy(dst, src) in the same basic block, with:
//   - cap(dst) == len(dst) == n (no uncopied trailing capacity in [len:cap])
//   - elemT pointer-free (!HasPointers()) and non-zero size
//   - statically proven len(src) >= n at the point of OpSliceCopy
//   - zero intervening uses of dst (reads, stores, slices, escapes) and zero
//     intervening stores, calls, allocations, or safepoints between make and copy.
func tryMarkUninitMakeCopy(
	pkg *goir.Package,
	fn goir.Func,
	bid ssa.BlockID,
	b goir.Block,
	cpIdx int,
	cp goir.Value,
	ft *factsTable,
	slc *sliceLoadScope,
	pls *pureLoadScope,
	addFlags map[ssa.ValueID]goir.ValueFlags,
) {
	if cp.Op() != goir.OpSliceCopy || cp.NumArgs() < 2 {
		return
	}
	dstID := cp.ArgID(0)
	srcID := cp.ArgID(1)
	if dstID == ssa.NoValue || srcID == ssa.NoValue || dstID == srcID {
		return
	}
	dstVal := cp.Arg(0)
	srcVal := cp.Arg(1)

	var mk goir.Value
	if dstVal.Op() == goir.OpSelectN && !dstVal.IsMemory() && dstVal.AuxInt() == 0 && dstVal.NumArgs() == 1 && dstVal.Arg(0).Op() == goir.OpSliceMake {
		mk = dstVal.Arg(0)
	} else if dstVal.Op() == goir.OpSliceMake {
		mk = dstVal
	} else {
		return
	}
	if mk.BlockID() != bid || srcID == mk.ID() {
		return
	}
	if mk.HasFlag(goir.FlagDStackSlot) || mk.HasFlag(goir.FlagNoZero) {
		return
	}

	// Require allocating OpSliceMake form with cap == len.
	if mk.NumArgs() < 1 || mk.NumArgs() > 2 {
		return
	}
	if mk.NumArgs() == 2 {
		k0 := mk.Arg(0).Type().Kind()
		if k0 == goir.TypePointer || k0 == goir.TypeUnsafePtr {
			return
		}
		if mk.ArgID(1) != mk.ArgID(0) {
			a0, a1 := mk.Arg(0), mk.Arg(1)
			if a0.Op() != goir.OpConstInt || a1.Op() != goir.OpConstInt || a0.AuxInt() != a1.AuxInt() {
				return
			}
		}
	}

	// Require pointer-free, non-zero-sized element type and compatible src type.
	dstT := dstVal.Type()
	if !dstT.Valid() || dstT.Kind() != goir.TypeSlice {
		return
	}
	elemT := dstT.Elem()
	if !elemT.Valid() || elemT.HasPointers() || elemT.Size() <= 0 {
		return
	}
	mkElemT := pkg.Type(mk.AuxType())
	if mkElemT.Valid() && mkElemT.Kind() == goir.TypeSlice {
		mkElemT = mkElemT.Elem()
	}
	if !mkElemT.Valid() || mkElemT.HasPointers() || mkElemT.Size() != elemT.Size() {
		return
	}
	srcT := srcVal.Type()
	if !srcT.Valid() {
		return
	}
	switch srcT.Kind() {
	case goir.TypeSlice:
		if !srcT.Elem().Valid() || !srcT.Elem().Identical(elemT) {
			return
		}
	case goir.TypeString:
		if elemT.Kind() != goir.TypeUint8 {
			return
		}
	default:
		return
	}

	// Require word-sized signed length (Go int / len / const) for width-safe
	// relational comparison against len(src).
	lenArg := mk.Arg(0)
	if !lenArg.Valid() || !isSignedIntKind(lenArg.Type().Kind()) || lenArg.Type().Size() != pkg.WordSize() {
		return
	}
	if lenArg.Op() == goir.OpConstInt && lenArg.AuxInt() <= 0 {
		return
	}

	// Locate mk strictly before cp in the same basic block.
	mkIdx := -1
	for k := cpIdx - 1; k >= 0; k-- {
		if b.ValueID(k) == mk.ID() {
			mkIdx = k
			break
		}
	}
	if mkIdx < 0 {
		return
	}

	// Verify zero intervening uses of dst/mk (other than dstVal itself and mk's
	// trailing memory projection) and zero intervening stores, calls,
	// allocations, or safepoints.
	for k := mkIdx + 1; k < cpIdx; k++ {
		iv := b.Value(k)
		if iv.Op() == goir.OpSelectN && iv.NumArgs() == 1 && iv.ArgID(0) == mk.ID() {
			if iv.ID() == dstID || (iv.IsMemory() && iv.AuxInt() == 1) {
				continue
			}
			return
		}
		for ai := range iv.NumArgs() {
			aid := iv.ArgID(ai)
			if aid == mk.ID() || aid == dstID {
				return
			}
		}
		if iv.IsPure() {
			continue
		}
		switch iv.Op() {
		case goir.OpBoundsCheck, goir.OpSliceBoundsCheck, goir.OpNilCheck, goir.OpLoad:
			// Cannot alias or observe unescaped dst (0 prior uses); if a check
			// panics, unescaped noscan dst is unreachable from any defer/recover.
			continue
		default:
			return
		}
	}

	if !provenSrcCoversMakeLen(srcVal, lenArg, ft, slc, pls) {
		return
	}
	addFlags[mk.ID()] |= goir.FlagNoZero
}

// provenSrcCoversMakeLen reports whether len(srcVal) >= lenArg is statically
// proven at the point of OpSliceCopy.
func provenSrcCoversMakeLen(
	srcVal goir.Value,
	lenArg goir.Value,
	ft *factsTable,
	slc *sliceLoadScope,
	pls *pureLoadScope,
) bool {
	srcID := srcVal.ID()
	canonSrc := slc.resolveSlice(pls.resolve(srcID))
	lenID := pls.resolve(lenArg.ID())

	// 1. Direct exact len(src) match: make([]T, len(src)); copy(dst, src).
	if (lenArg.Op() == goir.OpSliceLen || lenArg.Op() == goir.OpStringLen) && lenArg.NumArgs() >= 1 {
		argSrc := slc.resolveSlice(pls.resolve(lenArg.ArgID(0)))
		if lenArg.ArgID(0) == srcID || argSrc == canonSrc {
			return true
		}
	}

	// 2. Subslice src = base[lo:hi] with proven 0 <= lo <= hi and hi - lo >= lenArg.
	if srcVal.Op() == goir.OpSliceSub && srcVal.NumArgs() >= 3 {
		loV, hiV := srcVal.Arg(1), srcVal.Arg(2)
		if loV.Valid() && hiV.Valid() {
			if loV.Op() == goir.OpConstInt && loV.AuxInt() == 0 && ft.isNonNeg(hiV.ID()) {
				hiID := pls.resolve(srcVal.ArgID(2))
				if hiID == lenID || ft.isLess(lenID, hiID, false, false) {
					return true
				}
			}
			if loV.Op() == goir.OpConstInt && hiV.Op() == goir.OpConstInt &&
				lenArg.Op() == goir.OpConstInt && loV.AuxInt() >= 0 && hiV.AuxInt() >= loV.AuxInt() &&
				hiV.AuxInt()-loV.AuxInt() >= lenArg.AuxInt() {
				return true
			}
		}
	}

	// 3. Relational/range proof via prove's dominator-scoped factsTable.
	if srcLenID, ok := ft.sliceLenOf[canonSrc]; ok {
		if srcLenID == lenArg.ID() || srcLenID == lenID ||
			ft.isLess(lenArg.ID(), srcLenID, false, false) ||
			ft.isLess(lenID, srcLenID, false, false) {
			return true
		}
		if lenArg.Op() == goir.OpConstInt {
			if r, ok := ft.getRange(srcLenID); ok && r.min >= lenArg.AuxInt() {
				return true
			}
		}
	}

	// 4. Constant length covered by constant string or constant-length slice make.
	if lenArg.Op() == goir.OpConstInt {
		want := lenArg.AuxInt()
		if srcVal.Op() == goir.OpConstString && int64(len(srcVal.SymName())) >= want {
			return true
		}
		srcMk := srcVal
		if srcMk.Op() == goir.OpSelectN && !srcMk.IsMemory() && srcMk.AuxInt() == 0 && srcMk.NumArgs() == 1 {
			srcMk = srcMk.Arg(0)
		}
		if srcMk.Op() == goir.OpSliceMake && srcMk.NumArgs() >= 1 {
			lenIdx := 0
			if srcMk.NumArgs() == 3 || (srcMk.NumArgs() == 2 && (srcMk.Arg(0).Type().Kind() == goir.TypePointer || srcMk.Arg(0).Type().Kind() == goir.TypeUnsafePtr)) {
				lenIdx = 1
			}
			if srcLen := srcMk.Arg(lenIdx); srcLen.Op() == goir.OpConstInt && srcLen.AuxInt() >= want {
				return true
			}
		}
	}

	return false
}
