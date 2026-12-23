package gc

import "unsafe"

type weakEntry struct {
	handle  *WeakHandle
	sp      *span
	slotIdx uint16
}

type cleanupEntry struct {
	sp      *span
	slotIdx uint16
	fn      unsafe.Pointer
	arg     unsafe.Pointer
}

type finalizerEntry struct {
	key     uintptr
	sp      *span
	slotIdx uint16
	obj     unsafe.Pointer
	fn      unsafe.Pointer
}

type pendingCallback struct {
	fn  unsafe.Pointer
	arg unsafe.Pointer
}

type profileKey struct {
	allocBytes uintptr
	noscan     bool
}

type memProfBucket struct {
	allocBytes   uintptr
	noscan       bool
	allocTotal   int64
	freeTotal    int64
	allocObjects int64
	freeObjects  int64
}

// invokeCallback invokes a registered cleanup or finalizer callback.
// By convention in host Go, fn points to a Go func(unsafe.Pointer) value
// (e.g. f := func(p unsafe.Pointer) { ... }; unsafe.Pointer(&f)).
func invokeCallback(fn, arg unsafe.Pointer) {
	if fn == nil {
		return
	}
	cb := *(*func(unsafe.Pointer))(fn)
	if cb != nil {
		cb(arg)
	}
}

// SetGCPercent sets the garbage collection target percentage (GOGC) and returns
// the previous setting. A negative value disables GOGC-driven triggers (while
// SetMemoryLimit can still trigger collections).
func (h *Heap) SetGCPercent(pct int) int {
	prev := h.gcPercent
	h.gcPercent = pct
	h.recomputeTrigger(h.lastLive, h.lastRetained)
	return prev
}

// SetMemoryLimit sets the soft memory limit (GOMEMLIMIT) in bytes and returns
// the previous limit. A negative value queries the current limit without
// modifying it.
//
// Accounting: GOMEMLIMIT paces against effective retained memory
// max(HeapAlloc, Sys-HeapReleased) and releases idle spans via FreePages after
// collection whenever retained memory exceeds the target under the limit.
func (h *Heap) SetMemoryLimit(limit int64) int64 {
	prev := h.memLimit
	if limit < 0 {
		return prev
	}
	h.memLimit = limit
	h.recomputeTrigger(h.lastLive, h.lastRetained)
	return prev
}

func (h *Heap) retainedBytes() uint64 {
	if h.stats.Sys <= h.stats.HeapReleased {
		return 0
	}
	return h.stats.Sys - h.stats.HeapReleased
}

func (h *Heap) recomputeTrigger(live, retained uint64) {
	const maxU64 = ^uint64(0)
	gogcTrigger := maxU64
	limitTrigger := maxU64

	if h.gcPercent >= 0 {
		if h.gcPercent == 0 {
			if live < maxU64 {
				gogcTrigger = live + 1
			} else {
				gogcTrigger = maxU64
			}
		} else {
			pct := uint64(h.gcPercent)
			var growth uint64
			if live > maxU64/pct {
				growth = maxU64
			} else {
				growth = (live * pct) / 100
			}
			if live > maxU64-growth {
				gogcTrigger = maxU64
			} else {
				gogcTrigger = live + growth
			}
			if gogcTrigger < minGCTrigger {
				gogcTrigger = minGCTrigger
			}
		}
	}

	if h.memLimit < maxInt64 {
		limit := uint64(h.memLimit)
		base := max(live, retained)
		if limit == 0 {
			if base < maxU64 {
				limitTrigger = base + 1
			} else {
				limitTrigger = maxU64
			}
		} else if base >= limit {
			// Over soft limit: collect aggressively without thrashing every byte.
			step := max(base/16, min(limit, uint64(4096)))
			if base > maxU64-step {
				limitTrigger = maxU64
			} else {
				limitTrigger = base + step
			}
		} else {
			// Tighten trigger smoothly as retained memory approaches memLimit
			// (using headroom - headroom/8 to avoid uint64 multiplication overflow).
			headroom := limit - base
			step := headroom - headroom/8
			if step == 0 {
				step = headroom
			}
			limitTrigger = base + step
		}
	}

	h.gogcTrigger = gogcTrigger
	h.limitTrigger = limitTrigger
	h.nextTrigger = min(gogcTrigger, limitTrigger)
}

func (h *Heap) shouldTriggerGC(allocBytes uintptr) bool {
	if h.isBumpProfile() || h.inGC || h.wbActive {
		return false
	}
	const maxU64 = ^uint64(0)
	add := uint64(allocBytes)
	if h.gogcTrigger != maxU64 {
		if h.stats.HeapAlloc > maxU64-add || h.stats.HeapAlloc+add >= h.gogcTrigger {
			return true
		}
	}
	if h.limitTrigger != maxU64 {
		eff := max(h.stats.HeapAlloc, h.retainedBytes())
		if eff > maxU64-add || eff+add >= h.limitTrigger {
			return true
		}
	}
	return false
}

func (h *Heap) scavengeIdleToLimit() {
	if h.memLimit >= maxInt64 {
		return
	}
	limit := uint64(h.memLimit)
	target := limit - limit/4
	for len(h.idleLarge) > 0 && h.retainedBytes() > target {
		last := len(h.idleLarge) - 1
		sp := h.idleLarge[last]
		h.idleLarge[last] = nil
		h.idleLarge = h.idleLarge[:last]
		h.idleLargeBytes -= sp.bytes
		h.freeIdleSpan(sp)
	}
	for len(h.idleSmall) > 0 && h.retainedBytes() > target {
		last := len(h.idleSmall) - 1
		sp := h.idleSmall[last]
		h.idleSmall[last] = nil
		h.idleSmall = h.idleSmall[:last]
		h.freeIdleSpan(sp)
	}
}

// ReadMemStats copies the collector's current memory statistics into m.
func (h *Heap) ReadMemStats(m *MemStats) {
	if m == nil {
		return
	}
	*m = h.stats
}

// FreeOSMemory runs a synchronous garbage collection and returns all idle small
// and large spans back to PageSource via FreePages, updating Sys, HeapIdle, and
// HeapReleased accurately.
func (h *Heap) FreeOSMemory() {
	if !h.isBumpProfile() {
		h.TriggerGC(true)
	}
	for _, sp := range h.idleSmall {
		h.freeIdleSpan(sp)
	}
	h.idleSmall = nil
	for _, sp := range h.idleLarge {
		h.freeIdleSpan(sp)
	}
	h.idleLarge = nil
	h.idleLargeBytes = 0
	h.lastRetained = h.retainedBytes()
	h.recomputeTrigger(h.lastLive, h.lastRetained)
}

// NewWeakHandle returns a deduplicated WeakHandle for the live heap object
// containing ptr. If ptr is not a live heap object, it returns a cleared handle.
func (h *Heap) NewWeakHandle(ptr unsafe.Pointer) *WeakHandle {
	sp, slotIdx, slotBase, ok := h.findObject(ptr)
	if !ok {
		return &WeakHandle{}
	}
	key := uintptr(slotBase)
	if h.weaks == nil {
		h.weaks = make(map[uintptr]weakEntry)
	}
	if existing, found := h.weaks[key]; found {
		return existing.handle
	}
	wh := &WeakHandle{ptr: slotBase}
	h.weaks[key] = weakEntry{
		handle:  wh,
		sp:      sp,
		slotIdx: slotIdx,
	}
	return wh
}

// AddCleanup registers a non-resurrecting cleanup callback fn(arg) to run
// outside STW after the live heap object containing ptr becomes unreachable.
// fn must point to a Go func(unsafe.Pointer) value.
//
// Matching Go's runtime.AddCleanup contract, arg must not point to or into the
// same heap allocation as ptr; AddCleanup panics if arg resolves to ptr's
// allocation (which would otherwise permanently prevent collection).
func (h *Heap) AddCleanup(ptr unsafe.Pointer, fn, arg unsafe.Pointer) {
	if fn == nil {
		return
	}
	sp, slotIdx, _, ok := h.findObject(ptr)
	if !ok {
		return
	}
	if arg != nil {
		if argSp, argSlot, _, argOK := h.findObject(arg); argOK && argSp == sp && argSlot == slotIdx {
			panic("gc: AddCleanup argument points into target object")
		}
	}
	h.cleanups = append(h.cleanups, cleanupEntry{
		sp:      sp,
		slotIdx: slotIdx,
		fn:      fn,
		arg:     arg,
	})
}

// SetFinalizer attaches a resurrecting finalizer callback fn(obj) to the live
// heap object containing ptr. Passing fn == nil clears any existing finalizer.
// fn must point to a Go func(unsafe.Pointer) value.
func (h *Heap) SetFinalizer(ptr unsafe.Pointer, fn unsafe.Pointer) {
	sp, slotIdx, slotBase, ok := h.findObject(ptr)
	if !ok {
		return
	}
	key := uintptr(slotBase)
	if fn == nil {
		h.removeFinalizerByKey(key)
		return
	}
	if h.finalizerIndex == nil {
		h.finalizerIndex = make(map[uintptr]int)
	}
	entry := finalizerEntry{
		key:     key,
		sp:      sp,
		slotIdx: slotIdx,
		obj:     slotBase,
		fn:      fn,
	}
	if idx, exists := h.finalizerIndex[key]; exists {
		h.finalizers[idx] = entry
		return
	}
	h.finalizerIndex[key] = len(h.finalizers)
	h.finalizers = append(h.finalizers, entry)
}

func (h *Heap) removeFinalizerByKey(key uintptr) {
	idx, ok := h.finalizerIndex[key]
	if !ok {
		return
	}
	last := len(h.finalizers) - 1
	if idx != last {
		moved := h.finalizers[last]
		h.finalizers[idx] = moved
		h.finalizerIndex[moved.key] = idx
	}
	h.finalizers[last] = finalizerEntry{}
	h.finalizers = h.finalizers[:last]
	delete(h.finalizerIndex, key)
}

// SetMemProfileRate configures heap allocation profiling.
// rate <= 0 disables sampling; rate == 1 samples every allocation; rate > 1
// samples an average of one allocation per rate bytes allocated.
func (h *Heap) SetMemProfileRate(rate int) {
	if rate <= 0 {
		h.memProfileRate = 0
		h.profNextSample = 0
		return
	}
	h.memProfileRate = rate
	h.profNextSample = h.nextProfileInterval(rate)
}

func (h *Heap) nextProfileInterval(rate int) int64 {
	if rate <= 1 {
		return 1
	}
	// Deterministic xorshift64* sample in [1, 2*rate-1] with mean == rate.
	x := h.profSeed
	if x == 0 {
		x = 0x9e3779b97f4a7c15
	}
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	h.profSeed = x
	span := uint64(rate)*2 - 1
	return int64((x*0x2545F4914F6CDD1D)%span) + 1
}

func (h *Heap) recordProfileAlloc(sp *span, slotIdx uint16, allocBytes uintptr, noscan bool) {
	if h.memProfileRate <= 0 {
		return
	}
	if h.memProfileRate > 1 {
		h.profNextSample -= int64(allocBytes)
		if h.profNextSample > 0 {
			return
		}
		h.profNextSample = h.nextProfileInterval(h.memProfileRate)
	}

	key := profileKey{allocBytes: allocBytes, noscan: noscan}
	if h.profBucketMap == nil {
		h.profBucketMap = make(map[profileKey]int)
	}
	bIdx, exists := h.profBucketMap[key]
	if !exists {
		bIdx = len(h.profBuckets)
		h.profBucketMap[key] = bIdx
		h.profBuckets = append(h.profBuckets, memProfBucket{
			allocBytes: allocBytes,
			noscan:     noscan,
		})
	}
	h.profBuckets[bIdx].allocObjects++
	h.profBuckets[bIdx].allocTotal += int64(allocBytes)

	if sp.sampled == nil {
		sp.sampled = make([]uint32, sp.nelems)
	}
	sp.sampled[slotIdx] = uint32(bIdx + 1)
}

func (h *Heap) recordProfileFree(sp *span, slotIdx uint16) {
	if sp.sampled == nil {
		return
	}
	tag := sp.sampled[slotIdx]
	if tag == 0 {
		return
	}
	sp.sampled[slotIdx] = 0
	bIdx := int(tag - 1)
	if bIdx >= 0 && bIdx < len(h.profBuckets) {
		h.profBuckets[bIdx].freeObjects++
		h.profBuckets[bIdx].freeTotal += int64(sp.elemSize)
	}
}

// ReadMemProfile populates dst with recorded heap allocation profile buckets,
// matching runtime.MemProfile semantics. When inuseZero is false, buckets with
// zero in-use objects are omitted. Returns (n, true) if all n qualifying
// records fit in dst, or (n, false) if dst is too small.
//
// In this standalone host-testable GC package, buckets aggregate sampled
// allocations by (roundedSize, noscan) with Stack0 left zeroed until runtime
// stack capture is wired.
func (h *Heap) ReadMemProfile(dst []MemProfileRecord, inuseZero bool) (int, bool) {
	n := 0
	for i := range len(h.profBuckets) {
		b := &h.profBuckets[i]
		if inuseZero || b.allocObjects > b.freeObjects {
			n++
		}
	}
	if n > len(dst) {
		return n, false
	}
	idx := 0
	for i := range len(h.profBuckets) {
		b := &h.profBuckets[i]
		if inuseZero || b.allocObjects > b.freeObjects {
			dst[idx] = MemProfileRecord{
				AllocBytes:   b.allocTotal,
				FreeBytes:    b.freeTotal,
				AllocObjects: b.allocObjects,
				FreeObjects:  b.freeObjects,
			}
			idx++
		}
	}
	return n, true
}
