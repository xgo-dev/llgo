//go:build llgo && freestanding

package runtime

import "unsafe"

// Freestanding zero-dependency companion for WebAssembly (wasip1/js) and
// embedded targets. Reuses alloc.go, sched.go, iface.go, slice_str_print.go,
// chan_sync_time.go, and os_wasip1.go / os_freestanding_other.go directly.

const Compiler = "gc"

func Version() string { return defaultGoVersion }
func GOROOT() string  { return defaultGOROOT }

func memhash(p unsafe.Pointer, seed, sz uintptr) uintptr {
	return fnv1aHash(p, sz, seed)
}

func memhash32(p unsafe.Pointer, seed uintptr) uintptr {
	return fnv1aHash(p, 4, seed)
}

func memhash64(p unsafe.Pointer, seed uintptr) uintptr {
	return fnv1aHash(p, 8, seed)
}

func strhash(a unsafe.Pointer, seed uintptr) uintptr {
	if a == nil {
		return fnv1aHash(nil, 0, seed)
	}
	s := (*llgoString)(a)
	if s.len <= 0 {
		return fnv1aHash(nil, 0, seed)
	}
	return fnv1aHash(unsafe.Pointer(s.ptr), uintptr(s.len), seed)
}

func decoderune(s string, k int) (rune, int) {
	var next int
	r := decoderuneAt(unsafe.Pointer(unsafe.StringData(s)), len(s), k, &next)
	return r, next
}

// Standalone pure-Go map implementation for freestanding targets (no
// internal/runtime/maps dependency). Reads key/elem sizes and key equality
// from the abi.MapType-compatible descriptor when available and handles
// string keys by content via strequal/strequalVal.

type fsABIType struct {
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

type fsMapType struct {
	fsABIType
	key  *fsABIType
	elem *fsABIType
}

type fsMap struct {
	keySize  uintptr
	elemSize uintptr
	keyEq    func(unsafe.Pointer, unsafe.Pointer) bool
	keyIsStr bool
	count    int
	cap      int
	keys     unsafe.Pointer
	elems    unsafe.Pointer
	used     unsafe.Pointer
}

type fsMapIter struct {
	key  unsafe.Pointer
	elem unsafe.Pointer
	m    *fsMap
	idx  int
}

var fsZeroVal [1024]byte

func fsZeroElem(elemSize uintptr) unsafe.Pointer {
	if elemSize <= uintptr(len(fsZeroVal)) {
		return unsafe.Pointer(&fsZeroVal[0])
	}
	return rtAllocZeroed(elemSize)
}

func fsMapSizes(t unsafe.Pointer) (keySize, elemSize uintptr, keyEq func(unsafe.Pointer, unsafe.Pointer) bool, keyIsStr bool) {
	wordSz := unsafe.Sizeof(uintptr(0))
	if t != nil {
		mt := (*fsMapType)(t)
		if mt.key != nil && mt.elem != nil {
			keySize = mt.key.size
			elemSize = mt.elem.size
			keyEq = mt.key.equal
			keyIsStr = (mt.key.kind & abiKindMask) == abiKindString
			return
		}
	}
	return wordSz, wordSz, nil, false
}

func fsAllocArray(elemSize uintptr, count int) unsafe.Pointer {
	if elemSize == 0 || count <= 0 {
		return nil
	}
	if uintptr(count) > (^uintptr(0))/elemSize {
		rtFatalWrite("llgo runtime: map allocation overflow\n")
		osExit(2)
	}
	return rtAllocZeroed(elemSize * uintptr(count))
}

func fsKeyEqual(mp *fsMap, a, b unsafe.Pointer) bool {
	if mp.keyEq != nil {
		return mp.keyEq(a, b)
	}
	if mp.keyIsStr {
		return strequal(a, b)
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
	mp := (*fsMap)(rtAllocZeroed(unsafe.Sizeof(fsMap{})))
	mp.keySize, mp.elemSize, mp.keyEq, mp.keyIsStr = fsMapSizes(t)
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

func mapaccess(t, mRaw, key unsafe.Pointer) (unsafe.Pointer, bool) {
	if mRaw == nil {
		_, elemSz, _, _ := fsMapSizes(t)
		return fsZeroElem(elemSz), false
	}
	mp := (*fsMap)(mRaw)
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
	_ = t
	if mRaw == nil {
		rtFatalWrite("panic: assignment to entry in nil map\n")
		osExit(2)
	}
	mp := (*fsMap)(mRaw)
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
	_ = t
	if mRaw == nil {
		return
	}
	mp := (*fsMap)(mRaw)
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

func mapaccess2_faststr(t, mRaw unsafe.Pointer, ky string) (unsafe.Pointer, bool) {
	if mRaw == nil {
		_, elemSz, _, _ := fsMapSizes(t)
		return fsZeroElem(elemSz), false
	}
	mp := (*fsMap)(mRaw)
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
	_ = t
	if mRaw == nil {
		rtFatalWrite("panic: assignment to entry in nil map\n")
		osExit(2)
	}
	mp := (*fsMap)(mRaw)
	strSz := unsafe.Sizeof(llgoString{})
	if mp.keySize != strSz {
		mp.keySize = strSz
		mp.keyIsStr = true
		if mp.count == 0 {
			mp.keys = fsAllocArray(strSz, mp.cap)
		}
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
	_ = t
	if itRaw == nil {
		return
	}
	it := (*fsMapIter)(itRaw)
	it.key = nil
	it.elem = nil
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

//go:linkname fsTimeNano time.runtimeNano
func fsTimeNano() int64 { return osNanotime() }

//go:linkname fsSyscallExit syscall.Exit
func fsSyscallExit(code int) { osExit(int32(code)) }
