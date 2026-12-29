//go:build llgo && !freestanding && !wasm && !(embedded && sched_none)

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Zero-allocation, //go:nosplit ABI translator between LLGo's LLVM CCGo
// calling convention and unmodified GOROOT reflect/abi.go (abi.RegArgs + stack
// frame) for reflect.makeFuncStub and reflect.methodValueCall.

const rtCCGoMaxScalarAggregateBytes uintptr = 64

//go:nosplit
func rtAlignUpPtr(v, align uintptr) uintptr {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

//go:nosplit
func rtIsLargeCCGoAggregate(t *rtABIType) bool {
	if t == nil {
		return false
	}
	k := abi.Kind(t.kind & abiKindMask)
	return (k == abi.Struct || k == abi.Array) && t.size > rtCCGoMaxScalarAggregateBytes
}

// --- Go reflect/abi.go exact mirror (zero allocation, zero bounds checks) ---

type rtGoABICursor struct {
	stackBytes uintptr
	iregs      int
	fregs      int
}

//go:nosplit
func (c *rtGoABICursor) canRegAssign(t *rtABIType) bool {
	if t == nil || t.size == 0 {
		return true
	}
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Bool, abi.Int, abi.Uint, abi.Int8, abi.Uint8,
		abi.Int16, abi.Uint16, abi.Int32, abi.Uint32, abi.Uintptr:
		if c.iregs+1 > abi.IntArgRegs {
			return false
		}
		c.iregs++
		return true
	case abi.Int64, abi.Uint64:
		n := 1
		if rtMakeFuncPtrSize == 4 {
			n = 2
		}
		if c.iregs+n > abi.IntArgRegs {
			return false
		}
		c.iregs += n
		return true
	case abi.Float32:
		if c.fregs+1 > abi.FloatArgRegs || uintptr(abi.EffectiveFloatRegSize) < 4 {
			return false
		}
		c.fregs++
		return true
	case abi.Float64:
		if c.fregs+1 > abi.FloatArgRegs || uintptr(abi.EffectiveFloatRegSize) < 8 {
			return false
		}
		c.fregs++
		return true
	case abi.Complex64:
		if c.fregs+2 > abi.FloatArgRegs || uintptr(abi.EffectiveFloatRegSize) < 4 {
			return false
		}
		c.fregs += 2
		return true
	case abi.Complex128:
		if c.fregs+2 > abi.FloatArgRegs || uintptr(abi.EffectiveFloatRegSize) < 8 {
			return false
		}
		c.fregs += 2
		return true
	case abi.String, abi.Interface:
		if c.iregs+2 > abi.IntArgRegs {
			return false
		}
		c.iregs += 2
		return true
	case abi.Slice:
		if c.iregs+3 > abi.IntArgRegs {
			return false
		}
		c.iregs += 3
		return true
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		switch at.len {
		case 0:
			return true
		case 1:
			return c.canRegAssign(at.elem)
		default:
			return false
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		hdr := (*rtSliceHeader)(unsafe.Pointer(&st.fields))
		for i := 0; i < hdr.len; i++ {
			f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
			if !c.canRegAssign(f.typ) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// addArg assigns t using exact reflect/abi.go rollback semantics.
// Returns (onStack=true, stkOff) if stack-assigned, or (onStack=false, 0) if
// register-assigned (or zero-sized).
//
//go:nosplit
func (c *rtGoABICursor) addArg(t *rtABIType) (onStack bool, stkOff uintptr, startIReg, startFReg int) {
	if t == nil {
		return false, 0, c.iregs, c.fregs
	}
	if t.size == 0 {
		c.stackBytes = rtAlignUpPtr(c.stackBytes, uintptr(t.align))
		return false, 0, c.iregs, c.fregs
	}
	saved := *c
	if !c.canRegAssign(t) {
		*c = saved
		c.stackBytes = rtAlignUpPtr(c.stackBytes, uintptr(t.align))
		off := c.stackBytes
		c.stackBytes += t.size
		return true, off, saved.iregs, saved.fregs
	}
	return false, 0, saved.iregs, saved.fregs
}

//go:nosplit
func rtRegIntSlot(regs *abi.RegArgs, idx int) *uintptr {
	return (*uintptr)(unsafe.Add(unsafe.Pointer(&regs.Ints), uintptr(idx)*rtMakeFuncPtrSize))
}

//go:nosplit
func rtRegFloatSlot(regs *abi.RegArgs, idx int) *uint64 {
	return (*uint64)(unsafe.Add(unsafe.Pointer(&regs.Floats), uintptr(idx)*8))
}

//go:nosplit
func rtGoABICopyToRegs(t *rtABIType, src unsafe.Pointer, regs *abi.RegArgs, ireg, freg *int) {
	if t == nil || t.size == 0 {
		return
	}
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Int, abi.Uint, abi.Uintptr:
		if *ireg < abi.IntArgRegs {
			*rtRegIntSlot(regs, *ireg) = *(*uintptr)(src)
		}
		*ireg++
	case abi.Bool, abi.Int8, abi.Uint8:
		if *ireg < abi.IntArgRegs {
			*rtRegIntSlot(regs, *ireg) = uintptr(*(*uint8)(src))
		}
		*ireg++
	case abi.Int16, abi.Uint16:
		if *ireg < abi.IntArgRegs {
			*rtRegIntSlot(regs, *ireg) = uintptr(*(*uint16)(src))
		}
		*ireg++
	case abi.Int32, abi.Uint32:
		if *ireg < abi.IntArgRegs {
			*rtRegIntSlot(regs, *ireg) = uintptr(*(*uint32)(src))
		}
		*ireg++
	case abi.Int64, abi.Uint64:
		if rtMakeFuncPtrSize == 4 {
			if *ireg < abi.IntArgRegs {
				*rtRegIntSlot(regs, *ireg) = uintptr(*(*uint32)(src))
			}
			*ireg++
			if *ireg < abi.IntArgRegs {
				*rtRegIntSlot(regs, *ireg) = uintptr(*(*uint32)(unsafe.Add(src, 4)))
			}
			*ireg++
		} else {
			if *ireg < abi.IntArgRegs {
				*rtRegIntSlot(regs, *ireg) = uintptr(*(*uint64)(src))
			}
			*ireg++
		}
	case abi.Float32:
		if *freg < abi.FloatArgRegs {
			*rtRegFloatSlot(regs, *freg) = uint64(*(*uint32)(src))
		}
		*freg++
	case abi.Float64:
		if *freg < abi.FloatArgRegs {
			*rtRegFloatSlot(regs, *freg) = *(*uint64)(src)
		}
		*freg++
	case abi.Complex64:
		if *freg < abi.FloatArgRegs {
			*rtRegFloatSlot(regs, *freg) = uint64(*(*uint32)(src))
		}
		*freg++
		if *freg < abi.FloatArgRegs {
			*rtRegFloatSlot(regs, *freg) = uint64(*(*uint32)(unsafe.Add(src, 4)))
		}
		*freg++
	case abi.Complex128:
		if *freg < abi.FloatArgRegs {
			*rtRegFloatSlot(regs, *freg) = *(*uint64)(src)
		}
		*freg++
		if *freg < abi.FloatArgRegs {
			*rtRegFloatSlot(regs, *freg) = *(*uint64)(unsafe.Add(src, 8))
		}
		*freg++
	case abi.String, abi.Interface:
		for j := uintptr(0); j < 2; j++ {
			if *ireg < abi.IntArgRegs {
				*rtRegIntSlot(regs, *ireg) = *(*uintptr)(unsafe.Add(src, j*rtMakeFuncPtrSize))
			}
			*ireg++
		}
	case abi.Slice:
		for j := uintptr(0); j < 3; j++ {
			if *ireg < abi.IntArgRegs {
				*rtRegIntSlot(regs, *ireg) = *(*uintptr)(unsafe.Add(src, j*rtMakeFuncPtrSize))
			}
			*ireg++
		}
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 1 {
			rtGoABICopyToRegs(at.elem, src, regs, ireg, freg)
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		hdr := (*rtSliceHeader)(unsafe.Pointer(&st.fields))
		for i := 0; i < hdr.len; i++ {
			f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
			rtGoABICopyToRegs(f.typ, unsafe.Add(src, f.offset), regs, ireg, freg)
		}
	}
}

//go:nosplit
func rtGoABICopyFromRegs(t *rtABIType, dst unsafe.Pointer, regs *abi.RegArgs, ireg, freg *int) {
	if t == nil || t.size == 0 {
		return
	}
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Int, abi.Uint, abi.Uintptr:
		if *ireg < abi.IntArgRegs {
			*(*uintptr)(dst) = *rtRegIntSlot(regs, *ireg)
		}
		*ireg++
	case abi.Bool, abi.Int8, abi.Uint8:
		if *ireg < abi.IntArgRegs {
			*(*uint8)(dst) = uint8(*rtRegIntSlot(regs, *ireg))
		}
		*ireg++
	case abi.Int16, abi.Uint16:
		if *ireg < abi.IntArgRegs {
			*(*uint16)(dst) = uint16(*rtRegIntSlot(regs, *ireg))
		}
		*ireg++
	case abi.Int32, abi.Uint32:
		if *ireg < abi.IntArgRegs {
			*(*uint32)(dst) = uint32(*rtRegIntSlot(regs, *ireg))
		}
		*ireg++
	case abi.Int64, abi.Uint64:
		if rtMakeFuncPtrSize == 4 {
			if *ireg < abi.IntArgRegs {
				*(*uint32)(dst) = uint32(*rtRegIntSlot(regs, *ireg))
			}
			*ireg++
			if *ireg < abi.IntArgRegs {
				*(*uint32)(unsafe.Add(dst, 4)) = uint32(*rtRegIntSlot(regs, *ireg))
			}
			*ireg++
		} else {
			if *ireg < abi.IntArgRegs {
				*(*uint64)(dst) = uint64(*rtRegIntSlot(regs, *ireg))
			}
			*ireg++
		}
	case abi.Float32:
		if *freg < abi.FloatArgRegs {
			*(*uint32)(dst) = uint32(*rtRegFloatSlot(regs, *freg))
		}
		*freg++
	case abi.Float64:
		if *freg < abi.FloatArgRegs {
			*(*uint64)(dst) = *rtRegFloatSlot(regs, *freg)
		}
		*freg++
	case abi.Complex64:
		if *freg < abi.FloatArgRegs {
			*(*uint32)(dst) = uint32(*rtRegFloatSlot(regs, *freg))
		}
		*freg++
		if *freg < abi.FloatArgRegs {
			*(*uint32)(unsafe.Add(dst, 4)) = uint32(*rtRegFloatSlot(regs, *freg))
		}
		*freg++
	case abi.Complex128:
		if *freg < abi.FloatArgRegs {
			*(*uint64)(dst) = *rtRegFloatSlot(regs, *freg)
		}
		*freg++
		if *freg < abi.FloatArgRegs {
			*(*uint64)(unsafe.Add(dst, 8)) = *rtRegFloatSlot(regs, *freg)
		}
		*freg++
	case abi.String, abi.Interface:
		for j := uintptr(0); j < 2; j++ {
			if *ireg < abi.IntArgRegs {
				*(*uintptr)(unsafe.Add(dst, j*rtMakeFuncPtrSize)) = *rtRegIntSlot(regs, *ireg)
			}
			*ireg++
		}
	case abi.Slice:
		for j := uintptr(0); j < 3; j++ {
			if *ireg < abi.IntArgRegs {
				*(*uintptr)(unsafe.Add(dst, j*rtMakeFuncPtrSize)) = *rtRegIntSlot(regs, *ireg)
			}
			*ireg++
		}
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 1 {
			rtGoABICopyFromRegs(at.elem, dst, regs, ireg, freg)
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		hdr := (*rtSliceHeader)(unsafe.Pointer(&st.fields))
		for i := 0; i < hdr.len; i++ {
			f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
			rtGoABICopyFromRegs(f.typ, unsafe.Add(dst, f.offset), regs, ireg, freg)
		}
	}
}

// rtMakeFuncGoFrameLayout computes the exact Go reflect stack frame size
// (args + aligned retOffset + results) matching reflect/abi.go:newAbiDesc.
//
//go:nosplit
func rtMakeFuncGoFrameLayout(ftyp *rtABIFuncType) (retOffset, totalBytes uintptr) {
	base := rtFuncTypeParamBase(ftyp)
	numIn := rtFuncTypeNumIn(ftyp)
	numOut := rtFuncTypeNumOut(ftyp)

	var in rtGoABICursor
	for i := 0; i < numIn; i++ {
		in.addArg(rtFuncTypeParamAt(base, i))
	}
	retOffset = rtAlignUpPtr(in.stackBytes, rtMakeFuncPtrSize)

	var out rtGoABICursor
	out.stackBytes = retOffset
	for i := 0; i < numOut; i++ {
		out.addArg(rtFuncTypeParamAt(base, numIn+i))
	}
	totalBytes = rtAlignUpPtr(out.stackBytes, rtMakeFuncPtrSize)
	if totalBytes < rtMakeFuncPtrSize {
		totalBytes = rtMakeFuncPtrSize
	}
	return retOffset, totalBytes
}
