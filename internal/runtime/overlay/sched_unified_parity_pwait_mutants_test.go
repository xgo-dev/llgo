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
			wantMatch: "rtLockedMYield must use rtReleasePFairYield, refresh paused grants via rtPWaitRefreshGrant, hold rtLockedMs until after rtReacquirePFromSyscall",
		},
		{
			name: "Mutant_LockedMYieldOmitsPreemptClear",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go", "\trtPreemptClearM(mp)\n", "")
				return model, f
			},
			wantMatch: "rtLockedMYield must use rtReleasePFairYield, refresh paused grants via rtPWaitRefreshGrant, hold rtLockedMs until after rtReacquirePFromSyscall, and clear preemption via rtPreemptClearM",
		},
		{
			name: "Mutant_LockedMYieldOmitsRefreshGrant",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go", "\t\trtPWaitRefreshGrant()\n", "")
				return model, f
			},
			wantMatch: "rtLockedMYield must use rtReleasePFairYield, refresh paused grants via rtPWaitRefreshGrant",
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
			wantMatch: "rtReleasePFairYield must alternate rtPReleaseTurn",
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
			wantMatch: "rtReleasePFairYield must alternate rtPReleaseTurn between worker work (runq/netpoll/timers)",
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
			wantMatch: "rtPWaitTryClaimP must call rtAcquireIdleP strictly inside the rtPWaitLock critical section",
		},
		{
			name: "Mutant_TryClaimPOmitsElapsedTimeStallCheck",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\t\tif osNanotime()-rtPWaitGrantSince >= rtPWaitStallNS {\n\t\t\tallowed = true\n\t\t\tpromoted = true\n\t\t}",
					"\t\tallowed = true\n\t\tpromoted = true")
				return model, f
			},
			wantMatch: "rtPWaitTryClaimP must check elapsed time via osNanotime()/rtPWaitGrantSince/rtPWaitStallNS",
		},
		{
			name: "Mutant_WakeOnePWaiterOmitsGrantM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtPWaitGrantM != 0 {\n\t\traw = rtPWaitGrantM\n\t} else if rtPWaitCount > 0 {\n\t\traw = rtPWaitRing[rtPWaitHead]\n\t\trtPWaitRing[rtPWaitHead] = 0\n\t\trtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize\n\t\trtPWaitCount--\n\t\trtPWaitGrantM = raw\n\t\trtPWaitGrantSince = osNanotime()\n\t\trtPWaitPublishActiveLocked()\n\t\tif rtPWaitCount < rtPWaitRingSize && rtPWaitOverflow > 0 {\n\t\t\tadmitOverflow = true\n\t\t}\n\t}",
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
					"\t\trtPWaitGrantM = raw\n\t\trtPWaitGrantSince = osNanotime()\n\t\trtPWaitPublishActiveLocked()",
					"\t\trtPWaitGrantM = raw\n\t\trtPWaitGrantSince = osNanotime()")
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
			name: "Mutant_PostCheckOmitsRollbackRelease",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtAtomicLoadSeq32(&rtPWaitActive) != 0 {\n\t\tneedWake := rtReleasePCommonMode(nil, pp, false, false, false)\n\t\tif rtAtomicLoadSeq32(&rtPWaitActive) != 0 {\n\t\t\trtWakeOnePWaiter()\n\t\t} else if needWake {\n\t\t\trtWakeP()\n\t\t}\n\t\treturn nil\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtAcquireIdlePPostCheck must seq_cst-recheck rtPWaitActive/rtPWorkHandWaiters after CAS, roll back via rtReleasePCommonMode, and re-wake via rtWakeOnePWaiter",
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
			name: "Mutant_WorkerAcquireStealsSoleGrantedP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_pwait.go",
					"\tif rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0 &&\n\t\t(rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 &&\n\t\t!rtHasIdleP() {\n\t\tneedWake := rtReleasePCommonMode(nil, pp, false, false, false)\n\t\tif (rtAtomicLoadSeq32(&rtPWaitActive) & rtPWaitGrantedBit) != 0 {\n\t\t\trtWakeOnePWaiter()\n\t\t} else if needWake {\n\t\t\trtWakeP()\n\t\t}\n\t\treturn nil\n\t}",
					"")
				return model, f
			},
			wantMatch: "rtAcquireIdlePForWorker must refuse/rollback stealing sole idle P from an actively granted FIFO waiter",
		},
	}
}
