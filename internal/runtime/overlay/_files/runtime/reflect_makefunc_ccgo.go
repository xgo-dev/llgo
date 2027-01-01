//go:build llgo && !freestanding && !wasm && !(embedded && sched_none)

package runtime

import (
	"internal/abi"
	"unsafe"
)

// LLVM CCGo ABI planner, argument reader, and result writer for
// reflect.makeFuncStub and reflect.methodValueCall across arm64, amd64
// (SysV and Win64), 386, and arm.

type rtCCGoRetPlan struct {
	explicitSRet bool
	hiddenSRet   bool
	usesSRet     bool
}

//go:nosplit
func rtCCGoCountLeaves(t *rtABIType) (ints, floats int) {
	if t == nil || t.size == 0 {
		return 0, 0
	}
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Bool, abi.Int, abi.Uint, abi.Int8, abi.Uint8,
		abi.Int16, abi.Uint16, abi.Int32, abi.Uint32, abi.Uintptr:
		return 1, 0
	case abi.Int64, abi.Uint64:
		if rtMakeFuncPtrSize == 4 {
			return 2, 0
		}
		return 1, 0
	case abi.Float32, abi.Float64:
		return 0, 1
	case abi.Complex64, abi.Complex128:
		return 0, 2
	case abi.String, abi.Interface:
		return 2, 0
	case abi.Slice:
		return 3, 0
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 0 || at.elem == nil {
			return 0, 0
		}
		ei, ef := rtCCGoCountLeaves(at.elem)
		return int(at.len) * ei, int(at.len) * ef
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		hdr := (*rtSliceHeader)(unsafe.Pointer(&st.fields))
		packed, tailPad := rtStructCCGoPadding(t)
		if packed {
			var curOff uintptr
			for i := 0; i < hdr.len; i++ {
				f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
				if f.offset > curOff {
					ints += int(f.offset - curOff)
					curOff = f.offset
				}
				fi, ff := rtCCGoCountLeaves(f.typ)
				ints += fi
				floats += ff
				if f.typ != nil {
					curOff = f.offset + f.typ.size
				}
			}
			if t.size > curOff {
				ints += int(t.size - curOff)
			}
		} else {
			for i := 0; i < hdr.len; i++ {
				f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
				fi, ff := rtCCGoCountLeaves(f.typ)
				ints += fi
				floats += ff
			}
			ints += int(tailPad)
		}
		return ints, floats
	default:
		return 1, 0
	}
}

//go:nosplit
func rtPlanCCGoReturn(ftyp *rtABIFuncType) rtCCGoRetPlan {
	var plan rtCCGoRetPlan
	numOut := rtFuncTypeNumOut(ftyp)
	if numOut == 0 {
		return plan
	}
	base := rtFuncTypeParamBase(ftyp)
	numIn := rtFuncTypeNumIn(ftyp)

	var tupleOff uintptr
	var maxAlign uintptr = 1
	var totalInts, totalFloats int
	for i := 0; i < numOut; i++ {
		t := rtFuncTypeParamAt(base, numIn+i)
		if t == nil {
			continue
		}
		if rtIsLargeCCGoAggregate(t) {
			plan.explicitSRet = true
		}
		al := uintptr(t.align)
		if al < 1 {
			al = 1
		}
		if al > maxAlign {
			maxAlign = al
		}
		tupleOff = rtAlignUpPtr(tupleOff, al) + t.size
		li, lf := rtCCGoCountLeaves(t)
		totalInts += li
		totalFloats += lf
	}
	if !plan.explicitSRet && numOut >= 2 && rtAlignUpPtr(tupleOff, maxAlign) > rtCCGoMaxScalarAggregateBytes {
		plan.explicitSRet = true
	}
	if !plan.explicitSRet {
		switch GOARCH {
		case "arm64":
			plan.hiddenSRet = totalInts > 8 || totalFloats > 8
		case "amd64":
			plan.hiddenSRet = totalInts > 3 || totalFloats > 2
		case "386":
			plan.hiddenSRet = totalInts > 3 || totalFloats > 2
		case "arm":
			plan.hiddenSRet = totalInts > 4 || totalFloats > 0
		}
	}
	plan.usesSRet = plan.explicitSRet || plan.hiddenSRet
	return plan
}

type rtCCGoArgReader struct {
	raw      *rtMakeFuncRawArgs
	intIdx   int
	floatIdx int
	winSlot  int
	stackOff uintptr
}

//go:nosplit
func (r *rtCCGoArgReader) init(raw *rtMakeFuncRawArgs, usesSRet bool) unsafe.Pointer {
	r.raw = raw
	r.intIdx = 0
	r.floatIdx = 0
	r.winSlot = 0
	r.stackOff = 0
	if !usesSRet {
		return nil
	}
	switch {
	case GOARCH == "arm64":
		return raw.sretPtr
	case GOARCH == "amd64" && GOOS == "windows":
		r.winSlot = 1
		return unsafe.Pointer(raw.ints[0])
	case GOARCH == "amd64":
		r.intIdx = 1
		return unsafe.Pointer(raw.ints[0])
	case GOARCH == "386":
		r.stackOff = 4
		if raw.stackPtr != nil {
			return *(*unsafe.Pointer)(raw.stackPtr)
		}
		return nil
	case GOARCH == "arm":
		r.intIdx = 1
		return unsafe.Pointer(raw.ints[0])
	default:
		return raw.sretPtr
	}
}

//go:nosplit
func rtRawIntAt(arr *[8]uintptr, idx int) *uintptr {
	return (*uintptr)(unsafe.Add(unsafe.Pointer(arr), uintptr(idx)*rtMakeFuncPtrSize))
}

//go:nosplit
func rtRawFloatAt(arr *[8]uint64, idx int) *uint64 {
	return (*uint64)(unsafe.Add(unsafe.Pointer(arr), uintptr(idx)*8))
}

//go:nosplit
func (r *rtCCGoArgReader) readIntLeaf(dst unsafe.Pointer, sz uintptr) {
	switch {
	case GOARCH == "arm64":
		if r.intIdx < 8 {
			v := *rtRawIntAt(&r.raw.ints, r.intIdx)
			r.intIdx++
			rtStoreLittleInt(dst, sz, uint64(v))
			return
		}
		if GOOS == "darwin" || GOOS == "ios" {
			r.stackOff = rtAlignUpPtr(r.stackOff, sz)
			if r.raw.stackPtr != nil {
				memmove(dst, unsafe.Add(r.raw.stackPtr, r.stackOff), sz)
			}
			r.stackOff += sz
		} else {
			r.stackOff = rtAlignUpPtr(r.stackOff, 8)
			if r.raw.stackPtr != nil {
				memmove(dst, unsafe.Add(r.raw.stackPtr, r.stackOff), sz)
			}
			r.stackOff += 8
		}
	case GOARCH == "amd64" && GOOS == "windows":
		if r.winSlot < 4 {
			v := *rtRawIntAt(&r.raw.ints, r.winSlot)
			r.winSlot++
			rtStoreLittleInt(dst, sz, uint64(v))
			return
		}
		off := uintptr(r.winSlot-4) * 8
		r.winSlot++
		if r.raw.stackPtr != nil {
			memmove(dst, unsafe.Add(r.raw.stackPtr, off), sz)
		}
	case GOARCH == "amd64":
		if r.intIdx < 6 {
			v := *rtRawIntAt(&r.raw.ints, r.intIdx)
			r.intIdx++
			rtStoreLittleInt(dst, sz, uint64(v))
			return
		}
		r.stackOff = rtAlignUpPtr(r.stackOff, 8)
		if r.raw.stackPtr != nil {
			memmove(dst, unsafe.Add(r.raw.stackPtr, r.stackOff), sz)
		}
		r.stackOff += 8
	case GOARCH == "386":
		r.stackOff = rtAlignUpPtr(r.stackOff, 4)
		if r.raw.stackPtr != nil {
			memmove(dst, unsafe.Add(r.raw.stackPtr, r.stackOff), sz)
		}
		if sz > 4 {
			r.stackOff += rtAlignUpPtr(sz, 4)
		} else {
			r.stackOff += 4
		}
	case GOARCH == "arm":
		if sz == 8 {
			if (r.intIdx & 1) != 0 {
				r.intIdx++
			}
			if r.intIdx+1 < 4 {
				lo := uint32(*rtRawIntAt(&r.raw.ints, r.intIdx))
				hi := uint32(*rtRawIntAt(&r.raw.ints, r.intIdx+1))
				r.intIdx += 2
				*(*uint32)(dst) = lo
				*(*uint32)(unsafe.Add(dst, 4)) = hi
				return
			}
			r.intIdx = 4
			r.stackOff = rtAlignUpPtr(r.stackOff, 8)
			if r.raw.stackPtr != nil {
				memmove(dst, unsafe.Add(r.raw.stackPtr, r.stackOff), 8)
			}
			r.stackOff += 8
			return
		}
		if r.intIdx < 4 {
			v := *rtRawIntAt(&r.raw.ints, r.intIdx)
			r.intIdx++
			rtStoreLittleInt(dst, sz, uint64(v))
			return
		}
		r.stackOff = rtAlignUpPtr(r.stackOff, 4)
		if r.raw.stackPtr != nil {
			memmove(dst, unsafe.Add(r.raw.stackPtr, r.stackOff), sz)
		}
		r.stackOff += 4
	}
}

//go:nosplit
func (r *rtCCGoArgReader) readFloatLeaf(dst unsafe.Pointer, sz uintptr) {
	switch {
	case GOARCH == "arm64":
		if r.floatIdx < 8 {
			bits := *rtRawFloatAt(&r.raw.floats, r.floatIdx)
			r.floatIdx++
			rtStoreFloatBits(dst, sz, bits)
			return
		}
		if GOOS == "darwin" || GOOS == "ios" {
			r.stackOff = rtAlignUpPtr(r.stackOff, sz)
			if r.raw.stackPtr != nil {
				memmove(dst, unsafe.Add(r.raw.stackPtr, r.stackOff), sz)
			}
			r.stackOff += sz
		} else {
			r.stackOff = rtAlignUpPtr(r.stackOff, 8)
			if r.raw.stackPtr != nil {
				memmove(dst, unsafe.Add(r.raw.stackPtr, r.stackOff), sz)
			}
			r.stackOff += 8
		}
	case GOARCH == "amd64" && GOOS == "windows":
		if r.winSlot < 4 {
			bits := *rtRawFloatAt(&r.raw.floats, r.winSlot)
			r.winSlot++
			rtStoreFloatBits(dst, sz, bits)
			return
		}
		off := uintptr(r.winSlot-4) * 8
		r.winSlot++
		if r.raw.stackPtr != nil {
			memmove(dst, unsafe.Add(r.raw.stackPtr, off), sz)
		}
	case GOARCH == "amd64":
		if r.floatIdx < 8 {
			bits := *rtRawFloatAt(&r.raw.floats, r.floatIdx)
			r.floatIdx++
			rtStoreFloatBits(dst, sz, bits)
			return
		}
		r.stackOff = rtAlignUpPtr(r.stackOff, 8)
		if r.raw.stackPtr != nil {
			memmove(dst, unsafe.Add(r.raw.stackPtr, r.stackOff), sz)
		}
		r.stackOff += 8
	default:
		r.readIntLeaf(dst, sz)
	}
}

//go:nosplit
func (r *rtCCGoArgReader) readByVal(dst unsafe.Pointer, sz uintptr) {
	if sz == 0 {
		return
	}
	if GOARCH == "amd64" && GOOS == "windows" {
		var ptr unsafe.Pointer
		r.readIntLeaf(unsafe.Pointer(&ptr), rtMakeFuncPtrSize)
		if ptr != nil {
			memmove(dst, ptr, sz)
		}
		return
	}
	align := uintptr(8)
	if rtMakeFuncPtrSize == 4 {
		align = 4
	}
	r.stackOff = rtAlignUpPtr(r.stackOff, align)
	if r.raw.stackPtr != nil {
		memmove(dst, unsafe.Add(r.raw.stackPtr, r.stackOff), sz)
	}
	r.stackOff += rtAlignUpPtr(sz, align)
}

//go:nosplit
func (r *rtCCGoArgReader) readValue(t *rtABIType, dst unsafe.Pointer, topLevel bool) {
	if t == nil || t.size == 0 {
		return
	}
	if topLevel && rtIsLargeCCGoAggregate(t) {
		r.readByVal(dst, t.size)
		return
	}
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Bool, abi.Int, abi.Uint, abi.Int8, abi.Uint8,
		abi.Int16, abi.Uint16, abi.Int32, abi.Uint32, abi.Int64, abi.Uint64, abi.Uintptr:
		r.readIntLeaf(dst, t.size)
	case abi.Float32, abi.Float64:
		r.readFloatLeaf(dst, t.size)
	case abi.Complex64:
		r.readFloatLeaf(dst, 4)
		r.readFloatLeaf(unsafe.Add(dst, 4), 4)
	case abi.Complex128:
		r.readFloatLeaf(dst, 8)
		r.readFloatLeaf(unsafe.Add(dst, 8), 8)
	case abi.String, abi.Interface:
		r.readIntLeaf(dst, rtMakeFuncPtrSize)
		r.readIntLeaf(unsafe.Add(dst, rtMakeFuncPtrSize), rtMakeFuncPtrSize)
	case abi.Slice:
		r.readIntLeaf(dst, rtMakeFuncPtrSize)
		r.readIntLeaf(unsafe.Add(dst, rtMakeFuncPtrSize), rtMakeFuncPtrSize)
		r.readIntLeaf(unsafe.Add(dst, 2*rtMakeFuncPtrSize), rtMakeFuncPtrSize)
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.elem == nil || at.len == 0 {
			return
		}
		elemSz := at.elem.size
		for i := uintptr(0); i < at.len; i++ {
			r.readValue(at.elem, unsafe.Add(dst, i*elemSz), false)
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		hdr := (*rtSliceHeader)(unsafe.Pointer(&st.fields))
		packed, tailPad := rtStructCCGoPadding(t)
		var dummy uint8
		if packed {
			var curOff uintptr
			for i := 0; i < hdr.len; i++ {
				f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
				for ; curOff < f.offset; curOff++ {
					r.readIntLeaf(unsafe.Pointer(&dummy), 1)
				}
				r.readValue(f.typ, unsafe.Add(dst, f.offset), false)
				if f.typ != nil {
					curOff = f.offset + f.typ.size
				}
			}
			for ; curOff < t.size; curOff++ {
				r.readIntLeaf(unsafe.Pointer(&dummy), 1)
			}
		} else {
			for i := 0; i < hdr.len; i++ {
				f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
				r.readValue(f.typ, unsafe.Add(dst, f.offset), false)
			}
			for i := uintptr(0); i < tailPad; i++ {
				r.readIntLeaf(unsafe.Pointer(&dummy), 1)
			}
		}
	}
}

//go:nosplit
func rtUnpackCCGoArgsToGoABI(ftyp *rtABIFuncType, reader *rtCCGoArgReader, regs *abi.RegArgs, frame unsafe.Pointer) {
	base := rtFuncTypeParamBase(ftyp)
	numIn := rtFuncTypeNumIn(ftyp)
	var in rtGoABICursor
	for i := 0; i < numIn; i++ {
		t := rtFuncTypeParamAt(base, i)
		onStack, stkOff, startIReg, startFReg := in.addArg(t)
		if t == nil || t.size == 0 {
			continue
		}
		if onStack {
			reader.readValue(t, unsafe.Add(frame, stkOff), true)
		} else {
			var tmp [512]byte
			reader.readValue(t, unsafe.Pointer(&tmp[0]), true)
			ir, fr := startIReg, startFReg
			rtGoABICopyToRegs(t, unsafe.Pointer(&tmp[0]), regs, &ir, &fr)
		}
	}
}

//go:nosplit
func rtPackGoABIResultsToTupleBuf(ftyp *rtABIFuncType, retOffset uintptr, regs *abi.RegArgs, frame, dstBuf unsafe.Pointer, withWB bool) {
	if dstBuf == nil {
		return
	}
	base := rtFuncTypeParamBase(ftyp)
	numIn := rtFuncTypeNumIn(ftyp)
	numOut := rtFuncTypeNumOut(ftyp)

	var out rtGoABICursor
	out.stackBytes = retOffset
	explicitSRet := rtFuncUsesExplicitSRet(ftyp)
	var tupleOff uintptr
	for i := 0; i < numOut; i++ {
		t := rtFuncTypeParamAt(base, numIn+i)
		onStack, stkOff, startIReg, startFReg := out.addArg(t)
		if t == nil {
			continue
		}
		var al uintptr
		if explicitSRet {
			al = uintptr(t.align)
		} else {
			al = rtLLVMAlign(t)
		}
		if al < 1 {
			al = 1
		}
		tupleOff = rtAlignUpPtr(tupleOff, al)
		if t.size > 0 {
			dst := unsafe.Add(dstBuf, tupleOff)
			if onStack {
				src := unsafe.Add(frame, stkOff)
				if withWB {
					rtGCWriteBarrierRange(dst, src, t.size)
				} else {
					memmove(dst, src, t.size)
				}
			} else {
				if withWB {
					rtGCWriteBarrierRange(dst, nil, t.size)
				}
				ir, fr := startIReg, startFReg
				rtGoABICopyFromRegs(t, dst, regs, &ir, &fr)
				if withWB {
					rtGCWriteBarrierRange(dst, nil, t.size)
				}
			}
		}
		tupleOff += t.size
	}
}

type rtCCGoRetWriter struct {
	raw      *rtMakeFuncRawRets
	intIdx   int
	floatIdx int
}

//go:nosplit
func (w *rtCCGoRetWriter) writeIntWord(v uintptr) {
	if w.intIdx < 8 {
		*rtRawIntAt(&w.raw.ints, w.intIdx) = v
		w.intIdx++
	}
}

//go:nosplit
func (w *rtCCGoRetWriter) writeFloatBits(bits uint64) {
	if w.floatIdx < 8 {
		*rtRawFloatAt(&w.raw.floats, w.floatIdx) = bits
		w.floatIdx++
	}
}

//go:nosplit
func (w *rtCCGoRetWriter) writeValue(t *rtABIType, src unsafe.Pointer) {
	if t == nil || t.size == 0 {
		return
	}
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.Bool:
		w.writeIntWord(uintptr(*(*uint8)(src) & 1))
	case abi.Int8:
		w.writeIntWord(uintptr(int(*(*int8)(src))))
	case abi.Uint8:
		w.writeIntWord(uintptr(*(*uint8)(src)))
	case abi.Int16:
		w.writeIntWord(uintptr(int(*(*int16)(src))))
	case abi.Uint16:
		w.writeIntWord(uintptr(*(*uint16)(src)))
	case abi.Int32:
		w.writeIntWord(uintptr(int(*(*int32)(src))))
	case abi.Uint32:
		w.writeIntWord(uintptr(*(*uint32)(src)))
	case abi.Int64, abi.Uint64:
		if rtMakeFuncPtrSize == 4 {
			// Both RetCC_X86_32_C and RetCC_ARM_AAPCS_Common assign split i64
			// return halves sequentially (no even-register alignment on ARM
			// returns, unlike CC_ARM_AAPCS parameter passing).
			w.writeIntWord(uintptr(*(*uint32)(src)))
			w.writeIntWord(uintptr(*(*uint32)(unsafe.Add(src, 4))))
		} else {
			w.writeIntWord(uintptr(*(*uint64)(src)))
		}
	case abi.Int, abi.Uint, abi.Uintptr, abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func:
		w.writeIntWord(*(*uintptr)(src))
	case abi.Float32:
		if GOARCH == "386" {
			f64 := float64(*(*float32)(src))
			w.writeFloatBits(*(*uint64)(unsafe.Pointer(&f64)))
		} else {
			w.writeFloatBits(uint64(*(*uint32)(src)))
		}
	case abi.Float64:
		w.writeFloatBits(*(*uint64)(src))
	case abi.Complex64:
		if GOARCH == "386" {
			f0 := float64(*(*float32)(src))
			f1 := float64(*(*float32)(unsafe.Add(src, 4)))
			w.writeFloatBits(*(*uint64)(unsafe.Pointer(&f0)))
			w.writeFloatBits(*(*uint64)(unsafe.Pointer(&f1)))
		} else {
			w.writeFloatBits(uint64(*(*uint32)(src)))
			w.writeFloatBits(uint64(*(*uint32)(unsafe.Add(src, 4))))
		}
	case abi.Complex128:
		w.writeFloatBits(*(*uint64)(src))
		w.writeFloatBits(*(*uint64)(unsafe.Add(src, 8)))
	case abi.String, abi.Interface:
		w.writeIntWord(*(*uintptr)(src))
		w.writeIntWord(*(*uintptr)(unsafe.Add(src, rtMakeFuncPtrSize)))
	case abi.Slice:
		w.writeIntWord(*(*uintptr)(src))
		w.writeIntWord(*(*uintptr)(unsafe.Add(src, rtMakeFuncPtrSize)))
		w.writeIntWord(*(*uintptr)(unsafe.Add(src, 2*rtMakeFuncPtrSize)))
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.elem == nil || at.len == 0 {
			return
		}
		elemSz := at.elem.size
		for i := uintptr(0); i < at.len; i++ {
			w.writeValue(at.elem, unsafe.Add(src, i*elemSz))
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		hdr := (*rtSliceHeader)(unsafe.Pointer(&st.fields))
		packed, tailPad := rtStructCCGoPadding(t)
		if packed {
			var curOff uintptr
			for i := 0; i < hdr.len; i++ {
				f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
				for ; curOff < f.offset; curOff++ {
					w.writeIntWord(0)
				}
				w.writeValue(f.typ, unsafe.Add(src, f.offset))
				if f.typ != nil {
					curOff = f.offset + f.typ.size
				}
			}
			for ; curOff < t.size; curOff++ {
				w.writeIntWord(0)
			}
		} else {
			for i := 0; i < hdr.len; i++ {
				f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
				w.writeValue(f.typ, unsafe.Add(src, f.offset))
			}
			for i := uintptr(0); i < tailPad; i++ {
				w.writeIntWord(0)
			}
		}
	}
}

//go:nosplit
func rtPackGoABIResultsToCCGo(ftyp *rtABIFuncType, retOffset uintptr, regs *abi.RegArgs, frame unsafe.Pointer, rawRets *rtMakeFuncRawRets, sretPtr unsafe.Pointer, usesSRet bool) {
	if usesSRet {
		if sretPtr != nil {
			rtPackGoABIResultsToTupleBuf(ftyp, retOffset, regs, frame, sretPtr, true)
			if GOARCH != "arm64" {
				rawRets.ints[0] = uintptr(sretPtr)
			}
		}
		return
	}
	base := rtFuncTypeParamBase(ftyp)
	numIn := rtFuncTypeNumIn(ftyp)
	numOut := rtFuncTypeNumOut(ftyp)

	var out rtGoABICursor
	out.stackBytes = retOffset
	w := rtCCGoRetWriter{raw: rawRets}
	for i := 0; i < numOut; i++ {
		t := rtFuncTypeParamAt(base, numIn+i)
		onStack, stkOff, startIReg, startFReg := out.addArg(t)
		if t == nil || t.size == 0 {
			continue
		}
		if onStack {
			w.writeValue(t, unsafe.Add(frame, stkOff))
		} else {
			var tmp [512]byte
			ir, fr := startIReg, startFReg
			rtGoABICopyFromRegs(t, unsafe.Pointer(&tmp[0]), regs, &ir, &fr)
			w.writeValue(t, unsafe.Pointer(&tmp[0]))
		}
	}
	if GOARCH == "386" && w.floatIdx > 0 {
		*rtRawIntAt(&rawRets.ints, 7) = uintptr(w.floatIdx)
	}
}

//go:nosplit
func rtStoreLittleInt(dst unsafe.Pointer, sz uintptr, v uint64) {
	switch sz {
	case 1:
		*(*uint8)(dst) = uint8(v)
	case 2:
		*(*uint16)(dst) = uint16(v)
	case 4:
		*(*uint32)(dst) = uint32(v)
	case 8:
		*(*uint64)(dst) = v
	}
}

//go:nosplit
func rtStoreFloatBits(dst unsafe.Pointer, sz uintptr, bits uint64) {
	switch sz {
	case 4:
		*(*uint32)(dst) = uint32(bits)
	case 8:
		*(*uint64)(dst) = bits
	}
}
