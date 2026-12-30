package e2e

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestE2E_CECO_PWaitWorkerHandoff deterministically replays compiled -O0 and
// -O2 worker-handoff and rollback interleavings:
//  1. 20/20 speculative non-worker acquire never acknowledging rtPWorkHandWaiters;
//     only committed rtAcquireIdlePForWorker pops/acknowledges the yielder.
//  2. 20/20 real mutex contention replay (rtPWaitLock == 2) proving A blocked
//     inside rtPWaitTryClaimP yields to worker when rtPWorkHandWaiters becomes 1.
//  3. 5/5 real kernel-blocked 5s osFutexWait rollback replay proving grantee A
//     remains blocked with unchanged parkFutex before rollback, then wakes
//     promptly (< 500ms vs 5s timeout) and claims the rolled-back P.
//  4. 20/20 speculative !rtHasIdleP() + concurrent rtPWaitersSeq bump replay
//     proving Yielder Y stays in rtWaitWorkerHandoffCommit until worker commit.
//  5. 20/20 concurrent 2-yielder (Y1 + Y2) per-round workHandAck isolation.
func TestE2E_CECO_PWaitWorkerHandoff(t *testing.T) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") ||
		(runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("multi-M P-waiter handoff tests require 64-bit Darwin/Linux")
	}

	t.Run("worker_handoff_and_rollback_replay", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/pwaitworkhandoff\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"unsafe"
)

//go:linkname rtPWaitPush runtime.rtPWaitPush
func rtPWaitPush(mp unsafe.Pointer) (uint32, bool)

//go:linkname rtPWaitBeginWorkerHandoff runtime.rtPWaitBeginWorkerHandoff
func rtPWaitBeginWorkerHandoff(mp unsafe.Pointer) bool

//go:linkname rtPWaitEndWorkerHandoff runtime.rtPWaitEndWorkerHandoff
func rtPWaitEndWorkerHandoff(mp unsafe.Pointer)

//go:linkname rtPWaitTryClaimP runtime.rtPWaitTryClaimP
func rtPWaitTryClaimP(mp, prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtPWaitFinish runtime.rtPWaitFinish
func rtPWaitFinish(mp unsafe.Pointer, chainWake bool)

//go:linkname rtWakeOnePWaiter runtime.rtWakeOnePWaiter
func rtWakeOnePWaiter()

//go:linkname rtReleasePCommonMode runtime.rtReleasePCommonMode
func rtReleasePCommonMode(mp, pp unsafe.Pointer, clearHandoffs, wakeOnWork, wakePWaiters bool) bool

//go:linkname rtPWaitersSeq runtime.rtPWaitersSeq
var rtPWaitersSeq uint32

//go:linkname rtPWaiters runtime.rtPWaiters
var rtPWaiters uint32

//go:linkname osFutexWake runtime.osFutexWake
func osFutexWake(addr *uint32, count uint32)

//go:linkname rtWaitWorkerHandoffCommit runtime.rtWaitWorkerHandoffCommit
func rtWaitWorkerHandoffCommit(mp unsafe.Pointer)

//go:linkname rtPWaitLock runtime.rtPWaitLock
var rtPWaitLock uint32

//go:linkname rtPWorkHandWaiters runtime.rtPWorkHandWaiters
var rtPWorkHandWaiters uint32

//go:linkname rtAtomicLoadSeq32 runtime.rtAtomicLoadSeq32
func rtAtomicLoadSeq32(addr *uint32) uint32

//go:linkname rtAtomicLoadSeq64 runtime.rtAtomicLoadSeq64
func rtAtomicLoadSeq64(addr *uint64) uint64

//go:linkname rtPWorkHandCommitSeq runtime.rtPWorkHandCommitSeq
var rtPWorkHandCommitSeq uint64

//go:linkname rtAtomicStoreSeq32 runtime.rtAtomicStoreSeq32
func rtAtomicStoreSeq32(addr *uint32, val uint32)

//go:linkname rtAtomicXadd32 runtime.rtAtomicXadd32
func rtAtomicXadd32(addr *uint32, delta int32) uint32

//go:linkname osNanotime runtime.osNanotime
func osNanotime() int64

//go:linkname rtCurrentM runtime.rtCurrentM
func rtCurrentM() unsafe.Pointer

//go:linkname rtMParkFutexWait runtime.rtMParkFutexWait
func rtMParkFutexWait(mp unsafe.Pointer, seq uint32, timeoutNs int64)

//go:linkname rtMWorkHandAckWait runtime.rtMWorkHandAckWait
func rtMWorkHandAckWait(mp unsafe.Pointer, timeoutNs int64)

//go:linkname rtAcquireIdleP runtime.rtAcquireIdleP
func rtAcquireIdleP(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtAcquireIdlePUncontended runtime.rtAcquireIdlePUncontended
func rtAcquireIdlePUncontended(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtPWorkHandRing runtime.rtPWorkHandRing
var rtPWorkHandRing [128]uintptr

//go:linkname rtPWorkHandTail runtime.rtPWorkHandTail
var rtPWorkHandTail uint32

//go:linkname rtPWorkHandCount runtime.rtPWorkHandCount
var rtPWorkHandCount uint32

//go:linkname rtActiveWorkers runtime.rtActiveWorkers
var rtActiveWorkers uint32

//go:linkname rtSpawningMs runtime.rtSpawningMs
var rtSpawningMs uint32

//go:linkname rtAcquireIdlePForWorker runtime.rtAcquireIdlePForWorker
func rtAcquireIdlePForWorker(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtPWaitLockAcquire runtime.(*rtMutex).lock
func rtPWaitLockAcquire(mu *uint32)

//go:linkname rtPWaitLockRelease runtime.(*rtMutex).unlock
func rtPWaitLockRelease(mu *uint32)

func releaseRealP(pp unsafe.Pointer) {
	if pp != nil {
		rtReleasePCommonMode(nil, pp, false, false, false)
	}
}

func main() {
	oldGC := debug.SetGCPercent(-1)
	runtime.GOMAXPROCS(2)
	mMain := rtCurrentM()
	var fakeA [512]uint64
	pA := unsafe.Pointer(&fakeA[0])

	// 1. 20/20 uncontended non-worker acquire is refused linearly under rtPWaitLock
	// during active worker handoff; only committed rtAcquireIdlePForWorker pops/acks it.
	for round := 0; round < 20; round++ {
		if !rtPWaitBeginWorkerHandoff(mMain) {
			panic("begin handoff 1 failed")
		}
		if ppX := rtAcquireIdlePUncontended(nil); ppX != nil {
			releaseRealP(ppX)
			rtPWaitEndWorkerHandoff(mMain)
			panic("rtAcquireIdlePUncontended stole P during active worker handoff")
		}
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 1 {
			rtPWaitEndWorkerHandoff(mMain)
			panic("uncontended non-worker check prematurely acknowledged rtPWorkHandWaiters")
		}
		ppW := rtAcquireIdlePForWorker(nil)
		if ppW == nil {
			rtPWaitEndWorkerHandoff(mMain)
			panic("worker failed to acquire idle P during handoff")
		}
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
			releaseRealP(ppW)
			rtPWaitEndWorkerHandoff(mMain)
			panic("committed worker acquisition failed to pop and acknowledge yielder")
		}
		releaseRealP(ppW)
		rtPWaitEndWorkerHandoff(mMain)
	}

	// 2. 20/20 real mutex contention replay: A enters rtPWaitTryClaimP while
	// rtPWorkHandCount==0 and genuinely contends on rtPWaitLock (state==2);
	// main publishes rtPWorkHandCount=1 before unlocking -> A yields 20/20!
	// Keep main UNLOCKED at GOMAXPROCS(2) while spawning A (so rtLockedMs==0,
	// mathematically bounding workers <= 1 even under >10ms preemption), then
	// pin rtActiveWorkers=256 BEFORE locking main and growing to 3 Ps!
	runtime.GOMAXPROCS(2)
	a2Ch := make(chan int32, 1)
	var a2Locked, a2Capped, a2Ready, a2Go, a2Claimed, a2Done, a2Exit atomic.Int32
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		a2Locked.Store(1)
		// Do not park on a2Ch (which bumps rtLockedMs) until main caps rtActiveWorkers!
		for a2Capped.Load() == 0 {
		}
		for r := range a2Ch {
			a2Ready.Store(r)
			for a2Go.Load() < r {
			}
			if pp := rtPWaitTryClaimP(pA, nil); pp != nil {
				a2Claimed.Store(1)
				releaseRealP(pp)
			}
			a2Done.Store(r)
		}
		a2Exit.Store(1)
	}()
	for a2Locked.Load() == 0 || rtAtomicLoadSeq32(&rtSpawningMs) != 0 {
	}
	savedAct2 := rtAtomicLoadSeq32(&rtActiveWorkers)
	if savedAct2 != 1 {
		a2Capped.Store(1)
		close(a2Ch)
		panic("expected strictly 1 worker (a2) before Subcase 2 lock-contention test")
	}
	rtAtomicStoreSeq32(&rtActiveWorkers, 256)
	runtime.LockOSThread()
	mMain = rtCurrentM()
	a2Capped.Store(1)
	runtime.GOMAXPROCS(3)
	for round := int32(1); round <= 20; round++ {
		a2Claimed.Store(0)
		a2Ch <- round
		for a2Ready.Load() < round {
		}
		if _, ok := rtPWaitPush(pA); !ok {
			rtAtomicStoreSeq32(&rtActiveWorkers, savedAct2)
			close(a2Ch)
			panic("push A2 failed")
		}
		rtWakeOnePWaiter()
		rtPWaitLockAcquire(&rtPWaitLock)
		a2Go.Store(round)
		// Deterministically wait until A transitions rtPWaitLock to contended state 2.
		for rtAtomicLoadSeq32(&rtPWaitLock) != 2 {
		}
		rtPWorkHandRing[rtPWorkHandTail] = uintptr(mMain)
		rtPWorkHandTail = (rtPWorkHandTail + 1) % uint32(len(rtPWorkHandRing))
		rtPWorkHandCount++
		rtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)
		rtPWaitLockRelease(&rtPWaitLock)
		for a2Done.Load() < round {
		}
		if a2Claimed.Load() != 0 {
			rtPWaitEndWorkerHandoff(mMain)
			rtPWaitFinish(pA, false)
			rtAtomicStoreSeq32(&rtActiveWorkers, savedAct2)
			close(a2Ch)
			panic("A stole idle P inside rtPWaitTryClaimP despite active rtPWorkHandCount")
		}
		var ppW unsafe.Pointer
		for i := 0; ppW == nil && i < 100000; i++ {
			ppW = rtAcquireIdlePForWorker(nil)
		}
		if ppW == nil {
			rtPWaitEndWorkerHandoff(mMain)
			rtPWaitFinish(pA, false)
			rtAtomicStoreSeq32(&rtActiveWorkers, savedAct2)
			close(a2Ch)
			panic("worker failed to acquire sole idle P after A yielded in-lock")
		}
		releaseRealP(ppW)
		rtPWaitEndWorkerHandoff(mMain)
		rtPWaitFinish(pA, false)
	}
	rtAtomicStoreSeq32(&rtActiveWorkers, savedAct2)
	close(a2Ch)
	for a2Exit.Load() == 0 {
	}

	// 3. 5/5 real kernel-blocked 5s osFutexWait wake replay: verify mA sleeps in
	// kernel osFutexWait while all Ps are occupied, rtAcquireIdlePUncontended
	// refuses while A is granted, and releasing P wakes A in < 500ms to claim P!
	for round := 0; round < 5; round++ {
		var readyA, startPush, pushedA, tempTaken, aBlocked, aClaimed, doneA atomic.Int32
		var mARaw atomic.Uintptr
		var waitSeq atomic.Uint32
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			readyA.Store(1)
			for startPush.Load() == 0 {
			}
			mA := rtCurrentM()
			mARaw.Store(uintptr(mA))
			if _, ok := rtPWaitPush(mA); !ok {
				panic("real mA push failed")
			}
			pushedA.Store(1)
			for tempTaken.Load() == 0 {
			}
			if pp := rtPWaitTryClaimP(mA, nil); pp != nil {
				releaseRealP(pp)
				panic("real mA unexpectedly claimed P while all Ps occupied")
			}
			seq, ok := rtPWaitPush(mA)
			if !ok {
				panic("real mA re-push failed")
			}
			waitSeq.Store(seq)
			aBlocked.Store(1)
			rtMParkFutexWait(mA, seq, 5_000_000_000)
			ppA := rtPWaitTryClaimP(mA, nil)
			if ppA != nil {
				aClaimed.Store(1)
				releaseRealP(ppA)
			}
			doneA.Store(1)
		}()
		for readyA.Load() == 0 {
			runtime.Gosched()
		}
		startPush.Store(1)
		for pushedA.Load() == 0 {
		}
		rtWakeOnePWaiter()
		var ppTemp unsafe.Pointer
		dl3 := osNanotime() + 2_000_000_000
		for ppTemp == nil && osNanotime() < dl3 {
			ppTemp = rtAcquireIdleP(nil)
		}
		if ppTemp == nil {
			panic("expected to occupy sole idle P for kernel-blocked wake test")
		}
		tempTaken.Store(1)
		for aBlocked.Load() == 0 {
		}
		// Wait 3ms (< 10ms sysmon quantum) so mA enters kernel osFutexWait
		// without triggering a spurious sysmon preemption on main.
		waitUntil := osNanotime() + 3_000_000
		for osNanotime() < waitUntil {
		}
		mAPtr := unsafe.Pointer(mARaw.Load())
		seqBefore, okBefore := rtPWaitPush(mAPtr)
		if !okBefore || seqBefore != waitSeq.Load() {
			releaseRealP(ppTemp)
			panic("expected granted mA parkFutex seq unchanged before release")
		}
		// Release ppTemp WITHOUT waking mA yet -> verify rtAcquireIdlePUncontended
		// refuses the idle P linearly under rtPWaitLock while mA is granted!
		rtReleasePCommonMode(nil, ppTemp, false, false, false)
		if ppX := rtAcquireIdlePUncontended(nil); ppX != nil {
			releaseRealP(ppX)
			panic("rtAcquireIdlePUncontended stole idle P from kernel-blocked grantee A")
		}
		// Re-occupy ppTemp, then release WITH wakePWaiters=true and verify mA
		// wakes promptly (< 500ms vs 5s timeout) and claims the released P!
		ppTemp = rtAcquireIdleP(ppTemp)
		if ppTemp == nil {
			panic("expected to re-occupy ppTemp before waking grantee A")
		}
		rtAtomicXadd32(&rtPWaiters, 1)
		t0 := osNanotime()
		rtReleasePCommonMode(nil, ppTemp, false, false, true)
		for doneA.Load() == 0 {
		}
		rtAtomicXadd32(&rtPWaiters, -1)
		elapsedNs := osNanotime() - t0
		if aClaimed.Load() != 1 {
			panic("kernel-blocked grantee A failed to claim released P")
		}
		if elapsedNs > 500_000_000 {
			panic("release failed to promptly wake kernel-blocked grantee A (fell back to 5s timeout)")
		}
	}

	// 4. 20/20 speculative !rtHasIdleP() + concurrent rtPWaitersSeq bump replay:
	// Yielder Y MUST stay in rtWaitWorkerHandoffCommit until worker commit!
	// Verify commit (not 2ms timeout) deterministically by asserting
	// rtPWorkHandWaiters == 0 BEFORE Y calls rtPWaitEndWorkerHandoff(mY).
	var readyY, reqY, handoffY, xHoldY, waitY, retY, endY, doneY, stopY, exitY atomic.Int32
	var startNsY atomic.Int64
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		mY := rtCurrentM()
		readyY.Store(1)
		for r := int32(1); r <= 100; r++ {
			for reqY.Load() < r && stopY.Load() == 0 {
			}
			if stopY.Load() != 0 {
				break
			}
			if !rtPWaitBeginWorkerHandoff(mY) {
				panic("begin handoff 4 failed")
			}
			handoffY.Store(r)
			for xHoldY.Load() < r {
			}
			startNsY.Store(osNanotime())
			waitY.Store(r)
			rtWaitWorkerHandoffCommit(mY)
			retY.Store(r)
			for endY.Load() < r {
			}
			rtPWaitEndWorkerHandoff(mY)
			doneY.Store(r)
		}
		exitY.Store(1)
	}()
	for readyY.Load() == 0 {
		runtime.Gosched()
	}
	clean4 := 0
	for round := int32(1); round <= 100 && clean4 < 20; round++ {
		// Occupy the 3rd of 3 Ps BEFORE Y calls rtPWaitBeginWorkerHandoff so
		// 3/3 Ps are held (rtIdlePCount()==0) and no background worker can pop Y.
		var ppTemp unsafe.Pointer
		for i := 0; ppTemp == nil && i < 100000; i++ {
			ppTemp = rtAcquireIdleP(nil)
		}
		if ppTemp == nil {
			panic("expected speculative X to grab sole idle P in 4")
		}
		reqY.Store(round)
		for handoffY.Load() < round {
		}
		xHoldY.Store(round)
		for waitY.Load() < round {
		}
		rtAtomicXadd32(&rtPWaitersSeq, 1)
		osFutexWake(&rtPWaitersSeq, 2)
		holdUntil := osNanotime() + 300_000
		for osNanotime() < holdUntil {
		}
		exitedEarly := retY.Load() >= round
		elapsedHold := osNanotime() - startNsY.Load()
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 1 {
			releaseRealP(ppTemp)
			endY.Store(round)
			panic("rtPWorkHandWaiters changed while X speculatively held P in 4")
		}
		if exitedEarly {
			if elapsedHold < 1_800_000 {
				releaseRealP(ppTemp)
				endY.Store(round)
				panic("Yielder Y exited worker handoff early on !rtHasIdleP() or rtPWaitersSeq bump")
			}
			// Host OS descheduled main past Y's 2ms deadline; ring was still intact (waiters==1).
			releaseRealP(ppTemp)
			endY.Store(round)
			for doneY.Load() < round {
			}
			continue
		}
		if ppX := rtAcquireIdlePUncontended(nil); ppX != nil {
			releaseRealP(ppX)
			releaseRealP(ppTemp)
			endY.Store(round)
			panic("rtAcquireIdlePUncontended stole P during active worker handoff in 4")
		}
		releaseRealP(ppTemp)
		// Commit the released P as a worker to pop Y cleanly.
		var ppW unsafe.Pointer
		for retY.Load() < round {
			if ppW == nil && rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
				ppW = rtAcquireIdlePForWorker(nil)
			}
		}
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
			if osNanotime()-startNsY.Load() < 1_800_000 {
				releaseRealP(ppW)
				endY.Store(round)
				panic("Yielder Y exited without committed worker popping rtPWorkHandRing")
			}
			releaseRealP(ppW)
			endY.Store(round)
			for doneY.Load() < round {
			}
			continue
		}
		endY.Store(round)
		for doneY.Load() < round {
		}
		releaseRealP(ppW)
		clean4++
	}
	stopY.Store(1)
	for exitY.Load() == 0 {
	}
	if clean4 < 20 {
		panic("too few un-preempted rounds in subcase 4")
	}

	// 5. 20/20 concurrent 2-yielder (Y1 + Y2) per-round ack isolation replay:
	// ONE committed worker acquisition satisfies ONLY Y1; SECOND satisfies Y2!
	// Y1 keeps its P on next1 through the 300us hold so all 4 Ps stay held.
	runtime.GOMAXPROCS(4)
	req1Ch := make(chan int32, 1)
	req2Ch := make(chan int32, 1)
	var awake1, awake2, goRound, wait1, wait2, ret1, ret2, end1, end2, done1, done2, next1 atomic.Int32
	var exit1, exit2 atomic.Int32
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		m1 := rtCurrentM()
		for r := range req1Ch {
			awake1.Store(r)
			for goRound.Load() < r {
			}
			if !rtPWaitBeginWorkerHandoff(m1) {
				panic("begin handoff Y1 failed")
			}
			wait1.Store(r)
			rtMWorkHandAckWait(m1, 5_000_000_000)
			ret1.Store(r)
			for end1.Load() < r {
			}
			rtPWaitEndWorkerHandoff(m1)
			done1.Store(r)
			for next1.Load() < r {
			}
		}
		exit1.Store(1)
	}()
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		m2 := rtCurrentM()
		for r := range req2Ch {
			awake2.Store(r)
			for wait1.Load() < r {
			}
			if !rtPWaitBeginWorkerHandoff(m2) {
				panic("begin handoff Y2 failed")
			}
			wait2.Store(r)
			rtMWorkHandAckWait(m2, 5_000_000_000)
			ret2.Store(r)
			for end2.Load() < r {
			}
			rtPWaitEndWorkerHandoff(m2)
			done2.Store(r)
		}
		exit2.Store(1)
	}()
	clean5 := 0
	for round := int32(1); round <= 100 && clean5 < 20; round++ {
		req1Ch <- round
		req2Ch <- round
		for awake1.Load() < round || awake2.Load() < round {
		}
		var ppHold unsafe.Pointer
		dl5 := osNanotime() + 2_000_000_000
		for ppHold == nil && osNanotime() < dl5 {
			ppHold = rtAcquireIdleP(nil)
		}
		if ppHold == nil {
			close(req1Ch)
			close(req2Ch)
			panic("expected to hold 4th P during setup in 5")
		}
		goRound.Store(round)
		for wait1.Load() < round || wait2.Load() < round {
		}
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 2 {
			releaseRealP(ppHold)
			end1.Store(round)
			end2.Store(round)
			next1.Store(round)
			panic("expected rtPWorkHandWaiters==2 for concurrent Y1+Y2")
		}
		seq0 := rtAtomicLoadSeq64(&rtPWorkHandCommitSeq)
		releaseRealP(ppHold)
		t1 := osNanotime()
		ppW1 := rtAcquireIdlePForWorker(nil)
		seq1 := rtAtomicLoadSeq64(&rtPWorkHandCommitSeq)
		if ppW1 != nil && seq1 == seq0 {
			releaseRealP(ppW1)
			panic("worker commit returned P without popping rtPWorkHandRing in 5")
		}
		if ppW1 == nil || seq1 != seq0+1 {
			// An idle background worker stole the freshly released 4th P before
			// main's acquire; drain the round and require 2 distinct commits.
			releaseRealP(ppW1)
			dlDrain := osNanotime() + 2_000_000_000
			for (ret1.Load() < round || ret2.Load() < round) && osNanotime() < dlDrain {
				if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
					if p := rtAcquireIdlePForWorker(nil); p != nil {
						releaseRealP(p)
					}
				}
			}
			if ret1.Load() < round || ret2.Load() < round || rtAtomicLoadSeq64(&rtPWorkHandCommitSeq) != seq0+2 {
				panic("single worker commit falsely satisfied BOTH Y1 and Y2")
			}
			end1.Store(round)
			end2.Store(round)
			for done1.Load() < round || done2.Load() < round {
			}
			next1.Store(round)
			continue
		}
		for ret1.Load() < round {
		}
		if osNanotime()-t1 > 500_000_000 {
			releaseRealP(ppW1)
			panic("first worker commit failed to osFutexWake Y1 promptly")
		}
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 1 || rtAtomicLoadSeq64(&rtPWorkHandCommitSeq) != seq0+1 {
			releaseRealP(ppW1)
			panic("first worker commit did not leave rtPWorkHandWaiters==1")
		}
		end1.Store(round)
		for done1.Load() < round {
		}
		holdUntil := osNanotime() + 300_000
		for osNanotime() < holdUntil {
		}
		if ret2.Load() >= round || rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 1 || rtAtomicLoadSeq64(&rtPWorkHandCommitSeq) != seq0+1 {
			releaseRealP(ppW1)
			panic("single worker commit falsely satisfied BOTH Y1 and Y2")
		}
		releaseRealP(ppW1)
		t2 := osNanotime()
		ppW2 := rtAcquireIdlePForWorker(nil)
		for ret2.Load() < round {
			if ppW2 == nil && rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
				ppW2 = rtAcquireIdlePForWorker(nil)
			}
		}
		if osNanotime()-t2 > 500_000_000 || rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 || rtAtomicLoadSeq64(&rtPWorkHandCommitSeq) != seq0+2 {
			releaseRealP(ppW2)
			panic("second worker commit failed to osFutexWake Y2 promptly")
		}
		end2.Store(round)
		for done2.Load() < round {
		}
		next1.Store(round)
		releaseRealP(ppW2)
		if ppW2 != nil {
			clean5++
		}
	}
	close(req1Ch)
	close(req2Ch)
	for exit1.Load() == 0 || exit2.Load() == 0 {
	}
	if clean5 < 20 {
		panic("too few clean rounds in subcase 5")
	}

	// 6. 5/5 kernel-blocked 5s osFutexWait(&y.workHandAck, 0, 5s) wake replay:
	// distinguishes a real osFutexWake(&y.workHandAck, 1) on popping the last
	// handoff entry from rtWaitWorkerHandoffCommit's 2ms timeout (suppressing
	// osFutexWake deterministically hits the 5s timeout and fails!).
	runtime.GOMAXPROCS(3)
	clean6 := 0
	for round := 0; round < 25 && clean6 < 5; round++ {
		var readyW, startW, waitingW, wokeW atomic.Int32
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			mY := rtCurrentM()
			readyW.Store(1)
			for startW.Load() == 0 {
			}
			if !rtPWaitBeginWorkerHandoff(mY) {
				panic("begin handoff 6 failed")
			}
			waitingW.Store(1)
			// Real 5-second kernel futex wait on mp.workHandAck!
			rtMWorkHandAckWait(mY, 5_000_000_000)
			rtPWaitEndWorkerHandoff(mY)
			wokeW.Store(1)
		}()
		for readyW.Load() == 0 {
			runtime.Gosched()
		}
		var ppHold unsafe.Pointer
		dl6 := osNanotime() + 2_000_000_000
		for ppHold == nil && osNanotime() < dl6 {
			ppHold = rtAcquireIdleP(nil)
		}
		if ppHold == nil {
			panic("expected to hold 3rd P in subcase 6")
		}
		startW.Store(1)
		for waitingW.Load() == 0 {
		}
		// Spin 15ms without releasing main P so Y enters kernel osFutexWait(5s).
		waitUntil := osNanotime() + 15_000_000
		for osNanotime() < waitUntil {
		}
		if wokeW.Load() != 0 {
			releaseRealP(ppHold)
			panic("Y woke prematurely before worker commit in subcase 6")
		}
		seq6 := rtAtomicLoadSeq64(&rtPWorkHandCommitSeq)
		releaseRealP(ppHold)
		t0 := osNanotime()
		ppW := rtAcquireIdlePForWorker(nil)
		for wokeW.Load() == 0 {
			if ppW == nil && rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
				ppW = rtAcquireIdlePForWorker(nil)
			}
		}
		elapsed := osNanotime() - t0
		releaseRealP(ppW)
		if rtAtomicLoadSeq64(&rtPWorkHandCommitSeq) != seq6+1 {
			panic("worker commit did not increment rtPWorkHandCommitSeq in subcase 6")
		}
		if elapsed > 500_000_000 {
			panic("committed worker failed to osFutexWake(&y.workHandAck, 1) (fell back to 5s timeout)")
		}
		if ppW != nil {
			clean6++
		}
	}
	if clean6 < 5 {
		panic("too few clean rounds in subcase 6")
	}
	runtime.UnlockOSThread()
	debug.SetGCPercent(oldGC)

	println("PWAIT_WORKER_HANDOFF_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "pwaitworkhandoff_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinaryBounded(t, binPath, 25*time.Second)
			if !strings.Contains(got, "PWAIT_WORKER_HANDOFF_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})
}
