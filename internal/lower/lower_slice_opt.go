package lower

import (
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const stackTmpBufBytes = goir.StackTmpBufBytes

// scanFusedAppendMakes detects single-use allocating OpSliceMake instructions
// directly feeding an ellipsis OpSliceAppend in the same basic block with no
// intervening impure/trapping instructions (e.g. `append(s, make([]T, n)...)`
// used by slices.Grow, slices.Insert, slices.Concat, and bytes/crypto buffers).
// Fusing eliminates the temporary heap allocation while preserving exact
// makeslice panic, growslice capacity growth, zeroing, and GC write-barrier
// semantics.
func (fl *funcLowerer) scanFusedAppendMakes(rpo []ssa.BlockID) {
	if !fl.goFn.HasFeature(goir.FeatHasAllocSite) {
		return
	}

	// Count all non-memory data uses of every GoIR value across the function
	// (including block terminators) so we only fuse strictly single-use slices.
	nVals := fl.goFn.NumValues()
	var dataUses []int
	ensureUses := func() {
		if dataUses != nil {
			return
		}
		dataUses = make([]int, nVals)
		for bi := range fl.goFn.NumBlocks() {
			gb := fl.goFn.BlockAt(bi)
			for ci := range gb.NumControls() {
				if id := gb.Control(ci); id != ssa.NoValue && int(id) < nVals {
					dataUses[id]++
				}
			}
			for vi := range gb.NumValues() {
				v := gb.Value(vi)
				// Skip only memory-token OpSelectN projections so OpStore and
				// void OpCall (which are IsMemory()==true with real data Args)
				// are counted as uses of the allocated slice.
				if v.Op() == goir.OpSelectN && v.IsMemory() {
					continue
				}
				for ai := range v.NumArgs() {
					if id := v.ArgID(ai); id != ssa.NoValue && int(id) < nVals {
						dataUses[id]++
					}
				}
			}
		}
	}

	for _, bid := range rpo {
		gb := fl.goFn.BlockAt(int(bid))
		posInBlk := make(map[ssa.ValueID]int)
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			posInBlk[v.ID()] = vi
			if v.Op() != goir.OpSliceAppend || v.AuxInt() == 0 || v.NumArgs() != 2 {
				continue
			}
			slT := v.Arg(0).Type()
			arg1 := v.Arg(1)
			if slT.Kind() != goir.TypeSlice || arg1.Type().Kind() != goir.TypeSlice {
				continue
			}
			if !arg1.Type().Elem().Identical(slT.Elem()) {
				continue
			}
			if v.ArgID(0) == v.ArgID(1) {
				continue
			}

			var mk goir.Value
			if arg1.Op() == goir.OpSelectN && arg1.NumArgs() == 1 && !arg1.IsMemory() && arg1.AuxInt() == 0 && arg1.Arg(0).Op() == goir.OpSliceMake {
				mk = arg1.Arg(0)
			} else if arg1.Op() == goir.OpSliceMake {
				mk = arg1
			} else {
				continue
			}

			// Require allocating OpSliceMake form: (len) or (len, cap).
			if mk.NumArgs() < 1 || mk.NumArgs() > 2 {
				continue
			}
			if mk.NumArgs() == 2 {
				if k := mk.Arg(0).Type().Kind(); k == goir.TypePointer || k == goir.TypeUnsafePtr {
					continue
				}
			}
			mkPos, sameBlk := posInBlk[mk.ID()]
			if !sameBlk || mkPos >= vi {
				continue
			}

			// Require no impure/trapping instruction strictly between mk and v so
			// makeslice panic ordering cannot be altered.
			pureBetween := true
			for k := mkPos + 1; k < vi; k++ {
				iv := gb.Value(k)
				if iv.Op() == goir.OpSelectN && iv.NumArgs() == 1 && iv.ArgID(0) == mk.ID() {
					continue
				}
				if !iv.IsPure() {
					pureBetween = false
					break
				}
			}
			if !pureBetween {
				continue
			}

			ensureUses()
			if dataUses[arg1.ID()] != 1 {
				continue
			}
			if arg1.ID() != mk.ID() && dataUses[mk.ID()] != 1 {
				continue
			}

			if fl.fusedMakeSlice == nil {
				fl.fusedMakeSlice = make(map[ssa.ValueID]bool)
				fl.fusedAppendMake = make(map[ssa.ValueID]ssa.ValueID)
			}
			fl.fusedMakeSlice[mk.ID()] = true
			fl.fusedAppendMake[v.ID()] = mk.ID()
		}
	}
}

// coerceMakeSizeToWord converts a make size/capacity/hint argument to target
// Go int width without silently truncating wider 64-bit values on 32-bit
// targets. Values outside [0, MaxInt] map to overflowVal (-1 for slice/chan so
// runtime.makeslice/makechan panics, 0 for map matching runtime.makemap64).
func (fl *funcLowerer) coerceMakeSizeToWord(goVal goir.Value, lirVal ssa.ValueID, overflowVal int64) ssa.ValueID {
	k := goVal.Type().Kind()
	argBits := intBitWidth(k, fl.tl.wordSize)
	wordBits := fl.tl.wordSize * 8
	if argBits <= wordBits {
		return fl.coerceToWord(goVal, lirVal)
	}
	argPhys := fl.lirFn.Value(lirVal).TypeID
	maxInt := int64((uint64(1) << (uint(wordBits) - 1)) - 1)
	maxIntV := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, argPhys, maxInt, "")
	outOfRange := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", lirVal, maxIntV)
	trunc := fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, fl.tl.wordT, 0, "", lirVal)
	ovV := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, overflowVal, "")
	return fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, fl.tl.wordT, 0, "", outOfRange, ovV, trunc)
}

func (fl *funcLowerer) maxSliceElems(elemSz int64) int64 {
	var maxInt int64 = math.MaxInt64
	var maxAlloc uint64 = 1 << 48
	if fl.tl.wordSize == 4 {
		maxInt = math.MaxInt32
		maxAlloc = (1 << 31) - 1
	}
	if elemSz <= 0 {
		return maxInt
	}
	q := maxAlloc / uint64(elemSz)
	if q > uint64(maxInt) {
		return maxInt
	}
	return int64(q)
}

func (fl *funcLowerer) emitMakeSliceTrapGuard(v goir.Value, elemT goir.Type, cond, lenVal, capVal ssa.ValueID) {
	bTrap := fl.lirFn.AddBlock()
	bOK := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bTrap, bOK})
	rttiPtr := fl.lirFn.AddValue(bTrap, lir.OpSymAddr, fl.tl.ptrT, 0, fl.pl.typeGCRTTISym(elemT))
	pCall := fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.ptrT, 0, "runtime.makeslice", rttiPtr, lenVal, capVal)
	fl.setValDebug(pCall, v)
	fl.markSafepoint(pCall, nil)
	if fl.hasDefer {
		bNorm := fl.lirFn.AddBlock()
		bLPad := fl.getSharedDeferLPad()
		fl.lirFn.SetBlock(bTrap, lir.BlockInvoke, []ssa.ValueID{pCall}, []ssa.BlockID{bNorm, bLPad})
		fl.lirFn.SetBlock(bNorm, lir.BlockUnreachable, nil, nil)
	} else {
		fl.lirFn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)
	}
	fl.curBlk = bOK
}

func (fl *funcLowerer) emitGrowSliceCall(
	bGrow, bMerge ssa.BlockID,
	v goir.Value,
	growSym string,
	elemT goir.Type,
	oldPtr, oldLen, oldCap, addLen, elemSzVal, outCapPtr ssa.ValueID,
) (grownPtr, grownCap ssa.ValueID) {
	growArg := elemSzVal
	if growSym == "runtime.growslice" {
		growArg = fl.lirFn.AddValue(bGrow, lir.OpSymAddr, fl.tl.ptrT, 0, fl.pl.typeGCRTTISym(elemT))
	}
	grownPtr = fl.lirFn.AddValue(bGrow, lir.OpCall, fl.tl.ptrT, 0, growSym, oldPtr, oldLen, oldCap, addLen, growArg, outCapPtr)
	fl.setValDebug(grownPtr, v)
	fl.markSafepoint(grownPtr, nil)
	loadBlk := bGrow
	if fl.hasDefer {
		bNorm := fl.lirFn.AddBlock()
		bLPad := fl.getSharedDeferLPad()
		fl.lirFn.SetBlock(bGrow, lir.BlockInvoke, []ssa.ValueID{grownPtr}, []ssa.BlockID{bNorm, bLPad})
		loadBlk = bNorm
	}
	grownCap = fl.lirFn.AddValue(loadBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordAlign, "", outCapPtr)
	fl.lirFn.SetBlock(loadBlk, lir.BlockPlain, nil, []ssa.BlockID{bMerge})
	return grownPtr, grownCap
}

// lowerFusedAppendMake lowers `append(s, make([]T, len[, cap])...)` in a single
// allocation: validates make bounds, grows s directly if needed (reusing
// growslice's freshly zeroed tail), or zeroes oldPtr[oldLen:oldLen+len] in
// place with a Yuasa pre-barrier when elemT has pointers.
func (fl *funcLowerer) lowerFusedAppendMake(v, mk goir.Value) error {
	slVal := fl.getVal(v.ArgID(0))
	slT := v.Arg(0).Type()
	elemT := slT.Elem()
	elemSz := max(elemT.Size(), 0)
	elemAlign := max(elemT.Align(), 1)

	mkLenGo := mk.Arg(0)
	mkLenVal := fl.coerceMakeSizeToWord(mkLenGo, fl.getVal(mkLenGo.ID()), -1)
	mkCapGo := mkLenGo
	mkCapVal := mkLenVal
	twoDistinct := false
	if mk.NumArgs() >= 2 && mk.ArgID(1) != mk.ArgID(0) {
		mkCapGo = mk.Arg(1)
		mkCapVal = fl.coerceMakeSizeToWord(mkCapGo, fl.getVal(mkCapGo.ID()), -1)
		twoDistinct = true
	}

	// 1. Preserve exact runtime.makeslice bounds/overflow panic semantics.
	maxElems := fl.maxSliceElems(elemSz)
	constValid := mkLenGo.Op() == goir.OpConstInt && mkCapGo.Op() == goir.OpConstInt &&
		mkLenGo.AuxInt() >= 0 && mkCapGo.AuxInt() >= mkLenGo.AuxInt() && mkCapGo.AuxInt() <= maxElems
	if !constValid {
		maxElemsVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, maxElems, "")
		bad := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", mkCapVal, maxElemsVal)
		if twoDistinct {
			badLen := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", mkLenVal, mkCapVal)
			bad = fl.lirFn.AddValue(fl.curBlk, lir.OpOr, fl.tl.i1T, 0, "", bad, badLen)
		}
		fl.emitMakeSliceTrapGuard(mk, elemT, bad, mkLenVal, mkCapVal)
	}

	oldPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", slVal)
	fl.registerBaseOf(oldPtr, slVal)
	oldLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceLenFieldIdx), "", slVal)
	oldCap := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceCapFieldIdx), "", slVal)
	outCapPtr := fl.preWordSlot[v.ID()]
	elemSzVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, elemSz, "")

	growSym := "runtime.growslice"
	if !elemT.HasPointers() {
		growSym = "runtime.growsliceNoScan"
	}

	// 2. Single-allocation grow path (already zero-initialized by growslice) vs
	//    in-place zeroing of oldPtr[oldLen : oldLen+mkLen] when capacity suffices.
	rem := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", oldCap, oldLen)
	needGrow := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", mkLenVal, rem)
	bGrow := fl.lirFn.AddBlock()
	bNoGrow := fl.lirFn.AddBlock()
	bMerge := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{needGrow}, []ssa.BlockID{bGrow, bNoGrow})

	grownPtr, grownCap := fl.emitGrowSliceCall(bGrow, bMerge, v, growSym, elemT, oldPtr, oldLen, oldCap, mkLenVal, elemSzVal, outCapPtr)

	var newPtr, newCap ssa.ValueID
	if elemSz > 0 {
		zeroW := fl.lirFn.AddValue(bNoGrow, lir.OpConstInt, fl.tl.wordT, 0, "")
		hasData := fl.lirFn.AddValue(bNoGrow, lir.OpICmp, fl.tl.i1T, lir.ICmpSGT, "", mkLenVal, zeroW)
		bZero := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(bNoGrow, lir.BlockIf, []ssa.ValueID{hasData}, []ssa.BlockID{bZero, bMerge})

		dstPtr := fl.lirFn.AddValue(bZero, lir.OpGEP, fl.tl.ptrT, elemSz, "", oldPtr, oldLen)
		if fl.canMarkInBounds(v.ArgID(0)) {
			fl.lirFn.Value(dstPtr).AddFlags(lir.FlagInBounds)
		}
		fl.registerBaseOf(dstPtr, oldPtr)
		byteLen := mkLenVal
		if elemSz != 1 {
			byteLen = fl.lirFn.AddValue(bZero, lir.OpIMul, fl.tl.wordT, 0, "", mkLenVal, elemSzVal)
		}
		needWB := fl.pl.opts.GCCaps.NeedsWriteBarrier && elemT.HasPointers() &&
			!fl.suppressWriteBarrier()
		if needWB {
			wbPre := fl.lirFn.AddValue(bZero, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, byteLen)
			fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
		}
		zeroB := fl.lirFn.AddValue(bZero, lir.OpConstInt, fl.tl.i8T, 0, "")
		_ = fl.lirFn.AddValue(bZero, lir.OpMemset, fl.tl.voidT, elemAlign, "", dstPtr, zeroB, byteLen)
		fl.lirFn.SetBlock(bZero, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

		// Predecessor order of bMerge is strictly [bGrow, bNoGrow, bZero].
		newPtr = fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.ptrT, 0, "", grownPtr, oldPtr, oldPtr)
		newCap = fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.wordT, 0, "", grownCap, oldCap, oldCap)
	} else {
		fl.lirFn.SetBlock(bNoGrow, lir.BlockPlain, nil, []ssa.BlockID{bMerge})
		newPtr = fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.ptrT, 0, "", grownPtr, oldPtr)
		newCap = fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.wordT, 0, "", grownCap, oldCap)
	}

	fl.curBlk = bMerge
	newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpIAdd, fl.tl.wordT, 0, "", oldLen, mkLenVal)
	z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
	s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, newPtr)
	s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceLenFieldIdx), "", s1, newLen)
	s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceCapFieldIdx), "", s2, newCap)
	if resTypes := fl.dataResultTypes(v); len(resTypes) > 0 {
		fl.registerGCRoot(s3, resTypes[0].ID())
	}
	fl.bindSingleOrTuple(v, s3)
	return nil
}

// tryLowerStackConvert lowers non-escaping FlagStackBuf string<->[]byte
// conversions into stack-backed buffers (with exact constant sizing for small
// string literals or a 64B stack tmpBuf fast path with heap fallback for
// dynamic lengths), keeping lower_arith.go untouched.
func (fl *funcLowerer) tryLowerStackConvert(v goir.Value) bool {
	useDStack := v.HasFlag(goir.FlagDStackSlot) && v.NumArgs() == 2
	if (!v.HasFlag(goir.FlagStackBuf) && !useDStack) || v.NumArgs() < 1 {
		return false
	}
	getBufSlot := func() (ssa.ValueID, bool) {
		if useDStack {
			return fl.getVal(v.ArgID(1)), true
		}
		slot, ok := fl.preAllocSlot[v.ID()]
		return slot, ok
	}
	srcGo := v.Arg(0)
	srcT := srcGo.Type()
	dstT := v.Type()
	if resTypes := fl.dataResultTypes(v); len(resTypes) > 0 {
		dstT = resTypes[0]
	}
	sk, dk := srcT.Kind(), dstT.Kind()

	// 1. Mutable non-escaping string -> []byte.
	if sk == goir.TypeString && dk == goir.TypeSlice && dstT.Elem().Kind() == goir.TypeUint8 {
		if srcGo.Op() == goir.OpConstString {
			n := int64(len(srcGo.SymName()))
			if n == 0 {
				zeroBase := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.gcZeroBase")
				zeroW := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
				z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
				s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, zeroBase)
				s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceLenFieldIdx), "", s1, zeroW)
				s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceCapFieldIdx), "", s2, zeroW)
				fl.bindSingleOrTuple(v, s3)
				return true
			}
			slot, ok := getBufSlot()
			if !ok {
				return false
			}
			src := fl.getVal(v.ArgID(0))
			sPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", src)
			lenVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, n, "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, 1, "", slot, sPtr, lenVal)
			z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
			s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, slot)
			s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceLenFieldIdx), "", s1, lenVal)
			s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceCapFieldIdx), "", s2, lenVal)
			fl.registerGCRoot(s3, dstT.ID())
			fl.bindSingleOrTuple(v, s3)
			return true
		}

		slot, ok := getBufSlot()
		if !ok {
			return false
		}
		src := fl.getVal(v.ArgID(0))
		sPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", src)
		fl.registerBaseOf(sPtr, src)
		sLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", src)
		newPtr := fl.emitTmpBufCopyOrCall(slot, sPtr, sLen, "runtime.stringtoslicebyte")
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceLenFieldIdx), "", s1, sLen)
		s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceCapFieldIdx), "", s2, sLen)
		fl.registerGCRoot(s3, dstT.ID())
		fl.bindSingleOrTuple(v, s3)
		return true
	}

	// 2. Non-escaping []byte -> string when source slice may be mutated later.
	if sk == goir.TypeSlice && srcT.Elem().Kind() == goir.TypeUint8 && dk == goir.TypeString {
		slot, ok := getBufSlot()
		if !ok {
			return false
		}
		src := fl.getVal(v.ArgID(0))
		bPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", src)
		fl.registerBaseOf(bPtr, src)
		bLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceLenFieldIdx), "", src)
		newPtr := fl.emitTmpBufCopyOrCall(slot, bPtr, bLen, "runtime.slicebytetostring")
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, int64(fl.tl.strLenFieldIdx), "", s1, bLen)
		fl.registerGCRoot(s2, dstT.ID())
		fl.bindSingleOrTuple(v, s2)
		return true
	}

	return false
}

func (fl *funcLowerer) emitTmpBufCopyOrCall(slot, srcPtr, nLen ssa.ValueID, slowSym string) ssa.ValueID {
	lim := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, stackTmpBufBytes, "")
	fits := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpULE, "", nLen, lim)
	bFast := fl.lirFn.AddBlock()
	bCopy := fl.lirFn.AddBlock()
	bSlow := fl.lirFn.AddBlock()
	bMerge := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{fits}, []ssa.BlockID{bFast, bSlow})

	zeroW := fl.lirFn.AddValue(bFast, lir.OpConstInt, fl.tl.wordT, 0, "")
	nonEmpty := fl.lirFn.AddValue(bFast, lir.OpICmp, fl.tl.i1T, lir.ICmpSGT, "", nLen, zeroW)
	zeroBase := fl.lirFn.AddValue(bFast, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.gcZeroBase")
	fl.lirFn.SetBlock(bFast, lir.BlockIf, []ssa.ValueID{nonEmpty}, []ssa.BlockID{bCopy, bMerge})

	_ = fl.lirFn.AddValue(bCopy, lir.OpMemmove, fl.tl.voidT, 1, "", slot, srcPtr, nLen)
	fl.lirFn.SetBlock(bCopy, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	heapPtr := fl.lirFn.AddValue(bSlow, lir.OpCall, fl.tl.ptrT, 0, slowSym, srcPtr, nLen)
	fl.lirFn.Value(heapPtr).AddFlags(lir.FlagNoUnwind)
	fl.markSafepoint(heapPtr, nil)
	fl.lirFn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	fl.curBlk = bMerge
	// Predecessor order of bMerge is strictly [bFast, bCopy, bSlow].
	return fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.ptrT, 0, "", zeroBase, slot, heapPtr)
}
