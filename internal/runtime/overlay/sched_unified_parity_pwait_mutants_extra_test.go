package overlay_test

import "testing"

func pwaitParityExtraMutants(
	cloneMap func(map[string]string) map[string]string,
	replaceOnce func(*testing.T, map[string]string, string, string, string),
) []schedParityMutant {
	return []schedParityMutant{
		{
			name: "Mutant_WorkerLoopParkFlipsIsMainBranch",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\tif canSleep {\n\t\t\tif mp.isMain {",
					"\t\tif canSleep {\n\t\t\tif !mp.isMain {")
				return model, f
			},
			wantMatch: "canSleep (including rtPWorkHandWaiters == 0)",
		},
		{
			name: "Mutant_WorkerLoopParkUsesRelaxedLoad",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&",
					"\t\t\t\tcanSleep = (rtAtomicLoadRelaxed64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&")
				return model, f
			},
			wantMatch: "canSleep (including rtPWorkHandWaiters == 0)",
		},
		{
			name: "Mutant_WorkerLoopParkUsesWrongMaskLit",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF00000000) == 0 &&")
				return model, f
			},
			wantMatch: "canSleep (including rtPWorkHandWaiters == 0)",
		},
		{
			name: "Mutant_WorkerLoopParkUsesWrongMaskConst",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"import \"unsafe\"\n",
					"import \"unsafe\"\n\nconst rtWorkerParkTokenMask = 0xffffffff00000000\n")
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&",
					"\t\t\t\tcanSleep = (rtAtomicLoad64(&rtWorkerPark)&rtWorkerParkTokenMask) == 0 &&")
				return model, f
			},
			wantMatch: "canSleep (including rtPWorkHandWaiters == 0)",
		},
		{
			name: "Mutant_ExtThreadDestructorFinishNilM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "cgo_ext_thread.go",
					"\trtPWaitFinish(mp, true)\n\trtPWaitEndWorkerHandoff(mp)",
					"\trtPWaitFinish(nil, true)\n\trtPWaitEndWorkerHandoff(mp)")
				return model, f
			},
			wantMatch: "rtExtThreadDestructor must call both rtPWaitFinish and rtPWaitEndWorkerHandoff unconditionally before gcExtMLock.lock()/gcExtMFreeHead",
		},
		{
			name: "Mutant_ExtThreadDestructorFinishFalseChain",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "cgo_ext_thread.go",
					"\trtPWaitFinish(mp, true)\n\trtPWaitEndWorkerHandoff(mp)",
					"\trtPWaitFinish(mp, false)\n\trtPWaitEndWorkerHandoff(mp)")
				return model, f
			},
			wantMatch: "rtExtThreadDestructor must call both rtPWaitFinish and rtPWaitEndWorkerHandoff unconditionally before gcExtMLock.lock()/gcExtMFreeHead",
		},
		{
			name: "Mutant_ExtThreadDestructorEndHandoffNilM",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "cgo_ext_thread.go",
					"\trtPWaitFinish(mp, true)\n\trtPWaitEndWorkerHandoff(mp)",
					"\trtPWaitFinish(mp, true)\n\trtPWaitEndWorkerHandoff(nil)")
				return model, f
			},
			wantMatch: "rtExtThreadDestructor must call both rtPWaitFinish and rtPWaitEndWorkerHandoff unconditionally before gcExtMLock.lock()/gcExtMFreeHead",
		},
		{
			name: "Mutant_WorkerLoopRunCoroChainFlipsPolarity",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\t\tif rtRunCoroChain(mp, gp, done) {\n\t\t\t\t\t\tcontinue\n\t\t\t\t\t}\n\t\t\t\t\trtWorkerWakingMarkIfWorker(mp, &workerWaking)\n\t\t\t\t\tcurP = nil",
					"\t\t\t\t\tif !rtRunCoroChain(mp, gp, done) {\n\t\t\t\t\t\tcontinue\n\t\t\t\t\t}\n\t\t\t\t\trtWorkerWakingMarkIfWorker(mp, &workerWaking)\n\t\t\t\t\tcurP = nil")
				return model, f
			},
			wantMatch: "rtWorkerLoop must call rtWorkerWakingMarkIfWorker before curP = nil on every !rtRunCoroChain P-loss branch",
		},
		{
			name: "Mutant_WorkerLoopRunCoroChainDropsContinue",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_m.go",
					"\t\t\t\t\tif rtRunCoroChain(mp, gp, done) {\n\t\t\t\t\t\tcontinue\n\t\t\t\t\t}\n\t\t\t\t\trtWorkerWakingMarkIfWorker(mp, &workerWaking)\n\t\t\t\t\tcurP = nil",
					"\t\t\t\t\tif rtRunCoroChain(mp, gp, done) {\n\t\t\t\t\t\t_ = gp\n\t\t\t\t\t}\n\t\t\t\t\trtWorkerWakingMarkIfWorker(mp, &workerWaking)\n\t\t\t\t\tcurP = nil")
				return model, f
			},
			wantMatch: "rtWorkerLoop must call rtWorkerWakingMarkIfWorker before curP = nil on every !rtRunCoroChain P-loss branch",
		},
		{
			name: "Mutant_GOMAXPROCSShrinkSkipsForeignSelfP",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\tif self != nil {\n\t\tif sp := (*pState)(rtAtomicLoadPtr(&self.p)); sp != nil && sp.id >= int32(n) {",
					"\tif self != nil && self.id >= 0 {\n\t\tif sp := (*pState)(rtAtomicLoadPtr(&self.p)); sp != nil && sp.id >= int32(n) {")
				return model, f
			},
			wantMatch: "GOMAXPROCS shrink must release self's retired P for any M",
		},
		{
			name: "Mutant_GOMAXPROCSShrinkReleasesSelfPAfterDetach",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\tneedEnsureSelfP := false\n\tif self != nil {\n\t\tif sp := (*pState)(rtAtomicLoadPtr(&self.p)); sp != nil && sp.id >= int32(n) {\n\t\t\trtReleasePIdle(self)\n\t\t\tneedEnsureSelfP = true\n\t\t}\n\t}\n\tdrained := rtShrinkDetachRetiredPsSTW(self, prev, n)",
					"\tdrained := rtShrinkDetachRetiredPsSTW(self, prev, n)\n\tneedEnsureSelfP := false\n\tif self != nil {\n\t\tif sp := (*pState)(rtAtomicLoadPtr(&self.p)); sp != nil && sp.id >= int32(n) {\n\t\t\trtReleasePIdle(self)\n\t\t\tneedEnsureSelfP = true\n\t\t}\n\t}")
				return model, f
			},
			wantMatch: "GOMAXPROCS shrink must release self's retired P for any M",
		},
		{
			name: "Mutant_GOMAXPROCSShrinkReleasesSelfPBeforePublish",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_procs.go",
					"\trtPublishMaxProcs(uint32(n))\n\tneedEnsureSelfP := false\n\tif self != nil {\n\t\tif sp := (*pState)(rtAtomicLoadPtr(&self.p)); sp != nil && sp.id >= int32(n) {\n\t\t\trtReleasePIdle(self)\n\t\t\tneedEnsureSelfP = true\n\t\t}\n\t}",
					"\tneedEnsureSelfP := false\n\tif self != nil {\n\t\tif sp := (*pState)(rtAtomicLoadPtr(&self.p)); sp != nil && sp.id >= int32(n) {\n\t\t\trtReleasePIdle(self)\n\t\t\tneedEnsureSelfP = true\n\t\t}\n\t}\n\trtPublishMaxProcs(uint32(n))")
				return model, f
			},
			wantMatch: "GOMAXPROCS shrink must release self's retired P for any M",
		},
		{
			name: "Mutant_FairYieldCallsSysmonRetake",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif chooseWorker && rtPWaitBeginWorkerHandoff(mp) {\n\t\trtReleasePDeferWake(mp, pp)",
					"\tif chooseWorker && rtPWaitBeginWorkerHandoff(mp) {\n\t\trtReleasePSysmonRetake(mp, pp)")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must release P strictly via rtReleasePDeferWake",
		},
		{
			name: "Mutant_FairYieldWakesFIFOBeforeFence",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tneedWake := rtReleasePDeferWake(mp, pp)\n\trtAtomicFence()",
					"\tneedWake := rtReleasePDeferWake(mp, pp)\n\trtWakeOnePWaiter()\n\trtAtomicFence()")
				return model, f
			},
			wantMatch: "rtReleasePFairYield non-worker path must order rtReleasePDeferWake -> rtAtomicFence -> rtWakeOnePWaiter -> rtWakeP without waking FIFO before fence",
		},
		{
			name: "Mutant_FairYieldReleasePInsideBranchBeforePublish",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif chooseWorker && rtPWaitBeginWorkerHandoff(mp) {\n\t\trtReleasePDeferWake(mp, pp)",
					"\tif chooseWorker {\n\t\trtReleasePDeferWake(mp, pp)\n\t\tif rtPWaitBeginWorkerHandoff(mp) {\n\t\t\t_ = mp\n\t\t}")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must publish worker handoff via rtPWaitBeginWorkerHandoff strictly before calling rtReleasePDeferWake",
		},
		{
			name: "Mutant_RogueDirectReleasePCoreCall",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_mexit.go",
					"\t\trtReleasePDetach(mp, pp)",
					"\t\trtReleasePCore(mp, pp, true, true, true)")
				return model, f
			},
			wantMatch: "sched_mexit.go:rtExitWorkerMPrepare calls or aliases rtReleasePCore outside named policy entrypoints",
		},
		{
			name: "Mutant_SysmonRetakeEnablesWakeOnWork",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_prelease.go",
					"\trtReleasePCore(mp, pp, true, false, true)",
					"\trtReleasePCore(mp, pp, true, true, true)")
				return model, f
			},
			wantMatch: "rtReleasePSysmonRetake must delegate to rtReleasePCore(mp, pp, true, false, true)",
		},
		{
			name: "Mutant_ReleasePToIdleClearsHandoffs",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_prelease.go",
					"\trtReleasePCore(mp, pp, false, false, true)",
					"\trtReleasePCore(mp, pp, true, false, true)")
				return model, f
			},
			wantMatch: "rtReleasePToIdle must delegate to rtReleasePCore(mp, pp, false, false, true)",
		},
		{
			name: "Mutant_ReleasePDetachSkipsWakeOnWork",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_prelease.go",
					"\trtReleasePCore(mp, pp, true, true, true)",
					"\trtReleasePCore(mp, pp, true, false, true)")
				return model, f
			},
			wantMatch: "rtReleasePDetach must delegate to rtReleasePCore(mp, pp, true, true, true)",
		},
		{
			name: "Mutant_RogueReleaseRunningBitCaller",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"\trtReleasePToIdle(mp, pp)",
					"\trtReleaseRunningBitWithGrantRefresh(1, 0, 1)\n\trtReleasePToIdle(mp, pp)")
				return model, f
			},
			wantMatch: "sched_p.go:rtReacquirePFromSyscall calls or aliases rtReleaseRunningBitWithGrantRefresh outside rtReleasePCore/rtShrinkDetachRetiredPsSTW",
		},
		{
			name: "Mutant_ProductionCallsReleasePQuiet",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_p.go",
					"\trtReleasePToIdle(mp, pp)",
					"\trtReleasePQuiet(mp, pp)")
				return model, f
			},
			wantMatch: "sched_p.go:rtReacquirePFromSyscall calls test-only rtReleasePQuiet in production runtime",
		},
		{
			name: "Mutant_ReleasePCoreWakesFIFOUnconditionally",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_prelease.go",
					"\tif wakePWaiters && pid < np {",
					"\tif pid < np {")
				return model, f
			},
			wantMatch: "rtReleasePCore must guard rtWakeOnePWaiter strictly under positive wakePWaiters",
		},
		{
			name: "Mutant_SysmonRetakeCallsReleasePDetach",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_sysmon.go",
					"\t\t\trtReleasePSysmonRetake(mp, pp)",
					"\t\t\trtReleasePDetach(mp, pp)")
				return model, f
			},
			wantMatch: "rtSysmonRetakeOne must release retaken Ps strictly via rtReleasePSysmonRetake",
		},
		{
			name: "Mutant_FairYieldDropsRetiredPRelease",
			mutate: func(t *testing.T, model string, files map[string]string) (string, map[string]string) {
				f := cloneMap(files)
				replaceOnce(t, f, "sched_phandoff.go",
					"\tif pp.id >= rtNumProcs() {\n\t\tif rtReleasePDeferWake(mp, pp) {\n\t\t\trtWakeP()\n\t\t}\n\t\treturn false\n\t}",
					"\tif pp.id >= rtNumProcs() {\n\t\treturn false\n\t}")
				return model, f
			},
			wantMatch: "rtReleasePFairYield must drain and release retired Ps (pp.id >= rtNumProcs()) via if rtReleasePDeferWake(mp, pp) { rtWakeP() }",
		},
	}
}
