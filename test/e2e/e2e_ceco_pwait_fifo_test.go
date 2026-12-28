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
//  1. Indivisible rtPWaitActive (1 -> grantedBit|0), negative worker reserve
//     checks (rtHasIdlePForWorker() == false AND rtAcquireIdlePForWorker(nil) == nil),
//     and strict A/B/C FIFO order under controlled timestamps.
//  2. Deterministic refresh assertions (rtPWaitGrantSince > staleTS) after
//     rtPWaitEndWorkerHandoff, 0 -> 1 P release, and GOMAXPROCS grow after a
//     0-idle-P busy window, plus 20/20 controlled-timestamp (>= 500us)
//     stalled-grant promotion and 0/20 stale-grant TOCTOU steals.
//  3. Full-ring membership check before capacity rejection + overflow waiter
//     staying registered until rtPWaitFinish opens a ring slot (advancing
//     rtPIdleSeq vs a fresh snapshot) and then entering the freed ring slot.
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
	"unsafe"
)

//go:linkname rtPWaitPush runtime.rtPWaitPush
func rtPWaitPush(mp unsafe.Pointer) (uint32, bool)

//go:linkname rtPWaitLeaveOverflow runtime.rtPWaitLeaveOverflow
func rtPWaitLeaveOverflow()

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

//go:linkname rtPWaitActive runtime.rtPWaitActive
var rtPWaitActive uint32

//go:linkname rtPWaitGrantSince runtime.rtPWaitGrantSince
var rtPWaitGrantSince int64

//go:linkname rtPWaitGrantIdleMask runtime.rtPWaitGrantIdleMask
var rtPWaitGrantIdleMask uint64

//go:linkname rtRunningPMask runtime.rtRunningPMask
var rtRunningPMask uint64

//go:linkname rtAtomicAnd64 runtime.rtAtomicAnd64
func rtAtomicAnd64(addr *uint64, mask uint64)

//go:linkname rtAtomicAnd64Old runtime.rtAtomicAnd64Old
func rtAtomicAnd64Old(addr *uint64, mask uint64) uint64

//go:linkname rtPWaitOnFastRelease runtime.rtPWaitOnFastRelease
func rtPWaitOnFastRelease(bit, oldRunning uint64, np int32)

//go:linkname rtPublishMaxProcsGrow runtime.rtPublishMaxProcsGrow
func rtPublishMaxProcsGrow(n uint32)

//go:linkname rtPIdleSeq runtime.rtPIdleSeq
var rtPIdleSeq uint32

//go:linkname rtAtomicLoadSeq32 runtime.rtAtomicLoadSeq32
func rtAtomicLoadSeq32(addr *uint32) uint32

//go:linkname osNanotime runtime.osNanotime
func osNanotime() int64

//go:linkname rtCurrentM runtime.rtCurrentM
func rtCurrentM() unsafe.Pointer

//go:linkname rtAcquireIdleP runtime.rtAcquireIdleP
func rtAcquireIdleP(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtAcquireIdlePForWorker runtime.rtAcquireIdlePForWorker
func rtAcquireIdlePForWorker(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtHasIdlePForWorker runtime.rtHasIdlePForWorker
func rtHasIdlePForWorker() bool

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

	// 1. Indivisible rtPWaitActive (1 -> grantedBit|0), direct negative worker
	// acquisition check, and strict A/B/C FIFO order (20 rounds).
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
		if ppW := rtAcquireIdlePForWorker(nil); ppW != nil {
			releaseRealP(ppW)
			panic("expected rtAcquireIdlePForWorker(nil)==nil while sole idle P is reserved for grantee A")
		}
		// Control timestamp explicitly so < 500us boundary is immune to host jitter.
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

	// 2. Deterministic refresh checks (rtPWaitEndWorkerHandoff, 0->1 release,
	// GOMAXPROCS grow after 0-idle-P busy window) + 20/20 controlled >=500us
	// stalled-grant promotion & 0/20 stale-grant TOCTOU steals.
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
			// 2a. Atomic rtPWaitEndWorkerHandoff refreshes stale grant timestamp
			// BEFORE reopening FIFO admission. Assert refreshed timestamp directly.
			mCur := rtCurrentM()
			if !rtPWaitBeginWorkerHandoff(mCur) {
				panic("begin worker handoff failed")
			}
			staleTS := osNanotime() - 5_000_000
			rtPWaitGrantSince = staleTS
			rtPWaitEndWorkerHandoff(mCur)
			if rtPWaitGrantSince <= staleTS {
				panic("rtPWaitEndWorkerHandoff failed to refresh stale rtPWaitGrantSince")
			}
			rtPWaitGrantSince = osNanotime() + 10_000_000_000
			if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
				releaseRealP(pp)
				panic("B revoked grant A under controlled <500us after rtPWaitEndWorkerHandoff")
			}

			// 2b. 0-idle-P busy window: responsive A pauses clock to 0, and
			// 0 -> 1 release indivisibly refreshes rtPWaitGrantSince > staleTS.
			ppBusy := rtAcquireIdleP(nil)
			if ppBusy == nil {
				panic("expected to occupy sole idle P for busy-window test")
			}
			staleTS = osNanotime() - 5_000_000
			rtPWaitGrantSince = staleTS
			if pp := rtPWaitTryClaimP(pA, nil); pp != nil {
				releaseRealP(pp)
				releaseRealP(ppBusy)
				panic("A claimed non-existent P during busy window")
			}
			if rtPWaitGrantSince != 0 {
				releaseRealP(ppBusy)
				panic("expected responsive A claim on 0 idle Ps to pause rtPWaitGrantSince=0")
			}
			staleTS = osNanotime() - 5_000_000
			rtPWaitGrantSince = staleTS
			releaseRealP(ppBusy) // 0->1 indivisible release refreshes rtPWaitGrantSince!
			if rtPWaitGrantSince <= staleTS {
				panic("0->1 P release failed to indivisibly refresh stale rtPWaitGrantSince")
			}
			rtPWaitGrantSince = osNanotime() + 10_000_000_000
			if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
				releaseRealP(pp)
				panic("B barged ahead of A after 0->1 busy-window release")
			}

			// 2c. GOMAXPROCS grow after 0-idle-P busy window indivisibly
			// refreshes rtPWaitGrantSince > staleTS via rtPublishMaxProcsGrow.
			ppBusy2 := rtAcquireIdleP(nil)
			if ppBusy2 == nil {
				panic("expected to occupy sole idle P for GOMAXPROCS grow test")
			}
			staleTS = osNanotime() - 5_000_000
			rtPWaitGrantSince = staleTS
			runtime.GOMAXPROCS(3)
			if rtPWaitGrantSince <= staleTS {
				releaseRealP(ppBusy2)
				runtime.GOMAXPROCS(2)
				panic("GOMAXPROCS grow failed to indivisibly refresh stale rtPWaitGrantSince")
			}
			rtPWaitGrantSince = osNanotime() + 10_000_000_000
			if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
				releaseRealP(pp)
				releaseRealP(ppBusy2)
				runtime.GOMAXPROCS(2)
				panic("B barged ahead of A after GOMAXPROCS grow refresh")
			}
			releaseRealP(ppBusy2)
			runtime.GOMAXPROCS(2)
			// Shrinking back to 2 retired the grown P that was in rtPWaitGrantIdleMask;
			// B's claim resets rtPWaitGrantIdleMask to the surviving idle P and returns nil.
			if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
				releaseRealP(pp)
				panic("B promoted immediately after GOMAXPROCS shrink retired idle P")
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

	// 3. Full-ring membership check BEFORE capacity rejection + fresh
	// rtPIdleSeq snapshot across rtPWaitFinish overflow wake + re-entry.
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
	if _, inRing := rtPWaitPush(pOver); inRing {
		panic("expected overflow push to report !inRing on full ring")
	}
	if pp := rtPWaitTryClaimP(pOver, nil); pp != nil {
		releaseRealP(pp)
		panic("overflow waiter barged real P while ring non-empty")
	}
	seqBefore := rtAtomicLoadSeq32(&rtPIdleSeq)
	rtPWaitFinish(unsafe.Pointer(&ringBufs[0][0]), false)
	if rtAtomicLoadSeq32(&rtPIdleSeq) == seqBefore {
		panic("rtPWaitFinish opening ring slot failed to advance rtPIdleSeq for registered overflow waiter")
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

	// 4. Release fast-path vs grant creation + 2ms busy-hold replay (20 rounds):
	// Fast releaser R holds a P while another P is idle at grant creation for A
	// (grantIdleMask={otherP}). Worker steals otherP (0 idle Ps) for 2ms, then
	// fast releaser R clears its bit in rtRunningPMask BEFORE rtPWaitRefreshGrant.
	// Head B MUST see curIdle & rtPWaitGrantIdleMask == 0 and NEVER revoke A!
	runtime.GOMAXPROCS(3)
	for round := 0; round < 20; round++ {
		ppHoldR := rtAcquireIdleP(nil) // R holds 1 P (read rtPWaitActive==0 before grant)
		if ppHoldR == nil {
			panic("expected R to hold a P in fast-release replay")
		}
		pidR := *(*int32)(ppHoldR) // pState.id is first field (int32)
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A4 failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			panic("push B4 failed")
		}
		rtWakeOnePWaiter() // grants A with grantIdleMask={3rd P} (NOT pidR!)
		if (rtPWaitGrantIdleMask & (uint64(1) << uint32(pidR))) != 0 {
			releaseRealP(ppHoldR)
			panic("grantIdleMask unexpectedly included busy R's P")
		}
		ppOpp := rtAcquireIdleP(nil) // opportunistic worker takes 3rd P -> 0 idle Ps
		if ppOpp == nil {
			releaseRealP(ppHoldR)
			panic("expected opportunistic worker to take 3rd P")
		}
		if round == 0 {
			// Real 2ms busy-hold on round 0 matching Codex replay.
			until := osNanotime() + 2_000_000
			for osNanotime() < until {
			}
		} else {
			rtPWaitGrantSince = osNanotime() - 2_000_000
		}
		// Simulate fast-path R clearing its running bit BEFORE rtPWaitRefreshGrant runs!
		rtAtomicAnd64(&rtRunningPMask, ^(uint64(1) << uint32(pidR)))
		if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
			releaseRealP(pp)
			releaseRealP(ppOpp)
			panic("B revoked responsive A on fast-path release before rtPWaitRefreshGrant")
		}
		ppA := rtPWaitTryClaimP(pA, nil)
		if ppA == nil {
			releaseRealP(ppOpp)
			panic("responsive A denied fast-released P")
		}
		releaseRealP(ppA)
		releaseRealP(ppOpp)
		rtPWaitFinish(pB, false)
	}

	// 5. GOMAXPROCS 2->3 grow while worker steals last idle P + 2ms busy-hold
	// replay (20 rounds): unconditional rtPWaitLock in rtPublishMaxProcsGrow
	// narrows rtPWaitGrantIdleMask &= 0 and refreshes to the newly grown P!
	runtime.GOMAXPROCS(2)
	for round := 0; round < 20; round++ {
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A5 failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			panic("push B5 failed")
		}
		rtWakeOnePWaiter() // grants A while 2nd P is idle
		ppOpp := rtAcquireIdleP(nil)
		if ppOpp == nil {
			panic("expected worker to steal last idle P before grow")
		}
		staleTS := osNanotime() - 2_000_000
		if round == 0 {
			until := osNanotime() + 2_000_000
			for osNanotime() < until {
			}
			staleTS = rtPWaitGrantSince
		} else {
			rtPWaitGrantSince = staleTS
		}
		runtime.GOMAXPROCS(3)
		if rtPWaitGrantSince <= staleTS {
			releaseRealP(ppOpp)
			runtime.GOMAXPROCS(2)
			panic("GOMAXPROCS grow failed to refresh grant clock after worker took last idle P")
		}
		if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
			releaseRealP(pp)
			releaseRealP(ppOpp)
			runtime.GOMAXPROCS(2)
			panic("B revoked responsive A immediately after GOMAXPROCS grow")
		}
		ppA := rtPWaitTryClaimP(pA, nil)
		if ppA == nil {
			releaseRealP(ppOpp)
			runtime.GOMAXPROCS(2)
			panic("responsive A denied newly grown P")
		}
		releaseRealP(ppA)
		releaseRealP(ppOpp)
		rtPWaitFinish(pB, false)
		runtime.GOMAXPROCS(2)
	}

	// 5b. 20/20 split-step rtPublishMaxProcsGrow busy-gap replay:
	// Speculative acquirer steals last idle procB BEFORE rtPublishMaxProcsGrow(3)
	// stores rtMaxProcsVal=3; post-store postIdle & grantIdleMask == 0 resets the
	// clock to {procC} so B cannot revoke responsive A!
	runtime.GOMAXPROCS(2)
	for round := 0; round < 20; round++ {
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A5b failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			panic("push B5b failed")
		}
		rtWakeOnePWaiter()
		ppOpp := rtAcquireIdleP(nil)
		if ppOpp == nil {
			panic("expected speculative acquirer to steal procB in 5b")
		}
		staleTS := osNanotime() - 2_000_000
		rtPWaitGrantSince = staleTS
		rtPublishMaxProcsGrow(3)
		if rtPWaitGrantSince <= staleTS {
			releaseRealP(ppOpp)
			runtime.GOMAXPROCS(2)
			panic("rtPublishMaxProcsGrow failed to refresh grant clock via post-store postIdle")
		}
		if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
			releaseRealP(pp)
			releaseRealP(ppOpp)
			runtime.GOMAXPROCS(2)
			panic("B revoked responsive A on grow busy-gap replay")
		}
		ppA := rtPWaitTryClaimP(pA, nil)
		if ppA == nil {
			releaseRealP(ppOpp)
			runtime.GOMAXPROCS(2)
			panic("responsive A denied newly exposed procC in 5b")
		}
		releaseRealP(ppA)
		releaseRealP(ppOpp)
		rtPWaitFinish(pB, false)
		runtime.GOMAXPROCS(2)
	}

	// 6. Stalled A + Fixed idle P (real >= 600us wall-clock wait):
	// B MUST promote and claim the idle P on its VERY FIRST attempt!
	runtime.GOMAXPROCS(2)
	for round := 0; round < 5; round++ {
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A6 failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			panic("push B6 failed")
		}
		rtWakeOnePWaiter()
		until := osNanotime() + 650_000
		for osNanotime() < until {
		}
		ppB := rtPWaitTryClaimP(pB, nil)
		if ppB == nil {
			rtPWaitFinish(pA, false)
			rtPWaitFinish(pB, false)
			panic("B failed to take over stalled A on fixed idle P on first attempt after 650us")
		}
		releaseRealP(ppB)
		rtPWaitFinish(pA, false)
	}

	// 7. Stalled A + Rotating idle P (1 -> 2 -> 1 identity rotation at BOTH
	// 250us cadence and 1ms cadence): at least 1 P is ALWAYS idle across every
	// rotation (never dropping to 0 idle Ps!), rotating directly between ppHold
	// and ppIdle via rtAcquireIdleP(ppIdle). Unioning the newly released P into
	// rtPWaitGrantIdleMask on 1 -> 2 releases MUST preserve the 500us clock so B
	// succeeds on its VERY FIRST attempt once >= 500us has elapsed!
	runtime.GOMAXPROCS(3)
	for _, cadenceNs := range []int64{250_000, 1_000_000} {
		rotations := 4
		if cadenceNs >= 1_000_000 {
			rotations = 2
		}
		for round := 0; round < 5; round++ {
			ppHold := rtAcquireIdleP(nil)
			ppIdle := rtAcquireIdleP(nil)
			if ppHold == nil || ppIdle == nil {
				releaseRealP(ppHold)
				releaseRealP(ppIdle)
				panic("expected 2 non-main Ps in rotating-idle test")
			}
			// Release ppIdle BEFORE creating grant so exactly 1 P (ppIdle) is idle!
			releaseRealP(ppIdle)
			if _, ok := rtPWaitPush(pA); !ok {
				releaseRealP(ppHold)
				panic("push A7 failed")
			}
			if _, ok := rtPWaitPush(pB); !ok {
				releaseRealP(ppHold)
				panic("push B7 failed")
			}
			rtWakeOnePWaiter() // grants A while ppIdle is the sole idle P (1 idle P)
			for step := 0; step < rotations; step++ {
				until := osNanotime() + cadenceNs
				for osNanotime() < until {
				}
				// Release ppHold (1 -> 2 idle!) so continuity unions ppHold into grantIdleMask.
				releaseRealP(ppHold)
				// Acquire ppIdle directly (2 -> 1 idle, NEVER drops to 0 idle Ps!).
				got := rtAcquireIdleP(ppIdle)
				if got != ppIdle {
					releaseRealP(got)
					panic("expected rtAcquireIdleP(ppIdle) to directly claim ppIdle in 1->2->1 rotation")
				}
				// Now ppIdle is held and ppHold is the sole idle P -> identity rotated!
				ppHold, ppIdle = ppIdle, ppHold
			}
			ppB := rtPWaitTryClaimP(pB, nil)
			if ppB == nil {
				releaseRealP(ppHold)
				rtPWaitFinish(pA, false)
				rtPWaitFinish(pB, false)
				panic("B starved across 1->2->1 rotating idle P identities while A stalled")
			}
			releaseRealP(ppB)
			releaseRealP(ppHold)
			rtPWaitFinish(pA, false)
		}
	}

	// 8. 10/10 fast-path 1 -> 2 -> 1 release spanning grant creation:
	// R read rtPWaitActive==0 while holding ppR; A is then granted while ppIdle
	// is idle (grantIdleMask={ppIdle}). R clears ppR via rtAtomicAnd64Old while
	// ppIdle is still idle (1 -> 2 overlap!) and calls rtPWaitOnFastRelease, then
	// worker takes ppIdle (leaving only ppR idle). After 1ms B MUST promote on
	// its VERY FIRST poll!
	runtime.GOMAXPROCS(3)
	for round := 0; round < 10; round++ {
		ppR := rtAcquireIdleP(nil)
		ppIdle := rtAcquireIdleP(nil)
		if ppR == nil || ppIdle == nil {
			releaseRealP(ppR)
			releaseRealP(ppIdle)
			panic("expected 2 spare Ps in subcase 8")
		}
		releaseRealP(ppIdle)
		if _, ok := rtPWaitPush(pA); !ok {
			releaseRealP(ppR)
			panic("push A8 failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			releaseRealP(ppR)
			panic("push B8 failed")
		}
		rtWakeOnePWaiter() // grants A with grantIdleMask={ppIdle}
		bitR := uint64(1) << uint32(*(*int32)(ppR))
		oldRunning := rtAtomicAnd64Old(&rtRunningPMask, ^bitR)
		rtPWaitOnFastRelease(bitR, oldRunning, 3)
		gotIdle := rtAcquireIdleP(ppIdle)
		if gotIdle != ppIdle {
			releaseRealP(gotIdle)
			rtPWaitFinish(pA, false)
			rtPWaitFinish(pB, false)
			panic("expected worker to acquire ppIdle in subcase 8")
		}
		until := osNanotime() + 1_000_000
		for osNanotime() < until {
		}
		ppB := rtPWaitTryClaimP(pB, nil)
		if ppB == nil {
			releaseRealP(gotIdle)
			rtPWaitFinish(pA, false)
			rtPWaitFinish(pB, false)
			panic("B failed on first poll at 1ms after fast-path 1->2->1 release spanning grant creation")
		}
		releaseRealP(ppB)
		releaseRealP(gotIdle)
		rtPWaitFinish(pA, false)
	}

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
