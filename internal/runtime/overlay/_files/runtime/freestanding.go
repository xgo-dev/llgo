//go:build llgo && freestanding

package runtime

import "unsafe"

// rtNotInHeap is the zero-dependency freestanding companion for
// internal/runtime/sys.NotInHeap, recognized identically by the compiler so
// bare-metal and freestanding runtime builds keep zero stdlib imports.
type rtNotInHeap struct{}

// Freestanding zero-dependency companion for WebAssembly (wasip1/js) and
// embedded targets. Reuses alloc.go, sched.go, iface.go, slice_str_print.go,
// chan_sync_time.go, and os_wasip1.go / os_freestanding_other.go directly.

const Compiler = "gc"

func Version() string { return defaultGoVersion }
func GOROOT() string  { return defaultGOROOT }

// Error identifies a run time error.
type Error interface {
	error
	RuntimeError()
}

type plainError string

func (e plainError) RuntimeError() {}
func (e plainError) Error() string { return string(e) }

type errorString string

func (e errorString) RuntimeError() {}
func (e errorString) Error() string { return "runtime error: " + string(e) }

//go:nosplit
func rtWasmMemoryGrow(delta int32) int32 { _ = delta; return -1 }

func rtRuntimeErrorPanic(msg string) {
	var e any = errorString(msg)
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&e)))
}

func rtRangeFuncPanic(code int) {
	switch code {
	case 1:
		gopanic(errorString("range function continued iteration after function for loop body returned false"))
	case 2:
		gopanic(errorString("range function continued iteration after loop body panic"))
	case 4:
		gopanic(errorString("range function recovered a loop body panic and did not resume panicking"))
	default:
		gopanic(errorString("range function continued iteration after whole loop exit"))
	}
}

func memhash(p unsafe.Pointer, seed, sz uintptr) uintptr {
	return wyHash(p, sz, seed)
}

func memhash32(p unsafe.Pointer, seed uintptr) uintptr {
	return wyHash32(p, seed)
}

func memhash64(p unsafe.Pointer, seed uintptr) uintptr {
	return wyHash64(p, seed)
}

func strhash(a unsafe.Pointer, seed uintptr) uintptr {
	if a == nil {
		return wyHash(nil, 0, seed)
	}
	s := (*llgoString)(a)
	if s.len <= 0 {
		return wyHash(nil, 0, seed)
	}
	return wyHash(unsafe.Pointer(s.ptr), uintptr(s.len), seed)
}

func decoderune(s string, k int) (rune, int) {
	var next int
	r := decoderuneAt(unsafe.Pointer(unsafe.StringData(s)), len(s), k, &next)
	return r, next
}

// Standalone pure-Go map implementation for freestanding targets (no
// internal/runtime/maps dependency). Reads key/elem sizes, kinds, and equality
// from the LLGo map RTTI descriptor emitted by internal/reflectdata.

//go:nosplit
func rtABIMapTypeSize() uintptr {
	cs := unsafe.Sizeof(rtABIType{})
	ws := unsafe.Sizeof(uintptr(0))
	if len(defaultGoVersion) >= 6 && defaultGoVersion[0] == 'g' && defaultGoVersion[1] == 'o' &&
		defaultGoVersion[2] == '1' && defaultGoVersion[3] == '.' && defaultGoVersion[4] == '2' &&
		defaultGoVersion[5] >= '4' && defaultGoVersion[5] <= '6' {
		return (cs + 7*ws + 4 + ws - 1) &^ (ws - 1)
	}
	return (cs + 10*ws + 4 + ws - 1) &^ (ws - 1)
}

type fsMap struct {
	count    int
	keySize  uintptr
	elemSize uintptr
	keyEq    func(unsafe.Pointer, unsafe.Pointer) bool
	keyType  *rtABIType
	keyKind  uint8
	cap      int
	keys     unsafe.Pointer
	elems    unsafe.Pointer
	used     unsafe.Pointer
}

type fsMapIter struct {
	key  unsafe.Pointer
	elem unsafe.Pointer
	typ  unsafe.Pointer
	m    *fsMap
	idx  int
}

func fsZeroElem(elemSize uintptr) unsafe.Pointer {
	if elemSize <= uintptr(len(fsZeroVal)) {
		return unsafe.Pointer(&fsZeroVal[0])
	}
	return rtAllocZeroed(elemSize)
}

func fsMapSizes(t unsafe.Pointer) (keySize, elemSize uintptr, keyEq func(unsafe.Pointer, unsafe.Pointer) bool, keyKind uint8, keyType *rtABIType) {
	wordSz := unsafe.Sizeof(uintptr(0))
	if t != nil {
		mt := (*rtABIMapTypeHead)(t)
		if (mt.kind&abiKindMask) == abiKindMap && mt.key != nil && mt.elem != nil {
			return mt.key.size, mt.elem.size, mt.key.equal, mt.key.kind & abiKindMask, mt.key
		}
	}
	return wordSz, wordSz, nil, 0, nil
}

func fsAllocArray(elemSize uintptr, count int) unsafe.Pointer {
	if elemSize == 0 || count <= 0 {
		return nil
	}
	if uintptr(count) > (^uintptr(0))/elemSize {
		rtFatalWrite("llgo runtime: map allocation overflow\n")
		osExit(2)
	}
	return gcAlloc(elemSize*uintptr(count), nil)
}

func fsKeyEqual(mp *fsMap, a, b unsafe.Pointer) bool {
	if mp.keyEq != nil {
		return mp.keyEq(a, b)
	}
	switch mp.keyKind {
	case abiKindString:
		return strequal(a, b)
	case abiKindFloat32:
		return *(*float32)(a) == *(*float32)(b)
	case abiKindFloat64:
		return *(*float64)(a) == *(*float64)(b)
	case abiKindComplex64:
		ca := (*[2]float32)(a)
		cb := (*[2]float32)(b)
		return ca[0] == cb[0] && ca[1] == cb[1]
	case abiKindComplex128:
		ca := (*[2]float64)(a)
		cb := (*[2]float64)(b)
		return ca[0] == cb[0] && ca[1] == cb[1]
	case abiKindInterface:
		if mp.keyType != nil && len((*rtABIInterfaceType)(unsafe.Pointer(mp.keyType)).methods) == 0 {
			return nilinterequal(a, b)
		}
		return interequal(a, b)
	}
	return memequal(a, b, mp.keySize)
}

func fsSlotKey(mp *fsMap, idx int) unsafe.Pointer {
	if mp.keySize == 0 || mp.keys == nil {
		return unsafe.Pointer(&fsZeroVal[0])
	}
	return unsafe.Add(mp.keys, uintptr(idx)*mp.keySize)
}

func fsSlotElem(mp *fsMap, idx int) unsafe.Pointer {
	if mp.elemSize == 0 || mp.elems == nil {
		return unsafe.Pointer(&fsZeroVal[0])
	}
	return unsafe.Add(mp.elems, uintptr(idx)*mp.elemSize)
}

func fsGrowMap(mp *fsMap) int {
	const maxInt = int(^uint(0) >> 1)
	newCap := 8
	if mp.cap >= 4 {
		if mp.cap > maxInt/2 {
			rtFatalWrite("llgo runtime: map capacity overflow\n")
			osExit(2)
		}
		newCap = mp.cap * 2
	}
	nk := fsAllocArray(mp.keySize, newCap)
	ne := fsAllocArray(mp.elemSize, newCap)
	nu := fsAllocArray(1, newCap)
	if mp.cap > 0 {
		if mp.keySize > 0 && mp.keys != nil {
			memmove(nk, mp.keys, mp.keySize*uintptr(mp.cap))
		}
		if mp.elemSize > 0 && mp.elems != nil {
			memmove(ne, mp.elems, mp.elemSize*uintptr(mp.cap))
		}
		if mp.used != nil {
			memmove(nu, mp.used, uintptr(mp.cap))
		}
	}
	freeIdx := mp.cap
	mp.keys, mp.elems, mp.used, mp.cap = nk, ne, nu, newCap
	return freeIdx
}

func makemap(t unsafe.Pointer, hint int, m unsafe.Pointer) unsafe.Pointer {
	_ = m
	mp := (*fsMap)(gcAlloc(unsafe.Sizeof(fsMap{}), nil))
	mp.keySize, mp.elemSize, mp.keyEq, mp.keyKind, mp.keyType = fsMapSizes(t)
	c := 8
	if hint > c {
		c = hint
	}
	mp.cap = c
	mp.keys = fsAllocArray(mp.keySize, c)
	mp.elems = fsAllocArray(mp.elemSize, c)
	mp.used = fsAllocArray(1, c)
	return unsafe.Pointer(mp)
}

// fsCheckMapKey checks for unhashable dynamic keys inside interface, array, or
// struct map keys even on nil or empty maps (matching Go issue 23734).
func fsCheckMapKey(t, key unsafe.Pointer) {
	if t == nil || key == nil {
		return
	}
	mt := (*rtABIMapTypeHead)(t)
	if (mt.kind&abiKindMask) != abiKindMap || mt.key == nil {
		return
	}
	if (mt.key.tflag & abiTFlagRegularMemory) != 0 {
		return
	}
	fsCheckMapKeyType(mt.key, key)
}

func fsCheckMapKeyType(t *rtABIType, p unsafe.Pointer) {
	if t == nil || (t.tflag&abiTFlagRegularMemory) != 0 {
		return
	}
	switch t.kind & abiKindMask {
	case abiKindFloat32, abiKindFloat64, abiKindComplex64, abiKindComplex128, abiKindString:
		return
	case abiKindInterface:
		it := (*rtABIInterfaceType)(unsafe.Pointer(t))
		var dynT *rtABIType
		var pdata *unsafe.Pointer
		if len(it.methods) == 0 {
			ef := (*efaceWord)(p)
			dynT = (*rtABIType)(ef.typ)
			if dynT == nil {
				return
			}
			pdata = &ef.data
		} else {
			ifc := (*ifaceWord)(p)
			if ifc.tab == nil {
				return
			}
			dynT = (*rtABIITab)(ifc.tab).typ
			pdata = &ifc.data
		}
		if dynT == nil {
			return
		}
		if dynT.equal == nil {
			rtRuntimeErrorPanic("hash of unhashable type " + rtTypeName(dynT))
		}
		if (dynT.kind&abiKindDirectIface) != 0 || (dynT.tflag&abiTFlagDirectIface) != 0 {
			fsCheckMapKeyType(dynT, unsafe.Pointer(pdata))
		} else {
			fsCheckMapKeyType(dynT, *pdata)
		}
	case abiKindArray:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.elem == nil {
			return
		}
		for i := uintptr(0); i < at.len; i++ {
			fsCheckMapKeyType(at.elem, unsafe.Add(p, i*at.elem.size))
		}
	case abiKindStruct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		if len(st.fields) == 0 && t.equal != nil {
			// When closed-world reflectdata strips abi.StructType.Fields, fall back
			// through fsKeyEqual (already on rtcontract's non-suspending allowlist)
			// so compiler-generated rtti.eq still catches uncomparable dynamic fields.
			tmp := fsMap{keyEq: t.equal, keyType: t, keyKind: abiKindStruct}
			_ = fsKeyEqual(&tmp, p, p)
			return
		}
		for i := range st.fields {
			f := &st.fields[i]
			if rtNameIsBlank(f.name) {
				continue
			}
			fsCheckMapKeyType(f.typ, unsafe.Add(p, f.offset))
		}
	default:
		if t.equal == nil {
			rtRuntimeErrorPanic("hash of unhashable type " + rtTypeName(t))
		}
	}
}

func mapaccess(t, mRaw, key unsafe.Pointer) (unsafe.Pointer, bool) {
	fsCheckMapKey(t, key)
	if mRaw == nil {
		_, elemSz, _, _, _ := fsMapSizes(t)
		return fsZeroElem(elemSz), false
	}
	mp := (*fsMap)(mRaw)
	if mp.count == 0 {
		return fsZeroElem(mp.elemSize), false
	}
	if key == nil && mp.keySize > 0 {
		return fsZeroElem(mp.elemSize), false
	}
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 {
			kp := fsSlotKey(mp, i)
			if fsKeyEqual(mp, kp, key) {
				return fsSlotElem(mp, i), true
			}
		}
	}
	return fsZeroElem(mp.elemSize), false
}

func mapaccess1(t, mRaw, key unsafe.Pointer) unsafe.Pointer {
	p, _ := mapaccess(t, mRaw, key)
	return p
}

func mapaccess2(t, mRaw, key unsafe.Pointer) (unsafe.Pointer, bool) {
	return mapaccess(t, mRaw, key)
}

func mapassign(t, mRaw, key unsafe.Pointer) unsafe.Pointer {
	if mRaw == nil {
		gopanic(plainError("assignment to entry in nil map"))
	}
	fsCheckMapKey(t, key)
	mp := (*fsMap)(mRaw)
	if mp.count == 0 && t != nil && mp.keyType == nil {
		ks, es, keq, kk, kt := fsMapSizes(t)
		if kt != nil {
			if ks != mp.keySize {
				mp.keySize = ks
				mp.keys = fsAllocArray(ks, mp.cap)
			}
			if es != mp.elemSize {
				mp.elemSize = es
				mp.elems = fsAllocArray(es, mp.cap)
			}
			mp.keyEq, mp.keyKind, mp.keyType = keq, kk, kt
		}
	}
	freeIdx := -1
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 {
			kp := fsSlotKey(mp, i)
			if fsKeyEqual(mp, kp, key) {
				return fsSlotElem(mp, i)
			}
		} else if freeIdx < 0 {
			freeIdx = i
		}
	}
	if freeIdx < 0 {
		freeIdx = fsGrowMap(mp)
	}
	*(*byte)(unsafe.Add(mp.used, freeIdx)) = 1
	if mp.keySize > 0 && key != nil {
		memmove(fsSlotKey(mp, freeIdx), key, mp.keySize)
	}
	if mp.elemSize > 0 {
		memclrNoHeapPointers(fsSlotElem(mp, freeIdx), mp.elemSize)
	}
	mp.count++
	return fsSlotElem(mp, freeIdx)
}

func mapdelete(t, mRaw, key unsafe.Pointer) {
	fsCheckMapKey(t, key)
	if mRaw == nil {
		return
	}
	mp := (*fsMap)(mRaw)
	if mp.count == 0 {
		return
	}
	if key == nil && mp.keySize > 0 {
		return
	}
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 {
			kp := fsSlotKey(mp, i)
			if fsKeyEqual(mp, kp, key) {
				*(*byte)(unsafe.Add(mp.used, i)) = 0
				if mp.keySize > 0 {
					memclrNoHeapPointers(kp, mp.keySize)
				}
				if mp.elemSize > 0 {
					memclrNoHeapPointers(fsSlotElem(mp, i), mp.elemSize)
				}
				mp.count--
				return
			}
		}
	}
}

func fsNormalizeFastStr(mp *fsMap) bool {
	strSz := unsafe.Sizeof(llgoString{})
	if mp.keySize == strSz {
		mp.keyKind = abiKindString
		return true
	}
	if mp.count == 0 {
		mp.keySize = strSz
		mp.keyKind = abiKindString
		mp.keyEq = nil
		mp.keyType = nil
		mp.keys = fsAllocArray(strSz, mp.cap)
		return true
	}
	return false
}

func mapaccess2_faststr(t, mRaw unsafe.Pointer, ky string) (unsafe.Pointer, bool) {
	if mRaw == nil {
		_, elemSz, _, _, _ := fsMapSizes(t)
		return fsZeroElem(elemSz), false
	}
	mp := (*fsMap)(mRaw)
	if mp.count == 0 {
		return fsZeroElem(mp.elemSize), false
	}
	if mp.keySize != unsafe.Sizeof(llgoString{}) {
		rtFatalWrite("llgo runtime: mapaccess2_faststr on non-string map\n")
		osExit(2)
	}
	kPtr := unsafe.Pointer(unsafe.StringData(ky))
	kLen := len(ky)
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 {
			sk := (*llgoString)(fsSlotKey(mp, i))
			if strequalVal(unsafe.Pointer(sk.ptr), sk.len, kPtr, kLen) {
				return fsSlotElem(mp, i), true
			}
		}
	}
	return fsZeroElem(mp.elemSize), false
}

func mapaccess1_faststr(t, mRaw unsafe.Pointer, ky string) unsafe.Pointer {
	p, _ := mapaccess2_faststr(t, mRaw, ky)
	return p
}

func mapassign_faststr(t, mRaw unsafe.Pointer, ky string) unsafe.Pointer {
	if mRaw == nil {
		gopanic(plainError("assignment to entry in nil map"))
	}
	mp := (*fsMap)(mRaw)
	if mp.count == 0 && t != nil && mp.keyType == nil {
		_, es, _, _, kt := fsMapSizes(t)
		if kt != nil && es != mp.elemSize {
			mp.elemSize = es
			mp.elems = fsAllocArray(es, mp.cap)
		}
	}
	if !fsNormalizeFastStr(mp) {
		rtFatalWrite("llgo runtime: mapassign_faststr on non-string map\n")
		osExit(2)
	}
	kPtr := unsafe.Pointer(unsafe.StringData(ky))
	kLen := len(ky)
	freeIdx := -1
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 {
			sk := (*llgoString)(fsSlotKey(mp, i))
			if strequalVal(unsafe.Pointer(sk.ptr), sk.len, kPtr, kLen) {
				return fsSlotElem(mp, i)
			}
		} else if freeIdx < 0 {
			freeIdx = i
		}
	}
	if freeIdx < 0 {
		freeIdx = fsGrowMap(mp)
	}
	*(*byte)(unsafe.Add(mp.used, freeIdx)) = 1
	*(*llgoString)(fsSlotKey(mp, freeIdx)) = llgoString{ptr: (*byte)(kPtr), len: kLen}
	if mp.elemSize > 0 {
		memclrNoHeapPointers(fsSlotElem(mp, freeIdx), mp.elemSize)
	}
	mp.count++
	return fsSlotElem(mp, freeIdx)
}

func mapdelete_faststr(t, mRaw unsafe.Pointer, ky string) {
	_ = t
	if mRaw == nil {
		return
	}
	mp := (*fsMap)(mRaw)
	if mp.count == 0 {
		return
	}
	if mp.keySize != unsafe.Sizeof(llgoString{}) {
		rtFatalWrite("llgo runtime: mapdelete_faststr on non-string map\n")
		osExit(2)
	}
	kPtr := unsafe.Pointer(unsafe.StringData(ky))
	kLen := len(ky)
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 {
			sk := (*llgoString)(fsSlotKey(mp, i))
			if strequalVal(unsafe.Pointer(sk.ptr), sk.len, kPtr, kLen) {
				*(*byte)(unsafe.Add(mp.used, i)) = 0
				*sk = llgoString{}
				if mp.elemSize > 0 {
					memclrNoHeapPointers(fsSlotElem(mp, i), mp.elemSize)
				}
				mp.count--
				return
			}
		}
	}
}

func fsMapAccessFastU64(t, mRaw unsafe.Pointer, key uint64) (unsafe.Pointer, bool) {
	if mRaw == nil {
		_, elemSz, _, _, _ := fsMapSizes(t)
		return fsZeroElem(elemSz), false
	}
	mp := (*fsMap)(mRaw)
	if mp.count == 0 || mp.keySize != 8 {
		return fsZeroElem(mp.elemSize), false
	}
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 && *(*uint64)(fsSlotKey(mp, i)) == key {
			return fsSlotElem(mp, i), true
		}
	}
	return fsZeroElem(mp.elemSize), false
}

func fsMapAccessFastU32(t, mRaw unsafe.Pointer, key uint32) (unsafe.Pointer, bool) {
	if mRaw == nil {
		_, elemSz, _, _, _ := fsMapSizes(t)
		return fsZeroElem(elemSz), false
	}
	mp := (*fsMap)(mRaw)
	if mp.count == 0 || mp.keySize != 4 {
		return fsZeroElem(mp.elemSize), false
	}
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 && *(*uint32)(fsSlotKey(mp, i)) == key {
			return fsSlotElem(mp, i), true
		}
	}
	return fsZeroElem(mp.elemSize), false
}

func mapaccess1_fast64(t, mRaw unsafe.Pointer, key uint64) unsafe.Pointer {
	p, _ := fsMapAccessFastU64(t, mRaw, key)
	return p
}

func mapaccess2_fast64(t, mRaw unsafe.Pointer, key uint64) (unsafe.Pointer, bool) {
	return fsMapAccessFastU64(t, mRaw, key)
}

func mapassign_fast64(t, mRaw unsafe.Pointer, key uint64) unsafe.Pointer {
	k := key
	return mapassign(t, mRaw, unsafe.Pointer(&k))
}

func mapdelete_fast64(t, mRaw unsafe.Pointer, key uint64) {
	_ = t
	if mRaw == nil {
		return
	}
	mp := (*fsMap)(mRaw)
	if mp.count == 0 || mp.keySize != 8 {
		return
	}
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 {
			kp := fsSlotKey(mp, i)
			if *(*uint64)(kp) == key {
				*(*byte)(unsafe.Add(mp.used, i)) = 0
				*(*uint64)(kp) = 0
				if mp.elemSize > 0 {
					memclrNoHeapPointers(fsSlotElem(mp, i), mp.elemSize)
				}
				mp.count--
				return
			}
		}
	}
}

func mapaccess1_fast32(t, mRaw unsafe.Pointer, key uint32) unsafe.Pointer {
	p, _ := fsMapAccessFastU32(t, mRaw, key)
	return p
}

func mapaccess2_fast32(t, mRaw unsafe.Pointer, key uint32) (unsafe.Pointer, bool) {
	return fsMapAccessFastU32(t, mRaw, key)
}

func mapassign_fast32(t, mRaw unsafe.Pointer, key uint32) unsafe.Pointer {
	k := key
	return mapassign(t, mRaw, unsafe.Pointer(&k))
}

func mapdelete_fast32(t, mRaw unsafe.Pointer, key uint32) {
	_ = t
	if mRaw == nil {
		return
	}
	mp := (*fsMap)(mRaw)
	if mp.count == 0 || mp.keySize != 4 {
		return
	}
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 {
			kp := fsSlotKey(mp, i)
			if *(*uint32)(kp) == key {
				*(*byte)(unsafe.Add(mp.used, i)) = 0
				*(*uint32)(kp) = 0
				if mp.elemSize > 0 {
					memclrNoHeapPointers(fsSlotElem(mp, i), mp.elemSize)
				}
				mp.count--
				return
			}
		}
	}
}

func mapclear(t, mRaw unsafe.Pointer) {
	_ = t
	if mRaw == nil {
		return
	}
	mp := (*fsMap)(mRaw)
	if mp.cap > 0 {
		memclrNoHeapPointers(mp.used, uintptr(mp.cap))
		if mp.keySize > 0 && mp.keys != nil {
			memclrNoHeapPointers(mp.keys, mp.keySize*uintptr(mp.cap))
		}
		if mp.elemSize > 0 && mp.elems != nil {
			memclrNoHeapPointers(mp.elems, mp.elemSize*uintptr(mp.cap))
		}
	}
	mp.count = 0
}

func maplen(mRaw unsafe.Pointer) int {
	if mRaw == nil {
		return 0
	}
	return (*fsMap)(mRaw).count
}

func mapiterinit(t, mRaw, itRaw unsafe.Pointer) {
	if itRaw == nil {
		return
	}
	it := (*fsMapIter)(itRaw)
	it.key = nil
	it.elem = nil
	it.typ = t
	it.m = (*fsMap)(mRaw)
	it.idx = -1
	mapiternext(itRaw)
}

func mapiternext(itRaw unsafe.Pointer) {
	if itRaw == nil {
		return
	}
	it := (*fsMapIter)(itRaw)
	if it.m == nil {
		it.key = nil
		it.elem = nil
		return
	}
	for it.idx++; it.idx < it.m.cap; it.idx++ {
		if *(*byte)(unsafe.Add(it.m.used, it.idx)) != 0 {
			it.key = fsSlotKey(it.m, it.idx)
			it.elem = fsSlotElem(it.m, it.idx)
			return
		}
	}
	it.key = nil
	it.elem = nil
}

// write is the runtime.write entrypoint called (via linkname) by internal/godebug.
func write(fd uintptr, p unsafe.Pointer, n int32) int32 {
	return osWriteFD(fd, p, n)
}

//go:linkname fsTimeNano time.runtimeNano
func fsTimeNano() int64 { return osNanotime() }

//go:linkname fsSyscallExit syscall.Exit
func fsSyscallExit(code int) { osExit(int32(code)) }
