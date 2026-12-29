//go:build llgo && !(embedded && gc_nogc) && !(embedded && sched_none)

package runtime

import "unsafe"

// Go 1.21+ runtime.Pinner backed by a lock-safe, reference-counted unmanaged
// hash index + dense live-root array (gcPinTable / gcPinLive).
//
// All package globals are prefixed with `gcPin` so Stage 6's isGCTrackedGlobal
// excludes unmanaged metadata from automatic scanning; instead, gcScanPinnedRoots
// iterates strictly over the dense live array in O(live pins) during STW mark.
// Both the hash index and dense live array shrink and return OS pages outside
// gcPinLock after a pin burst drops back down.

const (
	pinnerRefStoreSize = 5
	gcPinBootCap       = 128 // Power of two; zero OS allocation for <= 64 live pins
	gcPinLiveBootCap   = 64
)

// A Pinner is a set of Go objects each pinned to a fixed location in memory.
// The [Pinner.Pin] method pins one object, while [Pinner.Unpin] unpins all
// pinned objects. The zero value of Pinner is ready to use and may be reused
// after calling Unpin.
type Pinner struct {
	*pinner
}

// Avoid storing a self-interior slice header (e.g. refs = refStore[:0]) inside
// pinner: gcProcessFinalizers Pass 0 scans outgoing pointers of unmarked
// finalizer targets, so a self-interior pointer would mark pinner itself and
// suppress pinnerFinalize. Keeping inlineLen + overflow avoids any self-pointer
// while preserving zero extra allocations for <= pinnerRefStoreSize pins.
type pinner struct {
	inlineLen int
	refStore  [pinnerRefStoreSize]uintptr
	overflow  []uintptr
}

type gcPinEntry struct {
	objBase  unsafe.Pointer
	count    uint64
	denseIdx uintptr
}

var (
	gcPinLock     rtMutex
	gcPinBoot     [gcPinBootCap]gcPinEntry
	gcPinPtr      *gcPinEntry
	gcPinLen      uintptr
	gcPinCap      uintptr
	gcPinOSB      uintptr
	gcPinLiveBoot [gcPinLiveBootCap]unsafe.Pointer
	gcPinLivePtr  *unsafe.Pointer
	gcPinLiveCap  uintptr
	gcPinLiveOSB  uintptr
)

//go:nosplit
func gcPinEntryAt(base *gcPinEntry, i uintptr) *gcPinEntry {
	return (*gcPinEntry)(unsafe.Add(unsafe.Pointer(base), i*unsafe.Sizeof(gcPinEntry{})))
}

//go:nosplit
func gcPinLiveAt(base *unsafe.Pointer, i uintptr) *unsafe.Pointer {
	return (*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(base), i*unsafe.Sizeof(unsafe.Pointer(nil))))
}

//go:nosplit
func gcPinHashSlot(base unsafe.Pointer, mask uintptr) uintptr {
	h := uint64(uintptr(base)) * 0x9e3779b97f4a7c15
	return uintptr(h^(h>>32)) & mask
}

//go:nosplit
func gcPinRehashInto(dst *gcPinEntry, dstCap uintptr) {
	mask := dstCap - 1
	for i := uintptr(0); i < gcPinCap; i++ {
		e := gcPinEntryAt(gcPinPtr, i)
		if e.objBase == nil || e.count == 0 {
			continue
		}
		slot := gcPinHashSlot(e.objBase, mask)
		for {
			de := gcPinEntryAt(dst, slot)
			if de.objBase == nil {
				*de = *e
				break
			}
			slot = (slot + 1) & mask
		}
	}
}

// gcPinFreeBufs frees up to two detached OS page buffers strictly outside gcPinLock.
//
//go:nosplit
func gcPinFreeBufs(b0 unsafe.Pointer, sz0 uintptr, b1 unsafe.Pointer, sz1 uintptr) {
	if b0 != nil && sz0 > 0 {
		osFreePages(b0, sz0)
	}
	if b1 != nil && sz1 > 0 {
		osFreePages(b1, sz1)
	}
}

// Caller holds gcPinLock; returns holding gcPinLock with BOTH
// (gcPinLen+1)*2 <= gcPinCap and gcPinLen < gcPinLiveCap guaranteed
// simultaneously, plus up to two detached OS buffers for the caller to free
// after releasing gcPinLock. Every osAllocPages and osFreePages call executes
// strictly outside gcPinLock.
//
//go:nosplit
func gcPinEnsureCapacityLocked() (oldHash unsafe.Pointer, oldHashB uintptr, oldLive unsafe.Pointer, oldLiveB uintptr) {
	for {
		if gcPinPtr == nil {
			gcPinPtr = &gcPinBoot[0]
			gcPinCap = gcPinBootCap
		}
		if gcPinLivePtr == nil {
			gcPinLivePtr = &gcPinLiveBoot[0]
			gcPinLiveCap = gcPinLiveBootCap
		}
		needHash := (gcPinLen+1)*2 > gcPinCap
		needLive := gcPinLen >= gcPinLiveCap
		if !needHash && !needLive {
			return oldHash, oldHashB, oldLive, oldLiveB
		}

		var hashBytes, liveBytes uintptr
		if needHash {
			entrySz := unsafe.Sizeof(gcPinEntry{})
			newCap := gcPinCap * 2
			for (gcPinLen+1)*2 > newCap {
				if newCap > (^uintptr(0))/2 {
					rtOOM()
				}
				newCap *= 2
			}
			if newCap < gcPinCap || newCap > (^uintptr(0))/entrySz {
				rtOOM()
			}
			var ok bool
			hashBytes, ok = gcAlignPage(newCap * entrySz)
			if !ok {
				rtOOM()
			}
		}
		if needLive {
			ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
			newCap := gcPinLiveCap * 2
			for gcPinLen >= newCap {
				if newCap > (^uintptr(0))/2 {
					rtOOM()
				}
				newCap *= 2
			}
			if newCap < gcPinLiveCap || newCap > (^uintptr(0))/ptrSz {
				rtOOM()
			}
			var ok bool
			liveBytes, ok = gcAlignPage(newCap * ptrSz)
			if !ok {
				rtOOM()
			}
		}

		prevH, prevHB, prevL, prevLB := oldHash, oldHashB, oldLive, oldLiveB
		oldHash, oldHashB, oldLive, oldLiveB = nil, 0, nil, 0
		gcPinLock.unlock()
		gcPinFreeBufs(prevH, prevHB, prevL, prevLB)
		var newHashBuf, newLiveBuf unsafe.Pointer
		if hashBytes > 0 {
			newHashBuf = osAllocPages(hashBytes)
			if newHashBuf == nil {
				rtOOM()
			}
		}
		if liveBytes > 0 {
			newLiveBuf = osAllocPages(liveBytes)
			if newLiveBuf == nil {
				if newHashBuf != nil {
					osFreePages(newHashBuf, hashBytes)
				}
				rtOOM()
			}
		}
		gcPinLock.lock()

		if newHashBuf != nil {
			if gcPinPtr == nil {
				gcPinPtr = &gcPinBoot[0]
				gcPinCap = gcPinBootCap
			}
			entrySz := unsafe.Sizeof(gcPinEntry{})
			maxEntries := hashBytes / entrySz
			installed := false
			if (gcPinLen+1)*2 > gcPinCap && maxEntries >= gcPinCap*2 {
				actualCap := gcPinCap * 2
				for actualCap*2 <= maxEntries {
					actualCap *= 2
				}
				if (gcPinLen+1)*2 <= actualCap {
					newPtr := (*gcPinEntry)(newHashBuf)
					gcPinRehashInto(newPtr, actualCap)
					if gcPinOSB > 0 {
						oldHash, oldHashB = unsafe.Pointer(gcPinPtr), gcPinOSB
					}
					gcPinPtr, gcPinCap, gcPinOSB = newPtr, actualCap, hashBytes
					installed = true
				}
			}
			if !installed {
				oldHash, oldHashB = newHashBuf, hashBytes
			}
		}

		if newLiveBuf != nil {
			if gcPinLivePtr == nil {
				gcPinLivePtr = &gcPinLiveBoot[0]
				gcPinLiveCap = gcPinLiveBootCap
			}
			ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
			maxEntries := liveBytes / ptrSz
			installed := false
			if gcPinLen >= gcPinLiveCap && maxEntries > gcPinLiveCap && gcPinLen < maxEntries {
				if gcPinLen > 0 {
					memmove(newLiveBuf, unsafe.Pointer(gcPinLivePtr), gcPinLen*ptrSz)
				}
				if gcPinLiveOSB > 0 {
					oldLive, oldLiveB = unsafe.Pointer(gcPinLivePtr), gcPinLiveOSB
				}
				gcPinLivePtr, gcPinLiveCap, gcPinLiveOSB = (*unsafe.Pointer)(newLiveBuf), maxEntries, liveBytes
				installed = true
			}
			if !installed {
				oldLive, oldLiveB = newLiveBuf, liveBytes
			}
		}
	}
}

// Caller holds gcPinLock; returns detached oversized OS buffers to free outside
// gcPinLock when the live count drops well below capacity.
//
//go:nosplit
func gcPinMaybeShrinkLocked() (oldHash unsafe.Pointer, oldHashB uintptr, oldLive unsafe.Pointer, oldLiveB uintptr) {
	if gcPinLen == 0 {
		if gcPinOSB > 0 {
			oldHash, oldHashB = unsafe.Pointer(gcPinPtr), gcPinOSB
			memclrNoHeapPointers(unsafe.Pointer(&gcPinBoot[0]), unsafe.Sizeof(gcPinBoot))
			gcPinPtr, gcPinCap, gcPinOSB = &gcPinBoot[0], gcPinBootCap, 0
		}
		if gcPinLiveOSB > 0 {
			oldLive, oldLiveB = unsafe.Pointer(gcPinLivePtr), gcPinLiveOSB
			gcPinLivePtr, gcPinLiveCap, gcPinLiveOSB = &gcPinLiveBoot[0], gcPinLiveBootCap, 0
		}
		return oldHash, oldHashB, oldLive, oldLiveB
	}
	if gcPinOSB > 0 && gcPinCap > gcPinBootCap && gcPinLen*8 <= gcPinCap {
		targetCap := uintptr(gcPinBootCap)
		for targetCap*2 < gcPinCap && gcPinLen*4 > targetCap {
			targetCap *= 2
		}
		if targetCap == gcPinBootCap {
			// Require 2x hysteresis (gcPinLen <= gcPinBootCap/4 == 32) so
			// workloads oscillating around 64 live pins never thrash boot <-> OS.
			if gcPinLen*4 <= gcPinBootCap {
				memclrNoHeapPointers(unsafe.Pointer(&gcPinBoot[0]), unsafe.Sizeof(gcPinBoot))
				gcPinRehashInto(&gcPinBoot[0], gcPinBootCap)
				oldHash, oldHashB = unsafe.Pointer(gcPinPtr), gcPinOSB
				gcPinPtr, gcPinCap, gcPinOSB = &gcPinBoot[0], gcPinBootCap, 0
			}
		} else {
			entrySz := unsafe.Sizeof(gcPinEntry{})
			if newBytes, ok := gcAlignPage(targetCap * entrySz); ok && newBytes < gcPinOSB {
				gcPinLock.unlock()
				newBuf := osAllocPages(newBytes)
				gcPinLock.lock()
				if newBuf != nil {
					if gcPinOSB > newBytes && gcPinCap > targetCap && gcPinLen*4 <= targetCap && targetCap <= newBytes/entrySz {
						gcPinRehashInto((*gcPinEntry)(newBuf), targetCap)
						oldHash, oldHashB = unsafe.Pointer(gcPinPtr), gcPinOSB
						gcPinPtr, gcPinCap, gcPinOSB = (*gcPinEntry)(newBuf), targetCap, newBytes
					} else {
						oldHash, oldHashB = newBuf, newBytes
					}
				}
			}
		}
	}
	if gcPinLiveOSB > 0 && gcPinLiveCap > gcPinLiveBootCap && gcPinLen*4 <= gcPinLiveCap {
		ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
		if gcPinLen <= gcPinLiveBootCap/2 {
			memmove(unsafe.Pointer(&gcPinLiveBoot[0]), unsafe.Pointer(gcPinLivePtr), gcPinLen*ptrSz)
			oldLive, oldLiveB = unsafe.Pointer(gcPinLivePtr), gcPinLiveOSB
			gcPinLivePtr, gcPinLiveCap, gcPinLiveOSB = &gcPinLiveBoot[0], gcPinLiveBootCap, 0
		} else {
			targetLive := gcPinLiveCap / 2
			if targetLive < gcPinLiveBootCap {
				targetLive = gcPinLiveBootCap
			}
			if newBytes, ok := gcAlignPage(targetLive * ptrSz); ok && newBytes < gcPinLiveOSB {
				gcPinLock.unlock()
				newBuf := osAllocPages(newBytes)
				gcPinLock.lock()
				if newBuf != nil {
					maxEntries := newBytes / ptrSz
					if gcPinLiveOSB > newBytes && gcPinLiveCap > maxEntries && gcPinLen <= maxEntries {
						memmove(newBuf, unsafe.Pointer(gcPinLivePtr), gcPinLen*ptrSz)
						oldLive, oldLiveB = unsafe.Pointer(gcPinLivePtr), gcPinLiveOSB
						gcPinLivePtr, gcPinLiveCap, gcPinLiveOSB = (*unsafe.Pointer)(newBuf), maxEntries, newBytes
					} else {
						oldLive, oldLiveB = newBuf, newBytes
					}
				}
			}
		}
	}
	return oldHash, oldHashB, oldLive, oldLiveB
}

// pinnerPin resolves ptr to its owning GC heap object and increments its strong
// root pin reference count. Returns the canonical base address and true iff ptr
// points into the Go GC heap; non-Go, C, stack, global, and nil pointers are
// ignored and return (nil, false).
//
//go:nosplit
func pinnerPin(ptr unsafe.Pointer) (unsafe.Pointer, bool) {
	if ptr == nil {
		return nil, false
	}
	gcHeapLock.lock()
	_, _, base, ok := gcFindObject(ptr)
	gcHeapLock.unlock()
	if !ok || base == nil {
		return nil, false
	}
	gcPinLock.lock()
	oldHash, oldHashB, oldLive, oldLiveB := gcPinEnsureCapacityLocked()
	mask := gcPinCap - 1
	slot := gcPinHashSlot(base, mask)
	for {
		e := gcPinEntryAt(gcPinPtr, slot)
		if e.objBase == base {
			e.count++
			break
		}
		if e.objBase == nil {
			idx := gcPinLen
			*gcPinLiveAt(gcPinLivePtr, idx) = base
			e.objBase = base
			e.count = 1
			e.denseIdx = idx
			gcPinLen++
			break
		}
		slot = (slot + 1) & mask
	}
	gcPinLock.unlock()
	gcPinFreeBufs(oldHash, oldHashB, oldLive, oldLiveB)
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		gcShade(base)
	}
	keepAlive(ptr)
	return base, true
}

// pinnerUnpin decrements the strong-root pin count for base (canonical heap
// object base returned by pinnerPin), removes the entry via O(1) dense swap-
// remove and Knuth backward-shift deletion once its count reaches zero, and
// shrinks oversized tables outside gcPinLock.
//
//go:nosplit
func pinnerUnpin(base unsafe.Pointer) {
	if base == nil {
		return
	}
	var oldHash, oldLive unsafe.Pointer
	var oldHashB, oldLiveB uintptr
	gcPinLock.lock()
	if gcPinPtr == nil || gcPinLen == 0 {
		gcPinLock.unlock()
		return
	}
	mask := gcPinCap - 1
	slot := gcPinHashSlot(base, mask)
	for {
		e := gcPinEntryAt(gcPinPtr, slot)
		if e.objBase == nil {
			gcPinLock.unlock()
			return
		}
		if e.objBase == base {
			if e.count > 1 {
				e.count--
				gcPinLock.unlock()
				return
			}
			deadIdx := e.denseIdx
			lastIdx := gcPinLen - 1
			if deadIdx != lastIdx {
				movedBase := *gcPinLiveAt(gcPinLivePtr, lastIdx)
				*gcPinLiveAt(gcPinLivePtr, deadIdx) = movedBase
				mSlot := gcPinHashSlot(movedBase, mask)
				for step := uintptr(0); step < gcPinCap; step++ {
					me := gcPinEntryAt(gcPinPtr, mSlot)
					if me.objBase == movedBase {
						me.denseIdx = deadIdx
						break
					}
					if me.objBase == nil {
						break
					}
					mSlot = (mSlot + 1) & mask
				}
			}
			*gcPinLiveAt(gcPinLivePtr, lastIdx) = nil

			hole := slot
			cur := (hole + 1) & mask
			for {
				ce := gcPinEntryAt(gcPinPtr, cur)
				if ce.objBase == nil {
					break
				}
				home := gcPinHashSlot(ce.objBase, mask)
				if (cur-home)&mask >= (cur-hole)&mask {
					*gcPinEntryAt(gcPinPtr, hole) = *ce
					hole = cur
				}
				cur = (cur + 1) & mask
			}
			he := gcPinEntryAt(gcPinPtr, hole)
			he.objBase = nil
			he.count = 0
			he.denseIdx = 0
			gcPinLen--
			oldHash, oldHashB, oldLive, oldLiveB = gcPinMaybeShrinkLocked()
			gcPinLock.unlock()
			gcPinFreeBufs(oldHash, oldHashB, oldLive, oldLiveB)
			return
		}
		slot = (slot + 1) & mask
	}
}

// gcScanPinnedRoots shades every currently pinned Go heap object during STW
// mark in O(live pins) over the dense gcPinLivePtr array.
//
//go:nosplit
func gcScanPinnedRootsImpl() {
	if gcPinLen == 0 || gcPinLivePtr == nil {
		return
	}
	for i := uintptr(0); i < gcPinLen; i++ {
		if p := *gcPinLiveAt(gcPinLivePtr, i); p != nil {
			gcShade(p)
		}
	}
}

// rtReadPinnerStats reports live pin count and current hash/live table
// capacities for diagnostics and shrink regression tests.
//
//go:nosplit
func rtReadPinnerStats(live, tableCap, liveCap *uintptr) {
	gcPinLock.lock()
	if live != nil {
		*live = gcPinLen
	}
	if tableCap != nil {
		*tableCap = gcPinCap
	}
	if liveCap != nil {
		*liveCap = gcPinLiveCap
	}
	gcPinLock.unlock()
}

// pinnerFinalize enforces stdlib runtime.Pinner's contract: abandoning a Pinner
// with active pinned references is a fatal error because C may still hold the
// pinned address.
func pinnerFinalize(i *pinner) {
	if i != nil && (i.inlineLen != 0 || len(i.overflow) != 0) {
		rtFatalWrite("fatal error: runtime.Pinner: found leaking pinned pointer; forgot to call Unpin()?\n")
		osExit(2)
	}
}

// Pin pins a Go object, preventing it from being moved or freed by the garbage
// collector until the [Pinner.Unpin] method has been called.
// Pinning a non-Go pointer (e.g. C malloc, stack, global, or typed nil) is a no-op.
func (p *Pinner) Pin(pointer any) {
	rtSetOptionalHook(&gcHookScanPinnedRoots, rtFuncVal0Ptr(gcScanPinnedRootsImpl))
	ef := *(*efaceWord)(unsafe.Pointer(&pointer))
	if ef.typ == nil {
		rtRuntimeErrorPanic("runtime.Pinner: argument is nil")
		return
	}
	rt := (*rtABIType)(ef.typ)
	kind := rt.kind & abiKindMask
	if kind != abiKindPointer && kind != abiKindUnsafePtr {
		rtRuntimeErrorPanic("runtime.Pinner: argument is not a pointer: " + rtTypeName(rt))
		return
	}
	if p.pinner == nil {
		p.pinner = new(pinner)
		SetFinalizer(p.pinner, pinnerFinalize)
	}
	if base, ok := pinnerPin(ef.data); ok {
		if p.inlineLen < pinnerRefStoreSize {
			p.refStore[p.inlineLen] = uintptr(base)
			p.inlineLen++
		} else {
			p.overflow = append(p.overflow, uintptr(base))
		}
	}
}

// Unpin unpins all pinned objects of the [Pinner].
// Calling Unpin multiple times or on a zero Pinner is safe and idempotent.
func (p *Pinner) Unpin() {
	if p == nil || p.pinner == nil {
		return
	}
	p.pinner.unpin()
}

func (p *pinner) unpin() {
	if p == nil || (p.inlineLen == 0 && len(p.overflow) == 0) {
		return
	}
	for i := 0; i < p.inlineLen; i++ {
		addr := p.refStore[i]
		p.refStore[i] = 0
		if addr != 0 {
			pinnerUnpin(unsafe.Pointer(addr))
		}
	}
	p.inlineLen = 0
	for i := 0; i < len(p.overflow); i++ {
		addr := p.overflow[i]
		p.overflow[i] = 0
		if addr != 0 {
			pinnerUnpin(unsafe.Pointer(addr))
		}
	}
	p.overflow = nil
}
