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
	outHasPtrs   bool           // true when finalizer sret return layout contains GC pointers
	isNativeCABI bool           // true for //llgo:cdecl / //llgo:stdcall native finalizer functions
	outSRetBytes uintptr        // aligned sret return size in bytes (0 if finalizer does not use sret)
}

const (
	gcFinArgPtr   uint8 = 0
	gcFinArgEface uint8 = 1
	gcFinArgIface uint8 = 2
)

var (
	gcFinLock rtMutex

	gcFinBoot [gcFinBootCap]gcFinEntry
	gcFinPtr  *gcFinEntry
	gcFinLen  uintptr
	gcFinCap  uintptr
	gcFinOSB  uintptr

	gcFinPendBoot [gcFinBootCap]gcFinEntry
	gcFinPendPtr  *gcFinEntry
	gcFinPendHead uintptr
	gcFinPendLen  uintptr
	gcFinPendCap  uintptr
	gcFinPendOSB  uintptr

	gcFinNextID    uint64
	gcFinQueued    uint64
	gcFinDone      uint64
	gcFinG         *g
	gcFinGPtr      unsafe.Pointer
	gcFinScheduled bool
	gcFinRunning   bool
)

//go:nosplit
func gcFinEntryAt(base *gcFinEntry, i uintptr) *gcFinEntry {
	return (*gcFinEntry)(unsafe.Add(unsafe.Pointer(base), i*unsafe.Sizeof(gcFinEntry{})))
}

//go:nosplit
//go:nowritebarrierrec
func gcFinPendEnsureCap() {
	if gcFinPendPtr == nil {
		gcFinPendPtr = &gcFinPendBoot[0]
		gcFinPendCap = gcFinBootCap
		gcFinPendHead = 0
	}
	if gcFinPendLen < gcFinPendCap {
		return
	}
	maxCap := (^uintptr(0)) >> gcFinMaxCapShift
	entrySz := unsafe.Sizeof(gcFinEntry{})
	newCap := gcFinPendCap << 1
	if newCap <= gcFinPendCap || newCap > maxCap {
		rtOOM()
	}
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
	} else if gcFinPendPtr == &gcFinPendBoot[0] {
		memclrNoHeapPointers(unsafe.Pointer(&gcFinPendBoot[0]), unsafe.Sizeof(gcFinPendBoot))
	}
	gcFinPendPtr = (*gcFinEntry)(newBuf)
	gcFinPendCap = gcFinPow2FitCap(newCap, newBytes, entrySz)
	gcFinPendOSB = newBytes
	gcFinPendHead = 0
}

//go:nosplit
//go:nowritebarrierrec
func gcFinPendPush(e gcFinEntry) {
	gcFinPendEnsureCap()
	tail := gcFinPendHead + gcFinPendLen
	if tail >= gcFinPendCap {
		tail -= gcFinPendCap
	}
	*gcFinEntryAt(gcFinPendPtr, tail) = e
	gcFinPendLen++
	gcFinQueued++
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
//go:nowritebarrierrec
func gcProcessFinalizers() {
	if gcFinLen == 0 || gcFinPtr == nil {
		return
	}

	if gcFinObjIdx.count > 0 {
		// Pass 0: Propagate reachability from unmarked SetFinalizer targets to
		// their outgoing children without marking the targets themselves.
		scannedChildren := false
		for i := uintptr(0); i < gcFinLen; i++ {
			e := gcFinEntryAt(gcFinPtr, i)
			if e.kind == gcFinKindFinalizer && e.objBase != nil {
				if sp, slot, _, ok := gcFindObject(e.objBase); ok && (sp.markBits[slot>>6]&(uint64(1)<<uint64(slot&63))) == 0 {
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
	}

	if gcFinIDIdx.count > 0 {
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
}

// gcCallFinalizerSRetPtr invokes Go closure fnVal with an explicit
// caller-allocated sret return buffer and a single pointer argument.
// LIR lowering replaces calls to this helper in runtime with
// runtime.setClosureCtx + OpCallIndirect carrying ParamSRet so every target ABI
// (amd64 rdi, arm64 x8, Win64 rcx, 32-bit, Wasm) passes sretBuf in its native
// sret register/slot for any return size while preserving IPA
// MaySuspend/MayPanic/safepoint facts.
//
//go:noinline
//go:nosplit
func gcCallFinalizerSRetPtr(fnVal, sretBuf, arg unsafe.Pointer) {
	var f func(unsafe.Pointer, unsafe.Pointer)
	*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fnVal
	f(sretBuf, arg)
}

// gcCallFinalizerSRetIface invokes Go closure fnVal with an explicit
// caller-allocated sret return buffer and a 2-word interface argument (any or
// non-empty ifaceWord), lowered in LIR with ParamSRet on sretBuf.
//
//go:noinline
//go:nosplit
func gcCallFinalizerSRetIface(fnVal, sretBuf unsafe.Pointer, arg any) {
	var f func(unsafe.Pointer, any)
	*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fnVal
	f(sretBuf, arg)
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
	win64NativeByPtr := e.isNativeCABI && GOOS == "windows" && GOARCH == "amd64"
	var buf unsafe.Pointer
	if e.outSRetBytes > 0 {
		// Allocate GC-managed sret buffer (noscan=false when return has pointers)
		// before entersyscall for native C-ABI finalizers.
		buf = gcAllocObject(e.outSRetBytes, !e.outHasPtrs)
	}
	if e.isNativeCABI {
		entersyscall()
		defer exitsyscall()
	}
	if buf != nil {
		switch e.argMode {
		case gcFinArgEface:
			var arg any
			*(*efaceWord)(unsafe.Pointer(&arg)) = efaceWord{
				typ:  unsafe.Pointer(e.objTyp),
				data: e.objPtr,
			}
			if win64NativeByPtr {
				gcCallFinalizerSRetPtr(e.fn, buf, unsafe.Pointer(&arg))
				KeepAlive(&arg)
			} else {
				gcCallFinalizerSRetIface(e.fn, buf, arg)
			}
		case gcFinArgIface:
			var arg any
			*(*ifaceWord)(unsafe.Pointer(&arg)) = ifaceWord{
				tab:  e.fnArgIface,
				data: e.objPtr,
			}
			if win64NativeByPtr {
				gcCallFinalizerSRetPtr(e.fn, buf, unsafe.Pointer(&arg))
				KeepAlive(&arg)
			} else {
				gcCallFinalizerSRetIface(e.fn, buf, arg)
			}
		default:
			gcCallFinalizerSRetPtr(e.fn, buf, e.objPtr)
		}
		KeepAlive(buf)
		return
	}
	switch e.argMode {
	case gcFinArgEface:
		var arg any
		*(*efaceWord)(unsafe.Pointer(&arg)) = efaceWord{
			typ:  unsafe.Pointer(e.objTyp),
			data: e.objPtr,
		}
		if win64NativeByPtr {
			var f func(unsafe.Pointer)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
			f(unsafe.Pointer(&arg))
			KeepAlive(&arg)
		} else {
			var f func(any)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
			f(arg)
		}
	case gcFinArgIface:
		iv := ifaceWord{tab: e.fnArgIface, data: e.objPtr}
		if win64NativeByPtr {
			var f func(unsafe.Pointer)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
			f(unsafe.Pointer(&iv))
			KeepAlive(&iv)
		} else {
			var f func(ifaceWord)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = e.fn
			f(iv)
		}
	default:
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
			var oldPend unsafe.Pointer
			var oldPendB uintptr
			if gcFinPendOSB > 0 && osAllocChunkSize() >= 1<<20 {
				oldPend = unsafe.Pointer(gcFinPendPtr)
				oldPendB = gcFinPendOSB
				gcFinPendPtr = &gcFinPendBoot[0]
				gcFinPendCap = gcFinBootCap
				gcFinPendHead = 0
				gcFinPendOSB = 0
			}
			gcFinRunning = false
			gcFinScheduled = false
			gcFinG = nil
			rtAtomicStorePtr(&gcFinGPtr, nil)
			gcFinLock.unlock()
			if oldPend != nil {
				osFreePages(oldPend, oldPendB)
			}
			return
		}
		gcFinRunning = true
		gcFinLock.unlock()
		gcInvokeFinalizer(e)
		gcFinLock.lock()
		gcFinRunning = false
		gcFinDone++
		gcFinLock.unlock()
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
	var oldEnt, oldObj, oldID unsafe.Pointer
	var oldEntB, oldObjB, oldIDB uintptr
	if gcFinNeedsShrinkLocked() {
		oldEnt, oldEntB, oldObj, oldObjB, oldID, oldIDB = gcFinMaybeShrinkLocked()
	}
	needStart := gcFinPendLen > 0 && !gcFinScheduled
	if needStart {
		gcFinScheduled = true
	}
	gcFinLock.unlock()
	gcFinFreeDetached(oldEnt, oldEntB, oldObj, oldObjB, oldID, oldIDB)
	if !needStart {
		return
	}
	_ = rtCurrentG()
	noGoSpawn := rtAtomicLoadRelaxed32(&rtNoGoSpawn) != 0
	if !noGoSpawn {
		rtEnableMultiM()
	}
	mp := rtCurrentM()
	mp.scratchFn0 = gcFinalizerLoop
	fnPtr := *(*unsafe.Pointer)(unsafe.Pointer(&mp.scratchFn0))
	mp.scratchFn0 = nil
	gp := rtAllocG()
	gp.fn = fnPtr
	gp.isFuncVal = true
	gp.status = gRunnable
	rtIncNumG()
	gcFinLock.lock()
	gcFinG = gp
	rtAtomicStorePtr(&gcFinGPtr, unsafe.Pointer(gp))
	gcFinLock.unlock()
	runqPut(gp, true)
	if !noGoSpawn {
		rtSysmonEnsureStarted()
		rtWakeP()
	}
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
// multi-return tuple > 64 B), the total aligned return buffer size, and whether
// any return value contains GC pointers.
func rtFuncTypeResultInfo(ft *rtABIFuncType, isNativeCABI bool) (useSRet bool, totalBytes uintptr, hasPtrs bool) {
	if ft == nil {
		return false, 0, false
	}
	nOut := int(ft.outCount &^ (1 << 15))
	if nOut == 0 {
		return false, 0, false
	}
	off := unsafe.Sizeof(rtABIFuncType{})
	if (ft.tflag & abiTFlagUncommon) != 0 {
		off += unsafe.Sizeof(rtABIUncommonType{})
	}
	off += uintptr(ft.inCount) * unsafe.Sizeof(uintptr(0))
	const maxScalarAggBytes uintptr = 64
	var curOff uintptr
	var maxAlign uintptr = 1
	var totalInts, totalFloats int
	for i := 0; i < nOut; i++ {
		rt := *(**rtABIType)(unsafe.Add(unsafe.Pointer(ft), off+uintptr(i)*unsafe.Sizeof(uintptr(0))))
		if rt == nil {
			continue
		}
		if rt.ptrBytes > 0 {
			hasPtrs = true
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
		if !useSRet {
			li, lf := rtFinCountLLVMScalarLeaves(rt)
			totalInts += li
			totalFloats += lf
		}
	}
	totalBytes = (curOff + maxAlign - 1) &^ (maxAlign - 1)
	if nOut >= 2 && totalBytes > maxScalarAggBytes {
		useSRet = true
	}
	if !useSRet && rtFinUsesHiddenSRet(totalInts, totalFloats) {
		useSRet = true
	}
	if !useSRet && isNativeCABI && totalBytes > 0 && rtFinNativeCABIUsesSRet(nOut, totalBytes, totalInts, totalFloats) {
		useSRet = true
	}
	return useSRet, totalBytes, hasPtrs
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
	if !ok || base == nil {
		// Non-heap object (e.g. static global or zero-sized allocation):
		// match Go runtime by ignoring quietly rather than crashing.
		return
	}

	key := uint64(uintptr(base))
	ff := *(*efaceWord)(unsafe.Pointer(&finalizer))
	if ff.typ == nil || ff.data == nil {
		var oldEnt, oldObj, oldID unsafe.Pointer
		var oldEntB, oldObjB, oldIDB uintptr
		gcFinLock.lock()
		if idx, found := gcFinObjIdx.lookup(key); found {
			gcFinRemoveAt(idx)
			if gcFinNeedsShrinkLocked() {
				oldEnt, oldEntB, oldObj, oldObjB, oldID, oldIDB = gcFinMaybeShrinkLocked()
			}
		}
		gcFinLock.unlock()
		gcFinFreeDetached(oldEnt, oldEntB, oldObj, oldObjB, oldID, oldIDB)
		keepAlive(objPtr)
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

	isNativeCABI := ft.ptrBytes == 0
	outSRet, outBytes, outHasPtrs := rtFuncTypeResultInfo(funcT, isNativeCABI)
	var outSRetBytes uintptr
	if outSRet {
		outSRetBytes = outBytes
		if outSRetBytes < 72 {
			outSRetBytes = 72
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
		outHasPtrs:   outHasPtrs,
		isNativeCABI: isNativeCABI,
		outSRetBytes: outSRetBytes,
	}
	gcFinLock.lock()
	if idx, found := gcFinObjIdx.lookup(key); found {
		*gcFinEntryAt(gcFinPtr, idx) = entry
		gcFinLock.unlock()
		keepAlive(objPtr)
		keepAlive(entry.fn)
		keepAlive(entry.fnArgIface)
		return
	}
	objTbl := gcFinObjTable()
	gcFinEnsureRoomForInsertLocked(objTbl)
	if idx, found := objTbl.lookup(key); found {
		*gcFinEntryAt(gcFinPtr, idx) = entry
		gcFinLock.unlock()
		keepAlive(objPtr)
		keepAlive(entry.fn)
		keepAlive(entry.fnArgIface)
		return
	}
	denseIdx := gcFinLen
	*gcFinEntryAt(gcFinPtr, denseIdx) = entry
	gcFinLen = denseIdx + 1
	objTbl.insertNew(key, denseIdx)
	gcFinLock.unlock()
	keepAlive(objPtr)
	keepAlive(entry.fn)
	keepAlive(entry.fnArgIface)
}

func gcAddCleanup(ptr unsafe.Pointer, cb func()) uint64 {
	if ptr == nil || cb == nil {
		return 0
	}
	gcHeapLock.lock()
	_, _, base, ok := gcFindObject(ptr)
	gcHeapLock.unlock()
	if !ok || base == nil {
		return 0
	}
	fnPtr := *(*unsafe.Pointer)(unsafe.Pointer(&cb))
	if fnPtr == nil {
		return 0
	}
	gcFinLock.lock()
	idTbl := gcFinIDTable()
	gcFinEnsureRoomForInsertLocked(idTbl)
	gcFinNextID++
	if gcFinNextID == 0 {
		gcFinNextID = 1
	}
	id := gcFinNextID
	denseIdx := gcFinLen
	*gcFinEntryAt(gcFinPtr, denseIdx) = gcFinEntry{
		objBase: base,
		fn:      fnPtr,
		id:      id,
		kind:    gcFinKindCleanup,
	}
	gcFinLen = denseIdx + 1
	idTbl.insertNew(id, denseIdx)
	gcFinLock.unlock()
	keepAlive(ptr)
	keepAlive(fnPtr)
	return id
}

// gcStopCleanup cancels a registered AddCleanup entry if it has not yet been
// queued for execution (per Go's runtime.Cleanup.Stop contract, Stop is a
// no-op once the cleanup has already been queued in gcFinPendPtr).
func gcStopCleanup(id uint64) {
	if id == 0 {
		return
	}
	var oldEnt, oldObj, oldID unsafe.Pointer
	var oldEntB, oldObjB, oldIDB uintptr
	gcFinLock.lock()
	if idx, found := gcFinIDIdx.lookup(id); found {
		gcFinRemoveAt(idx)
		if gcFinNeedsShrinkLocked() {
			oldEnt, oldEntB, oldObj, oldObjB, oldID, oldIDB = gcFinMaybeShrinkLocked()
		}
	}
	gcFinLock.unlock()
	gcFinFreeDetached(oldEnt, oldEntB, oldObj, oldObjB, oldID, oldIDB)
}
