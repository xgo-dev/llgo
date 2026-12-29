//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// GC-cleared indirect weak pointers for Go 1.24+ stdlib package weak.
//
// All package globals are prefixed with `gcWeak` so the compiler's
// isGCTrackedGlobal excludes them from automatic strong-root scanning. Each
// weak handle is a single-word noscan GC object storing the target address as
// uintptr so user weak.Pointer[T] values never keep referents alive, preserve
// equality identity before and after reclamation, and are collected
// automatically once dropped.

const gcWeakBucketCount = 256

type gcWeakEntry struct {
	origPtr uintptr
	objBase uintptr
	handle  unsafe.Pointer
	next    int32
}

var (
	gcWeakLock    rtMutex
	gcWeakInited  bool
	gcWeakBuckets [gcWeakBucketCount]int32
	gcWeakBoot    [64]gcWeakEntry
	gcWeakPtr     *gcWeakEntry
	gcWeakLen     uintptr
	gcWeakCap     uintptr
	gcWeakOSB     uintptr
)

//go:nosplit
func gcWeakHash(p uintptr) uintptr {
	h := uint64(p)
	h ^= h >> 17
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 31
	return uintptr(h) & (gcWeakBucketCount - 1)
}

//go:nosplit
func gcWeakEntryAt(i uintptr) *gcWeakEntry {
	return (*gcWeakEntry)(unsafe.Add(unsafe.Pointer(gcWeakPtr), i*unsafe.Sizeof(gcWeakEntry{})))
}

//go:nosplit
//go:nowritebarrierrec
func gcWeakInitLocked() {
	if gcWeakInited {
		return
	}
	for i := 0; i < gcWeakBucketCount; i++ {
		gcWeakBuckets[i] = -1
	}
	gcWeakPtr = &gcWeakBoot[0]
	gcWeakCap = uintptr(len(gcWeakBoot))
	gcWeakInited = true
}

//go:nosplit
func gcWeakBucketSlot(b uintptr) *int32 {
	return (*int32)(unsafe.Add(unsafe.Pointer(&gcWeakBuckets[0]), b*unsafe.Sizeof(int32(0))))
}

//go:nosplit
func gcWeakFindLocked(orig, objBase uintptr) unsafe.Pointer {
	if !gcWeakInited || gcWeakLen == 0 {
		return nil
	}
	idx := *gcWeakBucketSlot(gcWeakHash(orig))
	for idx >= 0 {
		e := gcWeakEntryAt(uintptr(idx))
		if e.origPtr == orig && e.objBase == objBase {
			return e.handle
		}
		idx = e.next
	}
	return nil
}

//go:nosplit
func gcWeakRebuildBuckets() {
	for i := 0; i < gcWeakBucketCount; i++ {
		*gcWeakBucketSlot(uintptr(i)) = -1
	}
	for i := uintptr(0); i < gcWeakLen; i++ {
		e := gcWeakEntryAt(i)
		head := gcWeakBucketSlot(gcWeakHash(e.origPtr))
		e.next = *head
		*head = int32(i)
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcWeakEnsureCapLocked() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	gcWeakInitLocked()
	if gcWeakLen < gcWeakCap {
		return nil, 0
	}
	entrySz := unsafe.Sizeof(gcWeakEntry{})
	newCap := gcWeakCap * 2
	if newCap < gcWeakCap || newCap > (^uintptr(0))/entrySz {
		rtOOM()
	}
	newBytes, ok := gcAlignPage(newCap * entrySz)
	if !ok {
		rtOOM()
	}
	newBuf := osAllocPages(newBytes)
	if newBuf == nil {
		rtOOM()
	}
	memmove(newBuf, unsafe.Pointer(gcWeakPtr), gcWeakLen*entrySz)
	if gcWeakOSB > 0 {
		oldBuf = unsafe.Pointer(gcWeakPtr)
		oldBytes = gcWeakOSB
	}
	gcWeakPtr = (*gcWeakEntry)(newBuf)
	gcWeakCap = newBytes / entrySz
	gcWeakOSB = newBytes
	return oldBuf, oldBytes
}

//go:nosplit
func gcWeakObjMarked(ptr unsafe.Pointer) bool {
	if ptr == nil {
		return false
	}
	sp, slot, _, ok := gcFindObject(ptr)
	if !ok {
		return false
	}
	return (sp.markBits[slot>>6] & (uint64(1) << uint64(slot&63))) != 0
}

//go:nowritebarrierrec
func gcWeakRegister(p unsafe.Pointer) unsafe.Pointer {
	if p == nil {
		return nil
	}
	rtSetOptionalHook(&gcHookWeakSweepClear, rtFuncVal0Ptr(weakSweepClearImpl))
	gcHeapLock.lock()
	_, _, base, ok := gcFindObject(p)
	gcHeapLock.unlock()
	var objBase uintptr
	if ok {
		objBase = uintptr(base)
	}
	orig := uintptr(p)

	gcWeakLock.lock()
	if h := gcWeakFindLocked(orig, objBase); h != nil {
		gcWeakLock.unlock()
		return h
	}
	gcWeakLock.unlock()

	// Allocate the single-word noscan handle strictly outside gcWeakLock so
	// gcWeakLock never nests with gcHeapLock.
	h := gcAllocNoScan(unsafe.Sizeof(uintptr(0)))
	rtAtomicStorePtr((*unsafe.Pointer)(h), p)

	gcWeakLock.lock()
	if existing := gcWeakFindLocked(orig, objBase); existing != nil {
		gcWeakLock.unlock()
		return existing
	}
	oldBuf, oldBytes := gcWeakEnsureCapLocked()
	idx := gcWeakLen
	e := gcWeakEntryAt(idx)
	e.origPtr = orig
	e.objBase = objBase
	e.handle = h
	head := gcWeakBucketSlot(gcWeakHash(orig))
	e.next = *head
	*head = int32(idx)
	gcWeakLen++
	gcWeakLock.unlock()
	if oldBuf != nil {
		osFreePages(oldBuf, oldBytes)
	}
	return h
}

//go:nosplit
func gcWeakMakeStrong(u unsafe.Pointer) unsafe.Pointer {
	if u == nil {
		return nil
	}
	ptr := rtAtomicLoadPtr((*unsafe.Pointer)(u))
	if ptr == nil {
		return nil
	}
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		gcShade(ptr)
	}
	return ptr
}

// weakSweepClear runs during STW after mark drain and before finalizer
// processing / span sweep. Unmarked referents have their weak handles
// atomically zeroed and unlinked from the weak table; live referents keep
// their handle cell marked so repeated weak.Make calls preserve identity.
//
//go:nosplit
//go:nowritebarrierrec
func weakSweepClearImpl() {
	if gcWeakLen > 0 && gcWeakPtr != nil {
		removed := false
		var out uintptr
		for i := uintptr(0); i < gcWeakLen; i++ {
			e := gcWeakEntryAt(i)
			alive := e.objBase == 0 || gcWeakObjMarked(unsafe.Pointer(e.objBase))
			if !alive {
				if e.handle != nil {
					rtAtomicStorePtr((*unsafe.Pointer)(e.handle), nil)
				}
				removed = true
				continue
			}
			if e.handle != nil {
				gcMarkOnly(e.handle)
			}
			if out != i {
				*gcWeakEntryAt(out) = *e
			}
			out++
		}
		if removed {
			gcWeakLen = out
			gcWeakRebuildBuckets()
		}
	}
	gcSynctestSweep()
}
