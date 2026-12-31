//go:build llgo && !freestanding && windows && amd64

package runtime

import "unsafe"

// Native Win64 CPU profiler sampler thread using kernel32.dll SuspendThread,
// GetThreadContext, and ResumeThread without holding any Go lock across suspend.

const (
	winContextControl        = uint32(0x00100001)
	winContextInteger        = uint32(0x00100002)
	winSuspendFailed         = uint32(0xFFFFFFFF)
	winProfMinIntervalMs     = uint32(1)
	winPageNoAccess          = uint32(0x01)
	winThreadPriorityHighest = int32(2)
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

//llgo:nonblocking
//go:linkname winSetThreadPriority stdcall.SetThreadPriority
func winSetThreadPriority(h uintptr, priority int32) int32

//go:noescape
//llgo:nonblocking
//go:linkname winGetThreadContext stdcall.GetThreadContext
func winGetThreadContext(h uintptr, ctx *winContext) int32

//go:nosplit
func winProfLookupFn(pc uintptr, imageBase *uintptr) *winRuntimeFunction {
	return winRtlLookupFunctionEntry(pc, imageBase, nil)
}

// winProfUnwindContext walks up to winProfMaxStack frames from a suspended
// Win64 CONTEXT using SEH RtlLookupFunctionEntry + RtlVirtualUnwind while
// validating every unwind-accessed stack and frame-register address via
// ReadProcessMemory before invoking RtlVirtualUnwind.
//
//go:nosplit
func winProfUnwindContext(ctx *winContext, textLo, textHi uintptr, dst *[winProfMaxStack]uintptr) int {
	if ctx == nil || dst == nil {
		return 0
	}
	pc := uintptr(ctx.rip)
	if pc == 0 {
		return 0
	}
	if textHi > textLo && (pc < textLo || pc >= textHi) {
		return 0
	}
	dst[0] = pc + 1
	n := 1
	proc := winGetCurrentProcess()
	for n < len(dst) {
		curPC := uintptr(ctx.rip)
		prevRSP := ctx.rsp
		if curPC < 4096 || prevRSP == 0 || (prevRSP&7) != 0 {
			break
		}
		slot, ok := winProfReadUintptr(proc, uintptr(prevRSP))
		if !ok {
			break
		}
		var imageBase uintptr
		fn := winRtlLookupFunctionEntry(curPC, &imageBase, nil)
		if fn == nil {
			nextPC := slot
			if nextPC < 4096 {
				break
			}
			ctx.rip = uint64(nextPC)
			ctx.rsp = prevRSP + 8
			dst[n] = nextPC
			n++
			continue
		}
		if !winProfValidateUnwindFrame(proc, imageBase, curPC, fn, ctx) {
			break
		}
		var handlerData unsafe.Pointer
		var establisher uintptr
		winRtlVirtualUnwind(winUnwFlagNHandler, imageBase, curPC, fn, ctx, &handlerData, &establisher, nil)
		nextPC := uintptr(ctx.rip)
		if nextPC < 4096 {
			break
		}
		if ctx.rsp < prevRSP || (ctx.rsp == prevRSP && nextPC == curPC) ||
			ctx.rsp-prevRSP > uint64(winProfMaxFPStride) || (ctx.rsp&7) != 0 {
			break
		}
		dst[n] = nextPC
		n++
	}
	return n
}

//go:noinline
//go:nosplit
func winProfCaptureCallerPC(out *uintptr) {
	var raw [1248]byte
	ctx := winAlignContext(&raw[0])
	winRtlCaptureContext(ctx)
	pc := uintptr(ctx.rip)
	var imageBase uintptr
	if fn := winRtlLookupFunctionEntry(pc, &imageBase, nil); fn != nil {
		var hdata unsafe.Pointer
		var est uintptr
		winRtlVirtualUnwind(winUnwFlagNHandler, imageBase, pc, fn, ctx, &hdata, &est, nil)
		*out = uintptr(ctx.rip)
	}
}

//go:noinline
//go:nosplit
func winProfNonLeafSamplePC() uintptr {
	var buf [96]byte
	buf[0] = 1
	var pc uintptr
	winProfCaptureCallerPC(&pc)
	if buf[0] == 0 {
		return 0
	}
	return pc
}

//go:nosplit
func winProfTestFaultRecoveryArch() int32 {
	var stk [winProfMaxStack]uintptr
	stk[0] = 1
	if n := winProfWalkFrames(&stk, 1, 1); n != 1 {
		return int32(n)
	}
	if n := winProfWalkFrames(&stk, 1, 0x1000); n != 1 {
		return int32(n)
	}
	var raw [1248]byte
	ctx := winAlignContext(&raw[0])
	ctx.rip = 0x2000
	ctx.rsp = 1
	if n := winProfUnwindContext(ctx, 0, 0, &stk); n != 1 {
		return int32(n)
	}
	ctx.rip = 0x2000
	ctx.rsp = 0x1000
	if n := winProfUnwindContext(ctx, 0, 0, &stk); n != 1 {
		return int32(n)
	}

	// Verify non-leaf SEH unwind recovery when [rsp] is readable on a committed
	// page while the deeper frame return-address / frame-register slots fall on
	// an adjacent uncommitted page.
	nonLeafPC := winProfNonLeafSamplePC()
	var imgBase uintptr
	if nonLeafPC == 0 || winRtlLookupFunctionEntry(nonLeafPC, &imgBase, nil) == nil {
		return -1
	}
	mem := winVirtualAlloc(nil, 2*4096, winMemReserve, winPageNoAccess)
	if mem == nil {
		return -2
	}
	if winVirtualAlloc(mem, 4096, winMemCommit, winPageReadWrite) == nil {
		_ = winVirtualFree(mem, 0, winMemRelease)
		return -3
	}
	ctx.rip = uint64(nonLeafPC)
	ctx.rsp = uint64(uintptr(mem) + 4096 - 8)
	ctx.rbp = uint64(uintptr(mem) + 4096 - 8)
	n1 := winProfUnwindContext(ctx, 0, 0, &stk)

	ctx.rip = uint64(nonLeafPC)
	ctx.rsp = uint64(uintptr(mem) + 4096 - 8)
	ctx.rbp = uint64(uintptr(mem) + 4096 + 88)
	n1b := winProfUnwindContext(ctx, 0, 0, &stk)

	ctx.rip = uint64(nonLeafPC)
	ctx.rsp = uint64(uintptr(mem) + 64)
	ctx.rbp = 0x1000
	n2 := winProfUnwindContext(ctx, 0, 0, &stk)
	_ = winVirtualFree(mem, 0, winMemRelease)
	if n1 != 1 {
		return int32(n1)
	}
	if n1b != 1 {
		return int32(n1b)
	}
	return int32(n2)
}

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
		if rtAtomicLoadSeq32(&winProfStopReq) == 0 && rtAtomicLoadRelaxed32(&rtProfActive) != 0 {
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
					n = winProfUnwindContext(ctx, textLo, textHi, &stk)
				}
				_ = winResumeThread(h)
				if n == 0 {
					continue
				}
				rtAtomicXadd32(&rtProfInHandler, 1)
				if rtAtomicLoadSeq32(&rtProfActive) != 0 &&
					rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
					rtAtomicLoadSeq32(&gcInProgress) == 0 {
					rtProfRecordSample(&stk[0], n, nil)
				}
				rtAtomicXadd32(&rtProfInHandler, -1)
			}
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
	_ = winSetThreadPriority(h, winThreadPriorityHighest)
	_ = winCloseHandle(h)
}

func rtProfStopTimer() {
	rtAtomicStoreSeq32(&winProfStopReq, 1)
	for rtAtomicLoadSeq32(&winProfRunning) != 0 {
		winSleep(1)
	}
}
