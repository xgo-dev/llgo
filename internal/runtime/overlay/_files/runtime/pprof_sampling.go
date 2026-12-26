//go:build llgo && !freestanding

package runtime

import (
	"internal/profilerecord"
	"unsafe"
)

// Memory allocation profiler (MemProfile + runtime/pprof heap/allocs) and
// goroutine profile helper.
//
// All memory-profiler globals are prefixed with `gcMProf` so the compiler's
// isGCTrackedGlobal excludes gcMProfObjs from strong GC root scanning.

const (
	gcMProfMaxStack      = 32
	gcMProfHashBuckets   = 1024
	gcMProfDirectMaxRate = 16384           // rates in [1, 16 KiB] charge per-alloc without shrinking TLABs
	gcMProfMaxMean       = uint64(1) << 47 // 128 TiB overflow cap for fixed-point Exp(mean) sampling
)

// --- Memory Allocation Profiling (MemProfile + pprof heap/allocs) ---

type gcMProfBucket struct {
	objSize      int64
	allocObjects int64
	freeObjects  int64
	stackLen     int32
	next         int32
	hash         uint64
	stack        [gcMProfMaxStack]uintptr
}

type gcMProfObj struct {
	objBase   uintptr
	bucketIdx uint32
}

var (
	gcMProfLock       rtMutex
	gcMProfInited     bool
	gcMProfHashHeads  [gcMProfHashBuckets]int32
	gcMProfBucketBoot [64]gcMProfBucket
	gcMProfBucketPtr  *gcMProfBucket
	gcMProfBucketLen  uintptr
	gcMProfBucketCap  uintptr
	gcMProfBucketOSB  uintptr

	gcMProfObjBoot [512]gcMProfObj
	gcMProfObjPtr  *gcMProfObj
	gcMProfObjLen  uintptr
	gcMProfObjCap  uintptr
	gcMProfObjOSB  uintptr

	// Linked Go executable text PC bounds derived once from .llgo_pcln
	// (lock-free, zero allocations) to validate frame-pointer walk LRs.
	gcMProfTextInit uint32
	gcMProfTextLo   uintptr
	gcMProfTextHi   uintptr
)

// gcMProfLog2Tab stores round(log2(1 + (i+0.5)/64) * 65536) for fast
// integer-only exponential sampling (zero floating-point / libm dependency).
var gcMProfLog2Tab = [64]uint16{
	736, 2190, 3623, 5034, 6425, 7795, 9146, 10477,
	11791, 13086, 14363, 15624, 16868, 18096, 19308, 20505,
	21687, 22854, 24007, 25146, 26272, 27384, 28484, 29571,
	30645, 31707, 32758, 33797, 34825, 35841, 36847, 37842,
	38827, 39802, 40767, 41722, 42667, 43603, 44530, 45448,
	46357, 47258, 48150, 49034, 49909, 50776, 51636, 52488,
	53332, 54169, 54998, 55820, 56635, 57443, 58245, 59039,
	59827, 60609, 61384, 62152, 62915, 63671, 64421, 65166,
}

// rtFrameAddress returns the enclosing function's hardware frame pointer once
// Stage 6 targetlower replaces the call site with llvm.frameaddress.p0(0).
// Marked //go:noinline (and registered in rtcontract.HasStage6HardwareIntrinsic)
// so Stage 4 Go-IR inlining preserves the call until Stage 6 lowering.
//
//go:noinline
//go:nosplit
func rtFrameAddress() uintptr { return 0 }

//go:nosplit
func gcMProfRate() int {
	return MemProfileRate
}

// gcMProfDirect reports whether MemProfileRate is in the small-rate range
// [1, gcMProfDirectMaxRate] where gcAllocObject routes through gcAllocObjectSlow
// to charge each allocation directly on the existing TLAB without shrinking TLABs.
// For MemProfileRate <= 0 or > gcMProfDirectMaxRate, returns false in one unsigned compare.
//
//go:nosplit
func gcMProfDirect() bool {
	return uint(MemProfileRate-1) < gcMProfDirectMaxRate
}

// gcMProfExpRand draws an integer sample from Exp(mean = min(rate, gcMProfMaxMean))
// using mp's thread-local xorshift64* PRNG with zero atomics and zero floating-point
// ops. Means above gcMProfMaxMean (128 TiB) are capped to keep fixed-point products
// strictly within int64/uint64 range.
//
//go:nosplit
func gcMProfExpRand(mp *mState, rate int) int64 {
	if rate <= 1 {
		return 0
	}
	mean := uint64(rate)
	if mean > gcMProfMaxMean {
		mean = gcMProfMaxMean
	}
	x := mp.randState
	if x == 0 {
		x = uint64(osNanotime()) ^ (uint64(mp.id+1) * 0x9e3779b97f4a7c15)
		if x == 0 {
			x = 0x2545f4914f6cdd1d
		}
	}
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	mp.randState = x
	r := uint32((x * 0x2545f4914f6cdd1d) >> 32)
	q := uint64(r) + 1 // [1, 2^32]

	// Compute e = floor(log2(q)) in [0, 32] without libcalls.
	var e uint
	for tmp, s := q, uint(32); s > 0; s >>= 1 {
		if tmp>>s != 0 {
			tmp >>= s
			e += s
		}
	}
	var idx uint64
	if e >= 6 {
		idx = (q >> (e - 6)) & 63
	} else {
		idx = (q << (6 - e)) & 63
	}
	base := uint64(32-e) << 16
	frac := uint64(gcMProfLog2Tab[idx])
	var negLog2 uint64
	if base > frac {
		negLog2 = base - frac
	}
	// 45426 = round(ln(2) * 65536). step <= 22.18 * 65536 (< 2^21).
	// Split multiply avoids uint64 overflow up to gcMProfMaxMean (128 TiB).
	step := (negLog2 * 45426) >> 16
	hi := step >> 16
	lo := step & 0xFFFF
	val := hi*mean + ((lo * mean) >> 16)
	return int64(val) + 1
}

//go:noinline
//go:nosplit
func gcMProfResetM(mp *mState, rate int) {
	mp.mprofRate = rate
	mp.mprofNextSample = gcMProfExpRand(mp, rate)
}

// gcMProfCharge performs lock-free, atomic-free per-M memory profile
// accounting and returns true when the current allocation should record a
// sample. Returning before gcMProfSample keeps gcMProfCharge off the sampled
// call stack regardless of inlining or tail-call optimization. When
// carryOvershoot is true (lump TLAB refill charge), negative overshoot is
// preserved in mp.mprofNextSample so gcMProfSample carries it into the next
// exponential draw for unbiased sampling density.
//
//go:nosplit
func gcMProfCharge(mp *mState, charge uintptr, rate int, carryOvershoot bool) bool {
	if rate == 1 {
		return true
	}
	if mp.mprofRate != rate {
		gcMProfResetM(mp, rate)
	}
	rem := mp.mprofNextSample - int64(charge)
	if rem > 0 {
		mp.mprofNextSample = rem
		return false
	}
	if carryOvershoot {
		mp.mprofNextSample = rem
	} else {
		mp.mprofNextSample = 0
	}
	return true
}

// gcMProfTextBounds returns the linked Go executable text PC bounds [lo, hi)
// scanned once from .llgo_pcln without locks or heap allocations.
//
//go:noinline
//go:nosplit
func gcMProfTextBounds() (lo, hi uintptr) {
	if rtAtomicLoad32(&gcMProfTextInit) == 2 {
		return gcMProfTextLo, gcMProfTextHi
	}
	if rtAtomicCas32(&gcMProfTextInit, 0, 1) {
		start := rtPCLNStart()
		end := rtPCLNEnd()
		entSz := unsafe.Sizeof(pclnRawEntry{})
		var minPC, maxPC uintptr
		if start != 0 && end > start && end-start >= entSz {
			n := (end - start) / entSz
			for i := uintptr(0); i < n; i++ {
				e := *(*pclnRawEntry)(unsafe.Add(unsafe.Pointer(start), i*entSz))
				if e.fnAddr == 0 {
					continue
				}
				endPC := e.fnAddr + uintptr(e.fnSize)
				if e.fnSize == 0 {
					endPC = e.fnAddr + 1
				}
				if minPC == 0 || e.fnAddr < minPC {
					minPC = e.fnAddr
				}
				if endPC > maxPC {
					maxPC = endPC
				}
			}
		}
		gcMProfTextLo = minPC
		gcMProfTextHi = maxPC
		rtAtomicStoreSeq32(&gcMProfTextInit, 2)
		return minPC, maxPC
	}
	for rtAtomicLoad32(&gcMProfTextInit) != 2 {
		rtProcPause()
	}
	return gcMProfTextLo, gcMProfTextHi
}

// gcMProfBacktrace attempts a lock-free, stack-bounds-validated frame-pointer
// walk (~20ns) on arm64/amd64 Unix targets starting at the caller of
// gcAllocObjectSlow (skipping gcMProfSample and gcAllocObjectSlow). Returns 0
// whenever stack bounds or Go text bounds are unavailable, inside C->Go
// callbacks, or if any frame link fails validation, so gcMProfSample falls back
// safely to DWARF ehBacktrace.
//
//go:noinline
//go:nosplit
func gcMProfBacktrace(mp *mState, stk *uintptr, maxFrames int) int {
	if (GOOS != "darwin" && GOOS != "linux") || (GOARCH != "arm64" && GOARCH != "amd64") {
		return 0
	}
	if mp != nil && mp.cbStack != nil && (*rtCBStack)(mp.cbStack).depth > 0 {
		return 0
	}
	fp := rtFrameAddress()
	if fp == 0 {
		return 0
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	var stackLo, stackHi uintptr
	if mp != nil && mp.stackHi != 0 {
		stackLo = mp.stackLo
		stackHi = mp.stackHi
	} else {
		stackLo, stackHi = osThreadStackBounds(fp)
		if mp != nil && stackHi != 0 {
			mp.stackLo = stackLo
			mp.stackHi = stackHi
		}
	}
	if stackLo == 0 || stackHi <= stackLo || fp < stackLo || fp+2*ptrSz > stackHi {
		return 0
	}
	textLo, textHi := gcMProfTextBounds()
	if textLo == 0 || textHi <= textLo {
		return 0
	}

	stkBase := unsafe.Pointer(stk)
	n := 0
	skipped := 0
	broken := false
	for fp != 0 && n < maxFrames {
		if (fp&(ptrSz-1)) != 0 || fp < stackLo || fp+2*ptrSz > stackHi {
			broken = true
			break
		}
		nextFP := *(*uintptr)(unsafe.Pointer(fp))
		savedLR := *(*uintptr)(unsafe.Pointer(fp + ptrSz))
		if savedLR == 0 {
			if skipped < 2 {
				broken = true
			}
			break
		}
		// Validate savedLR lies in linked Go text before recording or
		// following nextFP past the frame. Reaching the OS thread root
		// (dyld/libc/pthread) terminates cleanly once Go caller frames exist.
		if savedLR <= textLo || savedLR > textHi {
			if skipped < 2 || n == 0 {
				broken = true
			}
			break
		}
		// Skip gcMProfBacktrace's caller (gcMProfSample) and gcMProfSample's
		// caller (gcAllocObjectSlow). Neither call is in tail position.
		if skipped < 2 {
			skipped++
		} else {
			*(*uintptr)(unsafe.Add(stkBase, uintptr(n)*ptrSz)) = savedLR
			n++
		}
		if nextFP == 0 {
			break
		}
		if (nextFP&(ptrSz-1)) != 0 || nextFP <= fp || nextFP+2*ptrSz > stackHi || nextFP-fp >= (1<<20) {
			if n < maxFrames {
				broken = true
			}
			break
		}
		fp = nextFP
	}
	if !broken && n > 0 {
		return n
	}
	return 0
}

//go:nosplit
func gcMProfBucketAt(i uintptr) *gcMProfBucket {
	return (*gcMProfBucket)(unsafe.Add(unsafe.Pointer(gcMProfBucketPtr), i*unsafe.Sizeof(gcMProfBucket{})))
}

//go:nosplit
func gcMProfObjAt(i uintptr) *gcMProfObj {
	return (*gcMProfObj)(unsafe.Add(unsafe.Pointer(gcMProfObjPtr), i*unsafe.Sizeof(gcMProfObj{})))
}

//go:nosplit
func gcMProfHashSlot(b uintptr) *int32 {
	return (*int32)(unsafe.Add(unsafe.Pointer(&gcMProfHashHeads[0]), b*unsafe.Sizeof(int32(0))))
}

//go:nosplit
func gcMProfInitLocked() {
	if gcMProfInited {
		return
	}
	for i := 0; i < gcMProfHashBuckets; i++ {
		*gcMProfHashSlot(uintptr(i)) = -1
	}
	gcMProfBucketPtr = &gcMProfBucketBoot[0]
	gcMProfBucketCap = uintptr(len(gcMProfBucketBoot))
	gcMProfObjPtr = &gcMProfObjBoot[0]
	gcMProfObjCap = uintptr(len(gcMProfObjBoot))
	gcMProfInited = true
}

//go:nosplit
func gcMProfHashStack(objSize int64, stk *uintptr, n int) uint64 {
	h := uint64(objSize) * 0x9e3779b97f4a7c15
	ptrSz := unsafe.Sizeof(uintptr(0))
	for i := 0; i < n; i++ {
		pc := *(*uintptr)(unsafe.Add(unsafe.Pointer(stk), uintptr(i)*ptrSz))
		h ^= uint64(pc) + 0x9e3779b97f4a7c15 + (h << 6) + (h >> 2)
	}
	return h
}

//go:nosplit
func gcMProfStackEqual(b *gcMProfBucket, stk *uintptr, n int) bool {
	if int(b.stackLen) != n {
		return false
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	bBase := unsafe.Pointer(&b.stack[0])
	for i := 0; i < n; i++ {
		if *(*uintptr)(unsafe.Add(bBase, uintptr(i)*ptrSz)) != *(*uintptr)(unsafe.Add(unsafe.Pointer(stk), uintptr(i)*ptrSz)) {
			return false
		}
	}
	return true
}

//go:nosplit
func gcMProfEnsureBucketCapLocked() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	if gcMProfBucketLen < gcMProfBucketCap {
		return nil, 0
	}
	entrySz := unsafe.Sizeof(gcMProfBucket{})
	newCap := gcMProfBucketCap * 2
	newBytes, ok := gcAlignPage(newCap * entrySz)
	if !ok {
		return nil, 0
	}
	newBuf := osAllocPages(newBytes)
	if newBuf == nil {
		return nil, 0
	}
	memmove(newBuf, unsafe.Pointer(gcMProfBucketPtr), gcMProfBucketLen*entrySz)
	if gcMProfBucketOSB > 0 {
		oldBuf = unsafe.Pointer(gcMProfBucketPtr)
		oldBytes = gcMProfBucketOSB
	}
	gcMProfBucketPtr = (*gcMProfBucket)(newBuf)
	gcMProfBucketCap = newBytes / entrySz
	gcMProfBucketOSB = newBytes
	return oldBuf, oldBytes
}

//go:nosplit
func gcMProfEnsureObjCapLocked() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	if gcMProfObjLen < gcMProfObjCap {
		return nil, 0
	}
	entrySz := unsafe.Sizeof(gcMProfObj{})
	newCap := gcMProfObjCap * 2
	newBytes, ok := gcAlignPage(newCap * entrySz)
	if !ok {
		return nil, 0
	}
	newBuf := osAllocPages(newBytes)
	if newBuf == nil {
		return nil, 0
	}
	memmove(newBuf, unsafe.Pointer(gcMProfObjPtr), gcMProfObjLen*entrySz)
	if gcMProfObjOSB > 0 {
		oldBuf = unsafe.Pointer(gcMProfObjPtr)
		oldBytes = gcMProfObjOSB
	}
	gcMProfObjPtr = (*gcMProfObj)(newBuf)
	gcMProfObjCap = newBytes / entrySz
	gcMProfObjOSB = newBytes
	return oldBuf, oldBytes
}

// gcMProfSample records a single sampled heap allocation and draws the M's next
// exponential sampling interval. Marked //go:noinline //go:nosplit with zero
// Go-heap allocations so it stays completely off the fast path.
//
//go:noinline
//go:nosplit
func gcMProfSample(mp *mState, p unsafe.Pointer, reqSize, allocSize uintptr, noscan bool, rate int) {
	if mp != nil {
		mp.mprofRate = rate
		if rate > 1 {
			carry := mp.mprofNextSample
			if carry > 0 {
				carry = 0
			}
			mp.mprofNextSample = gcMProfExpRand(mp, rate) + carry
		} else {
			mp.mprofNextSample = 0
		}
	}
	if p == nil || rtAtomicLoadRelaxed32(&gcInProgress) != 0 {
		return
	}
	if mp != nil && mp.locks > 0 {
		return
	}

	profSize := int64(allocSize)
	if noscan && reqSize <= 16 {
		// Match Go runtime tiny-allocator 16-byte profile accounting unit.
		profSize = 16
	}
	var stk [gcMProfMaxStack]uintptr
	n := gcMProfBacktrace(mp, &stk[0], gcMProfMaxStack)
	if n == 0 {
		// Skip ehBacktrace (0), gcMProfSample (1), gcAllocObjectSlow (2).
		n = ehBacktrace(3, &stk[0], nil, gcMProfMaxStack, 0)
	}
	if n > gcMProfMaxStack {
		n = gcMProfMaxStack
	}
	h := gcMProfHashStack(profSize, &stk[0], n)
	slot := uintptr(h) & (gcMProfHashBuckets - 1)

	var oldBktBuf, oldObjBuf unsafe.Pointer
	var oldBktBytes, oldObjBytes uintptr

	gcMProfLock.lock()
	gcMProfInitLocked()
	idx := *gcMProfHashSlot(slot)
	var bktIdx uint32
	found := false
	for idx >= 0 {
		b := gcMProfBucketAt(uintptr(idx))
		if b.hash == h && b.objSize == profSize && gcMProfStackEqual(b, &stk[0], n) {
			b.allocObjects++
			bktIdx = uint32(idx)
			found = true
			break
		}
		idx = b.next
	}
	if !found {
		oldBktBuf, oldBktBytes = gcMProfEnsureBucketCapLocked()
		if gcMProfBucketLen < gcMProfBucketCap {
			bi := gcMProfBucketLen
			b := gcMProfBucketAt(bi)
			b.objSize = profSize
			b.allocObjects = 1
			b.freeObjects = 0
			b.stackLen = int32(n)
			b.hash = h
			if n > 0 {
				memmove(unsafe.Pointer(&b.stack[0]), unsafe.Pointer(&stk[0]), uintptr(n)*unsafe.Sizeof(uintptr(0)))
			}
			head := gcMProfHashSlot(slot)
			b.next = *head
			*head = int32(bi)
			gcMProfBucketLen++
			bktIdx = uint32(bi)
			found = true
		}
	}
	if found {
		oldObjBuf, oldObjBytes = gcMProfEnsureObjCapLocked()
		if gcMProfObjLen < gcMProfObjCap {
			o := gcMProfObjAt(gcMProfObjLen)
			o.objBase = uintptr(p)
			o.bucketIdx = bktIdx
			gcMProfObjLen++
		}
	}
	gcMProfLock.unlock()

	if oldBktBuf != nil {
		osFreePages(oldBktBuf, oldBktBytes)
	}
	if oldObjBuf != nil {
		osFreePages(oldObjBuf, oldObjBytes)
	}
}

// gcMProfSweep runs during STW after mark drain and before span sweep to
// credit freed objects to their allocation profile buckets.
//
//go:nosplit
func gcMProfSweep() {
	if gcMProfObjLen == 0 || gcMProfObjPtr == nil || gcMProfBucketPtr == nil {
		return
	}
	var out uintptr
	for i := uintptr(0); i < gcMProfObjLen; i++ {
		o := gcMProfObjAt(i)
		if o.objBase != 0 && !gcWeakObjMarked(unsafe.Pointer(o.objBase)) {
			if uintptr(o.bucketIdx) < gcMProfBucketLen {
				gcMProfBucketAt(uintptr(o.bucketIdx)).freeObjects++
			}
			continue
		}
		if out != i {
			*gcMProfObjAt(out) = *o
		}
		out++
	}
	gcMProfObjLen = out
}

func gcMProfCountLocked(inuseZero bool) int {
	count := 0
	for i := uintptr(0); i < gcMProfBucketLen; i++ {
		b := gcMProfBucketAt(i)
		if !inuseZero && b.allocObjects <= b.freeObjects {
			continue
		}
		count++
	}
	return count
}

func rtMemProfile(p []MemProfileRecord, inuseZero bool) (n int, ok bool) {
	gcMProfLock.lock()
	count := gcMProfCountLocked(inuseZero)
	if count > len(p) {
		gcMProfLock.unlock()
		return count, false
	}
	idx := 0
	for i := uintptr(0); i < gcMProfBucketLen; i++ {
		b := gcMProfBucketAt(i)
		if !inuseZero && b.allocObjects <= b.freeObjects {
			continue
		}
		r := &p[idx]
		r.AllocObjects = b.allocObjects
		r.AllocBytes = b.allocObjects * b.objSize
		r.FreeObjects = b.freeObjects
		r.FreeBytes = b.freeObjects * b.objSize
		r.Stack0 = [32]uintptr{}
		for j := int32(0); j < b.stackLen && j < 32; j++ {
			r.Stack0[j] = b.stack[j]
		}
		idx++
	}
	gcMProfLock.unlock()
	return count, true
}

func rtPprofMemProfileInternal(p []profilerecord.MemProfileRecord, inuseZero bool) (n int, ok bool) {
	gcMProfLock.lock()
	count := gcMProfCountLocked(inuseZero)
	if count > len(p) {
		gcMProfLock.unlock()
		return count, false
	}
	// Snapshot buckets into unmanaged OS pages before allocating Go slices so
	// gcMProfLock never nests with gcHeapLock and snapshotting never triggers
	// self-sampling in gcMProfAlloc.
	want := uintptr(count)
	gcMProfLock.unlock()

	if want == 0 {
		return 0, true
	}

	entrySz := unsafe.Sizeof(gcMProfBucket{})
	var snapBuf unsafe.Pointer
	var snapBytes uintptr
	var actual int
	for {
		if want > (^uintptr(0))/entrySz {
			return 0, true
		}
		var aligned bool
		snapBytes, aligned = gcAlignPage(want * entrySz)
		if !aligned {
			return 0, true
		}
		snapBuf = osAllocPages(snapBytes)
		if snapBuf == nil {
			return 0, true
		}
		snapCap := snapBytes / entrySz

		gcMProfLock.lock()
		actual = 0
		for i := uintptr(0); i < gcMProfBucketLen; i++ {
			b := gcMProfBucketAt(i)
			if !inuseZero && b.allocObjects <= b.freeObjects {
				continue
			}
			if uintptr(actual) < snapCap {
				dst := (*gcMProfBucket)(unsafe.Add(snapBuf, uintptr(actual)*entrySz))
				*dst = *b
			}
			actual++
		}
		gcMProfLock.unlock()

		if actual > len(p) {
			osFreePages(snapBuf, snapBytes)
			return actual, false
		}
		if uintptr(actual) <= snapCap {
			break
		}
		osFreePages(snapBuf, snapBytes)
		want = uintptr(actual)
	}

	for i := 0; i < actual; i++ {
		b := (*gcMProfBucket)(unsafe.Add(snapBuf, uintptr(i)*entrySz))
		var stk []uintptr
		nStk := b.stackLen
		if nStk > gcMProfMaxStack {
			nStk = gcMProfMaxStack
		}
		if nStk > 0 {
			stk = make([]uintptr, nStk)
			for j := int32(0); j < nStk; j++ {
				stk[j] = b.stack[j]
			}
		}
		p[i] = profilerecord.MemProfileRecord{
			ObjectSize:   b.objSize,
			AllocObjects: b.allocObjects,
			FreeObjects:  b.freeObjects,
			Stack:        stk,
		}
	}
	osFreePages(snapBuf, snapBytes)
	return actual, true
}

func rtPprofGoroutineProfile(p []profilerecord.StackRecord, labels []unsafe.Pointer) (n int, ok bool) {
	if len(p) < 1 {
		return 1, false
	}
	var pcs [32]uintptr
	cnt := Callers(2, pcs[:])
	stk := make([]uintptr, cnt)
	copy(stk, pcs[:cnt])
	p[0] = profilerecord.StackRecord{Stack: stk}
	if len(labels) > 0 {
		if gp := rtCurrentG(); gp != nil {
			labels[0] = gp.profLabels
		}
	}
	return 1, true
}
