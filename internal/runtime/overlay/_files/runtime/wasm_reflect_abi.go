//go:build llgo && wasm

package runtime

import "unsafe"

// Exact Wasm32/Wasm64 ABI flattening, packing, unpacking, and hidden/explicit
// sret marshaling matching internal/lower/typelayout/typelayout.go and
// internal/lower/wasm_makefunc.go bit-for-bit.

const (
	wasmKindBool    uint8 = 1
	wasmKindInt     uint8 = 2
	wasmKindInt8    uint8 = 3
	wasmKindInt16   uint8 = 4
	wasmKindInt32   uint8 = 5
	wasmKindInt64   uint8 = 6
	wasmKindUint    uint8 = 7
	wasmKindUint8   uint8 = 8
	wasmKindUint16  uint8 = 9
	wasmKindUint32  uint8 = 10
	wasmKindUint64  uint8 = 11
	wasmKindUintptr uint8 = 12

	rtWasmAddr32    = GOARCH == "wasm"
	rtWasmMaxScalar = 64
)

//go:nosplit
func rtWasmPtrChar() byte {
	if rtWasmAddr32 {
		return 'i'
	}
	return 'j'
}

//go:nosplit
func rtWasmAlignUp(v, align uintptr) uintptr {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

//go:nosplit
func rtWasmIsLargeAgg(t *rtABIType) bool {
	if t == nil {
		return false
	}
	k := t.kind & abiKindMask
	return (k == abiKindArray || k == abiKindStruct) && t.size > rtWasmMaxScalar
}

//go:nosplit
func rtWasmFuncParamBase(ft *rtABIFuncType) unsafe.Pointer {
	off := unsafe.Sizeof(rtABIFuncType{})
	if (ft.tflag & abiTFlagUncommon) != 0 {
		off += unsafe.Sizeof(rtABIUncommonType{})
	}
	return unsafe.Add(unsafe.Pointer(ft), off)
}

//go:nosplit
func rtWasmFuncParamAt(base unsafe.Pointer, idx int) *rtABIType {
	return *(**rtABIType)(unsafe.Add(base, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
}

//go:nosplit
func rtWasmFuncCounts(ft *rtABIFuncType) (nIn, nOut int) {
	if ft == nil {
		return 0, 0
	}
	return int(ft.inCount), int(ft.outCount & ((1 << 15) - 1))
}

// rtWasmLLVMMetrics returns the exact (size, llvmNaturalAlign) produced by
// typelayout.Mapper.LowerSSAType (topLevel=true) or LowerMemType (topLevel=false).
func rtWasmLLVMMetrics(t *rtABIType, topLevel bool) (size, natAlign uintptr) {
	if t == nil || t.size == 0 {
		return 0, 1
	}
	switch t.kind & abiKindMask {
	case wasmKindBool, wasmKindInt8, wasmKindUint8:
		return 1, 1
	case wasmKindInt16, wasmKindUint16:
		return 2, 2
	case wasmKindInt32, wasmKindUint32, abiKindFloat32:
		return 4, 4
	case wasmKindInt, wasmKindInt64, wasmKindUint, wasmKindUint64, wasmKindUintptr, abiKindFloat64:
		return 8, 8
	case abiKindComplex64:
		return 8, 4
	case abiKindComplex128:
		return 16, 8
	case abiKindPointer, abiKindFunc, abiKindMap, abiKindChan, abiKindUnsafePtr:
		if rtWasmAddr32 {
			if topLevel {
				return 4, 4
			}
			// GoPtrMemT = { ptr, i32 } -> size 8, LLVM natural align 4.
			return 8, 4
		}
		return 8, 8
	case abiKindString:
		return 16, 8
	case abiKindSlice:
		return 24, 8
	case abiKindInterface:
		if rtWasmAddr32 {
			// IfaceHdrT = { ptr, i32, ptr, i32 } -> size 16, LLVM natural align 4.
			return 16, 4
		}
		return 16, 8
	case abiKindArray:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 0 || at.elem == nil {
			return 0, 1
		}
		es, ea := rtWasmLLVMMetrics(at.elem, false)
		return es * at.len, ea
	case abiKindStruct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		if len(st.fields) == 0 {
			return t.size, 1
		}
		packed, _, maxFA := rtWasmStructLayoutKind(t, st)
		if packed {
			return t.size, 1
		}
		return t.size, maxFA
	default:
		al := uintptr(t.align)
		if al == 0 {
			al = 1
		}
		return t.size, al
	}
}

// rtWasmStructLayoutKind mirrors typelayout.Mapper.LowerMemType's unpacked vs
// packed struct layout decision verbatim.
func rtWasmStructLayoutKind(t *rtABIType, st *rtABIStructType) (packed bool, trailPad uintptr, maxFA uintptr) {
	maxFA = 1
	var natOff uintptr
	naturalOK := true
	for i := range st.fields {
		f := &st.fields[i]
		fsz, fa := rtWasmLLVMMetrics(f.typ, false)
		if fa > maxFA {
			maxFA = fa
		}
		aligned := rtWasmAlignUp(natOff, fa)
		if aligned != f.offset {
			naturalOK = false
		}
		natOff = aligned + fsz
	}
	align := uintptr(t.align)
	if align == 0 {
		align = 1
	}
	if naturalOK && align >= maxFA && t.size%align == 0 {
		natSize := rtWasmAlignUp(natOff, maxFA)
		if natSize == t.size {
			return false, 0, maxFA
		}
		if natSize < t.size {
			return false, t.size - natOff, maxFA
		}
	}
	return true, 0, 1
}

// rtWasmFlattenType appends the normalized Wasm leaf types ('i','j','f','d')
// for Go type t to dst.
func rtWasmFlattenType(t *rtABIType, topLevel bool, dst []byte) []byte {
	if t == nil || t.size == 0 {
		return dst
	}
	switch t.kind & abiKindMask {
	case wasmKindBool, wasmKindInt8, wasmKindUint8,
		wasmKindInt16, wasmKindUint16,
		wasmKindInt32, wasmKindUint32:
		return append(dst, 'i')
	case wasmKindInt, wasmKindInt64, wasmKindUint, wasmKindUint64, wasmKindUintptr:
		return append(dst, 'j')
	case abiKindFloat32:
		return append(dst, 'f')
	case abiKindFloat64:
		return append(dst, 'd')
	case abiKindComplex64:
		return append(dst, 'f', 'f')
	case abiKindComplex128:
		return append(dst, 'd', 'd')
	case abiKindPointer, abiKindFunc, abiKindMap, abiKindChan, abiKindUnsafePtr:
		if rtWasmAddr32 {
			if topLevel {
				return append(dst, 'i')
			}
			return append(dst, 'i', 'i')
		}
		return append(dst, 'j')
	case abiKindString:
		return append(dst, rtWasmPtrChar(), 'j')
	case abiKindSlice:
		return append(dst, rtWasmPtrChar(), 'j', 'j')
	case abiKindInterface:
		if rtWasmAddr32 {
			return append(dst, 'i', 'i', 'i', 'i')
		}
		return append(dst, 'j', 'j')
	case abiKindArray:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		for i := uintptr(0); i < at.len; i++ {
			dst = rtWasmFlattenType(at.elem, false, dst)
		}
		return dst
	case abiKindStruct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		if len(st.fields) == 0 {
			for i := uintptr(0); i < t.size; i++ {
				dst = append(dst, 'i')
			}
			return dst
		}
		packed, trailPad, _ := rtWasmStructLayoutKind(t, st)
		if !packed {
			for i := range st.fields {
				dst = rtWasmFlattenType(st.fields[i].typ, false, dst)
			}
			for i := uintptr(0); i < trailPad; i++ {
				dst = append(dst, 'i')
			}
			return dst
		}
		var curOff uintptr
		for i := range st.fields {
			f := &st.fields[i]
			if f.offset > curOff {
				for p := curOff; p < f.offset; p++ {
					dst = append(dst, 'i')
				}
				curOff = f.offset
			}
			dst = rtWasmFlattenType(f.typ, false, dst)
			fsz, _ := rtWasmLLVMMetrics(f.typ, false)
			curOff += fsz
		}
		for p := curOff; p < t.size; p++ {
			dst = append(dst, 'i')
		}
		return dst
	default:
		return dst
	}
}

// rtWasmPlanFuncABI computes the normalized Wasm signature key plus whether
// results use explicit LLGo ParamSRet or LLVM Wasm hidden multi-leaf sret.
func rtWasmPlanFuncABI(ft *rtABIFuncType, prependRecvPtr bool, sigBuf []byte) (sig []byte, explicitSRet, hiddenSRet bool, retChar byte) {
	return rtWasmPlanFuncABIWithRecv(ft, prependRecvPtr, false, sigBuf)
}

// rtWasmPlanFuncABIWithRecv computes the normalized Wasm signature key for ft.
// When directIfaceRecvPtr is true, parameter 0 (a direct-interface aggregate
// receiver such as struct{ p *T } or [1]*T) is lowered as the single-word
// interface data pointer passed by OpIfaceCall rather than flattened as an
// in-memory GoPtrMemT aggregate.
func rtWasmPlanFuncABIWithRecv(ft *rtABIFuncType, prependRecvPtr, directIfaceRecvPtr bool, sigBuf []byte) (sig []byte, explicitSRet, hiddenSRet bool, retChar byte) {
	nIn, nOut := rtWasmFuncCounts(ft)
	base := rtWasmFuncParamBase(ft)

	var retTupleOff uintptr
	var retTupleMaxAlign uintptr = 1
	for i := 0; i < nOut; i++ {
		rt := rtWasmFuncParamAt(base, nIn+i)
		if rtWasmIsLargeAgg(rt) {
			explicitSRet = true
			break
		}
		sz, al := rtWasmLLVMMetrics(rt, true)
		if rt != nil && uintptr(rt.align) > al {
			// Match typelayout.PlanResultLayout which uses pt.Align() (Go align for headers).
			al = uintptr(rt.align)
		}
		if rt != nil && rtWasmAddr32 {
			k := rt.kind & abiKindMask
			if k == abiKindPointer || k == abiKindFunc || k == abiKindMap || k == abiKindChan || k == abiKindUnsafePtr {
				al = 4
			}
		}
		if al < 1 {
			al = 1
		}
		if al > retTupleMaxAlign {
			retTupleMaxAlign = al
		}
		retTupleOff = rtWasmAlignUp(retTupleOff, al) + sz
	}
	if !explicitSRet && nOut >= 2 && rtWasmAlignUp(retTupleOff, retTupleMaxAlign) > rtWasmMaxScalar {
		explicitSRet = true
	}

	var retLeavesBuf [64]byte
	retLeaves := retLeavesBuf[:0]
	if !explicitSRet {
		for i := 0; i < nOut; i++ {
			rt := rtWasmFuncParamAt(base, nIn+i)
			retLeaves = rtWasmFlattenType(rt, true, retLeaves)
		}
	}

	params := sigBuf[:0]
	retChar = 'v'
	if explicitSRet {
		params = append(params, rtWasmPtrChar())
	} else if len(retLeaves) == 1 {
		retChar = retLeaves[0]
	} else if len(retLeaves) >= 2 {
		hiddenSRet = true
		params = append(params, rtWasmPtrChar())
	}

	if prependRecvPtr {
		params = append(params, rtWasmPtrChar())
	}
	for i := 0; i < nIn; i++ {
		if i == 0 && directIfaceRecvPtr {
			params = append(params, rtWasmPtrChar())
			continue
		}
		pt := rtWasmFuncParamAt(base, i)
		if rtWasmIsLargeAgg(pt) {
			params = append(params, rtWasmPtrChar())
			continue
		}
		params = rtWasmFlattenType(pt, true, params)
	}
	params = append(params, '_', retChar)
	return params, explicitSRet, hiddenSRet, retChar
}

// rtWasmUnpackToGo unpacks normalized rawArgs[argIdx...] into Go memory dst.
func rtWasmUnpackToGo(t *rtABIType, topLevel bool, rawArgs *uint64, nRawArgs int, argIdx *int, dst unsafe.Pointer) {
	if t == nil || t.size == 0 {
		return
	}
	nextU64 := func() uint64 {
		idx := *argIdx
		*argIdx = idx + 1
		if rawArgs == nil || idx >= nRawArgs {
			return 0
		}
		return *(*uint64)(unsafe.Add(unsafe.Pointer(rawArgs), uintptr(idx)*8))
	}
	switch t.kind & abiKindMask {
	case wasmKindBool, wasmKindInt8, wasmKindUint8:
		*(*uint8)(dst) = uint8(nextU64())
	case wasmKindInt16, wasmKindUint16:
		*(*uint16)(dst) = uint16(nextU64())
	case wasmKindInt32, wasmKindUint32, abiKindFloat32:
		*(*uint32)(dst) = uint32(nextU64())
	case wasmKindInt, wasmKindInt64, wasmKindUint, wasmKindUint64, wasmKindUintptr, abiKindFloat64:
		*(*uint64)(dst) = nextU64()
	case abiKindComplex64:
		*(*uint32)(dst) = uint32(nextU64())
		*(*uint32)(unsafe.Add(dst, 4)) = uint32(nextU64())
	case abiKindComplex128:
		*(*uint64)(dst) = nextU64()
		*(*uint64)(unsafe.Add(dst, 8)) = nextU64()
	case abiKindPointer, abiKindFunc, abiKindMap, abiKindChan, abiKindUnsafePtr:
		if rtWasmAddr32 {
			lo := uint32(nextU64())
			if !topLevel {
				_ = nextU64() // high pad i32 of GoPtrMemT
			}
			*(*uint64)(dst) = uint64(lo)
		} else {
			*(*uint64)(dst) = nextU64()
		}
	case abiKindString:
		p := nextU64()
		l := nextU64()
		if rtWasmAddr32 {
			*(*uint64)(dst) = uint64(uint32(p))
		} else {
			*(*uint64)(dst) = p
		}
		*(*uint64)(unsafe.Add(dst, 8)) = l
	case abiKindSlice:
		p := nextU64()
		l := nextU64()
		c := nextU64()
		if rtWasmAddr32 {
			*(*uint64)(dst) = uint64(uint32(p))
		} else {
			*(*uint64)(dst) = p
		}
		*(*uint64)(unsafe.Add(dst, 8)) = l
		*(*uint64)(unsafe.Add(dst, 16)) = c
	case abiKindInterface:
		if rtWasmAddr32 {
			tab := uint32(nextU64())
			_ = nextU64()
			data := uint32(nextU64())
			_ = nextU64()
			*(*uint64)(dst) = uint64(tab)
			*(*uint64)(unsafe.Add(dst, 8)) = uint64(data)
		} else {
			*(*uint64)(dst) = nextU64()
			*(*uint64)(unsafe.Add(dst, 8)) = nextU64()
		}
	case abiKindArray:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		for i := uintptr(0); i < at.len; i++ {
			rtWasmUnpackToGo(at.elem, false, rawArgs, nRawArgs, argIdx, unsafe.Add(dst, i*at.elem.size))
		}
	case abiKindStruct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		if len(st.fields) == 0 {
			*argIdx += int(t.size)
			return
		}
		packed, trailPad, _ := rtWasmStructLayoutKind(t, st)
		if !packed {
			for i := range st.fields {
				f := &st.fields[i]
				rtWasmUnpackToGo(f.typ, false, rawArgs, nRawArgs, argIdx, unsafe.Add(dst, f.offset))
			}
			*argIdx += int(trailPad)
			return
		}
		var curOff uintptr
		for i := range st.fields {
			f := &st.fields[i]
			if f.offset > curOff {
				*argIdx += int(f.offset - curOff)
				curOff = f.offset
			}
			rtWasmUnpackToGo(f.typ, false, rawArgs, nRawArgs, argIdx, unsafe.Add(dst, f.offset))
			fsz, _ := rtWasmLLVMMetrics(f.typ, false)
			curOff += fsz
		}
		if t.size > curOff {
			*argIdx += int(t.size - curOff)
		}
	}
}

// rtWasmPackFromGo packs Go memory src into normalized rawArgs[argIdx...].
func rtWasmPackFromGo(t *rtABIType, topLevel bool, src unsafe.Pointer, rawArgs *uint64, maxArgs int, argIdx *int) {
	if t == nil || t.size == 0 {
		return
	}
	pushU64 := func(v uint64) {
		idx := *argIdx
		*argIdx = idx + 1
		if rawArgs != nil && idx < maxArgs {
			*(*uint64)(unsafe.Add(unsafe.Pointer(rawArgs), uintptr(idx)*8)) = v
		}
	}
	switch t.kind & abiKindMask {
	case wasmKindBool, wasmKindInt8, wasmKindUint8:
		pushU64(uint64(*(*uint8)(src)))
	case wasmKindInt16, wasmKindUint16:
		pushU64(uint64(*(*uint16)(src)))
	case wasmKindInt32, wasmKindUint32, abiKindFloat32:
		pushU64(uint64(*(*uint32)(src)))
	case wasmKindInt, wasmKindInt64, wasmKindUint, wasmKindUint64, wasmKindUintptr, abiKindFloat64:
		pushU64(*(*uint64)(src))
	case abiKindComplex64:
		pushU64(uint64(*(*uint32)(src)))
		pushU64(uint64(*(*uint32)(unsafe.Add(src, 4))))
	case abiKindComplex128:
		pushU64(*(*uint64)(src))
		pushU64(*(*uint64)(unsafe.Add(src, 8)))
	case abiKindPointer, abiKindFunc, abiKindMap, abiKindChan, abiKindUnsafePtr:
		if rtWasmAddr32 {
			pushU64(uint64(*(*uint32)(src)))
			if !topLevel {
				pushU64(0)
			}
		} else {
			pushU64(*(*uint64)(src))
		}
	case abiKindString:
		if rtWasmAddr32 {
			pushU64(uint64(*(*uint32)(src)))
		} else {
			pushU64(*(*uint64)(src))
		}
		pushU64(*(*uint64)(unsafe.Add(src, 8)))
	case abiKindSlice:
		if rtWasmAddr32 {
			pushU64(uint64(*(*uint32)(src)))
		} else {
			pushU64(*(*uint64)(src))
		}
		pushU64(*(*uint64)(unsafe.Add(src, 8)))
		pushU64(*(*uint64)(unsafe.Add(src, 16)))
	case abiKindInterface:
		if rtWasmAddr32 {
			pushU64(uint64(*(*uint32)(src)))
			pushU64(0)
			pushU64(uint64(*(*uint32)(unsafe.Add(src, 8))))
			pushU64(0)
		} else {
			pushU64(*(*uint64)(src))
			pushU64(*(*uint64)(unsafe.Add(src, 8)))
		}
	case abiKindArray:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		for i := uintptr(0); i < at.len; i++ {
			rtWasmPackFromGo(at.elem, false, unsafe.Add(src, i*at.elem.size), rawArgs, maxArgs, argIdx)
		}
	case abiKindStruct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		if len(st.fields) == 0 {
			for i := uintptr(0); i < t.size; i++ {
				pushU64(0)
			}
			return
		}
		packed, trailPad, _ := rtWasmStructLayoutKind(t, st)
		if !packed {
			for i := range st.fields {
				f := &st.fields[i]
				rtWasmPackFromGo(f.typ, false, unsafe.Add(src, f.offset), rawArgs, maxArgs, argIdx)
			}
			for i := uintptr(0); i < trailPad; i++ {
				pushU64(0)
			}
			return
		}
		var curOff uintptr
		for i := range st.fields {
			f := &st.fields[i]
			for p := curOff; p < f.offset; p++ {
				pushU64(0)
			}
			curOff = f.offset
			rtWasmPackFromGo(f.typ, false, unsafe.Add(src, f.offset), rawArgs, maxArgs, argIdx)
			fsz, _ := rtWasmLLVMMetrics(f.typ, false)
			curOff += fsz
		}
		for p := curOff; p < t.size; p++ {
			pushU64(0)
		}
	}
}

// rtWasmCopyResultGoToSRet copies Go return values from frame+retOff into
// sretPtr using either explicit LLGo ParamSRet layout (Go offsets) or LLVM
// Wasm hidden multi-leaf sret layout (LLVM natural offsets).
func rtWasmCopyResultGoToSRet(ft *rtABIFuncType, frame unsafe.Pointer, retOff uintptr, explicitSRet bool, sretPtr unsafe.Pointer) {
	nIn, nOut := rtWasmFuncCounts(ft)
	base := rtWasmFuncParamBase(ft)
	goOff := retOff
	var dstOff uintptr
	for i := 0; i < nOut; i++ {
		rt := rtWasmFuncParamAt(base, nIn+i)
		al := uintptr(rt.align)
		if al < 1 {
			al = 1
		}
		goOff = rtWasmAlignUp(goOff, al)
		if rt.size > 0 {
			src := unsafe.Add(frame, goOff)
			if explicitSRet {
				dstOff = rtWasmAlignUp(dstOff, al)
				memmove(unsafe.Add(sretPtr, dstOff), src, rt.size)
				dstOff += rt.size
			} else {
				lsz, lal := rtWasmLLVMMetrics(rt, true)
				dstOff = rtWasmAlignUp(dstOff, lal)
				dst := unsafe.Add(sretPtr, dstOff)
				k := rt.kind & abiKindMask
				if rtWasmAddr32 && (k == abiKindPointer || k == abiKindFunc || k == abiKindMap || k == abiKindChan || k == abiKindUnsafePtr) {
					*(*uint32)(dst) = *(*uint32)(src)
				} else {
					memmove(dst, src, lsz)
				}
				dstOff += lsz
			}
		}
		goOff += rt.size
	}
}

// rtWasmCopyResultSRetToGo copies return values from sretPtr back into Go
// reflectcall frame+retOff.
func rtWasmCopyResultSRetToGo(ft *rtABIFuncType, sretPtr unsafe.Pointer, explicitSRet bool, frame unsafe.Pointer, retOff uintptr) {
	nIn, nOut := rtWasmFuncCounts(ft)
	base := rtWasmFuncParamBase(ft)
	goOff := retOff
	var srcOff uintptr
	for i := 0; i < nOut; i++ {
		rt := rtWasmFuncParamAt(base, nIn+i)
		al := uintptr(rt.align)
		if al < 1 {
			al = 1
		}
		goOff = rtWasmAlignUp(goOff, al)
		if rt.size > 0 {
			dst := unsafe.Add(frame, goOff)
			if explicitSRet {
				srcOff = rtWasmAlignUp(srcOff, al)
				memmove(dst, unsafe.Add(sretPtr, srcOff), rt.size)
				srcOff += rt.size
			} else {
				lsz, lal := rtWasmLLVMMetrics(rt, true)
				srcOff = rtWasmAlignUp(srcOff, lal)
				src := unsafe.Add(sretPtr, srcOff)
				k := rt.kind & abiKindMask
				if rtWasmAddr32 && (k == abiKindPointer || k == abiKindFunc || k == abiKindMap || k == abiKindChan || k == abiKindUnsafePtr) {
					*(*uint64)(dst) = uint64(*(*uint32)(src))
				} else {
					memmove(dst, src, lsz)
				}
				srcOff += lsz
			}
		}
		goOff += rt.size
	}
}
