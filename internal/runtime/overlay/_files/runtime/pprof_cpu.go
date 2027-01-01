//go:build llgo && !freestanding

package runtime

import "unsafe"

// CPU profile sample ring buffer and reader (SetCPUProfileRate / ReadProfile).

const (
	rtProfMaxStack = 32
	rtProfDataCap  = 16384 // uint64 words in CPU sample ring buffer
	rtProfTagsCap  = 2048  // tags/records cap per flush window
)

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
	rtProfDataLen uint32
	rtProfTagsBuf [rtProfTagsCap]unsafe.Pointer
	rtProfTagsLen uint32

	// Drain scratch buffers (owned exclusively by rtPprofReadProfile under rtProfLock).
	rtProfDrainData [rtProfDataCap]uint64
	rtProfDrainTags [rtProfTagsCap]unsafe.Pointer

	// Linked Go executable text PC bounds derived once from .llgo_pcln
	// (lock-free, zero allocations) shared by CPU and heap profilers.
	rtPCLNTextInit uint32
	rtPCLNTextLo   uintptr
	rtPCLNTextHi   uintptr
)

// rtPCLNTextBounds returns the linked Go executable text PC bounds [lo, hi)
// scanned once from .llgo_pcln without locks or heap allocations.
//
//go:noinline
//go:nosplit
func rtPCLNTextBounds() (lo, hi uintptr) {
	if rtAtomicLoad32(&rtPCLNTextInit) == 2 {
		return rtPCLNTextLo, rtPCLNTextHi
	}
	if rtAtomicCas32(&rtPCLNTextInit, 0, 1) {
		start := rtPCLNStart()
		end := rtPCLNEnd()
		entSz := unsafe.Sizeof(pclnDiskEntry{})
		var minPC, maxPC uintptr
		if start != 0 && end > start && end-start >= entSz {
			n := (end - start) / entSz
			for i := uintptr(0); i < n; i++ {
				e, ok := rtPCLNDecodeDiskEntry(start + i*entSz)
				if !ok {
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
		rtPCLNTextLo = minPC
		rtPCLNTextHi = maxPC
		rtAtomicStoreSeq32(&rtPCLNTextInit, 2)
		return minPC, maxPC
	}
	for rtAtomicLoad32(&rtPCLNTextInit) != 2 {
		rtProcPause()
	}
	return rtPCLNTextLo, rtPCLNTextHi
}

// rtProfRecordSample is invoked from the async-signal-safe SIGPROF handler
// (Color 0). It uses a non-blocking CAS try-lock so it can never deadlock
// against a thread interrupted inside rtPprofReadProfile.
//
//go:nosplit
//go:nowritebarrierrec
//go:norace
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
	need := uint32(3 + n)
	dLen := rtAtomicLoadRelaxed32(&rtProfDataLen)
	tLen := rtAtomicLoadRelaxed32(&rtProfTagsLen)
	if dLen+need <= rtProfDataCap && tLen < rtProfTagsCap {
		base := unsafe.Pointer(&rtProfDataBuf[0])
		off := uintptr(dLen)
		*(*uint64)(unsafe.Add(base, off*8)) = uint64(need)
		*(*uint64)(unsafe.Add(base, (off+1)*8)) = uint64(osSignalNanotime())
		*(*uint64)(unsafe.Add(base, (off+2)*8)) = 1
		ptrSz := unsafe.Sizeof(uintptr(0))
		for i := 0; i < n; i++ {
			pc := *(*uintptr)(unsafe.Add(unsafe.Pointer(pcs), uintptr(i)*ptrSz))
			*(*uint64)(unsafe.Add(base, (off+3+uintptr(i))*8)) = uint64(pc)
		}
		tagSlot := (*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&rtProfTagsBuf[0]), uintptr(tLen)*ptrSz))
		rtAtomicStorePtr(tagSlot, tag)
		rtAtomicStoreSeq32(&rtProfTagsLen, tLen+1)
		rtAtomicStoreSeq32(&rtProfDataLen, dLen+need)
	} else {
		rtAtomicXadd32(&rtProfLostSamples, 1)
	}
	rtAtomicStoreSeq32(&rtProfBufBusy, 0)
}

// gcScanProfRootsImpl explicitly shades buffered CPU profile label tags during
// GC mark after draining any active SIGPROF / Win32 sampler handlers (covering
// both multi-M STW and single-M GC paths).
//
//go:nosplit
//go:nowritebarrierrec
func gcScanProfRootsImpl() {
	rtProfWaitHandlersDone()
	n := rtAtomicLoad32(&rtProfTagsLen)
	if n > rtProfTagsCap {
		n = rtProfTagsCap
	}
	ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
	for i := uint32(0); i < n; i++ {
		slot := (*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&rtProfTagsBuf[0]), uintptr(i)*ptrSz))
		if tag := rtAtomicLoadPtr(slot); tag != nil {
			gcShade(tag)
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtProfWaitHandlersDone() {
	for rtAtomicLoadSeq32(&rtProfInHandler) != 0 {
		rtProcPause()
	}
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
		rtAtomicStoreSeq32(&rtProfActive, 0)
		rtProfStopTimer()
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
	rtSetOptionalHook(&gcHookProfDrain, rtFuncVal0Ptr(rtProfWaitHandlersDone))
	rtSetOptionalHook(&gcHookScanProfRoots, rtFuncVal0Ptr(gcScanProfRootsImpl))
	rtAtomicStoreSeq32(&rtProfActive, 0)
	rtProfStopTimer()
	for rtAtomicLoadSeq32(&rtProfInHandler) != 0 {
		osYield()
	}
	for !rtAtomicCas32(&rtProfBufBusy, 0, 1) {
		osYield()
	}
	rtAtomicStoreSeq32(&rtProfDataLen, 0)
	rtAtomicStoreSeq32(&rtProfTagsLen, 0)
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
		dLen := int(rtAtomicLoadRelaxed32(&rtProfDataLen))
		tLen := int(rtAtomicLoadRelaxed32(&rtProfTagsLen))
		if dLen > 0 {
			memmove(unsafe.Pointer(&rtProfDrainData[0]), unsafe.Pointer(&rtProfDataBuf[0]), uintptr(dLen)*8)
			rtAtomicStoreSeq32(&rtProfDataLen, 0)
		}
		if tLen > 0 {
			memmove(unsafe.Pointer(&rtProfDrainTags[0]), unsafe.Pointer(&rtProfTagsBuf[0]), uintptr(tLen)*unsafe.Sizeof(unsafe.Pointer(nil)))
			rtAtomicStoreSeq32(&rtProfTagsLen, 0)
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

		// On single-M mode, yield cooperatively instead of blocking the OS
		// thread or busy-spinning in profileWriter. On Darwin multi-M,
		// runtime/pprof.profileWriter already sleeps 100ms between calls.
		if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
			Gosched()
			return nil, nil, false
		}
		if GOOS == "darwin" {
			return nil, nil, false
		}
		seq := rtAtomicLoadSeq32(&rtProfWakeSeq)
		if rtAtomicLoadSeq32(&rtProfStopped) == 0 && rtAtomicLoadSeq32(&rtProfDataLen) == 0 {
			rtProfWaitWake(seq)
		}
	}
}

// rtProfWaitWake detaches the current M from STW and sleeps on rtProfWakeSeq
// for up to 25ms. Keeping the detached syscall window in a non-inlined
// //go:nosplit helper prevents escape/suspend from promoting osFutexWait's
// stack-local timespec into a Go heap allocation while detached from STW.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtProfWaitWake(seq uint32) {
	entersyscallblock()
	osFutexWait(&rtProfWakeSeq, seq, 25_000_000)
	exitsyscall()
}
