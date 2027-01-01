//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Per-M Return-Flag EH state accessors, nested goroutine/callback save stack,
// and STW GC scanners for scheduler-enabled targets (hosted OS, Wasm, and
// cooperative embedded). Zero global EH locks or cross-M shared mutable state
// on multi-M runs; fallback slots serve single-threaded pre-init bootstrap only.

type ehSavedEntry struct {
	panic   unsafe.Pointer
	slot    unsafe.Pointer
	unwind  unsafe.Pointer
	depth   uint32
	pending uint32
}

// ehAuxState holds per-M Return-Flag freelist and nested save stack off-line
// from mState (lazily allocated via osAllocPages on first panic/nested save)
// so mState stays within its strict 1960B size budget.
type ehAuxState struct {
	freeEx   unsafe.Pointer
	overflow uintptr
	n, cap   uint32
	inline   [4]ehSavedEntry
}

//go:nosplit
//go:nowritebarrierrec
func ehEnsureAux(mp *mState) *ehAuxState {
	if mp == nil {
		return nil
	}
	if mp.ehAux == nil {
		raw := osAllocPages(4096)
		if raw == nil {
			return nil
		}
		mp.ehAux = raw
	}
	return (*ehAuxState)(mp.ehAux)
}

var (
	ehFallbackUnwind unsafe.Pointer
	ehFallbackSlot   unsafe.Pointer
	ehFallbackPanic  unsafe.Pointer
	ehFallbackFreeEx unsafe.Pointer
	ehCallDepth      uint32
	ehFallbackFreeN  uint32
)

//go:nosplit
//go:nowritebarrierrec
func ehUseGlobalDepth() bool {
	return GOOS == "wasip1" || GOOS == "js" || GOOS == "none" || GOOS == "baremetal"
}

//go:nosplit
//go:nowritebarrierrec
func ehGetUnwind() unsafe.Pointer {
	if mp := gTLS.m; mp != nil {
		return mp.ehUnwind
	}
	return ehFallbackUnwind
}

//go:nosplit
//go:nowritebarrierrec
func ehSetUnwindRaw(p unsafe.Pointer) {
	if mp := gTLS.m; mp != nil {
		mp.ehUnwind = p
		return
	}
	ehFallbackUnwind = p
}

//go:nosplit
//go:nowritebarrierrec
func ehGetSlot() unsafe.Pointer {
	if mp := gTLS.m; mp != nil {
		return mp.ehSlot
	}
	return ehFallbackSlot
}

//go:nosplit
//go:nowritebarrierrec
func ehSetSlot(p unsafe.Pointer) {
	if mp := gTLS.m; mp != nil {
		mp.ehSlot = p
		return
	}
	ehFallbackSlot = p
}

//go:nosplit
//go:nowritebarrierrec
func ehGetPanic() unsafe.Pointer {
	if mp := gTLS.m; mp != nil {
		return mp.ehPanic
	}
	return ehFallbackPanic
}

//go:nosplit
//go:nowritebarrierrec
func ehSetPanic(p unsafe.Pointer) {
	if mp := gTLS.m; mp != nil {
		mp.ehPanic = p
		return
	}
	ehFallbackPanic = p
}

//go:nosplit
//go:nowritebarrierrec
func ehGetDepth() uint32 {
	if !ehUseGlobalDepth() {
		if mp := gTLS.m; mp != nil {
			return mp.ehCallDepth
		}
	}
	return ehCallDepth
}

//go:nosplit
//go:nowritebarrierrec
func ehSetDepth(d uint32) {
	if !ehUseGlobalDepth() {
		if mp := gTLS.m; mp != nil {
			mp.ehCallDepth = d
			return
		}
	}
	ehCallDepth = d
}

//go:nosplit
//go:nowritebarrierrec
func ehPopFreeEx() *llgoException {
	if mp := gTLS.m; mp != nil {
		if aux := (*ehAuxState)(mp.ehAux); aux != nil {
			if ex := (*llgoException)(aux.freeEx); ex != nil {
				aux.freeEx = unsafe.Pointer(ex.nextFree)
				if mp.ehFreeExCnt > 0 {
					mp.ehFreeExCnt--
				}
				return ex
			}
		}
		return nil
	}
	if ex := (*llgoException)(ehFallbackFreeEx); ex != nil {
		ehFallbackFreeEx = unsafe.Pointer(ex.nextFree)
		if ehFallbackFreeN > 0 {
			ehFallbackFreeN--
		}
		return ex
	}
	return nil
}

//go:nosplit
//go:nowritebarrierrec
func ehPushFreeEx(ex *llgoException) {
	if mp := gTLS.m; mp != nil {
		if mp.ehFreeExCnt >= ehFreeExCap {
			return
		}
		aux := ehEnsureAux(mp)
		if aux == nil {
			return
		}
		for cur, steps := (*llgoException)(aux.freeEx), uint32(0); cur != nil && steps < ehFreeExCap; cur, steps = cur.nextFree, steps+1 {
			if cur == ex {
				return
			}
		}
		ex.nextFree = (*llgoException)(aux.freeEx)
		aux.freeEx = unsafe.Pointer(ex)
		mp.ehFreeExCnt++
		return
	}
	if ehFallbackFreeN >= ehFreeExCap {
		return
	}
	for cur, steps := (*llgoException)(ehFallbackFreeEx), uint32(0); cur != nil && steps < ehFreeExCap; cur, steps = cur.nextFree, steps+1 {
		if cur == ex {
			return
		}
	}
	ex.nextFree = (*llgoException)(ehFallbackFreeEx)
	ehFallbackFreeEx = unsafe.Pointer(ex)
	ehFallbackFreeN++
}

//go:nosplit
//go:nowritebarrierrec
func ehSaveEntryAt(aux *ehAuxState, idx uint32) *ehSavedEntry {
	if idx < 4 {
		return &aux.inline[idx]
	}
	return (*ehSavedEntry)(unsafe.Pointer(aux.overflow + uintptr(idx-4)*unsafe.Sizeof(ehSavedEntry{})))
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehSaveGrow(aux *ehAuxState) bool {
	entrySz := unsafe.Sizeof(ehSavedEntry{})
	oldCap := aux.cap
	newCap := uint32(4096 / entrySz)
	if oldCap > 0 {
		if oldCap > (^uint32(0))/2 {
			return false
		}
		newCap = oldCap * 2
	}
	newBytes := uintptr(newCap) * entrySz
	raw := osAllocPages(newBytes)
	if raw == nil {
		return false
	}
	if aux.overflow != 0 && oldCap > 0 {
		oldBytes := uintptr(oldCap) * entrySz
		memmove(raw, unsafe.Pointer(aux.overflow), oldBytes)
		osFreePages(unsafe.Pointer(aux.overflow), oldBytes)
	}
	aux.overflow = uintptr(raw)
	aux.cap = newCap
	return true
}

// ehSaveAndClear pushes the current M's full EH state onto mp.ehAux (scanned
// by gcScanOneM so nested goroutine/callback steps never lose roots during STW)
// and clears active EH state for the nested execution context.
//
//go:nosplit
//go:nowritebarrierrec
func ehSaveAndClear() (prevPanic, prevSlot unsafe.Pointer) {
	mp := gTLS.m
	if mp == nil {
		prevPanic, prevSlot = ehFallbackPanic, ehFallbackSlot
		ehFallbackPanic, ehFallbackSlot, ehFallbackUnwind = nil, nil, nil
		ehCallDepth, gTLS.ehPending = 0, 0
		return prevPanic, prevSlot
	}
	prevPanic, prevSlot = mp.ehPanic, mp.ehSlot
	curDepth := ehGetDepth()
	aux := (*ehAuxState)(mp.ehAux)
	if (aux == nil || aux.n == 0) &&
		prevPanic == nil && prevSlot == nil && mp.ehUnwind == nil &&
		curDepth == 0 && gTLS.ehPending == 0 {
		return nil, nil
	}
	if aux == nil {
		aux = ehEnsureAux(mp)
		if aux == nil {
			rtOOM()
		}
	}
	n := aux.n
	if n >= 4+aux.cap {
		if !ehSaveGrow(aux) {
			rtOOM()
		}
	}
	*ehSaveEntryAt(aux, n) = ehSavedEntry{
		panic:   prevPanic,
		slot:    prevSlot,
		unwind:  mp.ehUnwind,
		depth:   curDepth,
		pending: gTLS.ehPending,
	}
	aux.n = n + 1
	mp.ehPanic, mp.ehSlot, mp.ehUnwind = nil, nil, nil
	ehSetDepth(0)
	gTLS.ehPending = 0
	return prevPanic, prevSlot
}

// ehRestore pops the matching EH frame saved by ehSaveAndClear and restores
// active panic, slot, unwind, call depth, and gTLS.ehPending.
//
//go:nosplit
//go:nowritebarrierrec
func ehRestore(prevPanic, prevSlot unsafe.Pointer) {
	mp := gTLS.m
	if mp == nil {
		ehFallbackPanic, ehFallbackSlot = prevPanic, prevSlot
		return
	}
	if aux := (*ehAuxState)(mp.ehAux); aux != nil && aux.n > 0 {
		aux.n--
		ent := ehSaveEntryAt(aux, aux.n)
		mp.ehUnwind = ent.unwind
		ehSetDepth(ent.depth)
		gTLS.ehPending = ent.pending
		*ent = ehSavedEntry{}
	} else {
		mp.ehUnwind = nil
		ehSetDepth(0)
		gTLS.ehPending = 0
	}
	mp.ehPanic, mp.ehSlot = prevPanic, prevSlot
}

// ehResetRoot clears all per-M EH state at the top level of a scheduler worker
// loop (when no enclosing Go goroutine is active on mp).
//
//go:nosplit
//go:nowritebarrierrec
func ehResetRoot(mp *mState) {
	if mp != nil {
		mp.ehPanic, mp.ehSlot, mp.ehUnwind = nil, nil, nil
		mp.ehCallDepth = 0
		if aux := (*ehAuxState)(mp.ehAux); aux != nil {
			aux.n = 0
		}
	}
	if ehUseGlobalDepth() {
		ehCallDepth = 0
	}
	gTLS.ehPending = 0
}

//go:nosplit
func ehSaveRelease(mp *mState) {
	if mp == nil {
		return
	}
	if aux := (*ehAuxState)(mp.ehAux); aux != nil {
		if aux.overflow != 0 && aux.cap > 0 {
			osFreePages(unsafe.Pointer(aux.overflow), uintptr(aux.cap)*unsafe.Sizeof(ehSavedEntry{}))
			aux.overflow = 0
			aux.cap = 0
		}
		osFreePages(unsafe.Pointer(aux), 4096)
		mp.ehAux = nil
	}
	mp.ehUnwind = nil
	mp.ehFreeExCnt, mp.ehCallDepth = 0, 0
}

// ehScanM scans all per-M EH roots (active unwind, active panic, defer slot
// chain, nested save stack, and per-M freelist) during STW mark.
//
//go:nosplit
func ehScanM(mp *mState) {
	if mp == nil {
		return
	}
	if mp.ehUnwind != nil {
		ehScanPanicPtr(mp.ehUnwind)
	}
	if mp.ehPanic != nil {
		ehScanPanicPtr(mp.ehPanic)
	}
	if mp.ehSlot != nil {
		ehScanSlotChain(mp.ehSlot)
	}
	if mp.cbUnwindRoot != nil {
		ehScanPanicPtr(mp.cbUnwindRoot)
	}
	if aux := (*ehAuxState)(mp.ehAux); aux != nil {
		for i := uint32(0); i < aux.n; i++ {
			ent := ehSaveEntryAt(aux, i)
			if ent.unwind != nil {
				ehScanPanicPtr(ent.unwind)
			}
			if ent.panic != nil {
				ehScanPanicPtr(ent.panic)
			}
			if ent.slot != nil {
				ehScanSlotChain(ent.slot)
			}
		}
		for e, steps := (*llgoException)(aux.freeEx), uint32(0); e != nil && steps < ehFreeExCap; e, steps = e.nextFree, steps+1 {
			gcShade(unsafe.Pointer(e))
		}
	}
}

//go:nosplit
func ehScanFallbackRoots() {
	if ehFallbackUnwind != nil {
		ehScanPanicPtr(ehFallbackUnwind)
	}
	if ehFallbackPanic != nil {
		ehScanPanicPtr(ehFallbackPanic)
	}
	if ehFallbackSlot != nil {
		ehScanSlotChain(ehFallbackSlot)
	}
	for e, steps := (*llgoException)(ehFallbackFreeEx), uint32(0); e != nil && steps < ehFreeExCap; e, steps = e.nextFree, steps+1 {
		gcShade(unsafe.Pointer(e))
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehTryPauseStepResume(ex *llgoException) bool {
	if mp := gTLS.m; mp != nil && !mp.scratchResumeIsRoot {
		ex.flags = (ex.flags &^ ehFlagFault) | ehFlagCoroPause
		mp.pendingUnwindEx = unsafe.Pointer(ex)
		mp.scratchResumeStatus = coroUnwind
		return true
	}
	return false
}

//go:nosplit
func ehHasWorkAndSchedule() {
	if !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
		rtScheduleLoop()
	}
}
