//go:build llgo && freestanding && wasm

package runtime

import "unsafe"

// Zero-dependency stdlib and reflect linkname hooks for WebAssembly
// freestanding targets (wasip1/wasm and js/wasm), enabling unmodified GOROOT
// reflect, fmt, io, sort, encoding/json, errors, bytes, sync, time, and os
// without introducing external package imports into freestanding runtime.

var (
	divideError   error = errorString("integer divide by zero")
	overflowError error = errorString("integer overflow")
	zeroVal       [1024]byte

	wasmStaticUint64s = [256]uint64{
		0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
		0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
		0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f,
		0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f,
		0x40, 0x41, 0x42, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f,
		0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x5b, 0x5c, 0x5d, 0x5e, 0x5f,
		0x60, 0x61, 0x62, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68, 0x69, 0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f,
		0x70, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78, 0x79, 0x7a, 0x7b, 0x7c, 0x7d, 0x7e, 0x7f,
		0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a, 0x8b, 0x8c, 0x8d, 0x8e, 0x8f,
		0x90, 0x91, 0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98, 0x99, 0x9a, 0x9b, 0x9c, 0x9d, 0x9e, 0x9f,
		0xa0, 0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7, 0xa8, 0xa9, 0xaa, 0xab, 0xac, 0xad, 0xae, 0xaf,
		0xb0, 0xb1, 0xb2, 0xb3, 0xb4, 0xb5, 0xb6, 0xb7, 0xb8, 0xb9, 0xba, 0xbb, 0xbc, 0xbd, 0xbe, 0xbf,
		0xc0, 0xc1, 0xc2, 0xc3, 0xc4, 0xc5, 0xc6, 0xc7, 0xc8, 0xc9, 0xca, 0xcb, 0xcc, 0xcd, 0xce, 0xcf,
		0xd0, 0xd1, 0xd2, 0xd3, 0xd4, 0xd5, 0xd6, 0xd7, 0xd8, 0xd9, 0xda, 0xdb, 0xdc, 0xdd, 0xde, 0xdf,
		0xe0, 0xe1, 0xe2, 0xe3, 0xe4, 0xe5, 0xe6, 0xe7, 0xe8, 0xe9, 0xea, 0xeb, 0xec, 0xed, 0xee, 0xef,
		0xf0, 0xf1, 0xf2, 0xf3, 0xf4, 0xf5, 0xf6, 0xf7, 0xf8, 0xf9, 0xfa, 0xfb, 0xfc, 0xfd, 0xfe, 0xff,
	}
	wasmRandState uint64 = 0x9e3779b97f4a7c15
)

func wasmRand64() uint64 {
	x := wasmRandState + 0x9e3779b97f4a7c15
	wasmRandState = x
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func rand() uint64          { return wasmRand64() }
func bootstrapRand() uint64 { return wasmRand64() }

func getStaticuint64s() *[256]uint64 { return &wasmStaticUint64s }

// --- sync & internal/sync ---

//go:linkname wasmInternalSyncCanSpin internal/sync.runtime_canSpin
//go:nosplit
func wasmInternalSyncCanSpin(i int) bool { _ = i; return false }

//go:linkname wasmInternalSyncDoSpin internal/sync.runtime_doSpin
//go:nosplit
func wasmInternalSyncDoSpin() {}

//go:linkname wasmSyncSemacquireWaitGroup sync.runtime_SemacquireWaitGroup
//go:nosplit
func wasmSyncSemacquireWaitGroup(s *uint32, synctestDurable bool) {
	_ = synctestDurable
	rtSemaAcquire(s, false)
}

//go:linkname wasmSyncSemrelease sync.runtime_Semrelease
func wasmSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_ = skipframes
	rtSemaRelease(s, handoff)
}

//go:linkname wasmSyncCanSpin sync.runtime_canSpin
//go:nosplit
func wasmSyncCanSpin(i int) bool { _ = i; return false }

//go:linkname wasmSyncDoSpin sync.runtime_doSpin
//go:nosplit
func wasmSyncDoSpin() {}

//go:linkname wasmSyncNotifyListWait sync.runtime_notifyListWait
//go:nosplit
func wasmSyncNotifyListWait(l unsafe.Pointer, t uint32) { rtNotifyWait(l, t) }

//go:linkname wasmSyncNotifyListNotifyAll sync.runtime_notifyListNotifyAll
func wasmSyncNotifyListNotifyAll(l unsafe.Pointer) { rtNotifyAll(l) }

//go:linkname wasmSyncNotifyListNotifyOne sync.runtime_notifyListNotifyOne
func wasmSyncNotifyListNotifyOne(l unsafe.Pointer) { rtNotifyOne(l) }

// --- time, os, syscall, internal/poll, internal/godebug ---

//go:linkname wasmTimeRuntimeNow time.runtimeNow
func wasmTimeRuntimeNow() (sec int64, nsec int32, mono int64) {
	return timeNow()
}

//go:linkname wasmTimeIsBubbled time.runtimeIsBubbled
func wasmTimeIsBubbled() bool { return false }

//go:linkname wasmTimeSleep time.Sleep
//go:nosplit
func wasmTimeSleep(ns int64) { rtSleepNs(ns) }

//go:linkname wasmTimeNewTimer time.newTimer
//go:nosplit
func wasmTimeNewTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	return rtTimerNewWithChan(when, period, f, arg, 0, cp)
}

//go:linkname wasmTimeStopTimer time.stopTimer
//go:nosplit
func wasmTimeStopTimer(p unsafe.Pointer) bool { return rtTimerStop(p) }

//go:linkname wasmTimeResetTimer time.resetTimer
//go:nosplit
func wasmTimeResetTimer(p unsafe.Pointer, when, period int64) bool {
	return rtTimerReset(p, when, period)
}

//go:linkname wasmPollServerInit internal/poll.runtime_pollServerInit
func wasmPollServerInit() {}

//go:linkname wasmPollOpen internal/poll.runtime_pollOpen
func wasmPollOpen(fd uintptr) (uintptr, int) { _ = fd; return 0, 0 }

//go:linkname wasmPollClose internal/poll.runtime_pollClose
func wasmPollClose(ctx uintptr) { _ = ctx }

//go:linkname wasmPollReset internal/poll.runtime_pollReset
func wasmPollReset(ctx uintptr, mode int) int { _, _ = ctx, mode; return 0 }

//go:linkname wasmPollWaitCanceled internal/poll.runtime_pollWaitCanceled
func wasmPollWaitCanceled(ctx uintptr, mode int) { _, _ = ctx, mode }

//go:linkname wasmPollSetDeadline internal/poll.runtime_pollSetDeadline
func wasmPollSetDeadline(ctx uintptr, d int64, mode int) { _, _, _ = ctx, d, mode }

//go:linkname wasmPollUnblock internal/poll.runtime_pollUnblock
func wasmPollUnblock(ctx uintptr) { _ = ctx }

//go:linkname wasmPollIsDesc internal/poll.runtime_isPollServerDescriptor
func wasmPollIsDesc(fd uintptr) bool { _ = fd; return false }

//go:linkname wasmOSRuntimeArgs os.runtime_args
func wasmOSRuntimeArgs() []string { return osWasmArgs() }

//go:linkname wasmOSBeforeExit os.runtime_beforeExit
func wasmOSBeforeExit(exitCode int) { _ = exitCode }

//go:linkname wasmOSSigpipe os.sigpipe
func wasmOSSigpipe() {}

//go:linkname wasmSyscallEnvs syscall.runtime_envs
func wasmSyscallEnvs() []string { return osWasmEnvs() }

//go:linkname wasmSyscallSetenv syscall.runtimeSetenv
func wasmSyscallSetenv(key, value string) { _, _ = key, value }

//go:linkname wasmSyscallUnsetenv syscall.runtimeUnsetenv
func wasmSyscallUnsetenv(key string) { _ = key }

//go:linkname wasmSyscallClearenv syscall.runtimeClearenv
func wasmSyscallClearenv(env map[string]int) { _ = env }

//go:linkname wasmGodebugSetUpdate internal/godebug.setUpdate
func wasmGodebugSetUpdate(update func(string, string)) { _ = update }

//go:linkname wasmGodebugSetNewInc internal/godebug.setNewIncNonDefault
func wasmGodebugSetNewInc(fn func(string) func()) { _ = fn }

//go:linkname wasmGodebugRegisterMetric internal/godebug.registerMetric
func wasmGodebugRegisterMetric(name string, read func() uint64) { _, _ = name, read }

// --- internal/reflectlite, reflect, maps, internal/runtime/maps ---

func wasmNewobject(t *rtABIType) unsafe.Pointer {
	if t == nil || t.size == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	if t.ptrBytes == 0 {
		return gcAllocNoScan(t.size)
	}
	return gcAlloc(t.size, unsafe.Pointer(t))
}

func wasmNewarray(t *rtABIType, n int) unsafe.Pointer {
	if n < 0 {
		gopanic(plainError("runtime: negative array length"))
	}
	if t == nil || t.size == 0 || n == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	if uintptr(n) > rtMaxAlloc/t.size {
		gopanic(plainError("runtime: array allocation overflow"))
	}
	total := t.size * uintptr(n)
	if t.ptrBytes == 0 {
		return gcAllocNoScan(total)
	}
	return gcAlloc(total, unsafe.Pointer(t))
}

func wasmTypedmemmove(t *rtABIType, dst, src unsafe.Pointer) {
	if dst == src || t == nil || t.size == 0 || dst == nil || src == nil {
		return
	}
	if t.ptrBytes > 0 {
		gcWriteBarrierRange(dst, t.ptrBytes)
	}
	memmove(dst, src, t.size)
	if t.ptrBytes > 0 {
		gcWriteBarrierRange(dst, t.ptrBytes)
	}
}

func wasmTypedmemclr(t *rtABIType, ptr unsafe.Pointer) {
	if t == nil || ptr == nil || t.size == 0 {
		return
	}
	if t.ptrBytes > 0 {
		gcWriteBarrierRange(ptr, t.ptrBytes)
	}
	memclrNoHeapPointers(ptr, t.size)
}

//go:linkname wasmReflectliteMaplen internal/reflectlite.maplen
func wasmReflectliteMaplen(m unsafe.Pointer) int { return maplen(m) }

//go:linkname wasmReflectliteUnsafeNew internal/reflectlite.unsafe_New
func wasmReflectliteUnsafeNew(t *rtABIType) unsafe.Pointer {
	rtCheckReflectNotInHeap(t, "New")
	return wasmNewobject(t)
}

//go:linkname wasmReflectliteTypedmemmove internal/reflectlite.typedmemmove
func wasmReflectliteTypedmemmove(t *rtABIType, dst, src unsafe.Pointer) {
	wasmTypedmemmove(t, dst, src)
}

//go:linkname wasmReflectUnsafeNew reflect.unsafe_New
func wasmReflectUnsafeNew(t *rtABIType) unsafe.Pointer {
	rtCheckReflectNotInHeap(t, "New")
	return wasmNewobject(t)
}

//go:linkname wasmReflectUnsafeNewArray reflect.unsafe_NewArray
func wasmReflectUnsafeNewArray(t *rtABIType, n int) unsafe.Pointer {
	rtCheckReflectNotInHeap(t, "NewArray")
	return wasmNewarray(t, n)
}

//go:linkname wasmReflectTypedmemmove reflect.typedmemmove
func wasmReflectTypedmemmove(t *rtABIType, dst, src unsafe.Pointer) {
	wasmTypedmemmove(t, dst, src)
}

//go:linkname wasmReflectTypedmemclr reflect.typedmemclr
func wasmReflectTypedmemclr(t *rtABIType, ptr unsafe.Pointer) { wasmTypedmemclr(t, ptr) }

//go:linkname wasmReflectMakemap reflect.makemap
func wasmReflectMakemap(t unsafe.Pointer, cap int) unsafe.Pointer {
	if t != nil {
		mt := (*rtABIMapTypeHead)(t)
		rtCheckReflectNotInHeap(mt.key, "MakeMap")
		rtCheckReflectNotInHeap(mt.elem, "MakeMap")
		if mt.key != nil && mt.key.equal == nil {
			gopanic(plainError("runtime.reflect_makemap: unsupported map key type"))
		}
	}
	return makemap(t, cap, nil)
}

//go:linkname wasmReflectMaplen reflect.maplen
func wasmReflectMaplen(m unsafe.Pointer) int { return maplen(m) }

//go:linkname wasmReflectMapaccess reflect.mapaccess
func wasmReflectMapaccess(t, m, key unsafe.Pointer) unsafe.Pointer {
	elem, ok := mapaccess2(t, m, key)
	if !ok {
		return nil
	}
	return elem
}

//go:linkname wasmReflectMapaccessFaststr reflect.mapaccess_faststr
func wasmReflectMapaccessFaststr(t, m unsafe.Pointer, key string) unsafe.Pointer {
	elem, ok := mapaccess2_faststr(t, m, key)
	if !ok {
		return nil
	}
	return elem
}

//go:linkname wasmReflectMapassign0 reflect.mapassign0
func wasmReflectMapassign0(t, m, key, elem unsafe.Pointer) {
	p := mapassign(t, m, key)
	if t != nil {
		mt := (*rtABIMapTypeHead)(t)
		wasmTypedmemmove(mt.elem, p, elem)
	}
}

//go:linkname wasmReflectMapassignFaststr0 reflect.mapassign_faststr0
func wasmReflectMapassignFaststr0(t, m unsafe.Pointer, key string, elem unsafe.Pointer) {
	p := mapassign_faststr(t, m, key)
	if t != nil {
		mt := (*rtABIMapTypeHead)(t)
		wasmTypedmemmove(mt.elem, p, elem)
	}
}

//go:linkname wasmReflectMapdelete reflect.mapdelete
func wasmReflectMapdelete(t, m, key unsafe.Pointer) { mapdelete(t, m, key) }

//go:linkname wasmReflectMapdeleteFaststr reflect.mapdelete_faststr
func wasmReflectMapdeleteFaststr(t, m unsafe.Pointer, key string) {
	mapdelete_faststr(t, m, key)
}

//go:linkname wasmReflectMapclear reflect.mapclear
func wasmReflectMapclear(t, m unsafe.Pointer) { mapclear(t, m) }

//go:linkname wasmReflectMapiterinit reflect.mapiterinit
func wasmReflectMapiterinit(t, m, it unsafe.Pointer) { mapiterinit(t, m, it) }

//go:linkname wasmReflectMapiternext reflect.mapiternext
func wasmReflectMapiternext(it unsafe.Pointer) { mapiternext(it) }

//go:linkname wasmReflectMapIterStart reflect.mapIterStart
func wasmReflectMapIterStart(t, m, it unsafe.Pointer) { mapiterinit(t, m, it) }

//go:linkname wasmReflectMapIterNext reflect.mapIterNext
func wasmReflectMapIterNext(it unsafe.Pointer) { mapiternext(it) }

//go:linkname wasmReflectMapiterkey reflect.mapiterkey
func wasmReflectMapiterkey(it unsafe.Pointer) unsafe.Pointer {
	if it == nil {
		return nil
	}
	return (*fsMapIter)(it).key
}

//go:linkname wasmReflectMapiterelem reflect.mapiterelem
func wasmReflectMapiterelem(it unsafe.Pointer) unsafe.Pointer {
	if it == nil {
		return nil
	}
	return (*fsMapIter)(it).elem
}

//go:linkname wasmMapsClone maps.clone
func wasmMapsClone(m any) any {
	ef := *(*efaceWord)(unsafe.Pointer(&m))
	if ef.typ == nil || ef.data == nil {
		return m
	}
	src := (*fsMap)(ef.data)
	dst := (*fsMap)(makemap(ef.typ, src.count, nil))
	for i := 0; i < src.cap; i++ {
		if *(*byte)(unsafe.Add(src.used, i)) != 0 {
			kp := fsSlotKey(src, i)
			ep := fsSlotElem(src, i)
			dp := mapassign(ef.typ, unsafe.Pointer(dst), kp)
			if src.elemSize > 0 {
				memmove(dp, ep, src.elemSize)
			}
		}
	}
	out := efaceWord{typ: ef.typ, data: unsafe.Pointer(dst)}
	return *(*any)(unsafe.Pointer(&out))
}

//go:linkname wasmMapsErrNilAssign internal/runtime/maps.errNilAssign
var wasmMapsErrNilAssign error = plainError("assignment to entry in nil map")

//go:linkname wasmMapsFatal internal/runtime/maps.fatal
func wasmMapsFatal(s string) {
	rtFatalWrite("fatal error: ")
	rtFatalWrite(s)
	rtFatalWrite("\n")
	osExit(2)
}

//go:linkname wasmMapsRand internal/runtime/maps.rand
func wasmMapsRand() uint64 { return wasmRand64() }

//go:linkname wasmMapsNewobject internal/runtime/maps.newobject
func wasmMapsNewobject(t *rtABIType) unsafe.Pointer { return wasmNewobject(t) }

//go:linkname wasmMapsNewarray internal/runtime/maps.newarray
func wasmMapsNewarray(t *rtABIType, n int) unsafe.Pointer { return wasmNewarray(t, n) }

//go:linkname wasmMapsTypedmemmove internal/runtime/maps.typedmemmove
func wasmMapsTypedmemmove(t *rtABIType, dst, src unsafe.Pointer) {
	wasmTypedmemmove(t, dst, src)
}

//go:linkname wasmMapsTypedmemclr internal/runtime/maps.typedmemclr
func wasmMapsTypedmemclr(t *rtABIType, ptr unsafe.Pointer) { wasmTypedmemclr(t, ptr) }

//go:linkname wasmMapsTypeString internal/runtime/maps.typeString
func wasmMapsTypeString(t *rtABIType) string { return rtTypeName(t) }
