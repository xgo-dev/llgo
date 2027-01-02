//go:build llgo

package runtime

import "unsafe"

// Pure-Go equality and structural hashing routines matching GOROOT runtime/alg.go
// and internal/reflectdata *funcval calling conventions.

// indexByte scans n bytes starting at p for byte c using 8-byte SWAR word
// probes (zero libc dependency, portable across all little-endian targets).
//
//go:nosplit
func indexByte(p unsafe.Pointer, n int, c byte) int {
	if n <= 0 || p == nil {
		return -1
	}
	un := uintptr(n)
	var i uintptr
	if un >= 8 && (unsafe.Sizeof(uintptr(0)) == 8 || (uintptr(p)&7) == 0) {
		mask := uint64(c) * 0x0101010101010101
		for ; i+8 <= un; i += 8 {
			x := *(*uint64)(unsafe.Add(p, i)) ^ mask
			hasZero := (x - 0x0101010101010101) &^ x & 0x8080808080808080
			if hasZero != 0 {
				return int(i) + int(gcTrailingZeros64(hasZero)>>3)
			}
		}
	}
	for ; i < un; i++ {
		if *(*byte)(unsafe.Add(p, i)) == c {
			return int(i)
		}
	}
	return -1
}

//go:nosplit
func memequal(a, b unsafe.Pointer, sz uintptr) bool {
	if sz == 0 || a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if unsafe.Sizeof(uintptr(0)) < 8 {
		// Strict-alignment 32-bit/16-bit targets (Cortex-M0/M3/M4, RV32, AVR)
		// fault on unaligned LDRD (uint64) or multi-byte loads.
		var i uintptr
		if unsafe.Sizeof(uintptr(0)) == 4 && ((uintptr(a)|uintptr(b))&3) == 0 {
			for ; i+4 <= sz; i += 4 {
				if *(*uint32)(unsafe.Add(a, i)) != *(*uint32)(unsafe.Add(b, i)) {
					return false
				}
			}
		}
		for ; i < sz; i++ {
			if *(*byte)(unsafe.Add(a, i)) != *(*byte)(unsafe.Add(b, i)) {
				return false
			}
		}
		return true
	}
	if sz <= 16 {
		if sz >= 8 {
			return *(*uint64)(a) == *(*uint64)(b) &&
				*(*uint64)(unsafe.Add(a, sz-8)) == *(*uint64)(unsafe.Add(b, sz-8))
		}
		if sz >= 4 {
			return *(*uint32)(a) == *(*uint32)(b) &&
				*(*uint32)(unsafe.Add(a, sz-4)) == *(*uint32)(unsafe.Add(b, sz-4))
		}
		if sz >= 2 {
			return *(*uint16)(a) == *(*uint16)(b) &&
				*(*byte)(unsafe.Add(a, sz-1)) == *(*byte)(unsafe.Add(b, sz-1))
		}
		return *(*byte)(a) == *(*byte)(b)
	}
	const wordSize = unsafe.Sizeof(uintptr(0))
	var i uintptr
	for ; i+wordSize <= sz; i += wordSize {
		if *(*uintptr)(unsafe.Add(a, i)) != *(*uintptr)(unsafe.Add(b, i)) {
			return false
		}
	}
	return *(*uint64)(unsafe.Add(a, sz-8)) == *(*uint64)(unsafe.Add(b, sz-8))
}

//go:nosplit
func strequal(a, b unsafe.Pointer) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	sa := (*llgoString)(a)
	sb := (*llgoString)(b)
	if sa.len != sb.len {
		return false
	}
	return sa.len <= 0 || memequal(unsafe.Pointer(sa.ptr), unsafe.Pointer(sb.ptr), uintptr(sa.len))
}

//go:nosplit
func strequalVal(xPtr unsafe.Pointer, xLen int, yPtr unsafe.Pointer, yLen int) bool {
	if xLen != yLen {
		return false
	}
	return xLen <= 0 || memequal(xPtr, yPtr, uintptr(xLen))
}

//go:nosplit
func rtypeIsDirectIface(t *rtABIType) bool {
	return (t.kind&abiKindDirectIface) != 0 || (t.tflag&abiTFlagDirectIface) != 0
}

func rtABIKindName(k uint8) string {
	switch k {
	case abiKindSlice:
		return "slice"
	case abiKindMap:
		return "map"
	case abiKindFunc:
		return "func"
	case abiKindArray:
		return "array"
	case abiKindStruct:
		return "struct"
	case abiKindInterface:
		return "interface"
	default:
		return "invalid"
	}
}

func rtABITypeDesc(t *rtABIType) string {
	if t != nil {
		if s := rtTypeName(t); s != "" {
			return s
		}
		return rtABIKindName(t.kind & abiKindMask)
	}
	return "<unknown>"
}

//go:noinline
func panicUncomparable(t *rtABIType) {
	rtRuntimeErrorPanic("comparing uncomparable type " + rtABITypeDesc(t))
}

//go:noinline
func panicUnhashable(t *rtABIType) {
	rtRuntimeErrorPanic("hash of unhashable type " + rtABITypeDesc(t))
}

func ifaceEq(ta *rtABIType, da unsafe.Pointer, tb *rtABIType, db unsafe.Pointer) bool {
	if ta != tb {
		return false
	}
	if ta == nil {
		return true
	}
	kind := ta.kind & abiKindMask
	if (kind == abiKindPointer && rtypeIsDirectIface(ta)) || kind == abiKindChan || kind == abiKindUnsafePtr {
		return da == db
	}
	direct := rtypeIsDirectIface(ta)
	if (ta.tflag & abiTFlagRegularMemory) != 0 {
		if direct {
			return da == db
		}
		if da == db {
			return true
		}
		if unsafe.Sizeof(uintptr(0)) == 8 && da != nil && db != nil {
			if ta.size == 8 {
				return *(*uint64)(da) == *(*uint64)(db)
			}
			if ta.size == 16 {
				return *(*uint64)(da) == *(*uint64)(db) &&
					*(*uint64)(unsafe.Add(da, 8)) == *(*uint64)(unsafe.Add(db, 8))
			}
		}
		return memequal(da, db, ta.size)
	}
	if ta.equal != nil {
		if direct {
			return da == db
		}
		return ta.equal(da, db)
	}
	switch kind {
	case abiKindSlice, abiKindMap, abiKindFunc, abiKindInvalid:
		panicUncomparable(ta)
	case abiKindFloat32:
		return da != nil && db != nil && *(*float32)(da) == *(*float32)(db)
	case abiKindFloat64:
		return da != nil && db != nil && *(*float64)(da) == *(*float64)(db)
	case abiKindComplex64:
		if da == nil || db == nil {
			return false
		}
		ca := (*[2]float32)(da)
		cb := (*[2]float32)(db)
		return ca[0] == cb[0] && ca[1] == cb[1]
	case abiKindComplex128:
		if da == nil || db == nil {
			return false
		}
		ca := (*[2]float64)(da)
		cb := (*[2]float64)(db)
		return ca[0] == cb[0] && ca[1] == cb[1]
	case abiKindString:
		return strequal(da, db)
	}
	if ta.tflag&abiTFlagRegularMemory != 0 {
		if direct {
			return da == db
		}
		return da == db || memequal(da, db, ta.size)
	}
	panicUncomparable(ta)
	return false
}

func interequal(a, b unsafe.Pointer) bool {
	x := (*ifaceWord)(a)
	y := (*ifaceWord)(b)
	var ta, tb *rtABIType
	if x.tab != nil {
		ta = (*rtABIITab)(x.tab).typ
	}
	if y.tab != nil {
		tb = (*rtABIITab)(y.tab).typ
	}
	return ifaceEq(ta, x.data, tb, y.data)
}

func nilinterequal(a, b unsafe.Pointer) bool {
	x := (*ifaceWord)(a)
	y := (*ifaceWord)(b)
	if x.tab != y.tab {
		return false
	}
	t := (*rtABIType)(x.tab)
	if t == nil {
		return true
	}
	if k := t.kind & abiKindMask; (k == abiKindPointer && rtypeIsDirectIface(t)) || k == abiKindChan || k == abiKindUnsafePtr {
		return x.data == y.data
	}
	return ifaceEq(t, x.data, t, y.data)
}

func interequalVal(xTab, xData, yTab, yData unsafe.Pointer) bool {
	var ta, tb *rtABIType
	if xTab != nil {
		ta = (*rtABIITab)(xTab).typ
	}
	if yTab != nil {
		tb = (*rtABIITab)(yTab).typ
	}
	return ifaceEq(ta, xData, tb, yData)
}

func nilinterequalVal(xTyp, xData, yTyp, yData unsafe.Pointer) bool {
	if xTyp != yTyp {
		return false
	}
	t := (*rtABIType)(xTyp)
	if t == nil {
		return true
	}
	if k := t.kind & abiKindMask; (k == abiKindPointer && rtypeIsDirectIface(t)) || k == abiKindChan || k == abiKindUnsafePtr {
		return xData == yData
	}
	return ifaceEq(t, xData, t, yData)
}

// --- Pure-Go Structural Type Hashing (wyHash-backed) ---

var (
	rtZeroF32 float32
	rtZeroF64 float64
)

func nextNaNHash(seed uintptr) uintptr {
	x := uint64(rtFastrand()) | (uint64(rtFastrand()) << 32)
	return wyFinish(uint64(seed) ^ x)
}

func f32hash(p unsafe.Pointer, seed uintptr) uintptr {
	v := *(*float32)(p)
	if v == 0 {
		return wyHash32(unsafe.Pointer(&rtZeroF32), seed)
	}
	if v != v {
		return nextNaNHash(seed)
	}
	return wyHash32(p, seed)
}

func f64hash(p unsafe.Pointer, seed uintptr) uintptr {
	v := *(*float64)(p)
	if v == 0 {
		return wyHash64(unsafe.Pointer(&rtZeroF64), seed)
	}
	if v != v {
		return nextNaNHash(seed)
	}
	return wyHash64(p, seed)
}

func c64hash(p unsafe.Pointer, seed uintptr) uintptr {
	return f32hash(unsafe.Add(p, unsafe.Sizeof(float32(0))), f32hash(p, seed))
}

func c128hash(p unsafe.Pointer, seed uintptr) uintptr {
	return f64hash(unsafe.Add(p, unsafe.Sizeof(float64(0))), f64hash(p, seed))
}

func rtHashRegular(p unsafe.Pointer, size, h uintptr) uintptr {
	if p == nil || size == 0 {
		return trimHash(h)
	}
	switch size {
	case 4:
		return memhash32(p, h)
	case 8:
		return memhash64(p, h)
	default:
		return memhash(p, h, size)
	}
}

// rtTypeHash mirrors GOROOT runtime/alg.go:typehash using genuine abi.*Type
// metadata for structs, arrays, interfaces, strings, floats, and regular memory.
func rtTypeHash(t *rtABIType, p unsafe.Pointer, h uintptr) uintptr {
	if t == nil {
		return trimHash(h)
	}
	if t.tflag&abiTFlagRegularMemory != 0 {
		return rtHashRegular(p, t.size, h)
	}
	switch t.kind & abiKindMask {
	case 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12,
		abiKindPointer, abiKindChan, abiKindUnsafePtr:
		return rtHashRegular(p, t.size, h)
	case abiKindFloat32:
		return f32hash(p, h)
	case abiKindFloat64:
		return f64hash(p, h)
	case abiKindComplex64:
		return c64hash(p, h)
	case abiKindComplex128:
		return c128hash(p, h)
	case abiKindString:
		return strhash(p, h)
	case abiKindInterface:
		it := (*rtABIInterfaceType)(unsafe.Pointer(t))
		if len(it.methods) == 0 {
			return nilinterhash(p, h)
		}
		return interhash(p, h)
	case abiKindArray:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.elem == nil {
			panicUnhashable(t)
			return 0
		}
		for i := uintptr(0); i < at.len; i++ {
			h = rtTypeHash(at.elem, unsafe.Add(p, i*at.elem.size), h)
		}
		return trimHash(h)
	case abiKindStruct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		for i := range st.fields {
			f := &st.fields[i]
			if rtNameIsBlank(f.name) || f.typ == nil {
				continue
			}
			h = rtTypeHash(f.typ, unsafe.Add(p, f.offset), h)
		}
		return trimHash(h)
	default:
		panicUnhashable(t)
		return 0
	}
}

func ifaceHashValue(t *rtABIType, data unsafe.Pointer, seed uintptr) uintptr {
	if t == nil {
		return trimHash(seed)
	}
	if (t.tflag & abiTFlagRegularMemory) != 0 {
		s := seed ^ uintptr(t.hash)
		if rtypeIsDirectIface(t) {
			u := uint64(uintptr(data))
			return wyFinish(wyMix(u^0xa0761d6478bd642f, uint64(s)^0xe7037ed1a0b428db))
		}
		if t.size == 8 && data != nil {
			return memhash64(data, s)
		}
		return rtHashRegular(data, t.size, s)
	}
	kind := t.kind & abiKindMask
	if (kind == abiKindPointer && rtypeIsDirectIface(t)) || kind == abiKindChan || kind == abiKindUnsafePtr {
		u := uint64(uintptr(data))
		return wyFinish(wyMix(u^0xa0761d6478bd642f, uint64(seed^uintptr(t.hash))^0xe7037ed1a0b428db))
	}
	if kind == abiKindSlice || kind == abiKindMap || kind == abiKindFunc || kind == abiKindInvalid {
		panicUnhashable(t)
	}
	if (kind == abiKindStruct || kind == abiKindArray || kind == abiKindVector) &&
		t.equal == nil && (t.tflag&abiTFlagRegularMemory) == 0 {
		panicUnhashable(t)
	}
	s := seed ^ uintptr(t.hash)
	if rtypeIsDirectIface(t) {
		// Direct-iface values are pointer-sized words; hash the word value directly
		// without taking the address of a local (avoiding heap escape).
		u := uint64(uintptr(data))
		return wyFinish(wyMix(u^0xa0761d6478bd642f, uint64(s)^0xe7037ed1a0b428db))
	}
	return rtTypeHash(t, data, s)
}

func interhash(p unsafe.Pointer, seed uintptr) uintptr {
	if p == nil {
		return trimHash(seed)
	}
	a := (*ifaceWord)(p)
	if a.tab == nil {
		return trimHash(seed)
	}
	t := (*rtABIITab)(a.tab).typ
	if t == nil {
		return trimHash(seed)
	}
	if k := t.kind & abiKindMask; (k == abiKindPointer && rtypeIsDirectIface(t)) || k == abiKindChan || k == abiKindUnsafePtr {
		u := uint64(uintptr(a.data))
		return wyFinish(wyMix(u^0xa0761d6478bd642f, uint64(seed^uintptr(t.hash))^0xe7037ed1a0b428db))
	}
	return ifaceHashValue(t, a.data, seed)
}

//go:linkname nilinterhash runtime.nilinterhash
func nilinterhash(p unsafe.Pointer, seed uintptr) uintptr {
	if p == nil {
		return trimHash(seed)
	}
	a := (*ifaceWord)(p)
	t := (*rtABIType)(a.tab)
	if t == nil {
		return trimHash(seed)
	}
	if (t.tflag & abiTFlagRegularMemory) != 0 {
		s := seed ^ uintptr(t.hash)
		if rtypeIsDirectIface(t) {
			u := uint64(uintptr(a.data))
			return wyFinish(wyMix(u^0xa0761d6478bd642f, uint64(s)^0xe7037ed1a0b428db))
		}
		if t.size == 8 && a.data != nil {
			return memhash64(a.data, s)
		}
		return rtHashRegular(a.data, t.size, s)
	}
	if k := t.kind & abiKindMask; (k == abiKindPointer && rtypeIsDirectIface(t)) || k == abiKindChan || k == abiKindUnsafePtr {
		u := uint64(uintptr(a.data))
		return wyFinish(wyMix(u^0xa0761d6478bd642f, uint64(seed^uintptr(t.hash))^0xe7037ed1a0b428db))
	}
	return ifaceHashValue(t, a.data, seed)
}
