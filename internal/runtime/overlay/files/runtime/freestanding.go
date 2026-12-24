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

func strhash(s *llgoString, seed uintptr) uintptr {
	if s == nil || s.len <= 0 {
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
// internal/runtime/maps dependency).
type fsMap struct {
	keySize  uintptr
	elemSize uintptr
	count    int
	cap      int
	keys     unsafe.Pointer
	elems    unsafe.Pointer
	used     unsafe.Pointer
}

type fsMapIter struct {
	m   *fsMap
	idx int
}

func makemap(t unsafe.Pointer, hint int, m unsafe.Pointer) unsafe.Pointer {
	_ = t
	_ = m
	mp := (*fsMap)(rtAllocZeroed(unsafe.Sizeof(fsMap{})))
	mp.keySize = 8
	mp.elemSize = 8
	c := 8
	if hint > c {
		c = hint
	}
	mp.cap = c
	mp.keys = rtAllocZeroed(mp.keySize * uintptr(c))
	mp.elems = rtAllocZeroed(mp.elemSize * uintptr(c))
	mp.used = rtAllocZeroed(uintptr(c))
	return unsafe.Pointer(mp)
}

func mapaccess(t, mRaw, key unsafe.Pointer) (unsafe.Pointer, bool) {
	_ = t
	if mRaw == nil || key == nil {
		return nil, false
	}
	mp := (*fsMap)(mRaw)
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 {
			kp := unsafe.Add(mp.keys, uintptr(i)*mp.keySize)
			if memequal(kp, key, mp.keySize) {
				return unsafe.Add(mp.elems, uintptr(i)*mp.elemSize), true
			}
		}
	}
	return nil, false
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
			kp := unsafe.Add(mp.keys, uintptr(i)*mp.keySize)
			if memequal(kp, key, mp.keySize) {
				return unsafe.Add(mp.elems, uintptr(i)*mp.elemSize)
			}
		} else if freeIdx < 0 {
			freeIdx = i
		}
	}
	if freeIdx < 0 {
		newCap := mp.cap * 2
		if newCap < 8 {
			newCap = 8
		}
		nk := rtAllocZeroed(mp.keySize * uintptr(newCap))
		ne := rtAllocZeroed(mp.elemSize * uintptr(newCap))
		nu := rtAllocZeroed(uintptr(newCap))
		if mp.cap > 0 {
			memmove(nk, mp.keys, mp.keySize*uintptr(mp.cap))
			memmove(ne, mp.elems, mp.elemSize*uintptr(mp.cap))
			memmove(nu, mp.used, uintptr(mp.cap))
		}
		freeIdx = mp.cap
		mp.keys, mp.elems, mp.used, mp.cap = nk, ne, nu, newCap
	}
	*(*byte)(unsafe.Add(mp.used, freeIdx)) = 1
	memmove(unsafe.Add(mp.keys, uintptr(freeIdx)*mp.keySize), key, mp.keySize)
	mp.count++
	return unsafe.Add(mp.elems, uintptr(freeIdx)*mp.elemSize)
}

func mapdelete(t, mRaw, key unsafe.Pointer) {
	_ = t
	if mRaw == nil || key == nil {
		return
	}
	mp := (*fsMap)(mRaw)
	for i := 0; i < mp.cap; i++ {
		if *(*byte)(unsafe.Add(mp.used, i)) != 0 {
			kp := unsafe.Add(mp.keys, uintptr(i)*mp.keySize)
			if memequal(kp, key, mp.keySize) {
				*(*byte)(unsafe.Add(mp.used, i)) = 0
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
	memclrNoHeapPointers(mp.used, uintptr(mp.cap))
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
		return
	}
	for it.idx++; it.idx < it.m.cap; it.idx++ {
		if *(*byte)(unsafe.Add(it.m.used, it.idx)) != 0 {
			return
		}
	}
}

//go:linkname fsTimeNano time.runtimeNano
func fsTimeNano() int64 { return osNanotime() }

//go:linkname fsSyscallExit syscall.Exit
func fsSyscallExit(code int) { osExit(int32(code)) }
