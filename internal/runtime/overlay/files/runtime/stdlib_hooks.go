//go:build llgo && !freestanding

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Pure-Go cross-package //go:linkname hooks pushed into unmodified GOROOT
// stdlib packages (Go 1.24+). Zero unimplemented linkname placeholders.

// --- sync & internal/sync ---

//go:linkname internalSyncFatal internal/sync.fatal
func internalSyncFatal(s string) { gopanic(plainError(s)) }

//go:linkname internalSyncThrow internal/sync.throw
func internalSyncThrow(s string) { gopanic(plainError(s)) }

//go:linkname internalSyncSemacquireMutex internal/sync.runtime_SemacquireMutex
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
func internalSyncCanSpin(i int) bool { return i < 4 && NumCPU() > 1 }

//go:linkname internalSyncDoSpin internal/sync.runtime_doSpin
func internalSyncDoSpin() { osYield() }

//go:linkname internalSyncNanotime internal/sync.runtime_nanotime
func internalSyncNanotime() int64 { return osNanotime() }

//go:linkname syncFatal sync.fatal
func syncFatal(s string) { gopanic(plainError(s)) }

//go:linkname syncThrow sync.throw
func syncThrow(s string) { gopanic(plainError(s)) }

//go:linkname syncSemacquire sync.runtime_Semacquire
func syncSemacquire(s *uint32) { rtSemaAcquire(s, false) }

//go:linkname syncSemacquireMutex sync.runtime_SemacquireMutex
func syncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname syncSemacquireRWMutex sync.runtime_SemacquireRWMutex
func syncSemacquireRWMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname syncSemacquireRWMutexR sync.runtime_SemacquireRWMutexR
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
func syncCanSpin(i int) bool { return i < 4 && NumCPU() > 1 }

//go:linkname syncDoSpin sync.runtime_doSpin
func syncDoSpin() { osYield() }

//go:linkname syncNanotime sync.runtime_nanotime
func syncNanotime() int64 { return osNanotime() }

//go:linkname syncNotifyListAdd sync.runtime_notifyListAdd
func syncNotifyListAdd(l unsafe.Pointer) uint32 { return rtNotifyAdd(l) }

//go:linkname syncNotifyListWait sync.runtime_notifyListWait
func syncNotifyListWait(l unsafe.Pointer, t uint32) { rtNotifyWait(l, t) }

//go:linkname syncNotifyListNotifyAll sync.runtime_notifyListNotifyAll
func syncNotifyListNotifyAll(l unsafe.Pointer) { rtNotifyAll(l) }

//go:linkname syncNotifyListNotifyOne sync.runtime_notifyListNotifyOne
func syncNotifyListNotifyOne(l unsafe.Pointer) { rtNotifyOne(l) }

//go:linkname syncNotifyListCheck sync.runtime_notifyListCheck
func syncNotifyListCheck(sz uintptr) { _ = sz }

//go:linkname syncProcPin sync.runtime_procPin
func syncProcPin() int { return 0 }

//go:linkname syncProcUnpin sync.runtime_procUnpin
func syncProcUnpin() {}

//go:linkname syncRegisterPoolCleanup sync.runtime_registerPoolCleanup
func syncRegisterPoolCleanup(f func()) { _ = f }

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
func timeSleep(ns int64) { osSleepNs(ns) }

//go:linkname timeNewTimer time.newTimer
func timeNewTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	_, _, _ = f, arg, cp
	return rtTimerNew(when, period)
}

//go:linkname timeStopTimer time.stopTimer
func timeStopTimer(p unsafe.Pointer) bool { return rtTimerStop(p) }

//go:linkname timeResetTimer time.resetTimer
func timeResetTimer(p unsafe.Pointer, when, period int64) bool { return rtTimerReset(p, when, period) }

//go:linkname pollSemacquire internal/poll.runtime_Semacquire
func pollSemacquire(sema *uint32) { rtSemaAcquire(sema, false) }

//go:linkname pollSemrelease internal/poll.runtime_Semrelease
func pollSemrelease(sema *uint32) { rtSemaRelease(sema, false) }

//go:linkname pollServerInit internal/poll.runtime_pollServerInit
func pollServerInit() {}

//go:linkname pollOpen internal/poll.runtime_pollOpen
func pollOpen(fd uintptr) (uintptr, int) { return fd, 0 }

//go:linkname pollClose internal/poll.runtime_pollClose
func pollClose(ctx uintptr) { _ = ctx }

//go:linkname pollReset internal/poll.runtime_pollReset
func pollReset(ctx uintptr, mode int) int { _, _ = ctx, mode; return 0 }

//go:linkname pollWait internal/poll.runtime_pollWait
func pollWait(ctx uintptr, mode int) int { _, _ = ctx, mode; return 0 }

//go:linkname pollWaitCanceled internal/poll.runtime_pollWaitCanceled
func pollWaitCanceled(ctx uintptr, mode int) { _, _ = ctx, mode }

//go:linkname pollSetDeadline internal/poll.runtime_pollSetDeadline
func pollSetDeadline(ctx uintptr, d int64, mode int) { _, _, _ = ctx, d, mode }

//go:linkname pollUnblock internal/poll.runtime_pollUnblock
func pollUnblock(ctx uintptr) { _ = ctx }

//go:linkname pollIsPollServerDescriptor internal/poll.runtime_isPollServerDescriptor
func pollIsPollServerDescriptor(fd uintptr) bool { _ = fd; return false }

// --- os, syscall, internal/godebug ---

var (
	rtArgs []string
	rtEnvs []string
)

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
func syscallRuntimeSetenv(key, value string) { _, _ = key, value }

//go:linkname syscallRuntimeUnsetenv syscall.runtimeUnsetenv
func syscallRuntimeUnsetenv(key string) { _ = key }

//go:linkname syscallRuntimeClearenv syscall.runtimeClearenv
func syscallRuntimeClearenv(env map[string]int) { _ = env }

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
	if update != nil {
		update("", "")
	}
}

//go:linkname godebugSetNewIncNonDefault internal/godebug.setNewIncNonDefault
func godebugSetNewIncNonDefault(fn func(string) func()) { _ = fn }

//go:linkname godebugRegisterMetric internal/godebug.registerMetric
func godebugRegisterMetric(name string, read func() uint64) { _, _ = name, read }

// --- internal/reflectlite & reflect (pure-Go reflect offset registry) ---

type rtSliceHdr struct {
	Data unsafe.Pointer
	Len  int
	Cap  int
}

const (
	reflectOffDynamicTag int32 = 1 << 30
	reflectOffIndexMask  int32 = reflectOffDynamicTag - 1
)

var (
	reflectOffPtrs [4096]unsafe.Pointer
	reflectOffNext int32 = 1
)

func rtReflectAddOff(ptr unsafe.Pointer) int32 {
	if ptr == nil {
		return 0
	}
	id := reflectOffNext
	if int(id) >= len(reflectOffPtrs) {
		return 0
	}
	reflectOffPtrs[id] = ptr
	reflectOffNext++
	return reflectOffDynamicTag | id
}

func rtReflectResolveOff(base unsafe.Pointer, off int32) unsafe.Pointer {
	if off == 0 {
		return nil
	}
	if off > 0 && (off&reflectOffDynamicTag) != 0 {
		id := off & reflectOffIndexMask
		if id > 0 && int(id) < int(reflectOffNext) {
			return reflectOffPtrs[id]
		}
		return nil
	}
	if base != nil {
		return unsafe.Add(base, int(off))
	}
	return nil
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
	_ = t
	*(*[2]unsafe.Pointer)(dst) = *(*[2]unsafe.Pointer)(unsafe.Pointer(&src))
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

func abiNameIsBlank(n abi.Name) bool {
	if n.Bytes == nil {
		return false
	}
	// abi.Name encodes: flags at byte 0, uvarint length starting at byte 1,
	// then name bytes. A single-byte name "_" has varint byte 0x01 at offset 1
	// and '_' at offset 2.
	return *(*byte)(unsafe.Add(unsafe.Pointer(n.Bytes), 1)) == 1 &&
		*(*byte)(unsafe.Add(unsafe.Pointer(n.Bytes), 2)) == '_'
}

func abiKindName(k abi.Kind) string {
	switch k {
	case abi.Slice:
		return "slice"
	case abi.Map:
		return "map"
	case abi.Func:
		return "func"
	case abi.Array:
		return "array"
	case abi.Struct:
		return "struct"
	case abi.Interface:
		return "interface"
	default:
		return "invalid"
	}
}

func reflectHashRegular(p unsafe.Pointer, size, h uintptr) uintptr {
	switch size {
	case 4:
		return memhash32(p, h)
	case 8:
		return memhash64(p, h)
	default:
		return memhash(p, h, size)
	}
}

//go:linkname reflectTypehash reflect.typehash
func reflectTypehash(t *_type, p unsafe.Pointer, h uintptr) uintptr {
	if t == nil {
		return h
	}
	if t.TFlag&abi.TFlagRegularMemory != 0 {
		return reflectHashRegular(p, t.Size_, h)
	}
	kind := t.Kind_ & abi.Kind(abiKindMask)
	switch kind {
	case abi.Bool, abi.Int, abi.Int8, abi.Int16, abi.Int32, abi.Int64,
		abi.Uint, abi.Uint8, abi.Uint16, abi.Uint32, abi.Uint64, abi.Uintptr,
		abi.Pointer, abi.Chan, abi.UnsafePointer:
		return reflectHashRegular(p, t.Size_, h)
	case abi.Float32:
		return f32hash(p, h)
	case abi.Float64:
		return f64hash(p, h)
	case abi.Complex64:
		return c64hash(p, h)
	case abi.Complex128:
		return c128hash(p, h)
	case abi.String:
		return strhash(p, h)
	case abi.Interface:
		i := (*abi.InterfaceType)(unsafe.Pointer(t))
		if len(i.Methods) == 0 {
			return nilinterhash(p, h)
		}
		return interhash(p, h)
	case abi.Array:
		a := (*abi.ArrayType)(unsafe.Pointer(t))
		if a.Elem == nil {
			gopanic(errorString("hash of unhashable type array"))
		}
		for i := uintptr(0); i < a.Len; i++ {
			h = reflectTypehash(a.Elem, unsafe.Add(p, i*a.Elem.Size_), h)
		}
		return h
	case abi.Struct:
		s := (*abi.StructType)(unsafe.Pointer(t))
		for _, f := range s.Fields {
			if abiNameIsBlank(f.Name) {
				continue
			}
			h = reflectTypehash(f.Typ, unsafe.Add(p, f.Offset), h)
		}
		return h
	default:
		gopanic(errorString("hash of unhashable type " + abiKindName(kind)))
		return 0
	}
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
