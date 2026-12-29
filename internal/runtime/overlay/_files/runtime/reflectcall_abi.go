//go:build llgo && !freestanding && !wasm

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Exact Go-ABI <-> LLGo CCGo-ABI argument/return marshaling for
// runtime.reflectcall.
//
// Unmodified GOROOT reflect.Value.Call / reflect.callMethod place arguments
// using Go's register ABI (reflect/abi.go), where a multi-word argument or
// len>1 array that does not fit wholly in remaining Go registers spills to
// stackArgs while leaving remaining Go registers available for later smaller
// arguments (out of declaration order). LLGo compiles Go functions with LLVM's
// native C/CCGo calling convention, which assigns hardware registers and stack
// overflow / byval slots strictly in declaration order.

const rtReflectCCGoMaxScalarBytes uintptr = 64

// rtReflectPackedArgs holds declaration-ordered CCGo hardware register and
// stack-slot arguments ready for indirect trampoline dispatch.
type rtReflectPackedArgs struct {
	ints          [8]uintptr
	floats        [8]uint64
	stk           [16]uintptr
	winScratch    [160]byte // backing storage for Win64 >64B register-assigned byval copy
	winScratchOff uintptr
	intIdx        int
	floatIdx      int
	stkBytes      uintptr
	maxIntRegs    int
	maxFloatRegs  int
	winFloatMask  uint8
	win64         bool
	nativeC       bool
	darwinARM64   bool
	overflow      bool
}

type rtReflectGoCursor struct {
	stackBytes uintptr
	iregs      int
	fregs      int
}

//go:nosplit
func rtReflectAlignUp(v, align uintptr) uintptr {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

func rtReflectGetIntReg(regArgs *abi.RegArgs, idx int) uintptr {
	ints := regArgs.Ints[:]
	if idx >= 0 && idx < len(ints) {
		return ints[idx]
	}
	return 0
}

func rtReflectSetIntReg(regArgs *abi.RegArgs, idx int, v uintptr) {
	ints := regArgs.Ints[:]
	if idx >= 0 && idx < len(ints) {
		ints[idx] = v
	}
}

func rtReflectGetFloatReg(regArgs *abi.RegArgs, idx int) uint64 {
	floats := regArgs.Floats[:]
	if idx >= 0 && idx < len(floats) {
		return floats[idx]
	}
	return 0
}

func rtReflectSetFloatReg(regArgs *abi.RegArgs, idx int, bits uint64) {
	floats := regArgs.Floats[:]
	if idx >= 0 && idx < len(floats) {
		floats[idx] = bits
	}
}

//go:nosplit
func rtReflectFuncParamBase(ftyp *rtABIFuncType) unsafe.Pointer {
	off := unsafe.Sizeof(rtABIFuncType{})
	if (ftyp.tflag & abiTFlagUncommon) != 0 {
		off += unsafe.Sizeof(rtABIUncommonType{})
	}
	return unsafe.Add(unsafe.Pointer(ftyp), off)
}

//go:nosplit
func rtReflectFuncParamAt(base unsafe.Pointer, idx int) *rtABIType {
	return *(**rtABIType)(unsafe.Add(base, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
}

//go:nosplit
func rtReflectIsLargeCCGoAggregate(t *rtABIType) bool {
	if t == nil {
		return false
	}
	k := abi.Kind(t.kind & abiKindMask)
	return (k == abi.Struct || k == abi.Array) && t.size > rtReflectCCGoMaxScalarBytes
}

func (c *rtReflectGoCursor) canRegAssignType(t *rtABIType) bool {
	if t == nil || t.size == 0 {
		return true
	}
	ws := unsafe.Sizeof(uintptr(0))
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
		if ws == 4 {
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
			return c.canRegAssignType(at.elem)
		default:
			return false
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		for i := range st.fields {
			if !c.canRegAssignType(st.fields[i].typ) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (c *rtReflectGoCursor) addArgType(t *rtABIType) (onStack bool, stkOff uintptr, startIReg, startFReg int) {
	if t == nil {
		return false, 0, c.iregs, c.fregs
	}
	al := uintptr(t.align)
	if al < 1 {
		al = 1
	}
	if t.size == 0 {
		c.stackBytes = rtReflectAlignUp(c.stackBytes, al)
		return false, 0, c.iregs, c.fregs
	}
	saved := *c
	if !c.canRegAssignType(t) {
		*c = saved
		c.stackBytes = rtReflectAlignUp(c.stackBytes, al)
		off := c.stackBytes
		c.stackBytes += t.size
		return true, off, saved.iregs, saved.fregs
	}
	return false, 0, saved.iregs, saved.fregs
}

func (p *rtReflectPackedArgs) pushInt(v uintptr, sz uintptr) {
	if sz == 0 {
		sz = unsafe.Sizeof(uintptr(0))
	}
	if p.intIdx < p.maxIntRegs {
		p.ints[p.intIdx] = v
		p.intIdx++
		return
	}
	ws := unsafe.Sizeof(uintptr(0))
	if p.darwinARM64 && sz < ws {
		p.stkBytes = rtReflectAlignUp(p.stkBytes, sz)
		if p.stkBytes+sz > unsafe.Sizeof(p.stk) {
			p.overflow = true
			return
		}
		rtReflectWriteLittleInt(unsafe.Add(unsafe.Pointer(&p.stk[0]), p.stkBytes), sz, uint64(v))
		p.stkBytes += sz
		return
	}
	p.stkBytes = rtReflectAlignUp(p.stkBytes, ws)
	if p.stkBytes+ws > unsafe.Sizeof(p.stk) {
		p.overflow = true
		return
	}
	*(*uintptr)(unsafe.Add(unsafe.Pointer(&p.stk[0]), p.stkBytes)) = v
	p.stkBytes += ws
}

func (p *rtReflectPackedArgs) pushFloat(bits uint64, sz uintptr) {
	if p.win64 {
		if p.intIdx < p.maxIntRegs {
			p.winFloatMask |= 1 << uint(p.intIdx)
			p.floats[p.intIdx] = bits
			p.intIdx++
			return
		}
		p.stkBytes = rtReflectAlignUp(p.stkBytes, 8)
		if p.stkBytes+8 > unsafe.Sizeof(p.stk) {
			p.overflow = true
			return
		}
		*(*uint64)(unsafe.Add(unsafe.Pointer(&p.stk[0]), p.stkBytes)) = bits
		p.stkBytes += 8
		return
	}
	if p.floatIdx < p.maxFloatRegs {
		p.floats[p.floatIdx] = bits
		p.floatIdx++
		return
	}
	if p.darwinARM64 && sz < 8 {
		p.stkBytes = rtReflectAlignUp(p.stkBytes, sz)
		if p.stkBytes+sz > unsafe.Sizeof(p.stk) {
			p.overflow = true
			return
		}
		dst := unsafe.Add(unsafe.Pointer(&p.stk[0]), p.stkBytes)
		if sz == 4 {
			*(*uint32)(dst) = uint32(bits)
		} else {
			*(*uint64)(dst) = bits
		}
		p.stkBytes += sz
		return
	}
	p.stkBytes = rtReflectAlignUp(p.stkBytes, 8)
	if p.stkBytes+8 > unsafe.Sizeof(p.stk) {
		p.overflow = true
		return
	}
	*(*uint64)(unsafe.Add(unsafe.Pointer(&p.stk[0]), p.stkBytes)) = bits
	p.stkBytes += 8
}

func (p *rtReflectPackedArgs) pushByVal(src unsafe.Pointer, sz uintptr) {
	if sz == 0 {
		return
	}
	if p.win64 {
		p.pushInt(uintptr(src), unsafe.Sizeof(uintptr(0)))
		return
	}
	align := unsafe.Sizeof(uintptr(0))
	p.stkBytes = rtReflectAlignUp(p.stkBytes, align)
	slotSz := rtReflectAlignUp(sz, align)
	if p.stkBytes+slotSz > unsafe.Sizeof(p.stk) {
		p.overflow = true
		return
	}
	memmove(unsafe.Add(unsafe.Pointer(&p.stk[0]), p.stkBytes), src, sz)
	p.stkBytes += slotSz
}

func rtReflectWriteLittleInt(dst unsafe.Pointer, sz uintptr, v uint64) {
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

func rtReflectCopyABITypeFromRegs(t *rtABIType, dst unsafe.Pointer, regArgs *abi.RegArgs, ireg, freg *int) {
	if t == nil || t.size == 0 {
		return
	}
	ws := unsafe.Sizeof(uintptr(0))
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Int, abi.Uint, abi.Uintptr:
		*(*uintptr)(dst) = rtReflectGetIntReg(regArgs, *ireg)
		*ireg++
	case abi.Bool, abi.Int8, abi.Uint8:
		*(*uint8)(dst) = uint8(rtReflectGetIntReg(regArgs, *ireg))
		*ireg++
	case abi.Int16, abi.Uint16:
		*(*uint16)(dst) = uint16(rtReflectGetIntReg(regArgs, *ireg))
		*ireg++
	case abi.Int32, abi.Uint32:
		*(*uint32)(dst) = uint32(rtReflectGetIntReg(regArgs, *ireg))
		*ireg++
	case abi.Int64, abi.Uint64:
		if ws == 4 {
			*(*uint32)(dst) = uint32(rtReflectGetIntReg(regArgs, *ireg))
			*ireg++
			*(*uint32)(unsafe.Add(dst, 4)) = uint32(rtReflectGetIntReg(regArgs, *ireg))
			*ireg++
		} else {
			*(*uint64)(dst) = uint64(rtReflectGetIntReg(regArgs, *ireg))
			*ireg++
		}
	case abi.Float32:
		*(*uint32)(dst) = uint32(rtReflectGetFloatReg(regArgs, *freg))
		*freg++
	case abi.Float64:
		*(*uint64)(dst) = rtReflectGetFloatReg(regArgs, *freg)
		*freg++
	case abi.Complex64:
		*(*uint32)(dst) = uint32(rtReflectGetFloatReg(regArgs, *freg))
		*freg++
		*(*uint32)(unsafe.Add(dst, 4)) = uint32(rtReflectGetFloatReg(regArgs, *freg))
		*freg++
	case abi.Complex128:
		*(*uint64)(dst) = rtReflectGetFloatReg(regArgs, *freg)
		*freg++
		*(*uint64)(unsafe.Add(dst, 8)) = rtReflectGetFloatReg(regArgs, *freg)
		*freg++
	case abi.String, abi.Interface:
		*(*uintptr)(dst) = rtReflectGetIntReg(regArgs, *ireg)
		*ireg++
		*(*uintptr)(unsafe.Add(dst, ws)) = rtReflectGetIntReg(regArgs, *ireg)
		*ireg++
	case abi.Slice:
		for j := uintptr(0); j < 3; j++ {
			*(*uintptr)(unsafe.Add(dst, j*ws)) = rtReflectGetIntReg(regArgs, *ireg)
			*ireg++
		}
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 1 {
			rtReflectCopyABITypeFromRegs(at.elem, dst, regArgs, ireg, freg)
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		for i := range st.fields {
			f := &st.fields[i]
			rtReflectCopyABITypeFromRegs(f.typ, unsafe.Add(dst, f.offset), regArgs, ireg, freg)
		}
	}
}

func rtReflectCopyABITypeToRegs(t *rtABIType, src unsafe.Pointer, regArgs *abi.RegArgs, ireg, freg *int) {
	if t == nil || t.size == 0 {
		return
	}
	ws := unsafe.Sizeof(uintptr(0))
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Int, abi.Uint, abi.Uintptr:
		rtReflectSetIntReg(regArgs, *ireg, *(*uintptr)(src))
		*ireg++
	case abi.Bool, abi.Int8, abi.Uint8:
		rtReflectSetIntReg(regArgs, *ireg, uintptr(*(*uint8)(src)))
		*ireg++
	case abi.Int16, abi.Uint16:
		rtReflectSetIntReg(regArgs, *ireg, uintptr(*(*uint16)(src)))
		*ireg++
	case abi.Int32, abi.Uint32:
		rtReflectSetIntReg(regArgs, *ireg, uintptr(*(*uint32)(src)))
		*ireg++
	case abi.Int64, abi.Uint64:
		if ws == 4 {
			rtReflectSetIntReg(regArgs, *ireg, uintptr(*(*uint32)(src)))
			*ireg++
			rtReflectSetIntReg(regArgs, *ireg, uintptr(*(*uint32)(unsafe.Add(src, 4))))
			*ireg++
		} else {
			rtReflectSetIntReg(regArgs, *ireg, uintptr(*(*uint64)(src)))
			*ireg++
		}
	case abi.Float32:
		rtReflectSetFloatReg(regArgs, *freg, uint64(*(*uint32)(src)))
		*freg++
	case abi.Float64:
		rtReflectSetFloatReg(regArgs, *freg, *(*uint64)(src))
		*freg++
	case abi.Complex64:
		rtReflectSetFloatReg(regArgs, *freg, uint64(*(*uint32)(src)))
		*freg++
		rtReflectSetFloatReg(regArgs, *freg, uint64(*(*uint32)(unsafe.Add(src, 4))))
		*freg++
	case abi.Complex128:
		rtReflectSetFloatReg(regArgs, *freg, *(*uint64)(src))
		*freg++
		rtReflectSetFloatReg(regArgs, *freg, *(*uint64)(unsafe.Add(src, 8)))
		*freg++
	case abi.String, abi.Interface:
		rtReflectSetIntReg(regArgs, *ireg, *(*uintptr)(src))
		*ireg++
		rtReflectSetIntReg(regArgs, *ireg, *(*uintptr)(unsafe.Add(src, ws)))
		*ireg++
	case abi.Slice:
		for j := uintptr(0); j < 3; j++ {
			rtReflectSetIntReg(regArgs, *ireg, *(*uintptr)(unsafe.Add(src, j*ws)))
			*ireg++
		}
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 1 {
			rtReflectCopyABITypeToRegs(at.elem, src, regArgs, ireg, freg)
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		for i := range st.fields {
			f := &st.fields[i]
			rtReflectCopyABITypeToRegs(f.typ, unsafe.Add(src, f.offset), regArgs, ireg, freg)
		}
	}
}

func (p *rtReflectPackedArgs) emitABITypeFromRegs(t *rtABIType, regArgs *abi.RegArgs, ireg, freg *int) {
	if t == nil || t.size == 0 {
		return
	}
	ws := unsafe.Sizeof(uintptr(0))
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.Bool:
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg)&1, 1)
		*ireg++
	case abi.Int8:
		p.pushInt(uintptr(int(int8(rtReflectGetIntReg(regArgs, *ireg)))), 1)
		*ireg++
	case abi.Uint8:
		p.pushInt(uintptr(uint8(rtReflectGetIntReg(regArgs, *ireg))), 1)
		*ireg++
	case abi.Int16:
		p.pushInt(uintptr(int(int16(rtReflectGetIntReg(regArgs, *ireg)))), 2)
		*ireg++
	case abi.Uint16:
		p.pushInt(uintptr(uint16(rtReflectGetIntReg(regArgs, *ireg))), 2)
		*ireg++
	case abi.Int32:
		p.pushInt(uintptr(int(int32(rtReflectGetIntReg(regArgs, *ireg)))), 4)
		*ireg++
	case abi.Uint32:
		p.pushInt(uintptr(uint32(rtReflectGetIntReg(regArgs, *ireg))), 4)
		*ireg++
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Int, abi.Uint, abi.Uintptr:
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), t.size)
		*ireg++
	case abi.Int64, abi.Uint64:
		if ws == 4 {
			p.pushInt(rtReflectGetIntReg(regArgs, *ireg), 4)
			*ireg++
			p.pushInt(rtReflectGetIntReg(regArgs, *ireg), 4)
			*ireg++
		} else {
			p.pushInt(rtReflectGetIntReg(regArgs, *ireg), 8)
			*ireg++
		}
	case abi.Float32:
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 4)
		*freg++
	case abi.Float64:
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 8)
		*freg++
	case abi.Complex64:
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 4)
		*freg++
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 4)
		*freg++
	case abi.Complex128:
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 8)
		*freg++
		p.pushFloat(rtReflectGetFloatReg(regArgs, *freg), 8)
		*freg++
	case abi.String, abi.Interface:
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), ws)
		*ireg++
		p.pushInt(rtReflectGetIntReg(regArgs, *ireg), ws)
		*ireg++
	case abi.Slice:
		for j := 0; j < 3; j++ {
			p.pushInt(rtReflectGetIntReg(regArgs, *ireg), ws)
			*ireg++
		}
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 1 {
			p.emitABITypeFromRegs(at.elem, regArgs, ireg, freg)
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		packed, tailPad := rtStructCCGoPadding(t)
		if packed {
			var curOff uintptr
			for i := range st.fields {
				f := &st.fields[i]
				for ; curOff < f.offset; curOff++ {
					p.pushInt(0, 1)
				}
				p.emitABITypeFromRegs(f.typ, regArgs, ireg, freg)
				if f.typ != nil {
					curOff = f.offset + f.typ.size
				}
			}
			for ; curOff < t.size; curOff++ {
				p.pushInt(0, 1)
			}
		} else {
			for i := range st.fields {
				p.emitABITypeFromRegs(st.fields[i].typ, regArgs, ireg, freg)
			}
			for i := uintptr(0); i < tailPad; i++ {
				p.pushInt(0, 1)
			}
		}
	}
}

func (p *rtReflectPackedArgs) emitABITypeFromMem(t *rtABIType, src unsafe.Pointer) {
	if t == nil || t.size == 0 {
		return
	}
	ws := unsafe.Sizeof(uintptr(0))
	switch abi.Kind(t.kind & abiKindMask) {
	case abi.Bool:
		p.pushInt(uintptr(*(*uint8)(src)&1), 1)
	case abi.Int8:
		p.pushInt(uintptr(int(*(*int8)(src))), 1)
	case abi.Uint8:
		p.pushInt(uintptr(*(*uint8)(src)), 1)
	case abi.Int16:
		p.pushInt(uintptr(int(*(*int16)(src))), 2)
	case abi.Uint16:
		p.pushInt(uintptr(*(*uint16)(src)), 2)
	case abi.Int32:
		p.pushInt(uintptr(int(*(*int32)(src))), 4)
	case abi.Uint32:
		p.pushInt(uintptr(*(*uint32)(src)), 4)
	case abi.Int64, abi.Uint64:
		if ws == 4 {
			p.pushInt(uintptr(*(*uint32)(src)), 4)
			p.pushInt(uintptr(*(*uint32)(unsafe.Add(src, 4))), 4)
		} else {
			p.pushInt(uintptr(*(*uint64)(src)), 8)
		}
	case abi.UnsafePointer, abi.Pointer, abi.Chan, abi.Map, abi.Func,
		abi.Int, abi.Uint, abi.Uintptr:
		p.pushInt(*(*uintptr)(src), ws)
	case abi.Float32:
		p.pushFloat(uint64(*(*uint32)(src)), 4)
	case abi.Float64:
		p.pushFloat(*(*uint64)(src), 8)
	case abi.Complex64:
		p.pushFloat(uint64(*(*uint32)(src)), 4)
		p.pushFloat(uint64(*(*uint32)(unsafe.Add(src, 4))), 4)
	case abi.Complex128:
		p.pushFloat(*(*uint64)(src), 8)
		p.pushFloat(*(*uint64)(unsafe.Add(src, 8)), 8)
	case abi.String, abi.Interface:
		p.pushInt(*(*uintptr)(src), ws)
		p.pushInt(*(*uintptr)(unsafe.Add(src, ws)), ws)
	case abi.Slice:
		p.pushInt(*(*uintptr)(src), ws)
		p.pushInt(*(*uintptr)(unsafe.Add(src, ws)), ws)
		p.pushInt(*(*uintptr)(unsafe.Add(src, 2*ws)), ws)
	case abi.Array:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.elem == nil || at.len == 0 {
			return
		}
		elemSz := at.elem.size
		for i := uintptr(0); i < at.len; i++ {
			p.emitABITypeFromMem(at.elem, unsafe.Add(src, i*elemSz))
		}
	case abi.Struct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		packed, tailPad := rtStructCCGoPadding(t)
		if packed {
			var curOff uintptr
			for i := range st.fields {
				f := &st.fields[i]
				for ; curOff < f.offset; curOff++ {
					p.pushInt(uintptr(*(*uint8)(unsafe.Add(src, curOff))), 1)
				}
				p.emitABITypeFromMem(f.typ, unsafe.Add(src, f.offset))
				if f.typ != nil {
					curOff = f.offset + f.typ.size
				}
			}
			for ; curOff < t.size; curOff++ {
				p.pushInt(uintptr(*(*uint8)(unsafe.Add(src, curOff))), 1)
			}
		} else {
			for i := range st.fields {
				f := &st.fields[i]
				p.emitABITypeFromMem(f.typ, unsafe.Add(src, f.offset))
			}
			for i := uintptr(0); i < tailPad; i++ {
				p.pushInt(0, 1)
			}
		}
	}
}

func (p *rtReflectPackedArgs) packOneABIType(t *rtABIType, goCur *rtReflectGoCursor, regArgs *abi.RegArgs, stackArgs unsafe.Pointer, stackRetOffset uint32) bool {
	onStack, stkOff, startIReg, startFReg := goCur.addArgType(t)
	if t == nil || t.size == 0 {
		return true
	}
	isIndirect := rtReflectIsLargeCCGoAggregate(t) || (p.win64 && p.nativeC && t.size > 8)
	if onStack {
		if stackArgs == nil || stkOff+t.size > uintptr(stackRetOffset) {
			return false
		}
		src := unsafe.Add(stackArgs, stkOff)
		if isIndirect {
			p.pushByVal(src, t.size)
		} else {
			p.emitABITypeFromMem(t, src)
		}
		return true
	}
	ir, fr := startIReg, startFReg
	if isIndirect {
		if p.win64 {
			off := rtReflectAlignUp(p.winScratchOff, 8)
			if off+t.size > uintptr(len(p.winScratch)) {
				p.overflow = true
				return true
			}
			dst := unsafe.Pointer(&p.winScratch[off])
			rtReflectCopyABITypeFromRegs(t, dst, regArgs, &ir, &fr)
			p.winScratchOff = off + t.size
			p.pushByVal(dst, t.size)
			return true
		}
		var tmp [160]byte
		if t.size > uintptr(len(tmp)) {
			p.overflow = true
			return true
		}
		rtReflectCopyABITypeFromRegs(t, unsafe.Pointer(&tmp[0]), regArgs, &ir, &fr)
		p.pushByVal(unsafe.Pointer(&tmp[0]), t.size)
		return true
	}
	p.emitABITypeFromRegs(t, regArgs, &ir, &fr)
	return true
}

// rtReflectUnpackSRetToGoABI unpacks an LLVM CCGo sret tuple buffer into Go's
// abi.RegArgs + stackArgs[stackRetOffset..stackArgsSize] when the exact
// *rtABIFuncType is known. Returns true if handled.
func rtReflectUnpackSRetToGoABI(ftyp *rtABIFuncType, sretBuf unsafe.Pointer, sretCap uintptr, stackArgs unsafe.Pointer, stackRetOffset, stackArgsSize uint32, regArgs *abi.RegArgs) bool {
	if ftyp == nil || sretBuf == nil {
		return false
	}
	numIn := int(ftyp.inCount)
	numOut := int(ftyp.outCount & ((1 << 15) - 1))
	if numOut == 0 {
		return true
	}
	base := rtReflectFuncParamBase(ftyp)
	explicitSRet := rtFuncUsesExplicitSRet(ftyp)
	var goOut rtReflectGoCursor
	var tupleOff uintptr
	for i := 0; i < numOut; i++ {
		t := rtReflectFuncParamAt(base, numIn+i)
		onStack, stkOff, startIReg, startFReg := goOut.addArgType(t)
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
		tupleOff = rtReflectAlignUp(tupleOff, al)
		if tupleOff+t.size > sretCap {
			rtRuntimeErrorPanic("runtime.reflectcall: stack return frame exceeds buffer capacity")
			return true
		}
		if t.size > 0 {
			src := unsafe.Add(sretBuf, tupleOff)
			if onStack {
				if stackArgs != nil && uintptr(stackRetOffset)+stkOff+t.size <= uintptr(stackArgsSize) {
					memmove(unsafe.Add(stackArgs, uintptr(stackRetOffset)+stkOff), src, t.size)
				}
			} else {
				ir, fr := startIReg, startFReg
				rtReflectCopyABITypeToRegs(t, src, regArgs, &ir, &fr)
			}
		}
		tupleOff += t.size
	}
	return true
}
