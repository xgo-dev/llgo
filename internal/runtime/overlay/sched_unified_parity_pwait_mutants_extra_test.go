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
	}
}
