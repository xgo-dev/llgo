package overlay_test

import "testing"

func pwaitParityMutants(
	cloneMap func(map[string]string) map[string]string,
	replaceOnce func(*testing.T, map[string]string, string, string, string),
) []schedParityMutant {
	return []schedParityMutant{
		{
			name: "Mutant_LockedMYieldEarlyDecrement",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\trtReacquirePFromSyscall(mp)\n\tif counted {\n\t\trtAtomicXadd32(&rtLockedMs, -1)\n\t}",
					"\tif counted {\n\t\trtAtomicXadd32(&rtLockedMs, -1)\n\t}\n\trtReacquirePFromSyscall(mp)")
				return model, f
			},
			wantMatch: "rtLockedMYield must use rtReleasePFairYield",
		},
		{
			name: "Mutant_LockedMYieldOmitsPreemptClear",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go", "\trtPreemptClearM(mp)\n", "")
				return model, f
			},
			wantMatch: "clear preemption via rtPreemptClearM",
		},
		{
			name: "Mutant_LockedMYieldOmitsEndWorkerHandoff",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\trtPWaitEndWorkerHandoff(mp)\n\t\tif rtHasIdleP() && rtAtomicLoadSeq32(&rtPWaiters) > 0 {",
					"\t\trtAtomicXadd32(&rtPWorkHandWaiters, -1)\n\t\tif rtHasIdleP() && rtAtomicLoadSeq32(&rtPWaiters) > 0 {")
				return model, f
			},
			wantMatch: "end worker handoff via atomic rtPWaitEndWorkerHandoff",
		},
		{
			name: "Mutant_WorkerHandoffWaitExitsOnNoIdleP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"for rtAtomicLoadSeq32(&mp.workHandAck) == 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {",
					"for rtHasIdleP() && rtAtomicLoadSeq32(&mp.workHandAck) == 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {")
				return model, f
			},
			wantMatch: "rtWaitWorkerHandoffCommit must wait strictly on per-M mp.workHandAck",
		},
		{
			name: "Mutant_WorkerHandoffWaitUsesWaitersSeq",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"for rtAtomicLoadSeq32(&mp.workHandAck) == 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {\n\t\trem := deadline - osNanotime()\n\t\tif rem <= 0 {\n\t\t\treturn\n\t\t}\n\t\tosFutexWait(&mp.workHandAck, 0, rem)",
					"for rtAtomicLoadSeq32(&mp.workHandAck) == 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {\n\t\trem := deadline - osNanotime()\n\t\tif rem <= 0 {\n\t\t\treturn\n\t\t}\n\t\tosFutexWait(&rtPWaitersSeq, 0, rem)")
				return model, f
			},
			wantMatch: "rtWaitWorkerHandoffCommit must wait strictly on per-M mp.workHandAck",
		},
		{
			name: "Mutant_WaitIdlePLoopSetsWorkHandAck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtAtomicXadd32(&rtPWaitersSeq, 1)",
					"\trtAtomicStoreSeq32(&mp.workHandAck, 1)\n\trtAtomicXadd32(&rtPWaitersSeq, 1)")
				return model, f
			},
			wantMatch: "writes non-zero workHandAck (only rtAcquireIdlePForWorker post-commit may set workHandAck=1)",
		},
		{
			name: "Mutant_WaitIdlePLoopCasWorkHandAckNonZero",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtAtomicXadd32(&rtPWaitersSeq, 1)",
					"\trtAtomicCas32(&mp.workHandAck, 0, 1)\n\trtAtomicXadd32(&rtPWaitersSeq, 1)")
				return model, f
			},
			wantMatch: "writes non-zero workHandAck (only rtAcquireIdlePForWorker post-commit may set workHandAck=1)",
		},
		{
			name: "Mutant_EndWorkerHandoffReopensBeforeRefresh",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif removed && rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {\n\t\tpostIdle := rtIdlePMaskSnapshot()\n\t\trtPWaitGrantIdleMask = postIdle\n\t\tif postIdle != 0 {\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantSince = 0\n\t\t}\n\t}\n\tif removed {\n\t\trtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)\n\t}",
					"\tif removed {\n\t\trtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)\n\t}\n\tif removed && rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {\n\t\tpostIdle := rtIdlePMaskSnapshot()\n\t\trtPWaitGrantIdleMask = postIdle\n\t\trtPWaitGrantSince = osNanotime()\n\t}")
				return model, f
			},
			wantMatch: "rtPWaitEndWorkerHandoff must assign rtPWaitGrantIdleMask and rtPWaitGrantSince under positive rtPWaitGrantM != 0 strictly before decrementing rtPWorkHandWaiters",
		},
		{
			name: "Mutant_EndWorkerHandoffInvertedGrantGuard",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif removed && rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {",
					"\tif removed && rtPWorkHandCount == 0 && rtPWaitGrantM == 0 {")
				return model, f
			},
			wantMatch: "rtPWaitEndWorkerHandoff must assign rtPWaitGrantIdleMask and rtPWaitGrantSince under positive rtPWaitGrantM != 0",
		},
		{
			name: "Mutant_ReleasePFairYieldOmitsAlternation",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\tturn := rtAtomicXadd32(&rtPReleaseTurn, 1)\n\t\tchooseWorker = (turn & 1) == 1",
					"\t\tchooseWorker = false")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must bracket worker turns",
		},
		{
			name: "Mutant_ReleasePFairYieldOmitsBeginWorkerHandoff",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go", "if chooseWorker && rtPWaitBeginWorkerHandoff(mp) {", "if chooseWorker {")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must bracket worker turns",
		},
		{
			name: "Mutant_ReleasePFairYieldOmitsNotHasIdleP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\tif rtWakePForHandoff(mp) || !rtHasIdleP() || rtAtomicLoadSeq32(&mp.workHandAck) != 0 {",
					"\t\tif rtWakePForHandoff(mp) || rtAtomicLoadSeq32(&mp.workHandAck) != 0 {")
				return model, f
			},
			wantMatch: "preserve handoff via rtWakePForHandoff / !rtHasIdleP() / workHandAck",
		},
		{
			name: "Mutant_ReleasePFairYieldIgnoresNetpollOwnerWake",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif rtHasEligibleNetpollOwner(mp) {\n\t\trtNetpollBreak()\n\t\treturn true\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtWakePForHandoff must directly return true",
		},
		{
			name: "Mutant_EligibleNetpollOwnerTreatsIneligibleMainAsEligible",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\treturn owner == 2 && mp != &gMainM && rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0",
					"\treturn owner == 2")
				return model, f
			},
			wantMatch: "rtHasEligibleNetpollOwner must accept worker owner 1",
		},
		{
			name: "Mutant_ReleasePFairYieldIgnoresTimerNetpoll",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif !hasWorkerWork && rtPollWaiterCount() > 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {\n\t\thasWorkerWork = true\n\t}\n\tif !hasWorkerWork && rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {\n\t\tif next := rtNextTimerDeadlinePeekNs(); next > 0 && next <= osNanotime() {\n\t\t\thasWorkerWork = true\n\t\t} else if rtAtomicLoadSeq32(&rtTimedParkers) == 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {\n\t\t\thasWorkerWork = true\n\t\t}\n\t}",
					"")
				return model, f
			},
			wantMatch: "alternate rtPReleaseTurn between worker work (runq/netpoll/timers)",
		},
		{
			name: "Mutant_ReleasePOmitsFIFOWakeOnePWaiter",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go", "\t\t\trtWakeOnePWaiter()", "\t\t\tosFutexWake(&rtPIdleSeq, 1)")
				return model, f
			},
			wantMatch: "rtReleasePCommonMode must wake FIFO P-waiters via rtWakeOnePWaiter",
		},
		{
			name: "Mutant_ReleasePOmitsIndivisibleGrantRefreshHelper",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"\trtReleaseRunningBitWithGrantRefresh(bit, pid, np)",
					"\trtAtomicAnd64(&rtRunningPMask, ^bit)")
				return model, f
			},
			wantMatch: "rtReleasePCommonMode must clear rtRunningPMask indivisibly with grant refresh via rtReleaseRunningBitWithGrantRefresh",
		},
		{
			name: "Mutant_ReleaseRunningBitClearsBeforeLock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif pid < np && (rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 {\n\t\trtPWaitLock.lock()\n\t\tcurNP := rtNumProcs()\n\t\tvalid := rtValidPMask(curNP)\n\t\toldRunning := rtAtomicAnd64Old(&rtRunningPMask, ^bit)",
					"\tif pid < np && (rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 {\n\t\tcurNP := rtNumProcs()\n\t\tvalid := rtValidPMask(curNP)\n\t\toldRunning := rtAtomicAnd64Old(&rtRunningPMask, ^bit)\n\t\trtPWaitLock.lock()")
				return model, f
			},
			wantMatch: "rtReleaseRunningBitWithGrantRefresh must acquire rtPWaitLock strictly before clearing rtRunningPMask",
		},
		{
			name: "Mutant_ReleaseRunningBitReadOnlyGrantSince",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\t\t} else if postIdle != 0 {\n\t\t\t\trtPWaitGrantIdleMask = postIdle\n\t\t\t\trtPWaitGrantSince = osNanotime()\n\t\t\t} else {\n\t\t\t\trtPWaitGrantIdleMask = 0\n\t\t\t\trtPWaitGrantSince = 0\n\t\t\t}",
					"\t\t\t} else {\n\t\t\t\t_ = rtPWaitGrantSince\n\t\t\t}")
				return model, f
			},
			wantMatch: "rtReleaseRunningBitWithGrantRefresh must acquire rtPWaitLock",
		},
		{
			name: "Mutant_ReleaseRunningBitOmitsContinuityUnion",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\t\t\trtPWaitGrantIdleMask = (rtPWaitGrantIdleMask & preIdle) | (postIdle & bit)",
					"\t\t\t\trtPWaitGrantIdleMask = rtPWaitGrantIdleMask & preIdle")
				return model, f
			},
			wantMatch: "union (postIdle & bit) into rtPWaitGrantIdleMask",
		},
		{
			name: "Mutant_ReleaseBitRefreshUsesAndNotBit",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\t\t\trtPWaitGrantIdleMask = (rtPWaitGrantIdleMask & preIdle) | (postIdle & bit)",
					"\t\t\t\trtPWaitGrantIdleMask = (rtPWaitGrantIdleMask & preIdle) | (postIdle &^ bit)")
				return model, f
			},
			wantMatch: "union (postIdle & bit) into rtPWaitGrantIdleMask",
		},
		{
			name: "Mutant_FastReleaseOmitsOneToTwoUnion",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\t} else if rtPWaitGrantSince != 0 && (preIdleAtClear&rtPWaitGrantIdleMask) != 0 && (curIdle&bit) != 0 {\n\t\t\trtPWaitGrantIdleMask |= bit\n\t\t}",
					"\t\t}")
				return model, f
			},
			wantMatch: "rtPWaitOnFastRelease must reconcile both 0->1 refresh and 1->2 fast-release overlap",
		},
		{
			name: "Mutant_GOMAXPROCSGrowSkipsIndivisiblePublish",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\t\trtPublishMaxProcsGrow(uint32(n))",
					"\t\trtAtomicStoreSeq32(&rtMaxProcsVal, uint32(n))")
				return model, f
			},
			wantMatch: "GOMAXPROCS grow must publish wider rtMaxProcsVal indivisibly with grant refresh via rtPublishMaxProcsGrow",
		},
		{
			name: "Mutant_GrowMaxProcsPublishesBeforeLock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitLock.lock()\n\trtAtomicStoreSeq32(&rtMaxProcsVal, n)",
					"\trtAtomicStoreSeq32(&rtMaxProcsVal, n)\n\trtPWaitLock.lock()")
				return model, f
			},
			wantMatch: "rtPublishMaxProcsGrow must unconditionally acquire rtPWaitLock as its first statement",
		},
		{
			name: "Mutant_GrowMaxProcsReadOnlyGrantSince",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\t} else if postIdle != 0 {\n\t\t\trtPWaitGrantIdleMask = postIdle\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantIdleMask = 0\n\t\t\trtPWaitGrantSince = 0\n\t\t}",
					"\t\t} else {\n\t\t\t_ = rtPWaitGrantSince\n\t\t}")
				return model, f
			},
			wantMatch: "refresh rtPWaitGrantIdleMask/rtPWaitGrantSince using postIdle",
		},
		{
			name: "Mutant_GrowMaxProcsSnapshotsPreIdleBeforeStore",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitLock.lock()\n\trtAtomicStoreSeq32(&rtMaxProcsVal, n)",
					"\trtPWaitLock.lock()\n\tpreIdle := rtIdlePMaskSnapshot()\n\t_ = preIdle\n\trtAtomicStoreSeq32(&rtMaxProcsVal, n)")
				return model, f
			},
			wantMatch: "store rtMaxProcsVal strictly before rtIdlePMaskSnapshot()",
		},
		{
			name: "Mutant_GrowMaxProcsUnlockedFastPath",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitLock.lock()\n\trtAtomicStoreSeq32(&rtMaxProcsVal, n)",
					"\tif rtAtomicLoadSeq32(&rtPWaitActive) == 0 {\n\t\trtAtomicStoreSeq32(&rtMaxProcsVal, n)\n\t\treturn\n\t}\n\trtPWaitLock.lock()\n\trtAtomicStoreSeq32(&rtMaxProcsVal, n)")
				return model, f
			},
			wantMatch: "rtPublishMaxProcsGrow must unconditionally acquire rtPWaitLock as its first statement",
		},
		{
			name: "Mutant_TryAcquirePSlotSpeculativelyAcksWorkerHandoff",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"\t\t\trtAtomicOr64(&rtActivePMask, bit)",
					"\t\t\trtAtomicOr64(&rtActivePMask, bit)\n\t\t\tif rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) != 0 {\n\t\t\t\trtAtomicXadd32(&rtPWaitersSeq, 1)\n\t\t\t}")
				return model, f
			},
			wantMatch: "rtTryAcquirePSlot must not speculatively acknowledge rtPWorkHandWaiters",
		},
		{
			name: "Mutant_WaitIdlePCallsUnlockedAcquireP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\tif got = rtPWaitTryClaimP(mp, prefer); got != nil {",
					"\t\tif got = rtAcquireIdleP(prefer); got != nil {")
				return model, f
			},
			wantMatch: "rtWaitForIdlePLoop must fuse grant check and P reservation via atomic rtPWaitTryClaimP",
		},
		{
			name: "Mutant_WaitIdlePMutatesOverflowOutsideLock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\t\tosFutexWait(&rtPIdleSeq, pseq, 250_000)\n\t\t\trtPWaitLeaveOverflow()",
					"\t\t\trtAtomicXadd32(&rtPWaitOverflow, 1)\n\t\t\tosFutexWait(&rtPIdleSeq, pseq, 250_000)\n\t\t\trtAtomicXadd32(&rtPWaitOverflow, -1)")
				return model, f
			},
			wantMatch: "rtWaitForIdlePLoop must not mutate rtPWaitOverflow outside rtPWaitLock",
		},
		{
			name: "Mutant_PublishActiveTwoStoresIntermediateZero",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtAtomicStoreSeq32(&rtPWaitActive, v)",
					"\trtAtomicStoreSeq32(&rtPWaitActive, 0)\n\trtAtomicStoreSeq32(&rtPWaitActive, v)")
				return model, f
			},
			wantMatch: "rtPWaitPublishActiveLocked must indivisibly pack",
		},
		{
			name: "Mutant_PublishActiveAliasesPointer",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtAtomicStoreSeq32(&rtPWaitActive, v)",
					"\tdst := &rtPWaitActive\n\trtAtomicStoreSeq32(dst, 0)\n\trtAtomicStoreSeq32(&rtPWaitActive, v)")
				return model, f
			},
			wantMatch: "zero pointer aliasing",
		},
		{
			name: "Mutant_TryClaimPReleasesLockBeforeAcquireP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tgot := rtAcquireIdleP(prefer)",
					"\trtPWaitLock.unlock()\n\tgot := rtAcquireIdleP(prefer)")
				replaceOnce(t, f, "sched_pwait.go",
					"\twakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&\n\t\t(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())\n\trtPWaitLock.unlock()\n\tif nextRaw != 0 {\n\t\ttarget := (*mState)(unsafe.Pointer(nextRaw))\n\t\trtAtomicXadd32(&target.parkFutex, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&target.parkFutex, 1)\n\t}\n\tif wakeOverflow {\n\t\trtAtomicXadd32(&rtPIdleSeq, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&rtPIdleSeq, 1)\n\t}\n\tif wakeWorker {\n\t\trtWakeP()\n\t}\n\treturn got",
					"\twakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&\n\t\t(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())\n\tif nextRaw != 0 {\n\t\ttarget := (*mState)(unsafe.Pointer(nextRaw))\n\t\trtAtomicXadd32(&target.parkFutex, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&target.parkFutex, 1)\n\t}\n\tif wakeOverflow {\n\t\trtAtomicXadd32(&rtPIdleSeq, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&rtPIdleSeq, 1)\n\t}\n\tif wakeWorker {\n\t\trtWakeP()\n\t}\n\treturn got")
				return model, f
			},
			wantMatch: "hold rtPWaitLock continuously across all control-flow paths into rtAcquireIdleP",
		},
		{
			name: "Mutant_TryClaimPConditionalUnlockBeforeAcquireP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif promoted {\n\t\trtPWaitRing[rtPWaitHead] = 0",
					"\tif promoted {\n\t\trtPWaitLock.unlock()\n\t\trtPWaitLock.lock()\n\t\trtPWaitRing[rtPWaitHead] = 0")
				return model, f
			},
			wantMatch: "hold rtPWaitLock continuously across all control-flow paths into rtAcquireIdleP",
		},
		{
			name: "Mutant_TryClaimPOmitsInLockHandoffRecheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitLock.lock()\n\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\trtPWaitLock.unlock()\n\t\treturn nil\n\t}",
					"\trtPWaitLock.lock()")
				return model, f
			},
			wantMatch: "rtPWaitTryClaimP must recheck exact rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 inside rtPWaitLock",
		},
		{
			name: "Mutant_TryClaimPWeakInLockHandoffPredicate",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitLock.lock()\n\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {",
					"\trtPWaitLock.lock()\n\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) > 1 {")
				return model, f
			},
			wantMatch: "rtPWaitTryClaimP must recheck exact rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 inside rtPWaitLock",
		},
		{
			name: "Mutant_TryClaimPOmitsElapsedTimeStallCheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\t\tif osNanotime()-rtPWaitGrantSince >= rtPWaitStallNS {\n\t\t\t\tallowed = true\n\t\t\t\tpromoted = true\n\t\t\t}",
					"\t\t\tallowed = true\n\t\t\tpromoted = true")
				return model, f
			},
			wantMatch: "rtPWaitTryClaimP must validate continuous idle P via rtPWaitGrantIdleMask",
		},
		{
			name: "Mutant_PWaitTryClaimDeletesFinalPublishBeforeWakeWorker",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitPublishActiveLocked()\n\tif nextRaw != 0 {\n\t\tidle := rtIdlePMaskSnapshot()\n\t\trtPWaitGrantIdleMask = idle\n\t\tif idle != 0 {\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantSince = 0\n\t\t}\n\t}\n\twakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&\n\t\t(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())\n\trtPWaitLock.unlock()\n\tif nextRaw != 0 {\n\t\ttarget := (*mState)(unsafe.Pointer(nextRaw))\n\t\trtAtomicXadd32(&target.parkFutex, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&target.parkFutex, 1)\n\t}\n\tif wakeOverflow {\n\t\trtAtomicXadd32(&rtPIdleSeq, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&rtPIdleSeq, 1)\n\t}\n\tif wakeWorker {\n\t\trtWakeP()\n\t}\n\treturn got",
					"\tif nextRaw != 0 {\n\t\tidle := rtIdlePMaskSnapshot()\n\t\trtPWaitGrantIdleMask = idle\n\t\tif idle != 0 {\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantSince = 0\n\t\t}\n\t}\n\twakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&\n\t\t(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())\n\trtPWaitLock.unlock()\n\tif nextRaw != 0 {\n\t\ttarget := (*mState)(unsafe.Pointer(nextRaw))\n\t\trtAtomicXadd32(&target.parkFutex, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&target.parkFutex, 1)\n\t}\n\tif wakeOverflow {\n\t\trtAtomicXadd32(&rtPIdleSeq, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&rtPIdleSeq, 1)\n\t}\n\tif wakeWorker {\n\t\trtWakeP()\n\t}\n\treturn got")
				return model, f
			},
			wantMatch: "rtPWaitTryClaimP must execute unconditional top-level rtPWaitPublishActiveLocked after final grant update",
		},
		{
			name: "Mutant_PWaitFinishChecksRunqBeforePublishActive",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitPublishActiveLocked()\n\tif nextRaw != 0 {\n\t\tidle := rtIdlePMaskSnapshot()\n\t\trtPWaitGrantIdleMask = idle\n\t\tif idle != 0 {\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantSince = 0\n\t\t}\n\t}\n\twakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&\n\t\t(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())\n\trtPWaitLock.unlock()\n\tif nextRaw != 0 {\n\t\ttarget := (*mState)(unsafe.Pointer(nextRaw))\n\t\trtAtomicXadd32(&target.parkFutex, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&target.parkFutex, 1)\n\t}\n\tif wakeOverflow {\n\t\trtAtomicXadd32(&rtPIdleSeq, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&rtPIdleSeq, 1)\n\t}\n\tif wakeWorker {\n\t\trtWakeP()\n\t}\n}",
					"\twakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&\n\t\t(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())\n\trtPWaitPublishActiveLocked()\n\trtPWaitLock.unlock()\n\tif nextRaw != 0 {\n\t\ttarget := (*mState)(unsafe.Pointer(nextRaw))\n\t\trtAtomicXadd32(&target.parkFutex, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&target.parkFutex, 1)\n\t}\n\tif wakeOverflow {\n\t\trtAtomicXadd32(&rtPIdleSeq, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&rtPIdleSeq, 1)\n\t}\n\tif wakeWorker {\n\t\trtWakeP()\n\t}\n}")
				return model, f
			},
			wantMatch: "rtPWaitFinish must execute unconditional top-level rtPWaitPublishActiveLocked after final grant update",
		},
		{
			name: "Mutant_WakeOnePWaiterOmitsGrantM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtPWaitGrantM != 0 {\n\t\traw = rtPWaitGrantM\n\t\tidle := rtIdlePMaskSnapshot()\n\t\tif idle == 0 {\n\t\t\trtPWaitGrantIdleMask = 0\n\t\t\trtPWaitGrantSince = 0\n\t\t} else if rtPWaitGrantSince == 0 || (idle&rtPWaitGrantIdleMask) == 0 {\n\t\t\trtPWaitGrantIdleMask = idle\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantIdleMask &= idle\n\t\t}\n\t} else if rtPWaitCount > 0 {\n\t\traw = rtPWaitRing[rtPWaitHead]\n\t\trtPWaitRing[rtPWaitHead] = 0\n\t\trtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize\n\t\trtPWaitCount--\n\t\trtPWaitGrantM = raw\n\t\t// Publish rtPWaitGrantedBit (SeqCst) STRICTLY BEFORE snapshotting idle mask.\n\t\trtPWaitPublishActiveLocked()\n\t\tidle := rtIdlePMaskSnapshot()\n\t\trtPWaitGrantIdleMask = idle\n\t\tif idle != 0 {\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantSince = 0\n\t\t}\n\t\tif rtPWaitCount < rtPWaitRingSize && rtPWaitOverflow > 0 {\n\t\t\tadmitOverflow = true\n\t\t}\n\t}",
					"\tif rtPWaitCount > 0 {\n\t\traw = rtPWaitRing[rtPWaitHead]\n\t\trtPWaitRing[rtPWaitHead] = 0\n\t\trtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize\n\t\trtPWaitCount--\n\t}")
				return model, f
			},
			wantMatch: "rtWakeOnePWaiter must maintain single wake-to-claim grant rtPWaitGrantM",
		},
		{
			name: "Mutant_TryClaimPSnapshotsIdleMaskBeforePublishActive",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\trtPWaitGrantM = want\n\t\t// Publish rtPWaitGrantedBit (SeqCst) STRICTLY BEFORE snapshotting idle mask.\n\t\trtPWaitPublishActiveLocked()\n\t\tidle := rtIdlePMaskSnapshot()\n\t\trtPWaitGrantIdleMask = idle",
					"\t\trtPWaitGrantM = want\n\t\tidle := rtIdlePMaskSnapshot()\n\t\trtPWaitGrantIdleMask = idle\n\t\trtPWaitPublishActiveLocked()")
				return model, f
			},
			wantMatch: "rtPWaitTryClaimP must call rtPWaitPublishActiveLocked strictly before rtIdlePMaskSnapshot",
		},
		{
			name: "Mutant_WakeOnePWaiterSnapshotsIdleMaskBeforePublishActive",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\trtPWaitGrantM = raw\n\t\t// Publish rtPWaitGrantedBit (SeqCst) STRICTLY BEFORE snapshotting idle mask.\n\t\trtPWaitPublishActiveLocked()\n\t\tidle := rtIdlePMaskSnapshot()\n\t\trtPWaitGrantIdleMask = idle",
					"\t\trtPWaitGrantM = raw\n\t\tidle := rtIdlePMaskSnapshot()\n\t\trtPWaitGrantIdleMask = idle\n\t\trtPWaitPublishActiveLocked()")
				return model, f
			},
			wantMatch: "call rtPWaitPublishActiveLocked strictly before rtIdlePMaskSnapshot",
		},
		{
			name: "Mutant_AttachPOmitsPreemptRunSeqBump",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"\trtAtomicStoreRelaxed32(&mp.preemptRunSeq, rtAtomicLoadRelaxed32(&mp.preemptRunSeq)+1)\n",
					"")
				return model, f
			},
			wantMatch: "rtAttachP must bump mp.preemptRunSeq",
		},
		{
			name: "Mutant_PWaitPushRejectsFullBeforeMembershipScan",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tcnt := rtPWaitCount\n\tfor i := uint32(0); i < cnt; i++ {\n\t\tidx := (rtPWaitHead + i) % rtPWaitRingSize\n\t\tif rtPWaitRing[idx] == want {\n\t\t\tseq := rtAtomicLoad32(&mp.parkFutex)\n\t\t\trtPWaitLock.unlock()\n\t\t\treturn seq, true\n\t\t}\n\t}\n\tif cnt >= rtPWaitRingSize {\n\t\trtPWaitOverflow++\n\t\trtPWaitPublishActiveLocked()\n\t\tseq := rtAtomicLoadSeq32(&rtPIdleSeq)\n\t\trtPWaitLock.unlock()\n\t\treturn seq, false\n\t}",
					"\tcnt := rtPWaitCount\n\tif cnt >= rtPWaitRingSize {\n\t\trtPWaitOverflow++\n\t\trtPWaitPublishActiveLocked()\n\t\tseq := rtAtomicLoadSeq32(&rtPIdleSeq)\n\t\trtPWaitLock.unlock()\n\t\treturn seq, false\n\t}\n\tfor i := uint32(0); i < cnt; i++ {\n\t\tidx := (rtPWaitHead + i) % rtPWaitRingSize\n\t\tif rtPWaitRing[idx] == want {\n\t\t\tseq := rtAtomicLoad32(&mp.parkFutex)\n\t\t\trtPWaitLock.unlock()\n\t\t\treturn seq, true\n\t\t}\n\t}")
				return model, f
			},
			wantMatch: "rtPWaitPush must scan existing membership before checking rtPWaitRingSize capacity",
		},
		{
			name: "Mutant_PWaitPushOmitsInLockOverflowRegister",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif cnt >= rtPWaitRingSize {\n\t\trtPWaitOverflow++\n\t\trtPWaitPublishActiveLocked()\n\t\tseq := rtAtomicLoadSeq32(&rtPIdleSeq)\n\t\trtPWaitLock.unlock()\n\t\treturn seq, false\n\t}",
					"\tif cnt >= rtPWaitRingSize {\n\t\trtPWaitLock.unlock()\n\t\treturn 0, false\n\t}")
				return model, f
			},
			wantMatch: "rtPWaitPush must register rtPWaitOverflow, publish rtPWaitActive, and capture rtPIdleSeq inside rtPWaitLock",
		},
		{
			name: "Mutant_ReacquirePSyscallCallsRawAcquireIdleP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"if pp := rtAcquireIdlePUncontended((*pState)(mp.oldP)); pp != nil {",
					"if pp := rtAcquireIdleP((*pState)(mp.oldP)); pp != nil {")
				return model, f
			},
			wantMatch: "calls raw rtAcquireIdleP directly",
		},
		{
			name: "Mutant_FastPathOmitsPostAcquireWaiterRecheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\treturn rtAcquireIdlePPostCheck(rtAcquireIdleP(prefer))",
					"\treturn rtAcquireIdleP(prefer)")
				return model, f
			},
			wantMatch: "rtAcquireIdlePUncontended must pre-check rtPWaitActive/rtPWorkHandWaiters and revalidate via rtAcquireIdlePPostCheck",
		},
		{
			name: "Mutant_PostCheckBranchBeforeRollback",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tneedWake := rtReleasePCommonMode(nil, pp, false, false, false)\n\trtAtomicFence()\n\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\trtWakeP()\n\t} else if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {\n\t\trtWakeOnePWaiter()\n\t} else if needWake {\n\t\trtWakeP()\n\t}",
					"\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\trtWakeP()\n\t}\n\trtReleasePCommonMode(nil, pp, false, false, false)")
				return model, f
			},
			wantMatch: "rtAcquireIdlePPostCheck must publish rollback via rtReleasePCommonMode strictly before exact",
		},
		{
			name: "Mutant_PostCheckSwapsRollbackRecipients",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\trtWakeP()\n\t} else if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {\n\t\trtWakeOnePWaiter()\n\t} else if needWake {\n\t\trtWakeP()\n\t}\n\treturn nil",
					"\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\trtWakeOnePWaiter()\n\t} else if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {\n\t\trtWakeP()\n\t} else if needWake {\n\t\trtWakeP()\n\t}\n\treturn nil")
				return model, f
			},
			wantMatch: "rtAcquireIdlePPostCheck must publish rollback via rtReleasePCommonMode strictly before exact",
		},
		{
			name: "Mutant_WorkerLoopCallsRawAcquireIdleP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"curP = rtAcquireIdlePForWorker((*pState)(mp.oldP))",
					"curP = rtAcquireIdleP((*pState)(mp.oldP))")
				return model, f
			},
			wantMatch: "calls raw rtAcquireIdleP directly",
		},
		{
			name: "Mutant_WorkerLoopSpinsOnReservedGranteeP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go", "workerHasIdleP := rtHasIdlePForWorker()", "workerHasIdleP := rtHasIdleP()")
				return model, f
			},
			wantMatch: "rtWorkerLoop must use workerHasIdleP := rtHasIdlePForWorker() consistently",
		},
		{
			name: "Mutant_WorkerLoopUsesRawIdlePForTimerPark",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"if (workerHasIdleP || extTimers) && rtAtomicLoad64(&rtTimerActiveMask) != 0 {",
					"if (rtHasIdleP() || extTimers) && rtAtomicLoad64(&rtTimerActiveMask) != 0 {")
				return model, f
			},
			wantMatch: "rtWorkerLoop must use workerHasIdleP := rtHasIdlePForWorker() consistently",
		},
		{
			name: "Mutant_WorkerLoopWatchdogOmitsWorkerHasIdleP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"if canSleep && workerHasIdleP && !needWork && rtAnyPDirectHandoff() {",
					"if canSleep && !needWork && rtAnyPDirectHandoff() {")
				return model, f
			},
			wantMatch: "rtWorkerLoop must use workerHasIdleP := rtHasIdlePForWorker() consistently for timer-deadline/delay, canSleep, AND watchdog arming",
		},
		{
			name: "Mutant_WorkerAcquireOmitsUnifiedElseIfGrantRollback",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\t} else if rtPWaitGrantM != 0 && !rtHasIdleP() {\n\t\t\tneedRollback = true\n\t\t}",
					"\t\t}")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one unified rtPWaitLock decision",
		},
		{
			name: "Mutant_WorkerRollbackMasksActiveWithGrantBit",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\t\t} else if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {\n\t\t\t\trtWakeOnePWaiter()",
					"\t\t\t} else if (rtAtomicLoadSeq32(&rtPWaitActive) & rtPWaitGrantedBit) != 0 {\n\t\t\t\trtWakeOnePWaiter()")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one unified rtPWaitLock decision",
		},
		{
			name: "Mutant_WorkerRollbackSwapsRecipients",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\t\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\t\t\trtWakeP()\n\t\t\t} else if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {\n\t\t\t\trtWakeOnePWaiter()\n\t\t\t}",
					"\t\t\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\t\t\trtWakeOnePWaiter()\n\t\t\t} else if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {\n\t\t\t\trtWakeP()\n\t\t\t}")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one unified rtPWaitLock decision",
		},
		{
			name: "Mutant_WorkerAcquirePublishesWaitersBeforeWorkHandAck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\t\ty := (*mState)(unsafe.Pointer(ackRaw))\n\t\t\trtAtomicStoreSeq32(&y.workHandAck, 1)\n\t\t\tif rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {\n\t\t\t\tpostIdle := rtIdlePMaskSnapshot()\n\t\t\t\trtPWaitGrantIdleMask = postIdle\n\t\t\t\tif postIdle != 0 {\n\t\t\t\t\trtPWaitGrantSince = osNanotime()\n\t\t\t\t} else {\n\t\t\t\t\trtPWaitGrantSince = 0\n\t\t\t\t}\n\t\t\t}\n\t\t\trtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)",
					"\t\t\trtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)\n\t\t\ty := (*mState)(unsafe.Pointer(ackRaw))\n\t\t\trtAtomicStoreSeq32(&y.workHandAck, 1)\n\t\t\tif rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {\n\t\t\t\tpostIdle := rtIdlePMaskSnapshot()\n\t\t\t\trtPWaitGrantIdleMask = postIdle\n\t\t\t\trtPWaitGrantSince = osNanotime()\n\t\t\t}")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one unified rtPWaitLock decision",
		},
		{
			name: "Mutant_WorkerAcquireWakesAckBeforeRollbackIf",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				rb := "\t\tif needRollback {\n\t\t\tneedWake := rtReleasePCommonMode(nil, pp, false, false, false)\n\t\t\trtAtomicFence()\n\t\t\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\t\t\trtWakeP()\n\t\t\t} else if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {\n\t\t\t\trtWakeOnePWaiter()\n\t\t\t} else if needWake {\n\t\t\t\trtWakeP()\n\t\t\t}\n\t\t\treturn nil\n\t\t}\n"
				wk := "\t\tif ackRaw != 0 {\n\t\t\ty := (*mState)(unsafe.Pointer(ackRaw))\n\t\t\tif rtSchedStatsOn {\n\t\t\t\trtSchedStatIncFutexWake()\n\t\t\t}\n\t\t\tosFutexWake(&y.workHandAck, 1)\n\t\t}\n"
				replaceOnce(t, f, "sched_phandoff.go", rb+wk, wk+rb)
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one unified rtPWaitLock decision",
		},
		{
			name: "Mutant_WorkerAcquireSetsWorkHandAckOutsideLock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\t\ty := (*mState)(unsafe.Pointer(ackRaw))\n\t\t\trtAtomicStoreSeq32(&y.workHandAck, 1)\n\t\t\tif rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {",
					"\t\t\tif rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {")
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\tif ackRaw != 0 {\n\t\t\ty := (*mState)(unsafe.Pointer(ackRaw))",
					"\t\tif ackRaw != 0 {\n\t\t\ty := (*mState)(unsafe.Pointer(ackRaw))\n\t\t\trtAtomicStoreSeq32(&y.workHandAck, 1)")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one unified rtPWaitLock decision",
		},
		{
			name: "Mutant_WorkerAcquireOmitsHandoffAck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\tif ackRaw != 0 {\n\t\t\ty := (*mState)(unsafe.Pointer(ackRaw))\n\t\t\tif rtSchedStatsOn {\n\t\t\t\trtSchedStatIncFutexWake()\n\t\t\t}\n\t\t\tosFutexWake(&y.workHandAck, 1)\n\t\t}",
					"")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one unified rtPWaitLock decision",
		},
		{
			name: "Mutant_WakePForHandoffOmitsWorkerWaking",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif hadTok || rtAtomicLoadSeq32(&rtWorkerWaking) > 0 || rtAtomicLoad32(&rtSpawningMs) > 0 {",
					"\tif hadTok {")
				return model, f
			},
			wantMatch: "rtWakePForHandoff must directly return true",
		},
		{
			name: "Mutant_WakePForHandoffOmitsSecondParkRecheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\trtAtomicFence()\n\tif woke2, hadTok2 := rtWakeOneParkedWorkerForHandoff(); woke2 || hadTok2 {\n\t\treturn true\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtWakePForHandoff must directly return true",
		},
		{
			name: "Mutant_PWaitFinishSnapshotsIdleMaskBeforePublish",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif chainWake && rtPWaitGrantM == 0 && hasIdle {\n\t\tif cnt > 0 {\n\t\t\tnextRaw = rtPWaitRing[rtPWaitHead]\n\t\t\trtPWaitRing[rtPWaitHead] = 0\n\t\t\trtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize\n\t\t\tcnt--\n\t\t\trtPWaitCount = cnt\n\t\t\trtPWaitGrantM = nextRaw\n\t\t}",
					"\tif chainWake && rtPWaitGrantM == 0 && hasIdle {\n\t\tif cnt > 0 {\n\t\t\tnextRaw = rtPWaitRing[rtPWaitHead]\n\t\t\trtPWaitRing[rtPWaitHead] = 0\n\t\t\trtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize\n\t\t\tcnt--\n\t\t\trtPWaitCount = cnt\n\t\t\trtPWaitGrantM = nextRaw\n\t\t\trtPWaitGrantIdleMask = rtIdlePMaskSnapshot()\n\t\t}")
				return model, f
			},
			wantMatch: "rtPWaitFinish must execute unconditional top-level rtPWaitPublishActiveLocked",
		},
		{
			name: "Mutant_WorkerAcquirePositiveHasIdlePRollback",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\t} else if rtPWaitGrantM != 0 && !rtHasIdleP() {\n\t\t\tneedRollback = true\n\t\t}",
					"\t\t} else if rtPWaitGrantM != 0 && rtHasIdleP() {\n\t\t\tneedRollback = true\n\t\t}")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one unified rtPWaitLock decision",
		},
		{
			name: "Mutant_WorkerAcquireRollbackAssignsFalse",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\t} else if rtPWaitGrantM != 0 && !rtHasIdleP() {\n\t\t\tneedRollback = true\n\t\t}",
					"\t\t} else if rtPWaitGrantM != 0 && !rtHasIdleP() {\n\t\t\tneedRollback = false\n\t\t}")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one unified rtPWaitLock decision",
		},
		{
			name: "Mutant_WorkerLoopBlocksNetpollDuringActiveHandoff",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\tif !mp.isMain && rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 && rtHasIdleP() {\n\t\t\t\trtWorkerWakingMark(&workerWaking)\n\t\t\t\trtNetpollReleaseOwner(false)\n\t\t\t\tcontinue\n\t\t\t}",
					"")
				return model, f
			},
			wantMatch: "rtWorkerLoop must recheck rtPWorkHandWaiters && rtHasIdleP() after clearing rtWorkerWaking",
		},
	}
}
