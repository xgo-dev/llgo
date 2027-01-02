// Package rtcontract centralizes compiler-to-runtime symbol contracts and
// target-aware hardware intrinsic availability so GoIR summary construction,
// inlining, and lowering share a single source of truth without drift.
package rtcontract

import "slices"

// SymAttr is a bitmask of compiler-known runtime and stdlib symbol contracts.
type SymAttr uint32

const (
	// AttrNoPanic marks runtime/stdlib helpers proven never to panic or unwind
	// via DWARF exception handling (audited by TestFormalNoUnwindRuntimeAudit).
	AttrNoPanic SymAttr = 1 << iota

	// AttrDirectPanic marks runtime/libunwind entrypoints that directly initiate
	// a Go panic, Goexit, or DWARF unwind.
	AttrDirectPanic

	// AttrNoSafepoint marks runtime helpers that never allocate, trigger GC,
	// or execute user Go code (not a GC safepoint).
	AttrNoSafepoint

	// AttrLocalSafepoint marks runtime helpers that are GC safepoints even when
	// declared or before IPA call-graph closure.
	AttrLocalSafepoint

	// AttrReadOnly marks external/defined helpers whose memory effect is
	// read-only (LLVM memory(read)) and non-unwinding.
	AttrReadOnly

	// AttrNoReturn marks non-returning panic/fatal trap functions on targets
	// where osExit does not return.
	AttrNoReturn

	// AttrCold marks cold runtime check, trap, or preemption helpers.
	AttrCold

	// AttrNoHeapArgTrap marks non-returning runtime trap calls whose arguments
	// carry zero live Go-heap pointers, allowing a non-deferring caller to pop
	// its GC shadow frame immediately before calling the trap.
	AttrNoHeapArgTrap

	// AttrPrePopTrap marks non-returning traps/panics (including runtime.gopanic
	// and internal/runtime/maps.fatal) that a non-deferring caller can invoke
	// after popping its own shadow frame.
	AttrPrePopTrap

	// AttrAlloc marks runtime heap allocation entrypoints.
	AttrAlloc

	// AttrNoAllocMapsLookup marks read-only SwissMap fast lookup helpers that
	// skip GC shadow-stack setup when proven allocation-free.
	AttrNoAllocMapsLookup

	// AttrNonSuspendingIndirect marks runtime-internal functions whose
	// OpCallIndirect sites only invoke non-suspending compiler/runtime hooks.
	AttrNonSuspendingIndirect

	// AttrNeedsUnwindTable marks runtime stack-walking entrypoints that must
	// never be tagged AttrNoUnwind.
	AttrNeedsUnwindTable

	// AttrLowerIntrinsic marks stdlib/runtime symbols lowered directly to
	// target-baseline hardware/LLVM intrinsics or bitcasts during lowering.
	AttrLowerIntrinsic

	// AttrCrossPkgInline marks tiny, audited, non-suspending runtime helpers
	// eligible for selective cross-package inlining into caller packages.
	AttrCrossPkgInline

	// AttrLeafSuspendInitiator marks audited //go:nosplit runtime functions
	// that directly publish a coroutine leaf suspend frame via
	// runtime.rtPublishLeafFrame.
	AttrLeafSuspendInitiator

	// AttrStackRealign marks signal-redirected runtime entrypoints (such as
	// runtime.rtPanicFault) that may be entered with misaligned SP from a
	// shrink-wrapped leaf fault on x86_64 and therefore require LLVM
	// "stackrealign" alongside "frame-pointer"="all".
	AttrStackRealign

	// AttrRetNonNull marks pointer-returning runtime allocators proven never
	// to return nil (aborts via rtOOM on exhaustion; returns &gcZeroBase on 0B),
	// enabling LLVM nonnull return propagation to elide caller nil checks.
	AttrRetNonNull
)

// Has reports whether a contains every flag in mask.
func (a SymAttr) Has(mask SymAttr) bool { return a&mask == mask }

// HasAny reports whether a contains at least one flag in mask.
func (a SymAttr) HasAny(mask SymAttr) bool { return a&mask != 0 }

var symTable = map[string]SymAttr{
	// Core non-panicking, non-safepoint runtime helpers.
	"runtime.tlsPtr":                   AttrNoPanic | AttrNoSafepoint,
	"runtime.keepAlive":                AttrNoPanic | AttrNoSafepoint,
	"runtime.ehPayloadData":            AttrNoPanic | AttrNoSafepoint,
	"runtime.ehPanicNilError":          AttrNoPanic | AttrNoSafepoint | AttrCold,
	"runtime.ehLeaveWrap":              AttrNoPanic | AttrNoSafepoint,
	"runtime.ehTakeUnwind":             AttrNoPanic | AttrNoSafepoint,
	"runtime.ehSetUnwind":              AttrNoPanic | AttrNoSafepoint,
	"runtime.ehBridgeCatchNative":      AttrNoPanic | AttrNoSafepoint,
	"runtime.ehBridgePrepareNative":    AttrNoPanic | AttrNoSafepoint,
	"runtime.rtResolveResumeFV":        AttrNoPanic | AttrNoSafepoint,
	"runtime.rtProfRecordSample":       AttrNoPanic | AttrNoSafepoint,
	"runtime.rtFaultDumpSigill":        AttrNoPanic | AttrNoSafepoint,
	"runtime.rtFaultSafeRead":          AttrNoPanic | AttrNoSafepoint,
	"runtime.rtFaultWriteHexUintptr":   AttrNoPanic | AttrNoSafepoint,
	"runtime.rtFaultWriteHexByte":      AttrNoPanic | AttrNoSafepoint,
	"runtime.rtWasmRegisterFuncLayout": AttrNoPanic | AttrNoSafepoint,
	"runtime.rtWasmPatchMakeFunc":      AttrNoPanic | AttrNoSafepoint,
	"runtime.rtWasmPatchMethodValue":   AttrNoPanic | AttrNoSafepoint,
	"runtime.ehCheckUncaught":          AttrNoPanic | AttrNoSafepoint,
	"runtime.cgocallbackEnter":         AttrNoPanic,
	"runtime.cgocallbackExit":          AttrNoPanic | AttrNoSafepoint,
	"runtime.cgocallbackUnwind":        AttrNoPanic | AttrNoSafepoint,
	"runtime.coroFreeFrame":            AttrNoPanic | AttrNoSafepoint,
	"runtime.rtFreeCoroChain":          AttrNoPanic | AttrNoSafepoint,
	"runtime.coroAllocFrame":           AttrNoPanic | AttrRetNonNull,
	"runtime.coroAllocFrameDesc":       AttrNoPanic | AttrRetNonNull,
	"runtime.coroSuspend":              AttrNoPanic,
	"runtime.dstackPush":               AttrNoPanic | AttrNoSafepoint,
	"runtime.dstackPushOff":            AttrNoPanic | AttrNoSafepoint,
	"runtime.dstackPushSlow":           AttrNoPanic | AttrNoSafepoint,
	"runtime.dstackPop":                AttrNoPanic | AttrNoSafepoint,
	"runtime.dstackPopSlow":            AttrNoPanic | AttrNoSafepoint,
	"runtime.dstackTop":                AttrNoPanic | AttrNoSafepoint,
	"runtime.dstackTopSlow":            AttrNoPanic | AttrNoSafepoint,
	"runtime.dstackUnwindTo":           AttrNoPanic | AttrNoSafepoint,
	"runtime.dstackUnwindIncluding":    AttrNoPanic | AttrNoSafepoint,
	"runtime.dstackPopOnRecover":       AttrNoPanic,
	"runtime.rtPanicFault":             AttrStackRealign,

	// String, memory, hash, and byte-search helpers.
	"runtime.strequal":                         AttrNoPanic | AttrNoSafepoint,
	"runtime.strequalVal":                      AttrNoPanic | AttrNoSafepoint,
	"runtime.memequal":                         AttrNoPanic | AttrNoSafepoint | AttrReadOnly,
	"runtime.memequal8":                        AttrReadOnly,
	"runtime.memequal16":                       AttrReadOnly,
	"runtime.memequal32":                       AttrReadOnly,
	"runtime.memequal64":                       AttrReadOnly,
	"runtime.memequal128":                      AttrReadOnly,
	"runtime.memequal_varlen":                  AttrReadOnly,
	"runtime.cmpstring":                        AttrNoPanic | AttrNoSafepoint,
	"runtime.strhash":                          AttrNoPanic | AttrNoSafepoint,
	"runtime.memhash":                          AttrNoPanic | AttrNoSafepoint,
	"runtime.memhash32":                        AttrNoPanic | AttrNoSafepoint,
	"runtime.memhash64":                        AttrNoPanic | AttrNoSafepoint,
	"runtime.f32hash":                          AttrNoPanic | AttrNoSafepoint,
	"runtime.f64hash":                          AttrNoPanic | AttrNoSafepoint,
	"runtime.c64hash":                          AttrNoPanic | AttrNoSafepoint,
	"runtime.c128hash":                         AttrNoPanic | AttrNoSafepoint,
	"runtime.indexByte":                        AttrNoPanic | AttrNoSafepoint,
	"runtime.memclrNoHeapPointers":             AttrNoPanic | AttrNoSafepoint,
	"runtime.memmove":                          AttrNoPanic | AttrNoSafepoint,
	"internal/bytealg.Equal":                   AttrReadOnly,
	"internal/bytealg.Compare":                 AttrReadOnly,
	"internal/bytealg.IndexByte":               AttrNoPanic | AttrReadOnly,
	"internal/bytealg.IndexByteString":         AttrNoPanic | AttrReadOnly,
	"internal/bytealg.Count":                   AttrReadOnly,
	"internal/bytealg.CountString":             AttrReadOnly,
	"crypto/internal/constanttime.boolToUint8": AttrNoPanic,

	// Allocation, GC shadow-stack, write-barrier, and finalizer helpers.
	"runtime.convT":                            AttrNoPanic,
	"runtime.makeClosure":                      AttrNoPanic | AttrAlloc | AttrRetNonNull,
	"runtime.gcAlloc":                          AttrNoPanic | AttrAlloc | AttrLocalSafepoint | AttrRetNonNull,
	"runtime.gcAllocNoScan":                    AttrNoPanic | AttrAlloc | AttrLocalSafepoint | AttrRetNonNull,
	"runtime.gcAllocFromPM":                    AttrNoPanic | AttrAlloc | AttrLocalSafepoint | AttrRetNonNull,
	"runtime.gcAllocNoScanFromPM":              AttrNoPanic | AttrAlloc | AttrLocalSafepoint | AttrRetNonNull,
	"runtime.gcAllocNoScanUninit":              AttrNoPanic | AttrAlloc | AttrLocalSafepoint | AttrRetNonNull,
	"runtime.makesliceNoScanUninit":            AttrAlloc | AttrRetNonNull,
	"runtime.gcAllocObject":                    AttrNoPanic | AttrRetNonNull,
	"runtime.gcAllocObjectSlow":                AttrNoPanic | AttrRetNonNull,
	"runtime.gcAllocLargeCore":                 AttrNoPanic,
	"runtime.gcAllocLargeWithTrigger":          AttrNoPanic | AttrRetNonNull,
	"runtime.gcAllocObjectNoTrigger":           AttrNoPanic | AttrRetNonNull,
	"runtime.rtAllocZeroed":                    AttrNoPanic | AttrRetNonNull,
	"runtime.growslice":                        AttrAlloc,
	"runtime.growsliceNoScan":                  AttrAlloc,
	"runtime.makemap":                          AttrAlloc,
	"internal/runtime/maps.newobject":          AttrAlloc,
	"internal/runtime/maps.newarray":           AttrAlloc,
	"runtime.gcPop":                            AttrNoPanic,
	"runtime.gcPush1":                          AttrNoPanic,
	"runtime.gcPush2":                          AttrNoPanic,
	"runtime.gcPush3":                          AttrNoPanic,
	"runtime.gcPush4":                          AttrNoPanic,
	"runtime.gcPushN":                          AttrNoPanic,
	"runtime.gcWriteBarrier":                   AttrNoPanic,
	"runtime.gcWriteBarrierRange":              AttrNoPanic,
	"runtime.gcRegisterRootTable":              AttrNoPanic,
	"runtime.GC":                               AttrLocalSafepoint,
	"runtime.rtRunGC":                          AttrLocalSafepoint,
	"runtime.gcCollect":                        AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.gcCollectImpl":                    AttrNonSuspendingIndirect,
	"runtime.gcCollectMultiM":                  AttrNonSuspendingIndirect,
	"runtime.rtInvokeOptionalHook":             AttrNonSuspendingIndirect,
	"runtime.rtInvokeOptionalHookWB":           AttrNonSuspendingIndirect,
	"runtime.rtInvokeOptionalBoolHook":         AttrNonSuspendingIndirect,
	"runtime.rtInvokeNetpollPollNonBlockHook":  AttrNonSuspendingIndirect,
	"runtime.rtInvokeNetpollPollDispatchHook":  AttrNonSuspendingIndirect,
	"runtime.rtInvokeNetpollSpinNonBlockHook":  AttrNonSuspendingIndirect,
	"runtime.rtInvokeTimersPollHook":           AttrNonSuspendingIndirect,
	"runtime.rtInvokeNextTimerDeadlineHook":    AttrNonSuspendingIndirect,
	"runtime.rtRunSchedLoop":                   AttrNonSuspendingIndirect,
	"runtime.rtInvokeMutatorAssistHook":        AttrNonSuspendingIndirect,
	"runtime.rtInvokeDriveConcCycleHook":       AttrNonSuspendingIndirect,
	"runtime.rtInvokeChainCommitMultiMHook":    AttrNonSuspendingIndirect,
	"runtime.rtInvokeLockedMParkWaitFlagHook":  AttrNonSuspendingIndirect,
	"runtime.rtInvokeSelectReleaseExtraOSHook": AttrNonSuspendingIndirect,
	"runtime.rtInvokeWaitForIdlePHook":         AttrNonSuspendingIndirect,
	"runtime.rtSynctestTimeNow":                AttrNonSuspendingIndirect,
	"runtime.rtSynctestTimeNano":               AttrNonSuspendingIndirect,
	"runtime.rtSynctestIsInBubble":             AttrNonSuspendingIndirect,
	"runtime.rtSynctestNewTimer":               AttrNonSuspendingIndirect,
	"runtime.rtSynctestStopTimer":              AttrNonSuspendingIndirect,
	"runtime.rtSynctestResetTimer":             AttrNonSuspendingIndirect,
	"runtime.rtSynctestOnNewG":                 AttrNonSuspendingIndirect,
	"runtime.rtSynctestOnExitG":                AttrNonSuspendingIndirect,
	"runtime.rtSynctestOnMakeChan":             AttrNonSuspendingIndirect,
	"runtime.rtSynctestCheckChan":              AttrNonSuspendingIndirect,
	"runtime.rtSynctestChanBlock":              AttrNonSuspendingIndirect,
	"runtime.rtSynctestSelectBlock":            AttrNonSuspendingIndirect,
	"runtime.rtSynctestWakeAndReady":           AttrNonSuspendingIndirect,
	"runtime.rtSynctestWakeOnly":               AttrNonSuspendingIndirect,
	"runtime.rtSynctestSemaRelease":            AttrNonSuspendingIndirect,
	"runtime.rtSynctestNotifyOne":              AttrNonSuspendingIndirect,
	"runtime.rtSynctestNotifyAll":              AttrNonSuspendingIndirect,
	"runtime.gcSTWPark":                        AttrLocalSafepoint,
	"runtime.gcBeforeFork":                     AttrLocalSafepoint,
	"syscall.runtime_BeforeFork":               AttrLocalSafepoint,
	"runtime.SetFinalizer":                     AttrLocalSafepoint,
	"runtime.gcAddCleanup":                     AttrLocalSafepoint,

	// String/slice/rune conversion helpers.
	"runtime.slicebytetostring": AttrNoPanic,
	"runtime.stringtoslicebyte": AttrNoPanic,
	"runtime.intstring":         AttrNoPanic,
	"runtime.decoderuneAt":      AttrNoPanic,

	// SwissMap runtime and internal/runtime/maps helpers.
	"runtime.mapaccess1":                                     AttrNonSuspendingIndirect,
	"runtime.mapaccess2":                                     AttrNonSuspendingIndirect,
	"runtime.mapassign":                                      AttrNonSuspendingIndirect,
	"runtime.mapdelete":                                      AttrNonSuspendingIndirect,
	"runtime.mapclear":                                       AttrNonSuspendingIndirect,
	"runtime.mapaccess1_faststr":                             AttrNoPanic | AttrNoAllocMapsLookup | AttrNonSuspendingIndirect,
	"runtime.mapaccess2_faststr":                             AttrNoPanic | AttrNoAllocMapsLookup | AttrNonSuspendingIndirect,
	"runtime.mapassign_faststr":                              AttrNonSuspendingIndirect,
	"runtime.mapdelete_faststr":                              AttrNonSuspendingIndirect,
	"runtime.mapaccess1_fast64":                              AttrNoPanic | AttrNoAllocMapsLookup | AttrNonSuspendingIndirect,
	"runtime.mapaccess2_fast64":                              AttrNoPanic | AttrNoAllocMapsLookup | AttrNonSuspendingIndirect,
	"runtime.mapassign_fast64":                               AttrNonSuspendingIndirect,
	"runtime.mapdelete_fast64":                               AttrNonSuspendingIndirect,
	"runtime.mapaccess1_fast32":                              AttrNoPanic | AttrNoAllocMapsLookup | AttrNonSuspendingIndirect,
	"runtime.mapaccess2_fast32":                              AttrNoPanic | AttrNoAllocMapsLookup | AttrNonSuspendingIndirect,
	"runtime.mapassign_fast32":                               AttrNonSuspendingIndirect,
	"runtime.mapdelete_fast32":                               AttrNonSuspendingIndirect,
	"runtime.mapiterinit":                                    AttrNoPanic,
	"runtime.mapiternext":                                    AttrNoPanic,
	"runtime.maplen":                                         AttrNoPanic,
	"(*internal/runtime/maps.Map).getWithoutKeySmallFastStr": AttrNoAllocMapsLookup,
	"internal/runtime/maps.longStringQuickEqualityTest":      AttrNoAllocMapsLookup,
	"internal/runtime/maps.memHashAES":                       AttrReadOnly,
	"internal/runtime/maps.memHash64AES":                     AttrReadOnly,
	"internal/runtime/maps.memHash32AES":                     AttrReadOnly,
	"internal/runtime/maps.memHashFallback":                  AttrReadOnly,
	"internal/runtime/maps.memHash64Fallback":                AttrReadOnly,
	"internal/runtime/maps.memHash32Fallback":                AttrReadOnly,
	"internal/runtime/maps.fatal":                            AttrNoReturn | AttrCold | AttrPrePopTrap,

	// Interface, closure, channel, scheduler, syscall, and preemption helpers.
	"runtime.assertI2TCheck":               AttrNoPanic,
	"runtime.itabType":                     AttrNoPanic,
	"runtime.ifaceEq":                      AttrNonSuspendingIndirect | AttrNoSafepoint,
	"runtime.interequal":                   AttrNoSafepoint,
	"runtime.nilinterequal":                AttrNoSafepoint,
	"runtime.interequalVal":                AttrNoSafepoint,
	"runtime.nilinterequalVal":             AttrNoSafepoint,
	"runtime.interhash":                    AttrNoSafepoint,
	"runtime.nilinterhash":                 AttrNoSafepoint,
	"runtime.rtTypeHash":                   AttrNonSuspendingIndirect | AttrNoSafepoint,
	"runtime.ifaceHashValue":               AttrNonSuspendingIndirect | AttrNoSafepoint,
	"runtime.fsKeyEqual":                   AttrNonSuspendingIndirect,
	"runtime.asmcgocall":                   AttrNonSuspendingIndirect,
	"runtime.rtReflectCallNativeC":         AttrNonSuspendingIndirect,
	"runtime.libcCall":                     AttrNonSuspendingIndirect,
	"syscall.cgocaller":                    AttrNonSuspendingIndirect,
	"runtime.godebugNotify":                AttrNonSuspendingIndirect,
	"runtime.rtReadGodebugMetric":          AttrNonSuspendingIndirect,
	"runtime.darwinRawCall9":               AttrNonSuspendingIndirect,
	"runtime.vdsoCallClockGettime":         AttrNonSuspendingIndirect,
	"runtime.vdsoCallGetrandom":            AttrNonSuspendingIndirect,
	"runtime.rtDarwinChainOldHandler":      AttrNonSuspendingIndirect,
	"runtime.rtLinuxChainOldHandler":       AttrNonSuspendingIndirect,
	"runtime.winSyscallCallN":              AttrNonSuspendingIndirect,
	"runtime.winRawVoidCall2":              AttrNonSuspendingIndirect,
	"crypto/x509/internal/macos.syscall":   AttrNonSuspendingIndirect,
	"runtime.getClosureCtx":                AttrNoPanic,
	"runtime.setClosureCtx":                AttrNoPanic,
	"runtime.gorecover":                    AttrNoPanic,
	"runtime.gorecoverDefer":               AttrNoPanic,
	"runtime.rtArm64FaultTrampolineRetOff": AttrReadOnly,
	"runtime.chanrecvGo":                   AttrNoPanic,
	"runtime.chanlen":                      AttrNoPanic,
	"runtime.chancap":                      AttrNoPanic,
	"runtime.newproc":                      AttrNoPanic,
	"runtime.newprocFunc":                  AttrNoPanic,
	"runtime.entersyscall":                 AttrNoPanic | AttrLocalSafepoint,
	"runtime.entersyscallblock":            AttrLocalSafepoint,
	"runtime.exitsyscall":                  AttrNoPanic | AttrLocalSafepoint,
	"runtime.preemptCheck":                 AttrNoPanic | AttrCold,
	"runtime.preemptPoll":                  AttrNoPanic | AttrCold,
	"runtime.rtSyncProcPinSlow":            AttrCold | AttrNonSuspendingIndirect,
	"runtime.rtSyncProcPinSlowMultiM":      AttrCold,
	"runtime.rtSyncProcUnpinSlow":          AttrCold | AttrNoSafepoint,

	// Audited tiny hot runtime helpers eligible for selective cross-package inlining.
	"sync.runtime_procPin":              AttrCrossPkgInline,
	"sync.runtime_procUnpin":            AttrNoSafepoint | AttrCrossPkgInline,
	"runtime.rtSyncProcPin":             AttrCrossPkgInline,
	"runtime.rtSyncProcUnpin":           AttrNoSafepoint | AttrCrossPkgInline,
	"sync/atomic.runtime_procPin":       AttrNoSafepoint | AttrCrossPkgInline,
	"sync/atomic.runtime_procUnpin":     AttrNoSafepoint | AttrCrossPkgInline,
	"sync.runtime_notifyListCheck":      AttrNoSafepoint | AttrCrossPkgInline,
	"reflect.verifyNotInHeapPtr":        AttrNoSafepoint | AttrCrossPkgInline,
	"reflect.adjustAIXGCDataForRuntime": AttrNoSafepoint | AttrCrossPkgInline,
	"crypto/subtle.setDITEnabled":       AttrNoSafepoint | AttrCrossPkgInline,
	"crypto/subtle.setDITDisabled":      AttrNoSafepoint | AttrCrossPkgInline,
	"internal/runtime/sys.GetCallerPC":  AttrNoSafepoint | AttrCrossPkgInline,
	"internal/abi.FuncPCABI0":           AttrNoSafepoint | AttrCrossPkgInline,
	"internal/abi.FuncPCABIInternal":    AttrNoSafepoint | AttrCrossPkgInline,

	// Builtin print/println runtime helpers (audited non-panicking).
	"runtime.printbool":       AttrNoPanic,
	"runtime.printcomplex64":  AttrNoPanic,
	"runtime.printcomplex128": AttrNoPanic,
	"runtime.printeface":      AttrNoPanic,
	"runtime.printfloat":      AttrNoPanic,
	"runtime.printfloat32":    AttrNoPanic,
	"runtime.printfloat64":    AttrNoPanic,
	"runtime.printint":        AttrNoPanic,
	"runtime.printnl":         AttrNoPanic,
	"runtime.printpointer":    AttrNoPanic,
	"runtime.printslice":      AttrNoPanic,
	"runtime.printsp":         AttrNoPanic,
	"runtime.printstring":     AttrNoPanic,
	"runtime.printuint":       AttrNoPanic,

	// Indirect runtime dispatchers (safepoint + may panic, non-suspending indirect).
	"runtime.rtCallRawFn0":            AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.rtCallRawFn1":            AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.rtCallFuncVal0":          AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.rtCallResume":            AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.ehDrivePanicDeferChild":  AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.rtCoroRunInitial":        AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.rtCoroRunResume":         AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.rtReflectMakeFuncResume": AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.rtCallCoroFn":            AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.rtCallTimerFunc":         AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.rtTimersPoll":            AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,
	"runtime.rtJSResume":              AttrDirectPanic | AttrLocalSafepoint | AttrNonSuspendingIndirect,

	// Direct panic, Goexit, trap, and libunwind entrypoints.
	"runtime.gopanic":                    AttrDirectPanic | AttrNoReturn | AttrCold | AttrPrePopTrap | AttrNeedsUnwindTable,
	"runtime.Goexit":                     AttrDirectPanic | AttrNeedsUnwindTable,
	"runtime.ehRaiseGoexit":              AttrDirectPanic | AttrNeedsUnwindTable,
	"runtime.ehRaisePanicVal":            AttrDirectPanic | AttrNeedsUnwindTable,
	"runtime.ehBridgeRaiseNative":        AttrDirectPanic | AttrCold | AttrNeedsUnwindTable,
	"runtime.ehBridgeResumeFault":        AttrDirectPanic | AttrCold | AttrNeedsUnwindTable,
	"runtime.ehResumeFaultOrSetUnwind":   AttrDirectPanic | AttrCold | AttrNeedsUnwindTable,
	"runtime.ehFaultAnchor":              AttrDirectPanic | AttrCold | AttrNeedsUnwindTable,
	"runtime.ehBacktrace":                AttrDirectPanic | AttrNeedsUnwindTable,
	"runtime.ehBacktraceWithFP":          AttrDirectPanic | AttrNeedsUnwindTable,
	"runtime.ehBacktraceUnwindWithFP":    AttrDirectPanic | AttrNeedsUnwindTable,
	"runtime.unwindRaiseException":       AttrDirectPanic,
	"runtime.unwindForcedUnwind":         AttrDirectPanic,
	"runtime.unwindResume":               AttrDirectPanic,
	"runtime.unwindBacktrace":            AttrDirectPanic,
	"runtime.rtRuntimeErrorPanic":        AttrDirectPanic | AttrNoReturn | AttrCold,
	"runtime.rtRangeFuncPanic":           AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.rtPanicTypeAssertion":       AttrDirectPanic | AttrNoReturn | AttrCold,
	"runtime.rtWasmPanicNilCtx":          AttrDirectPanic | AttrNoReturn | AttrCold,
	"runtime.rtWasmPanicMissingCallback": AttrDirectPanic | AttrNoReturn | AttrCold,
	"runtime.rtWasmPanicMissingAdapter":  AttrDirectPanic | AttrNoReturn | AttrCold,
	"runtime.checkBounds":                AttrDirectPanic | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.checkSliceBounds":           AttrDirectPanic | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.checkNil":                   AttrDirectPanic | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicNil":                   AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicBoundsCode":            AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicSliceConvert":          AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicdivide":                AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicoverflow":              AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicshift":                 AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicunsafeslicelen":        AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicunsafeslicenilptr":     AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicunsafestringlen":       AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicunsafestringnilptr":    AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.panicAssert":                AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"runtime.rtPanicWrap":                AttrDirectPanic | AttrNoReturn | AttrCold | AttrNoHeapArgTrap | AttrPrePopTrap,
	"sync.fatal":                         AttrDirectPanic | AttrNoReturn | AttrCold,
	"sync.throw":                         AttrDirectPanic | AttrNoReturn | AttrCold,
	"internal/sync.fatal":                AttrDirectPanic | AttrNoReturn | AttrCold,
	"internal/sync.throw":                AttrDirectPanic | AttrNoReturn | AttrCold,
	"_Unwind_ForcedUnwind":               AttrDirectPanic,
	"_Unwind_Backtrace":                  AttrDirectPanic,
	"_Unwind_RaiseException":             AttrDirectPanic,
	"_Unwind_Resume":                     AttrDirectPanic,

	// Stack walkers requiring unwind tables.
	"runtime.Callers": AttrNeedsUnwindTable,
	"runtime.Caller":  AttrNeedsUnwindTable,
	"runtime.Stack":   AttrNeedsUnwindTable,
}

var noPanicRuntimeSymsSorted = func() []string {
	var out []string
	for sym, attr := range symTable {
		if attr.Has(AttrNoPanic) {
			out = append(out, sym)
		}
	}
	slices.Sort(out)
	return out
}()

var mergedSymTable = func() map[string]SymAttr {
	out := make(map[string]SymAttr, len(symTable)+len(intrinsicTable))
	for sym, attr := range symTable {
		out[sym] = attr
	}
	for sym := range intrinsicTable {
		out[sym] |= AttrLowerIntrinsic
	}
	return out
}()

// Lookup returns the combined SymAttr bitmask for sym in a single map lookup.
func Lookup(sym string) SymAttr {
	return mergedSymTable[sym]
}

// HasAttr reports whether sym carries all flags in mask.
func HasAttr(sym string, mask SymAttr) bool {
	return Lookup(sym).Has(mask)
}

// NoPanicRuntimeSyms returns a sorted copy of the authoritative runtime and
// compiler-lowered helper symbols verified never to panic or unwind via DWARF
// exception handling.
func NoPanicRuntimeSyms() []string {
	return slices.Clone(noPanicRuntimeSymsSorted)
}

// IsDirectPanicSym reports whether sym directly initiates a Go panic, Goexit,
// or DWARF unwind.
func IsDirectPanicSym(sym string) bool {
	return HasAttr(sym, AttrDirectPanic)
}

// IsNonSuspendingRuntimeIndirect identifies runtime-internal functions whose
// OpCallIndirect sites only invoke non-suspending compiler/runtime hooks
// (synthesized map hash/equal helpers or OS syscall trampolines). Their
// OpCallIndirect sites still count as GC safepoints while avoiding false
// MaySuspend propagation across allocators, map ops, and interface equality.
func IsNonSuspendingRuntimeIndirect(pkgPath, sym string) bool {
	if pkgPath == "internal/runtime/maps" {
		return true
	}
	return HasAttr(sym, AttrNonSuspendingIndirect)
}

// IsNoAllocMapsLookupSym identifies read-only SwissMap fast lookup helpers
// that skip GC shadow-stack setup when proven allocation-free.
func IsNoAllocMapsLookupSym(sym string) bool {
	return HasAttr(sym, AttrNoAllocMapsLookup)
}

// IsAllocRuntimeSym reports whether sym is a runtime heap allocation entrypoint.
func IsAllocRuntimeSym(sym string) bool {
	return HasAttr(sym, AttrAlloc)
}

// IsCrossPkgInlineRuntimeSym reports whether sym is an audited tiny hot runtime
// helper eligible for selective cross-package inlining.
func IsCrossPkgInlineRuntimeSym(sym string) bool {
	return HasAttr(sym, AttrCrossPkgInline)
}
