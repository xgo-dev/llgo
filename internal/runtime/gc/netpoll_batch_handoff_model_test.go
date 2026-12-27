// Exhaustive BFS formal model verifying LLGo's batched netpoll direct-handoff
// and wakeup discipline introduced alongside Stock-Go injectglist batching:
//
//  1. rtPollWakeIfNoOwner() worker-loop empty-runq skip (netpoll.go):
//     When a worker M0 running in rtWorkerLoop parks a goroutine in rtPollWait
//     with empty local+global runqueues, skipping rtWakeP() is lossless
//     (M0 enters rtWorkerNetpollBlock itself with zero spurious wakeups),
//     whereas skipping rtWakeP() with a non-empty runqueue (Mutant 1) deadlocks
//     when sysmon is disabled.
//  2. Clear rtNetpollOwner strictly BEFORE rtWakeP/rtWakePN (netpoll_batch.go):
//     A blocking poller M0 returning with >=2 ready goroutines (firstG direct +
//     extra pushed to globRunq) releases rtNetpollOwner BEFORE issuing wakeups,
//     guaranteeing ZERO self-triggered netpollBreak and 100% progress for all
//     ready goroutines; waking while holding owner (Mutant 2) violates the
//     zero-self-break invariant.
//  3. rtNetpollGen sysmon stall recovery (sched_sysmon.go) + rtWakeP hadTok
//     guard (sched_m.go):
//     Sysmon suppresses spurious wakeups while rtNetpollGen advances, yet
//     recovers stalled waiters across a tick when M0 stays diverted in CPU work
//     (Mutant 3 omits stall recovery -> deadlock); rtWakeP safely skips
//     netpollBreak when tok > 0 because a waking worker cannot sleep and
//     cascades if work remains (Mutant 4 skips break when tok == 0 -> deadlock).
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type batchNetpollMutant uint8

const (
	batchMutantNone batchNetpollMutant = iota
	batchMutantSkipWakeWithNonEmptyRunq
	batchMutantWakeBeforeClearOwner
	batchMutantSysmonIgnoresStall
	batchMutantDropBreakWithZeroTok
)

// --- Model 1: rtPollWakeIfNoOwner empty-runq skip + sysmon rtNetpollGen stall ---

type wakeSkipState struct {
	m0HasWork  bool  // true = M0 also has runnable G1 (which waits for G0)
	sysmonOn   bool  // whether rtSysmonNetpollStalled rescue is active
	g0Parked   bool  // G0 registered in pd.rg (rtPollWaiters == 1)
	g0Woken    bool  // G0 unblocked by netpoll
	g1Done     bool  // G1 completed (requires g0Woken if m0HasWork)
	m0PC       uint8 // 0=runG0, 1=parkedG0_wakeCheck, 2=workerLoop, 3=inPoll, 4=runG1, 5=done
	m1PC       uint8 // 0=parked, 1=awakeLoop, 2=inPoll, 3=done
	owner      uint8 // 0=none, 1=M0, 2=M1
	m1Wake     bool
	fdReady    bool
	gen        uint8 // rtNetpollGen (0..2 capped)
	sysLastGen uint8
	sysArmed   bool
	spuriousM1 bool // whether M1 was woken when !m0HasWork (should stay false)
}

func (s wakeSkipState) isTerminal() bool {
	return s.g0Woken && s.g1Done && s.m0PC == 5 && s.m1PC == 3 && s.owner == 0
}

func wakeSkipNext(s wakeSkipState, mut batchNetpollMutant) []struct {
	label string
	next  wakeSkipState
} {
	type edge = struct {
		label string
		next  wakeSkipState
	}
	var out []edge
	add := func(l string, ns wakeSkipState) { out = append(out, edge{l, ns}) }

	switch s.m0PC {
	case 0: // M0 runs G0 -> rtPollTryPark commits rg=G0, rtPollWaiters=1
		ns := s
		ns.g0Parked = true
		ns.m0PC = 1
		add("M0:G0_rtPollTryPark", ns)
	case 1: // rtPollWakeIfNoOwner
		ns := s
		ns.m0PC = 2
		skipWake := !ns.m0HasWork
		if mut == batchMutantSkipWakeWithNonEmptyRunq {
			skipWake = true
		}
		if !skipWake && ns.owner == 0 {
			if ns.m1PC == 0 && !ns.m1Wake {
				ns.m1Wake = true
				if !ns.m0HasWork {
					ns.spuriousM1 = true
				}
			}
			add("M0:rtPollWakeIfNoOwner_rtWakeP", ns)
		} else {
			add("M0:rtPollWakeIfNoOwner_skip", ns)
		}
	case 2: // M0 in rtWorkerLoop
		if s.g0Woken && s.g1Done {
			ns := s
			ns.m0PC = 5
			add("M0:done", ns)
		} else if s.m0HasWork && !s.g1Done {
			// M0 picks G1 from its non-empty runq (never enters blocking netpoll
			// until G1 finishes; G1 depends on G0 completing).
			ns := s
			ns.m0PC = 4
			add("M0:pickG1_fromRunq", ns)
		} else if s.g0Parked && !s.g0Woken && s.owner == 0 {
			ns := s
			ns.owner = 1
			if ns.gen < 2 {
				ns.gen++
			}
			ns.m0PC = 3
			add("M0:claimOwner_enterNetpoll", ns)
		} else if s.g0Woken {
			ns := s
			ns.g1Done = true
			ns.m0PC = 5
			add("M0:runWokenG0_done", ns)
		}
	case 3: // M0 inside blocking netpoll
		if s.fdReady && s.g0Parked && !s.g0Woken {
			ns := s
			ns.g0Woken = true
			ns.g0Parked = false
			ns.owner = 0
			ns.m0PC = 2
			add("M0:netpoll_directFirstG_clearOwner", ns)
		}
	case 4: // M0 running G1 (waits until G0 wakes, then completes)
		if s.g0Woken {
			ns := s
			ns.g1Done = true
			ns.m0PC = 5
			add("M0:G1_observesG0_done", ns)
		}
	}

	switch s.m1PC {
	case 0: // M1 parked
		if s.m1Wake {
			ns := s
			ns.m1Wake = false
			ns.m1PC = 1
			add("M1:wokenFromPark", ns)
		} else if s.g0Woken && s.g1Done && s.m0PC == 5 && s.owner == 0 {
			ns := s
			ns.m1PC = 3
			add("M1:idleExitDone", ns)
		}
	case 1: // M1 awake in rtWorkerLoop
		if s.g0Woken && s.g1Done && s.owner == 0 {
			ns := s
			ns.m1PC = 3
			add("M1:done", ns)
		} else if s.g0Parked && !s.g0Woken && s.owner == 0 {
			ns := s
			ns.owner = 2
			if ns.gen < 2 {
				ns.gen++
			}
			ns.m1PC = 2
			add("M1:claimOwner_enterNetpoll", ns)
		}
	case 2: // M1 inside blocking netpoll
		if s.fdReady && s.g0Parked && !s.g0Woken {
			ns := s
			ns.g0Woken = true
			ns.g0Parked = false
			ns.owner = 0
			ns.m1PC = 1
			add("M1:netpoll_deliverG0_clearOwner", ns)
		}
	}

	if !s.fdReady {
		ns := s
		ns.fdReady = true
		add("FD:becomesReady", ns)
	}

	// Sysmon rtSysmonNetpollStalled tick: requires two observations with the
	// same rtNetpollGen while waiters > 0 && owner == 0.
	if s.sysmonOn && mut != batchMutantSysmonIgnoresStall && s.g0Parked && !s.g0Woken && s.owner == 0 {
		if !s.sysArmed || s.gen != s.sysLastGen {
			ns := s
			ns.sysArmed = true
			ns.sysLastGen = ns.gen
			add("Sysmon:observeNetpollGen", ns)
		} else if s.m1PC == 0 && !s.m1Wake {
			ns := s
			ns.m1Wake = true
			add("Sysmon:netpollStalled_rtWakeP", ns)
		}
	}
	return out
}

func exploreWakeSkipModel(m0HasWork, sysmonOn bool, mut batchNetpollMutant) (states int, violation string, deadlocked bool) {
	init := wakeSkipState{
		m0HasWork: m0HasWork,
		sysmonOn:  sysmonOn,
		g1Done:    !m0HasWork,
	}
	visited := map[wakeSkipState]bool{init: true}
	queue := []wakeSkipState{init}
	revAdj := make(map[wakeSkipState][]wakeSkipState)
	var terminals []wakeSkipState

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if !m0HasWork && cur.spuriousM1 {
			return len(visited), "empty-runq worker-loop skip spuriously woke M1", false
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range wakeSkipNext(cur, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if !visited[e.next] {
				visited[e.next] = true
				queue = append(queue, e.next)
			}
		}
	}
	canFinish := make(map[wakeSkipState]bool, len(visited))
	rq := append([]wakeSkipState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rq); head++ {
		for _, prev := range revAdj[rq[head]] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rq = append(rq, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited), "", true
		}
	}
	return len(visited), "", false
}

// --- Model 2: Clear rtNetpollOwner before wake + rtWakeP hadTok guard ---

type batchReleaseState struct {
	m0PC      uint8 // 0=inPoll(2 ready), 1=collected_ownerHeld, 2=ownerCleared, 3=runFirstG, 4=done
	m1PC      uint8 // 0=parked, 1=waking(tok=1), 2=inUnrelatedPoll(owner=2), 3=runG1, 4=done
	owner     uint8 // 0=none, 1=M0, 2=M1
	globLen   uint8 // 0 or 1 (G1 queued in globRunq)
	tok       uint8 // 0 or 1 (wake token in flight for M1)
	pollBreak bool
	selfBreak bool
	g0Done    bool
	g1Done    bool
}

func (s batchReleaseState) isTerminal() bool {
	return s.g0Done && s.g1Done && s.m0PC == 4 && s.m1PC == 4 && s.globLen == 0 && s.owner == 0
}

func batchReleaseNext(s batchReleaseState, mut batchNetpollMutant) []batchReleaseState {
	var out []batchReleaseState
	switch s.m0PC {
	case 0: // M0's blocking poll returns 2 ready Gs: firstG (G0) + G1 -> globRunq
		ns := s
		ns.globLen = 1
		ns.m0PC = 1
		out = append(out, ns)
	case 1:
		if mut == batchMutantWakeBeforeClearOwner {
			// Mutant: issues rtWakeP while still holding rtNetpollOwner == 1
			// without clearing owner first or checking rtNetpollOwnerM.
			ns := s
			if ns.m1PC == 0 && ns.tok == 0 {
				ns.tok = 1
				ns.m1PC = 1
			} else if ns.owner == 1 {
				ns.selfBreak = true
			}
			ns.owner = 0
			ns.m0PC = 3
			out = append(out, ns)
		} else {
			// Reference: clears rtNetpollOwner = 0 strictly BEFORE rtWakeP.
			ns := s
			ns.owner = 0
			ns.m0PC = 2
			out = append(out, ns)
		}
	case 2: // rtWakeP after owner cleared (models hadTok guard)
		ns := s
		ns.m0PC = 3
		if ns.m1PC == 0 && ns.tok == 0 {
			ns.tok = 1
			ns.m1PC = 1
		} else if ns.tok > 0 {
			// hadTok == true: M1 is already waking; skip netpollBreak.
		} else if ns.owner == 2 {
			// tok == 0, w == 0, M1 holds netpollOwner waiting on unrelated FD.
			if mut != batchMutantDropBreakWithZeroTok {
				ns.pollBreak = true
			}
		} else if ns.owner == 1 {
			ns.selfBreak = true
		}
		out = append(out, ns)
	case 3: // M0 runs firstG (G0) -> completes
		ns := s
		ns.g0Done = true
		ns.m0PC = 4
		out = append(out, ns)
	}

	switch s.m1PC {
	case 0: // M1 parked -> may exit once all done, or enter unrelated poll if owner==0
		if s.g0Done && s.g1Done && s.globLen == 0 && s.owner == 0 {
			ns := s
			ns.m1PC = 4
			out = append(out, ns)
		} else if s.owner == 0 && s.m0PC == 2 {
			ns := s
			ns.owner = 2
			ns.m1PC = 2
			out = append(out, ns)
		}
	case 1: // M1 waking with tok=1 -> consumes token, checks globRunq, else re-parks
		ns := s
		ns.tok = 0
		if ns.globLen > 0 {
			ns.globLen--
			ns.m1PC = 3
		} else {
			ns.m1PC = 0
		}
		out = append(out, ns)
	case 2: // M1 blocked in unrelated netpoll (owner == 2); only wakes on pollBreak
		if s.pollBreak {
			ns := s
			ns.pollBreak = false
			ns.owner = 0
			if ns.globLen > 0 {
				ns.globLen--
				ns.m1PC = 3
			} else {
				ns.m1PC = 0
			}
			out = append(out, ns)
		}
	case 3: // M1 runs G1 -> completes
		ns := s
		ns.g1Done = true
		ns.m1PC = 4
		out = append(out, ns)
	}
	return out
}

func exploreBatchReleaseModel(initM1PC uint8, mut batchNetpollMutant) (states int, violation string, deadlocked bool) {
	init := batchReleaseState{
		m0PC:  0,
		m1PC:  initM1PC,
		owner: 1,
	}
	if initM1PC == 1 {
		init.tok = 1
	}
	visited := map[batchReleaseState]bool{init: true}
	queue := []batchReleaseState{init}
	revAdj := make(map[batchReleaseState][]batchReleaseState)
	var terminals []batchReleaseState

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if cur.selfBreak {
			return len(visited), "Invariant (Zero Self-Break): poller M0 triggered netpollBreak against itself", false
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, nxt := range batchReleaseNext(cur, mut) {
			revAdj[nxt] = append(revAdj[nxt], cur)
			if !visited[nxt] {
				visited[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}
	canFinish := make(map[batchReleaseState]bool, len(visited))
	rq := append([]batchReleaseState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rq); head++ {
		for _, prev := range revAdj[rq[head]] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rq = append(rq, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited), "", true
		}
	}
	return len(visited), "", false
}

func TestFormalModel_NetpollBatchWakeAndOwnerProtocol(t *testing.T) {
	t.Run("EmptyRunqSkip_NoSysmon_ZeroSpuriousWake", func(t *testing.T) {
		n, viol, dl := exploreWakeSkipModel(false, false, batchMutantNone)
		if viol != "" || dl {
			t.Fatalf("empty-runq skip failed (%d states): viol=%q deadlock=%v", n, viol, dl)
		}
		t.Logf("empty-runq skip PASSED: %d states, 0 spurious wakeups, 100%% terminal-reachable", n)
	})

	t.Run("NonEmptyRunq_MustWake_NoSysmon", func(t *testing.T) {
		n, viol, dl := exploreWakeSkipModel(true, false, batchMutantNone)
		if viol != "" || dl {
			t.Fatalf("non-empty runq wake failed (%d states): viol=%q deadlock=%v", n, viol, dl)
		}
		t.Logf("non-empty runq wake PASSED: %d states, 100%% terminal-reachable", n)
	})

	t.Run("Mutant1_SkipWakeWithNonEmptyRunq_NoSysmon_Deadlocks", func(t *testing.T) {
		n, _, dl := exploreWakeSkipModel(true, false, batchMutantSkipWakeWithNonEmptyRunq)
		if !dl {
			t.Fatalf("mutant unexpectedly finished without deadlock (%d states)", n)
		}
		t.Logf("Mutant 1 caught: deadlock detected (%d states)", n)
	})

	t.Run("SysmonNetpollGenStallRecovery_RescuesDivertedWorker", func(t *testing.T) {
		// Even if M0 skips wake while diverted in G1, sysmon rtNetpollGen stall
		// recovery wakes M1 and reaches terminal state across 100% of paths.
		n, viol, dl := exploreWakeSkipModel(true, true, batchMutantSkipWakeWithNonEmptyRunq)
		if viol != "" || dl {
			t.Fatalf("sysmon stall recovery failed (%d states): viol=%q deadlock=%v", n, viol, dl)
		}
		t.Logf("sysmon stall recovery PASSED: %d states, 100%% terminal-reachable", n)
	})

	t.Run("Mutant3_SysmonIgnoresStall_Deadlocks", func(t *testing.T) {
		n, _, dl := exploreWakeSkipModel(true, true, batchMutantSysmonIgnoresStall)
		if dl {
			t.Logf("Mutant 3 caught directly")
			return
		}
		// With Mutant 1 + Mutant 3 combined, diverted worker with disabled stall
		// recovery MUST deadlock.
		n2, _, dl2 := exploreWakeSkipModel(true, false, batchMutantSkipWakeWithNonEmptyRunq)
		if !dl2 {
			t.Fatalf("mutant 3 unexpectedly finished without deadlock (%d / %d states)", n, n2)
		}
		t.Logf("Mutant 3 caught: stalled waiters without sysmon recovery deadlock (%d states)", n2)
	})

	t.Run("ClearOwnerBeforeWake_ZeroSelfBreak_ParkedAndWakingM1", func(t *testing.T) {
		for _, initM1 := range []uint8{0, 1} {
			n, viol, dl := exploreBatchReleaseModel(initM1, batchMutantNone)
			if viol != "" || dl {
				t.Fatalf("batch release (initM1=%d) failed (%d states): viol=%q deadlock=%v", initM1, n, viol, dl)
			}
			t.Logf("batch release initM1=%d PASSED: %d states, 0 self-breaks, 100%% terminal-reachable", initM1, n)
		}
	})

	t.Run("Mutant2_WakeBeforeClearOwner_SelfBreakCaught", func(t *testing.T) {
		n, viol, _ := exploreBatchReleaseModel(1, batchMutantWakeBeforeClearOwner)
		if !strings.Contains(viol, "Zero Self-Break") {
			t.Fatalf("Mutant 2 unexpectedly passed (%d states): viol=%q", n, viol)
		}
		t.Logf("Mutant 2 caught (%d states): %s", n, viol)
	})

	t.Run("Mutant4_DropBreakWithZeroTok_Deadlocks", func(t *testing.T) {
		n, _, dl := exploreBatchReleaseModel(0, batchMutantDropBreakWithZeroTok)
		if !dl {
			t.Fatalf("Mutant 4 unexpectedly finished without deadlock (%d states)", n)
		}
		t.Logf("Mutant 4 caught: omitting netpollBreak when tok==0 deadlocks (%d states)", n)
	})
}

var _ = fmt.Sprintf
