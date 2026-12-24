//go:build llgo

package runtime

import "unsafe"

// Pure-Go RTTI, interface assertions, dynamic itab construction, equality, and
// hashing matching the exact layouts emitted by internal/reflectdata.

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
	have := int(actual.methodCount)
	if wantInter.methods == nil || actual.methods == nil || have < need {
		return nil
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	funOff := unsafe.Offsetof(llgoITab{}.fun)
	outRaw := rtAllocZeroed(funOff + uintptr(need)*ptrSz)
	out := (*llgoITab)(outRaw)
	out.inter = wantInter
	out.typ = actual
	out.hash = actual.hash

	imSz := unsafe.Sizeof(llgoIMethod{})
	cmSz := unsafe.Sizeof(llgoMethod{})
	for i := 0; i < need; i++ {
		im := (*llgoIMethod)(unsafe.Add(wantInter.methods, uintptr(i)*imSz))
		var matched unsafe.Pointer
		for j := 0; j < have; j++ {
			cm := (*llgoMethod)(unsafe.Add(actual.methods, uintptr(j)*cmSz))
			if im.name != nil && cm.name != nil && cstrEqual(im.name, cm.name) {
				matched = cm.fn
				break
			}
		}
		if matched == nil {
			return nil
		}
		*(*unsafe.Pointer)(unsafe.Add(outRaw, funOff+uintptr(i)*ptrSz)) = matched
	}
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
	for i := uintptr(0); i < sz; i++ {
		if *(*byte)(unsafe.Add(a, i)) != *(*byte)(unsafe.Add(b, i)) {
			return false
		}
	}
	return true
}

func strequal(a, b *llgoString) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil || a.len != b.len {
		return false
	}
	return a.len <= 0 || memequal(unsafe.Pointer(a.ptr), unsafe.Pointer(b.ptr), uintptr(a.len))
}

func strequalVal(xPtr unsafe.Pointer, xLen int, yPtr unsafe.Pointer, yLen int) bool {
	if xLen != yLen {
		return false
	}
	return xLen <= 0 || memequal(xPtr, yPtr, uintptr(xLen))
}

func ifaceEq(ta *llgoRType, da unsafe.Pointer, tb *llgoRType, db unsafe.Pointer) bool {
	if ta != tb {
		return false
	}
	if ta == nil {
		return true
	}
	if da == db {
		return true
	}
	if ta.equal != nil {
		return ta.equal(da, db)
	}
	return false
}

func interequal(a, b *ifaceWord) bool {
	var ta, tb *llgoRType
	if a.tab != nil {
		ta = (*llgoITab)(a.tab).typ
	}
	if b.tab != nil {
		tb = (*llgoITab)(b.tab).typ
	}
	return ifaceEq(ta, a.data, tb, b.data)
}

func nilinterequal(a, b *ifaceWord) bool {
	return ifaceEq((*llgoRType)(a.tab), a.data, (*llgoRType)(b.tab), b.data)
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

func f32hash(p *float32, seed uintptr) uintptr {
	v := *p
	if v == 0 {
		v = 0
	}
	return fnv1aHash(unsafe.Pointer(&v), 4, seed)
}

func f64hash(p *float64, seed uintptr) uintptr {
	v := *p
	if v == 0 {
		v = 0
	}
	return fnv1aHash(unsafe.Pointer(&v), 8, seed)
}

func c64hash(p *complex64, seed uintptr) uintptr {
	f := (*[2]float32)(unsafe.Pointer(p))
	return f32hash(&f[1], f32hash(&f[0], seed))
}

func c128hash(p *complex128, seed uintptr) uintptr {
	f := (*[2]float64)(unsafe.Pointer(p))
	return f64hash(&f[1], f64hash(&f[0], seed))
}

func interhash(p *ifaceWord, seed uintptr) uintptr {
	if p == nil || p.tab == nil {
		return seed
	}
	t := (*llgoITab)(p.tab).typ
	if t == nil {
		return seed
	}
	if t.hashFn != nil {
		return t.hashFn(p.data, seed^uintptr(t.hash))
	}
	return seed ^ uintptr(t.hash)
}

func nilinterhash(p *ifaceWord, seed uintptr) uintptr {
	if p == nil || p.tab == nil {
		return seed
	}
	t := (*llgoRType)(p.tab)
	if t.hashFn != nil {
		return t.hashFn(p.data, seed^uintptr(t.hash))
	}
	return seed ^ uintptr(t.hash)
}
