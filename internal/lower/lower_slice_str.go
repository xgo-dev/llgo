package lower

import (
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
		rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), elemT))
		ptrVal = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.makeslice", rttiPtr, lenVal, capVal)
		fl.markSafepoint(ptrVal, nil)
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
	oldLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", slVal)
	oldCap := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 2, "", slVal)
	outCapPtr := fl.preWordSlot[v.ID()]
	elemSzVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, elemSz, "")

	isEllipsis := v.NumArgs() == 2 && (v.Arg(1).Type().Identical(slT) || (v.Arg(1).Type().Kind() == goir.TypeString && elemT.Kind() == goir.TypeUint8))
	if isEllipsis {
		other := fl.getVal(v.ArgID(1))
		otherPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", other)
		otherLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", other)
		newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.growslice", oldPtr, oldLen, oldCap, otherLen, elemSzVal, outCapPtr)
		fl.markSafepoint(newPtr, nil)
		newCap := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordSize, "", outCapPtr)
		if elemSz > 0 {
			dstPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, elemSz, "", newPtr, oldLen)
			byteLen := fl.lirFn.AddValue(fl.curBlk, lir.OpIMul, fl.tl.wordT, 0, "", otherLen, elemSzVal)
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, elemAlign, "", dstPtr, otherPtr, byteLen)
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
	newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.growslice", oldPtr, oldLen, oldCap, addLenVal, elemSzVal, outCapPtr)
	fl.markSafepoint(newPtr, nil)
	newCap := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordSize, "", outCapPtr)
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
		ev := fl.getVal(v.ArgID(i))
		if isLargeAggregate(elemT) {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, elemAlign, "", ep, ev, elemSzVal)
		} else {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, elemAlign, "", ep, ev)
		}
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
	if dt := v.Arg(0).Type(); dt.Kind() == goir.TypeSlice {
		elemSz = max(dt.Elem().Size(), 0)
	}
	elemSzVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, elemSz, "")
	callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.wordT, 0, "runtime.slicecopy", dstPtr, dstLen, srcPtr, srcLen, elemSzVal)
	fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
	fl.bindSingleOrTuple(v, callID)
	return nil
}

func (fl *funcLowerer) lowerStringConcat(v goir.Value) error {
	a := fl.getVal(v.ArgID(0))
	b := fl.getVal(v.ArgID(1))
	aPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", a)
	aLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", a)
	bPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", b)
	bLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", b)
	newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.concatstrings", aPtr, aLen, bPtr, bLen)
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
		rVal := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.i32T, 0, "runtime.decoderune", p, l, posVal, outNextPtr)
		fl.lirFn.Value(rVal).AddFlags(lir.FlagNoUnwind)
		nextPos := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordSize, "", outNextPtr)
		fl.tupleResults[v.ID()] = []ssa.ValueID{rVal, nextPos}
		return nil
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
