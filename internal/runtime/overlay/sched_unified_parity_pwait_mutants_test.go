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
				replaceOnce(t, f, "sched_pwait.go",
					"\trtReacquirePFromSyscall(mp)\n\tif counted {\n\t\trtAtomicXadd32(&rtLockedMs, -1)\n\t}",
					"\tif counted {\n\t\trtAtomicXadd32(&rtLockedMs, -1)\n\t}\n\trtReacquirePFromSyscall(mp)")
				return model, f
			},
			wantMatch: "rtLockedMYield must use rtReleasePFairYield, end worker handoff via atomic rtPWaitEndWorkerHandoff, hold rtLockedMs until after rtReacquirePFromSyscall",
		},
		{
			name: "Mutant_LockedMYieldOmitsPreemptClear",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go", "\trtPreemptClearM(mp)\n", "")
				return model, f
			},
			wantMatch: "rtLockedMYield must use rtReleasePFairYield, end worker handoff via atomic rtPWaitEndWorkerHandoff, hold rtLockedMs until after rtReacquirePFromSyscall, and clear preemption via rtPreemptClearM",
		},
		{
			name: "Mutant_LockedMYieldOmitsEndWorkerHandoff",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\trtPWaitEndWorkerHandoff()\n\t\tif rtHasIdleP() && rtAtomicLoadSeq32(&rtPWaiters) > 0 {",
					"\t\trtAtomicXadd32(&rtPWorkHandWaiters, -1)\n\t\tif rtHasIdleP() && rtAtomicLoadSeq32(&rtPWaiters) > 0 {")
				return model, f
			},
			wantMatch: "rtLockedMYield must use rtReleasePFairYield, end worker handoff via atomic rtPWaitEndWorkerHandoff",
		},
		{
			name: "Mutant_EndWorkerHandoffReopensBeforeRefresh",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitLock.lock()\n\tif rtPWaitGrantM != 0 {\n\t\tif rtHasIdleP() {\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantSince = 0\n\t\t}\n\t}\n\trtAtomicXadd32(&rtPWorkHandWaiters, -1)\n\trtPWaitLock.unlock()",
					"\trtPWaitLock.lock()\n\trtAtomicXadd32(&rtPWorkHandWaiters, -1)\n\tif rtPWaitGrantM != 0 {\n\t\trtPWaitGrantSince = osNanotime()\n\t}\n\trtPWaitLock.unlock()")
				return model, f
			},
			wantMatch: "rtPWaitEndWorkerHandoff must refresh rtPWaitGrantSince strictly before decrementing rtPWorkHandWaiters",
		},
		{
			name: "Mutant_ReleasePFairYieldOmitsAlternation",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\tturn := rtAtomicXadd32(&rtPReleaseTurn, 1)\n\t\tchooseWorker = (turn & 1) == 1",
					"\t\tchooseWorker = false")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must bracket worker turns with rtPWaitBeginWorkerHandoff/rtPWaitEndWorkerHandoff and alternate rtPReleaseTurn",
		},
		{
			name: "Mutant_ReleasePFairYieldOmitsBeginWorkerHandoff",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go", "\t\trtPWaitBeginWorkerHandoff()\n", "")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must bracket worker turns with rtPWaitBeginWorkerHandoff/rtPWaitEndWorkerHandoff",
		},
		{
			name: "Mutant_ReleasePFairYieldIgnoresTimerNetpoll",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif !hasWorkerWork && rtPollWaiterCount() > 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {\n\t\thasWorkerWork = true\n\t}\n\tif !hasWorkerWork && rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {\n\t\tif next := rtNextTimerDeadlinePeekNs(); next > 0 && next <= osNanotime() {\n\t\t\thasWorkerWork = true\n\t\t} else if rtAtomicLoadSeq32(&rtTimedParkers) == 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {\n\t\t\thasWorkerWork = true\n\t\t}\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must bracket worker turns with rtPWaitBeginWorkerHandoff/rtPWaitEndWorkerHandoff and alternate rtPReleaseTurn between worker work (runq/netpoll/timers)",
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
			name: "Mutant_ReleasePOmitsBeganIdleGrantRefresh",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"\tvalid := rtValidPMask(np)\n\toldRunning := rtAtomicAnd64Old(&rtRunningPMask, ^bit)\n\tif pid < np && (oldRunning&valid) == valid && (rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 {\n\t\trtPWaitRefreshGrant()\n\t}",
					"\trtAtomicAnd64(&rtRunningPMask, ^bit)")
				return model, f
			},
			wantMatch: "rtReleasePCommonMode must detect 0->1 idle-P transitions via rtAtomicAnd64Old and refresh active grant via rtPWaitRefreshGrant",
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
			wantMatch: "rtPWaitPublishActiveLocked must indivisibly pack (rtPWaitGrantedBit | (rtPWaitCount + rtPWaitOverflow)) into rtPWaitActive via strictly ONE rtAtomicStoreSeq32",
		},
		{
			name: "Mutant_TryClaimPReleasesLockBeforeAcquireP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tgot := rtAcquireIdleP(prefer)",
					"\trtPWaitLock.unlock()\n\tgot := rtAcquireIdleP(prefer)")
				replaceOnce(t, f, "sched_pwait.go",
					"\trtPWaitPublishActiveLocked()\n\trtPWaitLock.unlock()\n\tif nextRaw != 0 {",
					"\trtPWaitPublishActiveLocked()\n\tif nextRaw != 0 {")
				return model, f
			},
			wantMatch: "rtPWaitTryClaimP must recheck rtPWorkHandWaiters inside rtPWaitLock and hold rtPWaitLock continuously across all control-flow paths into rtAcquireIdleP",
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
			wantMatch: "rtPWaitTryClaimP must recheck rtPWorkHandWaiters inside rtPWaitLock and hold rtPWaitLock continuously across all control-flow paths into rtAcquireIdleP",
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
			wantMatch: "rtPWaitTryClaimP must recheck rtPWorkHandWaiters inside rtPWaitLock",
		},
		{
			name: "Mutant_TryClaimPOmitsElapsedTimeStallCheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\t} else if osNanotime()-rtPWaitGrantSince >= rtPWaitStallNS {\n\t\t\tallowed = true\n\t\t\tpromoted = true\n\t\t}",
					"\t\t} else {\n\t\t\tallowed = true\n\t\t\tpromoted = true\n\t\t}")
				return model, f
			},
			wantMatch: "rtPWaitTryClaimP must check elapsed time via osNanotime()/rtPWaitGrantSince/rtPWaitStallNS",
		},
		{
			name: "Mutant_WakeOnePWaiterOmitsGrantM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtPWaitGrantM != 0 {\n\t\traw = rtPWaitGrantM\n\t\tif rtPWaitGrantSince == 0 && rtHasIdleP() {\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t}\n\t} else if rtPWaitCount > 0 {\n\t\traw = rtPWaitRing[rtPWaitHead]\n\t\trtPWaitRing[rtPWaitHead] = 0\n\t\trtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize\n\t\trtPWaitCount--\n\t\trtPWaitGrantM = raw\n\t\tif rtHasIdleP() {\n\t\t\trtPWaitGrantSince = osNanotime()\n\t\t} else {\n\t\t\trtPWaitGrantSince = 0\n\t\t}\n\t\trtPWaitPublishActiveLocked()\n\t\tif rtPWaitCount < rtPWaitRingSize && rtPWaitOverflow > 0 {\n\t\t\tadmitOverflow = true\n\t\t}\n\t}",
					"\tif rtPWaitCount > 0 {\n\t\traw = rtPWaitRing[rtPWaitHead]\n\t\trtPWaitRing[rtPWaitHead] = 0\n\t\trtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize\n\t\trtPWaitCount--\n\t}")
				return model, f
			},
			wantMatch: "rtWakeOnePWaiter must maintain single wake-to-claim grant rtPWaitGrantM",
		},
		{
			name: "Mutant_WakeOnePWaiterOmitsIndivisiblePublishActive",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\trtPWaitPublishActiveLocked()\n\t\tif rtPWaitCount < rtPWaitRingSize && rtPWaitOverflow > 0 {",
					"\t\tif rtPWaitCount < rtPWaitRingSize && rtPWaitOverflow > 0 {")
				return model, f
			},
			wantMatch: "rtWakeOnePWaiter must maintain single wake-to-claim grant rtPWaitGrantM/rtPWaitGrantSince and publish packed rtPWaitActive indivisibly",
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
				replaceOnce(t, f, "sched_pwait.go",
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
				replaceOnce(t, f, "sched_pwait.go",
					"\tneedWake := rtReleasePCommonMode(nil, pp, false, false, false)\n\trtAtomicFence()\n\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\trtWakeP()\n\t} else if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {\n\t\trtWakeOnePWaiter()\n\t} else if needWake {\n\t\trtWakeP()\n\t}",
					"\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\trtWakeP()\n\t}\n\trtReleasePCommonMode(nil, pp, false, false, false)")
				return model, f
			},
			wantMatch: "rtAcquireIdlePPostCheck must publish rollback via rtReleasePCommonMode strictly before re-checking rtPWorkHandWaiters/rtPWaitActive",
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
				replaceOnce(t, f, "sched_m.go", "rtHasIdlePForWorker()", "rtHasIdleP()")
				replaceOnce(t, f, "sched_m.go", "rtHasIdlePForWorker()", "rtHasIdleP()")
				return model, f
			},
			wantMatch: "rtWorkerLoop must check rtHasIdlePForWorker so workers park when sole idle P is reserved for a FIFO grantee",
		},
		{
			name: "Mutant_WorkerAcquireStealsSoleGrantedP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0 &&\n\t\t(rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 &&\n\t\t!rtHasIdleP() {\n\t\tneedWake := rtReleasePCommonMode(nil, pp, false, false, false)\n\t\trtAtomicFence()\n\t\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\t\trtWakeP()\n\t\t} else if (rtAtomicLoadSeq32(&rtPWaitActive) & rtPWaitGrantedBit) != 0 {\n\t\t\trtWakeOnePWaiter()\n\t\t} else if needWake {\n\t\t\trtWakeP()\n\t\t}\n\t\treturn nil\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must refuse/rollback stealing sole idle P from an actively granted FIFO waiter",
		},
		{
			name: "Mutant_WorkerAcquireOmitsHandoffAck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {\n\t\trtAtomicXadd32(&rtPWaitersSeq, 1)\n\t\tif rtSchedStatsOn {\n\t\t\trtSchedStatIncFutexWake()\n\t\t}\n\t\tosFutexWake(&rtPWaitersSeq, 2)\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must refuse/rollback stealing sole idle P from an actively granted FIFO waiter and acknowledge rtPWorkHandWaiters strictly after commit",
		},
	}
}
