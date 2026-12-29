package rtcontract

// Closed-world contracts for suspending, allocating, local-safepoint, panic/trap, and write-barrier runtime functions.
func init() {
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendCoroutine, Alloc: AllocMay, Safepoint: SafepointMay, Panic: PanicMay},
		"internal/synctest.Run",
		"internal/synctest.inBubble",
		"reflect.chanrecv",
		"reflect.chansend0",
		"reflect.rselect",
		"runtime.gcFinalizerLoop",
		"runtime.gcInvokeFinalizer",
		"runtime.reflectcall",
		"runtime.rtReflectCallDispatch",
		"runtime.rtWasmInvokeReflectCallback",
		"runtime.rtWasmMakeFuncCall",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator, Safepoint: SafepointMay, Panic: PanicAuditedNoUnwind, Inline: InlineCold, Boundary: BoundaryNoSplit},
		"runtime.preemptCheck",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator, Safepoint: SafepointMay, Panic: PanicAuditedNoUnwind, Boundary: BoundaryNoSplit},
		"runtime.chanrecvGo",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator, Safepoint: SafepointMay, Panic: PanicDirect, Boundary: BoundaryNoSplit | BoundaryNeedsUnwindTable},
		"runtime.Goexit",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator, Safepoint: SafepointMay, Panic: PanicMay, Boundary: BoundaryNoSplit},
		"runtime.LockOSThread",
		"runtime.chanrecv",
		"runtime.chansend",
		"runtime.coroswitch",
		"runtime.rtNotifyWait",
		"runtime.rtPollWait",
		"runtime.rtReadTrace",
		"runtime.rtSignalRecv",
		"runtime.rtSignalWaitUntilIdle",
		"runtime.rtSleepNs",
		"runtime.rtSynctestParkOnFlag",
		"runtime.rtTraceAdvance",
		"runtime.selectgo",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator, Safepoint: SafepointMay, Panic: PanicMay, Inline: InlineNever, Boundary: BoundaryNoSplit},
		"runtime.chanParkNil",
		"runtime.chanrecvParkSlow",
		"runtime.chansendParkSlow",
		"runtime.goschedSlow",
		"runtime.selectParkForever",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator, Safepoint: SafepointMay, Panic: PanicMay, MemEffect: MemMutatorWB, Boundary: BoundaryNoSplit},
		"runtime.rtSemaAcquire",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator, Safepoint: SafepointMay, Panic: PanicMay, MemEffect: MemMutatorWB, Inline: InlineNever, Boundary: BoundaryNoSplit},
		"runtime.selectgoLarge",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator, Safepoint: SafepointMay, Panic: PanicMay, MemEffect: MemNoWB, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier},
		"runtime.Gosched",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator, Safepoint: SafepointMay, Panic: PanicMay, MemEffect: MemNoWB, Inline: InlineNever, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier},
		"runtime.goschedSoloTick64",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendLeafInitiator, Safepoint: SafepointMay, Boundary: BoundaryNoSplit},
		"runtime.rtPublishLeafFrame",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNoSplitWrapper, Safepoint: SafepointMay, Panic: PanicMay, Boundary: BoundaryNoSplit},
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
		"runtime.rtSynctestSemaAcquireWG",
		"runtime.rtSynctestSleepNs",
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
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNoSplitWrapper, Safepoint: SafepointMay, Panic: PanicMay, Inline: InlineNever, Boundary: BoundaryNoSplit},
		"runtime.selectgoSmall",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Alloc: AllocMay, Safepoint: SafepointMay, Panic: PanicAuditedNoUnwind, Intrinsic: IntrinsicClassNoAllocMapsLookup},
		"runtime.mapaccess1_fast32",
		"runtime.mapaccess1_fast64",
		"runtime.mapaccess1_faststr",
		"runtime.mapaccess2_fast32",
		"runtime.mapaccess2_fast64",
		"runtime.mapaccess2_faststr",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Alloc: AllocMay, Safepoint: SafepointMay, Panic: PanicMay},
		"runtime.asmcgocall",
		"runtime.rtReflectCallNativeC",
		"runtime.fsKeyEqual",
		"runtime.ifaceEq",
		"runtime.ifaceHashValue",
		"runtime.libcCall",
		"runtime.mapaccess1",
		"runtime.mapaccess2",
		"runtime.mapassign",
		"runtime.mapassign_fast32",
		"runtime.mapassign_fast64",
		"runtime.mapassign_faststr",
		"runtime.mapclear",
		"runtime.mapdelete",
		"runtime.mapdelete_fast32",
		"runtime.mapdelete_fast64",
		"runtime.mapdelete_faststr",
		"runtime.rtTypeHash",
		"syscall.cgocaller",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Safepoint: SafepointLocal, Panic: PanicDirect, Boundary: BoundaryNoSplit | BoundaryYesWriteBarrierRec},
		"runtime.ehDrivePanicDeferChild",
		"runtime.rtCallCoroFn",
		"runtime.rtCallFuncVal0",
		"runtime.rtCallRawFn0",
		"runtime.rtCallRawFn1",
		"runtime.rtCallResume",
		"runtime.rtCallTimerFunc",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Safepoint: SafepointLocal, Panic: PanicDirect, MemEffect: MemNoWB, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier},
		"runtime.rtTimersPoll",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Safepoint: SafepointLocal, Panic: PanicDirect, MemEffect: MemNoWB, Inline: InlineNever, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier},
		"runtime.rtCoroRunInitial",
		"runtime.rtCoroRunResume",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Safepoint: SafepointLocal, Panic: PanicDirect, Inline: InlineNever, Boundary: BoundaryNoSplit},
		"runtime.rtReflectMakeFuncResume",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Safepoint: SafepointLocal, Panic: PanicMay, Boundary: BoundaryNoSplit},
		"runtime.gcCollect",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Safepoint: SafepointMay, Panic: PanicMay, Boundary: BoundaryNoSplit},
		"runtime.rtLinuxChainOldHandler",
		"runtime.winSyscallCallN",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Safepoint: SafepointMay, Panic: PanicMay},
		"runtime.rtReadGodebugMetric",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Safepoint: SafepointMay, Panic: PanicMay, MemEffect: MemNoWB, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier | BoundaryNoWriteBarrierRec},
		"runtime.gcCollectImpl",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Safepoint: SafepointMay, Boundary: BoundaryNoSplit},
		"crypto/x509/internal/macos.syscall",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Panic: PanicMay},
		"runtime.godebugNotify",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Boundary: BoundaryNoSplit},
		"runtime.rtDarwinChainOldHandler",
		"runtime.winRawVoidCall2",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, MemEffect: MemNoWB, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier | BoundaryNoWriteBarrierRec},
		"runtime.darwinRawCall9",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendNonSuspendingIndirect, Inline: InlineNever, MemEffect: MemNoWB, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier | BoundaryNoWriteBarrierRec},
		"runtime.vdsoCallClockGettime",
		"runtime.vdsoCallGetrandom",
	)
	registerRuntimeGroup(
		ContractProfile{Alloc: AllocMay, Safepoint: SafepointLocal, Panic: PanicMay},
		"runtime.SetFinalizer",
	)
	registerRuntimeGroup(
		ContractProfile{Alloc: AllocMay, Safepoint: SafepointMay, Panic: PanicMay, Inline: InlineNever, Boundary: BoundaryNeedsUnwindTable},
		"runtime.Caller",
		"runtime.Callers",
		"runtime.Stack",
	)
	registerRuntimeGroup(
		ContractProfile{Alloc: AllocMay, Safepoint: SafepointMay, Panic: PanicNoReturn, Inline: InlineCold},
		"internal/sync.fatal",
		"internal/sync.throw",
		"runtime.rtPanicTypeAssertion",
		"runtime.rtRuntimeErrorPanic",
		"sync.fatal",
		"sync.throw",
	)
	registerRuntimeGroup(
		ContractProfile{Alloc: AllocMay, Safepoint: SafepointMay, Panic: PanicPrePopTrap, Inline: InlineCold, Boundary: BoundaryYesWriteBarrierRec | BoundaryNeedsUnwindTable},
		"runtime.gopanic",
	)
	registerRuntimeGroup(
		ContractProfile{Alloc: AllocMay, Safepoint: SafepointMay, Escape: EscapeNoHeapArgTrap, Panic: PanicPrePopTrap, Inline: InlineCold},
		"runtime.checkBounds",
		"runtime.checkNil",
		"runtime.checkSliceBounds",
		"runtime.panicAssert",
		"runtime.panicBoundsCode",
		"runtime.panicSliceConvert",
		"runtime.panicdivide",
		"runtime.panicshift",
		"runtime.panicunsafeslicelen",
		"runtime.panicunsafeslicenilptr",
		"runtime.panicunsafestringlen",
		"runtime.panicunsafestringnilptr",
		"runtime.rtPanicWrap",
		"runtime.rtRangeFuncPanic",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointLocal, Panic: PanicAuditedNoUnwind, MemEffect: MemNoWB, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier},
		"runtime.entersyscall",
		"runtime.exitsyscall",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointLocal, Panic: PanicMay, Boundary: BoundaryNoSplit},
		"runtime.gcAddCleanup",
		"runtime.gcBeforeFork",
		"runtime.rtRunGC",
		"syscall.runtime_BeforeFork",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointLocal, Panic: PanicMay},
		"runtime.GC",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointLocal, Panic: PanicMay, MemEffect: MemNoWB, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier},
		"runtime.entersyscallblock",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointLocal, Panic: PanicMay, MemEffect: MemNoWB, Inline: InlineNever, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier | BoundaryNoWriteBarrierRec},
		"runtime.gcSTWPark",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicAuditedNoUnwind, MemEffect: MemWBHelper, Inline: InlineNever, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier | BoundaryNoWriteBarrierRec},
		"runtime.gcWriteBarrier",
		"runtime.gcWriteBarrierRange",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicDirect, Boundary: BoundaryExternC | BoundaryNonBlocking | BoundaryNoTLS},
		"_Unwind_ForcedUnwind",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicDirect, Boundary: BoundaryNoSplit | BoundaryYesWriteBarrierRec | BoundaryNeedsUnwindTable},
		"runtime.ehRaiseGoexit",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicDirect, Inline: InlineNever, Boundary: BoundaryNoSplit},
		"_Unwind_Resume",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicDirect, Inline: InlineNever, Boundary: BoundaryNoSplit | BoundaryYesWriteBarrierRec | BoundaryNeedsUnwindTable},
		"runtime.ehRaisePanicVal",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicMay, Boundary: BoundaryNoSplit | BoundaryYesWriteBarrierRec},
		"runtime.gcScheduleFinalizers",
		"runtime.goready",
		"runtime.goreadyNoWake",
		"runtime.goreadyPair",
		"runtime.rtOOM",
		"runtime.rtPollDispatchBatchStep",
		"runtime.rtPollFlushGlobBatch",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicMay, Inline: InlineNever, Boundary: BoundaryNoSplit | BoundaryYesWriteBarrierRec},
		"runtime.ehRaiseFaultVal",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicMay, MemEffect: MemMutatorWB, Boundary: BoundaryNoSplit},
		"(*runtime.pTimers).adjustLocked",
		"(*runtime.waitq).enqueue",
		"(*runtime.waitq).remove",
		"runtime.acquireSudog",
		"runtime.claimSudog",
		"runtime.rtSemaRelease",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicMay, MemEffect: MemMutatorWB, Inline: InlineNever, Boundary: BoundaryNoSplit},
		"(*runtime.waitq).dequeueSlow",
		"runtime.releaseSudogPool",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicMay, MemEffect: MemNoWB, Boundary: BoundaryNoSplit | BoundaryNoWriteBarrier | BoundaryNoWriteBarrierRec | BoundaryYesWriteBarrierRec},
		"runtime.globRunqPush",
		"runtime.globRunqPushBatch",
		"runtime.pRunqPut",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicMay, MemEffect: MemWBHelper, Boundary: BoundaryNoSplit},
		"runtime.rtAtomicStorePtrWB",
		"runtime.rtAtomicStoreRelaxedPtrWB",
		"runtime.rtMemclrHasPointers",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicPrePopTrap, Inline: InlineCold},
		"internal/runtime/maps.fatal",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Escape: EscapeNoEscape, Panic: PanicDirect, Boundary: BoundaryExternC | BoundaryNonBlocking | BoundaryNoTLS},
		"_Unwind_Backtrace",
	)
	registerRuntimeGroup(
		ContractProfile{Panic: PanicDirect, Inline: InlineNever, Boundary: BoundaryNoSplit | BoundaryNeedsUnwindTable},
		"runtime.ehBacktrace",
		"runtime.ehBacktraceWithFP",
	)
	registerRuntimeGroup(
		ContractProfile{Boundary: BoundaryNoSplit | BoundaryYesWriteBarrierRec},
		"(*runtime.pTimers).siftDownLocked",
	)
	registerRuntimeGroup(
		ContractProfile{MemEffect: MemMutatorWB, Boundary: BoundaryNoSplit},
		"(*runtime.pTimers).addHeapLocked",
		"(*runtime.pTimers).deleteMinLocked",
		"(*runtime.pTimers).siftUpLocked",
	)
	registerRuntimeGroup(
		ContractProfile{MemEffect: MemPure, Inline: InlineNever, Intrinsic: IntrinsicClassPureLeaf, Boundary: BoundaryNoSplit | BoundaryYesWriteBarrierRec},
		"runtime.rtCallCSetenv",
		"runtime.rtCallCUnsetenv",
		"runtime.rtRawCCallCred1",
		"runtime.rtRawCCallCred2",
		"runtime.rtRawCCallCred3",
		"runtime.rtRawCCallCredGroups",
	)
	registerRuntimeGroup(
		ContractProfile{Safepoint: SafepointMay, Panic: PanicMay, Inline: InlineNever, Boundary: BoundaryNoSplit | BoundaryYesWriteBarrierRec},
		"runtime.rtRawCCallPtrInt32",
		"runtime.rtRawCCallPtrVoid",
	)
	registerRuntimeGroup(
		ContractProfile{Alloc: AllocMay, Safepoint: SafepointMay, Panic: PanicMay},
		"runtime.rtRecordReflectFuncLayout",
	)
	registerRuntimeGroup(
		ContractProfile{Alloc: AllocRoot, Safepoint: SafepointLocal, Panic: PanicAuditedNoUnwind, Boundary: BoundaryNoSplit},
		"runtime.gcAlloc",
		"runtime.gcAllocNoScan",
	)
	registerRuntimeGroup(
		ContractProfile{Alloc: AllocRoot, Safepoint: SafepointMay, Panic: PanicAuditedNoUnwind},
		"runtime.makeClosure",
	)
	registerRuntimeGroup(
		ContractProfile{Alloc: AllocRoot, Safepoint: SafepointMay, Panic: PanicMay},
		"internal/runtime/maps.newarray",
		"internal/runtime/maps.newobject",
		"runtime.growslice",
		"runtime.growsliceNoScan",
		"runtime.makemap",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendRawCallback, Alloc: AllocMay, Safepoint: SafepointMay, Panic: PanicMay, Boundary: BoundaryNoSplit | BoundaryYesWriteBarrierRec},
		"runtime.rtCallRawFn2",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendRawCallback, Alloc: AllocMay, Safepoint: SafepointMay, Panic: PanicMay, Inline: InlineNever, Boundary: BoundaryNoSplit | BoundaryYesWriteBarrierRec},
		"runtime.rtCallRawFn4",
	)
	registerRuntimeGroup(
		ContractProfile{Suspend: SuspendRawCallback, Alloc: AllocMay, Safepoint: SafepointMay, Panic: PanicMay, Inline: InlineNever, Boundary: BoundaryNoSplit},
		"runtime.gcCallFinalizerSRetIface",
		"runtime.gcCallFinalizerSRetPtr",
		"runtime.rtReflectMakeFuncCall",
	)
}
