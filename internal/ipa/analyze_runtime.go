package ipa

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// retainAllRuntime reports whether package runtime must keep every defined
// function reachable (standalone runtime unit, formal contract audits,
// shared-stdlib runtime, dynamic plugin hosts, or conservative missing-reach
// fallback). Normal user builds use demand-driven runtime root seeding.
func (a *analyzeState) retainAllRuntime() bool {
	return a.opts.EntryID == "runtime" ||
		a.requestedSharedStd["runtime"] ||
		a.opts.PluginHostOpenWorld ||
		a.anyMissingReach
}

// isRuntimeReflectMethod filters package runtime methods under NeedsAllMethodTables
// when runtime is demand-driven: internal runtime structs (pTimers, rtMutex,
// mState, g, rtChan, etc.) are unexported and never directly invocable via
// reflect.Value.MethodByName, while boxed exported runtime types (such as
// *runtime.Pinner or *runtime.Func) are already retained via liveBoxedBySlot.
func isRuntimeReflectMethod(sym string) bool {
	recv, _, ok := parseDefinedMethodSym(sym)
	if !ok {
		return false
	}
	switch recv {
	case "runtime.plainError", "*runtime.plainError",
		"runtime.errorString", "*runtime.errorString",
		"runtime.errorAddressString", "*runtime.errorAddressString",
		"runtime.TypeAssertionError", "*runtime.TypeAssertionError",
		"runtime.PanicNilError", "*runtime.PanicNilError",
		"runtime.StackRecord", "*runtime.StackRecord",
		"runtime.MemProfileRecord", "*runtime.MemProfileRecord":
		return true
	}
	return false
}

func (a *analyzeState) seedRuntimeGroup(tag string, syms []string) bool {
	if a.rtSeeded[tag] {
		return false
	}
	a.rtSeeded[tag] = true
	added := false
	for _, sym := range syms {
		rec, ok := a.funcBySym[sym]
		if !ok || rec.fs.IsDecl || a.funcReachable[sym] {
			continue
		}
		if strings.HasPrefix(sym, "C.") && rec.pkgPath != "runtime" {
			continue
		}
		a.markFuncReachable(sym)
		if a.diag != nil {
			a.diag.recordRuntimeSeed(tag, sym)
		}
		added = true
	}
	return added
}

func (a *analyzeState) ensureRuntimePkgSeeded() {
	if len(a.pkgReachable) == 0 && len(a.funcReachable) == 0 {
		return
	}
	if a.pkgByPath["runtime"] != nil && !a.pkgReachable["runtime"] {
		a.markPkgReachable("runtime")
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if a.pkgSeedAll[pkgPath] && !a.pkgReachable[pkgPath] {
			a.markPkgReachable(pkgPath)
		}
	}
}

// seedDemandRuntimeRoots seeds compiler-synthesized runtime ABI entrypoints
// monotonically on demand as user/stdlib capabilities, packages, and operations
// become reachable. Cross-package //go:linkname definitions in runtime (sync,
// time, internal/poll, reflect, os/signal, runtime/pprof, runtime/trace,
// internal/synctest, etc.) are already pulled in automatically via funcBySym
// whenever live stdlib code references them.
func (a *analyzeState) seedDemandRuntimeRoots() {
	if a.pkgByPath["runtime"] == nil || !a.pkgReachable["runtime"] {
		return
	}
	if a.retainAllRuntime() {
		if !a.rtSeeded["all"] {
			a.rtSeeded["all"] = true
			if s := a.pkgByPath["runtime"]; s != nil {
				for i := range s.Funcs {
					if sym := s.Funcs[i].Sym; sym != "" {
						a.markFuncReachable(sym)
					}
				}
			}
		}
		return
	}

	// Core entry, memory, slice, string, alg, iface, closure, and print hooks
	// that lowering / reflectdata / entry_lir may emit for any Go package.
	a.seedRuntimeGroup("core", rtCoreSyms)

	// SwissMap bridge hooks when runtime/maps or allocation is active.
	if a.pkgReachable["internal/runtime/maps"] || a.pf.caps.RuntimeInitFlags != 0 || a.pkgInitReachable["runtime"] {
		a.seedRuntimeGroup("maps", rtMapSyms)
	}

	// GC & shadow-stack hooks when allocation or runtime init is active.
	if a.pf.caps.RuntimeInitFlags&goir.UsesAlloc != 0 || len(a.pkgInitReachable) > 0 {
		a.seedRuntimeGroup("gc", rtGCSyms)
	}

	// EH, panic/recover, and runtime check hooks when panic or runtime init is active.
	if a.pf.caps.RuntimeInitFlags&goir.UsesPanic != 0 || len(a.pkgInitReachable) > 0 {
		a.seedRuntimeGroup("eh", rtEHSyms)
	}

	// Dynamic itab lookup hook when any non-empty interface slot is called.
	if len(a.slotCalled) > 0 {
		a.seedRuntimeGroup("dynitab", rtDynItabSyms)
	}

	// Goroutine spawn hooks only when UsesGoSpawn is reachable.
	if a.pf.caps.RuntimeInitFlags&goir.UsesGoSpawn != 0 {
		a.seedRuntimeGroup("gospawn", rtGoSpawnSyms)
		a.seedRuntimeGroup("coro", rtCoroSyms)
	}

	// Channel & select hooks only when UsesConcurrency is reachable.
	if a.pf.caps.RuntimeInitFlags&goir.UsesConcurrency != 0 {
		a.seedRuntimeGroup("chan", rtChanSelectSyms)
		a.seedRuntimeGroup("coro", rtCoroSyms)
	}

	// Coroutine frame & suspend hooks when any reachable non-runtime function
	// can suspend (e.g. sync.Mutex.Lock / internal/poll / time.Sleep).
	if !a.rtSeeded["coro"] && a.hasLocalSuspendNonRuntime() {
		a.seedRuntimeGroup("coro", rtCoroSyms)
	}

	// CGo callback & blocking C-call hooks.
	if a.pf.hasCCallback {
		a.seedRuntimeGroup("cgo_cb", rtCGoCallbackSyms)
	}
	if a.pkgReachable["syscall"] || a.pkgReachable["os"] || a.pf.hasCCallback ||
		a.funcReachable["runtime.rtReflectCallNativeC"] ||
		a.pf.caps.RuntimeInitFlags&(goir.UsesConcurrency|goir.UsesGoSpawn) != 0 {
		a.seedRuntimeGroup("ccall", rtCCallSyms)
	}

	// Reflect compiler hooks (layout registration, func conversion mismatch, Wasm makefunc).
	if a.pkgReachable["reflect"] {
		a.seedRuntimeGroup("reflect", rtReflectHookSyms)
	}

	// Finalizer/cleanup SRet call trampolines when finalizers or cleanups are live.
	if a.funcReachable["runtime.SetFinalizer"] || a.funcReachable["runtime.gcAddCleanup"] {
		a.seedRuntimeGroup("finalizer", rtFinalizerHookSyms)
	}

	// External PCLN anchor symbol referenced by backend-synthesized rtPCLNAnchorPC.
	if a.funcReachable["runtime.rtPCLNAnchorPC"] {
		a.seedRuntimeGroup("pcln_anchor", rtPCLNAnchorSyms)
	}
}

func (a *analyzeState) hasLocalSuspendNonRuntime() bool {
	for sym := range a.funcReachable {
		rec, ok := a.funcBySym[sym]
		if !ok || rec.pkgPath == "runtime" {
			continue
		}
		if rec.fs.LocalSuspend {
			return true
		}
	}
	return false
}

// seedPostAnalysisRuntimeRoots seeds runtime entrypoints whose triggers depend
// on type-domain analysis (NeedsTypeLinks) or loop-preemption analysis.
func (a *analyzeState) seedPostAnalysisRuntimeRoots() bool {
	if a.pkgByPath["runtime"] == nil || !a.pkgReachable["runtime"] || a.retainAllRuntime() {
		return false
	}
	added := false
	if a.pf.caps.NeedsTypeLinks || !a.pf.closedTypeDomain {
		if a.seedRuntimeGroup("typelinks", rtTypelinksSyms) {
			added = true
		}
	}
	if !a.pf.closedTypeDomain {
		if a.seedRuntimeGroup("coro", rtCoroSyms) {
			added = true
		}
	}
	if a.pf.loopPreemptActive {
		if a.seedRuntimeGroup("preempt", rtPreemptSyms) {
			added = true
		}
		if a.seedRuntimeGroup("coro", rtCoroSyms) {
			added = true
		}
	}
	if a.opts.NeedPCLNBackground {
		if a.seedRuntimeGroup("pcln_bg", rtPCLNBackgroundSyms) {
			added = true
		}
		if a.seedRuntimeGroup("coro", rtCoroSyms) {
			added = true
		}
	}
	return added
}

// seedSuspendRuntimeRootsIfNeeded is the post-propagateCallFacts safety net:
// if any reachable non-runtime function inferred MaySuspend=true (including via
// indirect calls or interfaces), ensure coroutine runtime hooks are seeded.
func (a *analyzeState) seedSuspendRuntimeRootsIfNeeded() bool {
	if a.pkgByPath["runtime"] == nil || !a.pkgReachable["runtime"] || a.retainAllRuntime() || a.rtSeeded["coro"] {
		return false
	}
	for sym := range a.funcReachable {
		rec, ok := a.funcBySym[sym]
		if !ok || rec.pkgPath == "runtime" {
			continue
		}
		if a.pf.funcs[sym].MaySuspend() {
			return a.seedRuntimeGroup("coro", rtCoroSyms)
		}
	}
	return false
}

// Mark blocking native decl callers so exitsyscall is seeded even if a user
// package calls a blocking C function directly without importing syscall/os.
func (a *analyzeState) checkBlockingNativeCallee(callerPkg, callee string) {
	if callerPkg == "runtime" || a.rtSeeded["ccall"] || a.pkgByPath["runtime"] == nil {
		return
	}
	if rec, ok := a.funcBySym[callee]; ok && rec.fs.IsDecl && rec.fs.LocalSafepoint && !strings.HasPrefix(callee, "runtime.") {
		a.seedRuntimeGroup("ccall", rtCCallSyms)
	}
}

var rtCoreSyms = []string{
	"runtime.init",
	"runtime.initArgsEnv",
	"runtime.rtJSInitArgsEnv",
	"runtime.rtJSRunMain",
	"runtime.rtJSResume",
	"runtime.rtJSGetSP",
	"runtime.rtSetWorkerStackSize",
	"runtime.rtInitPCLNLoad",
	"runtime.osExit",
	"runtime.tlsPtr",
	"runtime.keepAlive",
	"runtime.memmove",
	"runtime.memclrNoHeapPointers",
	"runtime.rtMemclrHasPointers",
	"runtime.rtAtomicStorePtrWB",
	"runtime.rtAtomicStoreRelaxedPtrWB",
	"runtime.indexByte",
	"runtime.makeslice",
	"runtime.makesliceNoScanUninit",
	"runtime.growslice",
	"runtime.growsliceNoScan",
	"runtime.slicecopy",
	"runtime.concatstrings",
	"runtime.cmpstring",
	"runtime.stringtoslicebyte",
	"runtime.slicebytetostring",
	"runtime.stringtoslicerune",
	"runtime.slicerunetostring",
	"runtime.intstring",
	"runtime.decoderune",
	"runtime.decoderuneAt",
	"runtime.strequal",
	"runtime.strequalVal",
	"runtime.memequal",
	"runtime.memhash",
	"runtime.memhash32",
	"runtime.memhash64",
	"runtime.strhash",
	"runtime.f32hash",
	"runtime.f64hash",
	"runtime.c64hash",
	"runtime.c128hash",
	"runtime.interequal",
	"runtime.nilinterequal",
	"runtime.interequalVal",
	"runtime.nilinterequalVal",
	"runtime.interhash",
	"runtime.nilinterhash",
	"runtime.convT",
	"runtime.assertI2ITab",
	"runtime.assertI2TCheck",
	"runtime.itabType",
	"runtime.makeClosure",
	"runtime.getClosureCtx",
	"runtime.setClosureCtx",
	"runtime.writeStdout",
	"runtime.writeStderr",
	"runtime.printbool",
	"runtime.printcomplex64",
	"runtime.printcomplex128",
	"runtime.printeface",
	"runtime.printfloat",
	"runtime.printfloat32",
	"runtime.printfloat64",
	"runtime.printint",
	"runtime.printnl",
	"runtime.printpointer",
	"runtime.printslice",
	"runtime.printsp",
	"runtime.printstring",
	"runtime.printuint",
	// Baremetal/freestanding compiler-rt builtins (defined only in os_baremetal*.go).
	"C.memcpy",
	"C.memmove",
	"C.memset",
	"C.__aeabi_memcpy",
	"C.__aeabi_memcpy4",
	"C.__aeabi_memcpy8",
	"C.__aeabi_memmove",
	"C.__aeabi_memmove4",
	"C.__aeabi_memmove8",
	"C.__aeabi_memset",
	"C.__aeabi_memset4",
	"C.__aeabi_memset8",
	"C.__aeabi_memclr",
	"C.__aeabi_memclr4",
	"C.__aeabi_memclr8",
	"C.__aeabi_fcmpeq",
	"C.__aeabi_dcmpeq",
	"C.__eqdf2",
	"C.__eqsf2",
	"C.__nedf2",
	"C.__nesf2",
	"C.__mulsi3",
	"C.__multi3",
}

var rtMapSyms = []string{
	"runtime.makemap",
	"runtime.mapaccess",
	"runtime.mapaccess1",
	"runtime.mapaccess2",
	"runtime.mapassign",
	"runtime.mapdelete",
	"runtime.mapclear",
	"runtime.maplen",
	"runtime.mapiterinit",
	"runtime.mapiternext",
	"runtime.mapaccess1_fast32",
	"runtime.mapaccess2_fast32",
	"runtime.mapassign_fast32",
	"runtime.mapdelete_fast32",
	"runtime.mapaccess1_fast64",
	"runtime.mapaccess2_fast64",
	"runtime.mapassign_fast64",
	"runtime.mapdelete_fast64",
	"runtime.mapaccess1_faststr",
	"runtime.mapaccess2_faststr",
	"runtime.mapassign_faststr",
	"runtime.mapdelete_faststr",
}

var rtGCSyms = []string{
	"runtime.gcAlloc",
	"runtime.gcAllocNoScan",
	"runtime.gcAllocFromPM",
	"runtime.gcAllocNoScanFromPM",
	"runtime.gcAllocNoScanUninit",
	"runtime.gcPush",
	"runtime.gcPush1",
	"runtime.gcPush2",
	"runtime.gcPush3",
	"runtime.gcPush4",
	"runtime.gcPushN",
	"runtime.gcPop",
	"runtime.gcWriteBarrier",
	"runtime.gcWriteBarrierRange",
	"runtime.gcRegisterRootTable",
	"runtime.dstackPush",
	"runtime.dstackPushOff",
	"runtime.dstackPushSlow",
	"runtime.dstackPop",
	"runtime.dstackPopSlow",
	"runtime.dstackPopOnRecover",
	"runtime.dstackUnwindIncluding",
	"runtime.dstackUnwindTo",
	"runtime.dstackTop",
	"runtime.dstackTopSlow",
}

var rtEHSyms = []string{
	"runtime.gopanic",
	"runtime.gorecover",
	"runtime.gorecoverDefer",
	"__llgo_eh_personality",
	"__llgo_eh_enter_lpad",
	"__llgo_eh_end_catch",
	"__llgo_rt_capture_panic_stack",
	"_Unwind_Resume",
	"runtime.ehPersonality",
	"runtime.ehTakeUnwind",
	"runtime.ehSetUnwind",
	"runtime.ehResumeFaultOrSetUnwind",
	"runtime.ehBridgeCatchNative",
	"runtime.ehBridgePrepareNative",
	"runtime.ehBridgeRaiseNative",
	"runtime.ehBridgeResumeFault",
	"runtime.ehFaultAnchor",
	"runtime.ehFaultAnchorFlag",
	"runtime.ehCheckUncaught",
	"runtime.ehPayloadData",
	"runtime.ehPanicNilError",
	"runtime.ehEnterWrap",
	"runtime.ehLeaveWrap",
	"runtime.ehRecoverDirect",
	"runtime.ehSupersedePanicDeferNative",
	"runtime.ehRaisePanicVal",
	"runtime.ehRethrow",
	"runtime.ehUnwindResume",
	"runtime.ehEndCatch",
	"runtime.ehWinUnwind",
	"runtime.ehEnterLpad",
	"runtime.ehActivePanicPtr",
	"runtime.ehGetPanic",
	"runtime.ehSetPanic",
	"runtime.ehGetSlot",
	"runtime.ehSetSlot",
	"runtime.ehSaveAndClear",
	"runtime.ehRestore",
	"runtime.ehResetRoot",
	"runtime.ehInUnwind",
	"runtime.ehCallDepth",
	"runtime.ehIsGoException",
	"runtime.ehIsFaultException",
	"runtime.ehCatchGoexit",
	"runtime.ehFinishOrCrashUnwind",
	"runtime.ehUnlinkAndCrashUncaught",
	"runtime.panicAssert",
	"runtime.rtPanicAssertIface",
	"runtime.rtPanicWrap",
	"runtime.rtPanicFault",
	"runtime.checkBounds",
	"runtime.checkNil",
	"runtime.panicNil",
	"runtime.checkSliceBounds",
	"runtime.panicBoundsCode",
	"runtime.panicdivide",
	"runtime.panicoverflow",
	"runtime.panicshift",
	"runtime.panicSliceConvert",
	"runtime.panicunsafeslicelen",
	"runtime.panicunsafeslicenilptr",
	"runtime.panicunsafestringlen",
	"runtime.panicunsafestringnilptr",
	"runtime.panicSimdImm",
	"runtime.rtRangeFuncPanic",
}

var rtDynItabSyms = []string{
	"runtime.rtLookupDynItabCtx",
}

var rtGoSpawnSyms = []string{
	"runtime.newproc",
	"runtime.newprocFunc",
	"runtime.Goexit",
	"runtime.Gosched",
	"runtime.rtRunMain",
}

var rtChanSelectSyms = []string{
	"runtime.makechan",
	"runtime.chansend",
	"runtime.chanrecv",
	"runtime.chanrecvGo",
	"runtime.closechan",
	"runtime.chanlen",
	"runtime.chancap",
	"runtime.selectgo",
	"runtime.Goexit",
	"runtime.Gosched",
	"runtime.rtRunMain",
}

var rtCoroSyms = []string{
	"runtime.coroAllocFrame",
	"runtime.coroAllocFrameDesc",
	"runtime.coroFreeFrame",
	"runtime.coroSuspend",
	"runtime.rtFreeCoroChain",
	"runtime.rtWrapRecoveredSuspend",
	"runtime.rtWrapAddNamedResult",
	"runtime.ehSupersedePanicDeferChild",
	"runtime.rtRunMain",
	"runtime.Goexit",
}

var rtPreemptSyms = []string{
	"runtime.preemptCheck",
	"runtime.preemptPoll",
}

var rtTypelinksSyms = []string{
	"runtime.rtRegisterTypelinks",
}

var rtPCLNAnchorSyms = []string{
	"runtime.rtPCLNAnchor",
}

var rtPCLNBackgroundSyms = []string{
	"runtime.rtInitPCLNBackground",
	"runtime.rtPCLNBackgroundPreload",
}

var rtCGoCallbackSyms = []string{
	"runtime.cgocallbackEnter",
	"runtime.cgocallbackExit",
	"runtime.cgocallbackUnwind",
	"runtime.ehTakeUnwind",
	"runtime.ehBridgeCatchNative",
	"runtime.ehBridgePrepareNative",
	"runtime.ehBridgeRaiseNative",
}

var rtCCallSyms = []string{
	"runtime.exitsyscall",
	"runtime.gcAfterCOWForkInChild",
	"runtime.rtRawCCallCred1",
	"runtime.rtRawCCallCred2",
	"runtime.rtRawCCallCred3",
	"runtime.rtRawCCallCredGroups",
	"runtime.rtRawCCallPtrInt32",
	"runtime.rtRawCCallPtrVoid",
	"runtime.rtCallCSetenv",
	"runtime.rtCallCUnsetenv",
	"runtime.rtCallWinVoid0",
}

var rtReflectHookSyms = []string{
	"runtime.rtRecordReflectFuncLayout",
	"runtime.rtReflectFuncConvMismatch",
	"runtime.rtWasmMakeFuncCall",
	"runtime.rtWasmPatchMakeFunc",
	"runtime.rtWasmPatchMethodValue",
	"runtime.rtWasmRegisterFuncLayout",
	"runtime.rtWasmSigTableLen",
	"runtime.rtWasmSigTablePtr",
}

var rtFinalizerHookSyms = []string{
	"runtime.gcCallFinalizerSRetIface",
	"runtime.gcCallFinalizerSRetPtr",
}
