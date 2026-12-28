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
	winPageNoAccess      = uint32(0x01)

	winUnwFlagChainInfo byte = 0x04
	winUnwOpPushNonvol  byte = 0
	winUnwOpAllocLarge  byte = 1
	winUnwOpAllocSmall  byte = 2
	winUnwOpSetFPReg    byte = 3
	winUnwOpSaveNonvol  byte = 4
	winUnwOpSaveNVFar   byte = 5
	winUnwOpEpilog      byte = 6
	winUnwOpSaveXMM128  byte = 8
	winUnwOpSaveXMMFar  byte = 9
	winUnwOpPushMachFrm byte = 10
	winUnwMaxChainDepth      = 8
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

//go:nosplit
func winProfCtxIntReg(ctx *winContext, reg byte) (uintptr, bool) {
	switch reg {
	case 0:
		return uintptr(ctx.rax), true
	case 1:
		return uintptr(ctx.rcx), true
	case 2:
		return uintptr(ctx.rdx), true
	case 3:
		return uintptr(ctx.rbx), true
	case 4:
		return uintptr(ctx.rsp), true
	case 5:
		return uintptr(ctx.rbp), true
	case 6:
		return uintptr(ctx.rsi), true
	case 7:
		return uintptr(ctx.rdi), true
	case 8:
		return uintptr(ctx.r8), true
	case 9:
		return uintptr(ctx.r9), true
	case 10:
		return uintptr(ctx.r10), true
	case 11:
		return uintptr(ctx.r11), true
	case 12:
		return uintptr(ctx.r12), true
	case 13:
		return uintptr(ctx.r13), true
	case 14:
		return uintptr(ctx.r14), true
	case 15:
		return uintptr(ctx.r15), true
	default:
		return 0, false
	}
}

//go:nosplit
func winProfUnwindCodeSlots(op, info byte) int {
	switch op {
	case winUnwOpPushNonvol, winUnwOpAllocSmall, winUnwOpSetFPReg, winUnwOpEpilog, winUnwOpPushMachFrm:
		return 1
	case winUnwOpAllocLarge:
		if info == 0 {
			return 2
		}
		if info == 1 {
			return 3
		}
		return 0
	case winUnwOpSaveNonvol, winUnwOpSaveXMM128:
		return 2
	case winUnwOpSaveNVFar, winUnwOpSaveXMMFar:
		return 3
	default:
		return 0
	}
}

// winProfValidateUnwindFrame parses fn's PE32+ UNWIND_INFO (including chained
// RUNTIME_FUNCTION blocks) via ReadProcessMemory and probes every stack and
// frame-register slot that RtlVirtualUnwind can dereference so a corrupted or
// partially unmapped non-leaf frame never faults the sampler thread.
//
//go:nosplit
func winProfValidateUnwindFrame(proc, imageBase, curPC uintptr, fn *winRuntimeFunction, ctx *winContext) bool {
	if imageBase == 0 || fn == nil || ctx == nil {
		return false
	}
	origRSP := uintptr(ctx.rsp)
	if origRSP == 0 || (origRSP&7) != 0 {
		return false
	}
	simRSP := origRSP
	var curFn winRuntimeFunction
	if !winProfReadBytes(proc, uintptr(unsafe.Pointer(fn)), unsafe.Pointer(&curFn), unsafe.Sizeof(curFn)) {
		return false
	}
	firstBlock := true
	machFrame := false
	for depth := 0; depth < winUnwMaxChainDepth; depth++ {
		hops := 0
		for (curFn.unwindData & 1) != 0 {
			if hops >= winUnwMaxChainDepth {
				return false
			}
			hops++
			nextAddr := imageBase + uintptr(curFn.unwindData&^uint32(1))
			if !winProfReadBytes(proc, nextAddr, unsafe.Pointer(&curFn), unsafe.Sizeof(curFn)) {
				return false
			}
		}
		if curFn.unwindData == 0 {
			return false
		}
		uinfo := imageBase + uintptr(curFn.unwindData)
		var hdr [4]byte
		if !winProfReadBytes(proc, uinfo, unsafe.Pointer(&hdr[0]), 4) {
			return false
		}
		ver := hdr[0] & 0x07
		flags := hdr[0] >> 3
		if ver != 1 && ver != 2 {
			return false
		}
		prologSize := uintptr(hdr[1])
		count := int(hdr[2])
		frameReg := hdr[3] & 0x0F
		frameOff := uintptr(hdr[3]>>4) * 16

		prologOff := ^uintptr(0)
		if firstBlock {
			fnStart := imageBase + uintptr(curFn.beginAddress)
			if curPC < fnStart {
				return false
			}
			if curPC < fnStart+prologSize {
				prologOff = curPC - fnStart
			}
		}
		firstBlock = false

		var codes [256]uint16
		if count > 0 {
			if !winProfReadBytes(proc, uinfo+4, unsafe.Pointer(&codes[0]), uintptr(count)*2) {
				return false
			}
		}

		saveBase := simRSP
		if frameReg != 0 {
			for i := 0; i < count; {
				c := codes[i]
				cOff := uintptr(byte(c))
				op := byte(c>>8) & 0x0F
				info := byte(c>>12) & 0x0F
				step := winProfUnwindCodeSlots(op, info)
				if step == 0 || i+step > count {
					return false
				}
				if op == winUnwOpSetFPReg && prologOff >= cOff {
					fpVal, ok := winProfCtxIntReg(ctx, frameReg)
					if !ok || fpVal < frameOff {
						return false
					}
					fpBase := fpVal - frameOff
					if (fpBase&7) != 0 || fpBase < origRSP || fpBase-origRSP > winProfMaxFPStride {
						return false
					}
					saveBase = fpBase
					break
				}
				i += step
			}
		}

		for i := 0; i < count; {
			c := codes[i]
			cOff := uintptr(byte(c))
			op := byte(c>>8) & 0x0F
			info := byte(c>>12) & 0x0F
			step := winProfUnwindCodeSlots(op, info)
			if step == 0 || i+step > count {
				return false
			}
			if prologOff < cOff {
				i += step
				continue
			}
			switch op {
			case winUnwOpPushNonvol:
				if !winProfValidateRange(proc, simRSP, 8) {
					return false
				}
				if simRSP+8 < simRSP || (simRSP+8)-origRSP > winProfMaxFPStride {
					return false
				}
				simRSP += 8
			case winUnwOpAllocLarge:
				var sz uintptr
				if info == 0 {
					sz = uintptr(codes[i+1]) * 8
				} else {
					sz = uintptr(uint32(codes[i+1]) | (uint32(codes[i+2]) << 16))
				}
				if sz > winProfMaxFPStride || simRSP+sz < simRSP || (simRSP+sz)-origRSP > winProfMaxFPStride {
					return false
				}
				simRSP += sz
			case winUnwOpAllocSmall:
				sz := uintptr(info)*8 + 8
				if simRSP+sz < simRSP || (simRSP+sz)-origRSP > winProfMaxFPStride {
					return false
				}
				simRSP += sz
			case winUnwOpSetFPReg:
				if frameReg == 0 {
					return false
				}
				fpVal, ok := winProfCtxIntReg(ctx, frameReg)
				if !ok || fpVal < frameOff {
					return false
				}
				fpBase := fpVal - frameOff
				if (fpBase&7) != 0 || fpBase < origRSP || fpBase-origRSP > winProfMaxFPStride {
					return false
				}
				simRSP = fpBase
				saveBase = fpBase
			case winUnwOpSaveNonvol:
				off := uintptr(codes[i+1]) * 8
				if saveBase+off < saveBase || !winProfValidateRange(proc, saveBase+off, 8) {
					return false
				}
			case winUnwOpSaveNVFar:
				off := uintptr(uint32(codes[i+1]) | (uint32(codes[i+2]) << 16))
				if off > winProfMaxFPStride || saveBase+off < saveBase || !winProfValidateRange(proc, saveBase+off, 8) {
					return false
				}
			case winUnwOpEpilog:
			case winUnwOpSaveXMM128:
				off := uintptr(codes[i+1]) * 16
				if saveBase+off < saveBase || !winProfValidateRange(proc, saveBase+off, 16) {
					return false
				}
			case winUnwOpSaveXMMFar:
				off := uintptr(uint32(codes[i+1]) | (uint32(codes[i+2]) << 16))
				if off > winProfMaxFPStride || saveBase+off < saveBase || !winProfValidateRange(proc, saveBase+off, 16) {
					return false
				}
			case winUnwOpPushMachFrm:
				nWords := uintptr(5)
				if info != 0 {
					nWords = 6
				}
				sz := nWords * 8
				if !winProfValidateRange(proc, simRSP, sz) {
					return false
				}
				if simRSP+sz < simRSP || (simRSP+sz)-origRSP > winProfMaxFPStride {
					return false
				}
				simRSP += sz
				machFrame = true
			default:
				return false
			}
			i += step
		}

		if (flags & winUnwFlagChainInfo) == 0 {
			if !machFrame {
				if !winProfValidateRange(proc, simRSP, 8) {
					return false
				}
				if simRSP >= origRSP && !winProfValidateRange(proc, origRSP, (simRSP-origRSP)+8) {
					return false
				}
			} else if simRSP > origRSP && !winProfValidateRange(proc, origRSP, simRSP-origRSP) {
				return false
			}
			return true
		}

		alignedCodes := (count + 1) &^ 1
		chainAddr := uinfo + 4 + uintptr(alignedCodes)*2
		if !winProfReadBytes(proc, chainAddr, unsafe.Pointer(&curFn), unsafe.Sizeof(curFn)) {
			return false
		}
	}
	return false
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
				rtProfRecordSample(&stk[0], n, nil)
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
	_ = winCloseHandle(h)
}

func rtProfStopTimer() {
	rtAtomicStoreSeq32(&winProfStopReq, 1)
	for rtAtomicLoadSeq32(&winProfRunning) != 0 {
		winSleep(1)
	}
}
