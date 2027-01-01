package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) lowerSliceMake(v goir.Value) error {
	if fl.fusedMakeSlice[v.ID()] {
		// Consumed directly by a fused OpSliceAppend in this block; emit a dead
		// zero placeholder so any OpSelectN projection stays mapped without allocating.
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
		fl.bindSingleOrTuple(v, z)
		return nil
	}
	var ptrVal, lenVal, capVal ssa.ValueID
	if v.NumArgs() == 3 {
		ptrVal = fl.getVal(v.ArgID(0))
		lenVal = fl.coerceToWord(v.Arg(1), fl.getVal(v.ArgID(1)))
		capVal = fl.coerceToWord(v.Arg(2), fl.getVal(v.ArgID(2)))
		if v.HasFlag(goir.FlagDStackSlot) {
			fl.emitDStackSliceLenGuard(v, lenVal, capVal)
		}
	} else {
		lenVal = fl.coerceMakeSizeToWord(v.Arg(0), fl.getVal(v.ArgID(0)), -1)
		if v.NumArgs() >= 2 && v.ArgID(1) != v.ArgID(0) {
			capVal = fl.coerceMakeSizeToWord(v.Arg(1), fl.getVal(v.ArgID(1)), -1)
		} else {
			capVal = lenVal
		}
		elemT := fl.pl.pkg.Type(v.AuxType())
		if elemT.Kind() == goir.TypeSlice {
			elemT = elemT.Elem()
		}
		if slot, ok := fl.preAllocSlot[v.ID()]; ok {
			// Guard dynamic len against negative or > cap before using stack slot.
			capArg := v.Arg(0)
			if v.NumArgs() >= 2 {
				capArg = v.Arg(1)
			}
			lenConstOK := v.Arg(0).Op() == goir.OpConstInt && v.Arg(0).AuxInt() >= 0 && v.Arg(0).AuxInt() <= capArg.AuxInt()
			if !lenConstOK {
				badLen := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", lenVal, capVal)
				fl.emitMakeSliceTrapGuard(v, elemT, badLen, lenVal, capVal)
			}
			// Non-escaping slice with small constant capacity: zero-initialize stack backing array.
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, fl.lirFn.Value(slot).AuxInt, "")
			zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, max(elemT.Align(), 1), "", slot, zeroB, sz)
			ptrVal = slot
		} else if v.Arg(0).Op() == goir.OpConstInt && v.Arg(0).AuxInt() == 0 &&
			(v.NumArgs() < 2 || (v.Arg(1).Op() == goir.OpConstInt && v.Arg(1).AuxInt() == 0)) {
			// Zero-capacity make([]T, 0, 0): non-nil sentinel with zero runtime call.
			ptrVal = fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.gcZeroBase")
		} else {
			rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, fl.pl.typeGCRTTISym(elemT))
			ptrVal = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.makeslice", rttiPtr, lenVal, capVal)
			fl.setValDebug(ptrVal, v)
			fl.markSafepoint(ptrVal, nil)
			fl.wrapDeferInvokeIfNeeded(ptrVal)
		}
	}
	z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
	s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, ptrVal)
	s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceLenFieldIdx), "", s1, lenVal)
	s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceCapFieldIdx), "", s2, capVal)
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) > 0 {
		fl.registerGCRoot(s3, resTypes[0].ID())
	}
	fl.bindSingleOrTuple(v, s3)
	return nil
}

func (fl *funcLowerer) lowerSliceSub(v goir.Value) error {
	s := fl.getVal(v.ArgID(0))
	low := fl.coerceToWord(v.Arg(1), fl.getVal(v.ArgID(1)))
	high := fl.coerceToWord(v.Arg(2), fl.getVal(v.ArgID(2)))
	argT := v.Arg(0).Type()

	if argT.Kind() == goir.TypeString {
		basePtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", s)
		newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", high, low)
		zeroW := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
		isEmpty := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", newLen, zeroW)
		safeLow := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, fl.tl.wordT, 0, "", isEmpty, zeroW, low)
		newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, 1, "", basePtr, safeLow)
		if fl.canMarkInBounds(v.ArgID(0)) {
			fl.lirFn.Value(newPtr).AddFlags(lir.FlagInBounds)
		}
		fl.registerBaseOf(newPtr, s)
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, int64(fl.tl.strLenFieldIdx), "", s1, newLen)
		fl.registerBaseOf(s2, s)
		fl.valMap[v.ID()] = s2
		return nil
	}

	var basePtr, maxIdx ssa.ValueID
	var stride int64 = 1
	if argT.Kind() == goir.TypePointer {
		basePtr = s
		if argT.Elem().Kind() == goir.TypeArray {
			stride = argT.Elem().Elem().Size()
		}
		maxIdx = fl.coerceToWord(v.Arg(3), fl.getVal(v.ArgID(3)))
	} else {
		basePtr = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", s)
		if argT.Kind() == goir.TypeSlice {
			stride = argT.Elem().Size()
		}
		if v.NumArgs() >= 4 {
			maxIdx = fl.coerceToWord(v.Arg(3), fl.getVal(v.ArgID(3)))
		} else {
			maxIdx = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceCapFieldIdx), "", s)
		}
	}

	newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", high, low)
	newCap := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", maxIdx, low)
	var newPtr ssa.ValueID
	if stride == 0 {
		newPtr = basePtr
	} else {
		// Clamp offset to 0 when resulting cap == 0 so slice base never points past end of backing array.
		zeroW := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
		capZero := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", newCap, zeroW)
		safeLow := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, fl.tl.wordT, 0, "", capZero, zeroW, low)
		newPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, stride, "", basePtr, safeLow)
		if fl.canMarkInBounds(v.ArgID(0)) {
			fl.lirFn.Value(newPtr).AddFlags(lir.FlagInBounds)
		}
	}
	fl.registerBaseOf(newPtr, s)
	z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
	s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, newPtr)
	s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceLenFieldIdx), "", s1, newLen)
	s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceCapFieldIdx), "", s2, newCap)
	fl.registerBaseOf(s3, s)
	fl.valMap[v.ID()] = s3
	return nil
}

func (fl *funcLowerer) lowerSliceAppend(v goir.Value) error {
	if mkID, ok := fl.fusedAppendMake[v.ID()]; ok {
		return fl.lowerFusedAppendMake(v, fl.goFn.Value(mkID))
	}
	slVal := fl.getVal(v.ArgID(0))
	slT := v.Arg(0).Type()
	elemT := slT.Elem()
	elemSz := max(elemT.Size(), 0)
	elemAlign := max(elemT.Align(), 1)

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

	isEllipsis := v.AuxInt() != 0
	if isEllipsis {
		other := fl.getVal(v.ArgID(1))
		otherLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceLenFieldIdx), "", other)

		// Inline fast path: skip runtime.growslice* when otherLen <= oldCap - oldLen (unsigned).
		rem := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", oldCap, oldLen)
		needGrow := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", otherLen, rem)
		bGrow := fl.lirFn.AddBlock()
		bMerge := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{needGrow}, []ssa.BlockID{bGrow, bMerge})

		grownPtr, grownCap := fl.emitGrowSliceCall(bGrow, bMerge, v, growSym, elemT, oldPtr, oldLen, oldCap, otherLen, elemSzVal, outCapPtr)

		fl.curBlk = bMerge
		newPtr := fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.ptrT, 0, "", oldPtr, grownPtr)
		newCap := fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.wordT, 0, "", oldCap, grownCap)

		if elemSz > 0 {
			zeroW := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
			hasData := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpSGT, "", otherLen, zeroW)
			bCopy := fl.lirFn.AddBlock()
			bAfter := fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{hasData}, []ssa.BlockID{bCopy, bAfter})

			otherPtr := fl.lirFn.AddValue(bCopy, lir.OpSelectN, fl.tl.ptrT, 0, "", other)
			fl.registerBaseOf(otherPtr, other)
			dstPtr := fl.lirFn.AddValue(bCopy, lir.OpGEP, fl.tl.ptrT, elemSz, "", newPtr, oldLen)
			if fl.canMarkInBounds(v.ArgID(0)) {
				fl.lirFn.Value(dstPtr).AddFlags(lir.FlagInBounds)
			}
			fl.registerBaseOf(dstPtr, newPtr)
			byteLen := otherLen
			if elemSz != 1 {
				byteLen = fl.lirFn.AddValue(bCopy, lir.OpIMul, fl.tl.wordT, 0, "", otherLen, elemSzVal)
			}
			needWB := fl.pl.opts.GCCaps.NeedsWriteBarrier && elemT.HasPointers() &&
				!fl.suppressWriteBarrier()
			if needWB {
				wbPre := fl.lirFn.AddValue(bCopy, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, byteLen)
				fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
			}
			_ = fl.lirFn.AddValue(bCopy, lir.OpMemmove, fl.tl.voidT, elemAlign, "", dstPtr, otherPtr, byteLen)
			if needWB {
				wbPost := fl.lirFn.AddValue(bCopy, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, byteLen)
				fl.lirFn.Value(wbPost).AddFlags(lir.FlagNoUnwind)
			}
			fl.lirFn.SetBlock(bCopy, lir.BlockPlain, nil, []ssa.BlockID{bAfter})
			fl.curBlk = bAfter
		}
		newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpIAdd, fl.tl.wordT, 0, "", oldLen, otherLen)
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

	addCount := int64(max(v.NumArgs()-1, 0))
	addLenVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, addCount, "")

	// Inline fast path: skip runtime.growslice* when addCount <= oldCap - oldLen (unsigned).
	var newPtr, newCap ssa.ValueID
	if addCount == 0 {
		newPtr, newCap = oldPtr, oldCap
	} else {
		rem := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", oldCap, oldLen)
		needGrow := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", addLenVal, rem)
		bGrow := fl.lirFn.AddBlock()
		bMerge := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{needGrow}, []ssa.BlockID{bGrow, bMerge})

		grownPtr, grownCap := fl.emitGrowSliceCall(bGrow, bMerge, v, growSym, elemT, oldPtr, oldLen, oldCap, addLenVal, elemSzVal, outCapPtr)

		fl.curBlk = bMerge
		newPtr = fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.ptrT, 0, "", oldPtr, grownPtr)
		newCap = fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.wordT, 0, "", oldCap, grownCap)
	}
	for i := 1; i < v.NumArgs(); i++ {
		if elemSz == 0 {
			continue
		}
		idx := oldLen
		if i > 1 {
			off := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, int64(i-1), "")
			idx = fl.lirFn.AddValue(fl.curBlk, lir.OpIAdd, fl.tl.wordT, 0, "", oldLen, off)
		}
		ep := fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, elemSz, "", newPtr, idx)
		if fl.canMarkInBounds(v.ArgID(0)) {
			fl.lirFn.Value(ep).AddFlags(lir.FlagInBounds)
		}
		fl.registerBaseOf(ep, newPtr)
		ev := fl.getVal(v.ArgID(i))
		fl.emitHeapStoreWithBarrier(ep, ev, elemT, elemAlign)
	}
	newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpIAdd, fl.tl.wordT, 0, "", oldLen, addLenVal)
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

func (fl *funcLowerer) lowerSliceCopy(v goir.Value) error {
	dst := fl.getVal(v.ArgID(0))
	src := fl.getVal(v.ArgID(1))
	dstPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", dst)
	dstLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceLenFieldIdx), "", dst)
	srcPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", src)
	srcLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceLenFieldIdx), "", src)
	var elemSz int64 = 1
	var elemAlign int64 = 1
	var elemHasPtrs bool
	if dt := v.Arg(0).Type(); dt.Kind() == goir.TypeSlice {
		elemSz = max(dt.Elem().Size(), 0)
		elemAlign = max(dt.Elem().Align(), 1)
		elemHasPtrs = dt.Elem().HasPointers()
	}
	lt := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpSLT, "", dstLen, srcLen)
	minLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, fl.tl.wordT, 0, "", lt, dstLen, srcLen)
	if elemSz == 0 {
		fl.bindSingleOrTuple(v, minLen)
		return nil
	}
	zeroW := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
	pos := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpSGT, "", minLen, zeroW)
	diff := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", dstPtr, srcPtr)
	doCopy := fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, fl.tl.i1T, 0, "", pos, diff)
	bCopy := fl.lirFn.AddBlock()
	bDone := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{doCopy}, []ssa.BlockID{bCopy, bDone})

	byteLen := minLen
	if elemSz != 1 {
		elemSzVal := fl.lirFn.AddValue(bCopy, lir.OpConstInt, fl.tl.wordT, elemSz, "")
		byteLen = fl.lirFn.AddValue(bCopy, lir.OpIMul, fl.tl.wordT, 0, "", minLen, elemSzVal)
	}
	needWB := elemHasPtrs && fl.pl.opts.GCCaps.NeedsWriteBarrier &&
		!fl.suppressWriteBarrier()
	if needWB {
		wbPre := fl.lirFn.AddValue(bCopy, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, byteLen)
		fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
	}
	_ = fl.lirFn.AddValue(bCopy, lir.OpMemmove, fl.tl.voidT, elemAlign, "", dstPtr, srcPtr, byteLen)
	if needWB {
		wbPost := fl.lirFn.AddValue(bCopy, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, byteLen)
		fl.lirFn.Value(wbPost).AddFlags(lir.FlagNoUnwind)
	}
	fl.lirFn.SetBlock(bCopy, lir.BlockPlain, nil, []ssa.BlockID{bDone})
	fl.curBlk = bDone
	fl.bindSingleOrTuple(v, minLen)
	return nil
}

func (fl *funcLowerer) emitGrowSliceCall(bGrow, bMerge ssa.BlockID, v goir.Value, growSym string, elemT goir.Type, oldPtr, oldLen, oldCap, addLen, elemSzVal, outCapPtr ssa.ValueID) (grownPtr, grownCap ssa.ValueID) {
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

// lowerSliceClear lowers `clear(slice)` (GoIR OpMemZero on a TypeSlice value)
// by zeroing len(s)*sizeof(elem) bytes when len(s) > 0 && sizeof(elem) > 0,
// emitting a Yuasa write barrier before memset when elements contain pointers.
func (fl *funcLowerer) lowerSliceClear(v goir.Value) error {
	slVal := fl.getVal(v.ArgID(0))
	elemT := v.Arg(0).Type().Elem()
	elemSz := elemT.Size()
	if elemSz <= 0 {
		return nil
	}
	elemAlign := max(elemT.Align(), 1)
	slPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", slVal)
	fl.registerBaseOf(slPtr, slVal)
	slLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceLenFieldIdx), "", slVal)

	zeroW := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
	hasData := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpSGT, "", slLen, zeroW)
	bClear := fl.lirFn.AddBlock()
	bDone := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{hasData}, []ssa.BlockID{bClear, bDone})

	byteLen := slLen
	if elemSz != 1 {
		elemSzVal := fl.lirFn.AddValue(bClear, lir.OpConstInt, fl.tl.wordT, elemSz, "")
		byteLen = fl.lirFn.AddValue(bClear, lir.OpIMul, fl.tl.wordT, 0, "", slLen, elemSzVal)
	}
	needWB := elemT.HasPointers() && fl.pl.opts.GCCaps.NeedsWriteBarrier &&
		!fl.suppressWriteBarrier()
	if needWB {
		wbPre := fl.lirFn.AddValue(bClear, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", slPtr, byteLen)
		fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
	}
	zeroB := fl.lirFn.AddValue(bClear, lir.OpConstInt, fl.tl.i8T, 0, "")
	_ = fl.lirFn.AddValue(bClear, lir.OpMemset, fl.tl.voidT, elemAlign, "", slPtr, zeroB, byteLen)
	fl.lirFn.SetBlock(bClear, lir.BlockPlain, nil, []ssa.BlockID{bDone})
	fl.curBlk = bDone
	return nil
}

func (fl *funcLowerer) lowerStringConcat(v goir.Value) error {
	a := fl.getVal(v.ArgID(0))
	b := fl.getVal(v.ArgID(1))
	aPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", a)
	fl.registerBaseOf(aPtr, a)
	aLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", a)
	bPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", b)
	fl.registerBaseOf(bPtr, b)
	bLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", b)
	newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.concatstrings", aPtr, aLen, bPtr, bLen)
	fl.setValDebug(newPtr, v)
	fl.markSafepoint(newPtr, nil)
	fl.wrapDeferInvokeIfNeeded(newPtr)
	newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpIAdd, fl.tl.wordT, 0, "", aLen, bLen)
	z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
	s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, newPtr)
	s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, int64(fl.tl.strLenFieldIdx), "", s1, newLen)
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) > 0 {
		fl.registerGCRoot(s2, resTypes[0].ID())
	}
	fl.bindSingleOrTuple(v, s2)
	return nil
}

func (fl *funcLowerer) lowerIntrinsic(v goir.Value) error {
	sym := v.SymName()
	switch sym {
	case "print", "println":
		for i := range v.NumArgs() {
			if sym == "println" && i > 0 {
				sp := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printsp")
				fl.lirFn.Value(sp).AddFlags(lir.FlagNoUnwind)
			}
			argGo := v.Arg(i)
			argVal := fl.getVal(v.ArgID(i))
			k := argGo.Type().Kind()
			var c ssa.ValueID
			switch {
			case k == goir.TypeBool:
				b32 := fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, fl.tl.i32T, 0, "", argVal)
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printbool", b32)
			case isSignedIntKind(k):
				v64 := fl.coerceToI64(argGo, argVal, true)
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printint", v64)
			case isIntTypeKind(k):
				v64 := fl.coerceToI64(argGo, argVal, false)
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printuint", v64)
			case k == goir.TypeFloat32:
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printfloat32", argVal)
			case k == goir.TypeFloat64:
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printfloat", argVal)
			case k == goir.TypeComplex64:
				re := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.f32T, 0, "", argVal)
				im := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.f32T, 1, "", argVal)
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printcomplex64", re, im)
			case k == goir.TypeComplex128:
				re := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.f64T, 0, "", argVal)
				im := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.f64T, 1, "", argVal)
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printcomplex128", re, im)
			case k == goir.TypeString:
				p := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", argVal)
				l := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", argVal)
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printstring", p, l)
			case k == goir.TypeSlice:
				p := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", argVal)
				l := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceLenFieldIdx), "", argVal)
				cp := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceCapFieldIdx), "", argVal)
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printslice", p, l, cp)
			case k == goir.TypeInterface:
				t := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", argVal)
				d := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", argVal)
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printeface", t, d)
			default:
				p := argVal
				if fl.tl.cgu.Type(fl.lirFn.Value(argVal).TypeID).Kind() != lir.PhysPtr {
					p = fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
				}
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printpointer", p)
			}
			fl.lirFn.Value(c).AddFlags(lir.FlagNoUnwind)
		}
		if sym == "println" {
			nl := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printnl")
			fl.lirFn.Value(nl).AddFlags(lir.FlagNoUnwind)
		}
		return nil

	case "__llgo.eh.disarmDefer":
		return fl.lowerDisarmDefer(v)

	case "unsafe.String":
		p := fl.getVal(v.ArgID(0))
		l := fl.lowerUnsafeLenCheck(v, p, 1, "runtime.panicunsafestringlen", "runtime.panicunsafestringnilptr")
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, p)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, int64(fl.tl.strLenFieldIdx), "", s1, l)
		fl.registerBaseOf(s2, p)
		fl.bindSingleOrTuple(v, s2)
		return nil

	case "unsafe.Slice":
		p := fl.getVal(v.ArgID(0))
		var elemSz int64 = 1
		resTypes := fl.dataResultTypes(v)
		if len(resTypes) > 0 && resTypes[0].Kind() == goir.TypeSlice && resTypes[0].Elem().Valid() {
			elemSz = resTypes[0].Elem().Size()
		}
		l := fl.lowerUnsafeLenCheck(v, p, elemSz, "runtime.panicunsafeslicelen", "runtime.panicunsafeslicenilptr")
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, p)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceLenFieldIdx), "", s1, l)
		s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, int64(fl.tl.sliceCapFieldIdx), "", s2, l)
		fl.registerBaseOf(s3, p)
		fl.bindSingleOrTuple(v, s3)
		return nil

	case "complex":
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, physT, 0, "")
		c1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, physT, 0, "", z, fl.getVal(v.ArgID(0)))
		c2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, physT, 1, "", c1, fl.getVal(v.ArgID(1)))
		fl.valMap[v.ID()] = c2
		return nil

	case "real":
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, physT, 0, "", fl.getVal(v.ArgID(0)))
		return nil

	case "imag":
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, physT, 1, "", fl.getVal(v.ArgID(0)))
		return nil

	case "runtime.decoderune":
		strVal := fl.getVal(v.ArgID(0))
		posVal := fl.coerceToWord(v.Arg(1), fl.getVal(v.ArgID(1)))
		p := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", strVal)
		l := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", strVal)
		outNextPtr := fl.preWordSlot[v.ID()]
		rVal := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.i32T, 0, "runtime.decoderuneAt", p, l, posVal, outNextPtr)
		fl.lirFn.Value(rVal).AddFlags(lir.FlagNoUnwind)
		nextPos := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordAlign, "", outNextPtr)
		fl.tupleResults[v.ID()] = []ssa.ValueID{rVal, nextPos}
		return nil

	case "llgointernal.syscall":
		e := fl.targetEmitter()
		return e.LowerLinuxSyscall(v)
	}

	if v.IsMemory() {
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, fl.tl.voidT, v.AuxInt(), sym, fl.resolveArgs(v)...)
		return nil
	}
	physT, err := fl.tl.lowerSSAType(v.TypeID())
	if err != nil {
		return err
	}
	fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, physT, v.AuxInt(), sym, fl.resolveArgs(v)...)
	return nil
}

// lowerUnsafeLenCheck enforces Go's unsafe.Slice / unsafe.String runtime checks
// (negative length, int/address-space overflow, nil pointer with len > 0) and
// returns the validated word-sized length.
func (fl *funcLowerer) lowerUnsafeLenCheck(v goir.Value, ptrVal ssa.ValueID, elemSz int64, panicLenSym, panicNilSym string) ssa.ValueID {
	lenGo := v.Arg(1)
	lenRaw := fl.getVal(v.ArgID(1))
	lk := lenGo.Type().Kind()
	lw := intBitWidth(lk, fl.tl.wordSize)
	wordBits := fl.tl.wordSize * 8
	lSigned := isSignedIntKind(lk)

	// 1. Validate len fits in non-negative signed Go int: [0, MaxInt].
	lenPhys := fl.lirFn.Value(lenRaw).TypeID
	zeroLen := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, lenPhys, 0, "")
	if lSigned {
		isNeg := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpSLT, "", lenRaw, zeroLen)
		fl.emitPanicGuard(isNeg, panicLenSym, v)
	}
	if lw >= wordBits {
		maxInt := int64((uint64(1) << (uint(wordBits) - 1)) - 1)
		maxIntV := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, lenPhys, maxInt, "")
		if !lSigned || lw > wordBits {
			tooBig := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", lenRaw, maxIntV)
			fl.emitPanicGuard(tooBig, panicLenSym, v)
		}
	}

	l := fl.coerceToWord(lenGo, lenRaw)
	zeroW := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
	pInt := fl.lirFn.AddValue(fl.curBlk, lir.OpPtrToInt, fl.tl.wordT, 0, "", ptrVal)

	// 2. Check nil pointer with non-zero length.
	pIsNil := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", pInt, zeroW)
	lenPos := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", l, zeroW)
	nilNonZero := fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, fl.tl.i1T, 0, "", pIsNil, lenPos)
	fl.emitPanicGuard(nilNonZero, panicNilSym, v)

	if elemSz <= 0 {
		return l
	}

	// 3. Check mem = len * elemSz <= addrSpaceLimit - uintptr(ptr) without overflow.
	limitW := zeroW
	if fl.tl.addrSize < fl.tl.wordSize {
		limitW = fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, int64(1)<<uint(fl.tl.addrSize*8), "")
	}
	negPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", limitW, pInt)
	if elemSz == 1 {
		overAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", l, negPtr)
		fl.emitPanicGuard(overAddr, panicLenSym, v)
		return l
	}
	elemSzV := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, elemSz, "")
	maxElems := fl.lirFn.AddValue(fl.curBlk, lir.OpUDiv, fl.tl.wordT, 0, "", negPtr, elemSzV)
	overAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", l, maxElems)
	fl.emitPanicGuard(overAddr, panicLenSym, v)
	return l
}

func (fl *funcLowerer) lowerBoundsCheck(v goir.Value) error {
	if v.HasFlag(goir.FlagInBounds) || (fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit()) {
		return nil
	}
	idxGo, lenGo := v.Arg(0), v.Arg(1)
	idxRaw, lenRaw := fl.getVal(v.ArgID(0)), fl.getVal(v.ArgID(1))
	idxSigned := isSignedIntKind(idxGo.Type().Kind())
	wideIdx := intBitWidth(idxGo.Type().Kind(), fl.tl.wordSize) > fl.tl.wordSize*8
	idx64 := fl.coerceToI64(idxGo, idxRaw, idxSigned)
	len64 := fl.coerceToI64(lenGo, lenRaw, isSignedIntKind(lenGo.Type().Kind()))
	var oob ssa.ValueID
	if wideIdx {
		oob = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGE, "", idx64, len64)
	} else {
		idxW := fl.coerceToWord(idxGo, idxRaw)
		lenW := fl.coerceToWord(lenGo, lenRaw)
		oob = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGE, "", idxW, lenW)
	}
	fl.lirFn.Value(oob).AddFlags(lir.FlagUnlikely)
	bTrap := fl.lirFn.AddBlock()
	bOK := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{oob}, []ssa.BlockID{bTrap, bOK})
	var pCall ssa.ValueID
	if idxSigned && !wideIdx {
		idxW := fl.coerceToWord(idxGo, idxRaw)
		lenW := fl.coerceToWord(lenGo, lenRaw)
		pCall = fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.checkBounds", idxW, lenW)
	} else {
		var code int64
		if !idxSigned {
			code = 1
		}
		codeV := fl.lirFn.AddValue(bTrap, lir.OpConstInt, fl.tl.i8T, code, "")
		pCall = fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.panicBoundsCode", idx64, len64, codeV)
	}
	fl.finishPanicBlock(bTrap, pCall, v)
	fl.curBlk = bOK
	return nil
}

func (fl *funcLowerer) lowerSliceBoundsCheck(v goir.Value) error {
	if v.HasFlag(goir.FlagInBounds) || (fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit()) {
		return nil
	}
	nArgs := v.NumArgs()
	args64 := make([]ssa.ValueID, nArgs)
	unsigned := make([]int64, nArgs)
	allSignedWord := true
	for i := range nArgs {
		k := v.Arg(i).Type().Kind()
		sg := isSignedIntKind(k)
		if !sg {
			unsigned[i] = 1
			allSignedWord = false
		}
		if intBitWidth(k, fl.tl.wordSize) > fl.tl.wordSize*8 {
			allSignedWord = false
		}
		args64[i] = fl.coerceToI64(v.Arg(i), fl.getVal(v.ArgID(i)), sg)
	}
	hiBase, loBase := int64(2), int64(6)
	switch v.AuxInt() {
	case 1:
		hiBase, loBase = 4, 6
	case 2:
		hiBase, loBase = 8, 12
	case 3:
		hiBase, loBase = 10, 12
	case 4:
		hiBase, loBase = 12, 14
	}
	if nArgs == 3 {
		badHi := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", args64[1], args64[2])
		badLo := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", args64[0], args64[1])
		oob := fl.lirFn.AddValue(fl.curBlk, lir.OpOr, fl.tl.i1T, 0, "", badHi, badLo)
		fl.lirFn.Value(oob).AddFlags(lir.FlagUnlikely)
		bTrap := fl.lirFn.AddBlock()
		bOK := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{oob}, []ssa.BlockID{bTrap, bOK})
		var pCall ssa.ValueID
		if v.AuxInt() == 0 && allSignedWord {
			loW := fl.coerceToWord(v.Arg(0), fl.getVal(v.ArgID(0)))
			hiW := fl.coerceToWord(v.Arg(1), fl.getVal(v.ArgID(1)))
			capW := fl.coerceToWord(v.Arg(2), fl.getVal(v.ArgID(2)))
			pCall = fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.checkSliceBounds", loW, hiW, capW)
		} else {
			xVal := fl.lirFn.AddValue(bTrap, lir.OpSelect, fl.tl.i64T, 0, "", badHi, args64[1], args64[0])
			yVal := fl.lirFn.AddValue(bTrap, lir.OpSelect, fl.tl.i64T, 0, "", badHi, args64[2], args64[1])
			hiCodeV := fl.lirFn.AddValue(bTrap, lir.OpConstInt, fl.tl.i8T, hiBase|unsigned[1], "")
			loCodeV := fl.lirFn.AddValue(bTrap, lir.OpConstInt, fl.tl.i8T, loBase|unsigned[0], "")
			codeV := fl.lirFn.AddValue(bTrap, lir.OpSelect, fl.tl.i8T, 0, "", badHi, hiCodeV, loCodeV)
			pCall = fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.panicBoundsCode", xVal, yVal, codeV)
		}
		fl.finishPanicBlock(bTrap, pCall, v)
		fl.curBlk = bOK
		return nil
	}
	if nArgs == 2 {
		oob := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", args64[0], args64[1])
		fl.lirFn.Value(oob).AddFlags(lir.FlagUnlikely)
		bTrap := fl.lirFn.AddBlock()
		bOK := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{oob}, []ssa.BlockID{bTrap, bOK})
		var pCall ssa.ValueID
		if v.AuxInt() == 0 && allSignedWord {
			zero := fl.lirFn.AddValue(bTrap, lir.OpConstInt, fl.tl.wordT, 0, "")
			hiW := fl.coerceToWord(v.Arg(0), fl.getVal(v.ArgID(0)))
			capW := fl.coerceToWord(v.Arg(1), fl.getVal(v.ArgID(1)))
			pCall = fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.checkSliceBounds", zero, hiW, capW)
		} else {
			codeV := fl.lirFn.AddValue(bTrap, lir.OpConstInt, fl.tl.i8T, hiBase|unsigned[0], "")
			pCall = fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.panicBoundsCode", args64[0], args64[1], codeV)
		}
		fl.finishPanicBlock(bTrap, pCall, v)
		fl.curBlk = bOK
		return nil
	}
	argsW := make([]ssa.ValueID, nArgs)
	for i := range argsW {
		argsW[i] = fl.coerceToWord(v.Arg(i), fl.getVal(v.ArgID(i)))
	}
	pCall := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.checkSliceBounds", argsW...)
	fl.setValDebug(pCall, v)
	if fl.hasDefer {
		fl.markSafepoint(pCall, nil)
	}
	fl.wrapDeferInvokeIfNeeded(pCall)
	return nil
}
