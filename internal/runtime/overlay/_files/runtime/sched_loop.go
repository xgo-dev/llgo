//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// rtStepGRunInitial runs gp's entry function inside a DWARF EH catch boundary
// so runtime.Goexit() unwinds all defers in gp and terminates only gp cleanly.
// Marked //go:nosplit so Stage 5 does not coroutine-split the trampoline and
// Stage 6 does not push an extra GC shadow frame onto gp.gcFrame.
//
//go:noinline
//go:nosplit
func rtStepGRunInitial(gp *g) {
	defer ehCatchGoexit()
	if gp.isFuncVal {
		rtCallFuncVal0(gp.fn)
	} else if gp.hasArg {
		rtCallRawFn1(gp.fn, gp.arg)
	} else {
		rtCallRawFn0(gp.fn)
	}
}

// rtStepGResume drives gp's coroutine $resume loop inside ONE DWARF EH catch
// boundary per step, popping completed non-root activeFrames inline without
// re-entering defer setup/teardown on each unwind level.
// Uses mp.scratchResumeStatus instead of a named return value so the defer
// does not cause SSA to heap-allocate an unrooted return cell inside //go:nosplit.
//
//go:noinline
//go:nosplit
func rtStepGResume(mp *mState, t *tlsState, gp *g) {
	mp.scratchResumeStatus = coroDone
	defer ehCatchStepResume()
	root := gp.rootFrame
	af := gp.activeFrame
	if af == nil {
		af = root
		gp.activeFrame = af
	}
	for {
		isRoot := af == root
		hdr := (*coroFrameHeader)(af)
		var retOut unsafe.Pointer
		var retSize uintptr
		cursorOK := false
		if !isRoot {
			retSize = cframeRetSizeFromFlags(hdr.flags)
			if (hdr.flags&cframeFlagCursorOK) != 0 && retSize <= cframeRetBufBytes {
				cursorOK = true
				if retSize > 0 {
					retOut = unsafe.Pointer(&mp.coroRetBuf[0])
				}
			}
		}
		mp.scratchResumeIsRoot = isRoot
		if !isRoot && retOut == nil {
			mp.scratchDirectNoRetFrame = af
		} else {
			mp.scratchDirectNoRetFrame = nil
		}
		status := rtCallResume(hdr.resume, unsafe.Pointer(t), af, retOut)
		mp.scratchDirectNoRetFrame = nil
		mp.scratchResumeStatus = status
		if status != coroDone || isRoot || gp.goexitForceKill || t.suspFrame != nil {
			return
		}
		if cursorOK {
			mp.completedRetSize = retSize
			hdr.resume = rtCompletedChildResumePC
		} else if hdr.resume != rtForwardWrapResumePC {
			hdr.resume = rtCompletedChildResumePC
		}
		var nextAF unsafe.Pointer
		if cframeHasHeader() {
			p := cframeGetParent(af)
			if p == nil {
				nextAF = root
			} else if p == root || ((*coroFrameHeader)(p).flags&cframeFlagCursorOK) != 0 {
				nextAF = p
			} else {
				nextAF = rtPopResumableAncestor(gp, p)
			}
		} else {
			nextAF = root
		}
		gp.activeFrame = nextAF
		af = nextAF
	}
}

// rtCommitParkedG finalizes a suspended goroutine's transition after rtStepG
// anchors gp.rootFrame and saves gp.gcFrame. If another M already called
// goready(gp) while gp was unwinding (gParkWoken), gp is re-enqueued right away.
//
//go:nosplit
func rtCommitParkedG(mp *mState, gp *g) {
	if !gp.parked {
		gp.status = gRunnable
		if gp.needWorkerM && mp != nil && mp.isMain {
			globRunqPush(gp)
			if rtMultiM != 0 {
				rtWakeP()
			}
			return
		}
		if mp != nil {
			if pp := (*pState)(mp.p); pp != nil {
				pRunqPut(pp, gp, false)
			} else {
				globRunqPush(gp)
			}
		} else {
			runqPut(gp, false)
		}
		if rtMultiM != 0 {
			rtWakeP()
		}
		return
	}
	if rtMultiM == 0 {
		gp.status, gp.parkState = gWaiting, gParkWaiting
		return
	}
	gp.status = gWaiting
	if rtAtomicCas32(&gp.parkState, gParkParking, gParkWaiting) {
		return
	}
	rtAtomicStore32(&gp.parkState, gParkNone)
	gp.parked, gp.waitReason, gp.status = false, waitReasonZero, gRunnable
	var pp *pState
	if mp != nil {
		pp = (*pState)(mp.p)
	}
	if pp == nil {
		globRunqPush(gp)
		rtWakeP()
		return
	}
	if pRunqPut(pp, gp, true) && rtAtomicLoadRelaxed32(&pp.directHandoffs) >= 1 &&
		rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 &&
		(rtAtomicLoadSeq32(&rtWatchdogArmed) != 0 || rtAtomicLoadSeq32(&rtSpinningMs) > 0) {
		return
	}
	rtWakeP()
}

// rtStepG runs or resumes a single runnable goroutine for one cooperative step,
// enforcing zero-gap GC root handoff and Holder-Unlinks-Before-Free.
//
//go:nosplit
func rtStepG(gp *g) {
	if gp == nil {
		return
	}
	gcSTWCheck()

	t := rtCurTLS()
	mp := t.m
	prevG, prevGC, prevClosureCtx, prevActive := t.curG, t.gcFrame, t.closureCtx, mp.activeLoop
	var prevEHPanic, prevEHSlot unsafe.Pointer
	var prevSavedGC *shadowFrame
	if prevG != nil {
		prevEHPanic, prevEHSlot = ehSaveAndClear()
		// Anchor the suspended caller's live shadow stack on prevG.gcFrame so
		// any GC cycle triggered while gp runs still scans prevG's full stack.
		prevSavedGC = (*g)(prevG).gcFrame
		(*g)(prevG).gcFrame = prevGC
	} else {
		_, _ = ehSaveAndClear()
	}
	t.curG, t.gcFrame, t.closureCtx, t.suspFrame = unsafe.Pointer(gp), gp.gcFrame, nil, nil
	mp.activeLoop = true

	gp.m, gp.status, gp.parked, gp.parkState = mp, gRunning, false, gParkNone
	preemptTracked := false
	rtAtomicStoreRelaxed32(&mp.preemptRunSeq, mp.preemptRunSeq+1)
	if mp.preemptInStepG == 0 {
		rtAtomicStoreRelaxed32(&mp.preemptInStepG, 1)
		preemptTracked = true
		if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 || rtAtomicLoadRelaxed32(&rtPreemptFlag) != 0 {
			rtPreemptOnStepStartWakeOrClear(mp)
		}
	} else if rtAtomicLoadRelaxed32(&rtPreemptFlag) != 0 {
		rtPreemptOnStepEndClear(mp)
	}

	if !gp.started {
		gp.started = true
		rtStepGRunInitial(gp)
		susp := t.suspFrame
		if gp.goexitForceKill {
			t.suspFrame = nil
			rtFreeCoroChain(susp)
			gp.gcFrame = nil
			rtFinishG(gp)
		} else if susp != nil {
			// Proposal 03 section 2.2: anchor on g.rootFrame FIRST, clear tls.suspFrame SECOND.
			gp.rootFrame = susp
			if cframeHasHeader() {
				cframeSetParent(susp, nil)
			}
			rtAdvanceCursor(gp, susp)
			t.suspFrame = nil
			gp.gcFrame = t.gcFrame
			rtCommitParkedG(mp, gp)
		} else {
			gp.gcFrame = nil
			rtFinishG(gp)
		}
	} else if gp.rootFrame != nil {
		prevStatus, prevIsRoot := mp.scratchResumeStatus, mp.scratchResumeIsRoot
		prevDirectNoRet, prevPendingEx := mp.scratchDirectNoRetFrame, mp.pendingUnwindEx
		mp.pendingUnwindEx = nil

		for {
			rtStepGResume(mp, t, gp)
			af := gp.activeFrame
			isRoot := af == gp.rootFrame
			status := mp.scratchResumeStatus
			susp := t.suspFrame
			t.suspFrame = nil

			if gp.goexitForceKill {
				// Proposal 03 section 3.1: unlink root/active FIRST, free SECOND.
				root := gp.rootFrame
				gp.rootFrame = nil
				gp.activeFrame = nil
				rtClearRetBuf(mp)
				rtFreeCoroChain(root)
				rtFreeCoroChain(susp)
				gp.gcFrame = nil
				rtFinishG(gp)
				break
			}

			if status == coroUnwind {
				ex := mp.pendingUnwindEx
				mp.pendingUnwindEx = nil
				rtClearRetBuf(mp)
				hdr := (*coroFrameHeader)(af)
				if ch := hdr.child; ch != nil {
					hdr.child = nil
					rtFreeCoroChain(ch)
				}
				// Skip defer-free non-root ancestors directly without re-entering libunwind.
				child := af
				parent := cframeGetParent(child)
				for parent != nil && parent != gp.rootFrame && ((*coroFrameHeader)(parent).flags&cframeFlagHasDefer) == 0 {
					(*coroFrameHeader)(parent).child = nil
					gp.activeFrame = parent
					coroFreeFrame(child)
					child = parent
					parent = cframeGetParent(child)
				}
				if parent == nil || (parent == gp.rootFrame && ((*coroFrameHeader)(parent).flags&cframeFlagHasDefer) == 0) {
					root := gp.rootFrame
					gp.rootFrame = nil
					gp.activeFrame = nil
					rtFreeCoroChain(root)
					ehFinishOrCrashUnwind(ex)
					gp.gcFrame = nil
					rtFinishG(gp)
					break
				}
				// parent has active defers: rethrow ex directly inside parent$resume.
				(*coroFrameHeader)(child).resume = rtRethrowChildResumePC
				mp.pendingUnwindEx = ex
				gp.activeFrame = parent
				continue
			}

			if status == coroDone && susp != nil {
				rtClearRetBuf(mp)
				if isRoot {
					oldRoot := gp.rootFrame
					gp.rootFrame = susp
					if cframeHasHeader() {
						cframeSetParent(susp, nil)
					}
					rtAdvanceCursor(gp, susp)
					rtFreeCoroChain(oldRoot)
				} else {
					parent := cframeGetParent(af)
					if parent != nil {
						(*coroFrameHeader)(parent).child = susp
						cframeSetParent(susp, parent)
						gp.activeFrame = parent
						coroFreeFrame(af)
						rtAdvanceCursor(gp, susp)
					} else {
						oldRoot := gp.rootFrame
						gp.rootFrame = susp
						if cframeHasHeader() {
							cframeSetParent(susp, nil)
						}
						rtAdvanceCursor(gp, susp)
						rtFreeCoroChain(oldRoot)
					}
				}
				gp.gcFrame = t.gcFrame
				rtCommitParkedG(mp, gp)
				break
			}

			if status == coroDone {
				// Root frame completed cleanly: unlink FIRST, free SECOND.
				root := gp.rootFrame
				gp.rootFrame = nil
				gp.activeFrame = nil
				rtClearRetBuf(mp)
				rtFreeCoroChain(root)
				gp.gcFrame = nil
				rtFinishG(gp)
				break
			}

			// Hot path: af re-suspended cleanly in O(1).
			rtAdvanceCursor(gp, af)
			gp.gcFrame = t.gcFrame
			rtCommitParkedG(mp, gp)
			break
		}

		mp.scratchResumeStatus = prevStatus
		mp.scratchResumeIsRoot = prevIsRoot
		mp.scratchDirectNoRetFrame = prevDirectNoRet
		mp.pendingUnwindEx = prevPendingEx
	} else {
		gp.gcFrame = nil
		rtFinishG(gp)
	}

	if preemptTracked {
		rtAtomicStoreRelaxed32(&mp.preemptInStepG, 0)
	}
	if rtAtomicLoadRelaxed32(&rtPreemptFlag) != 0 {
		rtPreemptOnStepEndClear(mp)
	}
	mp.activeLoop = prevActive
	if prevG != nil {
		(*g)(prevG).gcFrame = prevSavedGC
		t.curG, t.gcFrame, t.closureCtx = prevG, prevGC, prevClosureCtx
		ehRestore(prevEHPanic, prevEHSlot)
	} else {
		t.curG, t.gcFrame, t.closureCtx = nil, nil, nil
	}

	gcSTWCheck()
}

//go:nosplit
func rtFindRunnableFast(mp *mState) *g {
	pp := (*pState)(mp.p)
	if pp != nil {
		if rtMultiM != 0 {
			pp.schedTick++
			if (pp.schedTick % 61) == 0 {
				if gp := globRunqPop(pp, 1); gp != nil {
					return gp
				}
			}
		}
		if gp := pRunqGet(pp); gp != nil {
			return gp
		}
	}
	return globRunqPop(pp, rtLocalQSize/2)
}

//go:nosplit
func rtFindRunnableLocal(mp *mState) *g {
	if gp := rtFindRunnableFast(mp); gp != nil {
		return gp
	}
	if rtMultiM != 0 {
		return rtStealWork(mp, false)
	}
	return nil
}

//go:nosplit
func rtScheduleStep(allowBlock bool) bool {
	return rtScheduleStepWait(allowBlock, nil, false)
}

// rtStepOrDeferMain runs gp on mp, or defers gp to a worker M when gp is a
// child goroutine migrating off gMainM for LockOSThread.
//
//go:nosplit
func rtStepOrDeferMain(mp *mState, gp *g) bool {
	if mp != nil && mp.isMain && gp.needWorkerM {
		globRunqPush(gp)
		rtReleasePIdle(mp)
		rtWakeP()
		return false
	}
	rtStepG(gp)
	return true
}

//go:nosplit
func rtScheduleStepWait(allowBlock bool, done *uint32, mainLoop bool) bool {
	gcSTWCheck()
	mp := rtCurrentM()
	if rtMultiM != 0 {
		// When mainG waits on gMainM's OS stack (not the top-level mainLoop),
		// skip child steps so a blocking C call cannot pin mainG underneath.
		skipMainStep := mp.isMain && done != nil && !mainLoop
		if !skipMainStep {
			pp := (*pState)(mp.p)
			if pp != nil && pp.id >= rtNumProcs() {
				rtReleasePIdle(mp)
				pp = nil
			}
			if pp != nil && (done == nil || rtAtomicLoad32(done) == 0) && rtTryYieldPForWaiter(mp) {
				pp = nil
			}
			if pp == nil {
				if got := rtAcquireIdleP((*pState)(mp.oldP)); got != nil {
					rtAttachP(mp, got)
					pp = got
				}
			}
			if done != nil && rtAtomicLoad32(done) != 0 {
				rtEnsurePForGo(mp)
				return true
			}
			if pp != nil {
				if gp := rtFindRunnableFast(mp); gp != nil {
					mp.schedPollTicks++
					if (mp.schedPollTicks & 63) == 0 {
						if rtTimerCount() > 0 {
							rtTimersPoll(osNanotime())
						}
						if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
							netpollPoll(0)
						}
					}
					if rtStepOrDeferMain(mp, gp) {
						return true
					}
					pp = nil
				}
				if pp != nil && rtTimerCount() > 0 {
					rtTimersPoll(osNanotime())
				}
				if pp != nil && rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
					netpollPoll(0)
				}
				if done != nil && rtAtomicLoad32(done) != 0 {
					rtEnsurePForGo(mp)
					return true
				}
				if pp != nil {
					if gp := rtFindRunnableLocal(mp); gp != nil {
						if rtStepOrDeferMain(mp, gp) {
							return true
						}
						pp = nil
					}
				}
				if !allowBlock {
					rtEnsurePForGo(mp)
					return false
				}
				if pp != nil && done != nil {
					var seenP int32 = -1
					var seenG unsafe.Pointer
					var seenGen uint32
					for spin := 0; spin < 32; spin++ {
						if rtAtomicLoadRelaxed32(done) != 0 {
							return true
						}
						if rtAtomicLoadRelaxed32(&rtPYieldTickets) > 0 || pp.id >= rtNumProcs() {
							break
						}
						if rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 {
							gcSTWCheck()
						}
						if gp := pRunqGet(pp); gp != nil {
							if rtStepOrDeferMain(mp, gp) {
								return true
							}
							pp = nil
							break
						}
						if spin == 15 || spin == 31 {
							if gp := rtStealWorkHysteresis(mp, spin == 31, &seenP, &seenG, &seenGen); gp != nil {
								if rtStepOrDeferMain(mp, gp) {
									return true
								}
								pp = nil
								break
							}
						}
						if rtTotalParkedWorkers() >= rtAtomicLoadRelaxed32(&rtActiveWorkers) &&
							rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 {
							break
						}
						rtProcPause()
					}
					if rtAtomicLoad32(done) != 0 {
						rtEnsurePForGo(mp)
						return true
					}
				}
			} else if !allowBlock {
				rtEnsurePForGo(mp)
				return false
			}
		}

		// Release P before netpoll or parking on gMainM.parkFutex so workers
		// can freely execute runnable goroutines on all GOMAXPROCS Ps.
		if pp := (*pState)(rtAtomicXchgPtr(&mp.p, nil)); pp != nil {
			rtReleasePCommon(mp, pp, skipMainStep, skipMainStep)
		}
		rtAtomicFence()
		if done != nil && rtAtomicLoad32(done) != 0 {
			rtEnsurePForGo(mp)
			return true
		}

		hasPollers := rtPollWaiterCount() > 0
		if hasPollers && rtAtomicCas32(&rtNetpollOwner, 0, 2) {
			rtAtomicFence()
			delayNs := rtDelayUntil(rtNextTimerDeadlineNs())
			if (done == nil || rtAtomicLoad32(done) == 0) &&
				rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() {
				netpollPoll(delayNs)
			}
			rtAtomicStore32(&rtNetpollOwner, 0)
			gcSTWCheck()
			if rtTimerCount() > 0 {
				if mp.p == nil {
					if gotP := rtAcquireIdleP((*pState)(mp.oldP)); gotP != nil {
						rtAttachP(mp, gotP)
					}
				}
				if mp.p != nil {
					rtTimersPoll(osNanotime())
				}
			}
			if done != nil && rtAtomicLoad32(done) != 0 {
				rtEnsurePForGo(mp)
			}
			return true
		}

		if !skipMainStep && rtHasIdleP() && rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0 &&
			(rtAtomicLoad32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork() ||
				(rtAtomicLoad32(&rtSpinningMs) == 0 && rtAnyStealableWork())) {
			if gotP := rtAcquireIdleP((*pState)(mp.oldP)); gotP != nil {
				rtAttachP(mp, gotP)
				return true
			}
		}
		if skipMainStep && rtHasIdleP() &&
			(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty()) {
			rtWakeP()
		}

		nextDeadline := rtNextTimerDeadlineNs()
		workersBusy := rtTotalParkedWorkers() < rtAtomicLoad32(&rtActiveWorkers) ||
			rtAtomicLoad32(&rtSpawningMs) != 0 ||
			rtAtomicLoad32(&rtDetachedMs) != 0 ||
			rtAtomicLoad32(&rtPWaiters) != 0 ||
			rtAtomicLoad32(&rtNeedWorkerMs) != 0 ||
			rtAtomicLoad32(&rtNetpollOwner) != 0
		if !workersBusy && nextDeadline == 0 && !hasPollers {
			rtAtomicFence()
			if done != nil && rtAtomicLoad32(done) != 0 {
				rtEnsurePForGo(mp)
				return true
			}
			if rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() &&
				rtTotalParkedWorkers() >= rtAtomicLoad32(&rtActiveWorkers) &&
				rtAtomicLoad32(&rtSpawningMs) == 0 &&
				rtAtomicLoad32(&rtDetachedMs) == 0 &&
				rtAtomicLoad32(&rtPWaiters) == 0 &&
				rtAtomicLoad32(&rtNeedWorkerMs) == 0 &&
				rtAtomicLoad32(&rtNetpollOwner) == 0 &&
				rtTimerCount() == 0 && rtPollWaiterCount() == 0 {
				return false
			}
		}

		seq := rtAtomicLoad32(&gMainM.parkFutex)
		rtAtomicStoreSeq32(&rtMainParked, 1)
		mp.activePanic = ehActivePanicPtr()
		savedInStep := rtPreemptPauseDispatch(mp)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
		rtAtomicFence()
		nextDeadline = rtNextTimerDeadlineNs()
		waitNs := rtDelayUntil(nextDeadline)
		needWork := rtAtomicLoadRelaxed32(&rtNeedWorkerMs) != 0
		if (skipMainStep || needWork) &&
			(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty()) {
			rtWakeP()
		}
		stillActive := rtTotalParkedWorkers() < rtAtomicLoad32(&rtActiveWorkers) ||
			rtAtomicLoad32(&rtSpawningMs) != 0 ||
			rtAtomicLoad32(&rtDetachedMs) != 0 ||
			rtAtomicLoad32(&rtPWaiters) != 0 ||
			needWork ||
			rtAtomicLoad32(&rtNetpollOwner) != 0 ||
			nextDeadline > 0 || rtPollWaiterCount() > 0
		watchdog := false
		canSleep := waitNs != 0 && stillActive && (done == nil || rtAtomicLoad32(done) == 0) &&
			(skipMainStep || needWork || (rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty())) &&
			rtAtomicLoadSeq32(&gcSTWRequested) == 0
		if canSleep && !skipMainStep && rtHasIdleP() && rtAnyPDirectHandoff() {
			if rtAtomicCas32(&rtWatchdogArmed, 0, 1) {
				watchdog = true
				if waitNs < 0 || waitNs > rtWatchdogTimeoutNs {
					waitNs = rtWatchdogTimeoutNs
				}
			} else if rtAtomicLoadSeq32(&rtWatchdogArmed) == 0 {
				canSleep = false
			}
		}
		if canSleep {
			osFutexWait(&gMainM.parkFutex, seq, waitNs)
		}
		rtAtomicStoreSeq32(&rtMainParked, 0)
		if watchdog {
			rtAtomicStoreSeq32(&rtWatchdogArmed, 0)
			rtAtomicFence()
		}
		rtExitIdleM(mp)
		rtPreemptResumeDispatch(mp, savedInStep)
		mp.activePanic = nil
		if rtTimerCount() > 0 {
			if gotP := rtAcquireIdleP((*pState)(mp.oldP)); gotP != nil {
				rtAttachP(mp, gotP)
				rtTimersPoll(osNanotime())
			} else if waitNs == 0 {
				osYield()
			}
		}
		if done != nil && rtAtomicLoad32(done) != 0 {
			rtEnsurePForGo(mp)
		}
		return true
	}

	if done != nil && rtAtomicLoad32(done) != 0 {
		return true
	}
	if gp := rtFindRunnableFast(mp); gp != nil {
		mp.schedPollTicks++
		if (mp.schedPollTicks & 63) == 0 {
			if rtTimerCount() > 0 {
				rtTimersPoll(osNanotime())
			}
			if rtPollWaiterCount() > 0 {
				netpollPoll(0)
			}
		}
		rtStepG(gp)
		return true
	}
	if rtTimerCount() > 0 {
		rtTimersPoll(osNanotime())
	}
	if rtPollWaiterCount() > 0 {
		netpollPoll(0)
	}
	if done != nil && rtAtomicLoad32(done) != 0 {
		return true
	}
	if gp := rtFindRunnableLocal(mp); gp != nil {
		rtStepG(gp)
		return true
	}
	if !allowBlock {
		return false
	}

	nextDeadline := rtNextTimerDeadlineNs()
	hasPollers := rtPollWaiterCount() > 0
	if nextDeadline == 0 && !hasPollers {
		return false
	}
	delayNs := rtDelayUntil(nextDeadline)
	if hasPollers {
		netpollPoll(delayNs)
	} else if delayNs > 0 {
		osSleepNs(delayNs)
	}
	rtTimersPoll(osNanotime())
	return !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0
}

//go:nosplit
func rtDelayUntil(deadline int64) int64 {
	if deadline <= 0 {
		return -1
	}
	now := osNanotime()
	if deadline <= now {
		return 0
	}
	return deadline - now
}

// rtMainWaitFlag drives the scheduler on M0 while waiting for *done != 0,
// anchoring done (an interior pointer into the heap-allocated waiter) on
// mp.mainWaitRoot so STW GC never sweeps the waiter after a concurrent wakeup
// unlinks it from its sync/chan/timer queue before M0 observes *done != 0.
// When the current goroutine is pinned via LockOSThread, parks synchronously
// on mp while releasing P so no other goroutine runs on mp.
//
//go:nosplit
func rtMainWaitFlag(done *uint32) {
	mp := rtCurrentM()
	gp := rtCurrentG()
	if gp != nil && gp.lockedCount > 0 && rtMultiM != 0 {
		rtLockedMParkWaitFlag(mp, gp, done)
		return
	}
	prev := mp.mainWaitRoot
	mp.mainWaitRoot = unsafe.Pointer(done)
	countedMainWait := false
	for rtAtomicLoad32(done) == 0 {
		if !countedMainWait && rtMultiM != 0 && mp.isMain {
			countedMainWait = true
			rtAtomicXadd32(&rtMainWaiting, 1)
		}
		if !rtScheduleStepWait(true, done, false) && rtAtomicLoad32(done) == 0 {
			if countedMainWait {
				rtAtomicXadd32(&rtMainWaiting, -1)
			}
			mp.mainWaitRoot = prev
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}
	if countedMainWait {
		rtAtomicXadd32(&rtMainWaiting, -1)
	}
	mp.mainWaitRoot = prev
	rtEnsurePForGo(mp)
}
