package e2e

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestE2E_CECO_PWaitFIFONonBarging deterministically replays real idle-P
// reservations in compiled -O0 and -O2 binaries to verify:
//  1. Indivisible rtPWaitActive (1 -> grantedBit|0) and strict A/B/C FIFO order
//     under controlled timestamps (100% deterministic under loaded CI).
//  2. Elapsed-time (>= 500us) stalled-grant promotion, atomic
//     rtPWaitEndWorkerHandoff refresh, 0-idle-P busy-window clock preservation,
//     and 0/20 stale-grant TOCTOU steals under atomic rtPWaitTryClaimP.
//  3. Full-ring membership check before capacity rejection + overflow waiter
//     staying registered until a ring slot opens (advancing rtPIdleSeq) and then
//     entering the freed ring slot.
//  4. Speculative non-worker acquire never acknowledging rtPWorkHandWaiters,
//     20/20 in-lock rtPWorkHandWaiters contention replay (A blocked on
//     rtPWaitLock yields to worker), 20/20 fast-path rollback + worker
//     grant-respect replay, and a real kernel-blocked OS-thread waiter waking
//     promptly (< 500ms vs 5s osFutexWait timeout) on rollback.
func TestE2E_CECO_PWaitFIFONonBarging(t *testing.T) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") ||
		(runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("multi-M P-waiter FIFO tests require 64-bit Darwin/Linux")
	}

	t.Run("fifo_pwaiter_non_barging_abc_replay", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/fifononbarge\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"unsafe"
)

//go:linkname rtPWaitPush runtime.rtPWaitPush
func rtPWaitPush(mp unsafe.Pointer) (uint32, bool)

//go:linkname rtPWaitLeaveOverflow runtime.rtPWaitLeaveOverflow
func rtPWaitLeaveOverflow()

//go:linkname rtPWaitBeginWorkerHandoff runtime.rtPWaitBeginWorkerHandoff
func rtPWaitBeginWorkerHandoff()

//go:linkname rtPWaitEndWorkerHandoff runtime.rtPWaitEndWorkerHandoff
func rtPWaitEndWorkerHandoff()

//go:linkname rtPWaitTryClaimP runtime.rtPWaitTryClaimP
func rtPWaitTryClaimP(mp, prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtPWaitFinish runtime.rtPWaitFinish
func rtPWaitFinish(mp unsafe.Pointer, chainWake bool)

//go:linkname rtWakeOnePWaiter runtime.rtWakeOnePWaiter
func rtWakeOnePWaiter()

//go:linkname rtReleasePCommonMode runtime.rtReleasePCommonMode
func rtReleasePCommonMode(mp, pp unsafe.Pointer, clearHandoffs, wakeOnWork, wakePWaiters bool) bool

//go:linkname rtPWaitActive runtime.rtPWaitActive
var rtPWaitActive uint32

//go:linkname rtPWaitGrantSince runtime.rtPWaitGrantSince
var rtPWaitGrantSince int64

//go:linkname rtPIdleSeq runtime.rtPIdleSeq
var rtPIdleSeq uint32

//go:linkname rtPWaitersSeq runtime.rtPWaitersSeq
var rtPWaitersSeq uint32

//go:linkname rtPWaitLock runtime.rtPWaitLock
var rtPWaitLock uint32

//go:linkname rtPWorkHandWaiters runtime.rtPWorkHandWaiters
var rtPWorkHandWaiters uint32

//go:linkname rtAtomicLoadSeq32 runtime.rtAtomicLoadSeq32
func rtAtomicLoadSeq32(addr *uint32) uint32

//go:linkname rtAtomicXadd32 runtime.rtAtomicXadd32
func rtAtomicXadd32(addr *uint32, delta int32) uint32

//go:linkname osNanotime runtime.osNanotime
func osNanotime() int64

//go:linkname rtCurrentM runtime.rtCurrentM
func rtCurrentM() unsafe.Pointer

//go:linkname rtMParkFutexWait runtime.rtMParkFutexWait
func rtMParkFutexWait(mp unsafe.Pointer, seq uint32, timeoutNs int64)

//go:linkname rtAcquireIdleP runtime.rtAcquireIdleP
func rtAcquireIdleP(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtAcquireIdlePPostCheck runtime.rtAcquireIdlePPostCheck
func rtAcquireIdlePPostCheck(pp unsafe.Pointer) unsafe.Pointer

//go:linkname rtAcquireIdlePForWorker runtime.rtAcquireIdlePForWorker
func rtAcquireIdlePForWorker(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtHasIdlePForWorker runtime.rtHasIdlePForWorker
func rtHasIdlePForWorker() bool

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
	// Keep 2 Ps so 1 real idle P is always available for real P reservation.
	runtime.GOMAXPROCS(2)
	var fakeA, fakeB, fakeC [512]uint64
	pA := unsafe.Pointer(&fakeA[0])
	pB := unsafe.Pointer(&fakeB[0])
	pC := unsafe.Pointer(&fakeC[0])

	// 1. Indivisible rtPWaitActive (1 -> grantedBit|0), strict A/B/C FIFO order,
	// and controlled-timestamp healthy-grant (< 500us) boundary checks (20 rounds).
	for round := 0; round < 20; round++ {
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push single A failed")
		}
		if rtAtomicLoadSeq32(&rtPWaitActive) != 1 {
			panic("expected packed rtPWaitActive==1 after pushing sole waiter")
		}
		rtWakeOnePWaiter()
		if v := rtAtomicLoadSeq32(&rtPWaitActive); v != (uint32(1) << 31) {
			panic("expected indivisible rtPWaitActive==grantedBit|0 after popping sole waiter")
		}
		if rtHasIdlePForWorker() {
			panic("expected rtHasIdlePForWorker()==false while sole idle P is reserved for grantee A")
		}
		// Control timestamp explicitly so < 500us boundary is 100% immune to host jitter.
		rtPWaitGrantSince = osNanotime() + 10_000_000_000
		if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
			releaseRealP(pp)
			panic("B barged ahead of solely granted A")
		}
		ppA0 := rtPWaitTryClaimP(pA, nil)
		if ppA0 == nil {
			panic("solely granted A denied real P")
		}
		releaseRealP(ppA0)
		if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {
			panic("expected packed rtPWaitActive==0 after sole waiter claimed P")
		}
		if !rtHasIdlePForWorker() {
			panic("expected rtHasIdlePForWorker()==true once grant cleared")
		}

		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			panic("push B failed")
		}
		if _, ok := rtPWaitPush(pC); !ok {
			panic("push C failed")
		}
		rtWakeOnePWaiter()
		rtPWaitGrantSince = osNanotime() + 10_000_000_000

		for i := 0; i < 10; i++ {
			if pp := rtPWaitTryClaimP(pC, nil); pp != nil {
				releaseRealP(pp)
				panic("C barged ahead of granted A / head B on real P claim")
			}
			if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
				releaseRealP(pp)
				panic("B prematurely revoked healthy grant A under controlled <500us")
			}
		}
		ppA := rtPWaitTryClaimP(pA, nil)
		if ppA == nil {
			panic("granted A denied real P claim")
		}
		releaseRealP(ppA)

		rtWakeOnePWaiter()
		rtPWaitGrantSince = osNanotime() + 10_000_000_000
		if pp := rtPWaitTryClaimP(pC, nil); pp != nil {
			releaseRealP(pp)
			panic("C barged ahead of granted B")
		}
		ppB := rtPWaitTryClaimP(pB, nil)
		if ppB == nil {
			panic("granted B denied real P claim")
		}
		releaseRealP(ppB)

		rtWakeOnePWaiter()
		ppC := rtPWaitTryClaimP(pC, nil)
		if ppC == nil {
			panic("granted C denied real P claim")
		}
		releaseRealP(ppC)
	}

	// 2. 20/20 controlled-timestamp (>= 500us) stalled-grant TOCTOU replay +
	// atomic rtPWaitEndWorkerHandoff refresh + 0-idle-P busy-window preservation.
	for round := 0; round < 20; round++ {
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A2 failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			panic("push B2 failed")
		}
		if _, ok := rtPWaitPush(pC); !ok {
			panic("push C2 failed")
		}
		rtWakeOnePWaiter() // grants A
		if round == 0 {
			// Verify atomic rtPWaitEndWorkerHandoff refreshes stale grant timestamp
			// BEFORE reopening FIFO admission so B cannot barge ahead of A.
			rtPWaitBeginWorkerHandoff()
			rtPWaitGrantSince = osNanotime() - 5_000_000
			rtPWaitEndWorkerHandoff()
			if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
				releaseRealP(pp)
				panic("B revoked grant A immediately after rtPWaitEndWorkerHandoff")
			}
			// Verify 0-idle-P busy window never expires a responsive grantee A:
			// occupy the sole idle P, age timestamp 5ms, let responsive A retry
			// (pauses clock to 0), re-age 5ms to also test sleeping A, then release
			// 0->1 (beganIdle refreshes clock) -> B MUST NOT barge ahead of A!
			ppBusy := rtAcquireIdleP(nil)
			if ppBusy == nil {
				panic("expected to occupy sole idle P for busy-window test")
			}
			rtPWaitGrantSince = osNanotime() - 5_000_000
			if pp := rtPWaitTryClaimP(pA, nil); pp != nil {
				releaseRealP(pp)
				releaseRealP(ppBusy)
				panic("A claimed non-existent P during busy window")
			}
			if rtPWaitGrantSince != 0 {
				releaseRealP(ppBusy)
				panic("expected responsive A claim on 0 idle Ps to pause rtPWaitGrantSince=0")
			}
			rtPWaitGrantSince = osNanotime() - 5_000_000
			releaseRealP(ppBusy) // 0->1 beganIdle refreshes rtPWaitGrantSince!
			if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
				releaseRealP(pp)
				panic("B overtook responsive A right after 0-idle-P busy window ended")
			}
		}
		// Explicitly age rtPWaitGrantSince past 500us while idle P exists -> B promotes!
		rtPWaitGrantSince = osNanotime() - 1_000_000
		ppB := rtPWaitTryClaimP(pB, nil)
		if ppB == nil {
			panic("B failed atomic stalled-grant promotion at controlled >= 500us")
		}
		if pp := rtPWaitTryClaimP(pA, nil); pp != nil {
			releaseRealP(pp)
			releaseRealP(ppB)
			panic("stale A stole P while B owned promoted P")
		}
		releaseRealP(ppB)
		if pp := rtPWaitTryClaimP(pA, nil); pp != nil {
			releaseRealP(pp)
			panic("stale A barged ahead of ring head C after revoked grant")
		}
		ppC := rtPWaitTryClaimP(pC, nil)
		if ppC == nil {
			panic("ring head C denied real P claim")
		}
		releaseRealP(ppC)
		rtPWaitFinish(pA, false)
	}

	// 3. Full-ring membership check BEFORE capacity rejection + keep overflow
	// waiter registered until a ring slot opens, verify rtPIdleSeq advances
	// BEFORE rtPWaitLeaveOverflow, and verify waiter then enters the freed slot!
	var ringBufs [130][512]uint64
	pushed := 0
	for i := 0; i < len(ringBufs); i++ {
		if _, ok := rtPWaitPush(unsafe.Pointer(&ringBufs[i][0])); ok {
			pushed++
		} else {
			rtPWaitLeaveOverflow()
			break
		}
	}
	if pushed == 0 || pushed >= len(ringBufs) {
		panic("unexpected ring overflow threshold")
	}
	if _, ok := rtPWaitPush(unsafe.Pointer(&ringBufs[0][0])); !ok {
		panic("already-enqueued M rejected on full ring")
	}
	pOver := unsafe.Pointer(&ringBufs[pushed][0])
	seqOver, inRing := rtPWaitPush(pOver)
	if inRing {
		panic("expected overflow push to report !inRing on full ring")
	}
	if rtAtomicLoadSeq32(&rtPIdleSeq) != seqOver {
		panic("unexpected rtPIdleSeq change before opening ring slot")
	}
	if pp := rtPWaitTryClaimP(pOver, nil); pp != nil {
		releaseRealP(pp)
		panic("overflow waiter barged real P while ring non-empty")
	}
	// Open one ring slot while pOver is STILL registered in rtPWaitOverflow ->
	// MUST advance rtPIdleSeq to wake the overflow waiter!
	rtPWaitFinish(unsafe.Pointer(&ringBufs[0][0]), false)
	if rtAtomicLoadSeq32(&rtPIdleSeq) == seqOver {
		panic("opening ring slot failed to advance rtPIdleSeq for registered overflow waiter")
	}
	rtPWaitLeaveOverflow()
	if _, ok := rtPWaitPush(pOver); !ok {
		panic("overflow waiter failed to enter freed ring slot after wake")
	}
	rtPWaitFinish(pOver, false)
	for i := 1; i < pushed; i++ {
		rtPWaitFinish(unsafe.Pointer(&ringBufs[i][0]), false)
	}
	if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {
		panic("expected rtPWaitActive==0 after full drain")
	}

	// 4a. Speculative non-worker acquire MUST NOT acknowledge rtPWorkHandWaiters;
	// only committed rtAcquireIdlePForWorker advances rtPWaitersSeq!
	for round := 0; round < 20; round++ {
		rtPWaitBeginWorkerHandoff()
		wseq := rtAtomicLoadSeq32(&rtPWaitersSeq)
		ppTemp := rtAcquireIdleP(nil)
		if ppTemp == nil {
			rtPWaitEndWorkerHandoff()
			panic("expected speculative rtAcquireIdleP to transiently reserve sole idle P")
		}
		if rtAtomicLoadSeq32(&rtPWaitersSeq) != wseq {
			releaseRealP(ppTemp)
			rtPWaitEndWorkerHandoff()
			panic("speculative non-worker rtAcquireIdleP prematurely acknowledged rtPWorkHandWaiters")
		}
		if ppX := rtAcquireIdlePPostCheck(ppTemp); ppX != nil {
			releaseRealP(ppX)
			rtPWaitEndWorkerHandoff()
			panic("post-check failed to roll back speculative non-worker acquire during handoff")
		}
		ppW := rtAcquireIdlePForWorker(nil)
		if ppW == nil {
			rtPWaitEndWorkerHandoff()
			panic("worker failed to acquire rolled-back P during handoff")
		}
		if rtAtomicLoadSeq32(&rtPWaitersSeq) == wseq {
			releaseRealP(ppW)
			rtPWaitEndWorkerHandoff()
			panic("committed worker acquisition failed to acknowledge rtPWorkHandWaiters")
		}
		releaseRealP(ppW)
		rtPWaitEndWorkerHandoff()
	}

	// 4b. 20/20 in-lock rtPWorkHandWaiters contention replay: A enters
	// rtPWaitTryClaimP while rtPWorkHandWaiters==0, blocks on rtPWaitLock,
	// rtPWorkHandWaiters becomes 1 BEFORE lock releases -> A MUST return nil
	// inside the lock (0/20 steals) and yield the sole idle P to the worker (20/20)!
	// Both threads stay locked and use pure atomic + osNanotime handshakes so
	// Go scheduling never interferes while holding rtPWaitLock or fake grants.
	oldGC := debug.SetGCPercent(-1)
	runtime.GOMAXPROCS(3)
	runtime.LockOSThread()
	for round := 0; round < 20; round++ {
		var readyA atomic.Int32
		var goA atomic.Int32
		var entered atomic.Int32
		var claimed atomic.Int32
		var doneA atomic.Int32
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			readyA.Store(1)
			for goA.Load() == 0 {
			}
			entered.Store(1)
			if pp := rtPWaitTryClaimP(pA, nil); pp != nil {
				claimed.Store(1)
				releaseRealP(pp)
			}
			doneA.Store(1)
		}()
		for readyA.Load() == 0 {
			runtime.Gosched()
		}
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A4b failed")
		}
		rtWakeOnePWaiter()
		rtPWaitLockAcquire(&rtPWaitLock)
		goA.Store(1)
		for entered.Load() == 0 {
		}
		// Pure non-suspending spin so A passes unlocked precheck and blocks on rtPWaitLock.
		spinUntil := osNanotime() + 1_000_000
		for osNanotime() < spinUntil {
		}
		// Publish worker handoff WHILE holding rtPWaitLock before releasing!
		rtAtomicXadd32(&rtPWorkHandWaiters, 1)
		rtPWaitLockRelease(&rtPWaitLock)
		for doneA.Load() == 0 {
		}
		if claimed.Load() != 0 {
			rtPWaitEndWorkerHandoff()
			rtPWaitFinish(pA, false)
			panic("A stole idle P inside rtPWaitTryClaimP despite active rtPWorkHandWaiters")
		}
		var ppW unsafe.Pointer
		for i := 0; ppW == nil && i < 100000; i++ {
			ppW = rtAcquireIdlePForWorker(nil)
		}
		if ppW == nil {
			rtPWaitEndWorkerHandoff()
			rtPWaitFinish(pA, false)
			panic("worker failed to acquire sole idle P after A yielded in-lock")
		}
		releaseRealP(ppW)
		rtPWaitEndWorkerHandoff()
		rtPWaitFinish(pA, false)
	}

	// 4c. Real kernel-blocked OS-thread waiter rollback replay: locked OS thread
	// A genuinely enters 5s kernel osFutexWait after seeing X's transient hold;
	// X's rollback MUST wake A promptly (< 500ms vs 5s timeout) to claim P!
	for round := 0; round < 5; round++ {
		var readyA atomic.Int32
		var startPush atomic.Int32
		var pushedA atomic.Int32
		var tempTaken atomic.Int32
		var aBlocked atomic.Int32
		var aClaimed atomic.Int32
		var doneA atomic.Int32
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			readyA.Store(1)
			for startPush.Load() == 0 {
			}
			mA := rtCurrentM()
			if _, ok := rtPWaitPush(mA); !ok {
				panic("real mA push failed")
			}
			pushedA.Store(1)
			for tempTaken.Load() == 0 {
			}
			// First try while X transiently holds the sole idle P -> MUST get nil.
			if pp := rtPWaitTryClaimP(mA, nil); pp != nil {
				releaseRealP(pp)
				panic("real mA unexpectedly claimed P while X held it")
			}
			seq, ok := rtPWaitPush(mA)
			if !ok {
				panic("real mA re-push failed")
			}
			aBlocked.Store(1)
			// Real 5-second kernel futex wait!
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
		for i := 0; ppTemp == nil && i < 100000; i++ {
			ppTemp = rtAcquireIdleP(nil)
		}
		if ppTemp == nil {
			panic("expected to grab sole idle P for kernel-blocked rollback test")
		}
		tempTaken.Store(1)
		for aBlocked.Load() == 0 {
		}
		// Pure osNanotime spin (never release main P!) so A enters kernel osFutexWait.
		waitUntil := osNanotime() + 15_000_000
		for osNanotime() < waitUntil {
		}
		t0 := osNanotime()
		if ppX := rtAcquireIdlePPostCheck(ppTemp); ppX != nil {
			releaseRealP(ppX)
			panic("X stole P from kernel-blocked grantee A")
		}
		for doneA.Load() == 0 {
		}
		elapsedNs := osNanotime() - t0
		if aClaimed.Load() != 1 {
			panic("kernel-blocked grantee A failed to claim rolled-back P")
		}
		if elapsedNs > 500_000_000 {
			panic("rollback failed to promptly wake kernel-blocked grantee A (fell back to 5s timeout)")
		}
	}
	runtime.UnlockOSThread()
	debug.SetGCPercent(oldGC)

	println("FIFO_NON_BARGING_ABC_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "fifononbarge_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinaryBounded(t, binPath, 25*time.Second)
			if !strings.Contains(got, "FIFO_NON_BARGING_ABC_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})
}
