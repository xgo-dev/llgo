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
func internalSyncCanSpin(i int) bool { return i < 4 && rtMaxProcs > 1 && NumCPU() > 1 }

//go:linkname internalSyncDoSpin internal/sync.runtime_doSpin
func internalSyncDoSpin() { osYield() }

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
	rtSemaRelease(s, handoff)
}

//go:linkname syncCanSpin sync.runtime_canSpin
func syncCanSpin(i int) bool { return i < 4 && rtMaxProcs > 1 && NumCPU() > 1 }

//go:linkname syncDoSpin sync.runtime_doSpin
func syncDoSpin() { osYield() }

//go:linkname syncNanotime sync.runtime_nanotime
func syncNanotime() int64 { return osNanotime() }

//go:linkname syncNotifyListAdd sync.runtime_notifyListAdd
func syncNotifyListAdd(l unsafe.Pointer) uint32 { return rtNotifyAdd(l) }

//go:linkname syncNotifyListWait sync.runtime_notifyListWait
//go:nosplit
func syncNotifyListWait(l unsafe.Pointer, t uint32) { rtNotifyWait(l, t) }

//go:linkname syncNotifyListNotifyAll sync.runtime_notifyListNotifyAll
func syncNotifyListNotifyAll(l unsafe.Pointer) { rtNotifyAll(l) }

//go:linkname syncNotifyListNotifyOne sync.runtime_notifyListNotifyOne
func syncNotifyListNotifyOne(l unsafe.Pointer) { rtNotifyOne(l) }

//go:linkname syncNotifyListCheck sync.runtime_notifyListCheck
func syncNotifyListCheck(sz uintptr) { _ = sz }

//go:linkname syncProcPin sync.runtime_procPin
//go:nosplit
func syncProcPin() int {
	syncPinDepth++
	return 0
}

//go:linkname syncProcUnpin sync.runtime_procUnpin
//go:nosplit
func syncProcUnpin() {
	if syncPinDepth > 0 {
		syncPinDepth--
	}
}

//go:linkname syncRegisterPoolCleanup sync.runtime_registerPoolCleanup
//go:nosplit
func syncRegisterPoolCleanup(f func()) {
	gcPoolCleanup = f
}

// --- sync/atomic pointer helpers (pushed into unmodified GOROOT sync/atomic) ---

//go:linkname atomicStorePointer sync/atomic.StorePointer
//go:nosplit
func atomicStorePointer(addr *unsafe.Pointer, val unsafe.Pointer) {
	if addr == nil {
		return
	}
	rtGCWriteBarrier(addr, val)
}

//go:linkname atomicSwapPointer sync/atomic.SwapPointer
//go:nosplit
func atomicSwapPointer(addr *unsafe.Pointer, newVal unsafe.Pointer) unsafe.Pointer {
	if addr == nil {
		return nil
	}
	old := *addr
	rtGCWriteBarrier(addr, newVal)
	return old
}

//go:linkname atomicCompareAndSwapPointer sync/atomic.CompareAndSwapPointer
//go:nosplit
func atomicCompareAndSwapPointer(addr *unsafe.Pointer, oldVal, newVal unsafe.Pointer) bool {
	if addr == nil || *addr != oldVal {
		return false
	}
	rtGCWriteBarrier(addr, newVal)
	return true
}

// --- time & internal/poll ---

//go:linkname timeNow time.now
func timeNow() (sec int64, nsec int32, mono int64) { return timeRuntimeNow() }

//go:linkname timeRuntimeNow time.runtimeNow
func timeRuntimeNow() (sec int64, nsec int32, mono int64) {
	w := osWalltimeNs()
	sec = w / 1_000_000_000
	nsec = int32(w - sec*1_000_000_000)
	return sec, nsec, osNanotime()
}

//go:linkname timeRuntimeNano time.runtimeNano
func timeRuntimeNano() int64 { return osNanotime() }

//go:linkname timeRuntimeIsBubbled time.runtimeIsBubbled
func timeRuntimeIsBubbled() bool { return false }

//go:linkname timeSleep time.Sleep
//go:nosplit
func timeSleep(ns int64) { rtSleepNs(ns) }

//go:linkname timeNewTimer time.newTimer
func timeNewTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	_ = cp
	return rtTimerNewWithFunc(when, period, f, arg, 0)
}

//go:linkname timeStopTimer time.stopTimer
func timeStopTimer(p unsafe.Pointer) bool { return rtTimerStop(p) }

//go:linkname timeResetTimer time.resetTimer
func timeResetTimer(p unsafe.Pointer, when, period int64) bool { return rtTimerReset(p, when, period) }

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
func pollClose(ctx uintptr) { rtPollClose(ctx) }

//go:linkname pollReset internal/poll.runtime_pollReset
func pollReset(ctx uintptr, mode int) int { return rtPollReset(ctx, mode) }

//go:linkname pollWait internal/poll.runtime_pollWait
//go:nosplit
func pollWait(ctx uintptr, mode int) int { return rtPollWait(ctx, mode) }

//go:linkname pollWaitCanceled internal/poll.runtime_pollWaitCanceled
func pollWaitCanceled(ctx uintptr, mode int) { rtPollWaitCanceled(ctx, mode) }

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
	for i := 0; i < len(rtEnvs); i++ {
		s := rtEnvs[i]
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
}

//go:linkname osRuntimeArgs os.runtime_args
func osRuntimeArgs() []string { return rtArgs }

//go:linkname osBeforeExit os.runtime_beforeExit
func osBeforeExit(exitCode int) { _ = exitCode }

//go:linkname osSigpipe os.sigpipe
func osSigpipe() {}

//go:linkname osExecutablePath os.executablePath
var osExecutablePath string

//go:linkname osIgnoreSIGSYS os.ignoreSIGSYS
func osIgnoreSIGSYS() {}

//go:linkname osRestoreSIGSYS os.restoreSIGSYS
func osRestoreSIGSYS() {}

//go:linkname syscallRuntimeEnvs syscall.runtime_envs
func syscallRuntimeEnvs() []string { return rtEnvs }

//go:linkname syscallRuntimeSetenv syscall.runtimeSetenv
func syscallRuntimeSetenv(key, value string) {
	if key == "GODEBUG" {
		godebugEnvVal = value
		godebugEnvLoaded = true
		godebugNotify(true)
	}
}

//go:linkname syscallRuntimeUnsetenv syscall.runtimeUnsetenv
func syscallRuntimeUnsetenv(key string) {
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
	if _, ok := env["GODEBUG"]; ok || godebugEnvVal != "" {
		godebugEnvVal = ""
		godebugEnvLoaded = true
		godebugNotify(true)
	}
}

//go:linkname syscallNow syscall.now
func syscallNow() (sec int64, nsec int32) {
	w := osWalltimeNs()
	sec = w / 1_000_000_000
	nsec = int32(w - sec*1_000_000_000)
	return sec, nsec
}

//go:linkname syscallBeforeFork syscall.runtime_BeforeFork
func syscallBeforeFork() {}

//go:linkname syscallAfterFork syscall.runtime_AfterFork
func syscallAfterFork() {}

//go:linkname syscallAfterForkInChild syscall.runtime_AfterForkInChild
func syscallAfterForkInChild() {}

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

//go:linkname godebugRegisterMetric internal/godebug.registerMetric
func godebugRegisterMetric(name string, read func() uint64) { _, _ = name, read }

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

//go:linkname reflectliteResolveNameOff internal/reflectlite.resolveNameOff
func reflectliteResolveNameOff(ptrInModule unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(ptrInModule, off)
}

//go:linkname reflectliteResolveTypeOff internal/reflectlite.resolveTypeOff
func reflectliteResolveTypeOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}

//go:linkname reflectliteChanlen internal/reflectlite.chanlen
func reflectliteChanlen(p unsafe.Pointer) int { return chanlen(p) }

//go:linkname reflectliteUnsafeNew internal/reflectlite.unsafe_New
func reflectliteUnsafeNew(t *_type) unsafe.Pointer { return mapsNewobject(t) }

//go:linkname reflectliteTypedmemmove internal/reflectlite.typedmemmove
func reflectliteTypedmemmove(t *_type, dst, src unsafe.Pointer) { mapsTypedmemmove(t, dst, src) }

//go:linkname reflectliteIfaceE2I internal/reflectlite.ifaceE2I
func reflectliteIfaceE2I(t *_type, src any, dst unsafe.Pointer) {
	rtIfaceE2I(t, src, dst)
}

//go:linkname reflectResolveNameOff reflect.resolveNameOff
func reflectResolveNameOff(ptrInModule unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(ptrInModule, off)
}

//go:linkname reflectResolveTypeOff reflect.resolveTypeOff
func reflectResolveTypeOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}

//go:linkname reflectResolveTextOff reflect.resolveTextOff
func reflectResolveTextOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}

//go:linkname reflectAddReflectOff reflect.addReflectOff
func reflectAddReflectOff(ptr unsafe.Pointer) int32 { return rtReflectAddOff(ptr) }

//go:linkname reflectTypelinks reflect.typelinks
func reflectTypelinks() ([]unsafe.Pointer, [][]int32) { return nil, nil }

//go:linkname reflectCompiledTypelinks reflect.compiledTypelinks
func reflectCompiledTypelinks() ([]unsafe.Pointer, [][]unsafe.Pointer) { return nil, nil }

//go:linkname reflectUnsafeNew reflect.unsafe_New
func reflectUnsafeNew(t *_type) unsafe.Pointer { return mapsNewobject(t) }

//go:linkname reflectUnsafeNewArray reflect.unsafe_NewArray
func reflectUnsafeNewArray(t *_type, n int) unsafe.Pointer { return mapsNewarray(t, n) }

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
	_ = t
	memclrNoHeapPointers(unsafe.Add(ptr, off), size)
}

//go:linkname reflectTypedarrayclear reflect.typedarrayclear
func reflectTypedarrayclear(elemT *_type, ptr unsafe.Pointer, n int) {
	if elemT != nil && n > 0 {
		memclrNoHeapPointers(ptr, elemT.Size_*uintptr(n))
	}
}

//go:linkname reflectTypedslicecopy reflect.typedslicecopy
func reflectTypedslicecopy(elemT *_type, dst, src rtSliceHdr) int {
	if elemT == nil {
		return 0
	}
	return slicecopy(dst.Data, dst.Len, src.Data, src.Len, elemT.Size_)
}

//go:linkname reflectGrowslice reflect.growslice
func reflectGrowslice(elemT *_type, old rtSliceHdr, num int) rtSliceHdr {
	var newCap int
	nd := growslice(old.Data, old.Len, old.Cap, num, elemT.Size_, &newCap)
	return rtSliceHdr{Data: nd, Len: old.Len, Cap: newCap}
}

//go:linkname reflectIfaceE2I reflect.ifaceE2I
func reflectIfaceE2I(t *_type, src any, dst unsafe.Pointer) {
	rtIfaceE2I(t, src, dst)
}

//go:linkname reflectMakechan reflect.makechan
func reflectMakechan(t unsafe.Pointer, size int) unsafe.Pointer { return makechan(t, size) }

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
func reflectChansend0(ch, val unsafe.Pointer, nb bool) bool {
	return chansend(ch, val, !nb)
}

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
func weakRegister(p unsafe.Pointer) unsafe.Pointer { return p }

//go:linkname weakMakeStrong weak.runtime_makeStrongFromWeak
func weakMakeStrong(p unsafe.Pointer) unsafe.Pointer { return p }

//go:linkname uniqueBlockCleanup unique.runtime_blockUntilEmptyCleanupQueue
func uniqueBlockCleanup(timeout int64) bool { _ = timeout; return true }

//go:linkname syncTestBlockCleanup sync_test.runtime_blockUntilEmptyCleanupQueue
func syncTestBlockCleanup(timeout int64) bool { _ = timeout; return true }

//go:linkname synctestRun internal/synctest.Run
func synctestRun(f func()) {
	if f != nil {
		f()
	}
}

//go:linkname synctestWait internal/synctest.Wait
func synctestWait() {}

//go:linkname synctestIsInBubble internal/synctest.IsInBubble
func synctestIsInBubble() bool { return false }

//go:linkname synctestAssociate internal/synctest.associate
func synctestAssociate(p unsafe.Pointer) int {
	_ = p
	return 0
}

//go:linkname synctestDisassociate internal/synctest.disassociate
func synctestDisassociate(p unsafe.Pointer) { _ = p }

//go:linkname synctestIsAssociated internal/synctest.isAssociated
func synctestIsAssociated(p unsafe.Pointer) bool {
	_ = p
	return false
}

//go:linkname synctestAcquire internal/synctest.acquire
func synctestAcquire() any { return nil }

//go:linkname synctestRelease internal/synctest.release
func synctestRelease(v any) { _ = v }

//go:linkname synctestInBubble internal/synctest.inBubble
func synctestInBubble(bubble any, f func()) {
	_ = bubble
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
func abiFuncPCABIInternal(f any) uintptr {
	ef := *(*efaceWord)(unsafe.Pointer(&f))
	if ef.data == nil {
		return 0
	}
	return *(*uintptr)(ef.data)
}

//go:linkname bytealgMakeNoZero internal/bytealg.MakeNoZero
func bytealgMakeNoZero(n int) []byte {
	if n < 0 || uintptr(n) > rtMaxAlloc {
		rtRuntimeErrorPanic("makeslice: len out of range")
	}
	if n == 0 {
		return nil
	}
	p := gcAllocNoScan(uintptr(n))
	return unsafe.Slice((*byte)(p), n)
}

//go:linkname sysGetCallerPC internal/runtime/sys.GetCallerPC
//go:nosplit
func sysGetCallerPC() uintptr { return 0 }

//go:linkname unixGostring internal/syscall/unix.gostring
func unixGostring(p *byte) string { return rtCStringToGo(p) }

//go:linkname reflectAdjustAIXGCData reflect.adjustAIXGCDataForRuntime
//go:nosplit
func reflectAdjustAIXGCData(addr *byte) *byte { return addr }

//go:linkname atomicProcPin sync/atomic.runtime_procPin
//go:nosplit
func atomicProcPin() int { return 0 }

//go:linkname atomicProcUnpin sync/atomic.runtime_procUnpin
//go:nosplit
func atomicProcUnpin() {}
