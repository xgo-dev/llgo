//go:build llgo && !freestanding

package runtime

import "unsafe"

// Synctest active flags and demand-loaded hook dispatchers so binaries that do
// not import testing/synctest exclude synctest_bubble.go and synctest_sync.go.
var (
	rtSynctestActive  uint32 // count of currently running bubbles
	rtSynctestHooksOn uint32 // 1 once any bubble has run (enables cross-bubble checks)

	gcHookSynctestTimeNow      unsafe.Pointer
	gcHookSynctestTimeNano     unsafe.Pointer
	gcHookSynctestIsInBubble   unsafe.Pointer
	gcHookSynctestSleepNs      unsafe.Pointer
	gcHookSynctestNewTimer     unsafe.Pointer
	gcHookSynctestStopTimer    unsafe.Pointer
	gcHookSynctestResetTimer   unsafe.Pointer
	gcHookSynctestOnNewG       unsafe.Pointer
	gcHookSynctestOnExitG      unsafe.Pointer
	gcHookSynctestOnMakeChan   unsafe.Pointer
	gcHookSynctestCheckChan    unsafe.Pointer
	gcHookSynctestChanBlock    unsafe.Pointer
	gcHookSynctestSelectBlock  unsafe.Pointer
	gcHookSynctestWakeAndReady unsafe.Pointer
	gcHookSynctestWakeOnly     unsafe.Pointer
	gcHookSynctestSemaAcquire  unsafe.Pointer
	gcHookSynctestSemaRelease  unsafe.Pointer
	gcHookSynctestNotifyWait   unsafe.Pointer
	gcHookSynctestNotifyOne    unsafe.Pointer
	gcHookSynctestNotifyAll    unsafe.Pointer
)

func init() {
	if osExecutablePath == "" && len(rtArgs) > 0 {
		osExecutablePath = rtArgs[0]
	}
}

//go:nosplit
func rtSynctestTimeNow() (sec int64, nsec int32, mono int64, bubbled bool) {
	if rtAtomicLoadRelaxed32(&rtSynctestActive) == 0 {
		return 0, 0, 0, false
	}
	fv := rtAtomicLoadPtr(&gcHookSynctestTimeNow)
	if fv == nil {
		return 0, 0, 0, false
	}
	fn := *(*func() (int64, int32, int64, bool))(unsafe.Pointer(&fv))
	return fn()
}

//go:nosplit
func rtSynctestTimeNano() (int64, bool) {
	if rtAtomicLoadRelaxed32(&rtSynctestActive) == 0 {
		return 0, false
	}
	fv := rtAtomicLoadPtr(&gcHookSynctestTimeNano)
	if fv == nil {
		return 0, false
	}
	fn := *(*func() (int64, bool))(unsafe.Pointer(&fv))
	return fn()
}

//go:nosplit
func rtSynctestIsInBubble() bool {
	if rtAtomicLoadRelaxed32(&rtSynctestActive) == 0 {
		return false
	}
	fv := rtAtomicLoadPtr(&gcHookSynctestIsInBubble)
	if fv == nil {
		return false
	}
	fn := *(*func() bool)(unsafe.Pointer(&fv))
	return fn()
}

//go:nosplit
func rtSynctestSleepNs(ns int64) {
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		if fv := rtAtomicLoadPtr(&gcHookSynctestSleepNs); fv != nil {
			fn := *(*func(int64))(unsafe.Pointer(&fv))
			fn(ns)
			return
		}
	}
	rtSleepNs(ns)
}

//go:nosplit
func rtSynctestNewTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	if fv := rtAtomicLoadPtr(&gcHookSynctestNewTimer); fv != nil {
		fn := *(*func(int64, int64, func(any, uintptr, int64), any, unsafe.Pointer) unsafe.Pointer)(unsafe.Pointer(&fv))
		return fn(when, period, f, arg, cp)
	}
	return rtTimerNewWithChan(when, period, f, arg, 0, cp)
}

//go:nosplit
func rtSynctestStopTimer(p unsafe.Pointer) bool {
	if fv := rtAtomicLoadPtr(&gcHookSynctestStopTimer); fv != nil {
		fn := *(*func(unsafe.Pointer) bool)(unsafe.Pointer(&fv))
		return fn(p)
	}
	return rtTimerStop(p)
}

//go:nosplit
func rtSynctestResetTimer(p unsafe.Pointer, when, period int64) bool {
	if fv := rtAtomicLoadPtr(&gcHookSynctestResetTimer); fv != nil {
		fn := *(*func(unsafe.Pointer, int64, int64) bool)(unsafe.Pointer(&fv))
		return fn(p, when, period)
	}
	return rtTimerReset(p, when, period)
}

//go:nosplit
func rtSynctestOnNewG(gp *g) {
	if fv := rtAtomicLoadPtr(&gcHookSynctestOnNewG); fv != nil {
		fn := *(*func(*g))(unsafe.Pointer(&fv))
		fn(gp)
	}
}

//go:nosplit
func rtSynctestOnExitG(gp *g) {
	if fv := rtAtomicLoadPtr(&gcHookSynctestOnExitG); fv != nil {
		fn := *(*func(*g))(unsafe.Pointer(&fv))
		fn(gp)
	}
}

//go:nosplit
func rtSynctestOnMakeChan(ch unsafe.Pointer) {
	if fv := rtAtomicLoadPtr(&gcHookSynctestOnMakeChan); fv != nil {
		fn := *(*func(unsafe.Pointer))(unsafe.Pointer(&fv))
		fn(ch)
	}
}

//go:nosplit
func rtSynctestCheckChan(ch unsafe.Pointer) {
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		if fv := rtAtomicLoadPtr(&gcHookSynctestCheckChan); fv != nil {
			fn := *(*func(unsafe.Pointer))(unsafe.Pointer(&fv))
			fn(ch)
		}
	}
}

//go:nosplit
func rtSynctestChanBlock(ch unsafe.Pointer, gp *g, doneFlag *uint32) {
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		if fv := rtAtomicLoadPtr(&gcHookSynctestChanBlock); fv != nil {
			fn := *(*func(unsafe.Pointer, *g, *uint32))(unsafe.Pointer(&fv))
			fn(ch, gp, doneFlag)
		}
	}
}

//go:nosplit
func rtSynctestSelectBlock(cas0 unsafe.Pointer, ncases int, gp *g, doneFlag *uint32) {
	if fv := rtAtomicLoadPtr(&gcHookSynctestSelectBlock); fv != nil {
		fn := *(*func(unsafe.Pointer, int, *g, *uint32))(unsafe.Pointer(&fv))
		fn(cas0, ncases, gp, doneFlag)
	}
}

//go:nosplit
func rtSynctestWakeAndReady(gp *g) {
	if gp == nil {
		return
	}
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		if fv := rtAtomicLoadPtr(&gcHookSynctestWakeAndReady); fv != nil {
			fn := *(*func(*g))(unsafe.Pointer(&fv))
			fn(gp)
			return
		}
	}
	goready(gp)
}

//go:nosplit
func rtSynctestWakeOnly(gp *g) {
	if gp == nil {
		return
	}
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		if fv := rtAtomicLoadPtr(&gcHookSynctestWakeOnly); fv != nil {
			fn := *(*func(*g))(unsafe.Pointer(&fv))
			fn(gp)
		}
	}
}

//go:nosplit
func rtSynctestSemaAcquireWG(s *uint32, synctestDurable bool) {
	if synctestDurable && s != nil && rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		if fv := rtAtomicLoadPtr(&gcHookSynctestSemaAcquire); fv != nil {
			fn := *(*func(*uint32, bool))(unsafe.Pointer(&fv))
			fn(s, synctestDurable)
			return
		}
	}
	rtSemaAcquire(s, false)
}

func rtSynctestSemaRelease(s *uint32, handoff bool) {
	if s == nil {
		return
	}
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		if fv := rtAtomicLoadPtr(&gcHookSynctestSemaRelease); fv != nil {
			fn := *(*func(*uint32, bool))(unsafe.Pointer(&fv))
			fn(s, handoff)
			return
		}
	}
	rtSemaRelease(s, handoff)
}

//go:nosplit
func rtSynctestNotifyWait(l unsafe.Pointer, t uint32) {
	if l == nil {
		return
	}
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		if fv := rtAtomicLoadPtr(&gcHookSynctestNotifyWait); fv != nil {
			fn := *(*func(unsafe.Pointer, uint32))(unsafe.Pointer(&fv))
			fn(l, t)
			return
		}
	}
	rtNotifyWait(l, t)
}

func rtSynctestNotifyOne(l unsafe.Pointer) {
	if l == nil {
		return
	}
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		if fv := rtAtomicLoadPtr(&gcHookSynctestNotifyOne); fv != nil {
			fn := *(*func(unsafe.Pointer))(unsafe.Pointer(&fv))
			fn(l)
			return
		}
	}
	rtNotifyOne(l)
}

func rtSynctestNotifyAll(l unsafe.Pointer) {
	if l == nil {
		return
	}
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		if fv := rtAtomicLoadPtr(&gcHookSynctestNotifyAll); fv != nil {
			fn := *(*func(unsafe.Pointer))(unsafe.Pointer(&fv))
			fn(l)
			return
		}
	}
	rtNotifyAll(l)
}
