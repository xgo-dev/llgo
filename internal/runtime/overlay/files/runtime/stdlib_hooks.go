//go:build llgo && !freestanding

package runtime

import "unsafe"

// Cross-package //go:linkname hooks pushed into unmodified GOROOT stdlib
// packages (Go 1.24+). Version-specific deltas live in compat_*.go files.

// --- sync & internal/sync ---

//go:linkname sysSemaAcquire llgo.rt.semaAcquire
func sysSemaAcquire(s *uint32, lifo bool)

//go:linkname sysSemaRelease llgo.rt.semaRelease
func sysSemaRelease(s *uint32, handoff bool)

//go:linkname sysCanSpin llgo.rt.canSpin
func sysCanSpin(i int) bool

//go:linkname sysProcyield llgo.rt.procyield
func sysProcyield(cycles uint32)

//go:linkname internalSyncFatal internal/sync.fatal
func internalSyncFatal(s string) { gopanic(plainError(s)) }

//go:linkname internalSyncThrow internal/sync.throw
func internalSyncThrow(s string) { gopanic(plainError(s)) }

//go:linkname internalSyncSemacquireMutex internal/sync.runtime_SemacquireMutex
func internalSyncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	sysSemaAcquire(s, lifo)
}

//go:linkname internalSyncSemrelease internal/sync.runtime_Semrelease
func internalSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_ = skipframes
	sysSemaRelease(s, handoff)
}

//go:linkname internalSyncCanSpin internal/sync.runtime_canSpin
func internalSyncCanSpin(i int) bool { return sysCanSpin(i) }

//go:linkname internalSyncDoSpin internal/sync.runtime_doSpin
func internalSyncDoSpin() { sysProcyield(30) }

//go:linkname internalSyncNanotime internal/sync.runtime_nanotime
func internalSyncNanotime() int64 { return nanotime() }

//go:linkname syncFatal sync.fatal
func syncFatal(s string) { gopanic(plainError(s)) }

//go:linkname syncThrow sync.throw
func syncThrow(s string) { gopanic(plainError(s)) }

//go:linkname syncSemacquire sync.runtime_Semacquire
func syncSemacquire(s *uint32) { sysSemaAcquire(s, false) }

//go:linkname syncSemacquireMutex sync.runtime_SemacquireMutex
func syncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	sysSemaAcquire(s, lifo)
}

//go:linkname syncSemacquireRWMutex sync.runtime_SemacquireRWMutex
func syncSemacquireRWMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	sysSemaAcquire(s, lifo)
}

//go:linkname syncSemacquireRWMutexR sync.runtime_SemacquireRWMutexR
func syncSemacquireRWMutexR(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	sysSemaAcquire(s, lifo)
}

//go:linkname syncSemrelease sync.runtime_Semrelease
func syncSemrelease(s *uint32, handoff bool, skipframes int) {
	_ = skipframes
	sysSemaRelease(s, handoff)
}

//go:linkname syncCanSpin sync.runtime_canSpin
func syncCanSpin(i int) bool { return sysCanSpin(i) }

//go:linkname syncDoSpin sync.runtime_doSpin
func syncDoSpin() { sysProcyield(30) }

//go:linkname syncNanotime sync.runtime_nanotime
func syncNanotime() int64 { return nanotime() }

//go:linkname sysNotifyAdd llgo.rt.notifyListAdd
func sysNotifyAdd(l unsafe.Pointer) uint32

//go:linkname sysNotifyWait llgo.rt.notifyListWait
func sysNotifyWait(l unsafe.Pointer, t uint32)

//go:linkname sysNotifyAll llgo.rt.notifyListNotifyAll
func sysNotifyAll(l unsafe.Pointer)

//go:linkname sysNotifyOne llgo.rt.notifyListNotifyOne
func sysNotifyOne(l unsafe.Pointer)

//go:linkname syncNotifyListAdd sync.runtime_notifyListAdd
func syncNotifyListAdd(l unsafe.Pointer) uint32 { return sysNotifyAdd(l) }

//go:linkname syncNotifyListWait sync.runtime_notifyListWait
func syncNotifyListWait(l unsafe.Pointer, t uint32) { sysNotifyWait(l, t) }

//go:linkname syncNotifyListNotifyAll sync.runtime_notifyListNotifyAll
func syncNotifyListNotifyAll(l unsafe.Pointer) { sysNotifyAll(l) }

//go:linkname syncNotifyListNotifyOne sync.runtime_notifyListNotifyOne
func syncNotifyListNotifyOne(l unsafe.Pointer) { sysNotifyOne(l) }

//go:linkname syncNotifyListCheck sync.runtime_notifyListCheck
func syncNotifyListCheck(sz uintptr) { _ = sz }

//go:linkname syncProcPin sync.runtime_procPin
func syncProcPin() int { return 0 }

//go:linkname syncProcUnpin sync.runtime_procUnpin
func syncProcUnpin() {}

//go:linkname syncRegisterPoolCleanup sync.runtime_registerPoolCleanup
func syncRegisterPoolCleanup(f func()) { _ = f }

// --- time & internal/poll ---

//go:linkname sysTimeSleep llgo.rt.timeSleep
func sysTimeSleep(ns int64)

//go:linkname sysTimerNew llgo.rt.timerNew
func sysTimerNew(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer

//go:linkname sysTimerStop llgo.rt.timerStop
func sysTimerStop(p unsafe.Pointer) bool

//go:linkname sysTimerReset llgo.rt.timerReset
func sysTimerReset(p unsafe.Pointer, when, period int64) bool

//go:linkname timeRuntimeNow time.runtimeNow
func timeRuntimeNow() (sec int64, nsec int32, mono int64) {
	w := sysWalltimeNs()
	sec = w / 1_000_000_000
	nsec = int32(w - sec*1_000_000_000)
	return sec, nsec, nanotime()
}

//go:linkname timeRuntimeNano time.runtimeNano
func timeRuntimeNano() int64 { return nanotime() }

//go:linkname timeRuntimeIsBubbled time.runtimeIsBubbled
func timeRuntimeIsBubbled() bool { return false }

//go:linkname timeSleep time.Sleep
func timeSleep(ns int64) { sysTimeSleep(ns) }

//go:linkname timeNewTimer time.newTimer
func timeNewTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	return sysTimerNew(when, period, f, arg, cp)
}

//go:linkname timeStopTimer time.stopTimer
func timeStopTimer(p unsafe.Pointer) bool { return sysTimerStop(p) }

//go:linkname timeResetTimer time.resetTimer
func timeResetTimer(p unsafe.Pointer, when, period int64) bool { return sysTimerReset(p, when, period) }

//go:linkname sysPollInit llgo.rt.pollServerInit
func sysPollInit()

//go:linkname sysPollOpen llgo.rt.pollOpen
func sysPollOpen(fd uintptr) (uintptr, int)

//go:linkname sysPollClose llgo.rt.pollClose
func sysPollClose(ctx uintptr)

//go:linkname sysPollReset llgo.rt.pollReset
func sysPollReset(ctx uintptr, mode int) int

//go:linkname sysPollWait llgo.rt.pollWait
func sysPollWait(ctx uintptr, mode int) int

//go:linkname sysPollWaitCanceled llgo.rt.pollWaitCanceled
func sysPollWaitCanceled(ctx uintptr, mode int)

//go:linkname sysPollSetDeadline llgo.rt.pollSetDeadline
func sysPollSetDeadline(ctx uintptr, d int64, mode int)

//go:linkname sysPollUnblock llgo.rt.pollUnblock
func sysPollUnblock(ctx uintptr)

//go:linkname pollSemacquire internal/poll.runtime_Semacquire
func pollSemacquire(sema *uint32) { sysSemaAcquire(sema, false) }

//go:linkname pollSemrelease internal/poll.runtime_Semrelease
func pollSemrelease(sema *uint32) { sysSemaRelease(sema, false) }

//go:linkname pollServerInit internal/poll.runtime_pollServerInit
func pollServerInit() { sysPollInit() }

//go:linkname pollOpen internal/poll.runtime_pollOpen
func pollOpen(fd uintptr) (uintptr, int) { return sysPollOpen(fd) }

//go:linkname pollClose internal/poll.runtime_pollClose
func pollClose(ctx uintptr) { sysPollClose(ctx) }

//go:linkname pollReset internal/poll.runtime_pollReset
func pollReset(ctx uintptr, mode int) int { return sysPollReset(ctx, mode) }

//go:linkname pollWait internal/poll.runtime_pollWait
func pollWait(ctx uintptr, mode int) int { return sysPollWait(ctx, mode) }

//go:linkname pollWaitCanceled internal/poll.runtime_pollWaitCanceled
func pollWaitCanceled(ctx uintptr, mode int) { sysPollWaitCanceled(ctx, mode) }

//go:linkname pollSetDeadline internal/poll.runtime_pollSetDeadline
func pollSetDeadline(ctx uintptr, d int64, mode int) { sysPollSetDeadline(ctx, d, mode) }

//go:linkname pollUnblock internal/poll.runtime_pollUnblock
func pollUnblock(ctx uintptr) { sysPollUnblock(ctx) }

//go:linkname pollIsPollServerDescriptor internal/poll.runtime_isPollServerDescriptor
func pollIsPollServerDescriptor(fd uintptr) bool { _ = fd; return false }

// --- os, syscall, internal/godebug ---

//go:linkname sysRuntimeArgs llgo.rt.args
func sysRuntimeArgs() []string

//go:linkname sysRuntimeEnvs llgo.rt.envs
func sysRuntimeEnvs() []string

//go:linkname osRuntimeArgs os.runtime_args
func osRuntimeArgs() []string { return sysRuntimeArgs() }

//go:linkname osBeforeExit os.runtime_beforeExit
func osBeforeExit(exitCode int) { _ = exitCode }

//go:linkname osSigpipe os.sigpipe
func osSigpipe() {}

//go:linkname syscallRuntimeEnvs syscall.runtime_envs
func syscallRuntimeEnvs() []string { return sysRuntimeEnvs() }

//go:linkname syscallExit syscall.Exit
func syscallExit(code int) { sysExit(int32(code)) }

//go:linkname syscallGetpagesize syscall.Getpagesize
func syscallGetpagesize() int { return sysPageSize() }

//go:linkname godebugSetUpdate internal/godebug.setUpdate
func godebugSetUpdate(update func(string, string)) {
	if update != nil {
		update("", "")
	}
}

//go:linkname godebugSetNewIncNonDefault internal/godebug.setNewIncNonDefault
func godebugSetNewIncNonDefault(fn func(string) func()) { _ = fn }

//go:linkname godebugRegisterMetric internal/godebug.registerMetric
func godebugRegisterMetric(name string, read func() uint64) { _, _ = name, read }

// --- internal/reflectlite & reflect ---

type rtSliceHdr struct {
	Data unsafe.Pointer
	Len  int
	Cap  int
}

//go:linkname sysReflectResolveOff llgo.rt.reflectResolveOff
func sysReflectResolveOff(base unsafe.Pointer, off int32) unsafe.Pointer

//go:linkname sysReflectAddOff llgo.rt.reflectAddOff
func sysReflectAddOff(ptr unsafe.Pointer) int32

//go:linkname reflectliteResolveNameOff internal/reflectlite.resolveNameOff
func reflectliteResolveNameOff(ptrInModule unsafe.Pointer, off int32) unsafe.Pointer {
	return sysReflectResolveOff(ptrInModule, off)
}

//go:linkname reflectliteResolveTypeOff internal/reflectlite.resolveTypeOff
func reflectliteResolveTypeOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return sysReflectResolveOff(rtype, off)
}

//go:linkname reflectliteChanlen internal/reflectlite.chanlen
func reflectliteChanlen(p unsafe.Pointer) int { return chanlen(p) }

//go:linkname reflectliteUnsafeNew internal/reflectlite.unsafe_New
func reflectliteUnsafeNew(t *_type) unsafe.Pointer { return mapsNewobject(t) }

//go:linkname reflectliteTypedmemmove internal/reflectlite.typedmemmove
func reflectliteTypedmemmove(t *_type, dst, src unsafe.Pointer) { mapsTypedmemmove(t, dst, src) }

//go:linkname reflectliteIfaceE2I internal/reflectlite.ifaceE2I
func reflectliteIfaceE2I(t *_type, src any, dst unsafe.Pointer) {
	_ = t
	*(*[2]unsafe.Pointer)(dst) = *(*[2]unsafe.Pointer)(unsafe.Pointer(&src))
}

//go:linkname reflectResolveNameOff reflect.resolveNameOff
func reflectResolveNameOff(ptrInModule unsafe.Pointer, off int32) unsafe.Pointer {
	return sysReflectResolveOff(ptrInModule, off)
}

//go:linkname reflectResolveTypeOff reflect.resolveTypeOff
func reflectResolveTypeOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return sysReflectResolveOff(rtype, off)
}

//go:linkname reflectResolveTextOff reflect.resolveTextOff
func reflectResolveTextOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return sysReflectResolveOff(rtype, off)
}

//go:linkname reflectAddReflectOff reflect.addReflectOff
func reflectAddReflectOff(ptr unsafe.Pointer) int32 { return sysReflectAddOff(ptr) }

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

//go:linkname reflectTypedmemclrpartial reflect.typedmemclrpartial
func reflectTypedmemclrpartial(t *_type, ptr unsafe.Pointer, off, size uintptr) {
	_ = t
	sysMemclr(unsafe.Add(ptr, off), size)
}

//go:linkname reflectTypedarrayclear reflect.typedarrayclear
func reflectTypedarrayclear(elemT *_type, ptr unsafe.Pointer, n int) {
	if elemT != nil && n > 0 {
		sysMemclr(ptr, elemT.Size_*uintptr(n))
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
	_ = t
	*(*[2]unsafe.Pointer)(dst) = *(*[2]unsafe.Pointer)(unsafe.Pointer(&src))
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
func reflectRselect(cases []struct {
	dir int
	typ unsafe.Pointer
	ch  unsafe.Pointer
	val unsafe.Pointer
}) (int, bool) {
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
func fipsMonoTime() int64 { return nanotime() }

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

//go:linkname bytealgMakeNoZero internal/bytealg.MakeNoZero
func bytealgMakeNoZero(n int) []byte {
	if n <= 0 {
		return nil
	}
	p := gcAllocNoScan(uintptr(n))
	return unsafe.Slice((*byte)(p), n)
}
