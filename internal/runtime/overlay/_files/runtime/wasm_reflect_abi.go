//go:build llgo && wasm

package runtime

import "unsafe"

// Exact Wasm32/Wasm64 ABI flattening, packing, unpacking, and hidden/explicit
// sret marshaling matching internal/lower/typelayout/typelayout.go and
// internal/lower/wasm_makefunc.go bit-for-bit.
//
// All helpers in this file are //go:nosplit and zero-allocation so MakeFunc,
// methodValue, dynamic interface dispatch, and reflectcall never trigger STW
// GC while live pointer arguments reside only in raw Wasm uint64 argument
// buffers.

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

// rtWasmSigBuf stores a normalized Wasm signature key in fixed-size storage
// without slice-header escapes or heap growth.
type rtWasmSigBuf struct {
	data [96]byte
	n    int
}

//go:nosplit
func (b *rtWasmSigBuf) reset() { b.n = 0 }

//go:nosplit
func (b *rtWasmSigBuf) appendByte(c byte) {
	if b.n < len(b.data) {
		b.data[b.n] = c
		b.n++
	}
}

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

// rtWasmIsNativePtr reports whether pointer-like type t occupies a bare 4-byte
// physical Wasm32 pointer in memory (e.g. //llgo:cdecl native function pointer)
// rather than an 8-byte GoPtrMemT ({ ptr, i32 }) slot.
//
//go:nosplit
func rtWasmIsNativePtr(t *rtABIType) bool {
	return rtWasmAddr32 && t != nil && t.size == 4
}

// rtWasmLLVMMetrics returns the exact (size, llvmNaturalAlign) produced by
// typelayout.Mapper.LowerSSAType (topLevel=true) or LowerMemType (topLevel=false).
//
//go:nosplit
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
			if topLevel || rtWasmIsNativePtr(t) {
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
//
//go:nosplit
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
// for Go type t into dst without allocating.
//
//go:nosplit
func rtWasmFlattenType(t *rtABIType, topLevel bool, dst *rtWasmSigBuf) {
	if t == nil || t.size == 0 || dst == nil {
		return
	}
	switch t.kind & abiKindMask {
	case wasmKindBool, wasmKindInt8, wasmKindUint8,
		wasmKindInt16, wasmKindUint16,
		wasmKindInt32, wasmKindUint32:
		dst.appendByte('i')
	case wasmKindInt, wasmKindInt64, wasmKindUint, wasmKindUint64, wasmKindUintptr:
		dst.appendByte('j')
	case abiKindFloat32:
		dst.appendByte('f')
	case abiKindFloat64:
		dst.appendByte('d')
	case abiKindComplex64:
		dst.appendByte('f')
		dst.appendByte('f')
	case abiKindComplex128:
		dst.appendByte('d')
		dst.appendByte('d')
	case abiKindPointer, abiKindFunc, abiKindMap, abiKindChan, abiKindUnsafePtr:
		if rtWasmAddr32 {
			dst.appendByte('i')
			if !topLevel && !rtWasmIsNativePtr(t) {
				dst.appendByte('i')
			}
			return
		}
		dst.appendByte('j')
	case abiKindString:
		dst.appendByte(rtWasmPtrChar())
		dst.appendByte('j')
	case abiKindSlice:
		dst.appendByte(rtWasmPtrChar())
		dst.appendByte('j')
		dst.appendByte('j')
	case abiKindInterface:
		if rtWasmAddr32 {
			dst.appendByte('i')
			dst.appendByte('i')
			dst.appendByte('i')
			dst.appendByte('i')
			return
		}
		dst.appendByte('j')
		dst.appendByte('j')
	case abiKindArray:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		for i := uintptr(0); i < at.len; i++ {
			rtWasmFlattenType(at.elem, false, dst)
		}
	case abiKindStruct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		if len(st.fields) == 0 {
			for i := uintptr(0); i < t.size; i++ {
				dst.appendByte('i')
			}
			return
		}
		packed, trailPad, _ := rtWasmStructLayoutKind(t, st)
		if !packed {
			for i := range st.fields {
				rtWasmFlattenType(st.fields[i].typ, false, dst)
			}
			for i := uintptr(0); i < trailPad; i++ {
				dst.appendByte('i')
			}
			return
		}
		var curOff uintptr
		for i := range st.fields {
			f := &st.fields[i]
			if f.offset > curOff {
				for p := curOff; p < f.offset; p++ {
					dst.appendByte('i')
				}
				curOff = f.offset
			}
			rtWasmFlattenType(f.typ, false, dst)
			fsz, _ := rtWasmLLVMMetrics(f.typ, false)
			curOff += fsz
		}
		for p := curOff; p < t.size; p++ {
			dst.appendByte('i')
		}
	}
}

// rtWasmPlanFuncABI computes the normalized Wasm signature key into sigBuf plus
// whether results use explicit LLGo ParamSRet or LLVM Wasm hidden multi-leaf sret.
//
//go:nosplit
func rtWasmPlanFuncABI(ft *rtABIFuncType, prependRecvPtr bool, sigBuf *rtWasmSigBuf) (explicitSRet, hiddenSRet bool, retChar byte) {
	return rtWasmPlanFuncABIWithRecv(ft, prependRecvPtr, false, sigBuf)
}

// rtWasmPlanFuncABIWithRecv computes the normalized Wasm signature key for ft
// into sigBuf. When directIfaceRecvPtr is true, parameter 0 (a direct-interface
// aggregate receiver such as struct{ p *T } or [1]*T) is lowered as the
// single-word interface data pointer passed by OpIfaceCall rather than
// flattened as an in-memory GoPtrMemT aggregate.
//
//go:nosplit
func rtWasmPlanFuncABIWithRecv(ft *rtABIFuncType, prependRecvPtr, directIfaceRecvPtr bool, sigBuf *rtWasmSigBuf) (explicitSRet, hiddenSRet bool, retChar byte) {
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

	var retLeaves rtWasmSigBuf
	if !explicitSRet {
		for i := 0; i < nOut; i++ {
			rt := rtWasmFuncParamAt(base, nIn+i)
			rtWasmFlattenType(rt, true, &retLeaves)
		}
	}

	if sigBuf != nil {
		sigBuf.reset()
	}
	retChar = 'v'
	if explicitSRet {
		if sigBuf != nil {
			sigBuf.appendByte(rtWasmPtrChar())
		}
	} else if retLeaves.n == 1 {
		retChar = retLeaves.data[0]
	} else if retLeaves.n >= 2 {
		hiddenSRet = true
		if sigBuf != nil {
			sigBuf.appendByte(rtWasmPtrChar())
		}
	}

	if sigBuf == nil {
		return explicitSRet, hiddenSRet, retChar
	}
	if prependRecvPtr {
		sigBuf.appendByte(rtWasmPtrChar())
	}
	for i := 0; i < nIn; i++ {
		if i == 0 && directIfaceRecvPtr {
			sigBuf.appendByte(rtWasmPtrChar())
			continue
		}
		pt := rtWasmFuncParamAt(base, i)
		if rtWasmIsLargeAgg(pt) {
			sigBuf.appendByte(rtWasmPtrChar())
			continue
		}
		rtWasmFlattenType(pt, true, sigBuf)
	}
	sigBuf.appendByte('_')
	sigBuf.appendByte(retChar)
	return explicitSRet, hiddenSRet, retChar
}

//go:nosplit
func rtWasmNextU64(rawArgs *uint64, nRawArgs int, argIdx *int) uint64 {
	idx := *argIdx
	*argIdx = idx + 1
	if rawArgs == nil || idx >= nRawArgs {
		return 0
	}
	return *(*uint64)(unsafe.Add(unsafe.Pointer(rawArgs), uintptr(idx)*8))
}

//go:nosplit
func rtWasmPushU64(rawArgs *uint64, maxArgs int, argIdx *int, v uint64) {
	idx := *argIdx
	*argIdx = idx + 1
	if rawArgs != nil && idx < maxArgs {
		*(*uint64)(unsafe.Add(unsafe.Pointer(rawArgs), uintptr(idx)*8)) = v
	}
}

// rtWasmUnpackToGo unpacks normalized rawArgs[argIdx...] into Go memory dst.
//
//go:nosplit
func rtWasmUnpackToGo(t *rtABIType, topLevel bool, rawArgs *uint64, nRawArgs int, argIdx *int, dst unsafe.Pointer) {
	if t == nil || t.size == 0 {
		return
	}
	switch t.kind & abiKindMask {
	case wasmKindBool, wasmKindInt8, wasmKindUint8:
		*(*uint8)(dst) = uint8(rtWasmNextU64(rawArgs, nRawArgs, argIdx))
	case wasmKindInt16, wasmKindUint16:
		*(*uint16)(dst) = uint16(rtWasmNextU64(rawArgs, nRawArgs, argIdx))
	case wasmKindInt32, wasmKindUint32, abiKindFloat32:
		*(*uint32)(dst) = uint32(rtWasmNextU64(rawArgs, nRawArgs, argIdx))
	case wasmKindInt, wasmKindInt64, wasmKindUint, wasmKindUint64, wasmKindUintptr, abiKindFloat64:
		*(*uint64)(dst) = rtWasmNextU64(rawArgs, nRawArgs, argIdx)
	case abiKindComplex64:
		*(*uint32)(dst) = uint32(rtWasmNextU64(rawArgs, nRawArgs, argIdx))
		*(*uint32)(unsafe.Add(dst, 4)) = uint32(rtWasmNextU64(rawArgs, nRawArgs, argIdx))
	case abiKindComplex128:
		*(*uint64)(dst) = rtWasmNextU64(rawArgs, nRawArgs, argIdx)
		*(*uint64)(unsafe.Add(dst, 8)) = rtWasmNextU64(rawArgs, nRawArgs, argIdx)
	case abiKindPointer, abiKindFunc, abiKindMap, abiKindChan, abiKindUnsafePtr:
		if rtWasmAddr32 {
			lo := uint32(rtWasmNextU64(rawArgs, nRawArgs, argIdx))
			if rtWasmIsNativePtr(t) {
				*(*uint32)(dst) = lo
				return
			}
			if !topLevel {
				_ = rtWasmNextU64(rawArgs, nRawArgs, argIdx) // high pad i32 of GoPtrMemT
			}
			*(*uint64)(dst) = uint64(lo)
		} else {
			*(*uint64)(dst) = rtWasmNextU64(rawArgs, nRawArgs, argIdx)
		}
	case abiKindString:
		p := rtWasmNextU64(rawArgs, nRawArgs, argIdx)
		l := rtWasmNextU64(rawArgs, nRawArgs, argIdx)
		if rtWasmAddr32 {
			*(*uint64)(dst) = uint64(uint32(p))
		} else {
			*(*uint64)(dst) = p
		}
		*(*uint64)(unsafe.Add(dst, 8)) = l
	case abiKindSlice:
		p := rtWasmNextU64(rawArgs, nRawArgs, argIdx)
		l := rtWasmNextU64(rawArgs, nRawArgs, argIdx)
		c := rtWasmNextU64(rawArgs, nRawArgs, argIdx)
		if rtWasmAddr32 {
			*(*uint64)(dst) = uint64(uint32(p))
		} else {
			*(*uint64)(dst) = p
		}
		*(*uint64)(unsafe.Add(dst, 8)) = l
		*(*uint64)(unsafe.Add(dst, 16)) = c
	case abiKindInterface:
		if rtWasmAddr32 {
			tab := uint32(rtWasmNextU64(rawArgs, nRawArgs, argIdx))
			_ = rtWasmNextU64(rawArgs, nRawArgs, argIdx)
			data := uint32(rtWasmNextU64(rawArgs, nRawArgs, argIdx))
			_ = rtWasmNextU64(rawArgs, nRawArgs, argIdx)
			*(*uint64)(dst) = uint64(tab)
			*(*uint64)(unsafe.Add(dst, 8)) = uint64(data)
		} else {
			*(*uint64)(dst) = rtWasmNextU64(rawArgs, nRawArgs, argIdx)
			*(*uint64)(unsafe.Add(dst, 8)) = rtWasmNextU64(rawArgs, nRawArgs, argIdx)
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
//
//go:nosplit
func rtWasmPackFromGo(t *rtABIType, topLevel bool, src unsafe.Pointer, rawArgs *uint64, maxArgs int, argIdx *int) {
	if t == nil || t.size == 0 {
		return
	}
	switch t.kind & abiKindMask {
	case wasmKindBool, wasmKindInt8, wasmKindUint8:
		rtWasmPushU64(rawArgs, maxArgs, argIdx, uint64(*(*uint8)(src)))
	case wasmKindInt16, wasmKindUint16:
		rtWasmPushU64(rawArgs, maxArgs, argIdx, uint64(*(*uint16)(src)))
	case wasmKindInt32, wasmKindUint32, abiKindFloat32:
		rtWasmPushU64(rawArgs, maxArgs, argIdx, uint64(*(*uint32)(src)))
	case wasmKindInt, wasmKindInt64, wasmKindUint, wasmKindUint64, wasmKindUintptr, abiKindFloat64:
		rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(src))
	case abiKindComplex64:
		rtWasmPushU64(rawArgs, maxArgs, argIdx, uint64(*(*uint32)(src)))
		rtWasmPushU64(rawArgs, maxArgs, argIdx, uint64(*(*uint32)(unsafe.Add(src, 4))))
	case abiKindComplex128:
		rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(src))
		rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(unsafe.Add(src, 8)))
	case abiKindPointer, abiKindFunc, abiKindMap, abiKindChan, abiKindUnsafePtr:
		if rtWasmAddr32 {
			rtWasmPushU64(rawArgs, maxArgs, argIdx, uint64(*(*uint32)(src)))
			if !topLevel && !rtWasmIsNativePtr(t) {
				rtWasmPushU64(rawArgs, maxArgs, argIdx, 0)
			}
		} else {
			rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(src))
		}
	case abiKindString:
		if rtWasmAddr32 {
			rtWasmPushU64(rawArgs, maxArgs, argIdx, uint64(*(*uint32)(src)))
		} else {
			rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(src))
		}
		rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(unsafe.Add(src, 8)))
	case abiKindSlice:
		if rtWasmAddr32 {
			rtWasmPushU64(rawArgs, maxArgs, argIdx, uint64(*(*uint32)(src)))
		} else {
			rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(src))
		}
		rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(unsafe.Add(src, 8)))
		rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(unsafe.Add(src, 16)))
	case abiKindInterface:
		if rtWasmAddr32 {
			rtWasmPushU64(rawArgs, maxArgs, argIdx, uint64(*(*uint32)(src)))
			rtWasmPushU64(rawArgs, maxArgs, argIdx, 0)
			rtWasmPushU64(rawArgs, maxArgs, argIdx, uint64(*(*uint32)(unsafe.Add(src, 8))))
			rtWasmPushU64(rawArgs, maxArgs, argIdx, 0)
		} else {
			rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(src))
			rtWasmPushU64(rawArgs, maxArgs, argIdx, *(*uint64)(unsafe.Add(src, 8)))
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
				rtWasmPushU64(rawArgs, maxArgs, argIdx, 0)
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
				rtWasmPushU64(rawArgs, maxArgs, argIdx, 0)
			}
			return
		}
		var curOff uintptr
		for i := range st.fields {
			f := &st.fields[i]
			for p := curOff; p < f.offset; p++ {
				rtWasmPushU64(rawArgs, maxArgs, argIdx, 0)
			}
			curOff = f.offset
			rtWasmPackFromGo(f.typ, false, unsafe.Add(src, f.offset), rawArgs, maxArgs, argIdx)
			fsz, _ := rtWasmLLVMMetrics(f.typ, false)
			curOff += fsz
		}
		for p := curOff; p < t.size; p++ {
			rtWasmPushU64(rawArgs, maxArgs, argIdx, 0)
		}
	}
}

// rtWasmCopyResultGoToSRet copies Go return values from frame+retOff into
// sretPtr using either explicit LLGo ParamSRet layout (Go offsets) or LLVM
// Wasm hidden multi-leaf sret layout (LLVM natural offsets).
//
//go:nosplit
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
//
//go:nosplit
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
					if rtWasmIsNativePtr(rt) {
						*(*uint32)(dst) = *(*uint32)(src)
					} else {
						*(*uint64)(dst) = uint64(*(*uint32)(src))
					}
				} else {
					memmove(dst, src, lsz)
				}
				srcOff += lsz
			}
		}
		goOff += rt.size
	}
}
