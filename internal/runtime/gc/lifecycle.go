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
	h.recomputeTrigger(h.lastLive)
	return prev
}

// SetMemoryLimit sets the soft memory limit (GOMEMLIMIT) in bytes and returns
// the previous limit. A negative value queries the current limit without
// modifying it.
func (h *Heap) SetMemoryLimit(limit int64) int64 {
	prev := h.memLimit
	if limit < 0 {
		return prev
	}
	h.memLimit = limit
	h.recomputeTrigger(h.lastLive)
	return prev
}

func (h *Heap) recomputeTrigger(live uint64) {
	const maxU64 = ^uint64(0)
	trigger := maxU64

	if h.gcPercent >= 0 {
		var gogcTrigger uint64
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
		trigger = min(trigger, gogcTrigger)
	}

	if h.memLimit < maxInt64 {
		limit := uint64(h.memLimit)
		var limitTrigger uint64
		if limit == 0 {
			if live < maxU64 {
				limitTrigger = live + 1
			} else {
				limitTrigger = maxU64
			}
		} else if live >= limit {
			// Over soft limit: collect aggressively without thrashing every byte.
			step := max(live/16, min(limit, uint64(4096)))
			if live > maxU64-step {
				limitTrigger = maxU64
			} else {
				limitTrigger = live + step
			}
		} else {
			// Tighten trigger smoothly as live heap approaches memLimit.
			headroom := limit - live
			step := (headroom * 7) / 8
			if step == 0 {
				step = headroom
			}
			limitTrigger = live + step
		}
		trigger = min(trigger, limitTrigger)
	}

	h.nextTrigger = trigger
}

func (h *Heap) shouldTriggerGC(allocBytes uintptr) bool {
	if h.isBumpProfile() || h.inGC || h.wbActive {
		return false
	}
	if h.nextTrigger == ^uint64(0) {
		return false
	}
	add := uint64(allocBytes)
	if h.stats.HeapAlloc > ^uint64(0)-add {
		return true
	}
	return h.stats.HeapAlloc+add >= h.nextTrigger
}

// ReadMemStats copies the collector's current memory statistics into m.
func (h *Heap) ReadMemStats(m *MemStats) {
	if m == nil {
		return
	}
	*m = h.stats
}

// FreeOSMemory runs a synchronous garbage collection and returns unused idle
// memory back to PageSource (via AdviseUnused for idle small spans and
// FreePages for idle large spans).
func (h *Heap) FreeOSMemory() {
	if !h.isBumpProfile() {
		h.TriggerGC(true)
	}
	for _, sp := range h.idleSmall {
		if !sp.advised {
			if h.pages != nil {
				h.pages.AdviseUnused(sp.base, sp.bytes)
			}
			sp.advised = true
			h.stats.HeapReleased += uint64(sp.bytes)
		}
	}
	for _, sp := range h.idleLarge {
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
	h.idleLarge = nil
	h.idleLargeBytes = 0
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
func (h *Heap) AddCleanup(ptr unsafe.Pointer, fn, arg unsafe.Pointer) {
	if fn == nil {
		return
	}
	sp, slotIdx, _, ok := h.findObject(ptr)
	if !ok {
		return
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
		var rec MemProfileRecord
		rec.Stack0[0] = allocBytes
		if !noscan {
			rec.Stack0[1] = 1
		}
		h.profBuckets = append(h.profBuckets, rec)
	}
	h.profBuckets[bIdx].AllocObjects++
	h.profBuckets[bIdx].AllocBytes += int64(allocBytes)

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
		h.profBuckets[bIdx].FreeObjects++
		h.profBuckets[bIdx].FreeBytes += int64(sp.elemSize)
	}
}

// ReadMemProfile populates dst with recorded heap allocation profile buckets,
// matching runtime.MemProfile semantics. When inuseZero is false, buckets with
// zero in-use objects are omitted. Returns (n, true) if all n qualifying
// records fit in dst, or (n, false) if dst is too small.
func (h *Heap) ReadMemProfile(dst []MemProfileRecord, inuseZero bool) (int, bool) {
	n := 0
	for i := range len(h.profBuckets) {
		r := &h.profBuckets[i]
		if inuseZero || r.AllocObjects > r.FreeObjects {
			n++
		}
	}
	if n > len(dst) {
		return n, false
	}
	idx := 0
	for i := range len(h.profBuckets) {
		r := h.profBuckets[i]
		if inuseZero || r.AllocObjects > r.FreeObjects {
			dst[idx] = r
			idx++
		}
	}
	return n, true
}
