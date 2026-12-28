package e2e

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestE2E_CECO_PWaitAdmissionBoundaries deterministically replays compiled -O0
// and -O2 admission-boundary scenarios:
//  1. Ineligible main netpoll owner (rtNetpollOwner == 2 with rtNeedWorkerMs != 0)
//     at spawn cap: rtHasEligibleNetpollOwner returns false and
//     rtReleasePFairYield falls back immediately (0ms stall) to queued waiter B,
//     while eligible worker netpoll owner (rtNetpollOwner == 1) preserves handoff.
//  2. Two workers (W1 + W2) competing for ONE worker handoff while grantee A
//     owns the active FIFO grant: unified rtPWaitLock admission lets strictly
//     1 worker keep a P, rolls back the 2nd worker, and lets A claim its P 20/20.
//  3. Speculative X reserving the sole idle P across rtWakeP() inside
//     rtReleasePFairYield: !rtHasIdleP() preserves the worker handoff so X's
//     rtAcquireIdlePPostCheck rolls back (0/20 steals) and wakes the real parked worker.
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

//go:linkname rtAcquireIdlePPostCheck runtime.rtAcquireIdlePPostCheck
func rtAcquireIdlePPostCheck(pp unsafe.Pointer) unsafe.Pointer

//go:linkname rtAcquireIdlePForWorker runtime.rtAcquireIdlePForWorker
func rtAcquireIdlePForWorker(prefer unsafe.Pointer) unsafe.Pointer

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

//go:linkname rtPWaiters runtime.rtPWaiters
var rtPWaiters uint32

//go:linkname rtPReleaseTurn runtime.rtPReleaseTurn
var rtPReleaseTurn uint32

//go:linkname rtPWaitGrantM runtime.rtPWaitGrantM
var rtPWaitGrantM uintptr

//go:linkname rtWorkerPark runtime.rtWorkerPark
var rtWorkerPark uint64

//go:linkname rtNetpollOwner runtime.rtNetpollOwner
var rtNetpollOwner uint32

//go:linkname rtNetpollOwnerM runtime.rtNetpollOwnerM
var rtNetpollOwnerM unsafe.Pointer

//go:linkname rtNeedWorkerMs runtime.rtNeedWorkerMs
var rtNeedWorkerMs uint32

//go:linkname rtActiveWorkers runtime.rtActiveWorkers
var rtActiveWorkers uint32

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
	// Drain the 20 queued goroutines at GOMAXPROCS(1) on main so ZERO extra
	// background worker Ms are spawned before Subcase 2 (W1 + W2).
	runtime.GOMAXPROCS(1)
	rtAtomicStoreSeq32(&rtActiveWorkers, savedActive)
	rtAtomicStoreSeq32(&rtNeedWorkerMs, savedNeedW)
	for runDone.Load() < 20 {
		runtime.Gosched()
	}

	// 2. 20/20 two-worker (W1 + W2) 1-handoff contention with granted A:
	// Run BEFORE Subcase 3 while 0 extra idle workers exist so only W1 and W2
	// contend on the 2 idle Ps! Unified rtPWaitLock admission MUST let strictly
	// 1 worker keep a P, roll back the 2nd worker, and let grantee A claim P 20/20!
	runtime.GOMAXPROCS(5) // main(1) + W1(1) + W2(1) + 2 idle Ps = 5
	var r1, r2, req, done1, done2, rel, stopW, ex1, ex2 atomic.Int32
	var got1, got2 atomic.Uintptr
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		r1.Store(1)
		for r := int32(1); r <= 20; r++ {
			for req.Load() < r && stopW.Load() == 0 {
			}
			if stopW.Load() != 0 {
				break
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
		r2.Store(1)
		for r := int32(1); r <= 20; r++ {
			for req.Load() < r && stopW.Load() == 0 {
			}
			if stopW.Load() != 0 {
				break
			}
			got2.Store(uintptr(rtAcquireIdlePForWorker(nil)))
			done2.Store(r)
			for rel.Load() < r {
			}
		}
		ex2.Store(1)
	}()
	for r1.Load() == 0 || r2.Load() == 0 {
		runtime.Gosched()
	}

	for round := int32(1); round <= 20; round++ {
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
			panic("expected 2 spare Ps in 2-worker contention test")
		}
		if _, ok := rtPWaitPush(pA); !ok {
			releaseRealP(ppH1)
			releaseRealP(ppH2)
			panic("push A failed")
		}
		rtWakeOnePWaiter() // grants A
		if !rtPWaitBeginWorkerHandoff(mMain) {
			releaseRealP(ppH1)
			releaseRealP(ppH2)
			panic("begin handoff failed")
		}
		// Release both spare Ps without waking background workers, then unleash W1+W2!
		releaseRealP(ppH1)
		releaseRealP(ppH2)
		got1.Store(0)
		got2.Store(0)
		req.Store(round)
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
		if kept != 1 {
			println("kept=", kept, "hand=", rtAtomicLoadSeq32(&rtPWorkHandWaiters))
			releaseRealP(pp1)
			releaseRealP(pp2)
			rtPWaitEndWorkerHandoff(mMain)
			rtPWaitFinish(pA, false)
			rel.Store(round)
			panic("expected strictly 1 of 2 competing workers to keep a P when handCount==1 and A is granted")
		}
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
			releaseRealP(pp1)
			releaseRealP(pp2)
			rtPWaitEndWorkerHandoff(mMain)
			rtPWaitFinish(pA, false)
			rel.Store(round)
			panic("winning worker failed to pop sole handoff entry")
		}
		ppA := rtPWaitTryClaimP(pA, nil)
		if ppA == nil {
			releaseRealP(pp1)
			releaseRealP(pp2)
			rtPWaitEndWorkerHandoff(mMain)
			rtPWaitFinish(pA, false)
			rel.Store(round)
			panic("grantee A denied P after 2-worker single-handoff contention")
		}
		releaseRealP(ppA)
		releaseRealP(pp1)
		releaseRealP(pp2)
		rtPWaitEndWorkerHandoff(mMain)
		rel.Store(round)
	}
	stopW.Store(1)
	for ex1.Load() == 0 || ex2.Load() == 0 {
	}

	// 3. 20/20 speculative X suppressing rtWakePForHandoff inside rtReleasePFairYield:
	// X receives each round over armCh (resetting X's preemptRunSeq each round
	// so sysmon never preempts X into rtPWaiters), then races rtAcquireIdleP(nil)
	// against rtReleasePFairYield(pW, ppY). The queued goroutine holds its P until
	// xDone>=r so X can never acquire a post-handoff P after the worker finishes.
	runtime.GOMAXPROCS(3) // main(1) + X(1) + 1 spare P = 3
	armCh := make(chan int32, 1)
	var xReadyRound, xStartSpin, xSpinning, yReturned, xDone, exitX atomic.Int32
	var xStole, xRolledBack, run2 atomic.Int32
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		for r := range armCh {
			xReadyRound.Store(r)
			for xStartSpin.Load() < r {
			}
			xSpinning.Store(r)
			var pp unsafe.Pointer
			for pp == nil && yReturned.Load() < r {
				pp = rtAcquireIdleP(nil)
			}
			if pp != nil {
				for yReturned.Load() < r {
				}
				if kept := rtAcquireIdlePPostCheck(pp); kept != nil {
					xStole.Add(1)
					releaseRealP(kept)
				} else {
					xRolledBack.Add(1)
				}
			}
			xDone.Store(r)
		}
		exitX.Store(1)
	}()
	for round := int32(1); round <= 40 && (round <= 20 || xRolledBack.Load() < 3); round++ {
		// Wait for at least one real idle worker to park in rtWorkerPark.
		for (rtAtomicLoad64(&rtWorkerPark) >> 32) == 0 {
		}
		armCh <- round
		for xReadyRound.Load() < round {
		}
		var ppY unsafe.Pointer
		dlY := osNanotime() + 2_000_000_000
		for ppY == nil && osNanotime() < dlY {
			ppY = rtAcquireIdleP(nil)
		}
		if ppY == nil {
			close(armCh)
			panic("expected ppY in speculative wakeP test")
		}
		// 3/3 Ps occupied -> queue a real runnable G so hasWorkerWork == true!
		// It holds the worker's P until xDone>=round so X never grabs a post-handoff P.
		r := round
		go func() {
			run2.Add(1)
			for xDone.Load() < r {
			}
		}()
		xStartSpin.Store(round)
		for xSpinning.Load() < round {
		}
		hand := rtReleasePFairYield(pW, ppY)
		yReturned.Store(round)
		for xDone.Load() < round {
		}
		if !hand {
			rtPWaitEndWorkerHandoff(pW)
			close(armCh)
			panic("rtReleasePFairYield aborted handoff while speculative X suppressed rtWakeP()")
		}
		if xStole.Load() != 0 {
			rtPWaitEndWorkerHandoff(pW)
			close(armCh)
			panic("speculative X stole P after suppressing rtWakeP() inside rtReleasePFairYield")
		}
		for run2.Load() < round {
		}
		rtPWaitEndWorkerHandoff(pW)
	}
	close(armCh)
	for exitX.Load() == 0 {
	}
	if xRolledBack.Load() == 0 {
		panic("speculative X never intercepted and rolled back sole P across rtReleasePFairYield")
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
