//go:build llgo && !(embedded && gc_nogc) && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go GC finalizer (SetFinalizer) and cleanup (AddCleanup / Cleanup.Stop)
// registry integrated with the tri-color mark-sweep collector.
//
// All package globals are prefixed with `gcFin` so lower's isGCTrackedGlobal
// excludes them from automatic strong-root scanning; instead, gcScanFinRoots
// explicitly shades only finalizer/cleanup closures and already-queued entries
// without strongly rooting tracked objects until they become unreachable.
// When no finalizers or cleanups are registered, GC mark/sweep incurs zero work.

const (
	gcFinKindFinalizer uint8 = 1
	gcFinKindCleanup   uint8 = 2
)

type gcFinEntry struct {
	objBase      unsafe.Pointer // GC heap object base address (from gcFindObject)
	objPtr       unsafe.Pointer // Original pointer passed to SetFinalizer
	fn           unsafe.Pointer // *funcval for finalizer func(*T)/func(I) or cleanup func()
	objTyp       *rtABIType     // Concrete *T type for interface-typed SetFinalizer
	fnArgIface   unsafe.Pointer // Precomputed *rtABIITab for non-empty interface SetFinalizer
	id           uint64         // Unique ID for AddCleanup / Cleanup.Stop (0 for SetFinalizer)
	kind         uint8          // gcFinKindFinalizer or gcFinKindCleanup
	argMode      uint8          // 0 = direct pointer arg, 1 = empty interface (any), 2 = non-empty interface
	outSRetBytes uintptr        // aligned sret return size in bytes (0 if finalizer does not use sret)
}

const (
	gcFinArgPtr   uint8 = 0
	gcFinArgEface uint8 = 1
	gcFinArgIface uint8 = 2

	gcFinSRetSmallBytes  uintptr = 256
	gcFinSRetMediumBytes uintptr = 65544   // > 64 KiB maxStackSlotBytes: heap-allocated on demand
	gcFinSRetLargeBytes  uintptr = 1 << 20 // 1 MiB: heap-allocated on demand
	gcFinSRetHugeBytes   uintptr = 16 << 20
)

var (
	gcFinLock rtMutex

	gcFinBoot [64]gcFinEntry
	gcFinPtr  *gcFinEntry
	gcFinLen  uintptr
	gcFinCap  uintptr
	gcFinOSB  uintptr

	gcFinPendBoot [64]gcFinEntry
	gcFinPendPtr  *gcFinEntry
	gcFinPendHead uintptr
	gcFinPendLen  uintptr
	gcFinPendCap  uintptr
	gcFinPendOSB  uintptr

	gcFinNextID    uint64
	gcFinScheduled bool
)

//go:nosplit
func gcFinEntryAt(base *gcFinEntry, i uintptr) *gcFinEntry {
	return (*gcFinEntry)(unsafe.Add(unsafe.Pointer(base), i*unsafe.Sizeof(gcFinEntry{})))
}

//go:nosplit
func gcFinEnsureCap(ptr **gcFinEntry, length, capVal, osBytes *uintptr, boot *gcFinEntry, bootCap uintptr) {
	if *ptr == nil {
		*ptr = boot
		*capVal = bootCap
	}
	if *length < *capVal {
		return
	}
	entrySz := unsafe.Sizeof(gcFinEntry{})
	newCap := (*capVal) * 2
	newBytes, ok := gcAlignPage(newCap * entrySz)
	if !ok {
		rtOOM()
	}
	newBuf := osAllocPages(newBytes)
	if newBuf == nil {
		rtOOM()
	}
	memmove(newBuf, unsafe.Pointer(*ptr), (*length)*entrySz)
	if *osBytes > 0 {
		osFreePages(unsafe.Pointer(*ptr), *osBytes)
	}
	*ptr = (*gcFinEntry)(newBuf)
	*capVal = newBytes / entrySz
	*osBytes = newBytes
}

//go:nosplit
func gcFinPush(e gcFinEntry) {
	gcFinEnsureCap(&gcFinPtr, &gcFinLen, &gcFinCap, &gcFinOSB, &gcFinBoot[0], uintptr(len(gcFinBoot)))
	*gcFinEntryAt(gcFinPtr, gcFinLen) = e
	gcFinLen++
}

//go:nosplit
func gcFinRemoveAt(i uintptr) {
	last := gcFinLen - 1
	if i != last {
		*gcFinEntryAt(gcFinPtr, i) = *gcFinEntryAt(gcFinPtr, last)
	}
	memclrNoHeapPointers(unsafe.Pointer(gcFinEntryAt(gcFinPtr, last)), unsafe.Sizeof(gcFinEntry{}))
	gcFinLen = last
}

//go:nosplit
func gcFinPendEnsureCap() {
	if gcFinPendPtr == nil {
		gcFinPendPtr = &gcFinPendBoot[0]
		gcFinPendCap = uintptr(len(gcFinPendBoot))
		gcFinPendHead = 0
	}
	if gcFinPendLen < gcFinPendCap {
		return
	}
	entrySz := unsafe.Sizeof(gcFinEntry{})
	newCap := gcFinPendCap * 2
	newBytes, ok := gcAlignPage(newCap * entrySz)
	if !ok {
		rtOOM()
	}
	newBuf := osAllocPages(newBytes)
	if newBuf == nil {
		rtOOM()
	}
	// Linearize wrapped ring segments into [0, gcFinPendLen).
	first := gcFinPendCap - gcFinPendHead
	if first > gcFinPendLen {
		first = gcFinPendLen
	}
	memmove(newBuf, unsafe.Pointer(gcFinEntryAt(gcFinPendPtr, gcFinPendHead)), first*entrySz)
	if rem := gcFinPendLen - first; rem > 0 {
		memmove(unsafe.Add(newBuf, first*entrySz), unsafe.Pointer(gcFinPendPtr), rem*entrySz)
	}
	if gcFinPendOSB > 0 {
		osFreePages(unsafe.Pointer(gcFinPendPtr), gcFinPendOSB)
	}
	gcFinPendPtr = (*gcFinEntry)(newBuf)
	gcFinPendCap = newBytes / entrySz
	gcFinPendOSB = newBytes
	gcFinPendHead = 0
}

//go:nosplit
func gcFinPendPush(e gcFinEntry) {
	gcFinPendEnsureCap()
	tail := gcFinPendHead + gcFinPendLen
	if tail >= gcFinPendCap {
		tail -= gcFinPendCap
	}
	*gcFinEntryAt(gcFinPendPtr, tail) = e
	gcFinPendLen++
}

// Caller holds gcFinLock.
//
//go:nosplit
func gcPopPendingFinalizerLocked() (gcFinEntry, bool) {
	if gcFinPendLen == 0 || gcFinPendPtr == nil {
		return gcFinEntry{}, false
	}
	// O(1) FIFO ring pop preserves registration/trigger order across finalizers and cleanups.
	slot := gcFinEntryAt(gcFinPendPtr, gcFinPendHead)
	e := *slot
	memclrNoHeapPointers(unsafe.Pointer(slot), unsafe.Sizeof(gcFinEntry{}))
	gcFinPendHead++
	if gcFinPendHead >= gcFinPendCap {
		gcFinPendHead = 0
	}
	gcFinPendLen--
	if gcFinPendLen == 0 {
		gcFinPendHead = 0
	}
	return e, true
}

//go:nosplit
func gcIsMarked(ptr unsafe.Pointer) bool {
	if ptr == nil {
		return false
	}
	sp, slot, _, ok := gcFindObject(ptr)
	if !ok {
		return false
	}
	return (sp.markBits[slot>>6] & (uint64(1) << uint64(slot&63))) != 0
}

// gcScanFinRoots shades closures of registered finalizers/cleanups (so their
// captured arguments stay alive without strongly rooting tracked objects) and
// shades pending closures, plus target objects for pending SetFinalizer entries
// (pending AddCleanup entries do not root their target objects).
//
//go:nosplit
func gcScanFinRoots() {
	if gcFinLen > 0 && gcFinPtr != nil {
		for i := uintptr(0); i < gcFinLen; i++ {
			e := gcFinEntryAt(gcFinPtr, i)
			if e.fn != nil {
				gcShade(e.fn)
			}
			if e.fnArgIface != nil {
				gcShade(e.fnArgIface)
			}
		}
	}
	if gcFinPendLen > 0 && gcFinPendPtr != nil && gcFinPendCap > 0 {
		idx := gcFinPendHead
		for k := uintptr(0); k < gcFinPendLen; k++ {
			e := gcFinEntryAt(gcFinPendPtr, idx)
			if e.fn != nil {
				gcShade(e.fn)
			}
			if e.fnArgIface != nil {
				gcShade(e.fnArgIface)
			}
			if e.kind == gcFinKindFinalizer {
				if e.objBase != nil {
					gcShade(e.objBase)
				}
				if e.objPtr != nil && e.objPtr != e.objBase {
					gcShade(e.objPtr)
				}
			}
			idx++
			if idx >= gcFinPendCap {
				idx = 0
			}
		}
	}
}

// gcProcessFinalizers runs at the end of GC mark (before sweep). It detects
// unreachable tracked objects:
//  0. Outgoing pointers of unmarked SetFinalizer targets are scanned and
//     drained WITHOUT marking those targets themselves, enforcing Go's
//     dependency ordering: if A -> B and both have finalizers, B becomes marked
//     reachable from A so only A runs in this cycle (regardless of registration
//     order) and resurrection of A keeps B alive.
//  1. Remaining unmarked SetFinalizer targets are moved to the pending queue
//     and shaded transitively so the finalized object survives sweep.
//  2. Unmarked AddCleanup targets are moved to the pending queue without
//     shading the target object so it can be swept in this same cycle.
//
//go:nosplit
func gcProcessFinalizers() {
	if gcFinLen == 0 || gcFinPtr == nil {
		return
	}

	// Pass 0: Propagate reachability from unmarked SetFinalizer targets to
	// their outgoing children without marking the targets themselves.
	scannedChildren := false
	for i := uintptr(0); i < gcFinLen; i++ {
		e := gcFinEntryAt(gcFinPtr, i)
		if e.kind == gcFinKindFinalizer && e.objBase != nil && !gcIsMarked(e.objBase) {
			if sp, slot, _, ok := gcFindObject(e.objBase); ok {
				gcScanObjectSlot(sp, slot)
				scannedChildren = true
			}
		}
	}
	if scannedChildren {
		gcDrainMarkStack()
	}

	// Pass 1: Enqueue still-unmarked SetFinalizer roots (resurrect target).
	resurrected := false
	for i := uintptr(0); i < gcFinLen; {
		e := gcFinEntryAt(gcFinPtr, i)
		if e.kind == gcFinKindFinalizer && !gcIsMarked(e.objBase) {
			entry := *e
			gcFinRemoveAt(i)
			gcFinPendPush(entry)
			if entry.fn != nil {
				gcShade(entry.fn)
			}
			if entry.fnArgIface != nil {
				gcShade(entry.fnArgIface)
			}
			if entry.objBase != nil {
				gcShade(entry.objBase)
			}
			resurrected = true
			continue
		}
		i++
	}
	if resurrected {
		gcDrainMarkStack()
	}

	// Pass 2: AddCleanup entries (do not resurrect target object).
	for i := uintptr(0); i < gcFinLen; {
		e := gcFinEntryAt(gcFinPtr, i)
		if e.kind == gcFinKindCleanup && !gcIsMarked(e.objBase) {
			entry := *e
			gcFinRemoveAt(i)
			gcFinPendPush(entry)
			if entry.fn != nil {
				gcShade(entry.fn)
			}
			continue
		}
		i++
	}
}

func gcInvokeFinalizer(e gcFinEntry) {
	if e.fn == nil {
		return
	}
	if e.kind == gcFinKindCleanup {
		var f func()
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
		f()
		return
	}
	switch e.argMode {
	case gcFinArgEface:
		var arg any
		*(*efaceWord)(unsafe.Pointer(&arg)) = efaceWord{
			typ:  unsafe.Pointer(e.objTyp),
			data: e.objPtr,
		}
		if e.outSRetBytes > 0 {
			switch {
			case e.outSRetBytes <= gcFinSRetSmallBytes:
				var f func(any) [32]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(arg)
			case e.outSRetBytes <= gcFinSRetMediumBytes:
				var f func(any) [8193]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(arg)
			case e.outSRetBytes <= gcFinSRetLargeBytes:
				var f func(any) [131072]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(arg)
			case e.outSRetBytes <= gcFinSRetHugeBytes:
				var f func(any) [2097152]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(arg)
			default:
				buf := gcAllocNoScan(e.outSRetBytes)
				var f func(unsafe.Pointer, any)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				f(buf, arg)
			}
			return
		}
		var f func(any)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
		f(arg)
	case gcFinArgIface:
		iv := ifaceWord{tab: e.fnArgIface, data: e.objPtr}
		if e.outSRetBytes > 0 {
			switch {
			case e.outSRetBytes <= gcFinSRetSmallBytes:
				var f func(ifaceWord) [32]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(iv)
			case e.outSRetBytes <= gcFinSRetMediumBytes:
				var f func(ifaceWord) [8193]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(iv)
			case e.outSRetBytes <= gcFinSRetLargeBytes:
				var f func(ifaceWord) [131072]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(iv)
			case e.outSRetBytes <= gcFinSRetHugeBytes:
				var f func(ifaceWord) [2097152]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(iv)
			default:
				buf := gcAllocNoScan(e.outSRetBytes)
				var f func(unsafe.Pointer, ifaceWord)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				f(buf, iv)
			}
			return
		}
		var f func(ifaceWord)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
		f(iv)
	default:
		if e.outSRetBytes > 0 {
			switch {
			case e.outSRetBytes <= gcFinSRetSmallBytes:
				var f func(unsafe.Pointer) [32]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(e.objPtr)
			case e.outSRetBytes <= gcFinSRetMediumBytes:
				var f func(unsafe.Pointer) [8193]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(e.objPtr)
			case e.outSRetBytes <= gcFinSRetLargeBytes:
				var f func(unsafe.Pointer) [131072]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(e.objPtr)
			case e.outSRetBytes <= gcFinSRetHugeBytes:
				var f func(unsafe.Pointer) [2097152]uint64
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				_ = f(e.objPtr)
			default:
				buf := gcAllocNoScan(e.outSRetBytes)
				var f func(unsafe.Pointer, unsafe.Pointer)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
				f(buf, e.objPtr)
			}
			return
		}
		var f func(unsafe.Pointer)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
		f(e.objPtr)
	}
}

func gcFinalizerLoop() {
	for {
		gcFinLock.lock()
		e, ok := gcPopPendingFinalizerLocked()
		if !ok {
			gcFinScheduled = false
			gcFinLock.unlock()
			return
		}
		gcFinLock.unlock()
		gcInvokeFinalizer(e)
	}
}

// gcScheduleFinalizers enqueues the dedicated asynchronous finalizer/cleanup
// worker goroutine onto the scheduler runqueue when pending entries exist after
// sweep completes (never executing user finalizers/cleanups inline on the
// collecting goroutine, matching doc/design/04-precise-gc.md).
//
//go:nosplit
func gcScheduleFinalizers() {
	gcFinLock.lock()
	if gcFinPendLen == 0 || gcFinScheduled {
		gcFinLock.unlock()
		return
	}
	gcFinScheduled = true
	gcFinLock.unlock()
	_ = rtCurrentG()
	rtEnableMultiM()
	mp := rtCurrentM()
	mp.scratchFn0 = gcFinalizerLoop
	fnPtr := *(*unsafe.Pointer)(unsafe.Pointer(&mp.scratchFn0))
	mp.scratchFn0 = nil
	gp := rtAllocG()
	gp.fn = fnPtr
	gp.isFuncVal = true
	gp.status = gRunnable
	rtIncNumG()
	runqPut(gp, false)
	rtWakeP()
}

func rtFuncTypeParam0(ft *rtABIFuncType) *rtABIType {
	if ft == nil || ft.inCount == 0 {
		return nil
	}
	off := unsafe.Sizeof(rtABIFuncType{})
	if (ft.tflag & abiTFlagUncommon) != 0 {
		off += unsafe.Sizeof(rtABIUncommonType{})
	}
	return *(**rtABIType)(unsafe.Add(unsafe.Pointer(ft), off))
}

// rtFuncTypeResultInfo computes whether ft's return values require an LLVM sret
// pointer buffer (matching lowerCallSig: any single aggregate > 64 B or
// multi-return tuple > 64 B) and the total aligned return buffer size.
func rtFuncTypeResultInfo(ft *rtABIFuncType) (useSRet bool, totalBytes uintptr) {
	if ft == nil {
		return false, 0
	}
	nOut := int(ft.outCount &^ (1 << 15))
	if nOut == 0 {
		return false, 0
	}
	off := unsafe.Sizeof(rtABIFuncType{})
	if (ft.tflag & abiTFlagUncommon) != 0 {
		off += unsafe.Sizeof(rtABIUncommonType{})
	}
	off += uintptr(ft.inCount) * unsafe.Sizeof(uintptr(0))
	const maxScalarAggBytes uintptr = 64
	var curOff uintptr
	var maxAlign uintptr = 1
	for i := 0; i < nOut; i++ {
		rt := *(**rtABIType)(unsafe.Add(unsafe.Pointer(ft), off+uintptr(i)*unsafe.Sizeof(uintptr(0))))
		if rt == nil {
			continue
		}
		k := rt.kind & abiKindMask
		if (k == abiKindStruct || k == abiKindArray) && rt.size > maxScalarAggBytes {
			useSRet = true
		}
		al := uintptr(rt.align)
		if al == 0 {
			al = 1
		}
		if al > maxAlign {
			maxAlign = al
		}
		curOff = (curOff + al - 1) &^ (al - 1)
		curOff += rt.size
	}
	totalBytes = (curOff + maxAlign - 1) &^ (maxAlign - 1)
	if nOut >= 2 && totalBytes > maxScalarAggBytes {
		useSRet = true
	}
	return useSRet, totalBytes
}

func SetFinalizer(obj any, finalizer any) {
	ef := *(*efaceWord)(unsafe.Pointer(&obj))
	if ef.typ == nil {
		rtRuntimeErrorPanic("runtime.SetFinalizer: cannot pass nil to SetFinalizer")
		return
	}
	ot := (*rtABIType)(ef.typ)
	if (ot.kind & abiKindMask) != abiKindPointer {
		rtRuntimeErrorPanic("runtime.SetFinalizer: cannot pass " + rtTypeName(ot) + " to SetFinalizer")
		return
	}
	objPtr := ef.data
	if objPtr == nil {
		rtRuntimeErrorPanic("runtime.SetFinalizer: cannot pass nil to SetFinalizer")
		return
	}
	gcHeapLock.lock()
	_, _, base, ok := gcFindObject(objPtr)
	gcHeapLock.unlock()
	if !ok {
		// Non-heap object (e.g. static global or zero-sized allocation):
		// match Go runtime by ignoring quietly rather than crashing.
		return
	}

	ff := *(*efaceWord)(unsafe.Pointer(&finalizer))
	if ff.typ == nil || ff.data == nil {
		gcFinLock.lock()
		for i := uintptr(0); i < gcFinLen; i++ {
			e := gcFinEntryAt(gcFinPtr, i)
			if e.kind == gcFinKindFinalizer && e.objBase == base {
				gcFinRemoveAt(i)
				gcFinLock.unlock()
				return
			}
		}
		gcFinLock.unlock()
		return
	}
	ft := (*rtABIType)(ff.typ)
	if (ft.kind & abiKindMask) != abiKindFunc {
		rtRuntimeErrorPanic("runtime.SetFinalizer: second argument is " + rtTypeName(ft) + ", not a function")
		return
	}
	funcT := (*rtABIFuncType)(unsafe.Pointer(ft))
	if funcT.inCount != 1 || (funcT.outCount&(1<<15)) != 0 {
		rtRuntimeErrorPanic("runtime.SetFinalizer: cannot pass " + rtTypeName(ot) + " to finalizer " + rtTypeName(ft))
		return
	}

	argT := rtFuncTypeParam0(funcT)
	if argT == nil {
		rtRuntimeErrorPanic("runtime.SetFinalizer: cannot pass " + rtTypeName(ot) + " to finalizer " + rtTypeName(ft))
		return
	}
	argMode := gcFinArgPtr
	var argTab unsafe.Pointer
	if (argT.kind & abiKindMask) == abiKindInterface {
		it := (*rtABIInterfaceType)(unsafe.Pointer(argT))
		if len(it.methods) == 0 {
			argMode = gcFinArgEface
		} else {
			tab := assertI2ITab(unsafe.Pointer(argT), 1, unsafe.Pointer(ot))
			if tab == nil {
				rtRuntimeErrorPanic("runtime.SetFinalizer: cannot pass " + rtTypeName(ot) + " to finalizer " + rtTypeName(ft))
				return
			}
			argMode = gcFinArgIface
			argTab = tab
		}
	} else if argT != ot {
		assignablePtr := false
		if (argT.kind & abiKindMask) == abiKindPointer {
			ap := (*rtABIPtrType)(unsafe.Pointer(argT))
			op := (*rtABIPtrType)(unsafe.Pointer(ot))
			if ap.elem == op.elem && ((argT.tflag&abiTFlagNamed) == 0 || (ot.tflag&abiTFlagNamed) == 0) {
				assignablePtr = true
			}
		}
		if !assignablePtr {
			rtRuntimeErrorPanic("runtime.SetFinalizer: cannot pass " + rtTypeName(ot) + " to finalizer " + rtTypeName(ft))
			return
		}
	}

	outSRet, outBytes := rtFuncTypeResultInfo(funcT)
	var outSRetBytes uintptr
	if outSRet {
		if outBytes > gcFinSRetHugeBytes && GOARCH != "amd64" {
			rtRuntimeErrorPanic("runtime.SetFinalizer: finalizer return type exceeds sret buffer")
			return
		}
		outSRetBytes = outBytes
		if outSRetBytes == 0 {
			outSRetBytes = 1
		}
	}

	entry := gcFinEntry{
		objBase:      base,
		objPtr:       objPtr,
		fn:           ff.data,
		objTyp:       ot,
		fnArgIface:   argTab,
		kind:         gcFinKindFinalizer,
		argMode:      argMode,
		outSRetBytes: outSRetBytes,
	}
	gcFinLock.lock()
	for i := uintptr(0); i < gcFinLen; i++ {
		e := gcFinEntryAt(gcFinPtr, i)
		if e.kind == gcFinKindFinalizer && e.objBase == base {
			*e = entry
			gcFinLock.unlock()
			return
		}
	}
	gcFinPush(entry)
	gcFinLock.unlock()
}

func gcAddCleanup(ptr unsafe.Pointer, cb func()) uint64 {
	if ptr == nil || cb == nil {
		return 0
	}
	gcHeapLock.lock()
	_, _, base, ok := gcFindObject(ptr)
	gcHeapLock.unlock()
	if !ok {
		return 0
	}
	fnPtr := *(*unsafe.Pointer)(unsafe.Pointer(&cb))
	if fnPtr == nil {
		return 0
	}
	gcFinLock.lock()
	gcFinNextID++
	id := gcFinNextID
	gcFinPush(gcFinEntry{
		objBase: base,
		fn:      fnPtr,
		id:      id,
		kind:    gcFinKindCleanup,
	})
	gcFinLock.unlock()
	return id
}

// gcStopCleanup cancels a registered AddCleanup entry if it has not yet been
// queued for execution (per Go's runtime.Cleanup.Stop contract, Stop is a
// no-op once the cleanup has already been queued in gcFinPendPtr).
func gcStopCleanup(id uint64) {
	if id == 0 {
		return
	}
	gcFinLock.lock()
	for i := uintptr(0); i < gcFinLen; i++ {
		e := gcFinEntryAt(gcFinPtr, i)
		if e.kind == gcFinKindCleanup && e.id == id {
			gcFinRemoveAt(i)
			gcFinLock.unlock()
			return
		}
	}
	gcFinLock.unlock()
}
