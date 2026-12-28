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
//  1. Indivisible rtPWaitActive (1 -> grantedBit|0) and strict A/B/C FIFO order.
//  2. Elapsed-time (>= 500us) stalled-grant promotion, rtPWaitRefreshGrant, and
//     0/20 stale-grant TOCTOU steals under atomic rtPWaitTryClaimP.
//  3. Full-ring membership check before capacity rejection + in-lock overflow
//     registration/leave + post-drain real-P claim.
//  4. 20/20 fast-path stale pre-check TOCTOU RCsc commit-and-rollback replay +
//     worker grant-respect replay (0/20 steals).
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
	"time"
	"unsafe"
)

//go:linkname rtPWaitPush runtime.rtPWaitPush
func rtPWaitPush(mp unsafe.Pointer) (uint32, bool)

//go:linkname rtPWaitLeaveOverflow runtime.rtPWaitLeaveOverflow
func rtPWaitLeaveOverflow()

//go:linkname rtPWaitRefreshGrant runtime.rtPWaitRefreshGrant
func rtPWaitRefreshGrant()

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

//go:linkname rtAtomicLoadSeq32 runtime.rtAtomicLoadSeq32
func rtAtomicLoadSeq32(addr *uint32) uint32

//go:linkname rtAcquireIdleP runtime.rtAcquireIdleP
func rtAcquireIdleP(prefer unsafe.Pointer) unsafe.Pointer

//go:linkname rtAcquireIdlePPostCheck runtime.rtAcquireIdlePPostCheck
func rtAcquireIdlePPostCheck(pp unsafe.Pointer) unsafe.Pointer

//go:linkname rtAcquireIdlePForWorker runtime.rtAcquireIdlePForWorker
func rtAcquireIdlePForWorker(prefer unsafe.Pointer) unsafe.Pointer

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

	// 1. Indivisible rtPWaitActive transition (1 -> grantedBit|0) when popping
	// the sole waiter, plus strict A, B, C FIFO real-P reservation (20 rounds).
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

		// Immediate retries (< 500us) from B or C MUST NOT revoke healthy grant A.
		for i := 0; i < 10; i++ {
			if pp := rtPWaitTryClaimP(pC, nil); pp != nil {
				releaseRealP(pp)
				panic("C barged ahead of granted A / head B on real P claim")
			}
			if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
				releaseRealP(pp)
				panic("B prematurely revoked healthy grant A under 500us")
			}
		}
		ppA := rtPWaitTryClaimP(pA, nil)
		if ppA == nil {
			panic("granted A denied real P claim")
		}
		releaseRealP(ppA)

		rtWakeOnePWaiter()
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

	// 2. 20/20 elapsed-time (>= 500us) stalled-grant TOCTOU replay + refresh check:
	// healthy grant A cannot be revoked immediately OR right after rtPWaitRefreshGrant;
	// after >= 500us real elapsed time, B atomically promotes itself and reserves
	// the real idle P under rtPWaitLock, and stale A observes nil (0/20 steals).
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
			time.Sleep(400 * time.Microsecond)
			rtPWaitRefreshGrant()
			if pp := rtPWaitTryClaimP(pB, nil); pp != nil {
				releaseRealP(pp)
				panic("B revoked grant A immediately after rtPWaitRefreshGrant")
			}
		}
		time.Sleep(1 * time.Millisecond)
		ppB := rtPWaitTryClaimP(pB, nil)
		if ppB == nil {
			panic("B failed atomic stalled-grant promotion after >= 500us")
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

	// 3. Full-ring membership check BEFORE capacity rejection + in-lock overflow
	// registration/leave + real-P claim after drain.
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
	if _, ok := rtPWaitPush(pOver); ok {
		panic("expected overflow push to report !inRing on full ring")
	}
	if pp := rtPWaitTryClaimP(pOver, nil); pp != nil {
		releaseRealP(pp)
		panic("overflow waiter barged real P while ring non-empty")
	}
	rtPWaitLeaveOverflow()
	for i := 0; i < pushed; i++ {
		rtPWaitFinish(unsafe.Pointer(&ringBufs[i][0]), false)
	}
	if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {
		panic("expected rtPWaitActive==0 after full drain and overflow leave")
	}
	ppOver := rtPWaitTryClaimP(pOver, nil)
	if ppOver == nil {
		panic("overflow waiter denied real P after ring drained")
	}
	releaseRealP(ppOver)

	// 4. 20/20 fast-path stale pre-check TOCTOU commit-and-rollback + re-sleep
	// interleaving + worker grant-respect replay (0/20 steals, 20/20 re-wakes).
	for round := 0; round < 20; round++ {
		if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {
			panic("expected rtPWaitActive==0 at T0")
		}
		if _, ok := rtPWaitPush(pA); !ok {
			panic("push A4 failed")
		}
		rtWakeOnePWaiter()
		// Step 1: M_X resumes from stale T0 pre-check and temporarily reserves
		// the sole idle P via raw rtAcquireIdleP(nil) BEFORE rtAttachP.
		ppTemp := rtAcquireIdleP(nil)
		if ppTemp == nil {
			panic("expected raw rtAcquireIdleP to transiently reserve sole idle P")
		}
		// Step 2: Before M_X rolls back, granted M_A wakes once, fails to claim
		// P (busy), and re-sleeps on A.parkFutex (capturing seqBeforeSleep).
		if ppEarly := rtPWaitTryClaimP(pA, nil); ppEarly != nil {
			releaseRealP(ppEarly)
			releaseRealP(ppTemp)
			panic("M_A unexpectedly acquired P while M_X transiently held it")
		}
		seqBeforeSleep, ok := rtPWaitPush(pA)
		if !ok {
			releaseRealP(ppTemp)
			panic("granted M_A re-push failed")
		}
		// Step 3: M_X runs rtAcquireIdlePPostCheck -> sees rtPWaitActive != 0,
		// rolls ppTemp back to idle, and re-wakes M_A via rtWakeOnePWaiter().
		if ppX := rtAcquireIdlePPostCheck(ppTemp); ppX != nil {
			releaseRealP(ppX)
			panic("fast-path M_X stole granted P after stale T0 pre-check")
		}
		// Verify M_A's parkFutex actually advanced so its second sleep wakes!
		seqAfterRollback, ok := rtPWaitPush(pA)
		if !ok || seqAfterRollback == seqBeforeSleep {
			panic("rollback failed to re-wake granted M_A's parkFutex")
		}
		// Opportunistic worker wakeup with rtPWorkHandWaiters==0 MUST NOT steal
		// the rolled-back sole idle P from actively granted M_A either.
		if ppW := rtAcquireIdlePForWorker(nil); ppW != nil {
			releaseRealP(ppW)
			panic("worker stole sole idle P from actively granted M_A")
		}
		// Step 4: M_A wakes from its second sleep and acquires the real idle P!
		ppA := rtPWaitTryClaimP(pA, nil)
		if ppA == nil {
			panic("granted M_A denied real P after M_X rollback and re-wake")
		}
		releaseRealP(ppA)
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
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "FIFO_NON_BARGING_ABC_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})
}
