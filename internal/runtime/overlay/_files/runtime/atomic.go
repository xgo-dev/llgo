//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go hardware atomic primitives and futex-backed runtime mutex.
// On non-Wasm targets, internal/lower/target/intrinsics.go lowers every
// rtAtomic* and rtProcPause call directly to inline LLVM hardware atomic
// instructions (load/store atomic, cmpxchg, atomicrmw, fence, pause/yield).
// On single-threaded Wasm/freestanding targets, the pure-Go bodies execute directly.

//go:noinline
//go:nosplit
func rtAtomicLoad32(p *uint32) uint32 { return *p }

//go:noinline
//go:nosplit
func rtAtomicLoadSeq32(p *uint32) uint32 { return *p }

//go:noinline
//go:nosplit
func rtAtomicLoadRelaxed32(p *uint32) uint32 { return *p }

//go:noinline
//go:nosplit
func rtAtomicStore32(p *uint32, v uint32) { *p = v }

//go:noinline
//go:nosplit
func rtAtomicStoreSeq32(p *uint32, v uint32) { *p = v }

//go:noinline
//go:nosplit
func rtAtomicStoreRelaxed32(p *uint32, v uint32) { *p = v }

//go:noinline
//go:nosplit
func rtAtomicCas32(p *uint32, oldVal, newVal uint32) bool {
	if *p != oldVal {
		return false
	}
	*p = newVal
	return true
}

//go:noinline
//go:nosplit
func rtAtomicXadd32(p *uint32, delta int32) int32 {
	v := int32(*p) + delta
	*p = uint32(v)
	return v
}

//go:noinline
//go:nosplit
func rtAtomicXchg32(p *uint32, newVal uint32) uint32 {
	old := *p
	*p = newVal
	return old
}

//go:noinline
//go:nosplit
func rtAtomicLoad64(p *uint64) uint64 { return *p }

//go:noinline
//go:nosplit
func rtAtomicLoadSeq64(p *uint64) uint64 { return *p }

//go:noinline
//go:nosplit
func rtAtomicLoadRelaxed64(p *uint64) uint64 { return *p }

//go:noinline
//go:nosplit
func rtAtomicStore64(p *uint64, v uint64) { *p = v }

//go:noinline
//go:nosplit
func rtAtomicStoreSeq64(p *uint64, v uint64) { *p = v }

//go:noinline
//go:nosplit
func rtAtomicStoreRelaxed64(p *uint64, v uint64) { *p = v }

//go:noinline
//go:nosplit
func rtAtomicCas64(p *uint64, oldVal, newVal uint64) bool {
	if *p != oldVal {
		return false
	}
	*p = newVal
	return true
}

//go:noinline
//go:nosplit
func rtAtomicXadd64(p *uint64, delta int64) int64 {
	v := int64(*p) + delta
	*p = uint64(v)
	return v
}

//go:noinline
//go:nosplit
func rtAtomicXchg64(p *uint64, newVal uint64) uint64 {
	old := *p
	*p = newVal
	return old
}

//go:noinline
//go:nosplit
func rtAtomicLoadPtr(p *unsafe.Pointer) unsafe.Pointer { return *p }

//go:noinline
//go:nosplit
func rtAtomicLoadRelaxedPtr(p *unsafe.Pointer) unsafe.Pointer { return *p }

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtAtomicStorePtr(p *unsafe.Pointer, v unsafe.Pointer) { *p = v }

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtAtomicStoreRelaxedPtr(p *unsafe.Pointer, v unsafe.Pointer) { *p = v }

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtAtomicCasPtr(p *unsafe.Pointer, oldVal, newVal unsafe.Pointer) bool {
	if *p != oldVal {
		return false
	}
	*p = newVal
	return true
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtAtomicXchgPtr(p *unsafe.Pointer, newVal unsafe.Pointer) unsafe.Pointer {
	old := *p
	*p = newVal
	return old
}

//go:noinline
//go:nosplit
func rtAtomicFence() {}

//go:noinline
//go:nosplit
func rtProcPause() {}

//go:nosplit
func rtSpinPause(n int) {
	for i := 0; i < n; i++ {
		rtProcPause()
	}
}

// rtMultiM is 0 while the process executes on a single OS thread (skipping
// multi-M scheduler handoffs and worker wakeups on pure-Go GOMAXPROCS=1
// workloads) and transitions monotonically to 1 strictly outside all runtime
// locks before spawning the first worker OS thread or attaching a foreign OS
// thread. When the lock-free sysmon background thread is active at
// rtMultiM == 0, M0 publishes rtNumG and per-M preemption counters with atomic
// stores so sysmon's atomic loads remain race-free while rtMutex remains
// unconditionally atomic.
var rtMultiM uint32

// rtMutex is a compact 3-state futex mutex (0=unlocked, 1=locked uncontended,
// 2=locked contended). Always updates state atomically and tracks mp.locks
// symmetrically (never bypassing on rtMultiM == 0) so an asynchronous
// gcExtEnableMultiM transition from a foreign C thread can never race an
// in-flight critical section, unlock another thread's mutex, or underflow
// gMainM.locks. Bare-metal builds with build tags `llgo && embedded &&
// sched_none` select atomic_baremetal.go instead.
//
// STW, GC-root, and lock-hierarchy contract:
//   - Callers MUST NOT trigger STW GC, park for STW, or perform blocking C /
//     syscall transitions while holding an rtMutex.
//   - lock/lockSlow MUST NOT transition mp.cState to mCStateIdle or call
//     rtExitIdleM/gcSTWPark: doing so breaks the single-waiter futex wakeup
//     chain across STW (deadlocking co-waiters with mp.locks > 0 against
//     gcStopTheWorld) and exposes unrooted pointers held in registers of
//     //go:nosplit callers to precise-GC sweeping.
//   - All runtime mutexes are leaf locks (zero lock nesting), except selectgo
//     acquiring multiple rtChan.lock instances in strictly ascending pointer
//     address order and one-time rtMapsInitLock -> rtRandLock.
type rtMutex struct {
	state uint32
}

// Eagerly initialize M0 and gTLS before any later runtime file init() runs
// (atomic.go sorts ahead of core.go, map_swiss.go, sched.go, etc.).
func init() {
	rtInitMainThread()
}

//go:nosplit
func (mu *rtMutex) lock() {
	mp := gTLS.m
	if mp != nil {
		mp.locks++
	}
	if rtAtomicCas32(&mu.state, 0, 1) {
		return
	}
	mu.lockSlow()
}

//go:nosplit
func (mu *rtMutex) lockWithM(mp *mState) {
	if mp != nil {
		mp.locks++
	}
	if rtAtomicCas32(&mu.state, 0, 1) {
		return
	}
	mu.lockSlow()
}

//go:noinline
//go:nosplit
func (mu *rtMutex) lockSlow() {
	// Adaptive spin matching Go's 3-state futex mutex: on multi-M workloads,
	// spin actively in short rounds before falling back to Xchg(2)+futexWait.
	// On single-M (rtMultiM == 0), skip active spinning so we yield immediately.
	// Once we have slept (or seen a sleeping waiter), keep wait=2 so unlock
	// always wakes any remaining sleepers.
	wait := uint32(1)
	spin := 0
	if rtMultiM != 0 {
		spin = 4
	}
	for {
		for i := 0; i < spin; i++ {
			for rtAtomicLoadRelaxed32(&mu.state) == 0 {
				if rtAtomicCas32(&mu.state, 0, wait) {
					return
				}
			}
			rtSpinPause(30)
		}
		if rtAtomicXchg32(&mu.state, 2) == 0 {
			return
		}
		wait = 2
		osFutexWait(&mu.state, 2, -1)
	}
}

//go:noinline
//go:nosplit
func (mu *rtMutex) unlockSlow() {
	osFutexWake(&mu.state, 1)
}

//go:nosplit
func (mu *rtMutex) unlock() {
	if rtAtomicXchg32(&mu.state, 0) == 2 {
		mu.unlockSlow()
	}
	if mp := gTLS.m; mp != nil {
		mp.locks--
	}
}

//go:nosplit
func (mu *rtMutex) unlockWithM(mp *mState) {
	if rtAtomicXchg32(&mu.state, 0) == 2 {
		mu.unlockSlow()
	}
	if mp != nil {
		mp.locks--
	}
}

// --- sync/atomic & internal/runtime/atomic pointer hooks ---

//go:linkname atomicStorePointer sync/atomic.StorePointer
//go:nosplit
func atomicStorePointer(addr *unsafe.Pointer, val unsafe.Pointer) {
	if addr == nil {
		return
	}
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		if old := rtAtomicLoadPtr(addr); old != nil {
			gcShade(old)
		}
		if val != nil {
			gcShade(val)
		}
	}
	rtAtomicStorePtr(addr, val)
}

//go:linkname atomicSwapPointer sync/atomic.SwapPointer
//go:nosplit
func atomicSwapPointer(addr *unsafe.Pointer, newVal unsafe.Pointer) unsafe.Pointer {
	if addr == nil {
		return nil
	}
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark && newVal != nil {
		gcShade(newVal)
	}
	old := rtAtomicXchgPtr(addr, newVal)
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark && old != nil {
		gcShade(old)
	}
	return old
}

//go:linkname atomicCompareAndSwapPointer sync/atomic.CompareAndSwapPointer
//go:nosplit
func atomicCompareAndSwapPointer(addr *unsafe.Pointer, oldVal, newVal unsafe.Pointer) bool {
	if addr == nil {
		return false
	}
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		if oldVal != nil {
			gcShade(oldVal)
		}
		if newVal != nil {
			gcShade(newVal)
		}
	}
	return rtAtomicCasPtr(addr, oldVal, newVal)
}

//go:linkname internalAtomicStorePointer internal/runtime/atomic.storePointer
//go:nosplit
func internalAtomicStorePointer(addr *unsafe.Pointer, val unsafe.Pointer) {
	atomicStorePointer(addr, val)
}

//go:linkname internalAtomicCasPointer internal/runtime/atomic.casPointer
//go:nosplit
func internalAtomicCasPointer(addr *unsafe.Pointer, oldVal, newVal unsafe.Pointer) bool {
	return atomicCompareAndSwapPointer(addr, oldVal, newVal)
}

//go:linkname atomicProcPin sync/atomic.runtime_procPin
//go:nosplit
func atomicProcPin() int {
	if mp := gTLS.m; mp != nil {
		if pp := (*pState)(mp.p); pp != nil {
			return int(pp.id)
		}
	}
	return 0
}

//go:linkname atomicProcUnpin sync/atomic.runtime_procUnpin
//go:nosplit
func atomicProcUnpin() {}
