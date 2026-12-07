package runtime

import (
	"unsafe"
)

// MemProfileRecord describes allocations aggregated into one profile bucket.
type MemProfileRecord struct {
	ObjectSize                int64
	AllocBytes, FreeBytes     int64
	AllocObjects, FreeObjects int64
	Stack0                    [32]uintptr
}

func (r *MemProfileRecord) InUseBytes() int64 {
	return r.AllocBytes - r.FreeBytes
}

func (r *MemProfileRecord) InUseObjects() int64 {
	return r.AllocObjects - r.FreeObjects
}

func (r *MemProfileRecord) Stack() []uintptr {
	for i, pc := range r.Stack0 {
		if pc == 0 {
			return r.Stack0[:i]
		}
	}
	return r.Stack0[:]
}

const (
	memProfileMaxSizeClass = uintptr(1) << 30
	memProfileNumBuckets   = 27
)

var memProfileBucketSizes = [memProfileNumBuckets]uintptr{
	16,
	32,
	64,
	128,
	256,
	512,
	1024,
	2048,
	4096,
	8192,
	16384,
	32768,
	65536,
	131072,
	262144,
	524288,
	1048576,
	2097152,
	4194304,
	8388608,
	16777216,
	33554432,
	67108864,
	134217728,
	268435456,
	536870912,
	memProfileMaxSizeClass,
}

// Keep class selection and atomic updates out of allocator wrappers to limit
// duplicated code and native binary-size variation.
//
//go:noinline
func recordMemProfileAlloc(size uintptr) {
	if size != 0 {
		memProfileAddBucket(memProfileBucketIndex(size))
		recordMemProfileSample(size)
	}
}

// MemProfileStackCapture, set by the public runtime package, walks the
// physical stack at a sampled allocation. When present, MemProfile reports
// stack-keyed buckets (gc semantics: heapsampling.go attributes sampled
// bytes to call stacks); without it the legacy size-class counters remain
// (baremetal, wasm).
var MemProfileStackCapture func(pcs []uintptr) int

// MemProfileRatePtr points at the public runtime.MemProfileRate variable
// (user-settable at any time, read per sampling decision).
var MemProfileRatePtr *int

type memStackBucket struct {
	next         *memStackBucket
	hash         uintptr
	size         uintptr
	allocObjects memProfileSampleCounter
	nstk         int32
	stk          [32]uintptr
}

type memProfileThreadState struct {
	remaining uintptr
	rand      uint64
}

const memStackTabSize = 512 // power of two

var (
	memStackTab     [memStackTabSize]memProfileBucketHead
	memStackTabLock memProfileLock
)

func sampleMemProfileStack(size uintptr) {
	// Tiny allocations occupy at least one 16-byte granule (bdwgc's
	// minimum on 64-bit, matching gc's tiny size class): report the
	// granule so bytes/objects ratios match what the allocator really
	// spends — pprof consumers and the tiny-allocation tests key on it.
	if size < 16 {
		size = 16
	}
	var pcs [32]uintptr
	n := MemProfileStackCapture(pcs[:])
	if n <= 0 {
		return
	}
	var h uintptr = 5381
	for i := 0; i < n; i++ {
		h = h*33 + pcs[i]
	}
	// gc keys heap profile buckets by both stack and allocation size. Besides
	// preserving that contract, keeping sizes separate lets the consumer's
	// Poisson correction use the actual sample size instead of a mixed mean.
	h = h*33 + size
	slot := h & (memStackTabSize - 1)
	if b := findMemStackBucket(memProfileLoadStackBucket(&memStackTab[slot]), h, size, pcs[:n]); b != nil {
		memStackAdd(b)
		return
	}

	// Allocation re-enters recordMemProfileAlloc, where this physical
	// thread's recursion guard suppresses the internal allocation. Keep the
	// allocation outside the table lock so allocator or finalizer work cannot
	// invert lock order with a concurrent MemProfile call.
	b := (*memStackBucket)(AllocZ(unsafe.Sizeof(memStackBucket{})))
	b.hash = h
	b.size = size
	b.nstk = int32(n)
	copy(b.stk[:], pcs[:n])

	memStackTabLock.lock()
	head := memProfileLoadStackBucket(&memStackTab[slot])
	if existing := findMemStackBucket(head, h, size, pcs[:n]); existing != nil {
		memStackTabLock.unlock()
		memStackAdd(existing)
		return
	}
	memStackAdd(b)
	b.next = head
	memProfileStoreStackBucket(&memStackTab[slot], b)
	memStackTabLock.unlock()
}

// Buckets and their next links are immutable after the head is atomically
// published, so lookups need no lock. The insertion lock only resolves the
// rare race between two first samples for the same key.
func findMemStackBucket(head *memStackBucket, hash, size uintptr, pcs []uintptr) *memStackBucket {
	for b := head; b != nil; b = b.next {
		if b.hash == hash && b.size == size && int(b.nstk) == len(pcs) && memStackEqual(b, pcs) {
			return b
		}
	}
	return nil
}

func memStackEqual(b *memStackBucket, pcs []uintptr) bool {
	for i := range pcs {
		if b.stk[i] != pcs[i] {
			return false
		}
	}
	return true
}

// memStackAdd records one raw sampled allocation (gc semantics: no
// scaling here; readers un-bias with the sampling-rate correction).
func memStackAdd(b *memStackBucket) {
	memProfileAddN(&b.allocObjects, 1)
}

// memProfileSizeClass exposes the bucket mapping to the native profile tests.
func memProfileSizeClass(size uintptr) uintptr {
	return memProfileBucketSizes[memProfileBucketIndex(size)]
}

// MemProfileMallocs returns recorded managed-allocation events across all
// size classes. Reuse the allocator's existing counters without allocating
// a profile snapshot or adding work to allocation call sites.
func MemProfileMallocs() uint64 {
	var total uint64
	for i := range memProfileBucketSizes {
		total += memProfileLoadBucket(i)
	}
	return total
}

func MemProfile(p []MemProfileRecord, inuseZero bool) (n int, ok bool) {
	if MemProfileStackCapture != nil && MemProfileRatePtr != nil {
		return memProfileStacks(p)
	}
	for i := range memProfileBucketSizes {
		if memProfileLoadBucket(i) != 0 {
			n++
		}
	}
	if len(p) < n {
		return n, false
	}
	j := 0
	for i, size := range memProfileBucketSizes {
		objects := memProfileLoadBucket(i)
		if objects == 0 {
			continue
		}
		p[j] = MemProfileRecord{
			ObjectSize:   int64(size),
			AllocBytes:   int64(uint64(size) * uint64(objects)),
			AllocObjects: int64(objects),
		}
		j++
	}
	return n, true
}

func memProfileStacks(p []MemProfileRecord) (n int, ok bool) {
	// Save one atomic head per slot. Published chains are immutable, so this
	// gives a stable snapshot without blocking allocation samples and without
	// touching the caller thread's sampling state.
	var heads [memStackTabSize]*memStackBucket
	for i := range heads {
		heads[i] = memProfileLoadStackBucket(&memStackTab[i])
		for b := heads[i]; b != nil; b = b.next {
			n++
		}
	}
	if len(p) < n {
		return n, false
	}
	j := 0
	for i := range heads {
		for b := heads[i]; b != nil; b = b.next {
			objects := memProfileLoadObjects(&b.allocObjects)
			r := MemProfileRecord{
				ObjectSize:   int64(b.size),
				AllocBytes:   int64(objects * uint64(b.size)),
				AllocObjects: int64(objects),
			}
			copy(r.Stack0[:], b.stk[:b.nstk])
			p[j] = r
			j++
		}
	}
	return n, true
}
