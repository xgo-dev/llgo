package gc

import "unsafe"

// zeroBase is the stable non-nil sentinel address returned for zero-size
// allocations (consuming zero heap bytes).
var zeroBase uintptr

type spanKind uint8

const (
	spanSmall spanKind = iota
	spanLarge
)

type arenaChunk struct {
	base  unsafe.Pointer
	bytes uintptr
	used  uintptr
}

// span represents a contiguous region of pages managed by the GC.
// Small spans hold up to 1024 fixed-size slots (8192 / 8 = 1024); large spans
// hold a single page-rounded allocation (> 4096 B).
type span struct {
	base     unsafe.Pointer // aligned base returned by PageSource.AllocPages
	start    uintptr        // uintptr(base), immutable while mapped
	limit    uintptr        // start + bytes
	bytes    uintptr        // total backing bytes obtained from PageSource
	elemSize uintptr        // slot size (sizeClasses[class] for small; bytes for large)
	reqSize  uintptr        // requested size for large objects; == elemSize for small
	kind     spanKind
	class    uint8 // 0..31 for small spans
	noscan   bool  // true => zero per-object pointer metadata, never pushed to mark queue
	advised  bool  // true => AdviseUnused called while idle

	nelems    uint16 // total slots in span (1..1024 for small, 1 for large)
	nalloc    uint16 // live/allocated slots
	freeHint  uint16 // next slot index to probe when allocating
	activeIdx int    // index in Heap.activeSpans (-1 when inactive)

	// Per-slot allocation and mark bitsets (16 * 64 = 1024 bits max).
	allocBits [16]uint64
	markBits  [16]uint64

	// Per-slot pointer descriptors; always nil for noscan spans.
	types []*TypeDesc

	// Lazily allocated per-slot MemProfile bucket index + 1 (0 = not sampled).
	sampled []uint32
}

func (s *span) isAlloc(i uint16) bool  { return (s.allocBits[i>>6] & (uint64(1) << (i & 63))) != 0 }
func (s *span) setAlloc(i uint16)      { s.allocBits[i>>6] |= uint64(1) << (i & 63) }
func (s *span) clearAlloc(i uint16)    { s.allocBits[i>>6] &^= uint64(1) << (i & 63) }
func (s *span) isMarked(i uint16) bool { return (s.markBits[i>>6] & (uint64(1) << (i & 63))) != 0 }
func (s *span) setMarked(i uint16)     { s.markBits[i>>6] |= uint64(1) << (i & 63) }
func (s *span) clearAllMarks()         { s.markBits = [16]uint64{} }

// findFreeSlot finds an unallocated slot in [0, s.nelems), starting from s.freeHint.
func (s *span) findFreeSlot() (uint16, bool) {
	if s.nalloc >= s.nelems {
		return 0, false
	}
	words := (int(s.nelems) + 63) / 64
	startWord := int(s.freeHint >> 6)
	startBit := s.freeHint & 63

	// Scan from freeHint to end.
	for w := startWord; w < words; w++ {
		free := ^s.allocBits[w]
		if w == startWord && startBit != 0 {
			free &^= (uint64(1) << startBit) - 1
		}
		if free != 0 {
			idx := uint16(w*64) + trailingZeros64(free)
			if idx < s.nelems {
				return idx, true
			}
		}
	}
	// Wrap around from 0 to startWord.
	for w := range startWord + 1 {
		free := ^s.allocBits[w]
		if free != 0 {
			idx := uint16(w*64) + trailingZeros64(free)
			if idx < s.nelems {
				return idx, true
			}
		}
	}
	return 0, false
}

func (h *Heap) isBumpProfile() bool {
	return h.profile == ProfileNoGC || h.profile == ProfileArena
}

func (h *Heap) spanPageSize() uintptr {
	switch h.profile {
	case ProfileLinear, ProfileTiny:
		return linearPageSize
	default:
		return pageSize
	}
}

// findSpan performs O(1) page-map lookup over active spans for addr.
func (h *Heap) findSpan(addr uintptr) *span {
	if h.pageSpans == nil {
		return nil
	}
	sp := h.pageSpans[addr>>minPageShift]
	if sp != nil && addr >= sp.start && addr < sp.limit {
		return sp
	}
	return nil
}

// findObject resolves any heap pointer (including interior struct/slice pointers)
// to its owning span, slot index, and canonical slot base pointer.
func (h *Heap) findObject(ptr unsafe.Pointer) (sp *span, slotIdx uint16, slotBase unsafe.Pointer, ok bool) {
	if ptr == nil {
		return nil, 0, nil, false
	}
	addr := uintptr(ptr)
	sp = h.findSpan(addr)
	if sp == nil {
		return nil, 0, nil, false
	}
	if sp.kind == spanLarge {
		if !sp.isAlloc(0) {
			return nil, 0, nil, false
		}
		return sp, 0, sp.base, true
	}
	off := addr - sp.start
	idx := off / sp.elemSize
	if idx >= uintptr(sp.nelems) {
		return nil, 0, nil, false
	}
	slotIdx = uint16(idx)
	if !sp.isAlloc(slotIdx) {
		return nil, 0, nil, false
	}
	slotBase = unsafe.Add(sp.base, uintptr(slotIdx)*sp.elemSize)
	return sp, slotIdx, slotBase, true
}

// registerSpan adds sp to activeSpans (O(1) append) and indexes every
// minPageShift-sized page in [sp.start, sp.limit) into pageSpans.
func (h *Heap) registerSpan(sp *span) {
	if h.pageSpans == nil {
		h.pageSpans = make(map[uintptr]*span)
	}
	sp.activeIdx = len(h.activeSpans)
	h.activeSpans = append(h.activeSpans, sp)
	firstPage := sp.start >> minPageShift
	lastPage := (sp.limit - 1) >> minPageShift
	for p := firstPage; p <= lastPage; p++ {
		h.pageSpans[p] = sp
	}
}

// unregisterSpan removes sp from pageSpans and swap-removes it from activeSpans in O(1).
func (h *Heap) unregisterSpan(sp *span) {
	firstPage := sp.start >> minPageShift
	lastPage := (sp.limit - 1) >> minPageShift
	for p := firstPage; p <= lastPage; p++ {
		delete(h.pageSpans, p)
	}
	idx := sp.activeIdx
	if idx >= 0 && idx < len(h.activeSpans) && h.activeSpans[idx] == sp {
		last := len(h.activeSpans) - 1
		if idx != last {
			moved := h.activeSpans[last]
			h.activeSpans[idx] = moved
			moved.activeIdx = idx
		}
		h.activeSpans[last] = nil
		h.activeSpans = h.activeSpans[:last]
	}
	sp.activeIdx = -1
}

// Alloc allocates size bytes on the GC heap with pointer metadata typ.
// Objects with typ == nil or typ.PtrData == 0 are routed to noscan spans.
func (h *Heap) Alloc(size uintptr, typ *TypeDesc, zero bool) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zeroBase)
	}
	if h.isBumpProfile() {
		return h.allocBump(size, zero)
	}
	if typ == nil || typ.PtrData == 0 {
		return h.allocGC(size, nil, true, zero)
	}
	return h.allocGC(size, typ, false, zero)
}

// AllocNoScan allocates size bytes of pointer-free memory on the GC heap.
func (h *Heap) AllocNoScan(size uintptr, zero bool) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zeroBase)
	}
	if h.isBumpProfile() {
		return h.allocBump(size, zero)
	}
	return h.allocGC(size, nil, true, zero)
}

// Reset frees all backing pages of a ProfileArena heap back to PageSource and
// resets its bump allocator state. It is a no-op for non-arena profiles.
func (h *Heap) Reset() {
	if h.profile != ProfileArena {
		return
	}
	for _, ch := range h.arenaChunks {
		if h.pages != nil {
			h.pages.FreePages(ch.base, ch.bytes)
		}
	}
	h.arenaChunks = nil
	h.stats.Alloc = 0
	h.stats.HeapAlloc = 0
	h.stats.HeapInuse = 0
	h.stats.HeapIdle = 0
	h.stats.HeapReleased = 0
	h.stats.Sys = 0
}

func (h *Heap) allocBump(size uintptr, zero bool) unsafe.Pointer {
	align := uintptr(8)
	if size >= 16 {
		align = 16
	}
	allocSize, ok := alignUp(size, align)
	if !ok {
		return nil
	}

	// Fast path: bump inside current top chunk.
	if n := len(h.arenaChunks); n > 0 {
		ch := &h.arenaChunks[n-1]
		if off, ok := alignUp(ch.used, align); ok && off <= ch.bytes && ch.bytes-off >= allocSize {
			ptr := unsafe.Add(ch.base, off)
			ch.used = off + allocSize
			if zero {
				memzero(ptr, allocSize)
			}
			h.stats.Alloc += uint64(allocSize)
			h.stats.TotalAlloc += uint64(allocSize)
			h.stats.HeapAlloc = h.stats.Alloc
			return ptr
		}
	}

	if h.pages == nil {
		return nil
	}
	chunkBytes := max(allocSize, arenaChunkSize)
	chunkBytes, ok = roundUpPage(chunkBytes, pageSize)
	if !ok {
		return nil
	}
	base, err := h.pages.AllocPages(chunkBytes, pageSize)
	if err != nil || base == nil {
		return nil
	}
	h.arenaChunks = append(h.arenaChunks, arenaChunk{
		base:  base,
		bytes: chunkBytes,
		used:  allocSize,
	})
	if zero {
		memzero(base, allocSize)
	}
	h.stats.Sys += uint64(chunkBytes)
	h.stats.HeapInuse += uint64(chunkBytes)
	h.stats.Alloc += uint64(allocSize)
	h.stats.TotalAlloc += uint64(allocSize)
	h.stats.HeapAlloc = h.stats.Alloc
	return base
}

func (h *Heap) allocGC(size uintptr, typ *TypeDesc, noscan, zero bool) unsafe.Pointer {
	if cls, ok := sizeToClass(size); ok {
		elemSize := sizeClasses[cls]
		if h.shouldTriggerGC(elemSize) {
			h.TriggerGC(true)
		}
		return h.allocSmall(cls, typ, noscan, zero)
	}

	spanAlign := h.spanPageSize()
	allocBytes, ok := roundUpPage(size, spanAlign)
	if !ok {
		return nil
	}
	if h.shouldTriggerGC(allocBytes) {
		h.TriggerGC(true)
	}
	return h.allocLarge(size, allocBytes, spanAlign, typ, noscan, zero)
}

func (h *Heap) allocSmall(cls int, typ *TypeDesc, noscan, zero bool) unsafe.Pointer {
	nsIdx := 0
	if noscan {
		nsIdx = 1
	}
	sp := h.acquireSmallSpan(cls, noscan, nsIdx)
	if sp == nil {
		return nil
	}
	slotIdx, ok := sp.findFreeSlot()
	if !ok {
		return nil
	}
	sp.setAlloc(slotIdx)
	sp.nalloc++
	sp.freeHint = slotIdx + 1
	if sp.freeHint >= sp.nelems {
		sp.freeHint = 0
	}
	// Allocate-Black when marking is active.
	if h.wbActive {
		sp.setMarked(slotIdx)
	}
	if !noscan {
		sp.types[slotIdx] = typ
	}
	if sp.nalloc == sp.nelems {
		list := h.smallPartial[cls][nsIdx]
		list[len(list)-1] = nil
		h.smallPartial[cls][nsIdx] = list[:len(list)-1]
	}

	ptr := unsafe.Add(sp.base, uintptr(slotIdx)*sp.elemSize)
	if zero {
		memzero(ptr, sp.elemSize)
	}

	h.stats.Alloc += uint64(sp.elemSize)
	h.stats.TotalAlloc += uint64(sp.elemSize)
	h.stats.HeapAlloc = h.stats.Alloc
	h.recordProfileAlloc(sp, slotIdx, sp.elemSize, noscan)
	return ptr
}

func (h *Heap) acquireSmallSpan(cls int, noscan bool, nsIdx int) *span {
	if list := h.smallPartial[cls][nsIdx]; len(list) > 0 {
		return list[len(list)-1]
	}

	spanBytes := h.spanPageSize()
	var sp *span
	if n := len(h.idleSmall); n > 0 {
		sp = h.idleSmall[n-1]
		h.idleSmall[n-1] = nil
		h.idleSmall = h.idleSmall[:n-1]
		if sp.advised {
			h.stats.HeapReleased -= uint64(sp.bytes)
			sp.advised = false
		}
		h.stats.HeapIdle -= uint64(sp.bytes)
		h.stats.HeapInuse += uint64(sp.bytes)
	} else {
		if h.pages == nil {
			return nil
		}
		base, err := h.pages.AllocPages(spanBytes, spanBytes)
		if err != nil || base == nil {
			return nil
		}
		start := uintptr(base)
		sp = &span{
			base:      base,
			start:     start,
			limit:     start + spanBytes,
			bytes:     spanBytes,
			activeIdx: -1,
		}
		h.stats.Sys += uint64(spanBytes)
		h.stats.HeapInuse += uint64(spanBytes)
	}

	elemSize := sizeClasses[cls]
	nelems := uint16(sp.bytes / elemSize)
	sp.kind = spanSmall
	sp.class = uint8(cls)
	sp.noscan = noscan
	sp.elemSize = elemSize
	sp.reqSize = elemSize
	sp.nelems = nelems
	sp.nalloc = 0
	sp.freeHint = 0
	sp.allocBits = [16]uint64{}
	sp.markBits = [16]uint64{}
	sp.sampled = nil
	if noscan {
		sp.types = nil
	} else {
		sp.types = make([]*TypeDesc, nelems)
	}

	h.registerSpan(sp)
	h.smallPartial[cls][nsIdx] = append(h.smallPartial[cls][nsIdx], sp)
	return sp
}

func (h *Heap) allocLarge(reqSize, allocBytes, align uintptr, typ *TypeDesc, noscan, zero bool) unsafe.Pointer {
	var sp *span
	// Try exact-size recycled idle large-span cache first.
	for i := range len(h.idleLarge) {
		cand := h.idleLarge[i]
		if cand.bytes == allocBytes {
			last := len(h.idleLarge) - 1
			h.idleLarge[i] = h.idleLarge[last]
			h.idleLarge[last] = nil
			h.idleLarge = h.idleLarge[:last]
			h.idleLargeBytes -= cand.bytes
			if cand.advised {
				h.stats.HeapReleased -= uint64(cand.bytes)
				cand.advised = false
			}
			h.stats.HeapIdle -= uint64(cand.bytes)
			h.stats.HeapInuse += uint64(cand.bytes)
			sp = cand
			break
		}
	}

	if sp == nil {
		if h.pages == nil {
			return nil
		}
		base, err := h.pages.AllocPages(allocBytes, align)
		if err != nil || base == nil {
			return nil
		}
		start := uintptr(base)
		sp = &span{
			base:      base,
			start:     start,
			limit:     start + allocBytes,
			bytes:     allocBytes,
			activeIdx: -1,
		}
		h.stats.Sys += uint64(allocBytes)
		h.stats.HeapInuse += uint64(allocBytes)
	}

	sp.kind = spanLarge
	sp.class = 0
	sp.noscan = noscan
	sp.elemSize = allocBytes
	sp.reqSize = reqSize
	sp.nelems = 1
	sp.nalloc = 1
	sp.freeHint = 0
	sp.allocBits = [16]uint64{}
	sp.markBits = [16]uint64{}
	sp.setAlloc(0)
	if h.wbActive {
		sp.setMarked(0)
	}
	sp.sampled = nil
	if noscan {
		sp.types = nil
	} else {
		sp.types = []*TypeDesc{typ}
	}

	h.registerSpan(sp)
	if zero {
		memzero(sp.base, allocBytes)
	}

	h.stats.Alloc += uint64(allocBytes)
	h.stats.TotalAlloc += uint64(allocBytes)
	h.stats.HeapAlloc = h.stats.Alloc
	h.recordProfileAlloc(sp, 0, allocBytes, noscan)
	return sp.base
}

func (h *Heap) releaseSmallSpan(sp *span) {
	sp.types = nil
	sp.sampled = nil
	sp.freeHint = 0
	sp.allocBits = [16]uint64{}
	sp.markBits = [16]uint64{}
	sp.nalloc = 0
	h.stats.HeapInuse -= uint64(sp.bytes)

	if len(h.idleSmall) < maxIdleSmallSpans {
		h.idleSmall = append(h.idleSmall, sp)
		h.stats.HeapIdle += uint64(sp.bytes)
		return
	}

	if h.pages != nil {
		h.pages.FreePages(sp.base, sp.bytes)
	}
	h.stats.Sys -= uint64(sp.bytes)
}

func (h *Heap) releaseLargeSpan(sp *span) {
	sp.types = nil
	sp.sampled = nil
	sp.allocBits = [16]uint64{}
	sp.markBits = [16]uint64{}
	sp.nalloc = 0
	h.stats.HeapInuse -= uint64(sp.bytes)

	if len(h.idleLarge) < maxIdleLargeSpans && sp.bytes <= maxIdleLargeBytes-h.idleLargeBytes {
		h.idleLarge = append(h.idleLarge, sp)
		h.idleLargeBytes += sp.bytes
		h.stats.HeapIdle += uint64(sp.bytes)
		return
	}

	if h.pages != nil {
		h.pages.FreePages(sp.base, sp.bytes)
	}
	h.stats.Sys -= uint64(sp.bytes)
}

func (h *Heap) freeIdleSpan(sp *span) {
	if sp.advised {
		h.stats.HeapReleased -= uint64(sp.bytes)
		sp.advised = false
	}
	h.stats.HeapIdle -= uint64(sp.bytes)
	h.stats.Sys -= uint64(sp.bytes)
	if h.pages != nil {
		h.pages.FreePages(sp.base, sp.bytes)
	}
}
