//go:build llgo

package runtime

import "unsafe"

// Pure-Go RTTI, interface assertions, dynamic itab construction with bounded
// caching, equality, and hashing matching the exact Go 1.24+ internal/abi.Type
// and abi.*Type layouts emitted by internal/reflectdata.

const (
	abiKindMask        uint8 = 0x1F
	abiKindDirectIface uint8 = 1 << 5

	abiTFlagUncommon      uint8 = 1 << 0
	abiTFlagExtraStar     uint8 = 1 << 1
	abiTFlagNamed         uint8 = 1 << 2
	abiTFlagRegularMemory uint8 = 1 << 3
	abiTFlagDirectIface   uint8 = 1 << 5

	abiKindInvalid    uint8 = 0
	abiKindFloat32    uint8 = 13
	abiKindFloat64    uint8 = 14
	abiKindComplex64  uint8 = 15
	abiKindComplex128 uint8 = 16
	abiKindArray      uint8 = 17
	abiKindChan       uint8 = 18
	abiKindFunc       uint8 = 19
	abiKindInterface  uint8 = 20
	abiKindMap        uint8 = 21
	abiKindPointer    uint8 = 22
	abiKindSlice      uint8 = 23
	abiKindString     uint8 = 24
	abiKindStruct     uint8 = 25
	abiKindUnsafePtr  uint8 = 26
	abiKindVector     uint8 = 27
)

// Exact Go 1.24+ internal/abi layouts (verified at compile time in core.go
// against GOROOT internal/abi without importing internal/abi here so
// freestanding targets remain zero-dependency).

type rtABIType struct {
	size       uintptr
	ptrBytes   uintptr
	hash       uint32
	tflag      uint8
	align      uint8
	fieldAlign uint8
	kind       uint8
	equal      func(unsafe.Pointer, unsafe.Pointer) bool
	gcData     *byte
	str        int32
	ptrToThis  int32
}

type rtABIName struct {
	bytes *byte
}

type rtABIUncommonType struct {
	pkgPath int32
	mcount  uint16
	xcount  uint16
	moff    uint32
	_       uint32
}

type rtABIMethod struct {
	name int32
	mtyp int32
	ifn  int32
	tfn  int32
}

type rtABIImethod struct {
	name int32
	typ  int32
}

type rtABIPtrType struct {
	rtABIType
	elem *rtABIType
}

type rtABISliceType struct {
	rtABIType
	elem *rtABIType
}

type rtABIArrayType struct {
	rtABIType
	elem  *rtABIType
	slice *rtABIType
	len   uintptr
}

type rtABIChanType struct {
	rtABIType
	elem *rtABIType
	dir  int
}

type rtABIFuncType struct {
	rtABIType
	inCount  uint16
	outCount uint16
}

type rtABIStructField struct {
	name   rtABIName
	typ    *rtABIType
	offset uintptr
}

type rtABIStructType struct {
	rtABIType
	pkgPath rtABIName
	fields  []rtABIStructField
}

type rtABIInterfaceType struct {
	rtABIType
	pkgPath rtABIName
	methods []rtABIImethod
}

// rtABIMapTypeHead matches the common prefix of Go 1.24-1.26 abi.SwissMapType/
// abi.MapType and Go 1.27+ abi.MapType.
type rtABIMapTypeHead struct {
	rtABIType
	key    *rtABIType
	elem   *rtABIType
	group  *rtABIType
	hasher func(unsafe.Pointer, uintptr) uintptr
}

type rtABIITab struct {
	inter *rtABIInterfaceType
	typ   *rtABIType
	hash  uint32
	fun   [1]unsafe.Pointer
}

type llgoString struct {
	ptr *byte
	len int
}

type ifaceWord struct {
	tab  unsafe.Pointer
	data unsafe.Pointer
}

type efaceWord struct {
	typ  unsafe.Pointer
	data unsafe.Pointer
}

// --- Reflect / RTTI offset resolution ---
//
// Offset encoding:
//   - off == 0: nil
//   - off > 0 && (off & (1<<30)) != 0: dynamic reflect offset registered via rtReflectAddOff
//   - off > 0 && (off & (1<<29)) != 0: indirect pointer slot at base + (off & ((1<<29)-1))
//   - otherwise: direct byte offset base + off (used for embedded abi.Name payloads)

const (
	reflectOffDynamicTag int32 = 1 << 30
	reflectOffIndexMask  int32 = reflectOffDynamicTag - 1
	reflectOffIndirTag   int32 = 1 << 29
	reflectOffIndirMask  int32 = reflectOffIndirTag - 1
)

const (
	reflectOffInitCap = 16
	reflectOffCap     = 4096
)

var (
	reflectOffLock rtMutex
	reflectOffPtrs unsafe.Pointer // *unsafe.Pointer, atomically published on grow
	reflectOffCapN int32
	reflectOffNext uint32 = 1
)

func rtReflectAddOff(ptr unsafe.Pointer) int32 {
	if ptr == nil {
		return 0
	}
	reflectOffLock.lock()
	id := int32(reflectOffNext)
	if int(id) >= reflectOffCap {
		reflectOffLock.unlock()
		return 0
	}
	table := reflectOffPtrs
	if int(id) >= int(reflectOffCapN) {
		newCap := reflectOffCapN * 2
		if newCap < reflectOffInitCap {
			newCap = reflectOffInitCap
		}
		if newCap > reflectOffCap {
			newCap = reflectOffCap
		}
		ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
		newBuf := rtAllocZeroed(uintptr(newCap) * ptrSz)
		if newBuf == nil {
			reflectOffLock.unlock()
			return 0
		}
		if table != nil && reflectOffNext > 1 {
			memmove(newBuf, table, uintptr(reflectOffNext)*ptrSz)
		}
		rtAtomicStorePtr(&reflectOffPtrs, newBuf)
		reflectOffCapN = newCap
		table = newBuf
	}
	*(*unsafe.Pointer)(unsafe.Add(table, uintptr(id)*unsafe.Sizeof(unsafe.Pointer(nil)))) = ptr
	rtAtomicStore32(&reflectOffNext, uint32(id+1))
	reflectOffLock.unlock()
	return reflectOffDynamicTag | id
}

//go:nosplit
func rtReflectResolveOff(base unsafe.Pointer, off int32) unsafe.Pointer {
	if off == 0 {
		return nil
	}
	if off > 0 && (off&reflectOffDynamicTag) != 0 {
		id := off & reflectOffIndexMask
		limit := rtAtomicLoad32(&reflectOffNext)
		table := rtAtomicLoadPtr(&reflectOffPtrs)
		if table != nil && id > 0 && uint32(id) < limit {
			return *(*unsafe.Pointer)(unsafe.Add(table, uintptr(id)*unsafe.Sizeof(unsafe.Pointer(nil))))
		}
		return nil
	}
	if base == nil {
		return nil
	}
	if off > 0 && (off&reflectOffIndirTag) != 0 {
		slotOff := off & reflectOffIndirMask
		return *(*unsafe.Pointer)(unsafe.Add(base, int(slotOff)))
	}
	return unsafe.Add(base, int(off))
}

// --- abi.Name & type descriptor introspection ---

//go:nosplit
func rtNameReadVarint(p *byte, off int) (int, int) {
	v := 0
	for i := 0; ; i++ {
		x := *(*byte)(unsafe.Add(unsafe.Pointer(p), off+i))
		v += int(x&0x7f) << (7 * i)
		if x&0x80 == 0 {
			return i + 1, v
		}
	}
}

//go:nosplit
func rtNameString(n rtABIName) string {
	if n.bytes == nil {
		return ""
	}
	i, l := rtNameReadVarint(n.bytes, 1)
	if l <= 0 {
		return ""
	}
	return unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(n.bytes), 1+i)), l)
}

//go:nosplit
func rtNameIsBlank(n rtABIName) bool {
	if n.bytes == nil {
		return false
	}
	i, l := rtNameReadVarint(n.bytes, 1)
	return l == 1 && *(*byte)(unsafe.Add(unsafe.Pointer(n.bytes), 1+i)) == '_'
}

//go:nosplit
func rtNameIsExported(n rtABIName) bool {
	return n.bytes != nil && ((*n.bytes)&(1<<0)) != 0
}

//go:nosplit
func rtTypeName(t *rtABIType) string {
	if t == nil || t.str == 0 {
		return ""
	}
	p := rtReflectResolveOff(unsafe.Pointer(t), t.str)
	if p == nil {
		return ""
	}
	s := rtNameString(rtABIName{bytes: (*byte)(p)})
	if (t.tflag&abiTFlagExtraStar) != 0 && len(s) > 0 {
		return s[1:]
	}
	return s
}

func rtTypeUncommon(t *rtABIType) *rtABIUncommonType {
	if t == nil || (t.tflag&abiTFlagUncommon) == 0 {
		return nil
	}
	var base uintptr
	switch t.kind & abiKindMask {
	case abiKindStruct:
		base = unsafe.Sizeof(rtABIStructType{})
	case abiKindPointer:
		base = unsafe.Sizeof(rtABIPtrType{})
	case abiKindFunc:
		base = unsafe.Sizeof(rtABIFuncType{})
	case abiKindSlice:
		base = unsafe.Sizeof(rtABISliceType{})
	case abiKindArray:
		base = unsafe.Sizeof(rtABIArrayType{})
	case abiKindChan:
		base = unsafe.Sizeof(rtABIChanType{})
	case abiKindMap:
		base = rtABIMapTypeSize()
	case abiKindInterface:
		base = unsafe.Sizeof(rtABIInterfaceType{})
	default:
		base = unsafe.Sizeof(rtABIType{})
	}
	return (*rtABIUncommonType)(unsafe.Add(unsafe.Pointer(t), base))
}

func convT(rtti, src unsafe.Pointer) unsafe.Pointer {
	var sz uintptr
	if rtti != nil {
		sz = (*rtABIType)(rtti).size
	}
	p := rtAllocZeroed(sz)
	if sz > 0 && src != nil {
		memmove(p, src, sz)
	}
	return p
}

//go:nosplit
func itabType(tab unsafe.Pointer) unsafe.Pointer {
	if tab == nil {
		return nil
	}
	return unsafe.Pointer((*rtABIITab)(tab).typ)
}

func assertI2TCheck(wantRaw unsafe.Pointer, isEface uint8, tab unsafe.Pointer) bool {
	if tab == nil || wantRaw == nil {
		return false
	}
	want := (*rtABIType)(wantRaw)
	var actual *rtABIType
	if isEface != 0 {
		actual = (*rtABIType)(tab)
	} else {
		actual = (*rtABIITab)(tab).typ
	}
	if actual == want {
		return true
	}
	if actual != nil && actual.hash == want.hash && actual.size == want.size &&
		(actual.kind&abiKindMask) == (want.kind&abiKindMask) &&
		rtTypeName(actual) == rtTypeName(want) {
		return true
	}
	return false
}

const itabCacheSize = 1024 // power of two

type itabCacheEntry struct {
	inter unsafe.Pointer // Atomic *rtABIInterfaceType (write-once publish for lock-free reads)
	typ   *rtABIType
	tab   unsafe.Pointer // nil caches confirmed negative assertion
}

var (
	itabCacheLock rtMutex
	itabCache     [itabCacheSize]itabCacheEntry
)

//go:nosplit
func itabCacheSlot(wantInter *rtABIInterfaceType, actual *rtABIType) uintptr {
	a := uint64(uintptr(unsafe.Pointer(wantInter)) >> 3)
	b := uint64(uintptr(unsafe.Pointer(actual)) >> 3)
	h := a*0x9e3779b97f4a7c15 ^ b*0xbf58476d1ce4e5b9
	h ^= h >> 30
	h *= 0x94d049bb133111eb
	h ^= h >> 27
	h ^= h >> 13
	return uintptr(h) & (itabCacheSize - 1)
}

//go:nosplit
func itabCacheLookup(wantInter *rtABIInterfaceType, actual *rtABIType) (unsafe.Pointer, bool) {
	h := itabCacheSlot(wantInter, actual)
	wantPtr := unsafe.Pointer(wantInter)
	for probe := uintptr(0); probe < 16; probe++ {
		e := &itabCache[(h+probe)&(itabCacheSize-1)]
		var inter unsafe.Pointer
		if rtMultiM == 0 {
			inter = e.inter
		} else {
			inter = rtAtomicLoadPtr(&e.inter)
		}
		if inter == nil {
			return nil, false
		}
		if inter == wantPtr && e.typ == actual {
			return e.tab, true
		}
	}
	return nil, false
}

//go:nosplit
func itabCacheStore(wantInter *rtABIInterfaceType, actual *rtABIType, tab unsafe.Pointer) {
	h := itabCacheSlot(wantInter, actual)
	wantPtr := unsafe.Pointer(wantInter)
	itabCacheLock.lock()
	for probe := uintptr(0); probe < 16; probe++ {
		e := &itabCache[(h+probe)&(itabCacheSize-1)]
		if e.inter == nil {
			e.typ = actual
			e.tab = tab
			if rtMultiM == 0 {
				e.inter = wantPtr
			} else {
				rtAtomicStorePtr(&e.inter, wantPtr)
			}
			itabCacheLock.unlock()
			return
		}
		if e.inter == wantPtr && e.typ == actual {
			itabCacheLock.unlock()
			return
		}
	}
	itabCacheLock.unlock()
}

func stripConcreteRecvSigStr(cmStr, imStr string) bool {
	if len(cmStr) < 6 || len(imStr) < 6 {
		return false
	}
	if cmStr[0] != 'f' || cmStr[1] != 'u' || cmStr[2] != 'n' || cmStr[3] != 'c' || cmStr[4] != '(' {
		return false
	}
	if imStr[0] != 'f' || imStr[1] != 'u' || imStr[2] != 'n' || imStr[3] != 'c' || imStr[4] != '(' {
		return false
	}
	depth := 0
	inQuote := false
	escaped := false
	for i := 5; i < len(cmStr); i++ {
		c := cmStr[i]
		if inQuote {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
		case '(', '{', '[':
			depth++
		case ')', '}', ']':
			if depth == 0 && c == ')' {
				restLen := len(cmStr) - i
				return len(imStr) == 5+restLen &&
					memequal(unsafe.Add(unsafe.Pointer(unsafe.StringData(imStr)), 5),
						unsafe.Add(unsafe.Pointer(unsafe.StringData(cmStr)), i), uintptr(restLen))
			}
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				next := i + 1
				if next < len(cmStr) && cmStr[next] == ' ' {
					next++
				}
				restLen := len(cmStr) - next
				return len(imStr) == 5+restLen &&
					memequal(unsafe.Add(unsafe.Pointer(unsafe.StringData(imStr)), 5),
						unsafe.Add(unsafe.Pointer(unsafe.StringData(cmStr)), next), uintptr(restLen))
			}
		}
	}
	return false
}

func methodSigMatches(imSig, cmSig *rtABIType) bool {
	if imSig == nil || cmSig == nil {
		return false
	}
	if imSig == cmSig {
		return true
	}
	imName := rtTypeName(imSig)
	cmName := rtTypeName(cmSig)
	if len(imName) > 0 && len(cmName) > 0 {
		if imSig.hash == cmSig.hash && imName == cmName {
			return true
		}
		if stripConcreteRecvSigStr(cmName, imName) {
			return true
		}
	}
	return false
}

func findConcreteMethod(wantInter *rtABIInterfaceType, actual *rtABIType, ut *rtABIUncommonType, im *rtABIImethod) unsafe.Pointer {
	imName := rtABIName{bytes: (*byte)(rtReflectResolveOff(unsafe.Pointer(wantInter), im.name))}
	if imName.bytes == nil {
		return nil
	}
	imNameStr := rtNameString(imName)
	imExported := rtNameIsExported(imName)
	imSig := (*rtABIType)(rtReflectResolveOff(unsafe.Pointer(wantInter), im.typ))

	have := int(ut.mcount)
	methodsBase := unsafe.Add(unsafe.Pointer(ut), uintptr(ut.moff))
	cmSz := unsafe.Sizeof(rtABIMethod{})
	for j := 0; j < have; j++ {
		cm := (*rtABIMethod)(unsafe.Add(methodsBase, uintptr(j)*cmSz))
		cmName := rtABIName{bytes: (*byte)(rtReflectResolveOff(unsafe.Pointer(actual), cm.name))}
		if cmName.bytes == nil || rtNameString(cmName) != imNameStr {
			continue
		}
		if !imExported {
			if rtNameIsExported(cmName) {
				continue
			}
			wantPkg := rtNameString(wantInter.pkgPath)
			var actualPkg string
			if ut.pkgPath != 0 {
				actualPkg = rtNameString(rtABIName{bytes: (*byte)(rtReflectResolveOff(unsafe.Pointer(actual), ut.pkgPath))})
			}
			if wantPkg != "" && actualPkg != "" && wantPkg != actualPkg {
				continue
			}
		}
		cmSig := (*rtABIType)(rtReflectResolveOff(unsafe.Pointer(actual), cm.mtyp))
		if !methodSigMatches(imSig, cmSig) {
			continue
		}
		return rtReflectResolveOff(unsafe.Pointer(actual), cm.ifn)
	}
	return nil
}

func assertI2ITab(wantInterRaw unsafe.Pointer, isEface uint8, tab unsafe.Pointer) unsafe.Pointer {
	if tab == nil || wantInterRaw == nil {
		return nil
	}
	wantInter := (*rtABIInterfaceType)(wantInterRaw)
	if isEface == 0 {
		it := (*rtABIITab)(tab)
		if it.inter == wantInter {
			return tab
		}
	}
	var actual *rtABIType
	if isEface != 0 {
		actual = (*rtABIType)(tab)
	} else {
		actual = (*rtABIITab)(tab).typ
	}
	if actual == nil {
		return nil
	}
	need := len(wantInter.methods)
	if need == 0 {
		return unsafe.Pointer(actual)
	}
	if cached, hit := itabCacheLookup(wantInter, actual); hit {
		return cached
	}
	ut := rtTypeUncommon(actual)
	if ut == nil || int(ut.mcount) < need {
		itabCacheStore(wantInter, actual, nil)
		return nil
	}

	var stackFns [16]unsafe.Pointer
	if need <= len(stackFns) {
		for i := 0; i < need; i++ {
			fn := findConcreteMethod(wantInter, actual, ut, &wantInter.methods[i])
			if fn == nil {
				itabCacheStore(wantInter, actual, nil)
				return nil
			}
			stackFns[i] = fn
		}
	} else {
		for i := 0; i < need; i++ {
			if findConcreteMethod(wantInter, actual, ut, &wantInter.methods[i]) == nil {
				itabCacheStore(wantInter, actual, nil)
				return nil
			}
		}
	}

	ptrSz := unsafe.Sizeof(uintptr(0))
	funOff := unsafe.Offsetof(rtABIITab{}.fun)
	outRaw := rtAllocZeroed(funOff + uintptr(need)*ptrSz)
	out := (*rtABIITab)(outRaw)
	out.inter = wantInter
	out.typ = actual
	out.hash = actual.hash
	if need <= len(stackFns) {
		for i := 0; i < need; i++ {
			*(*unsafe.Pointer)(unsafe.Add(outRaw, funOff+uintptr(i)*ptrSz)) = stackFns[i]
		}
	} else {
		for i := 0; i < need; i++ {
			*(*unsafe.Pointer)(unsafe.Add(outRaw, funOff+uintptr(i)*ptrSz)) = findConcreteMethod(wantInter, actual, ut, &wantInter.methods[i])
		}
	}
	itabCacheStore(wantInter, actual, outRaw)
	return outRaw
}

func panicAssert(wantRaw unsafe.Pointer, isEface uint8, tab unsafe.Pointer) {
	var interRaw, actualRaw unsafe.Pointer
	if tab != nil {
		if isEface != 0 {
			actualRaw = tab
		} else {
			it := (*rtABIITab)(tab)
			interRaw = unsafe.Pointer(it.inter)
			actualRaw = unsafe.Pointer(it.typ)
		}
	}
	rtPanicTypeAssertion(interRaw, actualRaw, wantRaw)
}

// PanicNilError happens when code calls panic(nil) (Go 1.21+).
type PanicNilError struct {
	_ [0]*PanicNilError
}

func (*PanicNilError) Error() string { return panicNilErrorMsg }
func (*PanicNilError) RuntimeError() {}
