package lir

import "strings"

const runtimeAffinityGroupCount = 5

// shardBucketForUnit assigns an ordinary sharding unit to a deterministic
// bucket in [0, k). For package "runtime", co-called hot subsystems
// (channels/select/mutex, scheduler/coro/runq, GC/allocator, netpoll/timers,
// and maps/slices/strings/hashing) map to fixed affinity buckets so LLVM -O2
// can inline intra-subsystem calls while keeping shard sizes balanced and L3
// shard content hashes independent of unrelated edits.
func shardBucketForUnit(cguID, baseSym string, k int) int {
	if k <= 1 {
		return 0
	}
	if cguID == "runtime" {
		if g, ok := runtimeAffinityGroup(baseSym); ok {
			return g % k
		}
		if k > runtimeAffinityGroupCount {
			return runtimeAffinityGroupCount + int(fnv64a(baseSym)%uint64(k-runtimeAffinityGroupCount))
		}
	}
	return int(fnv64a(baseSym) % uint64(k))
}

func runtimeAffinityGroup(sym string) (int, bool) {
	if rest, ok := strings.CutPrefix(sym, "(*runtime."); ok {
		if strings.HasPrefix(rest, "rtMutex).") || strings.HasPrefix(rest, "waitq).") {
			return 0, true
		}
		return 0, false
	}
	name, ok := strings.CutPrefix(sym, "runtime.")
	if !ok {
		return 0, false
	}
	if rest, ok := strings.CutPrefix(name, "(*"); ok {
		if strings.HasPrefix(rest, "rtMutex).") || strings.HasPrefix(rest, "waitq).") {
			return 0, true
		}
		return 0, false
	}

	switch {
	case isRuntimeChanSyncSym(name):
		return 0, true
	case isRuntimeSchedSym(name):
		return 1, true
	case isRuntimeGCSym(name):
		return 2, true
	case isRuntimePollTimerSym(name):
		return 3, true
	case isRuntimeContainerAlgSym(name):
		return 4, true
	default:
		return 0, false
	}
}

func isRuntimeChanSyncSym(name string) bool {
	switch name {
	case "makechan", "closechan", "leafSelectResume", "leafSemaResume", "leafNotifyResume",
		"releaseInlineLeaf", "initInlineSudog", "initInlineLeafFrame", "initInlineSemaLeaf",
		"initInlineSelectLeaf", "rtChanCurG", "claimSudog", "completeSudog", "sudogCompleted",
		"acquireSudog", "semaBucket", "rtCanSemaAcquire", "rtSyncCanSpin", "rtSyncDoSpin":
		return true
	}
	return strings.HasPrefix(name, "chan") ||
		strings.HasPrefix(name, "select") ||
		strings.HasPrefix(name, "leafChan") ||
		strings.HasPrefix(name, "releaseSudog") ||
		strings.HasPrefix(name, "rtSema") ||
		strings.HasPrefix(name, "rtNotify") ||
		strings.HasPrefix(name, "syncSem") ||
		strings.HasPrefix(name, "internalSyncSem") ||
		strings.HasPrefix(name, "syncNotify")
}

func isRuntimeSchedSym(name string) bool {
	switch name {
	case "Gosched", "Goexit", "rtMaybeStepNewG", "rtPublishLeafFrame", "rtFreeCoroChain",
		"coroSuspend", "coroswitch", "newcoro", "tlsPtr", "rtCurTLS", "rtCurrentM",
		"rtCurrentG", "rtCanSuspend", "rtCommitParkedG", "rtMainWaitFlag", "rtRunMain",
		"rtFinishMainG", "rtCallFuncVal0", "rtResumeCodePtr", "rtResolveResumeFV",
		"rtAdvanceCursor", "rtRethrowChildResume", "rtPopResumableAncestor", "rtClearRetBuf",
		"cframeRetSizeFromFlags", "rtAllocG", "rtFreeG", "rtFinishG", "rtResetGInlineFields",
		"rtNextGoid", "rtIncNumG", "rtDecNumG", "rtLiveGoroutines", "rtHasMultipleGoroutines",
		"rtAcquireIdleP", "rtTryAcquirePSlot", "rtAttachP", "rtReacquirePFromSyscall",
		"rtHasIdleP", "rtIdlePCount", "rtNumProcs", "rtValidPMask", "rtStopSpinning",
		"entersyscall", "exitsyscall", "leafYieldResume", "leafCoroSwitchResume",
		"leafLockOSThreadResume":
		return true
	}
	if strings.HasPrefix(name, "rtWake") && !strings.HasPrefix(name, "rtWakeExt") {
		return true
	}
	return strings.HasPrefix(name, "rtStep") ||
		strings.HasPrefix(name, "rtSchedule") ||
		strings.HasPrefix(name, "rtFindRunnable") ||
		strings.HasPrefix(name, "goready") ||
		strings.HasPrefix(name, "gopark") ||
		strings.HasPrefix(name, "rtPark") ||
		strings.HasPrefix(name, "newproc") ||
		strings.HasPrefix(name, "pRunq") ||
		strings.HasPrefix(name, "runq") ||
		strings.HasPrefix(name, "globRunq") ||
		strings.HasPrefix(name, "rtFastrand") ||
		strings.HasPrefix(name, "rtSyncProcPin") ||
		strings.HasPrefix(name, "rtSyncProcUnpin") ||
		strings.HasPrefix(name, "rtCallResume") ||
		strings.HasPrefix(name, "rtCallCoro") ||
		strings.HasPrefix(name, "rtCallRawFn") ||
		strings.HasPrefix(name, "rtCompletedChildResume") ||
		strings.HasPrefix(name, "rtReleaseP") ||
		strings.HasPrefix(name, "rtEnsureP") ||
		strings.HasPrefix(name, "rtEnableMultiM") ||
		strings.HasPrefix(name, "rtSpawnWorkerM") ||
		strings.HasPrefix(name, "rtWorker") ||
		strings.HasPrefix(name, "rtLocked")
}

func isRuntimeGCSym(name string) bool {
	switch name {
	case "GC", "rtAllocZeroed", "newobject", "newarray", "mallocgc", "makeClosure":
		return true
	}
	return strings.HasPrefix(name, "gc") ||
		strings.HasPrefix(name, "rtGC") ||
		strings.HasPrefix(name, "cframe") ||
		strings.HasPrefix(name, "coroPool")
}

func isRuntimePollTimerSym(name string) bool {
	switch name {
	case "rtNextTimerDeadlineNs", "rtTimersPoll", "rtCallTimerFunc",
		"leafSleepResume", "rtSleepNs", "leafPollWaitResume", "darwinEvScratch":
		return true
	}
	return strings.HasPrefix(name, "rtTimer") ||
		strings.HasPrefix(name, "time") ||
		strings.HasPrefix(name, "rtPoll") ||
		strings.HasPrefix(name, "netpoll") ||
		strings.HasPrefix(name, "poll") ||
		strings.HasPrefix(name, "rtExt") ||
		strings.HasPrefix(name, "rtWakeExt") ||
		strings.HasPrefix(name, "rtSysmon")
}

func isRuntimeContainerAlgSym(name string) bool {
	switch name {
	case "initMapAlg", "cloneSwissMap", "concatstrings", "cmpstring", "intstring",
		"rtDecodeRune", "memequal", "strhash", "indexByte", "ifaceEq", "interhash",
		"nilinterhash", "f32hash", "f64hash", "c64hash", "c128hash", "rtTypeHash",
		"ifaceHashValue":
		return true
	}
	return strings.HasPrefix(name, "map") ||
		strings.HasPrefix(name, "makemap") ||
		strings.HasPrefix(name, "ensureMapsAlgInit") ||
		strings.HasPrefix(name, "rtMaps") ||
		strings.HasPrefix(name, "makeslice") ||
		strings.HasPrefix(name, "growslice") ||
		strings.HasPrefix(name, "slice") ||
		strings.HasPrefix(name, "stringto") ||
		strings.HasPrefix(name, "decoderune") ||
		strings.HasPrefix(name, "strequal") ||
		strings.HasPrefix(name, "memhash") ||
		strings.HasPrefix(name, "interequal") ||
		strings.HasPrefix(name, "nilinterequal") ||
		strings.HasPrefix(name, "rtHash")
}
