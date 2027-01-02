//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Precise coroutine frame descriptor registry and O(1) open-addressing hash
// lookup keyed by resume function code address (coroFrameHeader.resume).
//
// Compiler-lowered packages register static intrusive descriptor nodes in O(1)
// via gcRegisterCoroDescNode(&node) with zero heap allocation; gcCoroDescEnsureHash
// materializes an unmanaged osAllocPages hash table once before GC scanning so
// gcScanCoroFrameChain looks up every compiled coroutine frame in O(1).

const (
	gcCoroPtrShift uint = uint(2 + (^uintptr(0) >> 63)) // 3 on 64-bit, 2 on 32-bit
)

// gcCoroFrameDesc associates a coroutine resume PC with its exact pointer
// prefix size and pointer bitmap (1 bit per Go pointer word; bit 0 = Child).
// Layout MUST match internal/lower/gc_roots.go (4 Go words).
type gcCoroFrameDesc struct {
	resumePC  uintptr
	ptrData   uintptr
	ptrBitmap *byte
	bitmapLen uintptr
}

// gcCoroDescNode links one compiler-emitted static coroutine frame descriptor
// co-located in the same shard as its owner and resume function so resume
// symbols stay LinkInternal across CGU sharding and dead coroutines remain
// strippable by linker GC-sections. Layout MUST match internal/lower/gc_roots.go
// (6 Go words; desc starts at offset 2*ws on 32-bit, 64-bit, and Wasm32).
type gcCoroDescNode struct {
	next       *gcCoroDescNode
	registered uint32
	desc       gcCoroFrameDesc
}

type gcCoroHashSlot struct {
	resumePC uintptr
	desc     *gcCoroFrameDesc
}

var (
	// Static compiler-registered coroutine frame descriptor node list.
	gcCoroDescNodes      *gcCoroDescNode
	gcCoroDescHashedHead *gcCoroDescNode
	gcCoroDescTotal      uintptr
	gcCoroDescHashDirty  uint32

	// Dynamic registration array (used by runtime unit tests or dynamic hooks).
	gcCoroDescsBoot [gcCoroDescsBootCap]gcCoroFrameDesc
	gcCoroDescsPtr  *gcCoroFrameDesc
	gcCoroDescsLen  uintptr
	gcCoroDescsCap  uintptr
	gcCoroDescsOSB  uintptr

	// Unmanaged open-addressing power-of-two hash table for O(1) resumePC lookup.
	gcCoroHashBoot [gcCoroHashMinCap]gcCoroHashSlot
	gcCoroHashPtr  *gcCoroHashSlot
	gcCoroHashMask uintptr
	gcCoroHashCap  uintptr
	gcCoroHashOSB  uintptr

	// Diagnostic counters for precise vs conservative coroutine frame scans.
	gcCoroPreciseScans  uint64
	gcCoroFallbackScans uint64
)

//go:nosplit
func gcCoroDescAt(i uintptr) *gcCoroFrameDesc {
	return (*gcCoroFrameDesc)(unsafe.Add(unsafe.Pointer(gcCoroDescsPtr), i*unsafe.Sizeof(gcCoroFrameDesc{})))
}

//go:nosplit
func gcCoroHashSlotAt(base *gcCoroHashSlot, i uintptr) *gcCoroHashSlot {
	return (*gcCoroHashSlot)(unsafe.Add(unsafe.Pointer(base), i*unsafe.Sizeof(gcCoroHashSlot{})))
}

//go:nosplit
func gcCoroHashPC(pc uintptr) uintptr {
	x := uint64(pc)
	x ^= x >> 17
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 31
	x *= 0x94d049bb133111eb
	x ^= x >> 32
	return uintptr(x)
}

// coroAllocFrameDesc lazily registers descNode on first suspend of its owner
// coroutine before allocating the coroutine frame. Referencing descNode solely
// from the cold allocation site preserves full linker --gc-sections stripping
// of dead coroutines while keeping coroFrameHeader and cframeHeader unchanged.
//
//go:nosplit
//go:nowritebarrierrec
func coroAllocFrameDesc(size uintptr, descNode unsafe.Pointer) unsafe.Pointer {
	if descNode != nil && rtAtomicLoad32(&(*gcCoroDescNode)(descNode).registered) == 0 {
		gcRegisterCoroDescNode(descNode)
	}
	return coroAllocFrame(size)
}

// gcRegisterCoroDescNode links one compiler-emitted static coroutine frame
// descriptor node into the GC registry in O(1) with zero allocation.
//
//go:nosplit
//go:nowritebarrierrec
func gcRegisterCoroDescNode(nodeRaw unsafe.Pointer) {
	if nodeRaw == nil {
		return
	}
	node := (*gcCoroDescNode)(nodeRaw)
	if rtAtomicLoad32(&node.registered) != 0 {
		return
	}
	gcRootRegLock.lock()
	if rtAtomicLoad32(&node.registered) != 0 || node.desc.resumePC == 0 {
		gcRootRegLock.unlock()
		return
	}
	node.next = gcCoroDescNodes
	gcCoroDescNodes = node
	gcCoroDescTotal++
	rtAtomicStore32(&gcCoroDescHashDirty, 1)
	rtAtomicStore32(&node.registered, 1)
	gcRootRegLock.unlock()
}

//go:nosplit
//go:nowritebarrierrec
func gcRegisterCoroFrameDesc(resumePC uintptr, ptrData uintptr, ptrBitmap *byte, bitmapLen uintptr) {
	if resumePC == 0 {
		return
	}
	gcRootRegLock.lock()
	if gcCoroDescsPtr == nil {
		gcCoroDescsPtr = &gcCoroDescsBoot[0]
		gcCoroDescsCap = uintptr(len(gcCoroDescsBoot))
	}
	for i := uintptr(0); i < gcCoroDescsLen; i++ {
		d := gcCoroDescAt(i)
		if d.resumePC == resumePC {
			d.ptrData = ptrData
			d.ptrBitmap = ptrBitmap
			d.bitmapLen = bitmapLen
			rtAtomicStore32(&gcCoroDescHashDirty, 1)
			gcRootRegLock.unlock()
			return
		}
	}
	var oldBuf unsafe.Pointer
	var oldBytes uintptr
	if gcCoroDescsLen >= gcCoroDescsCap {
		var nb unsafe.Pointer
		nb, gcCoroDescsCap, gcCoroDescsOSB, oldBuf, oldBytes = gcGrowUnmanagedTable(
			unsafe.Pointer(gcCoroDescsPtr), gcCoroDescsLen, gcCoroDescsCap, gcCoroDescsOSB, unsafe.Sizeof(gcCoroFrameDesc{}))
		gcCoroDescsPtr = (*gcCoroFrameDesc)(nb)
	}
	d := gcCoroDescAt(gcCoroDescsLen)
	d.resumePC = resumePC
	d.ptrData = ptrData
	d.ptrBitmap = ptrBitmap
	d.bitmapLen = bitmapLen
	gcCoroDescsLen++
	rtAtomicStore32(&gcCoroDescHashDirty, 1)
	gcRootRegLock.unlock()
	if oldBuf != nil {
		osFreePages(oldBuf, oldBytes)
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcCoroHashInsert(base *gcCoroHashSlot, mask uintptr, desc *gcCoroFrameDesc) {
	if desc == nil || desc.resumePC == 0 {
		return
	}
	idx := gcCoroHashPC(desc.resumePC) & mask
	for {
		s := gcCoroHashSlotAt(base, idx)
		if s.resumePC == 0 || s.resumePC == desc.resumePC {
			s.resumePC = desc.resumePC
			s.desc = desc
			return
		}
		idx = (idx + 1) & mask
	}
}

// gcCoroDescEnsureHash materializes or refreshes the unmanaged O(1) hash table
// over all static and dynamic coroutine frame descriptors whenever new tables
// were registered. Steady-state GC cycles return on the first relaxed load.
//
//go:nosplit
//go:nowritebarrierrec
func gcCoroDescEnsureHash() {
	if rtAtomicLoadRelaxed32(&gcCoroDescHashDirty) == 0 {
		return
	}
	slotSz := unsafe.Sizeof(gcCoroHashSlot{})
	for {
		gcRootRegLock.lock()
		if rtAtomicLoadRelaxed32(&gcCoroDescHashDirty) == 0 {
			gcRootRegLock.unlock()
			return
		}
		total := gcCoroDescTotal + gcCoroDescsLen
		if total == 0 {
			rtAtomicStore32(&gcCoroDescHashDirty, 0)
			gcRootRegLock.unlock()
			return
		}
		wantCap := uintptr(gcCoroHashMinCap)
		minNeed := total << 1
		for wantCap < minNeed {
			next := wantCap << 1
			if next <= wantCap {
				rtOOM()
			}
			wantCap = next
		}

		var newPtr *gcCoroHashSlot
		var newOSB uintptr
		var oldPtr unsafe.Pointer
		var oldOSB uintptr

		if wantCap <= uintptr(len(gcCoroHashBoot)) && gcCoroHashOSB == 0 {
			newPtr = &gcCoroHashBoot[0]
			wantCap = uintptr(len(gcCoroHashBoot))
			memclrNoHeapPointers(unsafe.Pointer(newPtr), wantCap*slotSz)
		} else if wantCap <= gcCoroHashCap && gcCoroHashPtr != nil {
			newPtr = gcCoroHashPtr
			wantCap = gcCoroHashCap
			newOSB = gcCoroHashOSB
			memclrNoHeapPointers(unsafe.Pointer(newPtr), wantCap*slotSz)
		} else {
			reqBytes, ok := gcMulNoOverflow(wantCap, slotSz)
			if !ok {
				rtOOM()
			}
			allocBytes, ok := gcAlignPage(reqBytes)
			if !ok {
				rtOOM()
			}
			gcRootRegLock.unlock()
			raw := osAllocPages(allocBytes)
			if raw == nil {
				// Low-memory bare-metal fallback: keep the linear descriptor
				// list and clear the dirty bit so lookups use the existing
				// gcLookupCoroFrameDesc linear path instead of OOMing.
				rtAtomicStore32(&gcCoroDescHashDirty, 0)
				gcRootRegLock.unlock()
				return
			}
			memclrNoHeapPointers(raw, allocBytes)
			gcRootRegLock.lock()
			if ((gcCoroDescTotal + gcCoroDescsLen) << 1) > wantCap {
				gcRootRegLock.unlock()
				osFreePages(raw, allocBytes)
				continue
			}
			if gcCoroHashOSB > 0 {
				oldPtr = unsafe.Pointer(gcCoroHashPtr)
				oldOSB = gcCoroHashOSB
			}
			newPtr = (*gcCoroHashSlot)(raw)
			newOSB = allocBytes
		}

		mask := wantCap - 1
		head := gcCoroDescNodes
		for node := head; node != nil; node = node.next {
			gcCoroHashInsert(newPtr, mask, &node.desc)
		}
		if gcCoroDescsPtr != nil {
			for i := uintptr(0); i < gcCoroDescsLen; i++ {
				gcCoroHashInsert(newPtr, mask, gcCoroDescAt(i))
			}
		}

		gcCoroHashPtr = newPtr
		gcCoroHashCap = wantCap
		gcCoroHashMask = mask
		gcCoroHashOSB = newOSB
		gcCoroDescHashedHead = head
		rtAtomicStore32(&gcCoroDescHashDirty, 0)
		gcRootRegLock.unlock()

		if oldPtr != nil && oldOSB > 0 {
			osFreePages(oldPtr, oldOSB)
		}
		return
	}
}

// gcLookupCoroFrameDesc resolves resumePC to its exact pointer-bitmap descriptor
// in O(1) time via the unmanaged open-addressing hash table, checking any
// newly registered unhashed prefix nodes if a coroutine first suspended after
// the last pre-STW hash refresh.
//
//go:nosplit
func gcLookupCoroFrameDesc(resumePC uintptr) *gcCoroFrameDesc {
	if resumePC == 0 {
		return nil
	}
	base := gcCoroHashPtr
	if base != nil {
		mask := gcCoroHashMask
		idx := gcCoroHashPC(resumePC) & mask
		for {
			s := gcCoroHashSlotAt(base, idx)
			if s.resumePC == resumePC {
				return s.desc
			}
			if s.resumePC == 0 {
				break
			}
			idx = (idx + 1) & mask
		}
		if rtAtomicLoadRelaxed32(&gcCoroDescHashDirty) != 0 {
			for node := gcCoroDescNodes; node != nil && node != gcCoroDescHashedHead; node = node.next {
				if node.desc.resumePC == resumePC {
					return &node.desc
				}
			}
		}
		return nil
	}
	for node := gcCoroDescNodes; node != nil; node = node.next {
		if node.desc.resumePC == resumePC {
			return &node.desc
		}
	}
	if gcCoroDescsPtr != nil {
		for i := uintptr(0); i < gcCoroDescsLen; i++ {
			d := gcCoroDescAt(i)
			if d.resumePC == resumePC {
				return d
			}
		}
	}
	return nil
}

// rtReadGCCoroScanStats exports precise vs fallback coroutine frame scan counts.
//
//go:nosplit
func rtReadGCCoroScanStats(precise, fallback *uint64) {
	if precise != nil {
		*precise = rtAtomicLoad64(&gcCoroPreciseScans)
	}
	if fallback != nil {
		*fallback = rtAtomicLoad64(&gcCoroFallbackScans)
	}
}
