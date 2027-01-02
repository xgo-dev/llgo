//go:build llgo && (!freestanding || wasm)

package runtime

import "unsafe"

// Pure-Go cross-package //go:linkname hooks shared identically by hosted
// (!freestanding) and WebAssembly freestanding (freestanding && wasm) builds.
// Kept zero-dependency (unsafe only) so freestanding Wasm runtime builds
// introduce no external package imports.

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

//go:linkname syncNanotime sync.runtime_nanotime
func syncNanotime() int64 { return osNanotime() }

//go:linkname syncNotifyListAdd sync.runtime_notifyListAdd
func syncNotifyListAdd(l unsafe.Pointer) uint32 { return rtNotifyAdd(l) }

//go:linkname syncProcPin sync.runtime_procPin
//go:nosplit
func syncProcPin() int { return rtSyncProcPin() }

//go:linkname syncProcUnpin sync.runtime_procUnpin
//go:nosplit
func syncProcUnpin() { rtSyncProcUnpin() }

// --- time, internal/poll, os, syscall ---

//go:linkname timeNow time.now
func timeNow() (sec int64, nsec int32, mono int64) {
	sec, nsec = osWalltime()
	return sec, nsec, osNanotime()
}

//go:linkname pollSemacquire internal/poll.runtime_Semacquire
//go:nosplit
func pollSemacquire(sema *uint32) { rtSemaAcquire(sema, false) }

//go:linkname pollSemrelease internal/poll.runtime_Semrelease
func pollSemrelease(sema *uint32) { rtSemaRelease(sema, false) }

//go:linkname pollWait internal/poll.runtime_pollWait
//go:nosplit
func pollWait(ctx uintptr, mode int) int { return rtPollWait(ctx, mode) }

//go:linkname osIgnoreSIGSYS os.ignoreSIGSYS
func osIgnoreSIGSYS() {}

//go:linkname osRestoreSIGSYS os.restoreSIGSYS
func osRestoreSIGSYS() {}

//go:linkname syscallNow syscall.now
func syscallNow() (sec int64, nsec int32) {
	return osWalltime()
}

//go:linkname syscallGetpagesize syscall.Getpagesize
func syscallGetpagesize() int { return osPageSize() }

// --- internal/reflectlite & reflect ---

type rtSliceHdr struct {
	Data unsafe.Pointer
	Len  int
	Cap  int
}

func rtIfaceE2I(t *rtABIType, src any, dst unsafe.Pointer) {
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

//go:linkname reflectliteIfaceE2I internal/reflectlite.ifaceE2I
func reflectliteIfaceE2I(t *rtABIType, src any, dst unsafe.Pointer) { rtIfaceE2I(t, src, dst) }

//go:linkname reflectMemmove reflect.memmove
func reflectMemmove(to, from unsafe.Pointer, n uintptr) { memmove(to, from, n) }

//go:linkname reflectMemclrNoHeapPointers reflect.memclrNoHeapPointers
func reflectMemclrNoHeapPointers(ptr unsafe.Pointer, n uintptr) { memclrNoHeapPointers(ptr, n) }

//go:linkname reflectTypehash reflect.typehash
func reflectTypehash(t *rtABIType, p unsafe.Pointer, h uintptr) uintptr {
	return rtTypeHash(t, p, h)
}

//go:linkname reflectUnsafeslice reflect.unsafeslice
func reflectUnsafeslice(et *rtABIType, ptr unsafe.Pointer, n int) {
	if n < 0 {
		gopanic(plainError("unsafe.Slice: len out of range"))
	}
	if ptr == nil && n > 0 {
		gopanic(plainError("unsafe.Slice: ptr is nil and len is not zero"))
	}
	if et != nil && et.size > 0 && uintptr(n) > (^uintptr(0))/et.size {
		gopanic(plainError("unsafe.Slice: len out of range"))
	}
}

//go:linkname reflectVerifyNotInHeapPtr reflect.verifyNotInHeapPtr
func reflectVerifyNotInHeapPtr(p uintptr) bool { _ = p; return true }

//go:linkname reflectAdjustAIXGCData reflect.adjustAIXGCDataForRuntime
//go:nosplit
func reflectAdjustAIXGCData(addr *byte) *byte { return addr }

//go:linkname reflectTypedmemclrpartial reflect.typedmemclrpartial
func reflectTypedmemclrpartial(t *rtABIType, ptr unsafe.Pointer, off, size uintptr) {
	// Per Go's reflect.typedmemclrpartial ABI, ptr already points off bytes
	// into the value; do not re-apply off.
	_ = off
	if ptr == nil || size == 0 {
		return
	}
	if t != nil && t.ptrBytes > 0 {
		gcWriteBarrierRange(ptr, size)
	}
	memclrNoHeapPointers(ptr, size)
}

//go:linkname reflectTypedarrayclear reflect.typedarrayclear
func reflectTypedarrayclear(elemT *rtABIType, ptr unsafe.Pointer, n int) {
	if elemT == nil || ptr == nil || n <= 0 || elemT.size == 0 {
		return
	}
	total := elemT.size * uintptr(n)
	if elemT.ptrBytes > 0 {
		wbSize := uintptr(n-1)*elemT.size + elemT.ptrBytes
		gcWriteBarrierRange(ptr, wbSize)
	}
	memclrNoHeapPointers(ptr, total)
}

//go:linkname reflectTypedslicecopy reflect.typedslicecopy
func reflectTypedslicecopy(elemT *rtABIType, dst, src rtSliceHdr) int {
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
	if elemT.size == 0 || dst.Data == nil || src.Data == nil || dst.Data == src.Data {
		return n
	}
	total := elemT.size * uintptr(n)
	var wbSize uintptr
	if elemT.ptrBytes > 0 {
		wbSize = uintptr(n-1)*elemT.size + elemT.ptrBytes
		gcWriteBarrierRange(dst.Data, wbSize)
	}
	memmove(dst.Data, src.Data, total)
	if wbSize > 0 {
		gcWriteBarrierRange(dst.Data, wbSize)
	}
	return n
}

//go:linkname reflectGrowslice reflect.growslice
func reflectGrowslice(elemT *rtABIType, old rtSliceHdr, num int) rtSliceHdr {
	rtCheckReflectNotInHeap(elemT, "Growslice")
	var newCap int
	nd := growsliceImpl(old.Data, old.Len, old.Cap, num, elemT.size, unsafe.Pointer(elemT), &newCap, elemT.ptrBytes == 0)
	return rtSliceHdr{Data: nd, Len: old.Len, Cap: newCap}
}

//go:linkname reflectIfaceE2I reflect.ifaceE2I
func reflectIfaceE2I(t *rtABIType, src any, dst unsafe.Pointer) { rtIfaceE2I(t, src, dst) }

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

// --- internal/abi, internal/bytealg, internal/runtime/sys ---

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
