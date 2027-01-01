//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Bounded reusable scratch buffers for >64-case selectgoLarge (order + lock
// arrays) and oversized >64-entry selectWaitState.extra spill arrays.
//
// On OS targets with page reclamation (Darwin, Linux, Windows: osAllocChunkSize
// >= 1 MiB), both large-select scratch and >64-entry spill arrays use unmanaged
// OS pages backed by a bounded 8-slot cache (<= 1 MiB total cached); overflow
// or evicted buffers are unmapped immediately via osFreePages outside all locks
// so steady-state or concurrent large select loops produce zero GC heap growth
// and zero RSS leak. Active OS-backed spill arrays are linked on
// rtSelectActiveOSHead so STW mark scans every parked *sudog.
//
// On fixed-heap / no-unmap targets (baremetal, wasip1, js/wasm, freestanding),
// both caches use lock-protected reusable GC-managed buffers so repeated
// selects reuse memory cleanly and grown buffers remain collectible.

const (
	selectLargeInlineCap    = 64
	selectScratchPageBytes  = 16384
	selectScratchCacheSlots = 8
	selectScratchMaxCache   = 1 << 20
	selectExtraPoolSlots    = 8
	selectExtraPoolMaxCap   = 1 << 17
)

type selectScratchEntry struct {
	ptr  unsafe.Pointer
	capB uintptr
}

type selectExtraEntry struct {
	ptr unsafe.Pointer
	cap int
}

var (
	rtSelectScratchLock       rtMutex
	rtSelectScratchCache      [selectScratchCacheSlots]selectScratchEntry
	rtSelectScratchCacheBytes uintptr
	rtSelectManagedScratch    unsafe.Pointer
	rtSelectManagedScratchCap uintptr
	rtSelectActiveOSHead      *selectWaitState
	rtSelectExtraManaged      [selectExtraPoolSlots]selectExtraEntry
)

// selectCanFreeOSPages reports whether osFreePages actually unmaps memory back
// to the OS (Darwin, Linux, Windows) rather than being a no-op (baremetal,
// WASI, freestanding Wasm).
//
//go:nosplit
func selectCanFreeOSPages() bool {
	return osAllocChunkSize() >= 1<<20
}

//go:nosplit
func selectScratchLock(mp *mState) {
	if mp != nil {
		mp.locks++
	}
	if !rtAtomicCas32(&rtSelectScratchLock.state, 0, 1) {
		rtSelectScratchLock.lockSlow()
	}
}

//go:nosplit
func selectScratchUnlock(mp *mState) {
	if rtAtomicXchg32(&rtSelectScratchLock.state, 0) == 2 {
		osFutexWake(&rtSelectScratchLock.state, 1)
	}
	if mp != nil {
		mp.locks--
	}
}

//go:nosplit
func selectAcquireScratch(needBytes uintptr, mp *mState) (unsafe.Pointer, uintptr) {
	rtRegisterSelectHooks()
	if !selectCanFreeOSPages() {
		selectScratchLock(mp)
		ptr, capB := rtSelectManagedScratch, rtSelectManagedScratchCap
		if ptr != nil {
			rtSelectManagedScratch, rtSelectManagedScratchCap = nil, 0
		}
		selectScratchUnlock(mp)
		if ptr != nil && capB >= needBytes {
			return ptr, capB
		}
		return gcAllocObjectNoTrigger(needBytes, true), needBytes
	}
	selectScratchLock(mp)
	bestIdx := -1
	for i := 0; i < selectScratchCacheSlots; i++ {
		e := rtSelectScratchCache[i]
		if e.ptr != nil && e.capB >= needBytes {
			if bestIdx < 0 || e.capB < rtSelectScratchCache[bestIdx].capB {
				bestIdx = i
			}
		}
	}
	var ptr unsafe.Pointer
	var capB uintptr
	if bestIdx >= 0 {
		ptr = rtSelectScratchCache[bestIdx].ptr
		capB = rtSelectScratchCache[bestIdx].capB
		rtSelectScratchCache[bestIdx] = selectScratchEntry{}
		rtSelectScratchCacheBytes -= capB
	}
	selectScratchUnlock(mp)
	if ptr != nil {
		return ptr, capB
	}
	page := uintptr(4096)
	if unsafe.Sizeof(uintptr(0)) == 8 {
		page = selectScratchPageBytes
	}
	allocBytes := (needBytes + page - 1) &^ (page - 1)
	if allocBytes < needBytes {
		rtOOM()
	}
	p := osAllocPages(allocBytes)
	if p == nil {
		rtOOM()
	}
	return p, allocBytes
}

//go:nosplit
func selectReleaseScratch(ptr unsafe.Pointer, capB uintptr, mp *mState) {
	if ptr == nil || capB == 0 {
		return
	}
	if !selectCanFreeOSPages() {
		if capB <= selectScratchMaxCache {
			selectScratchLock(mp)
			if capB >= rtSelectManagedScratchCap {
				rtSelectManagedScratch, rtSelectManagedScratchCap = ptr, capB
			}
			selectScratchUnlock(mp)
		}
		return
	}
	if capB > selectScratchMaxCache {
		osFreePages(ptr, capB)
		return
	}
	selectScratchLock(mp)
	slot := -1
	if rtSelectScratchCacheBytes+capB <= selectScratchMaxCache {
		for i := 0; i < selectScratchCacheSlots; i++ {
			if rtSelectScratchCache[i].ptr == nil {
				slot = i
				break
			}
		}
	}
	if slot >= 0 {
		rtSelectScratchCache[slot] = selectScratchEntry{ptr: ptr, capB: capB}
		rtSelectScratchCacheBytes += capB
		ptr, capB = nil, 0
	} else {
		// Replace the smallest cached entry if the incoming buffer is larger
		// and fits within the total byte cap, freeing the evicted page below.
		minIdx := -1
		for i := 0; i < selectScratchCacheSlots; i++ {
			e := rtSelectScratchCache[i]
			if e.ptr != nil && (minIdx < 0 || e.capB < rtSelectScratchCache[minIdx].capB) {
				minIdx = i
			}
		}
		if minIdx >= 0 && capB > rtSelectScratchCache[minIdx].capB &&
			rtSelectScratchCacheBytes-rtSelectScratchCache[minIdx].capB+capB <= selectScratchMaxCache {
			evicted := rtSelectScratchCache[minIdx]
			rtSelectScratchCache[minIdx] = selectScratchEntry{ptr: ptr, capB: capB}
			rtSelectScratchCacheBytes = rtSelectScratchCacheBytes - evicted.capB + capB
			ptr, capB = evicted.ptr, evicted.capB
		}
	}
	selectScratchUnlock(mp)
	if ptr != nil {
		osFreePages(ptr, capB)
	}
}

// selectAcquireExtra assigns a zeroed *sudog spill array for needExtra > 64
// without disturbing st.smallExtra. On OS targets with page reclamation it
// uses unmanaged OS pages registered on rtSelectActiveOSHead for exact STW
// scanning; on fixed-heap targets it reuses a lock-protected GC-managed pool.
//
//go:nosplit
func selectAcquireExtra(st *selectWaitState, needExtra int, mp *mState) {
	rtRegisterSelectHooks()
	ptrSz := unsafe.Sizeof(uintptr(0))
	if selectCanFreeOSPages() {
		needBytes := uintptr(needExtra) * ptrSz
		ptr, capB := selectAcquireScratch(needBytes, mp)
		memclrNoHeapPointers(ptr, needBytes)
		selectScratchLock(mp)
		st.extra = ptr
		st.extraCap = needExtra
		st.extraOSBytes = capB
		st.osPrev = nil
		st.osNext = rtSelectActiveOSHead
		if rtSelectActiveOSHead != nil {
			rtSelectActiveOSHead.osPrev = st
		}
		rtSelectActiveOSHead = st
		selectScratchUnlock(mp)
		return
	}
	selectScratchLock(mp)
	bestIdx := -1
	for i := 0; i < selectExtraPoolSlots; i++ {
		e := rtSelectExtraManaged[i]
		if e.ptr != nil && e.cap >= needExtra {
			if bestIdx < 0 || e.cap < rtSelectExtraManaged[bestIdx].cap {
				bestIdx = i
			}
		}
	}
	var ptr unsafe.Pointer
	var capN int
	if bestIdx >= 0 {
		ptr = rtSelectExtraManaged[bestIdx].ptr
		capN = rtSelectExtraManaged[bestIdx].cap
		rtSelectExtraManaged[bestIdx] = selectExtraEntry{}
	}
	selectScratchUnlock(mp)
	if ptr != nil {
		st.extra = ptr
		st.extraCap = capN
		return
	}
	st.extra = rtAllocZeroed(uintptr(needExtra) * ptrSz)
	st.extraCap = needExtra
}

//go:nosplit
func selectReleaseExtraOS(st *selectWaitState, mp *mState) {
	selectScratchLock(mp)
	ptr, capB := st.extra, st.extraOSBytes
	if st.osPrev != nil {
		st.osPrev.osNext = st.osNext
	} else if rtSelectActiveOSHead == st {
		rtSelectActiveOSHead = st.osNext
	}
	if st.osNext != nil {
		st.osNext.osPrev = st.osPrev
	}
	st.osPrev, st.osNext = nil, nil
	st.extra, st.extraCap, st.extraOSBytes = nil, 0, 0
	selectScratchUnlock(mp)
	selectReleaseScratch(ptr, capB, mp)
}

//go:nosplit
func selectReleaseExtraManaged(ptr unsafe.Pointer, capN int, mp *mState) {
	if ptr == nil || capN <= selectExtraMaxCache || capN > selectExtraPoolMaxCap {
		return
	}
	selectScratchLock(mp)
	slot := -1
	for i := 0; i < selectExtraPoolSlots; i++ {
		if rtSelectExtraManaged[i].ptr == nil {
			slot = i
			break
		}
	}
	if slot < 0 {
		minIdx := 0
		for i := 1; i < selectExtraPoolSlots; i++ {
			if rtSelectExtraManaged[i].cap < rtSelectExtraManaged[minIdx].cap {
				minIdx = i
			}
		}
		if capN > rtSelectExtraManaged[minIdx].cap {
			slot = minIdx
		}
	}
	if slot >= 0 {
		rtSelectExtraManaged[slot] = selectExtraEntry{ptr: ptr, cap: capN}
	}
	selectScratchUnlock(mp)
}

// gcScanSelectRootsImpl shades GC-managed reusable select scratch/spill arrays
// and all live *sudog pointers inside active OS-backed oversized st.extra
// arrays during STW mark. Invoked via gcScanSelectRoots optional hook.
//
//go:nosplit
func gcScanSelectRootsImpl() {
	if rtSelectManagedScratch != nil {
		gcShade(rtSelectManagedScratch)
	}
	for i := 0; i < selectExtraPoolSlots; i++ {
		if p := rtSelectExtraManaged[i].ptr; p != nil {
			gcShade(p)
		}
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	for st := rtSelectActiveOSHead; st != nil; st = st.osNext {
		if st.extra == nil || st.count <= selectInlineSudogCap {
			continue
		}
		extraN := st.count - selectInlineSudogCap
		if extraN > st.extraCap {
			extraN = st.extraCap
		}
		for i := 0; i < extraN; i++ {
			if sg := *(**sudog)(unsafe.Add(st.extra, uintptr(i)*ptrSz)); sg != nil {
				gcShade(unsafe.Pointer(sg))
			}
		}
	}
}
