//go:build llgo && freestanding && embedded

package runtime

import "unsafe"

// Bare-metal-only stdlib and reflect linkname hooks for embedded targets
// (GOOS="none"). Target-independent hooks live in stdlib_hooks_common.go and
// stdlib_hooks_sched_common.go; unused hooks are stripped by --gc-sections.

var (
	divideError   error = errorString("integer divide by zero")
	overflowError error = errorString("integer overflow")
	zeroVal       [1024]byte

	bmStaticUint64s = [256]uint64{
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
)

func bmRand64() uint64 {
	x := bmRandState + 0x9e3779b97f4a7c15
	bmRandState = x
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func rand() uint64          { return bmRand64() }
func bootstrapRand() uint64 { return bmRand64() }
func randn(n uint32) uint32 { return rtFastrandn(n) }

func getStaticuint64s() *[256]uint64 { return &bmStaticUint64s }

// --- syscall, time, internal/godebug, internal/synctest ---

//go:linkname bmSyscallWriteFD syscall.bmWriteFD
//go:nosplit
func bmSyscallWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	return osWriteFD(fd, p, n)
}

//go:linkname bmSyscallSetenv syscall.runtimeSetenv
func bmSyscallSetenv(key, value string) { _, _ = key, value }

//go:linkname bmSyscallUnsetenv syscall.runtimeUnsetenv
func bmSyscallUnsetenv(key string) { _ = key }

//go:linkname bmSyscallClearenv syscall.runtimeClearenv
func bmSyscallClearenv(env map[string]int) { _ = env }

//go:linkname bmTimeRuntimeNow time.runtimeNow
func bmTimeRuntimeNow() (sec int64, nsec int32, mono int64) { return timeNow() }

//go:linkname bmTimeIsBubbled time.runtimeIsBubbled
func bmTimeIsBubbled() bool { return false }

//go:linkname bmGodebugSetUpdate internal/godebug.setUpdate
func bmGodebugSetUpdate(update func(string, string)) { _ = update }

//go:linkname bmGodebugSetNewInc internal/godebug.setNewIncNonDefault
func bmGodebugSetNewInc(fn func(string) func()) { _ = fn }

//go:linkname bmGodebugRegisterMetric internal/godebug.registerMetric
func bmGodebugRegisterMetric(name string, read func() uint64) { _, _ = name, read }

//go:linkname bmGodebugWrite internal/godebug.write
func bmGodebugWrite(fd uintptr, p unsafe.Pointer, n int32) int32 { return osWriteFD(fd, p, n) }

//go:linkname bmSynctestRun internal/synctest.Run
func bmSynctestRun(f func()) {
	if f != nil {
		f()
	}
}

//go:linkname bmSynctestIsInBubble internal/synctest.IsInBubble
func bmSynctestIsInBubble() bool { return false }

//go:linkname bmSynctestAssociate internal/synctest.associate
func bmSynctestAssociate(p unsafe.Pointer) int { _ = p; return 0 }

//go:linkname bmSynctestDisassociate internal/synctest.disassociate
func bmSynctestDisassociate(p unsafe.Pointer) { _ = p }

//go:linkname bmSynctestIsAssociated internal/synctest.isAssociated
func bmSynctestIsAssociated(p unsafe.Pointer) bool { _ = p; return false }

//go:linkname bmSynctestAcquire internal/synctest.acquire
func bmSynctestAcquire() any { return nil }

//go:linkname bmSynctestRelease internal/synctest.release
func bmSynctestRelease(b any) { _ = b }

//go:linkname bmSynctestInBubble internal/synctest.inBubble
func bmSynctestInBubble(b any, f func()) {
	_ = b
	if f != nil {
		f()
	}
}

// --- sync & internal/sync single-core spin hooks ---

//go:linkname bmInternalSyncCanSpin internal/sync.runtime_canSpin
//go:nosplit
func bmInternalSyncCanSpin(i int) bool { _ = i; return false }

//go:linkname bmInternalSyncDoSpin internal/sync.runtime_doSpin
//go:nosplit
func bmInternalSyncDoSpin() {}

//go:linkname bmSyncCanSpin sync.runtime_canSpin
//go:nosplit
func bmSyncCanSpin(i int) bool { _ = i; return false }

//go:linkname bmSyncDoSpin sync.runtime_doSpin
//go:nosplit
func bmSyncDoSpin() {}

// --- bare-metal reflect allocation, typelinks, and fsMap hooks ---

func bmNewobject(t *rtABIType) unsafe.Pointer {
	if t == nil || t.size == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	if t.ptrBytes == 0 {
		return gcAllocNoScan(t.size)
	}
	return gcAlloc(t.size, unsafe.Pointer(t))
}

func bmNewarray(t *rtABIType, n int) unsafe.Pointer {
	if n < 0 {
		gopanic(plainError("runtime: negative array length"))
	}
	if t == nil || t.size == 0 || n == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	const maxAlloc = ^uintptr(0) >> 1
	if uintptr(n) > maxAlloc/t.size {
		gopanic(plainError("runtime: array allocation overflow"))
	}
	total := t.size * uintptr(n)
	if t.ptrBytes == 0 {
		return gcAllocNoScan(total)
	}
	return gcAlloc(total, unsafe.Pointer(t))
}

func bmTypedmemmove(t *rtABIType, dst, src unsafe.Pointer) {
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

func bmTypedmemclr(t *rtABIType, ptr unsafe.Pointer) {
	if t == nil || ptr == nil || t.size == 0 {
		return
	}
	if t.ptrBytes > 0 {
		gcWriteBarrierRange(ptr, t.ptrBytes)
	}
	memclrNoHeapPointers(ptr, t.size)
}

//go:linkname bmReflectliteMaplen internal/reflectlite.maplen
func bmReflectliteMaplen(m unsafe.Pointer) int { return maplen(m) }

//go:linkname bmReflectliteUnsafeNew internal/reflectlite.unsafe_New
func bmReflectliteUnsafeNew(t *rtABIType) unsafe.Pointer {
	rtCheckReflectNotInHeap(t, "New")
	return bmNewobject(t)
}

//go:linkname bmReflectliteTypedmemmove internal/reflectlite.typedmemmove
func bmReflectliteTypedmemmove(t *rtABIType, dst, src unsafe.Pointer) { bmTypedmemmove(t, dst, src) }

//go:linkname bmReflectCompiledTypelinks reflect.compiledTypelinks
func bmReflectCompiledTypelinks() ([]unsafe.Pointer, [][]unsafe.Pointer) { return nil, nil }

//go:linkname bmReflectTypelinks reflect.typelinks
func bmReflectTypelinks() ([]unsafe.Pointer, [][]int32) { return nil, nil }

//go:linkname bmReflectResolveNameOff reflect.resolveNameOff
func bmReflectResolveNameOff(ptrInModule unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(ptrInModule, off)
}

//go:linkname bmReflectResolveTypeOff reflect.resolveTypeOff
func bmReflectResolveTypeOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}

//go:linkname bmReflectResolveTextOff reflect.resolveTextOff
func bmReflectResolveTextOff(rtype unsafe.Pointer, off int32) unsafe.Pointer {
	return rtReflectResolveOff(rtype, off)
}

//go:linkname bmReflectAddReflectOff reflect.addReflectOff
func bmReflectAddReflectOff(ptr unsafe.Pointer) int32 { return rtReflectAddOff(ptr) }

//go:linkname bmReflectUnsafeNew reflect.unsafe_New
func bmReflectUnsafeNew(t *rtABIType) unsafe.Pointer {
	rtCheckReflectNotInHeap(t, "New")
	return bmNewobject(t)
}

//go:linkname bmReflectUnsafeNewArray reflect.unsafe_NewArray
func bmReflectUnsafeNewArray(t *rtABIType, n int) unsafe.Pointer {
	rtCheckReflectNotInHeap(t, "NewArray")
	return bmNewarray(t, n)
}

//go:linkname bmReflectTypedmemmove reflect.typedmemmove
func bmReflectTypedmemmove(t *rtABIType, dst, src unsafe.Pointer) { bmTypedmemmove(t, dst, src) }

//go:linkname bmReflectTypedmemclr reflect.typedmemclr
func bmReflectTypedmemclr(t *rtABIType, ptr unsafe.Pointer) { bmTypedmemclr(t, ptr) }

//go:linkname bmReflectMakemap reflect.makemap
func bmReflectMakemap(t unsafe.Pointer, cap int) unsafe.Pointer {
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

//go:linkname bmReflectMaplen reflect.maplen
func bmReflectMaplen(m unsafe.Pointer) int { return maplen(m) }

//go:linkname bmReflectMapaccess reflect.mapaccess
func bmReflectMapaccess(t, m, key unsafe.Pointer) unsafe.Pointer {
	elem, ok := mapaccess2(t, m, key)
	if !ok {
		return nil
	}
	return elem
}

//go:linkname bmReflectMapaccessFaststr reflect.mapaccess_faststr
func bmReflectMapaccessFaststr(t, m unsafe.Pointer, key string) unsafe.Pointer {
	elem, ok := mapaccess2_faststr(t, m, key)
	if !ok {
		return nil
	}
	return elem
}

//go:linkname bmReflectMapassign0 reflect.mapassign0
func bmReflectMapassign0(t, m, key, elem unsafe.Pointer) {
	p := mapassign(t, m, key)
	if t != nil {
		mt := (*rtABIMapTypeHead)(t)
		bmTypedmemmove(mt.elem, p, elem)
	}
}

//go:linkname bmReflectMapassignFaststr0 reflect.mapassign_faststr0
func bmReflectMapassignFaststr0(t, m unsafe.Pointer, key string, elem unsafe.Pointer) {
	p := mapassign_faststr(t, m, key)
	if t != nil {
		mt := (*rtABIMapTypeHead)(t)
		bmTypedmemmove(mt.elem, p, elem)
	}
}

//go:linkname bmReflectMapdelete reflect.mapdelete
func bmReflectMapdelete(t, m, key unsafe.Pointer) { mapdelete(t, m, key) }

//go:linkname bmReflectMapdeleteFaststr reflect.mapdelete_faststr
func bmReflectMapdeleteFaststr(t, m unsafe.Pointer, key string) { mapdelete_faststr(t, m, key) }

//go:linkname bmReflectMapclear reflect.mapclear
func bmReflectMapclear(t, m unsafe.Pointer) { mapclear(t, m) }

//go:linkname bmReflectMapiterinit reflect.mapiterinit
func bmReflectMapiterinit(t, m, it unsafe.Pointer) { mapiterinit(t, m, it) }

//go:linkname bmReflectMapiternext reflect.mapiternext
func bmReflectMapiternext(it unsafe.Pointer) { mapiternext(it) }

//go:linkname bmReflectMapiterkey reflect.mapiterkey
func bmReflectMapiterkey(it unsafe.Pointer) unsafe.Pointer {
	if it == nil {
		return nil
	}
	return (*fsMapIter)(it).key
}

//go:linkname bmReflectMapiterelem reflect.mapiterelem
func bmReflectMapiterelem(it unsafe.Pointer) unsafe.Pointer {
	if it == nil {
		return nil
	}
	return (*fsMapIter)(it).elem
}

//go:linkname bmMapsClone maps.clone
func bmMapsClone(m any) any {
	ef := *(*efaceWord)(unsafe.Pointer(&m))
	if ef.typ == nil || ef.data == nil {
		return m
	}
	src := (*fsMap)(ef.data)
	dst := (*fsMap)(makemap(ef.typ, src.count, nil))
	mt := (*rtABIMapTypeHead)(ef.typ)
	for i := 0; i < src.cap; i++ {
		if *(*byte)(unsafe.Add(src.used, i)) != 0 {
			kp := fsSlotKey(src, i)
			ep := fsSlotElem(src, i)
			dp := mapassign(ef.typ, unsafe.Pointer(dst), kp)
			if mt != nil && mt.elem != nil {
				bmTypedmemmove(mt.elem, dp, ep)
			} else if src.elemSize > 0 {
				memmove(dp, ep, src.elemSize)
			}
		}
	}
	out := efaceWord{typ: ef.typ, data: unsafe.Pointer(dst)}
	return *(*any)(unsafe.Pointer(&out))
}

//go:linkname bmMapsIterNext internal/runtime/maps.bmIterNext
func bmMapsIterNext(it unsafe.Pointer) { mapiternext(it) }
