//go:build llgo && !(embedded && gc_nogc) && !(embedded && sched_none)

package runtime

import "unsafe"

// Go 1.21+ runtime.Pinner backed by a lock-safe, reference-counted unmanaged
// open-addressed strong-root pin table (gcPinTable).
//
// All package globals are prefixed with `gcPin` so Stage 6's isGCTrackedGlobal
// excludes unmanaged metadata from automatic scanning; instead, gcScanPinnedRoots
// shades every pinned object base during STW mark so pinned Go heap objects
// stay unconditionally alive and unmoved across arbitrary GC cycles until
// Pinner.Unpin decrements their pin count to zero.

const (
	pinnerRefStoreSize = 5
	gcPinBootCap       = 128 // Power of two; zero OS allocation for <= 64 live pins
)

// A Pinner is a set of Go objects each pinned to a fixed location in memory.
// The [Pinner.Pin] method pins one object, while [Pinner.Unpin] unpins all
// pinned objects. The zero value of Pinner is ready to use and may be reused
// after calling Unpin.
type Pinner struct {
	*pinner
}

type pinner struct {
	refs     []uintptr
	refStore [pinnerRefStoreSize]uintptr
}

type gcPinEntry struct {
	objBase unsafe.Pointer
	count   uint64
}

var (
	gcPinLock rtMutex
	gcPinBoot [gcPinBootCap]gcPinEntry
	gcPinPtr  *gcPinEntry
	gcPinLen  uintptr
	gcPinCap  uintptr
	gcPinOSB  uintptr
)

//go:nosplit
func gcPinEntryAt(base *gcPinEntry, i uintptr) *gcPinEntry {
	return (*gcPinEntry)(unsafe.Add(unsafe.Pointer(base), i*unsafe.Sizeof(gcPinEntry{})))
}

//go:nosplit
func gcPinHashSlot(base unsafe.Pointer, mask uintptr) uintptr {
	h := uint64(uintptr(base)) * 0x9e3779b97f4a7c15
	return uintptr(h^(h>>32)) & mask
}

// Caller holds gcPinLock; returns holding gcPinLock. OS page allocation and
// reclamation occur strictly outside gcPinLock.
//
//go:nosplit
func gcPinEnsureRoomLocked() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	for {
		if gcPinPtr == nil {
			gcPinPtr = &gcPinBoot[0]
			gcPinCap = gcPinBootCap
			return nil, 0
		}
		if (gcPinLen+1)*2 <= gcPinCap {
			return nil, 0
		}
		entrySz := unsafe.Sizeof(gcPinEntry{})
		newCap := gcPinCap * 2
		if newCap < gcPinCap || newCap > (^uintptr(0))/entrySz {
			rtOOM()
		}
		newBytes, ok := gcAlignPage(newCap * entrySz)
		if !ok {
			rtOOM()
		}
		gcPinLock.unlock()
		newBuf := osAllocPages(newBytes)
		if newBuf == nil {
			rtOOM()
		}
		gcPinLock.lock()
		if gcPinPtr != nil && (gcPinLen+1)*2 <= gcPinCap {
			gcPinLock.unlock()
			osFreePages(newBuf, newBytes)
			gcPinLock.lock()
			return nil, 0
		}
		maxEntries := newBytes / entrySz
		if gcPinCap >= maxEntries || (gcPinLen+1)*2 > maxEntries {
			gcPinLock.unlock()
			osFreePages(newBuf, newBytes)
			gcPinLock.lock()
			continue
		}
		// Keep capacity a strict power of two for O(1) bitmask probing.
		actualCap := gcPinCap * 2
		for actualCap*2 <= maxEntries {
			actualCap *= 2
		}
		newPtr := (*gcPinEntry)(newBuf)
		newMask := actualCap - 1
		if gcPinPtr != nil {
			for i := uintptr(0); i < gcPinCap; i++ {
				e := gcPinEntryAt(gcPinPtr, i)
				if e.objBase == nil || e.count == 0 {
					continue
				}
				slot := gcPinHashSlot(e.objBase, newMask)
				for {
					dst := gcPinEntryAt(newPtr, slot)
					if dst.objBase == nil {
						*dst = *e
						break
					}
					slot = (slot + 1) & newMask
				}
			}
		}
		if gcPinOSB > 0 {
			oldBuf = unsafe.Pointer(gcPinPtr)
			oldBytes = gcPinOSB
		}
		gcPinPtr = newPtr
		gcPinCap = actualCap
		gcPinOSB = newBytes
		return oldBuf, oldBytes
	}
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
	oldBuf, oldBytes := gcPinEnsureRoomLocked()
	mask := gcPinCap - 1
	slot := gcPinHashSlot(base, mask)
	for {
		e := gcPinEntryAt(gcPinPtr, slot)
		if e.objBase == base {
			e.count++
			break
		}
		if e.objBase == nil {
			e.objBase = base
			e.count = 1
			gcPinLen++
			break
		}
		slot = (slot + 1) & mask
	}
	gcPinLock.unlock()
	if oldBuf != nil {
		osFreePages(oldBuf, oldBytes)
	}
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		gcShade(base)
	}
	keepAlive(ptr)
	return base, true
}

// pinnerUnpin decrements the strong-root pin count for base (canonical heap
// object base returned by pinnerPin) and removes the entry via backward-shift
// deletion once its reference count reaches zero.
//
//go:nosplit
func pinnerUnpin(base unsafe.Pointer) {
	if base == nil {
		return
	}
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
			// Remove slot using Knuth Algorithm R backward-shift deletion so
			// lookup probe chains stay contiguous with zero tombstones.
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
			gcPinLen--
			gcPinLock.unlock()
			return
		}
		slot = (slot + 1) & mask
	}
}

// isPinned reports whether ptr is either a non-heap global/static address or a
// Go heap object currently pinned in gcPinTable.
//
//go:nosplit
func isPinned(ptr unsafe.Pointer) bool {
	if ptr == nil {
		return false
	}
	gcHeapLock.lock()
	_, _, base, ok := gcFindObject(ptr)
	gcHeapLock.unlock()
	if !ok || base == nil {
		return true
	}
	gcPinLock.lock()
	pinned := false
	if gcPinPtr != nil && gcPinLen > 0 {
		mask := gcPinCap - 1
		slot := gcPinHashSlot(base, mask)
		for {
			e := gcPinEntryAt(gcPinPtr, slot)
			if e.objBase == nil {
				break
			}
			if e.objBase == base && e.count > 0 {
				pinned = true
				break
			}
			slot = (slot + 1) & mask
		}
	}
	gcPinLock.unlock()
	keepAlive(ptr)
	return pinned
}

// gcScanPinnedRoots shades every currently pinned Go heap object during STW
// mark so pinned objects remain alive and unmoved across arbitrary GC cycles.
//
//go:nosplit
func gcScanPinnedRoots() {
	if gcPinLen == 0 || gcPinPtr == nil {
		return
	}
	for i := uintptr(0); i < gcPinCap; i++ {
		e := gcPinEntryAt(gcPinPtr, i)
		if e.objBase != nil && e.count > 0 {
			gcShade(e.objBase)
		}
	}
}

func pinnerFinalize(i *pinner) {
	if i != nil {
		i.unpin()
	}
}

// Pin pins a Go object, preventing it from being moved or freed by the garbage
// collector until the [Pinner.Unpin] method has been called.
// Pinning a non-Go pointer (e.g. C malloc, stack, global, or typed nil) is a no-op.
func (p *Pinner) Pin(pointer any) {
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
		p.refs = p.refStore[:0]
		SetFinalizer(p.pinner, pinnerFinalize)
	}
	if base, ok := pinnerPin(ef.data); ok {
		p.refs = append(p.refs, uintptr(base))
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
	if p == nil || len(p.refs) == 0 {
		return
	}
	for i := 0; i < len(p.refs); i++ {
		addr := p.refs[i]
		p.refs[i] = 0
		if addr != 0 {
			pinnerUnpin(unsafe.Pointer(addr))
		}
	}
	p.refStore = [pinnerRefStoreSize]uintptr{}
	p.refs = p.refStore[:0]
}
