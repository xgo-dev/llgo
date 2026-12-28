//go:build llgo && !freestanding && windows && amd64

package runtime

import "unsafe"

// Native Win64 CPU profiler sampler thread using kernel32.dll SuspendThread,
// GetThreadContext, and ResumeThread without holding any Go lock across suspend.

const (
	winContextControl    = uint32(0x00100001)
	winContextInteger    = uint32(0x00100002)
	winSuspendFailed     = uint32(0xFFFFFFFF)
	winProfMinIntervalMs = uint32(1)
)

var (
	winProfStopReq    uint32
	winProfRunning    uint32
	winProfIntervalMs uint32
	winProfEntryPC    unsafe.Pointer
	winProfCtxRaw     [1248]byte // owned exclusively by the single sampler thread
)

//llgo:nonblocking
//go:linkname winSuspendThread stdcall.SuspendThread
func winSuspendThread(h uintptr) uint32

//llgo:nonblocking
//go:linkname winResumeThread stdcall.ResumeThread
func winResumeThread(h uintptr) uint32

//go:noescape
//llgo:nonblocking
//go:linkname winGetThreadContext stdcall.GetThreadContext
func winGetThreadContext(h uintptr, ctx *winContext) int32

// winProfThreadEntry runs on a dedicated Win32 OS thread whose PE .tls block
// starts zeroed (gTLS.m == nil, gTLS.curG == nil), so STW GC never waits on
// the sampler thread and sampling never allocates on the Go heap.
//
//go:noinline
//go:nosplit
func winProfThreadEntry(arg unsafe.Pointer) unsafe.Pointer {
	_ = arg
	ctx := winAlignContext(&winProfCtxRaw[0])
	textLo, textHi := rtPCLNTextBounds()

	for rtAtomicLoadSeq32(&winProfStopReq) == 0 && rtAtomicLoadRelaxed32(&rtProfActive) != 0 {
		ms := rtAtomicLoad32(&winProfIntervalMs)
		if ms < winProfMinIntervalMs {
			ms = winProfMinIntervalMs
		}
		winSleep(ms)
		if rtAtomicLoadSeq32(&winProfStopReq) != 0 || rtAtomicLoadRelaxed32(&rtProfActive) == 0 {
			break
		}
		if textHi <= textLo {
			textLo, textHi = rtPCLNTextBounds()
		}
		cnt := rtAtomicLoad32(&winLiveThreadCount)
		if cnt > uint32(len(winLiveThreadHandles)) {
			cnt = uint32(len(winLiveThreadHandles))
		}
		for i := uint32(0); i < cnt; i++ {
			if rtAtomicLoadSeq32(&winProfStopReq) != 0 {
				break
			}
			h := uintptr(rtAtomicLoad64(&winLiveThreadHandles[i]))
			if h == 0 {
				continue
			}
			if winSuspendThread(h) == winSuspendFailed {
				continue
			}
			ctx.contextFlags = winContextControl | winContextInteger
			ok := winGetThreadContext(h, ctx)
			var stk [winProfMaxStack]uintptr
			n := 0
			if ok != 0 {
				pc := uintptr(ctx.rip)
				fp := uintptr(ctx.rbp)
				if pc != 0 && (textHi <= textLo || (pc >= textLo && pc < textHi)) {
					stk[0] = pc + 1
					n = winProfWalkFrames(&stk, 1, fp)
				}
			}
			_ = winResumeThread(h)
			if n == 0 {
				continue
			}
			rtProfRecordSample(&stk[0], n, nil)
		}
	}

	rtAtomicStoreSeq32(&winProfRunning, 0)
	return nil
}

//go:nosplit
func winProfCodePtr() unsafe.Pointer {
	if p := rtAtomicLoadPtr(&winProfEntryPC); p != nil {
		return p
	}
	fn := winProfThreadEntry
	if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn)); fv != nil {
		pc := *(*unsafe.Pointer)(fv)
		rtAtomicStorePtr(&winProfEntryPC, pc)
		return pc
	}
	return nil
}

func rtProfStartTimer(hz int) {
	rtProfStopTimer()
	if hz <= 0 {
		return
	}
	ms := uint32(1000 / hz)
	if ms < winProfMinIntervalMs {
		ms = winProfMinIntervalMs
	}
	rtAtomicStore32(&winProfIntervalMs, ms)
	rtAtomicStoreSeq32(&winProfStopReq, 0)
	rtAtomicStoreSeq32(&winProfRunning, 1)
	entry := winProfCodePtr()
	if entry == nil {
		rtAtomicStoreSeq32(&winProfRunning, 0)
		return
	}
	h := winCreateThread(nil, 256<<10, entry, nil, winStackSizeParamIsAReservation, nil)
	if h == 0 {
		rtAtomicStoreSeq32(&winProfRunning, 0)
		return
	}
	_ = winCloseHandle(h)
}

func rtProfStopTimer() {
	rtAtomicStoreSeq32(&winProfStopReq, 1)
	for rtAtomicLoadSeq32(&winProfRunning) != 0 {
		winSleep(1)
	}
}
