//go:build llgo && !freestanding

package runtime

import (
	"internal/profilerecord"
	"unsafe"
)

// CPU profile sample ring buffer and memory allocation profiler (MemProfile +
// runtime/pprof heap/allocs/CPU profiles).
//
// All memory-profiler globals are prefixed with `gcMProf` so the compiler's
// isGCTrackedGlobal excludes gcMProfObjs from strong GC root scanning.

const (
	rtProfMaxStack = 32
	rtProfDataCap  = 16384 // uint64 words in CPU sample ring buffer
	rtProfTagsCap  = 2048  // tags/records cap per flush window

	gcMProfMaxStack    = 32
	gcMProfHashBuckets = 256
)

// --- CPU Profiling Buffer ---

var (
	rtProfLock        rtMutex
	rtProfBufBusy     uint32 // try-lock guard (1 while signal handler or reader touches ring)
	rtProfInHandler   uint32 // active SIGPROF handler count
	rtProfActive      uint32 // 1 while profiling is enabled
	rtProfStopped     uint32 // 1 after SetCPUProfileRate(0) until EOF returned
	rtProfHeaderSent  uint32 // 1 once period header {3, 0, hz} was emitted
	rtProfSessionHz   uint32
	rtProfWakeSeq     uint32
	rtProfLostSamples uint32

	rtProfDataBuf [rtProfDataCap]uint64
	rtProfDataLen int
	rtProfTagsBuf [rtProfTagsCap]unsafe.Pointer
	rtProfTagsLen int

	// Drain scratch buffers (owned exclusively by rtPprofReadProfile under rtProfLock).
	rtProfDrainData [rtProfDataCap]uint64
	rtProfDrainTags [rtProfTagsCap]unsafe.Pointer
)

// rtProfRecordSample is invoked from the async-signal-safe SIGPROF handler
// (Color 0). It uses a non-blocking CAS try-lock so it can never deadlock
// against a thread interrupted inside rtPprofReadProfile.
//
//go:nosplit
func rtProfRecordSample(pcs *uintptr, n int, tag unsafe.Pointer) {
	if pcs == nil || n <= 0 || rtAtomicLoadRelaxed32(&rtProfActive) == 0 {
		return
	}
	if n > rtProfMaxStack {
		n = rtProfMaxStack
	}
	if !rtAtomicCas32(&rtProfBufBusy, 0, 1) {
		rtAtomicXadd32(&rtProfLostSamples, 1)
		return
	}
	need := 3 + n
	if rtProfDataLen+need <= rtProfDataCap && rtProfTagsLen < rtProfTagsCap {
		base := unsafe.Pointer(&rtProfDataBuf[0])
		off := uintptr(rtProfDataLen)
		*(*uint64)(unsafe.Add(base, off*8)) = uint64(need)
		*(*uint64)(unsafe.Add(base, (off+1)*8)) = uint64(osNanotime())
		*(*uint64)(unsafe.Add(base, (off+2)*8)) = 1
		ptrSz := unsafe.Sizeof(uintptr(0))
		for i := 0; i < n; i++ {
			pc := *(*uintptr)(unsafe.Add(unsafe.Pointer(pcs), uintptr(i)*ptrSz))
			*(*uint64)(unsafe.Add(base, (off+3+uintptr(i))*8)) = uint64(pc)
		}
		rtProfDataLen += need
		*(*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&rtProfTagsBuf[0]), uintptr(rtProfTagsLen)*ptrSz)) = tag
		rtProfTagsLen++
	} else {
		rtAtomicXadd32(&rtProfLostSamples, 1)
	}
	rtAtomicStoreSeq32(&rtProfBufBusy, 0)
}

func rtSetCPUProfileRate(hz int) {
	if hz < 0 {
		hz = 0
	}
	if hz > 1000 {
		hz = 1000
	}
	rtProfLock.lock()
	if hz == 0 {
		rtProfStopTimer()
		rtAtomicStoreSeq32(&rtProfActive, 0)
		for rtAtomicLoadSeq32(&rtProfInHandler) != 0 {
			osYield()
		}
		rtCPUProfileRate = 0
		rtAtomicStoreSeq32(&rtProfStopped, 1)
		rtAtomicXadd32(&rtProfWakeSeq, 1)
		osFutexWake(&rtProfWakeSeq, 1)
		rtProfLock.unlock()
		return
	}

	// Start a new profiling session.
	rtProfStopTimer()
	rtAtomicStoreSeq32(&rtProfActive, 0)
	for rtAtomicLoadSeq32(&rtProfInHandler) != 0 {
		osYield()
	}
	for !rtAtomicCas32(&rtProfBufBusy, 0, 1) {
		osYield()
	}
	rtProfDataLen = 0
	rtProfTagsLen = 0
	rtAtomicStore32(&rtProfLostSamples, 0)
	rtAtomicStoreSeq32(&rtProfBufBusy, 0)

	rtCPUProfileRate = hz
	rtAtomicStore32(&rtProfSessionHz, uint32(hz))
	rtAtomicStore32(&rtProfHeaderSent, 0)
	rtAtomicStoreSeq32(&rtProfStopped, 0)
	rtAtomicStoreSeq32(&rtProfActive, 1)
	rtProfStartTimer(hz)
	rtProfLock.unlock()
}

func rtPprofReadProfile() ([]uint64, []unsafe.Pointer, bool) {
	for {
		rtProfLock.lock()
		needHeader := rtAtomicLoad32(&rtProfHeaderSent) == 0
		hz := uint64(rtAtomicLoad32(&rtProfSessionHz))
		if hz == 0 {
			hz = 100
		}

		// Snapshot buffered samples under the try-lock spin (bounded because
		// SIGPROF handler executes in <1us and never blocks).
		for !rtAtomicCas32(&rtProfBufBusy, 0, 1) {
			osYield()
		}
		dLen := rtProfDataLen
		tLen := rtProfTagsLen
		if dLen > 0 {
			memmove(unsafe.Pointer(&rtProfDrainData[0]), unsafe.Pointer(&rtProfDataBuf[0]), uintptr(dLen)*8)
			rtProfDataLen = 0
		}
		if tLen > 0 {
			memmove(unsafe.Pointer(&rtProfDrainTags[0]), unsafe.Pointer(&rtProfTagsBuf[0]), uintptr(tLen)*unsafe.Sizeof(unsafe.Pointer(nil)))
			rtProfTagsLen = 0
		}
		rtAtomicStoreSeq32(&rtProfBufBusy, 0)

		stopped := rtAtomicLoadSeq32(&rtProfStopped) != 0
		if needHeader {
			rtAtomicStore32(&rtProfHeaderSent, 1)
		}
		rtProfLock.unlock()

		if needHeader || dLen > 0 || stopped {
			extraData := 0
			extraTags := 0
			if needHeader {
				extraData = 3
				extraTags = 1
			}
			totalData := extraData + dLen
			totalTags := extraTags + tLen
			var outData []uint64
			var outTags []unsafe.Pointer
			if totalData > 0 {
				outData = make([]uint64, totalData)
				outTags = make([]unsafe.Pointer, totalTags)
				if needHeader {
					outData[0] = 3
					outData[1] = 0
					outData[2] = hz
					outTags[0] = nil
				}
				for i := 0; i < dLen; i++ {
					outData[extraData+i] = rtProfDrainData[i]
				}
				for i := 0; i < tLen; i++ {
					outTags[extraTags+i] = rtProfDrainTags[i]
				}
			}
			return outData, outTags, stopped
		}

		// On Darwin, runtime/pprof.profileWriter already sleeps 100ms between
		// calls. On single-M mode, never block the OS thread.
		if GOOS == "darwin" || rtMultiM == 0 {
			return nil, nil, false
		}
		seq := rtAtomicLoad32(&rtProfWakeSeq)
		if rtAtomicLoadSeq32(&rtProfStopped) == 0 && rtProfDataLen == 0 {
			entersyscallblock()
			osFutexWait(&rtProfWakeSeq, seq, 25_000_000)
			exitsyscall()
		}
	}
}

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

	gcMProfNextSample int64 = 512 * 1024
)

//go:nosplit
func gcMProfSampleEvery() bool {
	return MemProfileRate == 1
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

// gcMProfAlloc samples heap allocations according to MemProfileRate.
// Marked //go:nosplit with zero Go-heap allocations so it is safe to call
// directly from gcAllocObjectSlow.
//
//go:noinline
//go:nosplit
func gcMProfAlloc(p unsafe.Pointer, reqSize, allocSize uintptr, noscan bool) {
	rate := MemProfileRate
	if rate <= 0 || p == nil || rtAtomicLoadRelaxed32(&gcInProgress) != 0 {
		return
	}
	if mp := gTLS.m; mp != nil && mp.locks > 0 {
		return
	}
	if rate > 1 {
		charge := int64(allocSize)
		if charge < 8192 && allocSize <= gcMaxSmallSize {
			charge = 8192
		}
		rem := int64(rtAtomicXadd64((*uint64)(unsafe.Pointer(&gcMProfNextSample)), -charge))
		if rem > 0 {
			return
		}
		rtAtomicStore64((*uint64)(unsafe.Pointer(&gcMProfNextSample)), uint64(rate))
	}

	profSize := int64(allocSize)
	if noscan && reqSize <= 16 {
		// Match Go runtime tiny-allocator 16-byte profile accounting unit.
		profSize = 16
	}
	var stk [gcMProfMaxStack]uintptr
	n := ehBacktrace(3, &stk[0], nil, gcMProfMaxStack, 0)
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

func rtMemProfile(p []MemProfileRecord, inuseZero bool) (n int, ok bool) {
	gcMProfLock.lock()
	count := 0
	for i := uintptr(0); i < gcMProfBucketLen; i++ {
		b := gcMProfBucketAt(i)
		if !inuseZero && b.allocObjects <= b.freeObjects {
			continue
		}
		count++
	}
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
	count := 0
	for i := uintptr(0); i < gcMProfBucketLen; i++ {
		b := gcMProfBucketAt(i)
		if !inuseZero && b.allocObjects <= b.freeObjects {
			continue
		}
		count++
	}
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
