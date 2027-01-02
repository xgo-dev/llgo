package overlay_test

import "testing"

func pwaitParityMutants(
	cloneMap func(map[string]string) map[string]string,
	replaceOnce func(*testing.T, map[string]string, string, string, string),
) []schedParityMutant {
	return []schedParityMutant{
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
					"\tif removed && rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {\n\t\tif rtHasIdlePLocked() {\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantSince = 0\n\t\t}\n\t}\n\tif removed {\n\t\trtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)\n\t}",
					"\tif removed {\n\t\trtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)\n\t}\n\tif removed && rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {\n\t\trtPWaitGrantSince = osNanotime()\n\t}")
				return model, f
			},
			wantMatch: "rtPWaitEndWorkerHandoff must assign rtPWaitGrantSince under positive rtPWaitGrantM != 0 strictly before decrementing rtPWorkHandWaiters",
		},
		{
			name: "Mutant_EndWorkerHandoffReadOnlyGrantSince",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif removed && rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {\n\t\tif rtHasIdlePLocked() {\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantSince = 0\n\t\t}\n\t}",
					"\tif removed && rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {\n\t\t_ = rtPWaitGrantSince\n\t}")
				return model, f
			},
			wantMatch: "rtPWaitEndWorkerHandoff must assign rtPWaitGrantSince",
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
			name: "Mutant_WakePForHandoffOmitsNetpollBreak",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif rtHasEligibleNetpollOwner(mp) {\n\t\trtNetpollBreak()\n\t\treturn true\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtWakePForHandoff must inspect both rtWorkerPark and rtWorkerWaking inside one rtWorkerWakeLock",
		},
		{
			name: "Mutant_WakePForHandoffReadsWakingOutsideLock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\tif w <= tok {\n\t\t\tcovered = tok > 0 || rtAtomicLoadRelaxed32(&rtWorkerWaking) > 0\n\t\t\tbreak\n\t\t}",
					"\t\tif w <= tok {\n\t\t\tcovered = tok > 0\n\t\t\tbreak\n\t\t}")
				return model, f
			},
			wantMatch: "rtWakePForHandoff must inspect both rtWorkerPark and rtWorkerWaking inside one rtWorkerWakeLock",
		},
		{
			name: "Mutant_WakePForHandoffFutexInsideLock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\trtWorkerWakeLock.unlock()\n\tif needWake {\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&rtWorkerWakeSeq, 1)\n\t}",
					"\tif needWake {\n\t\tosFutexWake(&rtWorkerWakeSeq, 1)\n\t}\n\trtWorkerWakeLock.unlock()")
				return model, f
			},
			wantMatch: "osFutexWake outside lock",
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
			name: "Mutant_TryAcquireSlotOmitsOneToZeroClearClock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"\tif rtPWaitGrantM != 0 && (newMask&rtValidPMask(np)) == rtValidPMask(np) {\n\t\trtPWaitGrantSince = 0\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtTryAcquirePSlotLocked must clear rtPWaitGrantSince = 0 on 1->0 idle transition",
		},
		{
			name: "Mutant_TryAcquireSlotSpeculativelyAcksWorkerHandoff",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"\trtAtomicOr64(&rtActivePMask, bit)",
					"\trtAtomicOr64(&rtActivePMask, bit)\n\tif rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) != 0 { rtAtomicXadd32(&rtPWaitersSeq, 1) }")
				return model, f
			},
			wantMatch: "rtTryAcquirePSlotLocked must clear rtPWaitGrantSince = 0 on 1->0 idle transition without touching worker-handoff ack",
		},
		{
			name: "Mutant_ReleaseRunningBitClearsBeforeLock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitLock.lock()\n\tcurNP := int32(rtAtomicLoadRelaxed32(&rtMaxProcsVal))\n\tif curNP < 1 {\n\t\tcurNP = 1\n\t}\n\tvalid := rtValidPMask(curNP)\n\told := rtAtomicLoadRelaxed64(&rtRunningPMask)\n\twasZeroIdle := (old & valid) == valid\n\tnewMask := old &^ bit\n\trtAtomicStore64(&rtRunningPMask, newMask)",
					"\tcurNP := int32(rtAtomicLoadRelaxed32(&rtMaxProcsVal))\n\tvalid := rtValidPMask(curNP)\n\told := rtAtomicLoadRelaxed64(&rtRunningPMask)\n\twasZeroIdle := (old & valid) == valid\n\tnewMask := old &^ bit\n\trtAtomicStore64(&rtRunningPMask, newMask)\n\trtPWaitLock.lock()")
				return model, f
			},
			wantMatch: "rtReleaseRunningBitWithGrantRefresh must acquire rtPWaitLock",
		},
		{
			name: "Mutant_ReleaseRunningBitResetsOnOneToTwo",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtPWaitGrantM != 0 && wasZeroIdle && (newMask&valid) != valid {\n\t\trtPWaitGrantSince = osNanotime()\n\t}",
					"\tif rtPWaitGrantM != 0 && (newMask&valid) != valid {\n\t\trtPWaitGrantSince = osNanotime()\n\t}")
				return model, f
			},
			wantMatch: "set rtPWaitGrantSince = osNanotime() strictly on 0->1 (wasZeroIdle)",
		},
		{
			name: "Mutant_GOMAXPROCSSkipsPublishMaxProcs",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\trtPublishMaxProcs(uint32(n))\n\tneedEnsureSelfP := false",
					"\trtAtomicStoreSeq32(&rtMaxProcsVal, uint32(n))\n\tneedEnsureSelfP := false")
				return model, f
			},
			wantMatch: "GOMAXPROCS must publish all post-boot rtMaxProcsVal updates via rtPublishMaxProcs",
		},
		{
			name: "Mutant_ShrinkSTWMutatesRunningMaskDirectly",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\t\trtReleaseRunningBitWithGrantRefresh(bit, pp.id, int32(n))",
					"\t\trtAtomicAnd64(&rtRunningPMask, ^bit)")
				return model, f
			},
			wantMatch: "sched_procs.go:rtShrinkDetachRetiredPsSTW mutates or aliases rtRunningPMask outside rtPWaitLock-serialized helpers",
		},
		{
			name: "Mutant_ShadowedPlatformFileWritesRunningPMask",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "netpoll_linux.go",
					"\tif gotP := rtAcquireIdlePForWorker((*pState)(dispM.oldP)); gotP != nil {",
					"\trtAtomicOr64(&rtRunningPMask, 1)\n\tif gotP := rtAcquireIdlePForWorker((*pState)(dispM.oldP)); gotP != nil {")
				return model, f
			},
			wantMatch: "netpoll_linux.go:",
		},
		{
			name: "Mutant_PlainCompoundAssignRunningPMask",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\t\trtReleaseRunningBitWithGrantRefresh(bit, pp.id, int32(n))",
					"\t\trtRunningPMask &^= bit")
				return model, f
			},
			wantMatch: "sched_procs.go:rtShrinkDetachRetiredPsSTW mutates or aliases rtRunningPMask",
		},
		{
			name: "Mutant_AliasedPtrWriteRunningPMask",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_prelease.go",
					"\trtReleaseRunningBitWithGrantRefresh(bit, pid, np)",
					"\tp := &rtRunningPMask\n\trtAtomicAnd64(p, ^bit)")
				return model, f
			},
			wantMatch: "sched_prelease.go:rtReleasePCore mutates or aliases rtRunningPMask",
		},
		{
			name: "Mutant_PublishMaxProcsOmitsShrinkClear",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\tif nowZeroIdle {\n\t\t\trtPWaitGrantSince = 0\n\t\t} else if wasZeroIdle {",
					"\t\tif wasZeroIdle {")
				return model, f
			},
			wantMatch: "clear rtPWaitGrantSince=0 on nowZeroIdle",
		},
		{
			name: "Mutant_PublishMaxProcsPublishesBeforeLock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitLock.lock()\n\toldNP := int32(rtAtomicLoadRelaxed32(&rtMaxProcsVal))",
					"\trtAtomicStoreSeq32(&rtMaxProcsVal, n)\n\trtPWaitLock.lock()\n\toldNP := int32(rtAtomicLoadRelaxed32(&rtMaxProcsVal))")
				return model, f
			},
			wantMatch: "rtPublishMaxProcs must unconditionally acquire rtPWaitLock as its first statement",
		},
		{
			name: "Mutant_PWaitTryClaimPUnlocksBeforeAcquire",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tgot := rtAcquireIdlePLocked(prefer)",
					"\trtPWaitLock.unlock()\n\tgot := rtAcquireIdlePLocked(prefer)\n\trtPWaitLock.lock()")
				return model, f
			},
			wantMatch: "hold rtPWaitLock continuously across all control-flow paths into rtAcquireIdlePLocked",
		},
		{
			name: "Mutant_PWaitTryClaimPOmitsInLockHandoffCheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtPWorkHandCount != 0 {\n\t\trtPWaitLock.unlock()\n\t\treturn nil\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtPWaitTryClaimP must recheck rtPWorkHandCount != 0 inside rtPWaitLock",
		},
		{
			name: "Mutant_PWaitPublishActiveSplitsCountAndGranted",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtAtomicStoreSeq32(&rtPWaitActive, v)",
					"\trtAtomicStoreSeq32(&rtPWaitActive, v&rtPWaitCountMask)\n\trtAtomicStoreSeq32(&rtPWaitActive, v)")
				return model, f
			},
			wantMatch: "rtPWaitPublishActiveLocked must indivisibly pack",
		},
		{
			name: "Mutant_PWaitTryClaimPPublishesAfterWakeWorker",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitPublishActiveLocked()\n\twakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&\n\t\t(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())\n\trtPWaitLock.unlock()\n\tif rtAtomicLoadSeq32(&rtSysmonParked) != 0 {",
					"\twakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&\n\t\t(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())\n\trtPWaitPublishActiveLocked()\n\trtPWaitLock.unlock()\n\tif rtAtomicLoadSeq32(&rtSysmonParked) != 0 {")
				return model, f
			},
			wantMatch: "rtPWaitTryClaimP must execute unconditional top-level rtPWaitPublishActiveLocked",
		},
		{
			name: "Mutant_PWaitFinishPublishesAfterWakeWorker",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitPublishActiveLocked()\n\twakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&\n\t\t(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())\n\trtPWaitLock.unlock()\n\tif nextRaw != 0 {\n\t\ttarget := (*mState)(unsafe.Pointer(nextRaw))\n\t\trtAtomicXadd32(&target.parkFutex, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&target.parkFutex, 1)\n\t}\n\tif wakeWorker {\n\t\trtWakeP()\n\t}\n}",
					"\twakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&\n\t\t(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())\n\trtPWaitPublishActiveLocked()\n\trtPWaitLock.unlock()\n\tif nextRaw != 0 {\n\t\ttarget := (*mState)(unsafe.Pointer(nextRaw))\n\t\trtAtomicXadd32(&target.parkFutex, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&target.parkFutex, 1)\n\t}\n\tif wakeWorker {\n\t\trtWakeP()\n\t}\n}")
				return model, f
			},
			wantMatch: "rtPWaitFinish must execute unconditional top-level rtPWaitPublishActiveLocked",
		},
		{
			name: "Mutant_PWaitPushOmitsIntrusiveMembershipCheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtPWaitGrantM == want || mp.pWaitPrev != 0 || rtPWaitHead == want {",
					"\tif rtPWaitGrantM == want {")
				return model, f
			},
			wantMatch: "rtPWaitPush must perform O(1) membership check (rtPWaitGrantM/pWaitPrev/rtPWaitHead)",
		},
		{
			name: "Mutant_PWaitPushReintroducesBoundedCap",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tseq := rtAtomicLoad32(&mp.parkFutex)\n\tmp.pWaitPrev = rtPWaitTail",
					"\tif rtPWaitCount >= 128 {\n\t\trtPWaitLock.unlock()\n\t\treturn 0, false\n\t}\n\tseq := rtAtomicLoad32(&mp.parkFutex)\n\tmp.pWaitPrev = rtPWaitTail")
				return model, f
			},
			wantMatch: "unbounded intrusive tail append (no loop, no capacity cap)",
		},
		{
			name: "Mutant_PWaitPopHeadOmitsClearLinks",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\thead.pWaitPrev = 0\n\thead.pWaitNext = 0\n\trtPWaitCount--",
					"\thead.pWaitNext = 0\n\trtPWaitCount--")
				return model, f
			},
			wantMatch: "rtPWaitPopHeadLocked must pop intrusive FIFO head and clear both pWaitPrev = 0 and pWaitNext = 0",
		},
		{
			name: "Mutant_PWaitRemoveOmitsClearLinks",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tmp.pWaitPrev = 0\n\tmp.pWaitNext = 0\n\trtPWaitCount--",
					"\tmp.pWaitPrev = 0\n\trtPWaitCount--")
				return model, f
			},
			wantMatch: "rtPWaitRemoveLocked must unlink mp in O(1) via pWaitPrev/pWaitNext and clear both pWaitPrev = 0 and pWaitNext = 0",
		},
		{
			name: "Mutant_UncontendedAcquireSkipsInLockHandoffCheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif rtAtomicLoadRelaxed32(&rtPWaitActive) != 0 || rtPWorkHandCount != 0 {\n\t\trtPWaitLock.unlock()\n\t\treturn nil\n\t}",
					"\tif rtAtomicLoadRelaxed32(&rtPWaitActive) != 0 {\n\t\trtPWaitLock.unlock()\n\t\treturn nil\n\t}")
				return model, f
			},
			wantMatch: "rtAcquireIdlePUncontended must check rtPWaitActive == 0 && rtPWorkHandCount == 0",
		},
		{
			name: "Mutant_WorkerAcquireSkipsSoleGrantedPGuard",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif idle <= 0 || (rtPWorkHandCount == 0 && rtPWaitGrantM != 0 && idle <= 1) {",
					"\tif idle <= 0 {")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one linearizable rtPWaitLock decision",
		},
		{
			name: "Mutant_WorkerAcquireSoleGuardUsesLessThanOne",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif idle <= 0 || (rtPWorkHandCount == 0 && rtPWaitGrantM != 0 && idle <= 1) {",
					"\tif idle <= 0 || (rtPWorkHandCount == 0 && rtPWaitGrantM != 0 && idle < 1) {")
				return model, f
			},
			wantMatch: "guard sole granted P with idle <= 1",
		},
		{
			name: "Mutant_WorkerParkEnterOutsideWakeLock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\trtWorkerWakeLock.lock()\n\trtWorkerParkEnter()\n\tif *waking {\n\t\trtAtomicXadd32(&rtWorkerWaking, -1)\n\t\t*waking = false\n\t}\n\tseq := rtAtomicLoad32(&rtWorkerWakeSeq)\n\trtWorkerWakeLock.unlock()",
					"\trtWorkerWakeLock.lock()\n\tif *waking {\n\t\trtAtomicXadd32(&rtWorkerWaking, -1)\n\t\t*waking = false\n\t}\n\tseq := rtAtomicLoad32(&rtWorkerWakeSeq)\n\trtWorkerWakeLock.unlock()\n\trtWorkerParkEnter()")
				return model, f
			},
			wantMatch: "rtWorkerParkEnterFromWaking must execute rtWorkerParkEnter() and signed rtAtomicXadd32(&rtWorkerWaking, -1) strictly inside one continuous rtWorkerWakeLock.lock()/unlock() span",
		},
		{
			name: "Mutant_WorkerAcquireSoleGuardUsesAnd",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif idle <= 0 || (rtPWorkHandCount == 0 && rtPWaitGrantM != 0 && idle <= 1) {",
					"\tif idle <= 0 && (rtPWorkHandCount == 0 && rtPWaitGrantM != 0 && idle <= 1) {")
				return model, f
			},
			wantMatch: "guard sole granted P with idle <= 1",
		},
		{
			name: "Mutant_WorkerAcquireSoleGuardExtraConjunct",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif idle <= 0 || (rtPWorkHandCount == 0 && rtPWaitGrantM != 0 && idle <= 1) {",
					"\tif idle <= 0 || (rtPWorkHandCount == 0 && rtPWaitGrantM != 0 && idle <= 1 && idle > 1) {")
				return model, f
			},
			wantMatch: "guard sole granted P with idle <= 1",
		},
		{
			name: "Mutant_WorkerParkEnterSplitsLockInsideIf",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif *waking {\n\t\trtAtomicXadd32(&rtWorkerWaking, -1)\n\t\t*waking = false\n\t}",
					"\tif *waking {\n\t\trtWorkerWakeLock.unlock()\n\t\trtAtomicXadd32(&rtWorkerWaking, -1)\n\t\trtWorkerWakeLock.lock()\n\t\t*waking = false\n\t}")
				return model, f
			},
			wantMatch: "strictly inside one continuous rtWorkerWakeLock.lock()/unlock() span",
		},
		{
			name: "Mutant_WorkerParkEnterReadsWakingOnly",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\trtWorkerParkEnter()\n\tif *waking {\n\t\trtAtomicXadd32(&rtWorkerWaking, -1)\n\t\t*waking = false\n\t}",
					"\trtWorkerParkEnter()\n\tif *waking {\n\t\t_ = rtAtomicLoad32(&rtWorkerWaking)\n\t\t*waking = false\n\t}")
				return model, f
			},
			wantMatch: "signed rtAtomicXadd32(&rtWorkerWaking, -1)",
		},
		{
			name: "Mutant_PackageVarAliasesMaxProcs",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"var rtProcsUpdating uint32",
					"var badMaxProcsAlias = &rtMaxProcsVal\n\nvar rtProcsUpdating uint32")
				return model, f
			},
			wantMatch: "sched_procs.go package-level var aliases rtMaxProcsVal outside rtPublishMaxProcs",
		},
		{
			name: "Mutant_GOMAXPROCSNonBootDirectStore",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\tif n > rtMaxP {\n\t\tn = rtMaxP\n\t}",
					"\tif n > rtMaxP {\n\t\t_ = &rtMaxProcsVal\n\t\tn = rtMaxP\n\t}")
				return model, f
			},
			wantMatch: "sched_procs.go:GOMAXPROCS mutates or aliases rtMaxProcsVal outside rtPublishMaxProcs",
		},
		{
			name: "Mutant_GOMAXPROCSSecondZeroCAS",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\tif n > rtMaxP {\n\t\tn = rtMaxP\n\t}",
					"\tif n > rtMaxP {\n\t\tdef := 1\n\t\t_ = rtAtomicCas32(&rtMaxProcsVal, 0, uint32(def))\n\t\tn = rtMaxP\n\t}")
				return model, f
			},
			wantMatch: "sched_procs.go:GOMAXPROCS mutates or aliases rtMaxProcsVal outside rtPublishMaxProcs",
		},
		{
			name: "Mutant_GOMAXPROCSBootCASWrongArg",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\tif rtAtomicCas32(&rtMaxProcsVal, 0, uint32(def)) {",
					"\tif rtAtomicCas32(&rtMaxProcsVal, 0, uint32(n)) {")
				return model, f
			},
			wantMatch: "sched_procs.go:GOMAXPROCS mutates or aliases rtMaxProcsVal outside rtPublishMaxProcs",
		},
		{
			name: "Mutant_PackageVarAliasesAcquireIdlePLocked",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"var rtProcsUpdating uint32",
					"var badAcquireFn = rtAcquireIdlePLocked\n\nvar rtProcsUpdating uint32")
				return model, f
			},
			wantMatch: "sched_procs.go package-level var calls or aliases rtAcquireIdlePLocked",
		},
		{
			name: "Mutant_ExtThreadDestructorOmitsPWaitFinish",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "cgo_ext_thread.go",
					"\trtPWaitFinish(mp, true)\n\trtPWaitEndWorkerHandoff(mp)",
					"\trtPWaitEndWorkerHandoff(mp)")
				return model, f
			},
			wantMatch: "rtExtThreadDestructor must call both rtPWaitFinish and rtPWaitEndWorkerHandoff unconditionally before gcExtMLock.lock()/gcExtMFreeHead",
		},
		{
			name: "Mutant_ExtThreadDestructorMovesEndHandoffAfterFree",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "cgo_ext_thread.go",
					"\trtPWaitFinish(mp, true)\n\trtPWaitEndWorkerHandoff(mp)",
					"\trtPWaitFinish(mp, true)")
				replaceOnce(t, f, "cgo_ext_thread.go",
					"\tgcExtMLock.unlock()\n}",
					"\tgcExtMLock.unlock()\n\trtPWaitEndWorkerHandoff(mp)\n}")
				return model, f
			},
			wantMatch: "rtExtThreadDestructor must call both rtPWaitFinish and rtPWaitEndWorkerHandoff unconditionally before gcExtMLock.lock()/gcExtMFreeHead",
		},
		{
			name: "Mutant_WorkerAcquirePublishesWaitersBeforeWorkHandAck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\ty := (*mState)(unsafe.Pointer(ackRaw))\n\t\trtAtomicStoreSeq32(&y.workHandAck, 1)\n\t\trtPWorkHandCommitM = uintptr(unsafe.Pointer(gTLS.m))\n\t\trtPWorkHandCommitP = uintptr(unsafe.Pointer(pp))\n\t\trtPWorkHandCommitY = ackRaw\n\t\trtAtomicStoreSeq64(&rtPWorkHandCommitSeq, rtAtomicLoadRelaxed64(&rtPWorkHandCommitSeq)+1)\n\t\tif rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {\n\t\t\tif (rtAtomicLoadRelaxed64(&rtRunningPMask) & valid) != valid {\n\t\t\t\trtPWaitGrantSince = osNanotime()\n\t\t\t} else {\n\t\t\t\trtPWaitGrantSince = 0\n\t\t\t}\n\t\t}\n\t\trtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)",
					"\t\trtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)\n\t\ty := (*mState)(unsafe.Pointer(ackRaw))\n\t\trtAtomicStoreSeq32(&y.workHandAck, 1)")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one linearizable rtPWaitLock decision",
		},
		{
			name: "Mutant_WorkerAcquireSetsWorkHandAckOutsideLock",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\t\ty := (*mState)(unsafe.Pointer(ackRaw))\n\t\trtAtomicStoreSeq32(&y.workHandAck, 1)",
					"\t\t_ = ackRaw")
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif ackRaw != 0 {\n\t\ty := (*mState)(unsafe.Pointer(ackRaw))",
					"\tif ackRaw != 0 {\n\t\ty := (*mState)(unsafe.Pointer(ackRaw))\n\t\trtAtomicStoreSeq32(&y.workHandAck, 1)")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must execute one linearizable rtPWaitLock decision",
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
			wantMatch: "watchdog arming with zero raw rtHasIdleP() calls",
		},
		{
			name: "Mutant_WorkerLoopFirstSpawnInitWeakened",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\tfirstSpawnTurn := !mp.isMain && mp.p != nil",
					"\tfirstSpawnTurn := false")
				return model, f
			},
			wantMatch: "firstSpawnTurn := !mp.isMain && mp.p != nil",
		},
		{
			name: "Mutant_WorkerLoopPreNetpollOmitsHasIdleP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\tif !mp.isMain && rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 && rtHasIdleP() {",
					"\t\t\tif !mp.isMain && rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {")
				return model, f
			},
			wantMatch: "rtWorkerLoop must recheck !mp.isMain && rtPWorkHandWaiters != 0 && rtHasIdleP(), call rtNetpollReleaseOwner(true), and continue",
		},
		{
			name: "Mutant_WorkerLoopPreNetpollReleasesOwnerFalse",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\trtNetpollReleaseOwner(true)\n\t\t\t\tcontinue",
					"\t\t\t\trtNetpollReleaseOwner(false)\n\t\t\t\tcontinue")
				return model, f
			},
			wantMatch: "call rtNetpollReleaseOwner(true), and continue before rtWorkerNetpollBlock",
		},
		{
			name: "Mutant_WorkerLoopPreNetpollOmitsContinue",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\trtNetpollReleaseOwner(true)\n\t\t\t\tcontinue",
					"\t\t\t\trtNetpollReleaseOwner(true)")
				return model, f
			},
			wantMatch: "call rtNetpollReleaseOwner(true), and continue before rtWorkerNetpollBlock",
		},
		{
			name: "Mutant_WorkerLoopParkSleepsDuringActiveHandoff",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&\n\t\t\t\t\t(!workerHasIdleP || rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0)",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark) & 0xFFFFFFFF) == 0")
				return model, f
			},
			wantMatch: "canSleep (including rtPWorkHandWaiters == 0)",
		},
		{
			name: "Mutant_WorkerLoopParkFlipsIdlePPolarity",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&\n\t\t\t\t\t(!workerHasIdleP || rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0)",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&\n\t\t\t\t\t(workerHasIdleP || rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0)")
				return model, f
			},
			wantMatch: "canSleep (including rtPWorkHandWaiters == 0)",
		},
		{
			name: "Mutant_WorkerLoopParkUsesOrForHandoff",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&\n\t\t\t\t\t(!workerHasIdleP || rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0)",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 ||\n\t\t\t\t\t(!workerHasIdleP || rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0)")
				return model, f
			},
			wantMatch: "canSleep (including rtPWorkHandWaiters == 0)",
		},
		{
			name: "Mutant_WorkerLoopSpinRunCoroChainOmitsWakingMark",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\t\tif rtRunCoroChain(mp, gp, done) {\n\t\t\t\t\t\tcontinue\n\t\t\t\t\t}\n\t\t\t\t\trtWorkerWakingMarkIfWorker(mp, &workerWaking)\n\t\t\t\t\tcurP = nil",
					"\t\t\t\t\tif rtRunCoroChain(mp, gp, done) {\n\t\t\t\t\t\tcontinue\n\t\t\t\t\t}\n\t\t\t\t\tcurP = nil")
				return model, f
			},
			wantMatch: "rtWorkerLoop must call rtWorkerWakingMarkIfWorker before curP = nil on every !rtRunCoroChain P-loss branch",
		},
		{
			name: "Mutant_WorkerLoopSnapshotsIdlePBeforeParkEnter",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\tvar seq uint32\n\t\tif mp.isMain {",
					"\t\tworkerHasIdleP := rtHasIdlePForWorker()\n\t\tvar seq uint32\n\t\tif mp.isMain {")
				replaceOnce(t, f, "sched_m.go",
					"\t\tworkerHasIdleP := rtHasIdlePForWorker()\n\t\textTimers := !workerHasIdleP",
					"\t\textTimers := !workerHasIdleP")
				return model, f
			},
			wantMatch: "rtWorkerLoop must use workerHasIdleP := rtHasIdlePForWorker() consistently",
		},
		{
			name: "Mutant_WorkerLoopPreNetpollFlipsWaitersPolarity",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\tif !mp.isMain && rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 && rtHasIdleP() {",
					"\t\t\tif !mp.isMain && rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0 && rtHasIdleP() {")
				return model, f
			},
			wantMatch: "rtWorkerLoop must recheck !mp.isMain && rtPWorkHandWaiters != 0 && rtHasIdleP()",
		},
		{
			name: "Mutant_WorkerLoopPreNetpollNegatesWaitersCheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\tif !mp.isMain && rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 && rtHasIdleP() {",
					"\t\t\tif !mp.isMain && !(rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0) && rtHasIdleP() {")
				return model, f
			},
			wantMatch: "rtWorkerLoop must recheck !mp.isMain && rtPWorkHandWaiters != 0 && rtHasIdleP()",
		},
		{
			name: "Mutant_WorkerLoopPreNetpollConditionalRelease",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\trtNetpollReleaseOwner(true)\n\t\t\t\tcontinue",
					"\t\t\t\tif mp == nil {\n\t\t\t\t\trtNetpollReleaseOwner(true)\n\t\t\t\t}\n\t\t\t\tcontinue")
				return model, f
			},
			wantMatch: "call rtNetpollReleaseOwner(true), and continue before rtWorkerNetpollBlock",
		},
		{
			name: "Mutant_LockedMYieldDecrementsLockedMsEarly",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\trtReacquirePFromSyscall(mp)\n\tif counted {\n\t\trtAtomicXadd32(&rtLockedMs, -1)\n\t}",
					"\tif counted {\n\t\trtAtomicXadd32(&rtLockedMs, -1)\n\t}\n\trtReacquirePFromSyscall(mp)")
				return model, f
			},
			wantMatch: "hold rtLockedMs until after rtReacquirePFromSyscall",
		},
		{
			name: "Mutant_AttachPOmitsRunSeqBump",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"\trtAtomicStoreRelaxed32(&mp.preemptRunSeq, rtAtomicLoadRelaxed32(&mp.preemptRunSeq)+1)",
					"")
				return model, f
			},
			wantMatch: "rtAttachP must bump mp.preemptRunSeq",
		},
		{
			name: "Mutant_FairYieldWakeFIFOEarly",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_prelease.go",
					"\treturn rtReleasePCore(mp, pp, true, false, false)",
					"\treturn rtReleasePCore(mp, pp, true, false, true)")
				return model, f
			},
			wantMatch: "rtReleasePDeferWake must return rtReleasePCore(mp, pp, true, false, false) without waking FIFO waiters",
		},
		{
			name: "Mutant_FairYieldReleasePBeforePublishHandoff",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif chooseWorker && rtPWaitBeginWorkerHandoff(mp) {\n\t\trtReleasePDeferWake(mp, pp)",
					"\trtReleasePDeferWake(mp, pp)\n\tif chooseWorker && rtPWaitBeginWorkerHandoff(mp) {")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must publish worker handoff via rtPWaitBeginWorkerHandoff strictly before calling rtReleasePDeferWake",
		},
	}
}
