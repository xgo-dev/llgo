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
	abiTFlagNotInHeap     uint8 = 1 << 7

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
	size, ptrBytes                 uintptr
	hash                           uint32
	tflag, align, fieldAlign, kind uint8
	equal                          func(unsafe.Pointer, unsafe.Pointer) bool
	gcData                         *byte
	str, ptrToThis                 int32
}

type rtABIName struct{ bytes *byte }

type rtABIUncommonType struct {
	pkgPath int32
	mcount  uint16
	xcount  uint16
	moff    uint32
	_       uint32
}

type rtABIMethod struct{ name, mtyp, ifn, tfn int32 }

type rtABIImethod struct{ name, typ int32 }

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
	elem, slice *rtABIType
	len         uintptr
}

type rtABIChanType struct {
	rtABIType
	elem *rtABIType
	dir  int
}

type rtABIFuncType struct {
	rtABIType
	inCount, outCount uint16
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
	key, elem, group *rtABIType
	hasher           func(unsafe.Pointer, uintptr) uintptr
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

type ifaceWord struct{ tab, data unsafe.Pointer }

type efaceWord struct{ typ, data unsafe.Pointer }

// --- abi.Name & type descriptor introspection ---

//go:nosplit
func rtNameReadVarint(p *byte, off int) (int, int) {
	v := 0
	for i := 0; ; i++ {
		x := *(*byte)(unsafe.Add(unsafe.Pointer(p), off+i))
		v += int(x&0x7f) << uint(7*i)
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
	s := llgoString{ptr: (*byte)(unsafe.Add(unsafe.Pointer(n.bytes), 1+i)), len: l}
	return *(*string)(unsafe.Pointer(&s))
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
func rtNamePkgPath(n rtABIName) string {
	if n.bytes == nil || ((*n.bytes)&(1<<2)) == 0 {
		return ""
	}
	i, l := rtNameReadVarint(n.bytes, 1)
	off := 1 + i + l
	if ((*n.bytes) & (1 << 1)) != 0 {
		i2, l2 := rtNameReadVarint(n.bytes, off)
		off += i2 + l2
	}
	base := unsafe.Pointer(n.bytes)
	nameOff := int32(uint32(*(*byte)(unsafe.Add(base, off))) |
		uint32(*(*byte)(unsafe.Add(base, off+1)))<<8 |
		uint32(*(*byte)(unsafe.Add(base, off+2)))<<16 |
		uint32(*(*byte)(unsafe.Add(base, off+3)))<<24)
	if p := rtReflectResolveOff(base, nameOff); p != nil {
		return rtNameString(rtABIName{bytes: (*byte)(p)})
	}
	return ""
}

func rtTypePkgPath(t *rtABIType) string {
	if t == nil {
		return ""
	}
	if ut := rtTypeUncommon(t); ut != nil && ut.pkgPath != 0 {
		if p := rtReflectResolveOff(unsafe.Pointer(t), ut.pkgPath); p != nil {
			return rtNameString(rtABIName{bytes: (*byte)(p)})
		}
	}
	switch t.kind & abiKindMask {
	case abiKindStruct:
		return rtNameString((*rtABIStructType)(unsafe.Pointer(t)).pkgPath)
	case abiKindInterface:
		return rtNameString((*rtABIInterfaceType)(unsafe.Pointer(t)).pkgPath)
	}
	return ""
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

//go:nosplit
func rtTypeUncommon(t *rtABIType) *rtABIUncommonType {
	if t == nil || (t.tflag&abiTFlagUncommon) == 0 {
		return nil
	}
	base := unsafe.Sizeof(rtABIType{})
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
	}
	return (*rtABIUncommonType)(unsafe.Add(unsafe.Pointer(t), base))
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
	want, actual := (*rtABIType)(wantRaw), (*rtABIType)(tab)
	if isEface == 0 {
		actual = (*rtABIITab)(tab).typ
	}
	return actual == want || (actual != nil && actual.hash == want.hash && actual.size == want.size &&
		(actual.kind&abiKindMask) == (want.kind&abiKindMask) && rtTypeName(actual) == rtTypeName(want))
}

type itabCacheEntry struct {
	inter unsafe.Pointer // Atomic *rtABIInterfaceType (write-once publish for lock-free reads)
	typ   *rtABIType
	tab   unsafe.Pointer // nil caches confirmed negative assertion
}

type itabOverflowNode struct {
	inter *rtABIInterfaceType
	typ   *rtABIType
	tab   unsafe.Pointer
	next  *itabOverflowNode
}

var (
	itabCacheLock    rtMutex
	itabCache        [itabCacheSize]itabCacheEntry
	itabOverflowHead unsafe.Pointer // *itabOverflowNode, atomically published on itabCache overflow
)

//go:nosplit
func itabCacheSlot(wantInter *rtABIInterfaceType, actual *rtABIType) uintptr {
	a := uintptr(unsafe.Pointer(wantInter)) >> 4
	b := uintptr(unsafe.Pointer(actual)) >> 4
	h := a*2654435761 ^ b*2246822519
	return (h ^ (h >> 12)) & (itabCacheSize - 1)
}

//go:noinline
//go:nosplit
func itabCacheOverflowLookup(wantInter *rtABIInterfaceType, actual *rtABIType) (unsafe.Pointer, bool) {
	for cur := (*itabOverflowNode)(rtAtomicLoadPtr(&itabOverflowHead)); cur != nil; cur = cur.next {
		if cur.inter == wantInter && cur.typ == actual {
			return cur.tab, true
		}
	}
	return nil, false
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
	return itabCacheOverflowLookup(wantInter, actual)
}

//go:noinline
func itabCacheOverflowStore(wantInter *rtABIInterfaceType, actual *rtABIType, tab unsafe.Pointer) unsafe.Pointer {
	// Allocate outside itabCacheLock so itabCacheLock never nests with gcHeapLock.
	node := (*itabOverflowNode)(rtAllocZeroed(unsafe.Sizeof(itabOverflowNode{})))
	itabCacheLock.lock()
	for cur := (*itabOverflowNode)(itabOverflowHead); cur != nil; cur = cur.next {
		if cur.inter == wantInter && cur.typ == actual {
			res := cur.tab
			itabCacheLock.unlock()
			return res
		}
	}
	node.inter = wantInter
	node.typ = actual
	node.tab = tab
	node.next = (*itabOverflowNode)(itabOverflowHead)
	rtAtomicStorePtrWB(&itabOverflowHead, unsafe.Pointer(node))
	itabCacheLock.unlock()
	return tab
}

func itabCacheStore(wantInter *rtABIInterfaceType, actual *rtABIType, tab unsafe.Pointer) unsafe.Pointer {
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
				rtAtomicStorePtrWB(&e.inter, wantPtr)
			}
			itabCacheLock.unlock()
			return tab
		}
		if e.inter == wantPtr && e.typ == actual {
			res := e.tab
			itabCacheLock.unlock()
			return res
		}
	}
	for cur := (*itabOverflowNode)(itabOverflowHead); cur != nil; cur = cur.next {
		if cur.inter == wantInter && cur.typ == actual {
			res := cur.tab
			itabCacheLock.unlock()
			return res
		}
	}
	itabCacheLock.unlock()
	return itabCacheOverflowStore(wantInter, actual, tab)
}

func stripConcreteRecvSigStr(cmStr, imStr string) bool {
	if len(cmStr) < 6 || len(imStr) < 6 || cmStr[:5] != "func(" || imStr[:5] != "func(" {
		return false
	}
	depth, inQuote, escaped := 0, false, false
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
				return len(imStr) == 5+restLen && memequal(
					unsafe.Add(unsafe.Pointer(unsafe.StringData(imStr)), 5),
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
				return len(imStr) == 5+restLen && memequal(
					unsafe.Add(unsafe.Pointer(unsafe.StringData(imStr)), 5),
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
	imName, cmName := rtTypeName(imSig), rtTypeName(cmSig)
	return len(imName) > 0 && len(cmName) > 0 &&
		((imSig.hash == cmSig.hash && imName == cmName) || stripConcreteRecvSigStr(cmName, imName))
}

func findConcreteMethodFull(wantInter *rtABIInterfaceType, actual *rtABIType, ut *rtABIUncommonType, im *rtABIImethod) (fn, ctx unsafe.Pointer, isDyn bool) {
	imName := rtABIName{bytes: (*byte)(rtReflectResolveOff(unsafe.Pointer(wantInter), im.name))}
	if imName.bytes == nil {
		return nil, nil, false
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
			wantPkg := rtNamePkgPath(imName)
			if wantPkg == "" {
				wantPkg = rtNameString(wantInter.pkgPath)
			}
			actualPkg := rtNamePkgPath(cmName)
			if actualPkg == "" && ut.pkgPath != 0 {
				actualPkg = rtNameString(rtABIName{bytes: (*byte)(rtReflectResolveOff(unsafe.Pointer(actual), ut.pkgPath))})
			}
			if wantPkg != actualPkg {
				continue
			}
		}
		cmSig := (*rtABIType)(rtReflectResolveOff(unsafe.Pointer(actual), cm.mtyp))
		if !methodSigMatches(imSig, cmSig) {
			continue
		}
		return rtResolveDynMethod(unsafe.Pointer(actual), cm.ifn)
	}
	return nil, nil, false
}

func findConcreteMethod(wantInter *rtABIInterfaceType, actual *rtABIType, ut *rtABIUncommonType, im *rtABIImethod) unsafe.Pointer {
	fn, _, _ := findConcreteMethodFull(wantInter, actual, ut, im)
	return fn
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
	var stackCtxs [16]unsafe.Pointer
	hasDyn := false
	for i := 0; i < need; i++ {
		fn, ctx, isDyn := findConcreteMethodFull(wantInter, actual, ut, &wantInter.methods[i])
		if fn == nil {
			itabCacheStore(wantInter, actual, nil)
			return nil
		}
		if isDyn {
			hasDyn = true
		}
		if i < len(stackFns) {
			stackFns[i] = fn
			stackCtxs[i] = ctx
		}
	}
	ptrSz, funOff := unsafe.Sizeof(uintptr(0)), unsafe.Offsetof(rtABIITab{}.fun)
	allocSz := funOff + uintptr(need)*ptrSz
	if hasDyn {
		allocSz = funOff + 2*uintptr(need)*ptrSz
	}
	outRaw := rtAllocZeroed(allocSz)
	out := (*rtABIITab)(outRaw)
	out.inter, out.typ, out.hash = wantInter, actual, actual.hash
	for i := 0; i < need; i++ {
		var fn, ctx unsafe.Pointer
		if i < len(stackFns) {
			fn, ctx = stackFns[i], stackCtxs[i]
		} else {
			fn, ctx, _ = findConcreteMethodFull(wantInter, actual, ut, &wantInter.methods[i])
		}
		*(*unsafe.Pointer)(unsafe.Add(outRaw, funOff+uintptr(i)*ptrSz)) = fn
		if hasDyn {
			*(*unsafe.Pointer)(unsafe.Add(outRaw, funOff+uintptr(need+i)*ptrSz)) = ctx
		}
	}
	if hasDyn {
		if rtItabHasInlineFlags {
			*(*uint32)(unsafe.Add(outRaw, rtItabFlagsOffset)) = itabFlagHasCtx
		}
		if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
			gcWriteBarrierRange(outRaw, allocSz)
		}
		rtRegisterDynItab(outRaw, need)
	}
	return itabCacheStore(wantInter, actual, outRaw)
}

func rtMissingMethod(wantInter *rtABIInterfaceType, actual *rtABIType) string {
	if wantInter == nil || len(wantInter.methods) == 0 {
		return ""
	}
	ut := rtTypeUncommon(actual)
	for i := 0; i < len(wantInter.methods); i++ {
		im := &wantInter.methods[i]
		if ut == nil || findConcreteMethod(wantInter, actual, ut, im) == nil {
			return rtNameString(rtABIName{bytes: (*byte)(rtReflectResolveOff(unsafe.Pointer(wantInter), im.name))})
		}
	}
	return ""
}

// TypeAssertionError explains a failed type assertion.
type TypeAssertionError struct {
	_interface, concrete, asserted *rtABIType
	missingMethod                  string
}

func (*TypeAssertionError) RuntimeError() {}

func rtTypeDisplay(t *rtABIType, nilStr string) string {
	if t == nil {
		return nilStr
	}
	if s := rtTypeName(t); s != "" {
		return s
	}
	return "<type>"
}

func (e *TypeAssertionError) Error() string {
	inter := rtTypeDisplay(e._interface, "interface")
	as := rtTypeDisplay(e.asserted, "<nil>")
	if e.concrete == nil {
		return "interface conversion: " + inter + " is nil, not " + as
	}
	cs := rtTypeDisplay(e.concrete, "<nil>")
	if e.missingMethod == "" {
		msg := "interface conversion: " + inter + " is " + cs + ", not " + as
		if cs == as {
			if rtTypePkgPath(e.concrete) != rtTypePkgPath(e.asserted) {
				msg += " (types from different packages)"
			} else {
				msg += " (types from different scopes)"
			}
		}
		return msg
	}
	return "interface conversion: " + cs + " is not " + as + ": missing method " + e.missingMethod
}

func rtPanicTypeAssertion(interRaw, actualRaw, assertedRaw unsafe.Pointer) {
	var missing string
	if assertedRaw != nil && ((*rtABIType)(assertedRaw).kind&abiKindMask) == abiKindInterface {
		if actualRaw == nil {
			// Go's runtime.typeAssert / panicnildottype leaves _interface nil
			// for nil source -> interface target ("interface is nil, not <T>").
			interRaw = nil
		} else {
			missing = rtMissingMethod((*rtABIInterfaceType)(assertedRaw), (*rtABIType)(actualRaw))
		}
	}
	gopanic(&TypeAssertionError{
		_interface: (*rtABIType)(interRaw), concrete: (*rtABIType)(actualRaw),
		asserted: (*rtABIType)(assertedRaw), missingMethod: missing,
	})
}

var rtEmptyIfaceType = struct {
	iface rtABIInterfaceType
	name  [14]byte
}{
	iface: rtABIInterfaceType{rtABIType: rtABIType{kind: abiKindInterface, str: int32(unsafe.Sizeof(rtABIInterfaceType{}))}},
	name:  [14]byte{0, 12, 'i', 'n', 't', 'e', 'r', 'f', 'a', 'c', 'e', ' ', '{', '}'},
}

func panicAssert(wantRaw unsafe.Pointer, isEface uint8, tab unsafe.Pointer) {
	var interRaw, actualRaw unsafe.Pointer
	if isEface != 0 {
		interRaw, actualRaw = unsafe.Pointer(&rtEmptyIfaceType.iface.rtABIType), tab
	} else if tab != nil {
		it := (*rtABIITab)(tab)
		interRaw, actualRaw = unsafe.Pointer(it.inter), unsafe.Pointer(it.typ)
	}
	rtPanicTypeAssertion(interRaw, actualRaw, wantRaw)
}

func rtPanicAssertIface(srcInterRaw, wantRaw, tab unsafe.Pointer) {
	interRaw := srcInterRaw
	var actualRaw unsafe.Pointer
	if tab != nil {
		it := (*rtABIITab)(tab)
		if it.inter != nil {
			interRaw = unsafe.Pointer(it.inter)
		}
		actualRaw = unsafe.Pointer(it.typ)
	}
	rtPanicTypeAssertion(interRaw, actualRaw, wantRaw)
}

func rtPanicWrap(recvRTTI unsafe.Pointer, methPtr *byte, methLen int) {
	meth, t := unsafe.String(methPtr, methLen), (*rtABIType)(recvRTTI)
	full, pkg := rtTypeDisplay(t, "<type>"), rtTypePkgPath(t)
	short, end := full, len(full)
	for i := 0; i < len(full); i++ {
		if full[i] == '[' {
			end = i
			break
		}
	}
	for i := end - 1; i >= 0; i-- {
		if full[i] == '.' {
			short = full[i+1:]
			break
		}
	}
	prefix := short
	if pkg != "" {
		prefix = pkg + "." + short
	}
	var e any = plainError("value method " + prefix + "." + meth + " called using nil *" + short + " pointer")
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&e)))
}

// rtCheckReflectNotInHeap rejects reflection-driven Go-heap allocations of
// NotInHeap types (internal/runtime/sys.NotInHeap / runtime/cgo.Incomplete).
func rtCheckReflectNotInHeap(t *rtABIType, op string) {
	if t != nil && (t.tflag&abiTFlagNotInHeap) != 0 {
		gopanic(plainError("reflect: " + op + " of type that may not be allocated in heap"))
	}
}

// PanicNilError happens when code calls panic(nil) (Go 1.21+).
type PanicNilError struct{ _ [0]*PanicNilError }

func (*PanicNilError) Error() string { return panicNilErrorMsg }
func (*PanicNilError) RuntimeError() {}

// ehPanicNilError materializes a boxed *PanicNilError for devirtualized local
// panic(nil) sites without invoking DWARF unwinding (matching gopanic(nil)).
//
//go:nosplit
func ehPanicNilError() any {
	return new(PanicNilError)
}
