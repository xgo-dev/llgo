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
//  3. Unbounded O(1) intrusive doubly-linked FIFO queue (>128 waiters, 200
//     concurrent mState entries): idempotent re-push, 0 overflow retries at
//     waiter 129..200, O(1) mid-queue unlink + tail re-enqueue, and strict
//     arrival-order real P claim across all 200 waiters with 0 barging.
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

//go:linkname rtPublishMaxProcs runtime.rtPublishMaxProcs
func rtPublishMaxProcs(n uint32)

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

			// 2b. 0-idle-P busy window: 1 -> 0 acquire immediately pauses clock to 0,
			// responsive A sees nil with clock==0, and 0 -> 1 release restarts clock.
			staleTS = osNanotime() - 5_000_000
			rtPWaitGrantSince = staleTS
			ppBusy := rtAcquireIdleP(nil)
			if ppBusy == nil {
				panic("expected to occupy sole idle P for busy-window test")
			}
			if rtPWaitGrantSince != 0 {
				releaseRealP(ppBusy)
				panic("expected 1->0 acquire to pause rtPWaitGrantSince=0")
			}
			if pp := rtPWaitTryClaimP(pA, nil); pp != nil {
				releaseRealP(pp)
				releaseRealP(ppBusy)
				panic("A claimed non-existent P during busy window")
			}
			if rtPWaitGrantSince != 0 {
				releaseRealP(ppBusy)
				panic("expected responsive A claim on 0 idle Ps to keep rtPWaitGrantSince=0")
			}
			releaseRealP(ppBusy) // 0->1 indivisible release starts fresh rtPWaitGrantSince!
			if rtPWaitGrantSince <= staleTS {
				panic("0->1 P release failed to indivisibly refresh stale rtPWaitGrantSince")
			}
			rtPWaitGrantSince = osNanotime() + 10_000_000_000
			if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
				releaseRealP(pp)
				panic("B barged ahead of A after 0->1 busy-window release")
			}

			// 2c. GOMAXPROCS grow after 0-idle-P busy window indivisibly
			// refreshes rtPWaitGrantSince > staleTS via rtPublishMaxProcs.
			ppBusy2 := rtAcquireIdleP(nil)
			if ppBusy2 == nil {
				panic("expected to occupy sole idle P for GOMAXPROCS grow test")
			}
			if rtPWaitGrantSince != 0 {
				releaseRealP(ppBusy2)
				panic("1->0 acquire failed to clear rtPWaitGrantSince = 0")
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

	// 3. Unbounded O(1) intrusive doubly-linked FIFO queue (>128 waiters, 200 entries):
	// explicitly verify ALL 5 lifecycle cases: (a) idempotent duplicate push,
	// (b) STW/finish O(1) removal (head/mid/tail) + tail re-enqueue, (c) external
	// M reclamation/zero/reuse, (d) 200-waiter strict FIFO arrival-order claim,
	// (e) stalled grantee takeover denied <500us and succeeding >=500us.
	bufs := make([][256]uint64, 200)
	ptrOf := func(i int) unsafe.Pointer { return unsafe.Pointer(&bufs[i][0]) }
	for i := 0; i < 128; i++ {
		if _, ok := rtPWaitPush(ptrOf(i)); !ok {
			panic("intrusive FIFO push failed within first 128 waiters")
		}
	}
	if rtAtomicLoadSeq32(&rtPWaitActive) != 128 {
		panic("expected rtPWaitActive==128 after pushing 128 waiters")
	}
	// (a) Idempotent duplicate push of head, mid, tail: count unchanged, no cycle.
	for _, dup := range []int{0, 64, 127} {
		if _, ok := rtPWaitPush(ptrOf(dup)); !ok {
			panic("case (a): idempotent duplicate push failed")
		}
	}
	if rtAtomicLoadSeq32(&rtPWaitActive) != 128 {
		panic("case (a): idempotent duplicate push corrupted rtPWaitActive")
	}
	// Push waiters 128..199 (W129..W200): MUST enqueue on 1st call (0 overflow).
	for i := 128; i < 200; i++ {
		if _, ok := rtPWaitPush(ptrOf(i)); !ok {
			panic("unbounded intrusive FIFO rejected waiter past old 128 cap")
		}
	}
	if rtAtomicLoadSeq32(&rtPWaitActive) != 200 {
		panic("expected rtPWaitActive==200 after pushing 200 waiters")
	}
	// (b) STW/finish O(1) removal of head(0), mid(150), tail(199) + tail re-enqueue.
	for _, rem := range []int{0, 150, 199} {
		rtPWaitFinish(ptrOf(rem), false)
	}
	if rtAtomicLoadSeq32(&rtPWaitActive) != 197 {
		panic("case (b): expected rtPWaitActive==197 after head/mid/tail unlink")
	}
	for _, rem := range []int{0, 150, 199} {
		if _, ok := rtPWaitPush(ptrOf(rem)); !ok {
			panic("case (b): tail re-enqueue after unlink failed")
		}
	}
	if rtAtomicLoadSeq32(&rtPWaitActive) != 200 {
		panic("case (b): expected rtPWaitActive==200 after tail re-enqueue")
	}
	// (c) External M reclamation & in-place reuse WITHOUT manual zeroing: unlink
	// waiter 175 via rtPWaitFinish, assert rtPWaitFinish itself zeroed all links
	// (zero non-zero words in bufs[175]), and re-enqueue directly in place!
	rtPWaitFinish(ptrOf(175), false)
	for _, w := range bufs[175] {
		if w != 0 {
			panic("case (c): rtPWaitFinish left non-zero intrusive link in reclaimed mState")
		}
	}
	if _, ok := rtPWaitPush(ptrOf(175)); !ok {
		panic("case (c): in-place re-enqueue of reclaimed external M failed")
	}
	if rtAtomicLoadSeq32(&rtPWaitActive) != 200 {
		panic("case (c): expected rtPWaitActive==200 after reused M push")
	}
	// (e) Stalled grantee takeover on 200-waiter queue: controlled future (+10s)
	// denies promotion; expired past (-2ms) promotes waiter 2; re-enqueue waiter 1.
	rtWakeOnePWaiter() // grants waiter 1; waiter 2 is new head
	rtPWaitGrantSince = osNanotime() + 10_000_000_000
	if pp := rtPWaitTryClaimP(ptrOf(2), nil); pp != nil {
		releaseRealP(pp)
		panic("case (e): head waiter 2 promoted BEFORE 500us continuous idle")
	}
	rtPWaitGrantSince = osNanotime() - 2_000_000
	ppProm := rtPWaitTryClaimP(ptrOf(2), nil)
	if ppProm == nil {
		panic("case (e): head waiter 2 failed promotion AFTER 500us continuous idle")
	}
	releaseRealP(ppProm)
	if _, ok := rtPWaitPush(ptrOf(1)); !ok {
		panic("case (e): re-enqueue of evicted waiter 1 failed")
	}
	// (d) Normal strict FIFO arrival-order claim across all remaining 199 waiters
	// (3..127 -> W129(128) -> 129..198 minus 150,175 -> 0, 150, 199, 175, 1).
	order := make([]int, 0, 199)
	for i := 3; i < 199; i++ {
		if i != 150 && i != 175 {
			order = append(order, i)
		}
	}
	order = append(order, 0, 150, 199, 175, 1)
	for k, id := range order {
		rtWakeOnePWaiter()
		rtPWaitGrantSince = osNanotime() + 10_000_000_000
		if k+1 < len(order) {
			if pp := rtPWaitTryClaimP(ptrOf(order[k+1]), nil); pp != nil {
				releaseRealP(pp)
				panic("case (d): later waiter barged ahead of FIFO head in 200-waiter drain")
			}
		}
		if k < len(order)-1 {
			if pp := rtPWaitTryClaimP(ptrOf(order[len(order)-1]), nil); pp != nil {
				releaseRealP(pp)
				panic("case (d): tail waiter barged ahead of FIFO head in 200-waiter drain")
			}
		}
		pp := rtPWaitTryClaimP(ptrOf(id), nil)
		if pp == nil {
			panic("case (d): FIFO head denied real P claim in 200-waiter drain")
		}
		releaseRealP(pp)
	}
	if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {
		panic("expected rtPWaitActive==0 after full 200-waiter intrusive FIFO drain")
	}

	// 4. Unified-lock 1 -> 0 -> 1 acquire/release ABA + 2ms busy-hold replay (20 rounds):
	// Under rtPWaitLock, 1 -> 0 acquire clears rtPWaitGrantSince = 0, and
	// 0 -> 1 release (including consecutive releases of the same P) always
	// starts a fresh rtPWaitGrantSince > origTS so B NEVER revokes responsive A!
	runtime.GOMAXPROCS(3)
	for round := 0; round < 20; round++ {
		ppHoldR := rtAcquireIdleP(nil)
		if ppHoldR == nil {
			panic("expected R to hold a P in ABA replay")
		}
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A4 failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			panic("push B4 failed")
		}
		rtWakeOnePWaiter()
		origTS := rtPWaitGrantSince
		if origTS == 0 {
			releaseRealP(ppHoldR)
			panic("expected non-zero grant clock when 3rd P is idle")
		}
		ppOpp := rtAcquireIdleP(nil) // 1 -> 0 idle Ps: MUST clear rtPWaitGrantSince = 0!
		if ppOpp == nil {
			releaseRealP(ppHoldR)
			panic("expected opportunistic worker to take 3rd P")
		}
		if rtPWaitGrantSince != 0 {
			releaseRealP(ppHoldR)
			releaseRealP(ppOpp)
			panic("1->0 acquire failed to clear rtPWaitGrantSince = 0 in subcase 4")
		}
		if round == 0 {
			until := osNanotime() + 2_000_000
			for osNanotime() < until {
			}
		}
		// Release ppHoldR (0 -> 1), immediately re-acquire ppHoldR (1 -> 0), then
		// release ppHoldR again (0 -> 1 ABA on same P): clock MUST be fresh!
		tBefore1 := osNanotime()
		releaseRealP(ppHoldR)
		if rtPWaitGrantSince < tBefore1 || rtPWaitGrantSince <= origTS {
			releaseRealP(ppOpp)
			panic("0->1 release failed to restart rtPWaitGrantSince")
		}
		ppABA := rtAcquireIdleP(ppHoldR)
		if ppABA != ppHoldR || rtPWaitGrantSince != 0 {
			releaseRealP(ppABA)
			releaseRealP(ppOpp)
			panic("1->0 ABA re-acquire failed to clear rtPWaitGrantSince = 0")
		}
		tBefore2 := osNanotime()
		releaseRealP(ppABA)
		if rtPWaitGrantSince < tBefore2 || rtPWaitGrantSince <= origTS {
			releaseRealP(ppOpp)
			panic("second 0->1 ABA release failed to restart rtPWaitGrantSince")
		}
		// Anchor unexpired future clock after verifying actual restart so >500us
		// host preemption between release and B's poll cannot flake.
		rtPWaitGrantSince = osNanotime() + 10_000_000_000
		if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
			releaseRealP(pp)
			releaseRealP(ppOpp)
			panic("B revoked responsive A on 1->0->1 ABA release")
		}
		ppA := rtPWaitTryClaimP(pA, nil)
		if ppA == nil {
			releaseRealP(ppOpp)
			panic("responsive A denied released P in subcase 4")
		}
		releaseRealP(ppA)
		releaseRealP(ppOpp)
		rtPWaitFinish(pB, false)
	}

	// 5. GOMAXPROCS 2->3 grow after 0-idle-P busy window (20 rounds) +
	// 5b. Explicit 2 -> 1 -> 2 shrink-busy-grow regression (20 rounds):
	// Shrinking 2 -> 1 removes the last idle P (nowZeroIdle -> rtPWaitGrantSince = 0),
	// 2ms elapses at GOMAXPROCS(1), then growing 1 -> 2 starts a fresh clock > origTS
	// so B CANNOT revoke responsive A!
	runtime.GOMAXPROCS(2)
	for round := 0; round < 20; round++ {
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A5 failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			panic("push B5 failed")
		}
		rtWakeOnePWaiter()
		origTS := rtPWaitGrantSince
		ppOpp := rtAcquireIdleP(nil) // 1 -> 0 clears rtPWaitGrantSince = 0
		if ppOpp == nil || rtPWaitGrantSince != 0 {
			releaseRealP(ppOpp)
			panic("expected 1->0 acquire to clear rtPWaitGrantSince before grow")
		}
		if round == 0 {
			until := osNanotime() + 2_000_000
			for osNanotime() < until {
			}
		}
		tBeforeGrow := osNanotime()
		runtime.GOMAXPROCS(3)
		if rtPWaitGrantSince < tBeforeGrow || rtPWaitGrantSince <= origTS {
			releaseRealP(ppOpp)
			runtime.GOMAXPROCS(2)
			panic("GOMAXPROCS 0->1 grow failed to start fresh grant clock")
		}
		rtPWaitGrantSince = osNanotime() + 10_000_000_000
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

	// 5b. Explicit 2 -> 1 -> 2 shrink-busy-grow regression (20 rounds):
	runtime.GOMAXPROCS(2)
	for round := 0; round < 20; round++ {
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A5b failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			panic("push B5b failed")
		}
		rtWakeOnePWaiter()
		origTS := rtPWaitGrantSince
		if origTS == 0 {
			panic("expected non-zero rtPWaitGrantSince at GOMAXPROCS(2) before shrink")
		}
		runtime.GOMAXPROCS(1) // 2 -> 1 removes last idle P -> MUST clear rtPWaitGrantSince = 0!
		if rtPWaitGrantSince != 0 {
			runtime.GOMAXPROCS(2)
			panic("2->1 GOMAXPROCS shrink failed to clear rtPWaitGrantSince = 0")
		}
		if round == 0 {
			until := osNanotime() + 2_000_000
			for osNanotime() < until {
			}
		}
		tBeforeRestore := osNanotime()
		runtime.GOMAXPROCS(2) // 1 -> 2 restores idle P -> MUST start fresh clock >= tBeforeRestore!
		if rtPWaitGrantSince < tBeforeRestore || rtPWaitGrantSince <= origTS {
			panic("1->2 GOMAXPROCS grow after 2->1 shrink failed to restart rtPWaitGrantSince")
		}
		rtPWaitGrantSince = osNanotime() + 10_000_000_000
		if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
			releaseRealP(pp)
			panic("B revoked responsive A after 2->1->2 shrink-busy-grow")
		}
		ppA := rtPWaitTryClaimP(pA, nil)
		if ppA == nil {
			panic("responsive A denied restored P after 2->1->2 shrink-busy-grow")
		}
		releaseRealP(ppA)
		rtPWaitFinish(pB, false)
	}

	// 6. Stalled A + Fixed idle P (real >= 650us wall-clock wait):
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
	// 250us and 1ms cadences): save origTS at grant creation and HARD-ASSERT
	// rtPWaitGrantSince == origTS unchanged across EVERY 1->2 release and
	// 2->1 acquire, then confirm B promotes on its VERY FIRST poll!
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
			releaseRealP(ppIdle)
			if _, ok := rtPWaitPush(pA); !ok {
				releaseRealP(ppHold)
				panic("push A7 failed")
			}
			if _, ok := rtPWaitPush(pB); !ok {
				releaseRealP(ppHold)
				panic("push B7 failed")
			}
			rtWakeOnePWaiter()
			origTS := rtPWaitGrantSince
			if origTS == 0 {
				releaseRealP(ppHold)
				panic("expected non-zero origTS in rotating-idle test")
			}
			for step := 0; step < rotations; step++ {
				until := osNanotime() + cadenceNs
				for osNanotime() < until {
				}
				releaseRealP(ppHold) // 1 -> 2 idle: MUST preserve origTS unchanged!
				if rtPWaitGrantSince != origTS {
					releaseRealP(ppHold)
					panic("1->2 P release unexpectedly reset rtPWaitGrantSince")
				}
				got := rtAcquireIdleP(ppIdle) // 2 -> 1 idle: MUST preserve origTS unchanged!
				if got != ppIdle {
					releaseRealP(got)
					panic("expected rtAcquireIdleP(ppIdle) in 1->2->1 rotation")
				}
				if rtPWaitGrantSince != origTS {
					releaseRealP(got)
					panic("2->1 P acquire unexpectedly modified rtPWaitGrantSince")
				}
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

	// 8. 10/10 explicit 1 -> 2 -> 1 grow-then-acquire-old-P regression:
	// At GOMAXPROCS(2) with old P idle, grant A (save origTS), grow 2 -> 3
	// (1 -> 2 idle: origTS MUST stay unchanged!), worker acquires old P
	// (2 -> 1 idle: origTS MUST stay unchanged!), wait 650us -> B MUST promote
	// on its VERY FIRST poll!
	runtime.GOMAXPROCS(2)
	for round := 0; round < 10; round++ {
		ppOld := rtAcquireIdleP(nil)
		if ppOld == nil {
			panic("expected old P in subcase 8")
		}
		releaseRealP(ppOld)
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A8 failed")
		}
		if _, ok := rtPWaitPush(pB); !ok {
			panic("push B8 failed")
		}
		rtWakeOnePWaiter()
		origTS := rtPWaitGrantSince
		if origTS == 0 {
			panic("expected non-zero origTS in subcase 8")
		}
		rtPublishMaxProcs(3) // 1 -> 2 idle: MUST preserve origTS unchanged!
		if rtPWaitGrantSince != origTS {
			runtime.GOMAXPROCS(2)
			panic("1->2 grow unexpectedly modified rtPWaitGrantSince")
		}
		gotOld := rtAcquireIdleP(ppOld) // 2 -> 1 idle: MUST preserve origTS unchanged!
		if gotOld != ppOld {
			releaseRealP(gotOld)
			runtime.GOMAXPROCS(2)
			panic("expected to acquire old P in subcase 8")
		}
		if rtPWaitGrantSince != origTS {
			releaseRealP(gotOld)
			runtime.GOMAXPROCS(2)
			panic("2->1 acquire of old P after grow unexpectedly modified rtPWaitGrantSince")
		}
		until := osNanotime() + 650_000
		for osNanotime() < until {
		}
		ppB := rtPWaitTryClaimP(pB, nil)
		if ppB == nil {
			releaseRealP(gotOld)
			rtPWaitFinish(pA, false)
			rtPWaitFinish(pB, false)
			runtime.GOMAXPROCS(2)
			panic("B failed on first poll after 1->2->1 grow-then-acquire-old-P")
		}
		releaseRealP(ppB)
		releaseRealP(gotOld)
		rtPWaitFinish(pA, false)
		runtime.GOMAXPROCS(2)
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
