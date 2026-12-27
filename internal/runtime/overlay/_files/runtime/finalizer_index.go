//go:build llgo && !(embedded && gc_nogc) && !(embedded && sched_none)

package runtime

import "unsafe"

// Unmanaged O(1) open-addressing hash indexes backing SetFinalizer (keyed by
// canonical heap object base address) and AddCleanup / Cleanup.Stop (keyed by
// unique cleanup ID) over the dense gcFinPtr active registry.
//
// All package globals are prefixed with `gcFin` so lower's isGCTrackedGlobal
// excludes unmanaged index metadata from automatic strong-root scanning.
// Growth and probing are strictly division-free (power-of-two capacity, bitmask
// probing, shift-doubling growth, and Knuth backward-shift deletion) so every
// helper remains NoUnwind-safe with zero tombstones and zero GC heap traffic.

const (
	gcFinBootCap     = 64  // Power of two; zero OS allocation for <= 64 live entries
	gcFinHashBootCap = 128 // Power of two; <= 50% load factor for <= 64 live entries
	gcFinMaxCapShift = 7   // Upper bound shift: every entry/slot struct is <= 128 bytes
)

type gcFinHashSlot struct {
	key      uint64  // non-zero: uintptr(objBase) for finalizers, unique id for cleanups
	denseIdx uintptr // index in gcFinPtr
}

type gcFinHashTable struct {
	ptr     *gcFinHashSlot
	boot    *gcFinHashSlot
	bootCap uintptr
	count   uintptr
	cap     uintptr
	osBytes uintptr
}

var (
	gcFinObjIdxBoot [gcFinHashBootCap]gcFinHashSlot
	gcFinIDIdxBoot  [gcFinHashBootCap]gcFinHashSlot
	gcFinObjIdx     gcFinHashTable
	gcFinIDIdx      gcFinHashTable
)

//go:nosplit
func gcFinHashSlotAt(base *gcFinHashSlot, i uintptr) *gcFinHashSlot {
	return (*gcFinHashSlot)(unsafe.Add(unsafe.Pointer(base), i*unsafe.Sizeof(gcFinHashSlot{})))
}

// gcFinHashKey mixes pointer-aligned object bases and sequential cleanup IDs
// with full 64-bit avalanche using only shift, xor, multiply, and bitmask.
//
//go:nosplit
func gcFinHashKey(key uint64, mask uintptr) uintptr {
	h := key ^ (key >> 30)
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return uintptr(h) & mask
}

// gcFinPow2FitCap returns the largest power-of-two capacity >= minCap whose
// byte size (cap * elemSz) fits within maxBytes, without integer division.
//
//go:nosplit
func gcFinPow2FitCap(minCap, maxBytes, elemSz uintptr) uintptr {
	maxCap := (^uintptr(0)) >> gcFinMaxCapShift
	capVal := minCap
	for {
		next := capVal << 1
		if next <= capVal || next > maxCap || next*elemSz > maxBytes {
			return capVal
		}
		capVal = next
	}
}

//go:nosplit
func gcFinObjTable() *gcFinHashTable {
	if gcFinObjIdx.boot == nil {
		gcFinObjIdx.boot = &gcFinObjIdxBoot[0]
		gcFinObjIdx.bootCap = gcFinHashBootCap
		gcFinObjIdx.ptr = gcFinObjIdx.boot
		gcFinObjIdx.cap = gcFinHashBootCap
	}
	return &gcFinObjIdx
}

//go:nosplit
func gcFinIDTable() *gcFinHashTable {
	if gcFinIDIdx.boot == nil {
		gcFinIDIdx.boot = &gcFinIDIdxBoot[0]
		gcFinIDIdx.bootCap = gcFinHashBootCap
		gcFinIDIdx.ptr = gcFinIDIdx.boot
		gcFinIDIdx.cap = gcFinHashBootCap
	}
	return &gcFinIDIdx
}

//go:nosplit
func (t *gcFinHashTable) lookup(key uint64) (uintptr, bool) {
	if key == 0 || t.count == 0 || t.ptr == nil || t.cap == 0 {
		return 0, false
	}
	mask := t.cap - 1
	slot := gcFinHashKey(key, mask)
	for {
		s := gcFinHashSlotAt(t.ptr, slot)
		if s.key == key {
			return s.denseIdx, true
		}
		if s.key == 0 {
			return 0, false
		}
		slot = (slot + 1) & mask
	}
}

//go:nosplit
func (t *gcFinHashTable) insertNew(key uint64, denseIdx uintptr) {
	mask := t.cap - 1
	slot := gcFinHashKey(key, mask)
	for {
		s := gcFinHashSlotAt(t.ptr, slot)
		if s.key == 0 {
			s.key = key
			s.denseIdx = denseIdx
			t.count++
			return
		}
		slot = (slot + 1) & mask
	}
}

//go:nosplit
func (t *gcFinHashTable) updateDenseIdx(key uint64, newDenseIdx uintptr) {
	if key == 0 || t.ptr == nil || t.cap == 0 {
		return
	}
	mask := t.cap - 1
	slot := gcFinHashKey(key, mask)
	for {
		s := gcFinHashSlotAt(t.ptr, slot)
		if s.key == key {
			s.denseIdx = newDenseIdx
			return
		}
		if s.key == 0 {
			return
		}
		slot = (slot + 1) & mask
	}
}

//go:nosplit
func (t *gcFinHashTable) deleteKey(key uint64) {
	if key == 0 || t.count == 0 || t.ptr == nil || t.cap == 0 {
		return
	}
	mask := t.cap - 1
	slot := gcFinHashKey(key, mask)
	for {
		s := gcFinHashSlotAt(t.ptr, slot)
		if s.key == 0 {
			return
		}
		if s.key == key {
			hole := slot
			cur := (hole + 1) & mask
			for {
				ce := gcFinHashSlotAt(t.ptr, cur)
				if ce.key == 0 {
					break
				}
				home := gcFinHashKey(ce.key, mask)
				if (cur-home)&mask >= (cur-hole)&mask {
					*gcFinHashSlotAt(t.ptr, hole) = *ce
					hole = cur
				}
				cur = (cur + 1) & mask
			}
			he := gcFinHashSlotAt(t.ptr, hole)
			he.key = 0
			he.denseIdx = 0
			t.count--
			return
		}
		slot = (slot + 1) & mask
	}
}

//go:nosplit
func (t *gcFinHashTable) rehashInto(dst *gcFinHashSlot, dstCap uintptr) {
	mask := dstCap - 1
	for i := uintptr(0); i < t.cap; i++ {
		s := gcFinHashSlotAt(t.ptr, i)
		if s.key == 0 {
			continue
		}
		slot := gcFinHashKey(s.key, mask)
		for {
			ds := gcFinHashSlotAt(dst, slot)
			if ds.key == 0 {
				*ds = *s
				break
			}
			slot = (slot + 1) & mask
		}
	}
}

// Caller holds gcFinLock; returns holding gcFinLock. OS page allocation occurs
// strictly outside gcFinLock.
//
//go:nosplit
func (t *gcFinHashTable) growLocked() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	if t.cap == 0 {
		t.ptr = t.boot
		t.cap = t.bootCap
		return nil, 0
	}
	maxCap := (^uintptr(0)) >> gcFinMaxCapShift
	slotSz := unsafe.Sizeof(gcFinHashSlot{})
	newCap := t.cap << 1
	for newCap > t.cap && newCap <= maxCap && (t.count+1)*2 > newCap {
		next := newCap << 1
		if next <= newCap {
			rtOOM()
		}
		newCap = next
	}
	if newCap <= t.cap || newCap > maxCap {
		rtOOM()
	}
	newBytes, ok := gcAlignPage(newCap * slotSz)
	if !ok {
		rtOOM()
	}
	gcFinLock.unlock()
	newBuf := osAllocPages(newBytes)
	if newBuf == nil {
		rtOOM()
	}
	gcFinLock.lock()
	if (t.count+1)*2 <= t.cap {
		gcFinLock.unlock()
		osFreePages(newBuf, newBytes)
		gcFinLock.lock()
		return nil, 0
	}
	actualCap := gcFinPow2FitCap(newCap, newBytes, slotSz)
	if actualCap <= t.cap || (t.count+1)*2 > actualCap {
		gcFinLock.unlock()
		osFreePages(newBuf, newBytes)
		gcFinLock.lock()
		return nil, 0
	}
	newPtr := (*gcFinHashSlot)(newBuf)
	t.rehashInto(newPtr, actualCap)
	if t.osBytes > 0 {
		oldBuf = unsafe.Pointer(t.ptr)
		oldBytes = t.osBytes
	} else if t.ptr == t.boot && t.boot != nil {
		memclrNoHeapPointers(unsafe.Pointer(t.boot), t.bootCap*slotSz)
	}
	t.ptr = newPtr
	t.cap = actualCap
	t.osBytes = newBytes
	return oldBuf, oldBytes
}

// Caller holds gcFinLock; returns holding gcFinLock. OS page allocation occurs
// strictly outside gcFinLock.
//
//go:nosplit
func gcFinGrowEntriesLocked() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	if gcFinPtr == nil || gcFinCap == 0 {
		gcFinPtr = &gcFinBoot[0]
		gcFinCap = gcFinBootCap
		return nil, 0
	}
	maxCap := (^uintptr(0)) >> gcFinMaxCapShift
	entrySz := unsafe.Sizeof(gcFinEntry{})
	newCap := gcFinCap << 1
	for newCap > gcFinCap && newCap <= maxCap && gcFinLen >= newCap {
		next := newCap << 1
		if next <= newCap {
			rtOOM()
		}
		newCap = next
	}
	if newCap <= gcFinCap || newCap > maxCap {
		rtOOM()
	}
	newBytes, ok := gcAlignPage(newCap * entrySz)
	if !ok {
		rtOOM()
	}
	gcFinLock.unlock()
	newBuf := osAllocPages(newBytes)
	if newBuf == nil {
		rtOOM()
	}
	gcFinLock.lock()
	if gcFinLen < gcFinCap {
		gcFinLock.unlock()
		osFreePages(newBuf, newBytes)
		gcFinLock.lock()
		return nil, 0
	}
	actualCap := gcFinPow2FitCap(newCap, newBytes, entrySz)
	if actualCap <= gcFinCap || gcFinLen >= actualCap {
		gcFinLock.unlock()
		osFreePages(newBuf, newBytes)
		gcFinLock.lock()
		return nil, 0
	}
	if gcFinLen > 0 {
		memmove(newBuf, unsafe.Pointer(gcFinPtr), gcFinLen*entrySz)
	}
	if gcFinOSB > 0 {
		oldBuf = unsafe.Pointer(gcFinPtr)
		oldBytes = gcFinOSB
	} else if gcFinPtr == &gcFinBoot[0] {
		memclrNoHeapPointers(unsafe.Pointer(&gcFinBoot[0]), unsafe.Sizeof(gcFinBoot))
	}
	gcFinPtr = (*gcFinEntry)(newBuf)
	gcFinCap = actualCap
	gcFinOSB = newBytes
	return oldBuf, oldBytes
}

// Caller holds gcFinLock; returns holding gcFinLock with room guaranteed in
// both gcFinPtr and idx. Replaced OS buffers are freed outside gcFinLock.
//
//go:nosplit
func gcFinEnsureRoomForInsertLocked(idx *gcFinHashTable) {
	for {
		if gcFinPtr == nil {
			gcFinPtr = &gcFinBoot[0]
			gcFinCap = gcFinBootCap
		}
		if idx.ptr == nil {
			idx.ptr = idx.boot
			idx.cap = idx.bootCap
		}
		if gcFinLen < gcFinCap && (idx.count+1)*2 <= idx.cap {
			return
		}
		if gcFinLen >= gcFinCap {
			oldBuf, oldBytes := gcFinGrowEntriesLocked()
			if oldBuf != nil {
				gcFinLock.unlock()
				osFreePages(oldBuf, oldBytes)
				gcFinLock.lock()
			}
			continue
		}
		oldBuf, oldBytes := idx.growLocked()
		if oldBuf != nil {
			gcFinLock.unlock()
			osFreePages(oldBuf, oldBytes)
			gcFinLock.lock()
		}
	}
}

// Caller holds gcFinLock or runs during STW (gcProcessFinalizers).
//
//go:nosplit
//go:nowritebarrierrec
func gcFinRemoveAt(i uintptr) {
	dead := *gcFinEntryAt(gcFinPtr, i)
	if dead.kind == gcFinKindFinalizer {
		gcFinObjIdx.deleteKey(uint64(uintptr(dead.objBase)))
	} else if dead.kind == gcFinKindCleanup {
		gcFinIDIdx.deleteKey(dead.id)
	}
	last := gcFinLen - 1
	if i != last {
		moved := *gcFinEntryAt(gcFinPtr, last)
		*gcFinEntryAt(gcFinPtr, i) = moved
		if moved.kind == gcFinKindFinalizer {
			gcFinObjIdx.updateDenseIdx(uint64(uintptr(moved.objBase)), i)
		} else if moved.kind == gcFinKindCleanup {
			gcFinIDIdx.updateDenseIdx(moved.id, i)
		}
	}
	memclrNoHeapPointers(unsafe.Pointer(gcFinEntryAt(gcFinPtr, last)), unsafe.Sizeof(gcFinEntry{}))
	gcFinLen = last
}

//go:nosplit
func (t *gcFinHashTable) needsShrink() bool {
	return t.osBytes > 0 && (t.count == 0 || (t.cap > t.bootCap && t.count*8 <= t.cap))
}

//go:nosplit
func gcFinNeedsShrinkLocked() bool {
	if osAllocChunkSize() < 1<<20 {
		return false
	}
	if gcFinLen == 0 {
		return gcFinOSB > 0 || gcFinObjIdx.osBytes > 0 || gcFinIDIdx.osBytes > 0
	}
	if gcFinOSB > 0 && gcFinCap > gcFinBootCap && gcFinLen*4 <= gcFinCap {
		return true
	}
	return gcFinObjIdx.needsShrink() || gcFinIDIdx.needsShrink()
}

// Caller holds gcFinLock; returns detached oversized OS buffer to free outside
// gcFinLock once live entries drop well below capacity.
//
//go:nosplit
func (t *gcFinHashTable) maybeShrinkLocked() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	if t.osBytes == 0 || t.boot == nil {
		return nil, 0
	}
	slotSz := unsafe.Sizeof(gcFinHashSlot{})
	if t.count == 0 {
		memclrNoHeapPointers(unsafe.Pointer(t.boot), t.bootCap*slotSz)
		oldBuf = unsafe.Pointer(t.ptr)
		oldBytes = t.osBytes
		t.ptr = t.boot
		t.cap = t.bootCap
		t.osBytes = 0
		return oldBuf, oldBytes
	}
	if t.cap <= t.bootCap || t.count*8 > t.cap {
		return nil, 0
	}
	targetCap := t.bootCap
	for targetCap<<1 < t.cap && t.count*4 > targetCap {
		targetCap <<= 1
	}
	if targetCap == t.bootCap {
		memclrNoHeapPointers(unsafe.Pointer(t.boot), t.bootCap*slotSz)
		t.rehashInto(t.boot, t.bootCap)
		oldBuf = unsafe.Pointer(t.ptr)
		oldBytes = t.osBytes
		t.ptr = t.boot
		t.cap = t.bootCap
		t.osBytes = 0
		return oldBuf, oldBytes
	}
	newBytes, ok := gcAlignPage(targetCap * slotSz)
	if !ok || newBytes >= t.osBytes {
		return nil, 0
	}
	gcFinLock.unlock()
	newBuf := osAllocPages(newBytes)
	gcFinLock.lock()
	if newBuf == nil {
		return nil, 0
	}
	if t.count == 0 && t.osBytes > 0 {
		memclrNoHeapPointers(unsafe.Pointer(t.boot), t.bootCap*slotSz)
		oldBuf = unsafe.Pointer(t.ptr)
		oldBytes = t.osBytes
		t.ptr = t.boot
		t.cap = t.bootCap
		t.osBytes = 0
		gcFinLock.unlock()
		osFreePages(newBuf, newBytes)
		gcFinLock.lock()
		return oldBuf, oldBytes
	}
	actualCap := gcFinPow2FitCap(targetCap, newBytes, slotSz)
	if t.osBytes > 0 && newBytes < t.osBytes && t.cap > actualCap && t.count > 0 && t.count*4 <= actualCap && actualCap*slotSz <= newBytes {
		t.rehashInto((*gcFinHashSlot)(newBuf), actualCap)
		oldBuf = unsafe.Pointer(t.ptr)
		oldBytes = t.osBytes
		t.ptr = (*gcFinHashSlot)(newBuf)
		t.cap = actualCap
		t.osBytes = newBytes
		return oldBuf, oldBytes
	}
	gcFinLock.unlock()
	osFreePages(newBuf, newBytes)
	gcFinLock.lock()
	return nil, 0
}

// Caller holds gcFinLock; returns detached oversized OS buffer to free outside
// gcFinLock once gcFinLen drops well below gcFinCap.
//
//go:nosplit
func gcFinMaybeShrinkEntriesLocked() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	if gcFinOSB == 0 {
		return nil, 0
	}
	entrySz := unsafe.Sizeof(gcFinEntry{})
	if gcFinLen == 0 {
		memclrNoHeapPointers(unsafe.Pointer(&gcFinBoot[0]), unsafe.Sizeof(gcFinBoot))
		oldBuf = unsafe.Pointer(gcFinPtr)
		oldBytes = gcFinOSB
		gcFinPtr = &gcFinBoot[0]
		gcFinCap = gcFinBootCap
		gcFinOSB = 0
		return oldBuf, oldBytes
	}
	if gcFinCap <= gcFinBootCap || gcFinLen*4 > gcFinCap {
		return nil, 0
	}
	if gcFinLen*2 <= gcFinBootCap {
		memmove(unsafe.Pointer(&gcFinBoot[0]), unsafe.Pointer(gcFinPtr), gcFinLen*entrySz)
		if gcFinLen < gcFinBootCap {
			memclrNoHeapPointers(unsafe.Pointer(gcFinEntryAt(&gcFinBoot[0], gcFinLen)), (gcFinBootCap-gcFinLen)*entrySz)
		}
		oldBuf = unsafe.Pointer(gcFinPtr)
		oldBytes = gcFinOSB
		gcFinPtr = &gcFinBoot[0]
		gcFinCap = gcFinBootCap
		gcFinOSB = 0
		return oldBuf, oldBytes
	}
	targetCap := uintptr(gcFinBootCap)
	for targetCap<<1 < gcFinCap && gcFinLen*2 > targetCap {
		targetCap <<= 1
	}
	newBytes, ok := gcAlignPage(targetCap * entrySz)
	if !ok || newBytes >= gcFinOSB {
		return nil, 0
	}
	gcFinLock.unlock()
	newBuf := osAllocPages(newBytes)
	gcFinLock.lock()
	if newBuf == nil {
		return nil, 0
	}
	if gcFinLen == 0 && gcFinOSB > 0 {
		memclrNoHeapPointers(unsafe.Pointer(&gcFinBoot[0]), unsafe.Sizeof(gcFinBoot))
		oldBuf = unsafe.Pointer(gcFinPtr)
		oldBytes = gcFinOSB
		gcFinPtr = &gcFinBoot[0]
		gcFinCap = gcFinBootCap
		gcFinOSB = 0
		gcFinLock.unlock()
		osFreePages(newBuf, newBytes)
		gcFinLock.lock()
		return oldBuf, oldBytes
	}
	actualCap := gcFinPow2FitCap(targetCap, newBytes, entrySz)
	if gcFinOSB > 0 && newBytes < gcFinOSB && gcFinCap > actualCap && gcFinLen > 0 && gcFinLen*2 <= actualCap && actualCap*entrySz <= newBytes {
		memmove(newBuf, unsafe.Pointer(gcFinPtr), gcFinLen*entrySz)
		oldBuf = unsafe.Pointer(gcFinPtr)
		oldBytes = gcFinOSB
		gcFinPtr = (*gcFinEntry)(newBuf)
		gcFinCap = actualCap
		gcFinOSB = newBytes
		return oldBuf, oldBytes
	}
	gcFinLock.unlock()
	osFreePages(newBuf, newBytes)
	gcFinLock.lock()
	return nil, 0
}

// Caller holds gcFinLock; returns any detached OS buffers to free outside
// gcFinLock via gcFinFreeDetached.
//
//go:nosplit
func gcFinMaybeShrinkLocked() (oldEnt unsafe.Pointer, oldEntB uintptr, oldObj unsafe.Pointer, oldObjB uintptr, oldID unsafe.Pointer, oldIDB uintptr) {
	if osAllocChunkSize() < 1<<20 {
		return nil, 0, nil, 0, nil, 0
	}
	oldEnt, oldEntB = gcFinMaybeShrinkEntriesLocked()
	oldObj, oldObjB = gcFinObjIdx.maybeShrinkLocked()
	oldID, oldIDB = gcFinIDIdx.maybeShrinkLocked()
	return oldEnt, oldEntB, oldObj, oldObjB, oldID, oldIDB
}

//go:nosplit
func gcFinFreeDetached(a unsafe.Pointer, ab uintptr, b unsafe.Pointer, bb uintptr, c unsafe.Pointer, cb uintptr) {
	if a != nil && ab > 0 {
		osFreePages(a, ab)
	}
	if b != nil && bb > 0 {
		osFreePages(b, bb)
	}
	if c != nil && cb > 0 {
		osFreePages(c, cb)
	}
}
