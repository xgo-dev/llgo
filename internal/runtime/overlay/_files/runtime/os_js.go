//go:build llgo && js && wasm && !wasm_emscripten

package runtime

import "unsafe"

// Standard Go js/wasm (wasm_exec.js / gojs) OS substrate and event-loop bridge.

//go:wasmimport gojs runtime.wasmExit
//go:nosplit
func jsWasmExit(code int32)

//go:noescape
//go:wasmimport gojs runtime.wasmWrite
//go:nosplit
func jsWasmWrite(fd uintptr, p unsafe.Pointer, n int32)

//go:wasmimport gojs runtime.resetMemoryDataView
//go:nosplit
func jsResetMemoryDataView()

//go:wasmimport gojs runtime.nanotime1
//go:nosplit
func jsNanotime1() int64

//go:wasmimport gojs runtime.walltime
//go:nosplit
func jsWalltime() (sec int64, nsec int32)

//go:wasmimport gojs runtime.scheduleTimeoutEvent
//go:nosplit
func jsScheduleTimeoutEvent(delay int64) int32

//go:wasmimport gojs runtime.clearTimeoutEvent
//go:nosplit
func jsClearTimeoutEvent(id int32)

//go:noescape
//go:wasmimport gojs runtime.getRandomData
func jsGetRandomData(r []byte)

var (
	jsArgs       []string
	jsEnvs       []string
	jsArgsInited bool
	jsExited     uint32
	jsTimeoutID  int32
	jsPumpDepth  uint32
	jsEventG     g
)

//go:nosplit
func rtJSGetSP() uint32 {
	return jsCurrentSP
}

func jsCopyCString(addr uintptr) string {
	if addr == 0 {
		return ""
	}
	cur := addr
	for *(*byte)(unsafe.Pointer(cur)) != 0 {
		cur++
	}
	n := cur - addr
	if n == 0 {
		return ""
	}
	dst := gcAllocNoScan(n)
	memmove(dst, unsafe.Pointer(addr), n)
	return unsafe.String((*byte)(dst), int(n))
}

func jsFallbackArgs() []string {
	raw := rtAllocZeroed(unsafe.Sizeof(""))
	s := unsafe.Slice((*string)(raw), 1)
	s[0] = "js"
	return s
}

// rtJSInitArgsEnv parses the 8-byte-slot argv/envp table placed in linear
// memory by Go's standard wasm_exec.js before calling exports.run(argc, argv).
func rtJSInitArgsEnv(argc int32, argvPtr unsafe.Pointer) {
	argv := uintptr(argvPtr)
	rtInitMainThread()
	jsArgsInited = true
	if argc > 0 && argv != 0 {
		n := int(argc)
		raw := rtAllocZeroed(uintptr(n) * unsafe.Sizeof(""))
		args := unsafe.Slice((*string)(raw), n)
		for i := 0; i < n; i++ {
			p := uintptr(*(*uint32)(unsafe.Pointer(argv + uintptr(i)*8)))
			args[i] = jsCopyCString(p)
		}
		jsArgs = args
	} else {
		jsArgs = jsFallbackArgs()
	}

	if argv != 0 {
		envBase := argv + uintptr(argc+1)*8
		envCount := 0
		for envCount < 65536 {
			p := uintptr(*(*uint32)(unsafe.Pointer(envBase + uintptr(envCount)*8)))
			if p == 0 {
				break
			}
			envCount++
		}
		if envCount > 0 {
			raw := rtAllocZeroed(uintptr(envCount) * unsafe.Sizeof(""))
			envs := unsafe.Slice((*string)(raw), envCount)
			for i := 0; i < envCount; i++ {
				p := uintptr(*(*uint32)(unsafe.Pointer(envBase + uintptr(i)*8)))
				envs[i] = jsCopyCString(p)
			}
			jsEnvs = envs
		} else {
			jsEnvs = nil
		}
	} else {
		jsEnvs = nil
	}
}

func osWasmArgs() []string {
	if !jsArgsInited || len(jsArgs) == 0 {
		return jsFallbackArgs()
	}
	return jsArgs
}

func osWasmEnvs() []string {
	return jsEnvs
}

//go:nosplit
func osOnWasmMemoryGrow() {
	jsResetMemoryDataView()
}

// rtJSPump drains runnable goroutines and ready timers without blocking,
// calling runtime.wasmExit(0) once main returns or scheduling a JS timeout
// when goroutines remain parked waiting on timers or JS callbacks.
func rtJSPump() {
	if jsExited != 0 {
		return
	}
	t := &gTLS
	mp := t.m
	prevActive := mp.activeLoop
	prevCurG := t.curG
	mp.activeLoop = true
	t.curG = nil
	jsPumpDepth++
	for rtAtomicLoadRelaxed32(&rtMainDone) == 0 && jsExited == 0 {
		if !rtStepSingleM(mp, false, &rtMainDone) {
			break
		}
		ehCheckUncaught()
	}
	ehCheckUncaught()
	jsPumpDepth--
	mp.activeLoop = prevActive
	t.curG = prevCurG

	if jsExited != 0 {
		return
	}
	if rtAtomicLoadRelaxed32(&rtMainDone) != 0 {
		if jsTimeoutID != 0 {
			id := jsTimeoutID
			jsTimeoutID = 0
			jsClearTimeoutEvent(id)
		}
		osExit(0)
		return
	}
	if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
		dl := rtNextTimerDeadlineNs()
		if dl > 0 {
			now := osNanotime()
			delayMs := int64(0)
			if dl > now {
				delayMs = (dl - now + 999_999) / 1_000_000
			}
			if jsTimeoutID != 0 {
				id := jsTimeoutID
				jsTimeoutID = 0
				jsClearTimeoutEvent(id)
			}
			jsTimeoutID = jsScheduleTimeoutEvent(delayMs)
		}
	}
}

// rtJSRunMain launches main.main as a stackless coroutine so blocking on
// channels, select{}, time.Sleep, or async syscall/fs_js callbacks suspends
// cleanly and returns control to the JavaScript event loop.
func rtJSRunMain(mainFn unsafe.Pointer) {
	rtInitMainThread()
	t := &gTLS
	mp := t.m
	gp := &rtSched.mainG
	if gp.hasFlag(gFlagHasCachedSelect) && gp.fn != nil {
		if st := (*selectWaitState)(gp.fn); st.extraOSBytes != 0 {
			rtInvokeSelectReleaseExtraOSHook(st, nil)
		}
	}
	gp.fn = mainFn
	gp.isFuncVal = false
	gp.rootFrame = nil
	gp.activeFrame = nil
	gp.gcFrame = nil
	gp.flags = 0
	gp.status = gRunnable
	rtAtomicStoreRelaxed32(&rtMainDone, 0)
	rtAtomicStoreRelaxed32(&rtMainExited, 0)
	rtAtomicStoreRelaxed32(&rtMainGoexited, 0)
	rtAtomicStore32(&gp.execKind, gExecStackless)

	prevActive := mp.activeLoop
	mp.activeLoop = true
	t.curG = nil
	jsPumpDepth++
	rtStepG(gp)
	ehCheckUncaught()
	jsPumpDepth--
	mp.activeLoop = prevActive
	rtJSPump()
}

// gcCollectJSEventGStackObjsImpl pre-registers demand-tagged stack objects on
// jsEventG.gcFrame during Step 0 (gcCollectAllStackObjs) before shading begins.
//
//go:nosplit
func gcCollectJSEventGStackObjsImpl() {
	if jsEventG.status != gIdle && jsEventG.status != gDead && jsEventG.gcFrame != nil {
		gcCollectShadowStackObjs(jsEventG.gcFrame)
	}
}

// gcScanJSEventGRootsImpl explicitly scans jsEventG during GC mark on js/wasm
// so the unmanaged runtime.g struct stays excluded from runtime.$gcRoots.
//
//go:nosplit
func gcScanJSEventGRootsImpl() {
	if jsEventG.status != gIdle && jsEventG.status != gDead {
		gcScanOneG(&jsEventG)
	}
}

// rtJSResume handles wasm_exec.js resume() calls triggered by JS callbacks,
// scheduled timeouts, or Node.js exit deadlock notifications.
func rtJSResume() {
	if jsExited != 0 {
		return
	}
	rtInitMainThread()
	rtSetOptionalHook(&gcHookCollectOSStackObjs, rtFuncVal0Ptr(gcCollectJSEventGStackObjsImpl))
	rtSetOptionalHook(&gcHookScanOSRoots, rtFuncVal0Ptr(gcScanJSEventGRootsImpl))
	if jsTimeoutID != 0 {
		id := jsTimeoutID
		jsTimeoutID = 0
		jsClearTimeoutEvent(id)
	}
	t := &gTLS
	mp := t.m
	if jsEventHandler != nil {
		prevActive := mp.activeLoop
		prevCurG := t.curG
		prevPanic, prevSlot := ehSaveAndClear()
		prevUnwind := ehUnwindPtr
		ehUnwindPtr = nil
		jsEventG.m = mp
		jsEventG.status = gRunning
		jsEventG.role = gRoleMain
		rtAtomicStoreRelaxed32(&jsEventG.execKind, gExecDirectThread)
		mp.activeLoop = false
		t.curG = unsafe.Pointer(&jsEventG)
		_ = jsEventHandler()
		ehCheckUncaught()
		ehUnwindPtr = prevUnwind
		ehRestore(prevPanic, prevSlot)
		t.curG = prevCurG
		mp.activeLoop = prevActive
	}
	if jsExited != 0 || jsPumpDepth != 0 {
		return
	}
	rtJSPump()
}

//go:nosplit
//go:norace
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	jsWasmWrite(fd, p, n)
	return n
}

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	return wasmAllocPages(size)
}

//go:nosplit
func osAllocChunkSize() uintptr { return 1 << 16 }

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
func osScavengePages(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
func osNanotime() int64 {
	return jsNanotime1()
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func osSignalNanotime() int64 {
	return osNanotime()
}

//go:nosplit
func osWalltime() (int64, int32) {
	return jsWalltime()
}

//go:nosplit
func osWalltimeNs() int64 {
	sec, nsec := jsWalltime()
	return sec*1_000_000_000 + int64(nsec)
}

func osGetRandom(dst *byte, n uintptr) {
	if n > 0 && dst != nil {
		jsGetRandomData(unsafe.Slice(dst, int(n)))
	}
}

//go:nosplit
func osSleepNs(ns int64) { _ = ns }

//go:nosplit
func osYield() {}

//go:nosplit
func osExit(code int32) {
	if rtAtomicCas32(&jsExited, 0, 1) {
		jsWasmExit(code)
	}
}

//go:nosplit
func osFcntl(fd, cmd, arg int32) (int32, int32) { _, _, _ = fd, cmd, arg; return -1, 1 }

func osPageSize() int { return 65536 }

//go:nosplit
func osNumCPU() int { return 1 }

//go:nosplit
func osFutexWait(addr *uint32, val uint32, timeoutNs int64) { _, _, _ = addr, val, timeoutNs }

//go:nosplit
func osFutexWake(addr *uint32, count int32) { _, _ = addr, count }

//go:nosplit
func osSupportsThreads() bool { return false }

//go:nosplit
//go:nowritebarrierrec
func osAsymBarrier(initOnly bool) bool {
	if !initOnly {
		rtAtomicFence()
	}
	return false
}

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool { _, _ = fn, arg; return false }

//go:nosplit
func osThreadExit() {}

//go:nosplit
func osThreadStackBounds(curFP uintptr) (uintptr, uintptr) { _ = curFP; return 0, 0 }

//go:linkname jsMulti3 C.__multi3
//llgointernal:weak
//go:nosplit
func jsMulti3(out *[2]uint64, aLo, aHi, bLo, bHi uint64) {
	a0 := aLo & 0xffffffff
	a1 := aLo >> 32
	b0 := bLo & 0xffffffff
	b1 := bLo >> 32
	p00 := a0 * b0
	p01 := a0 * b1
	p10 := a1 * b0
	p11 := a1 * b1
	mid := (p00 >> 32) + (p01 & 0xffffffff) + (p10 & 0xffffffff)
	out[0] = (p00 & 0xffffffff) | (mid << 32)
	out[1] = p11 + (p01 >> 32) + (p10 >> 32) + (mid >> 32) + aLo*bHi + aHi*bLo
}
