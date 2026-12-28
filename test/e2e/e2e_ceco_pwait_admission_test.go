package e2e

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestE2E_CECO_PWaitAdmissionBoundaries replays compiled -O0/-O2 admission-boundary
// scenarios: (0) zero-worker staged uncontended handoff refusal, (1) ineligible main
// vs eligible worker netpoll owner fallback, (2) 2-worker single-handoff contention
// with granted A and commit-audit verification, (3b) uncontended X racing
// rtReleasePFairYield with 0 pre-commit steals, and (4a/4b) zero-token post-park abort.
func TestE2E_CECO_PWaitAdmissionBoundaries(t *testing.T) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") ||
		(runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("multi-M P-waiter admission tests require 64-bit Darwin/Linux")
	}

	t.Run("speculative_wakep_two_workers_and_netpoll_eligibility", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/pwaitadmit\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"time"
	"unsafe"
)

//go:linkname rtEnableMultiMForce runtime.rtEnableMultiMForce
func rtEnableMultiMForce()

//go:linkname osNanotime runtime.osNanotime
func osNanotime() int64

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

//go:linkname rtReleasePFairYield runtime.rtReleasePFairYield
func rtReleasePFairYield(mp, pp unsafe.Pointer) bool

//go:linkname rtHasEligibleNetpollOwner runtime.rtHasEligibleNetpollOwner
func rtHasEligibleNetpollOwner(mp unsafe.Pointer) bool

//go:linkname rtAcquireIdleP runtime.rtAcquireIdleP
func rtAcquireIdleP(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtAcquireIdlePUncontended runtime.rtAcquireIdlePUncontended
func rtAcquireIdlePUncontended(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtAcquireIdlePForWorker runtime.rtAcquireIdlePForWorker
func rtAcquireIdlePForWorker(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtIdlePCount runtime.rtIdlePCount
func rtIdlePCount() int32

//go:linkname rtWakePForHandoff runtime.rtWakePForHandoff
func rtWakePForHandoff(mp unsafe.Pointer) bool

//go:linkname rtMWorkHandAckWait runtime.rtMWorkHandAckWait
func rtMWorkHandAckWait(mp unsafe.Pointer, timeoutNs int64)

//go:linkname rtAtomicXadd32 runtime.rtAtomicXadd32
func rtAtomicXadd32(addr *uint32, delta int32) uint32

//go:linkname osFutexWake runtime.osFutexWake
func osFutexWake(addr *uint32, n int32)

//go:linkname rtWorkerWakeSeq runtime.rtWorkerWakeSeq
var rtWorkerWakeSeq uint32

//go:linkname rtCurrentM runtime.rtCurrentM
func rtCurrentM() unsafe.Pointer

//go:linkname rtAtomicLoadSeq32 runtime.rtAtomicLoadSeq32
func rtAtomicLoadSeq32(addr *uint32) uint32

//go:linkname rtAtomicLoad64 runtime.rtAtomicLoad64
func rtAtomicLoad64(addr *uint64) uint64

//go:linkname rtAtomicStoreSeq32 runtime.rtAtomicStoreSeq32
func rtAtomicStoreSeq32(addr *uint32, val uint32)

//go:linkname rtAtomicStorePtr runtime.rtAtomicStorePtr
func rtAtomicStorePtr(addr *unsafe.Pointer, val unsafe.Pointer)

//go:linkname rtPWorkHandWaiters runtime.rtPWorkHandWaiters
var rtPWorkHandWaiters uint32

//go:linkname rtPWorkHandCommitSeq runtime.rtPWorkHandCommitSeq
var rtPWorkHandCommitSeq uint64

//go:linkname rtPWorkHandCommitM runtime.rtPWorkHandCommitM
var rtPWorkHandCommitM uintptr

//go:linkname rtPWorkHandCommitP runtime.rtPWorkHandCommitP
var rtPWorkHandCommitP uintptr

//go:linkname rtPWorkHandCommitY runtime.rtPWorkHandCommitY
var rtPWorkHandCommitY uintptr

//go:linkname rtPWaiters runtime.rtPWaiters
var rtPWaiters uint32

//go:linkname rtPReleaseTurn runtime.rtPReleaseTurn
var rtPReleaseTurn uint32

//go:linkname rtPWaitGrantM runtime.rtPWaitGrantM
var rtPWaitGrantM uintptr

//go:linkname rtWorkerPark runtime.rtWorkerPark
var rtWorkerPark uint64

//go:linkname rtWorkerWaking runtime.rtWorkerWaking
var rtWorkerWaking uint32

//go:linkname rtNetpollOwner runtime.rtNetpollOwner
var rtNetpollOwner uint32

//go:linkname rtNetpollOwnerM runtime.rtNetpollOwnerM
var rtNetpollOwnerM unsafe.Pointer

//go:linkname rtNeedWorkerMs runtime.rtNeedWorkerMs
var rtNeedWorkerMs uint32

//go:linkname rtWakeP runtime.rtWakeP
func rtWakeP()

//go:linkname rtActiveWorkers runtime.rtActiveWorkers
var rtActiveWorkers uint32

//go:linkname rtSpawningMs runtime.rtSpawningMs
var rtSpawningMs uint32

//go:linkname rtLockedMs runtime.rtLockedMs
var rtLockedMs uint32

func releaseRealP(pp unsafe.Pointer) {
	if pp != nil {
		rtReleasePCommonMode(nil, pp, false, false, false)
	}
}

func main() {
	oldGC := debug.SetGCPercent(-1)
	runtime.GOMAXPROCS(2)
	rtEnableMultiMForce()
	runtime.LockOSThread()
	mMain := rtCurrentM()

	var fakeA, fakeB, fakeW, fakeOther [512]uint64
	pA := unsafe.Pointer(&fakeA[0])
	pB := unsafe.Pointer(&fakeB[0])
	pW := unsafe.Pointer(&fakeW[0])
	pOther := unsafe.Pointer(&fakeOther[0])

	// 0 (staged Subcase 3a): Run FIRST while ZERO workers have ever been spawned
	// (rtActiveWorkers == 0) at GOMAXPROCS(2), guaranteeing 1 real idle P and
	// ZERO background workers that could pop mMain! Verify rtAcquireIdlePUncontended
	// returns nil strictly because rtPWorkHandWaiters == 1 (which STILL holds
	// AFTER refusal!), and succeeds immediately once handoff ends!
	if rtAtomicLoadSeq32(&rtActiveWorkers) != 0 {
		panic("expected 0 active workers before staged uncontended handoff refusal test")
	}
	for round := 0; round < 20; round++ {
		if rtIdlePCount() < 1 {
			panic("expected >= 1 idle P in zero-worker staged handoff refusal test")
		}
		if !rtPWaitBeginWorkerHandoff(mMain) {
			panic("staged begin handoff failed")
		}
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 1 || rtIdlePCount() < 1 {
			rtPWaitEndWorkerHandoff(mMain)
			panic("staged handoff precondition violated before rtAcquireIdlePUncontended")
		}
		if pp := rtAcquireIdlePUncontended(nil); pp != nil {
			releaseRealP(pp)
			rtPWaitEndWorkerHandoff(mMain)
			panic("rtAcquireIdlePUncontended stole available idle P during staged active handoff")
		}
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 1 || rtIdlePCount() < 1 {
			rtPWaitEndWorkerHandoff(mMain)
			panic("handoff entry or idle P vanished during zero-worker staged refusal check")
		}
		rtPWaitEndWorkerHandoff(mMain)
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
			panic("rtPWaitEndWorkerHandoff failed to clear rtPWorkHandWaiters")
		}
		ppAfter := rtAcquireIdlePUncontended(nil)
		if ppAfter == nil {
			panic("rtAcquireIdlePUncontended failed to acquire available idle P after staged handoff ended")
		}
		releaseRealP(ppAfter)
	}

	// 1. 20/20 ineligible main netpoll owner (rtNetpollOwner==2 with
	// rtNeedWorkerMs!=0) vs eligible worker netpoll owner (rtNetpollOwner==1):
	// Run FIRST while 0 workers exist (rtWorkerPark==0) with spawn cap saturated.
	savedOwner := rtAtomicLoadSeq32(&rtNetpollOwner)
	savedOwnerM := rtNetpollOwnerM
	savedActive := rtAtomicLoadSeq32(&rtActiveWorkers)
	savedNeedW := rtAtomicLoadSeq32(&rtNeedWorkerMs)
	rtAtomicStoreSeq32(&rtActiveWorkers, 256)
	rtAtomicStoreSeq32(&rtNeedWorkerMs, 1)

	var runDone atomic.Int32
	for round := 0; round < 20; round++ {
		ppY := rtAcquireIdleP(nil)
		if ppY == nil {
			panic("expected ppY in netpoll eligibility test")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			releaseRealP(ppY)
			panic("push B failed in netpoll eligibility test")
		}
		go func() {
			runDone.Add(1)
		}()
		// 1a. Ineligible main netpoll owner (2 with rtNeedWorkerMs==1):
		// Keep rtPWaiters == 1, force worker turn (rtPReleaseTurn=0 -> Xadd=1),
		// and verify rtReleasePFairYield falls back to rtWakeOnePWaiter() so pB
		// receives rtPWaitGrantM and claims the released P immediately!
		rtAtomicStoreSeq32(&rtNetpollOwner, 2)
		rtAtomicStorePtr(&rtNetpollOwnerM, mMain)
		if rtHasEligibleNetpollOwner(pW) {
			releaseRealP(ppY)
			panic("ineligible main netpoll owner (rtNeedWorkerMs==1) reported eligible")
		}
		rtAtomicStoreSeq32(&rtPWaiters, 1)
		rtAtomicStoreSeq32(&rtPReleaseTurn, 0)
		handInelig := rtReleasePFairYield(pW, ppY)
		if handInelig || rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
			rtPWaitEndWorkerHandoff(pW)
			rtAtomicStoreSeq32(&rtPWaiters, 0)
			panic("ineligible main netpoll owner (rtNeedWorkerMs==1) falsely preserved worker handoff")
		}
		if rtPWaitGrantM != uintptr(pB) {
			rtAtomicStoreSeq32(&rtPWaiters, 0)
			rtPWaitFinish(pB, false)
			panic("ineligible main netpoll fallback failed to grant queued waiter B via rtWakeOnePWaiter")
		}
		ppB := rtPWaitTryClaimP(pB, nil)
		if ppB == nil {
			rtAtomicStoreSeq32(&rtPWaiters, 0)
			rtPWaitFinish(pB, false)
			panic("granted waiter B failed to claim fallback P immediately after ineligible netpoll cancel")
		}
		releaseRealP(ppB)
		rtPWaitFinish(pB, false)
		// 1b. Eligible worker netpoll owner (1, distinct M) with rtPWaiters==1 and
		// forced worker turn (rtPReleaseTurn=0 -> Xadd=1):
		if _, ok := rtPWaitPush(pB); !ok {
			rtAtomicStoreSeq32(&rtPWaiters, 0)
			panic("push B for 1b failed")
		}
		ppY2 := rtAcquireIdleP(nil)
		if ppY2 == nil {
			rtAtomicStoreSeq32(&rtPWaiters, 0)
			panic("expected ppY2 in eligible worker netpoll owner test")
		}
		rtAtomicStoreSeq32(&rtNetpollOwner, 1)
		rtAtomicStorePtr(&rtNetpollOwnerM, pOther)
		if !rtHasEligibleNetpollOwner(pW) {
			releaseRealP(ppY2)
			rtAtomicStoreSeq32(&rtPWaiters, 0)
			panic("eligible worker netpoll owner (1, distinct M) reported ineligible")
		}
		rtAtomicStoreSeq32(&rtPReleaseTurn, 0)
		handElig := rtReleasePFairYield(pW, ppY2)
		rtPWaitEndWorkerHandoff(pW)
		rtAtomicStoreSeq32(&rtPWaiters, 0)
		if !handElig {
			panic("eligible worker netpoll owner (1) failed to preserve worker handoff")
		}
		rtPWaitFinish(pB, false)
	}
	rtAtomicStoreSeq32(&rtNetpollOwner, savedOwner)
	rtAtomicStorePtr(&rtNetpollOwnerM, savedOwnerM)
	// Drain the 20 queued goroutines at GOMAXPROCS(2) via strictly 1 worker M
	// (without parking main, so rtLockedMs==0 and maxWorkers==1) before Subcase 2.
	rtAtomicStoreSeq32(&rtActiveWorkers, savedActive)
	rtAtomicStoreSeq32(&rtNeedWorkerMs, savedNeedW)
	for runDone.Load() < 20 {
		if (rtAtomicLoad64(&rtWorkerPark)>>32) > 0 ||
			(rtAtomicLoadSeq32(&rtSpawningMs) == 0 && rtAtomicLoadSeq32(&rtActiveWorkers) == 0) {
			rtWakeP()
		}
	}

	// 2. 20/20 two-worker (W1 + W2) 1-handoff contention with granted A:
	// Spawn W1 and W2 at GOMAXPROCS(3) (main + strictly 2 workers) and hold
	// them on wCapped BEFORE they ever park on w1Ch/w2Ch, then cap
	// rtActiveWorkers=256 BEFORE growing to GOMAXPROCS(5). This prevents any
	// 3rd background worker M from spawning and spuriously popping mMain!
	runtime.GOMAXPROCS(3)
	w1Ch := make(chan int32, 1)
	w2Ch := make(chan int32, 1)
	var wLocked, wCapped atomic.Int32
	var ready1, ready2, goW, done1, done2, rel, ex1, ex2 atomic.Int32
	var got1, got2, mW1, mW2 atomic.Uintptr
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		mW1.Store(uintptr(rtCurrentM()))
		wLocked.Add(1)
		for wCapped.Load() == 0 {
		}
		for r := range w1Ch {
			ready1.Store(r)
			for goW.Load() < r {
			}
			got1.Store(uintptr(rtAcquireIdlePForWorker(nil)))
			done1.Store(r)
			for rel.Load() < r {
			}
		}
		ex1.Store(1)
	}()
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		mW2.Store(uintptr(rtCurrentM()))
		wLocked.Add(1)
		for wCapped.Load() == 0 {
		}
		for r := range w2Ch {
			ready2.Store(r)
			for goW.Load() < r {
			}
			got2.Store(uintptr(rtAcquireIdlePForWorker(nil)))
			done2.Store(r)
			for rel.Load() < r {
			}
		}
		ex2.Store(1)
	}()
	for wLocked.Load() < 2 || rtAtomicLoadSeq32(&rtSpawningMs) != 0 {
		if (rtAtomicLoad64(&rtWorkerPark)>>32) > 0 ||
			(rtAtomicLoadSeq32(&rtSpawningMs) == 0 && rtAtomicLoadSeq32(&rtActiveWorkers) < 2) {
			rtWakeP()
		}
	}
	savedActive2 := rtAtomicLoadSeq32(&rtActiveWorkers)
	if savedActive2 != 2 {
		wCapped.Store(1)
		close(w1Ch)
		close(w2Ch)
		println("unexpected worker count before Subcase 2:", savedActive2)
		panic("expected strictly 2 active workers (W1 + W2) before Subcase 2")
	}
	rtAtomicStoreSeq32(&rtActiveWorkers, 256)
	wCapped.Store(1)
	runtime.GOMAXPROCS(5) // main(1) + W1(1) + W2(1) + 2 idle Ps = 5, 0 background workers!

	for round := int32(1); round <= 20; round++ {
		w1Ch <- round
		w2Ch <- round
		for ready1.Load() < round || ready2.Load() < round {
			runtime.Gosched()
		}
		// Hold both spare Ps (5/5 Ps occupied) while setting up A's grant and the
		// sole handoff entry so no parked background worker can pop mMain first!
		var ppH1, ppH2 unsafe.Pointer
		dlH := osNanotime() + 2_000_000_000
		for ppH1 == nil && osNanotime() < dlH {
			ppH1 = rtAcquireIdleP(nil)
		}
		for ppH2 == nil && osNanotime() < dlH {
			ppH2 = rtAcquireIdleP(nil)
		}
		if ppH1 == nil || ppH2 == nil {
			releaseRealP(ppH1)
			releaseRealP(ppH2)
			close(w1Ch)
			close(w2Ch)
			panic("expected 2 spare Ps in 2-worker contention test")
		}
		if _, ok := rtPWaitPush(pA); !ok {
			releaseRealP(ppH1)
			releaseRealP(ppH2)
			close(w1Ch)
			close(w2Ch)
			panic("push A failed")
		}
		rtWakeOnePWaiter() // grants A
		if !rtPWaitBeginWorkerHandoff(mMain) {
			releaseRealP(ppH1)
			releaseRealP(ppH2)
			close(w1Ch)
			close(w2Ch)
			panic("begin handoff failed")
		}
		// Release both spare Ps without waking background workers, then unleash W1+W2!
		cSeqBefore := rtAtomicLoad64(&rtPWorkHandCommitSeq)
		releaseRealP(ppH1)
		releaseRealP(ppH2)
		got1.Store(0)
		got2.Store(0)
		goW.Store(round)
		for done1.Load() < round || done2.Load() < round {
		}
		pp1 := unsafe.Pointer(got1.Load())
		pp2 := unsafe.Pointer(got2.Load())
		kept := 0
		if pp1 != nil {
			kept++
		}
		if pp2 != nil {
			kept++
		}
		cSeqAfter := rtAtomicLoad64(&rtPWorkHandCommitSeq)
		cM, cP, cY := rtPWorkHandCommitM, rtPWorkHandCommitP, rtPWorkHandCommitY
		if kept != 1 || cSeqAfter != cSeqBefore+1 || cY != uintptr(mMain) ||
			(cM != mW1.Load() && cM != mW2.Load()) ||
			(cP != uintptr(pp1) && cP != uintptr(pp2)) {
			println("Subcase 2 mismatch: kept=", kept, "hand=", rtAtomicLoadSeq32(&rtPWorkHandWaiters),
				"cSeq=", cSeqBefore, "->", cSeqAfter, "cM=", cM, "mW1=", mW1.Load(), "mW2=", mW2.Load(),
				"cP=", cP, "cY=", cY, "mMain=", uintptr(mMain),
				"activeWorkers=", rtAtomicLoadSeq32(&rtActiveWorkers), "savedActive2=", savedActive2,
				"lockedMs=", rtAtomicLoadSeq32(&rtLockedMs), "parked=", rtAtomicLoad64(&rtWorkerPark)>>32,
				"idlePs=", rtIdlePCount())
			releaseRealP(pp1)
			releaseRealP(pp2)
			rtPWaitEndWorkerHandoff(mMain)
			rtPWaitFinish(pA, false)
			rel.Store(round)
			close(w1Ch)
			close(w2Ch)
			rtAtomicStoreSeq32(&rtActiveWorkers, savedActive2)
			panic("expected strictly 1 of W1/W2 to commit handoff and keep a P when handCount==1 and A is granted")
		}
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
			releaseRealP(pp1)
			releaseRealP(pp2)
			rtPWaitEndWorkerHandoff(mMain)
			rtPWaitFinish(pA, false)
			rel.Store(round)
			close(w1Ch)
			close(w2Ch)
			panic("winning worker failed to pop sole handoff entry")
		}
		ppA := rtPWaitTryClaimP(pA, nil)
		if ppA == nil {
			releaseRealP(pp1)
			releaseRealP(pp2)
			rtPWaitEndWorkerHandoff(mMain)
			rtPWaitFinish(pA, false)
			rel.Store(round)
			close(w1Ch)
			close(w2Ch)
			panic("grantee A denied P after 2-worker single-handoff contention")
		}
		releaseRealP(ppA)
		releaseRealP(pp1)
		releaseRealP(pp2)
		rtPWaitEndWorkerHandoff(mMain)
		rel.Store(round)
	}
	close(w1Ch)
	close(w2Ch)
	for ex1.Load() == 0 || ex2.Load() == 0 {
	}

	// 3b. 20/20 uncontended non-worker X racing rtAcquireIdlePUncontended(nil)
	// against rtReleasePFairYield: keep rtActiveWorkers pinned to 256 so strictly
	// 2 worker Ms exist (W1 running locked X, W2 sole idle worker).
	runtime.GOMAXPROCS(3) // main(1) + X(1) + 1 spare P = 3
	for (rtAtomicLoad64(&rtWorkerPark) >> 32) < 2 {
	}
	armCh := make(chan int32, 1)
	var xReadyRound, xStartSpin, xSpinning, yReturned, xDone, exitX atomic.Int32
	var xStoleBeforeCommit, xRefused, run2 atomic.Int32
	var cSeqRound atomic.Uint64
	var mX atomic.Uintptr
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		mX.Store(uintptr(rtCurrentM()))
		for r := range armCh {
			xReadyRound.Store(r)
			for xStartSpin.Load() < r {
			}
			xSpinning.Store(r)
			roundSeq := cSeqRound.Load()
			for yReturned.Load() < r {
				if pp := rtAcquireIdlePUncontended(nil); pp != nil {
					if rtAtomicLoad64(&rtPWorkHandCommitSeq) == roundSeq {
						xStoleBeforeCommit.Add(1)
					}
					releaseRealP(pp)
				} else if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
					xRefused.Add(1)
				}
			}
			xDone.Store(r)
		}
		exitX.Store(1)
	}()
	for round := int32(1); round <= 40 && (round <= 20 || xRefused.Load() < 5); round++ {
		// Wait for at least one real idle worker to park in rtWorkerPark.
		for (rtAtomicLoad64(&rtWorkerPark) >> 32) == 0 {
		}
		armCh <- round
		for xReadyRound.Load() < round {
			if round == 1 && (rtAtomicLoad64(&rtWorkerPark)>>32) > 0 {
				rtWakeP()
			}
		}
		var ppY unsafe.Pointer
		dlY := osNanotime() + 2_000_000_000
		for ppY == nil && osNanotime() < dlY {
			ppY = rtAcquireIdleP(nil)
		}
		if ppY == nil {
			close(armCh)
			panic("expected ppY in uncontended handoff refusal test")
		}
		// 3/3 Ps occupied -> queue a real runnable G so hasWorkerWork == true!
		// It holds the worker's P until xDone>=round so X never grabs a post-handoff P.
		r := round
		go func() {
			run2.Add(1)
			for xDone.Load() < r {
			}
		}()
		cSeqBefore := rtAtomicLoad64(&rtPWorkHandCommitSeq)
		cSeqRound.Store(cSeqBefore)
		xStartSpin.Store(round)
		for xSpinning.Load() < round {
		}
		run2Pre := run2.Load()
		parkPre := rtAtomicLoad64(&rtWorkerPark)
		wakingPre := rtAtomicLoadSeq32(&rtWorkerWaking)
		idlePre := rtIdlePCount()
		if run2Pre >= round {
			// Rare >10ms host pause let sysmon preempt locked X into rtLockedMYield,
			// which already woke W2 to run this round's goroutine; finish round cleanly.
			releaseRealP(ppY)
			yReturned.Store(round)
			for xDone.Load() < round {
			}
			continue
		}
		rtAtomicStoreSeq32(&rtPReleaseTurn, 0)
		hand := rtReleasePFairYield(pW, ppY)
		yReturned.Store(round)
		for xDone.Load() < round {
		}
		if !hand {
			println("Subcase 3b !hand: round=", round, "pre=", parkPre, wakingPre, idlePre, run2Pre,
				"post=", rtAtomicLoad64(&rtWorkerPark), rtAtomicLoadSeq32(&rtWorkerWaking),
				rtAtomicLoadSeq32(&rtPWaiters), rtIdlePCount(), run2.Load(), cSeqBefore, rtAtomicLoad64(&rtPWorkHandCommitSeq))
			rtPWaitEndWorkerHandoff(pW)
			close(armCh)
			panic("rtReleasePFairYield aborted handoff while real parked worker was available")
		}
		if xStoleBeforeCommit.Load() != 0 {
			rtPWaitEndWorkerHandoff(pW)
			close(armCh)
			panic("rtAcquireIdlePUncontended stole P BEFORE worker handoff commit")
		}
		for run2.Load() < round {
		}
		cSeqAfter := rtAtomicLoad64(&rtPWorkHandCommitSeq)
		if cSeqAfter > cSeqBefore {
			if rtPWorkHandCommitM == mX.Load() || rtPWorkHandCommitM == uintptr(mMain) ||
				(cSeqAfter == cSeqBefore+1 && rtPWorkHandCommitY != uintptr(pW)) {
				rtPWaitEndWorkerHandoff(pW)
				close(armCh)
				panic("unexpected commit-audit record in Subcase 3b")
			}
		}
		rtPWaitEndWorkerHandoff(pW)
	}
	close(armCh)
	for exitX.Load() == 0 {
	}
	if xRefused.Load() == 0 {
		panic("uncontended X never contended against active rtPWorkHandCount during rtReleasePFairYield")
	}

	// 4. Worker park-abort during active handoff with 2s future timer & 0 runnable Gs:
	// Occupy Worker 2 at GOMAXPROCS(3) so Worker 1 is strictly the sole idle worker.
	runtime.GOMAXPROCS(3)
	for (rtAtomicLoad64(&rtWorkerPark) >> 32) < 2 {
	}
	savedActive4 := savedActive2
	var occReady, stopOcc, occDone, timerArmed atomic.Int32
	go func() {
		occReady.Store(1)
		for stopOcc.Load() == 0 {
		}
		occDone.Store(1)
	}()
	for occReady.Load() == 0 {
		if (rtAtomicLoad64(&rtWorkerPark) >> 32) > 0 {
			rtWakeP()
		}
	}
	go func() {
		timerArmed.Store(1)
		time.Sleep(2 * time.Second)
	}()
	for timerArmed.Load() == 0 {
		if (rtAtomicLoad64(&rtWorkerPark) >> 32) > 0 {
			rtWakeP()
		}
	}
	acquireHoldP := func(tag string) unsafe.Pointer {
		var pp unsafe.Pointer
		dl := osNanotime() + 2_000_000_000
		for pp == nil && osNanotime() < dl {
			pp = rtAcquireIdleP(nil)
		}
		if pp == nil {
			stopOcc.Store(1)
			rtAtomicStoreSeq32(&rtActiveWorkers, savedActive4)
			panic(tag)
		}
		return pp
	}
	// 4a. 20/20 strictly zero-token wakeup (tok==0, never calling rtWakePForHandoff).
	for round := 0; round < 20; round++ {
		for (rtAtomicLoad64(&rtWorkerPark)>>32) == 0 || (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) != 0 {
		}
		ppHold := acquireHoldP("expected ppHold in subcase 4a")
		if !rtPWaitBeginWorkerHandoff(mMain) {
			releaseRealP(ppHold)
			stopOcc.Store(1)
			rtAtomicStoreSeq32(&rtActiveWorkers, savedActive4)
			panic("begin handoff 4a failed")
		}
		releaseRealP(ppHold)
		rtAtomicXadd32(&rtWorkerWakeSeq, 1)
		osFutexWake(&rtWorkerWakeSeq, 1)
		t0 := osNanotime()
		rtMWorkHandAckWait(mMain, 5_000_000_000)
		elapsed := osNanotime() - t0
		rtPWaitEndWorkerHandoff(mMain)
		if elapsed > 500_000_000 {
			stopOcc.Store(1)
			rtAtomicStoreSeq32(&rtActiveWorkers, savedActive4)
			panic("subcase 4a: zero-token worker slept instead of acking active handoff")
		}
	}
	// 4b. Live rtWakePForHandoff zero-token observation (rtWorkerWakeSeq unchanged):
	// Publish handoff BEFORE waking Worker 1, wait on 1-load spin for Worker 1 to
	// exit osFutexWait into rtWorkerWaking, immediately release ppHold, and verify
	// rtWakePForHandoff issues 0 wake tokens (rtWorkerWakeSeq unchanged) while
	// Worker 1 aborts park and acks mMain in < 500ms!
	noTokenRounds := 0
	for round := 0; round < 1000 && (round < 20 || noTokenRounds < 1); round++ {
		for (rtAtomicLoad64(&rtWorkerPark) >> 32) == 0 {
		}
		ppHold := acquireHoldP("expected ppHold in subcase 4b")
		cSeq4 := rtAtomicLoad64(&rtPWorkHandCommitSeq)
		if !rtPWaitBeginWorkerHandoff(mMain) {
			releaseRealP(ppHold)
			stopOcc.Store(1)
			rtAtomicStoreSeq32(&rtActiveWorkers, savedActive4)
			panic("begin handoff 4 failed")
		}
		rtAtomicXadd32(&rtWorkerWakeSeq, 1)
		osFutexWake(&rtWorkerWakeSeq, 1)
		dlWake := osNanotime() + 200_000
		for (rtAtomicLoad64(&rtWorkerPark)>>32) > 0 && osNanotime() < dlWake {
		}
		seqBefore := rtAtomicLoadSeq32(&rtWorkerWakeSeq)
		releaseRealP(ppHold)
		if rtAtomicLoad64(&rtPWorkHandCommitSeq) == cSeq4 {
			if !rtWakePForHandoff(mMain) && rtAtomicLoad64(&rtPWorkHandCommitSeq) == cSeq4 {
				rtPWaitEndWorkerHandoff(mMain)
				stopOcc.Store(1)
				rtAtomicStoreSeq32(&rtActiveWorkers, savedActive4)
				panic("rtWakePForHandoff returned false despite live worker in subcase 4")
			}
		}
		if rtAtomicLoadSeq32(&rtWorkerWakeSeq) == seqBefore {
			noTokenRounds++
		}
		t0 := osNanotime()
		rtMWorkHandAckWait(mMain, 5_000_000_000)
		elapsed := osNanotime() - t0
		rtPWaitEndWorkerHandoff(mMain)
		if elapsed > 500_000_000 {
			stopOcc.Store(1)
			rtAtomicStoreSeq32(&rtActiveWorkers, savedActive4)
			panic("worker slept through active handoff instead of aborting park on rtPWorkHandWaiters != 0")
		}
	}
	stopOcc.Store(1)
	for occDone.Load() == 0 {
	}
	rtAtomicStoreSeq32(&rtActiveWorkers, savedActive4)
	if noTokenRounds < 1 {
		println("noTokenRounds=", noTokenRounds)
		panic("subcase 4b failed to exercise zero-token rtWakePForHandoff -> post-park abort")
	}

	runtime.UnlockOSThread()
	debug.SetGCPercent(oldGC)

	println("PWAIT_ADMISSION_BOUNDARIES_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "pwaitadmit_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinaryBounded(t, binPath, 25*time.Second)
			if !strings.Contains(got, "PWAIT_ADMISSION_BOUNDARIES_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})
}
