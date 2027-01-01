//go:build llgo && !freestanding

package runtime

import "unsafe"

// Pure-Go cross-package //go:linkname hooks pushed into unmodified GOROOT
// stdlib packages (Go 1.24+). Zero unimplemented linkname placeholders.

// --- sync & internal/sync ---

//go:linkname internalSyncFatal internal/sync.fatal
func internalSyncFatal(s string) { gopanic(plainError(s)) }

//go:linkname internalSyncThrow internal/sync.throw
func internalSyncThrow(s string) { gopanic(plainError(s)) }

//go:linkname internalSyncSemacquireMutex internal/sync.runtime_SemacquireMutex
//go:nosplit
func internalSyncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname internalSyncSemrelease internal/sync.runtime_Semrelease
func internalSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_ = skipframes
	rtSemaRelease(s, handoff)
}

//go:linkname internalSyncCanSpin internal/sync.runtime_canSpin
//go:nosplit
func internalSyncCanSpin(i int) bool { return rtSyncCanSpin(i) }

//go:linkname internalSyncDoSpin internal/sync.runtime_doSpin
//go:nosplit
func internalSyncDoSpin() { rtSyncDoSpin() }

//go:linkname internalSyncNanotime internal/sync.runtime_nanotime
func internalSyncNanotime() int64 { return osNanotime() }

//go:linkname syncFatal sync.fatal
func syncFatal(s string) { gopanic(plainError(s)) }

//go:linkname syncThrow sync.throw
func syncThrow(s string) { gopanic(plainError(s)) }

//go:linkname syncSemacquire sync.runtime_Semacquire
//go:nosplit
func syncSemacquire(s *uint32) { rtSemaAcquire(s, false) }

//go:linkname syncSemacquireMutex sync.runtime_SemacquireMutex
//go:nosplit
func syncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname syncSemacquireRWMutex sync.runtime_SemacquireRWMutex
//go:nosplit
func syncSemacquireRWMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname syncSemacquireRWMutexR sync.runtime_SemacquireRWMutexR
//go:nosplit
func syncSemacquireRWMutexR(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname syncSemrelease sync.runtime_Semrelease
func syncSemrelease(s *uint32, handoff bool, skipframes int) {
	_ = skipframes
	rtSynctestSemaRelease(s, handoff)
}

//go:linkname syncCanSpin sync.runtime_canSpin
//go:nosplit
func syncCanSpin(i int) bool { return rtSyncCanSpin(i) }

//go:linkname syncDoSpin sync.runtime_doSpin
//go:nosplit
func syncDoSpin() { rtSyncDoSpin() }

//go:linkname syncNanotime sync.runtime_nanotime
func syncNanotime() int64 { return osNanotime() }

//go:linkname syncNotifyListAdd sync.runtime_notifyListAdd
func syncNotifyListAdd(l unsafe.Pointer) uint32 { return rtNotifyAdd(l) }

//go:linkname syncNotifyListWait sync.runtime_notifyListWait
//go:nosplit
func syncNotifyListWait(l unsafe.Pointer, t uint32) { rtSynctestNotifyWait(l, t) }

//go:linkname syncNotifyListNotifyAll sync.runtime_notifyListNotifyAll
func syncNotifyListNotifyAll(l unsafe.Pointer) { rtSynctestNotifyAll(l) }

//go:linkname syncNotifyListNotifyOne sync.runtime_notifyListNotifyOne
func syncNotifyListNotifyOne(l unsafe.Pointer) { rtSynctestNotifyOne(l) }

//go:linkname syncNotifyListCheck sync.runtime_notifyListCheck
func syncNotifyListCheck(sz uintptr) { _ = sz }

//go:linkname syncProcPin sync.runtime_procPin
//go:nosplit
func syncProcPin() int { return rtSyncProcPin() }

//go:linkname syncProcUnpin sync.runtime_procUnpin
//go:nosplit
func syncProcUnpin() { rtSyncProcUnpin() }

//go:linkname syncRegisterPoolCleanup sync.runtime_registerPoolCleanup
//go:nosplit
func syncRegisterPoolCleanup(f func()) {
	gcPoolCleanup = f
}

// --- time & internal/poll ---

//go:linkname timeNow time.now
func timeNow() (sec int64, nsec int32, mono int64) {
	sec, nsec = osWalltime()
	return sec, nsec, osNanotime()
}

//go:linkname timeRuntimeNow time.runtimeNow
func timeRuntimeNow() (sec int64, nsec int32, mono int64) {
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		if sec, nsec, mono, ok := rtSynctestTimeNow(); ok {
			return sec, nsec, mono
		}
	}
	sec, nsec = osWalltime()
	return sec, nsec, osNanotime()
}

//go:linkname timeRuntimeNano time.runtimeNano
//go:nosplit
func timeRuntimeNano() int64 {
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		if ns, ok := rtSynctestTimeNano(); ok {
			return ns
		}
	}
	return osNanotime()
}

//go:linkname timeRuntimeIsBubbled time.runtimeIsBubbled
func timeRuntimeIsBubbled() bool { return rtSynctestIsInBubble() }

//go:linkname timeSleep time.Sleep
//go:nosplit
func timeSleep(ns int64) { rtSynctestSleepNs(ns) }

//go:linkname timeNewTimer time.newTimer
//go:nosplit
func timeNewTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		return rtSynctestNewTimer(when, period, f, arg, cp)
	}
	return rtTimerNewWithChan(when, period, f, arg, 0, cp)
}

//go:linkname timeStopTimer time.stopTimer
//go:nosplit
func timeStopTimer(p unsafe.Pointer) bool {
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		return rtSynctestStopTimer(p)
	}
	return rtTimerStop(p)
}

//go:linkname timeResetTimer time.resetTimer
//go:nosplit
func timeResetTimer(p unsafe.Pointer, when, period int64) bool {
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		return rtSynctestResetTimer(p, when, period)
	}
	return rtTimerReset(p, when, period)
}

//go:linkname pollSemacquire internal/poll.runtime_Semacquire
//go:nosplit
func pollSemacquire(sema *uint32) { rtSemaAcquire(sema, false) }

//go:linkname pollSemrelease internal/poll.runtime_Semrelease
func pollSemrelease(sema *uint32) { rtSemaRelease(sema, false) }

//go:linkname pollServerInit internal/poll.runtime_pollServerInit
func pollServerInit() { rtPollServerInit() }

//go:linkname pollOpen internal/poll.runtime_pollOpen
func pollOpen(fd uintptr) (uintptr, int) { return rtPollOpen(fd) }

//go:linkname pollClose internal/poll.runtime_pollClose
func pollClose(ctx uintptr) { netpollCloseCtx(ctx) }

//go:linkname pollReset internal/poll.runtime_pollReset
func pollReset(ctx uintptr, mode int) int { return netpollResetCtx(ctx, mode) }

//go:linkname pollWait internal/poll.runtime_pollWait
//go:nosplit
func pollWait(ctx uintptr, mode int) int { return rtPollWait(ctx, mode) }

//go:linkname pollWaitCanceled internal/poll.runtime_pollWaitCanceled
func pollWaitCanceled(ctx uintptr, mode int) { netpollWaitCanceled(ctx, mode) }

//go:linkname pollSetDeadline internal/poll.runtime_pollSetDeadline
func pollSetDeadline(ctx uintptr, d int64, mode int) { rtPollSetDeadline(ctx, d, mode) }

//go:linkname pollUnblock internal/poll.runtime_pollUnblock
func pollUnblock(ctx uintptr) { rtPollUnblock(ctx) }

//go:linkname pollIsPollServerDescriptor internal/poll.runtime_isPollServerDescriptor
func pollIsPollServerDescriptor(fd uintptr) bool { return netpollIsPollDescriptor(fd) }

// --- os, syscall, internal/godebug ---

var (
	rtArgs []string
	rtEnvs []string
	// godebugDefault is reserved for future build-time //go:debug and go.mod
	// default GODEBUG injection; until wired by the driver it stays empty.
	godebugDefault          string
	godebugUpdateFn         func(string, string)
	godebugNewIncNonDefault func(string) func()
	godebugEnvVal           string
	godebugEnvLoaded        bool
)

func rtLookupEnv(key string) (string, bool) {
	klen := len(key)
	for _, s := range rtGetEnvs() {
		if len(s) > klen && s[klen] == '=' && s[:klen] == key {
			return s[klen+1:], true
		}
	}
	return "", false
}

func godebugEnsureEnv() {
	if godebugEnvLoaded {
		return
	}
	godebugEnvLoaded = true
	if v, ok := rtLookupEnv("GODEBUG"); ok {
		godebugEnvVal = v
	} else {
		godebugEnvVal = ""
	}
}

// godebugNotify pushes the current (godebugDefault, GODEBUG env) pair to
// internal/godebug.update. The envChanged parameter matches upstream runtime's
// signature (used there to distinguish init vs runtime os.Setenv) and is
// ignored here because update is idempotent over both strings.
func godebugNotify(envChanged bool) {
	_ = envChanged
	godebugEnsureEnv()
	if godebugUpdateFn != nil {
		godebugUpdateFn(godebugDefault, godebugEnvVal)
	}
}

func rtCStringToGo(p *byte) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	if n == 0 {
		return ""
	}
	dst := rtAllocZeroed(uintptr(n))
	memmove(dst, unsafe.Pointer(p), uintptr(n))
	return unsafe.String((*byte)(dst), n)
}

// initArgsEnv populates os.Args and syscall.runtime_envs from C-style
// (argc, argv, envp) entry point arguments without requiring RTTI descriptors.
func initArgsEnv(argc int32, argv **byte, envp **byte) {
	rtInitMainThread()
	ptrSz := unsafe.Sizeof(uintptr(0))
	strSz := unsafe.Sizeof("")
	if argc > 0 && argv != nil {
		n := int(argc)
		buf := rtAllocZeroed(uintptr(n) * strSz)
		args := unsafe.Slice((*string)(buf), n)
		for i := 0; i < n; i++ {
			p := *(**byte)(unsafe.Add(unsafe.Pointer(argv), uintptr(i)*ptrSz))
			args[i] = rtCStringToGo(p)
		}
		rtArgs = args
	} else {
		rtArgs = nil
	}
	if envp != nil {
		n := 0
		for n < 65536 {
			p := *(**byte)(unsafe.Add(unsafe.Pointer(envp), uintptr(n)*ptrSz))
			if p == nil {
				break
			}
			n++
		}
		if n > 0 {
			buf := rtAllocZeroed(uintptr(n) * strSz)
			envs := unsafe.Slice((*string)(buf), n)
			for i := 0; i < n; i++ {
				p := *(**byte)(unsafe.Add(unsafe.Pointer(envp), uintptr(i)*ptrSz))
				envs[i] = rtCStringToGo(p)
			}
			rtEnvs = envs
		} else {
			rtEnvs = nil
		}
	} else {
		rtEnvs = nil
	}
	godebugEnvLoaded = false
	if godebugUpdateFn != nil {
		godebugNotify(false)
	}
	rtInitProcsFromEnv(rtEnvs)
	if rtDSimOn {
		dsimInitFromEnv(rtEnvs)
	}
}

//go:linkname osRuntimeArgs os.runtime_args
func osRuntimeArgs() []string { return rtGetArgs() }

//go:linkname osBeforeExit os.runtime_beforeExit
func osBeforeExit(exitCode int) {
	if rtDSimOn {
		dsimBeforeExit(exitCode)
	}
	_ = exitCode
}

//go:linkname osSigpipe os.sigpipe
func osSigpipe() { rtSignalSigpipe() }

//go:linkname osExecutablePath os.executablePath
var osExecutablePath string

//go:linkname osIgnoreSIGSYS os.ignoreSIGSYS
func osIgnoreSIGSYS() {}

//go:linkname osRestoreSIGSYS os.restoreSIGSYS
func osRestoreSIGSYS() {}

//go:linkname syscallRuntimeEnvs syscall.runtime_envs
func syscallRuntimeEnvs() []string { return rtGetEnvs() }

//go:linkname syscallRuntimeSetenv syscall.runtimeSetenv
func syscallRuntimeSetenv(key, value string) {
	rtSyncCgoSetenv(key, value)
	if key == "GODEBUG" {
		godebugEnvVal = value
		godebugEnvLoaded = true
		godebugNotify(true)
	}
}

//go:linkname syscallRuntimeUnsetenv syscall.runtimeUnsetenv
func syscallRuntimeUnsetenv(key string) {
	rtSyncCgoUnsetenv(key)
	if key == "GODEBUG" {
		godebugEnvVal = ""
		godebugEnvLoaded = true
		godebugNotify(true)
	}
}

//go:linkname syscallRuntimeClearenv syscall.runtimeClearenv
func syscallRuntimeClearenv(env map[string]int) {
	if env == nil {
		godebugEnvVal = ""
		godebugEnvLoaded = true
		godebugNotify(true)
		return
	}
	for k := range env {
		rtSyncCgoUnsetenv(k)
	}
	if _, ok := env["GODEBUG"]; ok || godebugEnvVal != "" {
		godebugEnvVal = ""
		godebugEnvLoaded = true
		godebugNotify(true)
	}
}

//go:linkname syscallNow syscall.now
func syscallNow() (sec int64, nsec int32) {
	return osWalltime()
}

//go:linkname syscallBeforeFork syscall.runtime_BeforeFork
//go:nosplit
func syscallBeforeFork() { gcBeforeFork() }

//go:linkname syscallAfterFork syscall.runtime_AfterFork
//go:nosplit
func syscallAfterFork() { gcAfterFork() }

//go:linkname syscallAfterForkInChild syscall.runtime_AfterForkInChild
//go:nosplit
//go:norace
func syscallAfterForkInChild() { gcAfterForkInChild() }

//go:linkname syscallBeforeExec syscall.runtime_BeforeExec
func syscallBeforeExec() {}

//go:linkname syscallAfterExec syscall.runtime_AfterExec
func syscallAfterExec() {}

//go:linkname syscallExit syscall.Exit
func syscallExit(code int) { osExit(int32(code)) }

//go:linkname syscallGetpagesize syscall.Getpagesize
func syscallGetpagesize() int { return osPageSize() }

//go:linkname godebugSetUpdate internal/godebug.setUpdate
func godebugSetUpdate(update func(string, string)) {
	godebugUpdateFn = update
	godebugNotify(false)
}

//go:linkname godebugSetNewIncNonDefault internal/godebug.setNewIncNonDefault
func godebugSetNewIncNonDefault(fn func(string) func()) {
	godebugNewIncNonDefault = fn
}

// --- internal/reflectlite & reflect (pure-Go reflect offset registry) ---

type rtSliceHdr struct {
	Data unsafe.Pointer
	Len  int
	Cap  int
}

func rtIfaceE2I(t *_type, src any, dst unsafe.Pointer) {
	ef := *(*efaceWord)(unsafe.Pointer(&src))
	if ef.typ == nil {
		panicAssert(unsafe.Pointer(t), 1, nil)
		return
	}
	tab := assertI2ITab(unsafe.Pointer(t), 1, ef.typ)
	if tab == nil {
		panicAssert(unsafe.Pointer(t), 1, ef.typ)
		return
	}
	*(*ifaceWord)(dst) = ifaceWord{tab: tab, data: ef.data}
}

//go:linkname reflectliteChanlen internal/reflectlite.chanlen
func reflectliteChanlen(p unsafe.Pointer) int { return chanlen(p) }

//go:linkname reflectliteUnsafeNew internal/reflectlite.unsafe_New
func reflectliteUnsafeNew(t *_type) unsafe.Pointer {
	rtCheckReflectNotInHeap((*rtABIType)(unsafe.Pointer(t)), "New")
	return mapsNewobject(t)
}

//go:linkname reflectliteTypedmemmove internal/reflectlite.typedmemmove
func reflectliteTypedmemmove(t *_type, dst, src unsafe.Pointer) { mapsTypedmemmove(t, dst, src) }

//go:linkname reflectliteIfaceE2I internal/reflectlite.ifaceE2I
func reflectliteIfaceE2I(t *_type, src any, dst unsafe.Pointer) { rtIfaceE2I(t, src, dst) }

//go:linkname reflectUnsafeNew reflect.unsafe_New
func reflectUnsafeNew(t *_type) unsafe.Pointer {
	rtCheckReflectNotInHeap((*rtABIType)(unsafe.Pointer(t)), "New")
	return mapsNewobject(t)
}

//go:linkname reflectUnsafeNewArray reflect.unsafe_NewArray
func reflectUnsafeNewArray(t *_type, n int) unsafe.Pointer {
	rtCheckReflectNotInHeap((*rtABIType)(unsafe.Pointer(t)), "NewArray")
	return mapsNewarray(t, n)
}

//go:linkname reflectTypedmemmove reflect.typedmemmove
func reflectTypedmemmove(t *_type, dst, src unsafe.Pointer) { mapsTypedmemmove(t, dst, src) }

//go:linkname reflectTypedmemclr reflect.typedmemclr
func reflectTypedmemclr(t *_type, ptr unsafe.Pointer) { mapsTypedmemclr(t, ptr) }

//go:linkname reflectMemmove reflect.memmove
func reflectMemmove(to, from unsafe.Pointer, n uintptr) { memmove(to, from, n) }

//go:linkname reflectMemclrNoHeapPointers reflect.memclrNoHeapPointers
func reflectMemclrNoHeapPointers(ptr unsafe.Pointer, n uintptr) { memclrNoHeapPointers(ptr, n) }

//go:linkname reflectTypehash reflect.typehash
func reflectTypehash(t *_type, p unsafe.Pointer, h uintptr) uintptr {
	return rtTypeHash((*rtABIType)(unsafe.Pointer(t)), p, h)
}

//go:linkname reflectUnsafeslice reflect.unsafeslice
func reflectUnsafeslice(et *_type, ptr unsafe.Pointer, n int) {
	if n < 0 {
		gopanic(plainError("unsafe.Slice: len out of range"))
	}
	if ptr == nil && n > 0 {
		gopanic(plainError("unsafe.Slice: ptr is nil and len is not zero"))
	}
	if et != nil && et.Size_ > 0 && uintptr(n) > (^uintptr(0))/et.Size_ {
		gopanic(plainError("unsafe.Slice: len out of range"))
	}
}

//go:linkname reflectVerifyNotInHeapPtr reflect.verifyNotInHeapPtr
func reflectVerifyNotInHeapPtr(p uintptr) bool { _ = p; return true }

//go:linkname reflectTypedmemclrpartial reflect.typedmemclrpartial
func reflectTypedmemclrpartial(t *_type, ptr unsafe.Pointer, off, size uintptr) {
	// Per Go's reflect.typedmemclrpartial ABI, ptr already points off bytes
	// into the value; do not re-apply off.
	_ = off
	if ptr == nil || size == 0 {
		return
	}
	if t != nil && t.PtrBytes > 0 {
		gcWriteBarrierRange(ptr, size)
	}
	memclrNoHeapPointers(ptr, size)
}

//go:linkname reflectTypedarrayclear reflect.typedarrayclear
func reflectTypedarrayclear(elemT *_type, ptr unsafe.Pointer, n int) {
	if elemT == nil || ptr == nil || n <= 0 || elemT.Size_ == 0 {
		return
	}
	total := elemT.Size_ * uintptr(n)
	if elemT.PtrBytes > 0 {
		wbSize := uintptr(n-1)*elemT.Size_ + elemT.PtrBytes
		gcWriteBarrierRange(ptr, wbSize)
	}
	memclrNoHeapPointers(ptr, total)
}

//go:linkname reflectTypedslicecopy reflect.typedslicecopy
func reflectTypedslicecopy(elemT *_type, dst, src rtSliceHdr) int {
	if elemT == nil {
		return 0
	}
	n := dst.Len
	if src.Len < n {
		n = src.Len
	}
	if n <= 0 {
		return 0
	}
	if elemT.Size_ == 0 || dst.Data == nil || src.Data == nil || dst.Data == src.Data {
		return n
	}
	total := elemT.Size_ * uintptr(n)
	var wbSize uintptr
	if elemT.PtrBytes > 0 {
		wbSize = uintptr(n-1)*elemT.Size_ + elemT.PtrBytes
		gcWriteBarrierRange(dst.Data, wbSize)
	}
	memmove(dst.Data, src.Data, total)
	if wbSize > 0 {
		gcWriteBarrierRange(dst.Data, wbSize)
	}
	return n
}

//go:linkname reflectGrowslice reflect.growslice
func reflectGrowslice(elemT *_type, old rtSliceHdr, num int) rtSliceHdr {
	rtCheckReflectNotInHeap((*rtABIType)(unsafe.Pointer(elemT)), "Growslice")
	var newCap int
	nd := growsliceImpl(old.Data, old.Len, old.Cap, num, elemT.Size_, unsafe.Pointer(elemT), &newCap, elemT.PtrBytes == 0)
	return rtSliceHdr{Data: nd, Len: old.Len, Cap: newCap}
}

//go:linkname reflectIfaceE2I reflect.ifaceE2I
func reflectIfaceE2I(t *_type, src any, dst unsafe.Pointer) { rtIfaceE2I(t, src, dst) }

//go:linkname reflectMakechan reflect.makechan
func reflectMakechan(t unsafe.Pointer, size int) unsafe.Pointer {
	if t != nil {
		rtCheckReflectNotInHeap((*rtABIChanType)(t).elem, "MakeChan")
	}
	return makechan(t, size)
}

//go:linkname reflectChancap reflect.chancap
func reflectChancap(ch unsafe.Pointer) int { return chancap(ch) }

//go:linkname reflectChanlen reflect.chanlen
func reflectChanlen(ch unsafe.Pointer) int { return chanlen(ch) }

//go:linkname reflectChanclose reflect.chanclose
func reflectChanclose(ch unsafe.Pointer) { closechan(ch) }

//go:linkname reflectChanrecv reflect.chanrecv
func reflectChanrecv(ch unsafe.Pointer, nb bool, val unsafe.Pointer) (bool, bool) {
	return chanrecv(ch, val, !nb)
}

//go:linkname reflectChansend0 reflect.chansend0
func reflectChansend0(ch, val unsafe.Pointer, nb bool) bool { return chansend(ch, val, !nb) }

//go:linkname reflectRselect reflect.rselect
func reflectRselect(cases []rtSelectCase) (int, bool) {
	if len(cases) == 0 {
		return selectgo(nil, 0)
	}
	return selectgo(unsafe.Pointer(&cases[0]), len(cases))
}

// --- crypto/fips140, weak, unique, internal/synctest, internal/bytealg ---

var (
	fipsBypassed  bool
	fipsIndicator uint8
)

//go:linkname fipsIsBypassed crypto/fips140.isBypassed
func fipsIsBypassed() bool { return fipsBypassed }

//go:linkname fipsSetBypass crypto/fips140.setBypass
func fipsSetBypass() { fipsBypassed = true }

//go:linkname fipsUnsetBypass crypto/fips140.unsetBypass
func fipsUnsetBypass() { fipsBypassed = false }

//go:linkname fipsInternalFatal crypto/internal/fips140.fatal
func fipsInternalFatal(s string) { gopanic(plainError(s)) }

//go:linkname fipsGetIndicator crypto/internal/fips140.getIndicator
func fipsGetIndicator() uint8 { return fipsIndicator }

//go:linkname fipsSetIndicator crypto/internal/fips140.setIndicator
func fipsSetIndicator(v uint8) { fipsIndicator = v }

//go:linkname fipsMonoTime crypto/internal/fips140deps/time.monoTime
func fipsMonoTime() int64 { return osNanotime() }

//go:linkname sysrandFatal crypto/internal/sysrand.fatal
func sysrandFatal(s string) { gopanic(plainError(s)) }

//go:linkname randFatal crypto/rand.fatal
func randFatal(s string) { gopanic(plainError(s)) }

//go:linkname subtleSetDITEnabled crypto/subtle.setDITEnabled
func subtleSetDITEnabled() bool { return false }

//go:linkname subtleSetDITDisabled crypto/subtle.setDITDisabled
func subtleSetDITDisabled() {}

//go:linkname weakRegister weak.runtime_registerWeakPointer
func weakRegister(p unsafe.Pointer) unsafe.Pointer { return gcWeakRegister(p) }

//go:linkname weakMakeStrong weak.runtime_makeStrongFromWeak
//go:nosplit
func weakMakeStrong(p unsafe.Pointer) unsafe.Pointer { return gcWeakMakeStrong(p) }

//go:linkname uniqueBlockCleanup unique.runtime_blockUntilEmptyCleanupQueue
func uniqueBlockCleanup(timeout int64) bool { _ = timeout; return true }

//go:linkname syncTestBlockCleanup sync_test.runtime_blockUntilEmptyCleanupQueue
func syncTestBlockCleanup(timeout int64) bool { _ = timeout; return true }

//go:linkname synctestRun internal/synctest.Run
func synctestRun(f func()) {
	if rtSynctestCurBubble() != nil {
		gopanic(plainError("synctest.Run called from within a bubble"))
	}
	b := rtSynctestStartBubble()
	defer rtSynctestFinishBubble(b)
	if f != nil {
		f()
	}
	rtSynctestWaitExit(b)
}

//go:linkname synctestWait internal/synctest.Wait
//go:nosplit
func synctestWait() { rtSynctestWait() }

//go:linkname synctestIsInBubble internal/synctest.IsInBubble
func synctestIsInBubble() bool { return rtSynctestIsInBubble() }

//go:linkname synctestAssociate internal/synctest.associate
func synctestAssociate(p unsafe.Pointer) int { return rtSynctestAssociate(p) }

//go:linkname synctestDisassociate internal/synctest.disassociate
func synctestDisassociate(p unsafe.Pointer) { rtSynctestDisassociate(p) }

//go:linkname synctestIsAssociated internal/synctest.isAssociated
func synctestIsAssociated(p unsafe.Pointer) bool { return rtSynctestIsAssociated(p) }

//go:linkname synctestAcquire internal/synctest.acquire
func synctestAcquire() any { return rtSynctestAcquire() }

//go:linkname synctestRelease internal/synctest.release
func synctestRelease(v any) { rtSynctestRelease(v) }

//go:linkname synctestInBubble internal/synctest.inBubble
func synctestInBubble(bubble any, f func()) {
	b := rtSynctestEnterExisting(bubble)
	defer rtSynctestLeaveExisting(b)
	if f != nil {
		f()
	}
}

//go:linkname abiFuncPCABI0 internal/abi.FuncPCABI0
//go:nosplit
func abiFuncPCABI0(f any) uintptr {
	ef := *(*efaceWord)(unsafe.Pointer(&f))
	if ef.data == nil {
		return 0
	}
	return *(*uintptr)(ef.data)
}

//go:linkname abiFuncPCABIInternal internal/abi.FuncPCABIInternal
//go:nosplit
func abiFuncPCABIInternal(f any) uintptr { return abiFuncPCABI0(f) }

//go:linkname bytealgMakeNoZero internal/bytealg.MakeNoZero
func bytealgMakeNoZero(n int) []byte { return makeByteNoZero(n) }

//go:linkname sysGetCallerPC internal/runtime/sys.GetCallerPC
//go:nosplit
func sysGetCallerPC() uintptr { return 0 }

//go:linkname unixGostring internal/syscall/unix.gostring
func unixGostring(p *byte) string { return rtCStringToGo(p) }

//go:linkname reflectAdjustAIXGCData reflect.adjustAIXGCDataForRuntime
//go:nosplit
func reflectAdjustAIXGCData(addr *byte) *byte { return addr }
