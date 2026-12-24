//go:build llgo

package runtime

import "unsafe"

// Pure-Go RTTI, interface assertions, dynamic itab construction with bounded
// caching, equality, and hashing matching the exact layouts emitted by
// internal/reflectdata and the GOROOT alg.go ABI signatures.

const (
	abiKindMask        uint8 = 0x1F
	abiKindDirectIface uint8 = 1 << 5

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

type llgoRType struct {
	size        uintptr
	ptrBytes    uintptr
	hash        uint32
	tflag       uint8
	align       uint8
	fieldAlign  uint8
	kind        uint8
	equal       func(unsafe.Pointer, unsafe.Pointer) bool
	hashFn      func(unsafe.Pointer, uintptr) uintptr
	gcData      unsafe.Pointer
	name        *byte
	fields      unsafe.Pointer
	methods     unsafe.Pointer
	methodCount int32
	fieldCount  int32
}

type llgoITab struct {
	inter *llgoRType
	typ   *llgoRType
	hash  uint32
	fun   [1]unsafe.Pointer
}

type llgoMethod struct {
	name *byte
	sig  *llgoRType
	fn   unsafe.Pointer
}

type llgoIMethod struct {
	name *byte
	sig  *llgoRType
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

//go:nosplit
func cstrLen(p *byte) int {
	if p == nil {
		return 0
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return n
}

//go:nosplit
func cstrEqual(a, b *byte) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	for i := 0; ; i++ {
		ca := *(*byte)(unsafe.Add(unsafe.Pointer(a), i))
		cb := *(*byte)(unsafe.Add(unsafe.Pointer(b), i))
		if ca != cb {
			return false
		}
		if ca == 0 {
			return true
		}
	}
}

//go:nosplit
func cstrString(p *byte) string {
	n := cstrLen(p)
	if n == 0 {
		return ""
	}
	return unsafe.String(p, n)
}

func convT(rtti, src unsafe.Pointer) unsafe.Pointer {
	var sz uintptr
	if rtti != nil {
		sz = (*llgoRType)(rtti).size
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
	return unsafe.Pointer((*llgoITab)(tab).typ)
}

func assertI2TCheck(wantRaw unsafe.Pointer, isEface uint8, tab unsafe.Pointer) bool {
	if tab == nil || wantRaw == nil {
		return false
	}
	want := (*llgoRType)(wantRaw)
	var actual *llgoRType
	if isEface != 0 {
		actual = (*llgoRType)(tab)
	} else {
		actual = (*llgoITab)(tab).typ
	}
	if actual == want {
		return true
	}
	if actual != nil && actual.hash == want.hash && actual.size == want.size && actual.kind == want.kind &&
		cstrEqual(actual.name, want.name) {
		return true
	}
	return false
}

const itabCacheSize = 256 // power of two

var itabCache [itabCacheSize]unsafe.Pointer

func itabCacheSlot(wantInter, actual *llgoRType) uintptr {
	return (uintptr(unsafe.Pointer(wantInter))*2654435761 ^ uintptr(unsafe.Pointer(actual))*2246822519) & (itabCacheSize - 1)
}

func itabCacheLookup(wantInter, actual *llgoRType) unsafe.Pointer {
	h := itabCacheSlot(wantInter, actual)
	for probe := uintptr(0); probe < 8; probe++ {
		p := itabCache[(h+probe)&(itabCacheSize-1)]
		if p == nil {
			return nil
		}
		it := (*llgoITab)(p)
		if it.inter == wantInter && it.typ == actual {
			return p
		}
	}
	return nil
}

func itabCacheStore(wantInter, actual *llgoRType, tab unsafe.Pointer) {
	h := itabCacheSlot(wantInter, actual)
	for probe := uintptr(0); probe < 8; probe++ {
		idx := (h + probe) & (itabCacheSize - 1)
		p := itabCache[idx]
		if p == nil {
			itabCache[idx] = tab
			return
		}
		it := (*llgoITab)(p)
		if it.inter == wantInter && it.typ == actual {
			return
		}
	}
	itabCache[h] = tab
}

func stripConcreteRecvSig(cmName, imName *byte) bool {
	if cmName == nil || imName == nil {
		return false
	}
	cmStr := cstrString(cmName)
	imStr := cstrString(imName)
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
					memequal(unsafe.Add(unsafe.Pointer(imName), 5), unsafe.Add(unsafe.Pointer(cmName), i), uintptr(restLen))
			}
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				restLen := len(cmStr) - (i + 1)
				return len(imStr) == 5+restLen &&
					memequal(unsafe.Add(unsafe.Pointer(imName), 5), unsafe.Add(unsafe.Pointer(cmName), i+1), uintptr(restLen))
			}
		}
	}
	return false
}

func methodSigMatches(imSig, cmSig *llgoRType) bool {
	if imSig == nil || cmSig == nil || imSig == cmSig {
		return true
	}
	if imSig.name != nil && cmSig.name != nil {
		if imSig.hash == cmSig.hash && cstrEqual(imSig.name, cmSig.name) {
			return true
		}
		if stripConcreteRecvSig(cmSig.name, imSig.name) {
			return true
		}
	}
	return false
}

func findConcreteMethod(actual *llgoRType, have int, im *llgoIMethod) unsafe.Pointer {
	cmSz := unsafe.Sizeof(llgoMethod{})
	for j := 0; j < have; j++ {
		cm := (*llgoMethod)(unsafe.Add(actual.methods, uintptr(j)*cmSz))
		if im.name != nil && cm.name != nil && cstrEqual(im.name, cm.name) && methodSigMatches(im.sig, cm.sig) {
			return cm.fn
		}
	}
	return nil
}

func assertI2ITab(wantInterRaw unsafe.Pointer, isEface uint8, tab unsafe.Pointer) unsafe.Pointer {
	if tab == nil || wantInterRaw == nil {
		return nil
	}
	wantInter := (*llgoRType)(wantInterRaw)
	if isEface == 0 {
		it := (*llgoITab)(tab)
		if it.inter == wantInter {
			return tab
		}
	}
	var actual *llgoRType
	if isEface != 0 {
		actual = (*llgoRType)(tab)
	} else {
		actual = (*llgoITab)(tab).typ
	}
	if actual == nil {
		return nil
	}
	need := int(wantInter.methodCount)
	if need == 0 {
		return unsafe.Pointer(actual)
	}
	if cached := itabCacheLookup(wantInter, actual); cached != nil {
		return cached
	}
	have := int(actual.methodCount)
	if wantInter.methods == nil || actual.methods == nil || have < need {
		return nil
	}

	imSz := unsafe.Sizeof(llgoIMethod{})
	var stackFns [16]unsafe.Pointer
	if need <= len(stackFns) {
		for i := 0; i < need; i++ {
			im := (*llgoIMethod)(unsafe.Add(wantInter.methods, uintptr(i)*imSz))
			fn := findConcreteMethod(actual, have, im)
			if fn == nil {
				return nil
			}
			stackFns[i] = fn
		}
	} else {
		for i := 0; i < need; i++ {
			im := (*llgoIMethod)(unsafe.Add(wantInter.methods, uintptr(i)*imSz))
			if findConcreteMethod(actual, have, im) == nil {
				return nil
			}
		}
	}

	ptrSz := unsafe.Sizeof(uintptr(0))
	funOff := unsafe.Offsetof(llgoITab{}.fun)
	outRaw := rtAllocZeroed(funOff + uintptr(need)*ptrSz)
	out := (*llgoITab)(outRaw)
	out.inter = wantInter
	out.typ = actual
	out.hash = actual.hash
	if need <= len(stackFns) {
		for i := 0; i < need; i++ {
			*(*unsafe.Pointer)(unsafe.Add(outRaw, funOff+uintptr(i)*ptrSz)) = stackFns[i]
		}
	} else {
		for i := 0; i < need; i++ {
			im := (*llgoIMethod)(unsafe.Add(wantInter.methods, uintptr(i)*imSz))
			*(*unsafe.Pointer)(unsafe.Add(outRaw, funOff+uintptr(i)*ptrSz)) = findConcreteMethod(actual, have, im)
		}
	}
	itabCacheStore(wantInter, actual, outRaw)
	return outRaw
}

func panicAssert(wantRaw unsafe.Pointer, isEface uint8, tab unsafe.Pointer) {
	var actual *llgoRType
	if tab != nil {
		if isEface != 0 {
			actual = (*llgoRType)(tab)
		} else {
			actual = (*llgoITab)(tab).typ
		}
	}
	rtFatalWrite("panic: interface conversion: interface is ")
	if actual != nil && actual.name != nil {
		rtFatalWrite(cstrString(actual.name))
	} else {
		rtFatalWrite("nil")
	}
	rtFatalWrite(", not ")
	if wantRaw != nil && (*llgoRType)(wantRaw).name != nil {
		rtFatalWrite(cstrString((*llgoRType)(wantRaw).name))
	} else {
		rtFatalWrite("<unknown>")
	}
	rtFatalWrite("\n")
	osExit(2)
}

// --- Equality ---

//go:nosplit
func memequal(a, b unsafe.Pointer, sz uintptr) bool {
	if sz == 0 || a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	const wordSize = unsafe.Sizeof(uintptr(0))
	var i uintptr
	for ; i+wordSize <= sz; i += wordSize {
		if *(*uintptr)(unsafe.Add(a, i)) != *(*uintptr)(unsafe.Add(b, i)) {
			return false
		}
	}
	for ; i < sz; i++ {
		if *(*byte)(unsafe.Add(a, i)) != *(*byte)(unsafe.Add(b, i)) {
			return false
		}
	}
	return true
}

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

func strequalVal(xPtr unsafe.Pointer, xLen int, yPtr unsafe.Pointer, yLen int) bool {
	if xLen != yLen {
		return false
	}
	return xLen <= 0 || memequal(xPtr, yPtr, uintptr(xLen))
}

//go:nosplit
func rtypeIsDirectIface(t *llgoRType) bool {
	return (t.kind&abiKindDirectIface) != 0 || (t.tflag&abiTFlagDirectIface) != 0
}

func panicUncomparable(t *llgoRType) {
	rtFatalWrite("panic: runtime error: comparing uncomparable type ")
	if t != nil && t.name != nil {
		rtFatalWrite(cstrString(t.name))
	} else {
		rtFatalWrite("<unknown>")
	}
	rtFatalWrite("\n")
	osExit(2)
}

func panicUnhashable(t *llgoRType) {
	rtFatalWrite("panic: runtime error: hash of unhashable type ")
	if t != nil && t.name != nil {
		rtFatalWrite(cstrString(t.name))
	} else {
		rtFatalWrite("<unknown>")
	}
	rtFatalWrite("\n")
	osExit(2)
}

func ifaceEq(ta *llgoRType, da unsafe.Pointer, tb *llgoRType, db unsafe.Pointer) bool {
	if ta != tb {
		return false
	}
	if ta == nil {
		return true
	}
	direct := rtypeIsDirectIface(ta)
	if ta.equal != nil {
		if direct {
			return da == db
		}
		return ta.equal(da, db)
	}
	kind := ta.kind & abiKindMask
	switch kind {
	case abiKindSlice, abiKindMap, abiKindFunc, abiKindInvalid:
		panicUncomparable(ta)
	case abiKindPointer, abiKindChan, abiKindUnsafePtr:
		return da == db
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
	var ta, tb *llgoRType
	if x.tab != nil {
		ta = (*llgoITab)(x.tab).typ
	}
	if y.tab != nil {
		tb = (*llgoITab)(y.tab).typ
	}
	return ifaceEq(ta, x.data, tb, y.data)
}

func nilinterequal(a, b unsafe.Pointer) bool {
	x := (*ifaceWord)(a)
	y := (*ifaceWord)(b)
	return ifaceEq((*llgoRType)(x.tab), x.data, (*llgoRType)(y.tab), y.data)
}

func interequalVal(xTab, xData, yTab, yData unsafe.Pointer) bool {
	var ta, tb *llgoRType
	if xTab != nil {
		ta = (*llgoITab)(xTab).typ
	}
	if yTab != nil {
		tb = (*llgoITab)(yTab).typ
	}
	return ifaceEq(ta, xData, tb, yData)
}

func nilinterequalVal(xTyp, xData, yTyp, yData unsafe.Pointer) bool {
	return ifaceEq((*llgoRType)(xTyp), xData, (*llgoRType)(yTyp), yData)
}

// --- Pure-Go FNV-1a Hashing ---

//go:nosplit
func fnv1aHash(p unsafe.Pointer, n uintptr, seed uintptr) uintptr {
	h := uint64(seed) ^ 14695981039346656037
	for i := uintptr(0); i < n; i++ {
		h ^= uint64(*(*byte)(unsafe.Add(p, i)))
		h *= 1099511628211
	}
	return uintptr(h)
}

var nanHashSeq uint64 = 0x9e3779b97f4a7c15

func nextNaNHash(seed uintptr) uintptr {
	x := nanHashSeq
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	nanHashSeq = x
	return seed ^ uintptr(x*0x2545f4914f6cdd1d)
}

func f32hash(p unsafe.Pointer, seed uintptr) uintptr {
	v := *(*float32)(p)
	if v == 0 {
		v = 0
		return fnv1aHash(unsafe.Pointer(&v), 4, seed)
	}
	if v != v {
		return nextNaNHash(seed)
	}
	return fnv1aHash(p, 4, seed)
}

func f64hash(p unsafe.Pointer, seed uintptr) uintptr {
	v := *(*float64)(p)
	if v == 0 {
		v = 0
		return fnv1aHash(unsafe.Pointer(&v), 8, seed)
	}
	if v != v {
		return nextNaNHash(seed)
	}
	return fnv1aHash(p, 8, seed)
}

func c64hash(p unsafe.Pointer, seed uintptr) uintptr {
	f := (*[2]float32)(p)
	return f32hash(unsafe.Pointer(&f[1]), f32hash(unsafe.Pointer(&f[0]), seed))
}

func c128hash(p unsafe.Pointer, seed uintptr) uintptr {
	f := (*[2]float64)(p)
	return f64hash(unsafe.Pointer(&f[1]), f64hash(unsafe.Pointer(&f[0]), seed))
}

func ifaceHashValue(t *llgoRType, data unsafe.Pointer, seed uintptr) uintptr {
	if t == nil {
		return seed
	}
	direct := rtypeIsDirectIface(t)
	s := seed ^ uintptr(t.hash)
	if t.hashFn != nil {
		if direct {
			v := data
			return t.hashFn(unsafe.Pointer(&v), s)
		}
		return t.hashFn(data, s)
	}
	kind := t.kind & abiKindMask
	switch kind {
	case abiKindSlice, abiKindMap, abiKindFunc, abiKindInvalid:
		panicUnhashable(t)
	case abiKindPointer, abiKindChan, abiKindUnsafePtr:
		v := data
		return fnv1aHash(unsafe.Pointer(&v), unsafe.Sizeof(v), s)
	case abiKindFloat32:
		return f32hash(data, s)
	case abiKindFloat64:
		return f64hash(data, s)
	case abiKindComplex64:
		return c64hash(data, s)
	case abiKindComplex128:
		return c128hash(data, s)
	case abiKindString:
		st := (*llgoString)(data)
		if st == nil || st.len <= 0 {
			return fnv1aHash(nil, 0, s)
		}
		return fnv1aHash(unsafe.Pointer(st.ptr), uintptr(st.len), s)
	}
	if t.tflag&abiTFlagRegularMemory != 0 {
		if direct {
			v := data
			return fnv1aHash(unsafe.Pointer(&v), unsafe.Sizeof(v), s)
		}
		return fnv1aHash(data, t.size, s)
	}
	if t.equal == nil {
		panicUnhashable(t)
	}
	return s
}

func interhash(p unsafe.Pointer, seed uintptr) uintptr {
	if p == nil {
		return seed
	}
	a := (*ifaceWord)(p)
	if a.tab == nil {
		return seed
	}
	t := (*llgoITab)(a.tab).typ
	return ifaceHashValue(t, a.data, seed)
}

//go:linkname nilinterhash runtime.nilinterhash
func nilinterhash(p unsafe.Pointer, seed uintptr) uintptr {
	if p == nil {
		return seed
	}
	a := (*ifaceWord)(p)
	if a.tab == nil {
		return seed
	}
	return ifaceHashValue((*llgoRType)(a.tab), a.data, seed)
}
