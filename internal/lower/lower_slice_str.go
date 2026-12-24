package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) lowerSliceMake(v goir.Value) error {
	var ptrVal, lenVal, capVal ssa.ValueID
	if v.NumArgs() == 3 {
		ptrVal = fl.getVal(v.ArgID(0))
		lenVal = fl.getVal(v.ArgID(1))
		capVal = fl.getVal(v.ArgID(2))
	} else {
		lenVal = fl.getVal(v.ArgID(0))
		if v.NumArgs() >= 2 {
			capVal = fl.getVal(v.ArgID(1))
		} else {
			capVal = lenVal
		}
		elemT := fl.pl.pkg.Type(v.AuxType())
		if elemT.Kind() == goir.TypeSlice {
			elemT = elemT.Elem()
		}
		if slot, ok := fl.preAllocSlot[v.ID()]; ok {
			// Non-escaping no-scan slice with small constant capacity: stack-allocate backing array.
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, fl.lirFn.Value(slot).AuxInt, "")
			zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, max(elemT.Align(), 1), "", slot, zeroB, sz)
			ptrVal = slot
		} else if v.Arg(0).Op() == goir.OpConstInt && v.Arg(0).AuxInt() == 0 &&
			(v.NumArgs() < 2 || (v.Arg(1).Op() == goir.OpConstInt && v.Arg(1).AuxInt() == 0)) {
			// Zero-capacity make([]T, 0, 0): non-nil sentinel with zero runtime call.
			ptrVal = fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.gcZeroBase")
		} else {
			rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), elemT))
			ptrVal = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.makeslice", rttiPtr, lenVal, capVal)
			fl.lirFn.Value(ptrVal).SetPos(v.Pos())
			fl.markSafepoint(ptrVal, nil)
			fl.wrapDeferInvokeIfNeeded(ptrVal)
		}
	}
	z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
	s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, ptrVal)
	s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 1, "", s1, lenVal)
	s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 2, "", s2, capVal)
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
		newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, 1, "", basePtr, low)
		fl.registerBaseOf(newPtr, s)
		newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", high, low)
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 1, "", s1, newLen)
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
			maxIdx = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 2, "", s)
		}
	}

	newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, stride, "", basePtr, low)
	fl.registerBaseOf(newPtr, s)
	newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", high, low)
	newCap := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", maxIdx, low)
	z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
	s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, newPtr)
	s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 1, "", s1, newLen)
	s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 2, "", s2, newCap)
	fl.registerBaseOf(s3, s)
	fl.valMap[v.ID()] = s3
	return nil
}

func (fl *funcLowerer) lowerSliceAppend(v goir.Value) error {
	slVal := fl.getVal(v.ArgID(0))
	slT := v.Arg(0).Type()
	elemT := slT.Elem()
	elemSz := max(elemT.Size(), 0)
	elemAlign := max(elemT.Align(), 1)

	oldPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", slVal)
	fl.registerBaseOf(oldPtr, slVal)
	oldLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", slVal)
	oldCap := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 2, "", slVal)
	outCapPtr := fl.preWordSlot[v.ID()]
	elemSzVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, elemSz, "")

	growSym := "runtime.growslice"
	if !elemT.HasPointers() {
		growSym = "runtime.growsliceNoScan"
	}

	isEllipsis := v.AuxInt() != 0 || (v.NumArgs() == 2 && (v.Arg(1).Type().Identical(slT) ||
		(v.Arg(1).Type().Kind() == goir.TypeSlice && v.Arg(1).Type().Elem().Identical(elemT)) ||
		(v.Arg(1).Type().Kind() == goir.TypeString && elemT.Kind() == goir.TypeUint8)))
	if isEllipsis {
		other := fl.getVal(v.ArgID(1))
		otherLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", other)

		// Inline fast path: skip runtime.growslice* when otherLen <= oldCap - oldLen (unsigned).
		rem := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, fl.tl.wordT, 0, "", oldCap, oldLen)
		needGrow := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", otherLen, rem)
		bGrow := fl.lirFn.AddBlock()
		bMerge := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{needGrow}, []ssa.BlockID{bGrow, bMerge})

		grownPtr, grownCap := fl.emitGrowSliceCall(bGrow, bMerge, v, growSym, oldPtr, oldLen, oldCap, otherLen, elemSzVal, outCapPtr)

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
			fl.registerBaseOf(dstPtr, newPtr)
			byteLen := otherLen
			if elemSz != 1 {
				byteLen = fl.lirFn.AddValue(bCopy, lir.OpIMul, fl.tl.wordT, 0, "", otherLen, elemSzVal)
			}
			needWB := fl.pl.opts.GCCaps.NeedsWriteBarrier && elemT.HasPointers() &&
				!(fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit())
			if needWB {
				tls := fl.emitTLSLoad(bCopy)
				wbPre := fl.lirFn.AddValue(bCopy, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", tls, dstPtr, byteLen)
				fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
			}
			_ = fl.lirFn.AddValue(bCopy, lir.OpMemmove, fl.tl.voidT, elemAlign, "", dstPtr, otherPtr, byteLen)
			if needWB {
				tls := fl.emitTLSLoad(bCopy)
				wbPost := fl.lirFn.AddValue(bCopy, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", tls, dstPtr, byteLen)
				fl.lirFn.Value(wbPost).AddFlags(lir.FlagNoUnwind)
			}
			fl.lirFn.SetBlock(bCopy, lir.BlockPlain, nil, []ssa.BlockID{bAfter})
			fl.curBlk = bAfter
		}
		newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpIAdd, fl.tl.wordT, 0, "", oldLen, otherLen)
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 1, "", s1, newLen)
		s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 2, "", s2, newCap)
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

		grownPtr, grownCap := fl.emitGrowSliceCall(bGrow, bMerge, v, growSym, oldPtr, oldLen, oldCap, addLenVal, elemSzVal, outCapPtr)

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
		fl.registerBaseOf(ep, newPtr)
		ev := fl.getVal(v.ArgID(i))
		fl.emitHeapStoreWithBarrier(ep, ev, elemT, elemAlign)
	}
	newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpIAdd, fl.tl.wordT, 0, "", oldLen, addLenVal)
	z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
	s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, newPtr)
	s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 1, "", s1, newLen)
	s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 2, "", s2, newCap)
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
	dstLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", dst)
	srcPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", src)
	srcLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", src)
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
		!(fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit())
	if needWB {
		tls := fl.emitTLSLoad(bCopy)
		wbPre := fl.lirFn.AddValue(bCopy, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", tls, dstPtr, byteLen)
		fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
	}
	_ = fl.lirFn.AddValue(bCopy, lir.OpMemmove, fl.tl.voidT, elemAlign, "", dstPtr, srcPtr, byteLen)
	if needWB {
		tls := fl.emitTLSLoad(bCopy)
		wbPost := fl.lirFn.AddValue(bCopy, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", tls, dstPtr, byteLen)
		fl.lirFn.Value(wbPost).AddFlags(lir.FlagNoUnwind)
	}
	fl.lirFn.SetBlock(bCopy, lir.BlockPlain, nil, []ssa.BlockID{bDone})
	fl.curBlk = bDone
	fl.bindSingleOrTuple(v, minLen)
	return nil
}

func (fl *funcLowerer) emitGrowSliceCall(
	bGrow, bMerge ssa.BlockID,
	v goir.Value,
	growSym string,
	oldPtr, oldLen, oldCap, addLen, elemSzVal, outCapPtr ssa.ValueID,
) (grownPtr, grownCap ssa.ValueID) {
	grownPtr = fl.lirFn.AddValue(bGrow, lir.OpCall, fl.tl.ptrT, 0, growSym, oldPtr, oldLen, oldCap, addLen, elemSzVal, outCapPtr)
	fl.lirFn.Value(grownPtr).SetPos(v.Pos())
	fl.markSafepoint(grownPtr, nil)
	loadBlk := bGrow
	if fl.hasDefer {
		bNorm := fl.lirFn.AddBlock()
		bLPad := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(bGrow, lir.BlockInvoke, []ssa.ValueID{grownPtr}, []ssa.BlockID{bNorm, bLPad})
		ex := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
		ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, ex)
		fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
		fl.routeUnwindToDeferDrain(bLPad, ex)
		loadBlk = bNorm
	}
	grownCap = fl.lirFn.AddValue(loadBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordSize, "", outCapPtr)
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
	slLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", slVal)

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
		!(fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit())
	if needWB {
		tls := fl.emitTLSLoad(bClear)
		wbPre := fl.lirFn.AddValue(bClear, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", tls, slPtr, byteLen)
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
	aLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", a)
	bPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", b)
	fl.registerBaseOf(bPtr, b)
	bLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", b)
	newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.concatstrings", aPtr, aLen, bPtr, bLen)
	fl.lirFn.Value(newPtr).AddFlags(lir.FlagNoUnwind)
	fl.markSafepoint(newPtr, nil)
	newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpIAdd, fl.tl.wordT, 0, "", aLen, bLen)
	z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
	s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, newPtr)
	s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 1, "", s1, newLen)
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
				f64 := fl.lirFn.AddValue(fl.curBlk, lir.OpFPExt, fl.tl.f64T, 0, "", argVal)
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printfloat", f64)
			case k == goir.TypeFloat64:
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printfloat", argVal)
			case k == goir.TypeString:
				p := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", argVal)
				l := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", argVal)
				c = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.printstring", p, l)
			case k == goir.TypeSlice:
				p := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", argVal)
				l := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", argVal)
				cp := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 2, "", argVal)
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

	case "unsafe.String":
		p := fl.getVal(v.ArgID(0))
		l := fl.coerceToWord(v.Arg(1), fl.getVal(v.ArgID(1)))
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, p)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 1, "", s1, l)
		fl.valMap[v.ID()] = s2
		return nil

	case "unsafe.Slice":
		p := fl.getVal(v.ArgID(0))
		l := fl.coerceToWord(v.Arg(1), fl.getVal(v.ArgID(1)))
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, p)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 1, "", s1, l)
		s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 2, "", s2, l)
		fl.valMap[v.ID()] = s3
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
		l := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", strVal)
		outNextPtr := fl.preWordSlot[v.ID()]
		rVal := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.i32T, 0, "runtime.decoderuneAt", p, l, posVal, outNextPtr)
		fl.lirFn.Value(rVal).AddFlags(lir.FlagNoUnwind)
		nextPos := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordSize, "", outNextPtr)
		fl.tupleResults[v.ID()] = []ssa.ValueID{rVal, nextPos}
		return nil

	case "llgo.syscall":
		return fl.lowerLinuxSyscall(v)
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

// lowerLinuxSyscall lowers `//go:linkname ... llgo.syscall` calls into direct
// kernel inline-assembly traps (zero libc dependency) for Linux architectures.
func (fl *funcLowerer) lowerLinuxSyscall(v goir.Value) error {
	goos, goarch := "", ""
	if fl.pl.opts.Target != nil {
		goos = fl.pl.opts.Target.GOOS
		goarch = fl.pl.opts.Target.GOARCH
	}
	if goos != "linux" {
		return fmt.Errorf("lower llgo.syscall: unsupported GOOS %q (only linux is supported)", goos)
	}
	nArgs := v.NumArgs()
	if nArgs < 1 || nArgs > 7 {
		return fmt.Errorf("lower llgo.syscall: expected 1..7 arguments (num + up to 6 args), got %d", nArgs)
	}

	var tmpl, retReg, clobbers string
	var inRegs []string
	switch goarch {
	case "amd64":
		tmpl = "syscall"
		retReg = "={rax}"
		inRegs = []string{"{rax}", "{rdi}", "{rsi}", "{rdx}", "{r10}", "{r8}", "{r9}"}
		clobbers = "~{rcx},~{r11},~{memory},~{dirflag},~{fpsr},~{flags}"
	case "arm64":
		tmpl = "svc #0"
		retReg = "={x0}"
		inRegs = []string{"{x8}", "{x0}", "{x1}", "{x2}", "{x3}", "{x4}", "{x5}"}
		clobbers = "~{memory}"
	case "386":
		if nArgs > 6 {
			return fmt.Errorf("lower llgo.syscall: linux/386 inline syscall supports at most 5 data args, got %d", nArgs-1)
		}
		tmpl = "int $$0x80"
		retReg = "={eax}"
		inRegs = []string{"{eax}", "{ebx}", "{ecx}", "{edx}", "{esi}", "{edi}"}
		clobbers = "~{memory},~{dirflag},~{fpsr},~{flags}"
	case "arm":
		tmpl = "svc #0"
		retReg = "={r0}"
		inRegs = []string{"{r7}", "{r0}", "{r1}", "{r2}", "{r3}", "{r4}", "{r5}"}
		clobbers = "~{memory}"
	default:
		return fmt.Errorf("lower llgo.syscall: unsupported GOARCH %q", goarch)
	}

	resTypes := fl.dataResultTypes(v)
	if len(resTypes) > 1 {
		return fmt.Errorf("lower llgo.syscall: expected 0 or 1 result, got %d", len(resTypes))
	}

	args := make([]ssa.ValueID, nArgs)
	for i := range nArgs {
		args[i] = fl.coerceToWord(v.Arg(i), fl.getVal(v.ArgID(i)))
	}

	// Always capture the kernel return register as an output (discarded when
	// the Go declaration has no return value) so LLVM never assumes the input
	// register (rax/x0/eax/r0) survived the trap unchanged.
	physRet := fl.tl.wordT
	if len(resTypes) == 1 {
		var err error
		physRet, err = fl.tl.lowerSSAType(resTypes[0].ID())
		if err != nil {
			return err
		}
	}
	constraints := make([]string, 0, nArgs+2)
	constraints = append(constraints, retReg)
	constraints = append(constraints, inRegs[:nArgs]...)
	constraints = append(constraints, clobbers)

	auxSym := tmpl + "\x00" + strings.Join(constraints, ",")
	// AuxInt bit 0 marks inline asm with sideeffect.
	asmID := fl.lirFn.AddValue(fl.curBlk, lir.OpInlineAsm, physRet, 1, auxSym, args...)
	fl.lirFn.Value(asmID).AddFlags(lir.FlagNoUnwind)
	if len(resTypes) == 1 {
		fl.bindSingleOrTuple(v, asmID)
	}
	return nil
}
