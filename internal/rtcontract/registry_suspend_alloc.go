package rtcontract

// Explicit semantic contract overrides for suspending runtime functions,
// audited //go:nowritebarrierrec stop boundaries, and write-barrier helpers.
// AllocRoot, SafepointLocal, and SuspendNonSuspendingIndirect are synthesized
// directly from symTable in rtcontract.go.
func init() {
	// Non-nosplit coroutine-split runtime functions (lower-bound MaySuspend).
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendCoroutine},
		"internal/synctest.Run",
		"internal/synctest.inBubble",
		"reflect.chanrecv",
		"reflect.chansend0",
		"reflect.rselect",
		"runtime.gcFinalizerLoop",
		"runtime.gcInvokeFinalizer",
		"runtime.reflectcall",
		"runtime.rtPprofReadProfile",
		"runtime.rtReflectCallDispatch",
		"runtime.rtReflectCallDispatchWide",
		"runtime/pprof.readProfile",
	)

	// Audited //go:nosplit leaf suspend initiators (lower-bound MaySuspend).
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator},
		"runtime.Goexit",
		"runtime.Gosched",
		"runtime.LockOSThread",
		"runtime.chanParkNil",
		"runtime.chanrecv",
		"runtime.chanrecvGo",
		"runtime.chanrecvParkSlow",
		"runtime.chansend",
		"runtime.chansendParkSlow",
		"runtime.coroswitch",
		"runtime.goschedSlow",
		"runtime.goschedSoloTick64",
		"runtime.preemptCheck",
		"runtime.rtNotifyWait",
		"runtime.rtParkCurrent",
		"runtime.rtParkCurrentForever",
		"runtime.rtParkCurrentPoll",
		"runtime.rtParkCurrentYield",
		"runtime.rtPollWait",
		"runtime.rtPublishLeafFrame",
		"runtime.rtReadTrace",
		"runtime.rtSemaAcquire",
		"runtime.rtSignalRecv",
		"runtime.rtSignalWaitUntilIdle",
		"runtime.rtSleepNs",
		"runtime.rtSynctestParkOnFlag",
		"runtime.rtTraceAdvance",
		"runtime.selectParkForever",
		"runtime.selectgo",
		"runtime.selectgoLarge",
		"runtime.selectgoSmall",
	)

	// Audited //go:nosplit wrappers around leaf suspend initiators (lower-bound MaySuspend).
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNoSplitWrapper},
		"internal/poll.runtime_Semacquire",
		"internal/poll.runtime_pollWait",
		"internal/sync.runtime_SemacquireMutex",
		"internal/synctest.Wait",
		"os/signal.signalWaitUntilIdle",
		"os/signal.signal_recv",
		"runtime.ReadTrace",
		"runtime.StopTrace",
		"runtime.rtStopTrace",
		"runtime.rtSynctestNotifyWait",
		"runtime.rtSynctestNotifyWaitImpl",
		"runtime.rtSynctestSemaAcquireWG",
		"runtime.rtSynctestSemaAcquireWGImpl",
		"runtime.rtSynctestSleepNs",
		"runtime.rtSynctestSleepNsImpl",
		"runtime.rtSynctestWait",
		"runtime.rtSynctestWaitExit",
		"runtime.traceAdvance",
		"sync.runtime_Semacquire",
		"sync.runtime_SemacquireMutex",
		"sync.runtime_SemacquireRWMutex",
		"sync.runtime_SemacquireRWMutexR",
		"sync.runtime_SemacquireWaitGroup",
		"sync.runtime_notifyListWait",
		"time.Sleep",
	)

	// Audited //go:nosplit raw ABI trampolines invoking arbitrary user callbacks.
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendRawCallback},
		"runtime.gcCallFinalizerSRetIface",
		"runtime.gcCallFinalizerSRetPtr",
		"runtime.rtReflectMakeFuncCall",
		"runtime.rtWasmCallInvoker4",
		"runtime.rtWasmInvokeReflectCallback",
		"runtime.rtWasmMakeFuncCall",
		"runtime.rtWasmReflectCallInvoke",
	)

	// Raw callback trampolines that also terminate //go:nowritebarrierrec walks.
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendRawCallback, YesWBRecBoundary: true},
		"runtime.rtCallRawFn2",
		"runtime.rtCallRawFn4",
	)

	// Audited boundaries terminating //go:nowritebarrierrec call-graph walks.
	registerRuntimeGroup(
		ContractProfile{YesWBRecBoundary: true},
		"(*runtime.pTimers).siftDownLocked",
		"runtime.ehDrivePanicDeferChild",
		"runtime.ehRaiseFaultVal",
		"runtime.ehRaiseGoexit",
		"runtime.ehRaisePanicVal",
		"runtime.gcScheduleFinalizers",
		"runtime.gcScheduleFinalizersImpl",
		"runtime.rtInvokeOptionalHookWB",
		"runtime.globRunqPush",
		"runtime.globRunqPushBatch",
		"runtime.gopanic",
		"runtime.goready",
		"runtime.goreadyNoWake",
		"runtime.goreadyPair",
		"runtime.pRunqPut",
		"runtime.rtCallCSetenv",
		"runtime.rtCallCUnsetenv",
		"runtime.rtCallCoroFn",
		"runtime.rtCallFuncVal0",
		"runtime.rtCallRawFn0",
		"runtime.rtCallRawFn1",
		"runtime.rtCallResume",
		"runtime.rtCallTimerFunc",
		"runtime.rtOOM",
		"runtime.rtPollDispatchBatchStep",
		"runtime.rtPollFlushGlobBatch",
		"runtime.rtRawCCallCred1",
		"runtime.rtRawCCallCred2",
		"runtime.rtRawCCallCred3",
		"runtime.rtRawCCallCredGroups",
		"runtime.rtRawCCallPtrInt32",
		"runtime.rtRawCCallPtrVoid",
	)

	// Write-barrier implementation entrypoints.
	registerRuntimeGroup(
		ContractProfile{WBHelper: true},
		"runtime.gcWriteBarrier",
		"runtime.gcWriteBarrierRange",
		"runtime.rtAtomicStorePtrWB",
		"runtime.rtAtomicStoreRelaxedPtrWB",
		"runtime.rtMemclrHasPointers",
	)
}
