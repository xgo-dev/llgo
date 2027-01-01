//go:build llgo && !freestanding && !wasm

package runtime

import (
	"internal/abi"
	"unsafe"
)

// CCGo struct padding helpers mirroring internal/lower/typelayout/typelayout.go:
// lowerStructMemType.
//
// In LLVM CCGo lowering:
//   - structs marked with structs.HostLayout (or whose field layout differs
//     from natural alignment) are lowered as packed structs with explicit
//     `[N x i8]` padding fields for every interior gap and trailing gap.
//   - non-HostLayout structs whose Go ABI size exceeds their natural layout
//     size (e.g. trailing zero-sized `struct{}` fields) append an explicit
//     trailing `[N x i8]` padding field.
//
// Each byte in an explicit `[N x i8]` padding field lowers to an `i8` scalar
// leaf in LLVM's CCGo calling convention (affecting register/stack argument
// positions and hidden-sret return thresholds).

//go:nosplit
func rtIsHostLayoutMarker(t *rtABIType) bool {
	if t == nil || t.size != 0 || abi.Kind(t.kind&abiKindMask) != abi.Struct {
		return false
	}
	name := rtTypeName(t)
	if name == "structs.HostLayout" || name == "structs.hostLayout" {
		return true
	}
	st := (*rtABIStructType)(unsafe.Pointer(t))
	hdr := (*rtSliceHeader)(unsafe.Pointer(&st.fields))
	hasMarker := false
	for i := 0; i < hdr.len; i++ {
		f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
		if f.typ == nil || f.typ.size != 0 {
			return false
		}
		if rtIsHostLayoutMarker(f.typ) {
			hasMarker = true
		}
	}
	return hasMarker
}

//go:nosplit
func rtStructHasHostLayout(st *rtABIStructType) bool {
	if st == nil {
		return false
	}
	hdr := (*rtSliceHeader)(unsafe.Pointer(&st.fields))
	for i := 0; i < hdr.len; i++ {
		f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
		if rtIsHostLayoutMarker(f.typ) {
			return true
		}
	}
	return false
}

// rtLLVMScalarAlign returns the LLVM DataLayout ABI alignment for scalar type t.
// On 32-bit ARM and Windows/386, LLVM's DataLayout aligns i64/double to 8 bytes
// even though Go aligns them to 4 bytes (mirroring target.Info.LLVMI64Align).
//
//go:nosplit
func rtLLVMScalarAlign(t *rtABIType) uintptr {
	if t == nil {
		return 1
	}
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.Int64, abi.Uint64, abi.Float64, abi.Complex128:
		if unsafe.Sizeof(uintptr(0)) == 4 && (GOARCH == "arm" || (GOARCH == "386" && GOOS == "windows")) {
			return 8
		}
	}
	if al := uintptr(t.align); al > 1 {
		return al
	}
	return 1
}

// rtStructCCGoPadding mirrors lowerStructMemType's explicit `[N x i8]` padding
// decision for struct type t:
//   - packed == true: every interior gap (f.offset > curOff) and trailing gap
//     (t.size > curOff) is emitted as an explicit `[gap x i8]` field.
//   - packed == false && tailPad > 0: struct is unpacked with a single trailing
//     `[tailPad x i8]` explicit padding field.
//   - packed == false && tailPad == 0: natural unpacked struct, no explicit pad.
//
//go:nosplit
func rtStructCCGoPadding(t *rtABIType) (packed bool, tailPad uintptr) {
	if t == nil || abi.Kind(t.kind&abiKindMask) != abi.Struct {
		return false, 0
	}
	st := (*rtABIStructType)(unsafe.Pointer(t))
	hdr := (*rtSliceHeader)(unsafe.Pointer(&st.fields))
	if hdr.len == 0 {
		return false, 0
	}
	align := uintptr(t.align)
	if align < 1 {
		align = 1
	}
	naturalOK := !rtStructHasHostLayout(st)
	var natOff, maxFA uintptr = 0, 1
	for i := 0; i < hdr.len; i++ {
		f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
		var fs, fa uintptr = 0, 1
		if f.typ != nil {
			fs = f.typ.size
			fa = rtLLVMAlign(f.typ)
		}
		if fa > maxFA {
			maxFA = fa
		}
		aligned := rtReflectAlignUp(natOff, fa)
		if aligned != f.offset {
			naturalOK = false
		}
		natOff = aligned + fs
	}
	if naturalOK && align >= maxFA && t.size%align == 0 {
		natSize := rtReflectAlignUp(natOff, maxFA)
		if natSize == t.size {
			return false, 0
		}
		if natSize < t.size {
			return false, t.size - natOff
		}
	}
	return true, 0
}

// rtLLVMAlign returns the LLVM DataLayout ABI alignment of type t when placed
// inside an unpacked LLVM multi-return struct `{ T0, T1, ... }` (hidden sret).
// Packed LLVM structs (`<{ ... }>`) have ABI alignment 1 regardless of t.align.
//
//go:nosplit
func rtLLVMAlign(t *rtABIType) uintptr {
	if t == nil || t.size == 0 {
		return 1
	}
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 0 || at.elem == nil {
			return 1
		}
		return rtLLVMAlign(at.elem)
	case abi.Struct:
		packed, _ := rtStructCCGoPadding(t)
		if packed {
			return 1
		}
		st := (*rtABIStructType)(unsafe.Pointer(t))
		hdr := (*rtSliceHeader)(unsafe.Pointer(&st.fields))
		var maxAl uintptr = 1
		for i := 0; i < hdr.len; i++ {
			f := (*rtABIStructField)(unsafe.Add(hdr.data, uintptr(i)*unsafe.Sizeof(rtABIStructField{})))
			if fa := rtLLVMAlign(f.typ); fa > maxAl {
				maxAl = fa
			}
		}
		return maxAl
	default:
		return rtLLVMScalarAlign(t)
	}
}

// rtFuncUsesExplicitSRet reports whether ftyp's return layout uses LLGo's
// explicit SRet buffer (aligned by Go t.align) rather than LLVM's hidden SRet
// over an unpacked `{ T0, T1, ... }` return struct (aligned by rtLLVMAlign).
//
//go:nosplit
func rtFuncUsesExplicitSRet(ftyp *rtABIFuncType) bool {
	if ftyp == nil {
		return false
	}
	numIn := int(ftyp.inCount)
	numOut := int(ftyp.outCount & ((1 << 15) - 1))
	if numOut == 0 {
		return false
	}
	base := rtReflectFuncParamBase(ftyp)
	var tupleOff uintptr
	var maxAlign uintptr = 1
	for i := 0; i < numOut; i++ {
		t := rtReflectFuncParamAt(base, numIn+i)
		if t == nil {
			continue
		}
		if rtReflectIsLargeCCGoAggregate(t) {
			return true
		}
		al := uintptr(t.align)
		if al < 1 {
			al = 1
		}
		if al > maxAlign {
			maxAlign = al
		}
		tupleOff = rtReflectAlignUp(tupleOff, al) + t.size
	}
	return numOut >= 2 && rtReflectAlignUp(tupleOff, maxAlign) > rtReflectCCGoMaxScalarBytes
}

func rtReflectReadIntReg(intRegs []uintptr, ii *int) (uintptr, bool) {
	if *ii >= len(intRegs) {
		return 0, false
	}
	v := intRegs[*ii]
	*ii++
	return v, true
}

func rtReflectReadFloatReg(floatRegs []uint64, fi *int) (uint64, bool) {
	if *fi >= len(floatRegs) {
		return 0, false
	}
	v := floatRegs[*fi]
	*fi++
	return v, true
}

func rtReflectReadFloat32Reg(floatRegs []uint64, fi *int) (uint32, bool) {
	slot := *fi
	v, ok := rtReflectReadFloatReg(floatRegs, fi)
	if !ok {
		return 0, false
	}
	// On amd64 (slots >= 2) and 386 (all x87 slots), LLVM returns floats via
	// x87 st(0)/st(1), which the trampoline pops as float64 (fstpl). Narrowing
	// back to float32 losslessly recovers the exact IEEE-754 float32 bits.
	if (GOARCH == "amd64" && slot >= 2) || GOARCH == "386" {
		f32 := float32(rtReflectBitsToFloat64(v))
		return *(*uint32)(unsafe.Pointer(&f32)), true
	}
	return uint32(v), true
}

// rtReflectReadCCGoRegsToMem decodes a single CCGo register-returned value of
// type t (skipping explicit `[N x i8]` padding leaves) into Go memory at dst.
func rtReflectReadCCGoRegsToMem(t *rtABIType, dst unsafe.Pointer, intRegs []uintptr, floatRegs []uint64, ii, fi *int) bool {
	if t == nil || t.size == 0 {
		return true
	}
	ws := unsafe.Sizeof(uintptr(0))
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Int, abi.Uint, abi.Uintptr:
		v, ok := rtReflectReadIntReg(intRegs, ii)
		if !ok {
			return false
		}
		*(*uintptr)(dst) = v
	case abi.Bool, abi.Int8, abi.Uint8:
		v, ok := rtReflectReadIntReg(intRegs, ii)
		if !ok {
			return false
		}
		*(*uint8)(dst) = uint8(v)
	case abi.Int16, abi.Uint16:
		v, ok := rtReflectReadIntReg(intRegs, ii)
		if !ok {
			return false
		}
		*(*uint16)(dst) = uint16(v)
	case abi.Int32, abi.Uint32:
		v, ok := rtReflectReadIntReg(intRegs, ii)
		if !ok {
			return false
		}
		*(*uint32)(dst) = uint32(v)
	case abi.Int64, abi.Uint64:
		if ws == 4 {
			// Both RetCC_X86_32_C and RetCC_ARM_AAPCS_Common assign split i64
			// return halves sequentially (unlike CC_ARM_AAPCS arguments, ARM
			// returns do not align i64 to an even register pair).
			lo, ok1 := rtReflectReadIntReg(intRegs, ii)
			hi, ok2 := rtReflectReadIntReg(intRegs, ii)
			if !ok1 || !ok2 {
				return false
			}
			*(*uint32)(dst) = uint32(lo)
			*(*uint32)(unsafe.Add(dst, 4)) = uint32(hi)
		} else {
			v, ok := rtReflectReadIntReg(intRegs, ii)
			if !ok {
				return false
			}
			*(*uint64)(dst) = uint64(v)
		}
	case abi.Float32:
		v, ok := rtReflectReadFloat32Reg(floatRegs, fi)
		if !ok {
			return false
		}
		*(*uint32)(dst) = v
	case abi.Float64:
		v, ok := rtReflectReadFloatReg(floatRegs, fi)
		if !ok {
			return false
		}
		*(*uint64)(dst) = v
	case abi.Complex64:
		v0, ok0 := rtReflectReadFloat32Reg(floatRegs, fi)
		v1, ok1 := rtReflectReadFloat32Reg(floatRegs, fi)
		if !ok0 || !ok1 {
			return false
		}
		*(*uint32)(dst) = v0
		*(*uint32)(unsafe.Add(dst, 4)) = v1
	case abi.Complex128:
		v0, ok0 := rtReflectReadFloatReg(floatRegs, fi)
		v1, ok1 := rtReflectReadFloatReg(floatRegs, fi)
		if !ok0 || !ok1 {
			return false
		}
		*(*uint64)(dst) = v0
		*(*uint64)(unsafe.Add(dst, 8)) = v1
	case abi.String, abi.Interface:
		for j := uintptr(0); j < 2; j++ {
			v, ok := rtReflectReadIntReg(intRegs, ii)
			if !ok {
				return false
			}
			*(*uintptr)(unsafe.Add(dst, j*ws)) = v
		}
	case abi.Slice:
		for j := uintptr(0); j < 3; j++ {
			v, ok := rtReflectReadIntReg(intRegs, ii)
			if !ok {
				return false
			}
			*(*uintptr)(unsafe.Add(dst, j*ws)) = v
		}
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.elem == nil || at.len == 0 {
			return true
		}
		for i := uintptr(0); i < at.len; i++ {
			if !rtReflectReadCCGoRegsToMem(at.elem, unsafe.Add(dst, i*at.elem.size), intRegs, floatRegs, ii, fi) {
				return false
			}
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		packed, tailPad := rtStructCCGoPadding(t)
		if packed {
			var curOff uintptr
			for i := range st.fields {
				f := &st.fields[i]
				if f.offset > curOff {
					gap := int(f.offset - curOff)
					if *ii+gap > len(intRegs) {
						return false
					}
					*ii += gap
					curOff = f.offset
				}
				if !rtReflectReadCCGoRegsToMem(f.typ, unsafe.Add(dst, f.offset), intRegs, floatRegs, ii, fi) {
					return false
				}
				if f.typ != nil {
					curOff = f.offset + f.typ.size
				}
			}
			if t.size > curOff {
				gap := int(t.size - curOff)
				if *ii+gap > len(intRegs) {
					return false
				}
				*ii += gap
			}
		} else {
			for i := range st.fields {
				f := &st.fields[i]
				if !rtReflectReadCCGoRegsToMem(f.typ, unsafe.Add(dst, f.offset), intRegs, floatRegs, ii, fi) {
					return false
				}
			}
			if tailPad > 0 {
				if *ii+int(tailPad) > len(intRegs) {
					return false
				}
				*ii += int(tailPad)
			}
		}
	default:
		return false
	}
	return true
}

// rtReflectUnpackRegsToGoABI unpacks CCGo register-returned values (which may
// contain explicit `[N x i8]` struct padding leaves) into Go's abi.RegArgs +
// stackArgs[stackRetOffset..stackArgsSize].
func rtReflectUnpackRegsToGoABI(ftyp *rtABIFuncType, intRegs []uintptr, floatRegs []uint64, stackArgs unsafe.Pointer, stackRetOffset, stackArgsSize uint32, regArgs *abi.RegArgs) bool {
	if ftyp == nil {
		return false
	}
	numIn := int(ftyp.inCount)
	numOut := int(ftyp.outCount & ((1 << 15) - 1))
	if numOut == 0 {
		return true
	}
	base := rtReflectFuncParamBase(ftyp)
	var goOut rtReflectGoCursor
	ii, fi := 0, 0
	for i := 0; i < numOut; i++ {
		t := rtReflectFuncParamAt(base, numIn+i)
		onStack, stkOff, startIReg, startFReg := goOut.addArgType(t)
		if t == nil || t.size == 0 {
			continue
		}
		if onStack {
			if stackArgs == nil || uintptr(stackRetOffset)+stkOff+t.size > uintptr(stackArgsSize) {
				return false
			}
			if !rtReflectReadCCGoRegsToMem(t, unsafe.Add(stackArgs, uintptr(stackRetOffset)+stkOff), intRegs, floatRegs, &ii, &fi) {
				return false
			}
		} else {
			var tmp [64]byte
			if t.size > uintptr(len(tmp)) {
				return false
			}
			if !rtReflectReadCCGoRegsToMem(t, unsafe.Pointer(&tmp[0]), intRegs, floatRegs, &ii, &fi) {
				return false
			}
			ir, fr := startIReg, startFReg
			rtReflectCopyABITypeToRegs(t, unsafe.Pointer(&tmp[0]), regArgs, &ir, &fr)
		}
	}
	return true
}
