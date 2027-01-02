//go:build llgo && !freestanding && !wasm

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Pure-Go runtime.reflectcall implementation bridging unmodified GOROOT
// reflect.Value.Call / reflect.callMethod (which marshal arguments into
// abi.RegArgs + stackArgs) to LLGo's LLVM C-ABI Go function calling convention
// across arm64, amd64, and generic/32-bit targets.

const (
	rtRetShapeDefault uint8 = 0 // Mixed scalar/float register return (arm64: 4i+4f, amd64: 3i+2f)
	rtRetShapeInt8    uint8 = 1 // Wide integer register return (arm64: 8i; amd64: 4..8i via hidden sret)
	rtRetShapeFloat8  uint8 = 2 // Wide float register return (arm64: 8f; amd64: 5..8f via hidden sret)
	rtRetShapeSRet    uint8 = 3 // Explicit >64B or mixed-hidden sret aggregate return
	rtRetShapeFloat3  uint8 = 4 // amd64 LLVM RetCC_X86_64_C <=3i+3f return (rax, rdx, rcx, xmm0, xmm1, st0; no sret)
	rtRetShapeFloat4  uint8 = 5 // amd64 LLVM RetCC_X86_64_C <=3i+4f return (rax, rdx, rcx, xmm0, xmm1, st0, st1; no sret)
	rtRetShapeFloat1  uint8 = 6 // 386 register return with 1 x87 float (eax, edx, ecx, st0)
	rtRetShapeFloat2  uint8 = 7 // 386 register return with 2 x87 floats (eax, edx, ecx, st0, st1)
)

type rtReflectSigInfo struct {
	ftyp          *rtABIFuncType
	argIntWords   int
	argFloatWords int
	retIntWords   int
	retFloatWords int
	retTotalBytes uintptr
	isMethod      bool
	nativeC       bool
	directRegOnly bool
	retKnown      bool
	retHasPad     bool
}

// reflectcall invokes fn with reflection-marshaled register and stack arguments.
func reflectcall(stackArgsType *_type, fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset, frameSize uint32, regArgs *abi.RegArgs) {
	_ = frameSize
	if fn == nil {
		gopanic(plainError("runtime.reflectcall: call of nil function"))
	}
	origFn := fn
	fn = rtResolveReflectCallFn(fn)
	if regArgs == nil {
		var zeroRegs abi.RegArgs
		regArgs = &zeroRegs
	}

	var stackRetBytes uint32
	if stackArgsSize > stackRetOffset {
		stackRetBytes = stackArgsSize - stackRetOffset
	}
	info := rtReflectSigLookup(stackArgsType)
	if fn != origFn && info.ftyp == nil {
		if ft := rtLookupDynMethodFuncType(fn); ft != nil {
			info = rtReflectSigInfoFromLayout(rtReflectLayoutEntry{ftyp: ft, isMethod: false})
		}
	}
	if stackArgsType != nil && info.ftyp == nil {
		gopanic(plainError("runtime.reflectcall: unregistered function layout"))
	}
	shape := rtChooseReflectRetShape(info, stackRetBytes, regArgs)

	prevCtx := gTLS.closureCtx
	if info.ftyp != nil && info.ftyp.ptrBytes == 0 {
		// Native //llgo:cdecl / //llgo:stdcall function descriptors have
		// PtrBytes == 0 (non-direct-iface), so unmodified GOROOT reflect.Value.call
		// dereferences the slot and passes the raw C code pointer as fn rather
		// than a *rtFuncVal. Validate platform C ABI compatibility and dispatch
		// through native //llgo:cdecl trampolines so packing/unpacking stay in
		// Go state while lowerCCall brackets strictly the foreign C call.
		nativeRetKind, ok := rtReflectPlanNativeC(&info)
		if !ok {
			gopanic(plainError("runtime.reflectcall: unsupported native C ABI signature for reflection call"))
		}
		rtReflectCallNativeC(fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, nativeRetKind)
	} else {
		if GOARCH == "arm64" && info.directRegOnly && shape == rtRetShapeDefault &&
			stackArgsSize == 0 && stackRetOffset == 0 &&
			info.argIntWords <= 8 && info.argFloatWords <= 8 {
			ir := (*[8]uintptr)(unsafe.Pointer(&regArgs.Ints))
			fr := (*[8]uint64)(unsafe.Pointer(&regArgs.Floats))
			var f func(
				uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
				float64, float64, float64, float64, float64, float64, float64, float64,
			) (uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, r3, rf0, rf1, rf2, rf3 := f(
				ir[0], ir[1], ir[2], ir[3], ir[4], ir[5], ir[6], ir[7],
				rtReflectBitsToFloat64(fr[0]), rtReflectBitsToFloat64(fr[1]),
				rtReflectBitsToFloat64(fr[2]), rtReflectBitsToFloat64(fr[3]),
				rtReflectBitsToFloat64(fr[4]), rtReflectBitsToFloat64(fr[5]),
				rtReflectBitsToFloat64(fr[6]), rtReflectBitsToFloat64(fr[7]),
			)
			ir[0], ir[1], ir[2], ir[3] = r0, r1, r2, r3
			fr[0] = rtReflectFloat64ToBits(rf0)
			fr[1] = rtReflectFloat64ToBits(rf1)
			fr[2] = rtReflectFloat64ToBits(rf2)
			fr[3] = rtReflectFloat64ToBits(rf3)
		} else if GOARCH == "amd64" && GOOS != "windows" && info.directRegOnly && shape == rtRetShapeDefault &&
			stackArgsSize == 0 && stackRetOffset == 0 &&
			info.argIntWords <= 6 && info.argFloatWords <= 8 {
			ir := (*[6]uintptr)(unsafe.Pointer(&regArgs.Ints))
			fr := (*[8]uint64)(unsafe.Pointer(&regArgs.Floats))
			var f func(
				uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
				float64, float64, float64, float64, float64, float64, float64, float64,
			) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 := f(
				ir[0], ir[1], ir[2], ir[3], ir[4], ir[5],
				rtReflectBitsToFloat64(fr[0]), rtReflectBitsToFloat64(fr[1]),
				rtReflectBitsToFloat64(fr[2]), rtReflectBitsToFloat64(fr[3]),
				rtReflectBitsToFloat64(fr[4]), rtReflectBitsToFloat64(fr[5]),
				rtReflectBitsToFloat64(fr[6]), rtReflectBitsToFloat64(fr[7]),
			)
			ir[0], ir[1], ir[2] = r0, r1, r2
			fr[0] = rtReflectFloat64ToBits(rf0)
			fr[1] = rtReflectFloat64ToBits(rf1)
		} else {
			rtReflectCallDispatch(fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape)
		}
		gTLS.closureCtx = prevCtx
	}

	// Mirror returned integer registers that hold Go pointers into regArgs.Ptrs,
	// because unmodified GOROOT reflect.Value.call reads regArgs.Ptrs[ireg] for
	// every abiStepPointer return step. Skip the loop completely when no return
	// registers carry pointers.
	if regArgs.ReturnIsPtr != (abi.IntArgRegBitmap{}) {
		for i := 0; i < len(regArgs.Ints); i++ {
			if regArgs.ReturnIsPtr.Get(i) {
				regArgs.Ptrs[i] = *(*unsafe.Pointer)(unsafe.Pointer(&regArgs.Ints[i]))
			} else {
				regArgs.Ptrs[i] = nil
			}
		}
	}
}

func rtReflectLoadStackWords(stackArgs unsafe.Pointer, nBytes uint32, dst *[16]uintptr) {
	if stackArgs == nil || nBytes == 0 {
		return
	}
	maxBytes := uint32(len(dst)) * uint32(unsafe.Sizeof(uintptr(0)))
	if nBytes > maxBytes {
		rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 16-word buffer")
		return
	}
	memmove(unsafe.Pointer(&dst[0]), stackArgs, uintptr(nBytes))
}

func rtReflectStoreStackBytes(stackArgs unsafe.Pointer, stackRetOffset, stackArgsSize uint32, src unsafe.Pointer, srcCap uintptr) {
	if stackArgs == nil || stackArgsSize <= stackRetOffset {
		return
	}
	n := uintptr(stackArgsSize - stackRetOffset)
	if n > srcCap {
		rtRuntimeErrorPanic("runtime.reflectcall: stack return frame exceeds buffer capacity")
		return
	}
	memmove(unsafe.Add(stackArgs, uintptr(stackRetOffset)), src, n)
}

func rtReflectBitsToFloat64(u uint64) float64 {
	return *(*float64)(unsafe.Pointer(&u))
}

func rtReflectFloat64ToBits(f float64) uint64 {
	return *(*uint64)(unsafe.Pointer(&f))
}

func rtReflectClassifyABIType(t *rtABIType) (intWords, floatWords int, size, align uintptr, hasPad bool) {
	if t == nil {
		return 0, 0, 0, 1, false
	}
	al := uintptr(t.align)
	if al < 1 {
		al = 1
	}
	if t.size == 0 {
		return 0, 0, 0, al, false
	}
	ws := unsafe.Sizeof(uintptr(0))
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Bool, abi.Int, abi.Uint, abi.Int8, abi.Uint8,
		abi.Int16, abi.Uint16, abi.Int32, abi.Uint32, abi.Uintptr:
		return 1, 0, t.size, al, false
	case abi.Int64, abi.Uint64:
		if ws == 4 {
			return 2, 0, 8, al, false
		}
		return 1, 0, 8, al, false
	case abi.Float32, abi.Float64:
		return 0, 1, t.size, al, false
	case abi.Complex64, abi.Complex128:
		return 0, 2, t.size, al, false
	case abi.String, abi.Interface:
		return 2, 0, 2 * ws, al, false
	case abi.Slice:
		return 3, 0, 3 * ws, al, false
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 0 || at.elem == nil {
			return 0, 0, 0, al, false
		}
		ei, ef, _, _, ep := rtReflectClassifyABIType(at.elem)
		return int(at.len) * ei, int(at.len) * ef, t.size, al, ep
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		packed, tailPad := rtStructCCGoPadding(t)
		if packed {
			var curOff uintptr
			for i := range st.fields {
				f := &st.fields[i]
				if f.offset > curOff {
					intWords += int(f.offset - curOff)
					hasPad = true
					curOff = f.offset
				}
				fi, ff, _, _, fp := rtReflectClassifyABIType(f.typ)
				intWords += fi
				floatWords += ff
				if fp {
					hasPad = true
				}
				if f.typ != nil {
					curOff = f.offset + f.typ.size
				}
			}
			if t.size > curOff {
				intWords += int(t.size - curOff)
				hasPad = true
			}
		} else {
			for i := range st.fields {
				fi, ff, _, _, fp := rtReflectClassifyABIType(st.fields[i].typ)
				intWords += fi
				floatWords += ff
				if fp {
					hasPad = true
				}
			}
			if tailPad > 0 {
				intWords += int(tailPad)
				hasPad = true
			}
		}
		return intWords, floatWords, t.size, al, hasPad
	default:
		return 1, 0, t.size, al, false
	}
}
