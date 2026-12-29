//go:build llgo && !(embedded && gc_nogc) && !(embedded && sched_none)

package runtime

import "unsafe"

//go:nosplit
//go:nowritebarrierrec
func gcRegisterFinalizerHooks() {
	rtSetOptionalHook(&gcHookScanFinRoots, rtFuncVal0Ptr(gcScanFinRootsImpl))
	rtSetOptionalHook(&gcHookProcessFinalizers, rtFuncVal0Ptr(gcProcessFinalizersImpl))
	rtSetOptionalHook(&gcHookScheduleFinalizers, rtFuncVal0Ptr(gcScheduleFinalizersImpl))
}

// gcFinOnGExit resets active finalizer worker state if a user finalizer or
// cleanup terminates the worker goroutine early via runtime.Goexit.
//
//go:nosplit
func gcFinOnGExit(gpRaw unsafe.Pointer) {
	if gpRaw == nil || rtAtomicLoadPtr(&gcFinGPtr) != gpRaw {
		return
	}
	gcFinLock.lock()
	resched := false
	if unsafe.Pointer(gcFinG) == gpRaw {
		gcFinRunning = false
		gcFinG = nil
		rtAtomicStorePtr(&gcFinGPtr, nil)
		gcFinScheduled = false
		gcFinDone++
		resched = gcFinPendLen > 0
	}
	gcFinLock.unlock()
	if resched {
		gcScheduleFinalizers()
	}
}

// gcFinQueuedSnapshot returns the current monotonic finalizer queue counter so
// rtRunGC can distinguish cycles that newly scheduled finalizers/cleanups from
// calls made while an earlier long-running finalizer is already executing.
//
//go:nosplit
func gcFinQueuedSnapshot() uint64 {
	gcFinLock.lock()
	q := gcFinQueued
	gcFinLock.unlock()
	return q
}

// gcWaitFinalizersAfterGC cooperatively gives newly scheduled finalizers and
// cleanups a bounded opportunity to run after an explicit runtime.GC call
// without blocking or spinning when the worker parks, the caller is locked to
// its OS thread, no other P can run the worker, or an earlier long finalizer
// is already running on another M.
//
//go:nosplit
func gcWaitFinalizersAfterGC(prevQueued uint64) {
	gcFinLock.lock()
	target := gcFinQueued
	done := gcFinDone
	finG := gcFinG
	gcFinLock.unlock()
	if done >= target || finG == nil {
		return
	}
	newlyQueued := target > prevQueued
	mp := gTLS.m
	curG := (*g)(gTLS.curG)
	if mp == nil || mp.id < 0 || mp.locks > 0 || mp.poolPinDepth > 0 || mp.completedRetSize != 0 {
		return
	}
	if curG != nil && (curG == finG || curG.isCoro) {
		return
	}
	if mp.preemptStepDepth >= 2 {
		return
	}
	multiP := rtNumProcs() > 1 && rtAtomicLoad32(&rtMultiM) != 0
	if curG != nil && curG.lockedCount > 0 {
		if multiP {
			rtWakeP()
		}
		return
	}
	const maxSteps = 16
	const maxYields = 64
	const maxWaitNs = 500 * 1000 // 500 us cap for another M running newly queued work
	steps := 0
	yields := 0
	wokeP := false
	startNs := osNanotime()
	for {
		gcSTWCheck()
		gcFinLock.lock()
		curDone := gcFinDone
		curFinG := gcFinG
		running := gcFinRunning
		var parked bool
		if curFinG != nil {
			ps := rtAtomicLoad32(&curFinG.parkState)
			parked = ps == gParkParking || ps == gParkWaiting
		}
		gcFinLock.unlock()
		if curDone >= target || curFinG == nil || parked {
			return
		}
		if !running || !multiP {
			if steps >= maxSteps {
				return
			}
			steps++
			if rtAtomicLoad32(&rtMultiM) == 0 && osSupportsThreads() && rtLiveGoroutines() > 1 {
				rtEnableMultiMForce()
			}
			if rtAtomicLoad32(&rtMultiM) != 0 {
				if osNanotime()-startNs >= maxWaitNs {
					return
				}
				if multiP && rtHasIdleP() {
					if !wokeP {
						wokeP = true
						rtWakeP()
					}
					osYield()
					continue
				}
				rtLockedMYield(mp)
				continue
			}
			mp.preemptStepDepth++
			stepped := rtScheduleStep(false)
			mp.preemptStepDepth--
			if stepped {
				continue
			}
			if !multiP || !newlyQueued {
				return
			}
			if !wokeP {
				wokeP = true
				rtWakeP()
			}
		} else if !newlyQueued {
			return
		}
		yields++
		if yields >= maxYields || osNanotime()-startNs >= maxWaitNs {
			return
		}
		osYield()
	}
}

func rtFinAlignUp(v, align uintptr) uintptr {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

// rtFinCountLLVMScalarLeaves counts flattened integer/pointer and float scalar
// return leaves matching LLGo's Stage-6 LLVM CCGo aggregate lowering so
// SetFinalizer detects implicit LLVM hidden-sret returns (for example [4]int64
// on amd64, where LLVM RetCC_X86_64_C spills returns above 3 integer registers
// into an implicit hidden sret parameter even when total size <= 64 bytes).
func rtFinCountLLVMScalarLeaves(t *rtABIType) (ints, floats int) {
	if t == nil || t.size == 0 {
		return 0, 0
	}
	switch t.kind & abiKindMask {
	case abiKindFloat32, abiKindFloat64:
		return 0, 1
	case abiKindComplex64, abiKindComplex128:
		return 0, 2
	case abiKindString, abiKindInterface:
		return 2, 0
	case abiKindSlice:
		return 3, 0
	case abiKindArray:
		at := (*rtABIArrayType)(unsafe.Pointer(t))
		if at.len == 0 || at.elem == nil {
			return 0, 0
		}
		ei, ef := rtFinCountLLVMScalarLeaves(at.elem)
		return int(at.len) * ei, int(at.len) * ef
	case abiKindStruct:
		st := (*rtABIStructType)(unsafe.Pointer(t))
		align := uintptr(t.align)
		if align < 1 {
			align = 1
		}
		naturalOK := true
		var natOff, maxFA uintptr = 0, 1
		for i := 0; i < len(st.fields); i++ {
			f := st.fields[i]
			var fs, fa uintptr = 0, 1
			if f.typ != nil {
				fs = f.typ.size
				if uintptr(f.typ.align) > 1 {
					fa = uintptr(f.typ.align)
				}
			}
			if fa > maxFA {
				maxFA = fa
			}
			aligned := rtFinAlignUp(natOff, fa)
			if aligned != f.offset {
				naturalOK = false
			}
			natOff = aligned + fs
		}
		packed := !(naturalOK && align >= maxFA && t.size%align == 0 && rtFinAlignUp(natOff, align) <= t.size)
		var curOff uintptr
		for i := 0; i < len(st.fields); i++ {
			f := st.fields[i]
			if packed && f.offset > curOff {
				ints += int(f.offset - curOff)
				curOff = f.offset
			}
			fi, ff := rtFinCountLLVMScalarLeaves(f.typ)
			ints += fi
			floats += ff
			if f.typ != nil {
				curOff = f.offset + f.typ.size
			}
		}
		if packed {
			if t.size > curOff {
				ints += int(t.size - curOff)
			}
		} else if rtFinAlignUp(natOff, align) < t.size {
			ints += int(t.size - natOff)
		}
		return ints, floats
	default:
		if unsafe.Sizeof(uintptr(0)) == 4 && t.size == 8 {
			return 2, 0
		}
		return 1, 0
	}
}

func rtFinUsesHiddenSRet(nInt, nFloat int) bool {
	switch GOARCH {
	case "amd64":
		return nInt > 3 || nFloat > 4
	case "arm64":
		return nInt > 8 || nFloat > 8
	case "wasm":
		return nInt+nFloat > 1
	case "386":
		return nInt > 2 || nFloat > 2
	case "arm":
		return nInt > 4 || nFloat > 4
	case "riscv64", "riscv32":
		return nInt > 2 || nFloat > 2
	default:
		return nInt > 2 || nFloat > 2
	}
}

func rtFinNativeCABIUsesSRet(nOut int, totalBytes uintptr, nInt, nFloat int) bool {
	switch GOARCH {
	case "amd64":
		if GOOS == "windows" {
			return nOut >= 2 || (totalBytes != 1 && totalBytes != 2 && totalBytes != 4 && totalBytes != 8)
		}
		return totalBytes > 16
	case "arm64":
		return totalBytes > 16 && (nInt > 0 || nFloat > 4)
	default:
		return totalBytes > 8
	}
}
