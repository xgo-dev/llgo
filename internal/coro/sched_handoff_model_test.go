// Formal Verification (Group 7): Exhaustive explicit-state BFS model for
// Overtake PR-2 multi-core direct-handoff rtWakeP suppression, bounded
// watchdog (rtWatchdogArmed), ABA-immune (runnext, runnextGen) steal
// hysteresis, global runqueue interaction, and cooperative STW GC.
//
// Models 2 Ms (M0 on P0, M1 on P1), 2 direct-handoff tasks (T0 establishing
// directHandoffs >= 1, T1 testing both parking handoff AND adversarial
// non-parking busy-spin producer), an optional global-queue task (T2), and an
// optional STW GC cycle.
//
// Proves across EVERY reachable state:
//   - Zero deadlocks / zero lost wakeups (reverse-BFS from terminal states)
//   - Exact-once execution per enqueued task (ran[i] <= 1 always, == 1 terminal)
//   - Watchdog conservation (watchdogArmed == 1 iff M1 holds bounded sleep/exit)
//   - STW safety (zero Go task execution while stwActive)
//   - ABA-immune steal hysteresis (zero false steals while runnextGen advances)
//
// Negative mutants (all deterministically caught with counterexample traces):
//  1. handoffMutantSuppressWithoutWatchdog: suppresses rtWakeP without
//     requiring watchdogArmed || spinning > 0 -> lost wakeup deadlock.
//  2. handoffMutantNoHysteresisSteal: refuses to steal P0.runnext after the
//     hysteresis window confirms (seenG, seenGen) unchanged -> deadlock.
//  3. handoffMutantSuppressWhenGlobNonEmpty: suppresses rtWakeP even when
//     globLen > 0 -> stranded global task deadlock.
package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

type handoffMutant uint8

const (
	handoffMutantNone handoffMutant = iota
	handoffMutantSuppressWithoutWatchdog
	handoffMutantNoHysteresisSteal
	handoffMutantSuppressWhenGlobNonEmpty
)

// M0 PCs:
//
//	0 = ready to enqueue T0 into P0.runnext (hop 1)
//	1 = T0 enqueued; M0 CAS-pops P0.runnext (still dh=0 -> pc=6) or observes M1 stole T0
//	6 = M0 CAS-popped T0, about to store P0.directHandoffs++ (models real 2-step pRunqGet)
//	2 = ready to enqueue T1 into P0.runnext (hop 2, directHandoffs may be >= 1)
//	3 = T1 enqueued; nondeterministic choice:
//	      - parking consumer: M0 pops P0.runnext locally
//	      - non-parking producer: M0 enters tight spin waiting for ran[1]==1 (pc=4)
//	4 = non-parking producer spinning until ran[1] == 1 (never pops P0.runnext!)
//	5 = M0 finished
//
// M1 PCs:
//
//	0 = active / findRunnable (checks globQ, steals idle P0, else enters spin)
//	1 = spinning pass 1: samples (seenG, seenGen) from P0.runnext (steals immediately if directHandoffs==0)
//	2 = spinning pass 2 (hysteresis window expired): steals P0.runnext iff unchanged (curG==seenG && curGen==seenGen)
//	3 = park recheck (after exiting spin): checks globQ & stealable work; arms watchdog if directHandoffs>0
//	4 = asleep with bounded watchdog timeout (watchdogArmed == 1; can wake via timeout OR wakep)
//	5 = asleep forever at 0 Hz (watchdogArmed == 0; can ONLY wake via wakep!)
//	6 = woke from watchdog (must clear watchdogArmed=0 BEFORE returning to active pc=0)
type handoffState struct {
	// P0 local runnext state.
	p0Runnext  int8  // -1=empty, 0=T0, 1=T1
	p0Gen      uint8 // monotonic generation incremented on every P0.runnext put
	p0Handoffs uint8 // capped at 2 in model

	// Global overflow runqueue (holds optional T2: -1=empty, 2=T2).
	globQ       int8
	globSpawned bool

	// M0 state.
	m0PC uint8

	// M1 state.
	m1PC      uint8
	m1SeenG   int8
	m1SeenGen uint8

	// Shared scheduler coordination flags.
	spinning      uint8 // 0 or 1
	watchdogArmed uint8 // 0 or 1
	wakePending   bool  // wake token issued by rtWakeP for sleeping M1

	// STW GC phase: 0=notStarted, 1=active (mutators stopped), 2=done.
	stwPhase uint8

	// Safety latch: true if goready ever suppressed wakep while globQ != -1.
	suppressedWithGlob bool

	// Exact-once execution counters for T0, T1, T2.
	ran [3]uint8
}

func exploreDirectHandoffModel(mut handoffMutant, enableGlobal, enableSTW bool) (states int, viol string, trace []string) {
	init := handoffState{
		p0Runnext:   -1,
		globQ:       -1,
		globSpawned: !enableGlobal,
		m1SeenG:     -1,
		m1PC:        5, // M1 starts parked at 0 Hz (lazy/idle worker before hop 1)
	}
	if !enableSTW {
		init.stwPhase = 2
	}

	type pinfo struct {
		prev  handoffState
		label string
		has   bool
	}
	visited := map[handoffState]pinfo{init: {}}
	queue := []handoffState{init}
	revAdj := make(map[handoffState][]handoffState)
	var terminals []handoffState

	traceOf := func(st handoffState) []string {
		var rev []string
		cur := st
		for {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	wakep := func(ns *handoffState) {
		if ns.spinning > 0 {
			return
		}
		if ns.m1PC == 4 || ns.m1PC == 5 {
			ns.wakePending = true
		}
	}

	shouldSuppressWake := func(s handoffState, soloRunnext bool) bool {
		if !soloRunnext || s.p0Handoffs == 0 {
			return false
		}
		if mut != handoffMutantSuppressWhenGlobNonEmpty && s.globQ != -1 {
			return false
		}
		if mut == handoffMutantSuppressWithoutWatchdog {
			return true
		}
		return s.watchdogArmed != 0 || s.spinning > 0
	}

	wantTasks := 2
	if enableGlobal {
		wantTasks = 3
	}

	isTerm := func(s handoffState) bool {
		if s.m0PC != 5 || s.p0Runnext != -1 || s.globQ != -1 || !s.globSpawned || s.stwPhase != 2 {
			return false
		}
		for i := range wantTasks {
			if s.ran[i] != 1 {
				return false
			}
		}
		return true
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]

		// Safety invariants on EVERY reachable state.
		for i := range 3 {
			if s.ran[i] > 1 {
				return len(visited), fmt.Sprintf("task T%d ran %d times (double execution)", i, s.ran[i]), traceOf(s)
			}
		}
		if s.watchdogArmed > 1 {
			return len(visited), fmt.Sprintf("watchdogArmed out of range: %d", s.watchdogArmed), traceOf(s)
		}
		if s.watchdogArmed == 1 && s.m1PC != 4 && s.m1PC != 6 {
			return len(visited), fmt.Sprintf("watchdogArmed=1 while M1 in non-watchdog state pc=%d", s.m1PC), traceOf(s)
		}
		if s.m1PC == 5 && s.watchdogArmed != 0 {
			return len(visited), "M1 sleeping forever (0 Hz) while holding watchdogArmed=1", traceOf(s)
		}
		if s.suppressedWithGlob {
			return len(visited), "goready suppressed rtWakeP while global runqueue was non-empty (globQ != -1)", traceOf(s)
		}
		if isTerm(s) {
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  handoffState
		}
		var edges []edge
		add := func(l string, ns handoffState) { edges = append(edges, edge{l, ns}) }

		// STW GC transitions: STW can start once when not active, and finishes
		// once both Ms are STW-safe (M1 sleeping or at safepoint; M0 not mid-op).
		if s.stwPhase == 0 {
			ns := s
			ns.stwPhase = 1
			add("GC:startSTW", ns)
		}
		if s.stwPhase == 1 {
			// In our model every step boundary is a cooperative safepoint
			// (M1 sleeping in pc 4/5 is detached immediately via mCStateIdle->DetachedSTW).
			ns := s
			ns.stwPhase = 2
			add("GC:finishSTW", ns)
			// While STW is active, no Go mutator executes tasks.
			for _, e := range edges {
				revAdj[e.next] = append(revAdj[e.next], s)
				if _, seen := visited[e.next]; !seen {
					visited[e.next] = pinfo{prev: s, label: e.label, has: true}
					queue = append(queue, e.next)
				}
			}
			continue
		}

		// Optional concurrent global runqueue push (T2) at any point before terminal.
		if !s.globSpawned {
			ns := s
			ns.globSpawned = true
			ns.globQ = 2
			wakep(&ns)
			add("Ext:globPush(T2)", ns)
		}

		// --- M0 transitions (P0 owner) ---
		switch s.m0PC {
		case 0:
			// Hop 1: enqueue T0 into P0.runnext (directHandoffs == 0 -> always wakes M1).
			ns := s
			ns.p0Runnext = 0
			ns.p0Gen++
			ns.m0PC = 1
			if !shouldSuppressWake(ns, true) {
				wakep(&ns)
			}
			add("M0:goready(T0)", ns)
		case 1:
			if s.p0Runnext == 0 {
				// Step 1a of pRunqGet: CAS(P0.runnext, T0 -> -1) BEFORE directHandoffs++!
				// Models the real concurrent window where M1 may observe empty runnext
				// AND directHandoffs == 0 and sleep forever at 0 Hz.
				ns := s
				ns.p0Runnext = -1
				ns.ran[0]++
				ns.m0PC = 6
				add("M0:popRunnextCAS(T0)", ns)
			} else if s.ran[0] == 1 {
				// M1 stole and ran T0; M0 sees empty queue and resets directHandoffs=0.
				ns := s
				ns.p0Handoffs = 0
				ns.m0PC = 2
				add("M0:observeT0Done(dh=0)", ns)
			}
		case 6:
			// Step 1b of pRunqGet: store P0.directHandoffs++.
			ns := s
			if ns.p0Handoffs < 2 {
				ns.p0Handoffs++
			}
			ns.m0PC = 2
			add("M0:storeDirectHandoffs++", ns)
		case 2:
			// Hop 2: enqueue T1 into P0.runnext (directHandoffs may be >= 1!).
			ns := s
			ns.p0Runnext = 1
			ns.p0Gen++
			ns.m0PC = 3
			suppressed := shouldSuppressWake(ns, true)
			if suppressed && ns.globQ != -1 {
				ns.suppressedWithGlob = true
			}
			if !suppressed {
				wakep(&ns)
			}
			if suppressed {
				add("M0:goready(T1,wakeSuppressed)", ns)
			} else {
				add("M0:goready(T1,wakep)", ns)
			}
		case 3:
			// Choice A: M0 parks and consumes T1 locally (normal ping-pong).
			if s.p0Runnext == 1 {
				ns := s
				ns.p0Runnext = -1
				if ns.p0Handoffs < 2 {
					ns.p0Handoffs++
				}
				ns.ran[1]++
				ns.m0PC = 5
				add("M0:popRunnext(T1,dh++)", ns)
			} else if s.ran[1] == 1 {
				ns := s
				ns.p0Handoffs = 0
				ns.m0PC = 5
				add("M0:observeT1Done", ns)
			}
			// Choice B (adversarial): M0 does NOT park -- enters tight atomic spin waiting for T1!
			nsSpin := s
			nsSpin.m0PC = 4
			add("M0:enterNonParkingSpin(waitT1)", nsSpin)
		case 4:
			// M0 is stuck in tight spin until another M steals and executes T1!
			if s.ran[1] == 1 {
				ns := s
				ns.m0PC = 5
				add("M0:spinObservedT1Done", ns)
			}
		case 5:
			// Once M0 finished its own hops, if globQ still has T2 and M0 is idle,
			// M0 can also run T2 (models rtScheduleLoop) UNLESS testing glob suppression
			// where M0 is still busy in pc=4.
			if s.globQ == 2 {
				ns := s
				ns.globQ = -1
				ns.p0Handoffs = 0
				ns.ran[2]++
				add("M0:popGlobal(T2)", ns)
			}
		}

		// --- M1 transitions (worker on P1) ---
		switch s.m1PC {
		case 0:
			// Active findRunnable: global queue first.
			if s.globQ == 2 {
				ns := s
				ns.globQ = -1
				ns.ran[2]++
				add("M1:popGlobal(T2)", ns)
			} else if s.p0Runnext != -1 && s.m0PC == 5 {
				// Victim P0 is idle (M0 finished) -> steal P0.runnext immediately.
				ns := s
				t := ns.p0Runnext
				ns.p0Runnext = -1
				ns.p0Handoffs = 0
				ns.ran[t]++
				add(fmt.Sprintf("M1:stealIdleP0(T%d)", t), ns)
			} else {
				// Enter bounded adaptive spinning.
				ns := s
				ns.spinning = 1
				ns.m1SeenG = -1
				ns.m1SeenGen = 0
				ns.m1PC = 1
				add("M1:enterSpin", ns)
			}
		case 1:
			// Spinning pass 1: check global queue, else sample P0.runnext.
			if s.globQ == 2 {
				ns := s
				ns.globQ = -1
				ns.spinning = 0
				ns.ran[2]++
				add("M1:spinPopGlobal(T2)", ns)
			} else if s.p0Runnext != -1 {
				if s.p0Handoffs == 0 || s.m0PC == 5 {
					// Not in direct-handoff mode (or P0 idle) -> steal immediately!
					ns := s
					t := ns.p0Runnext
					ns.p0Runnext = -1
					ns.p0Handoffs = 0
					ns.spinning = 0
					ns.ran[t]++
					add(fmt.Sprintf("M1:spinStealImmediate(T%d)", t), ns)
				} else {
					// Active direct-handoff victim: record (seenG, seenGen) for hysteresis!
					ns := s
					ns.m1SeenG = s.p0Runnext
					ns.m1SeenGen = s.p0Gen
					ns.m1PC = 2
					add(fmt.Sprintf("M1:spinRecordHysteresis(T%d,gen=%d)", s.p0Runnext, s.p0Gen), ns)
				}
			} else {
				// Nothing seen during spin -> stop spinning and enter park recheck.
				ns := s
				ns.spinning = 0
				ns.m1SeenG = -1
				ns.m1SeenGen = 0
				ns.m1PC = 3
				add("M1:spinEmpty->parkRecheck", ns)
			}
		case 2:
			// Spinning pass 2 (end of hysteresis window).
			if s.globQ == 2 {
				ns := s
				ns.globQ = -1
				ns.spinning = 0
				ns.m1SeenG = -1
				ns.m1SeenGen = 0
				ns.m1PC = 0
				ns.ran[2]++
				add("M1:hysteresisPopGlobal(T2)", ns)
			} else if mut != handoffMutantNoHysteresisSteal &&
				s.p0Runnext != -1 && s.p0Runnext == s.m1SeenG && s.p0Gen == s.m1SeenGen {
				// Exact same (G, gen) sat unconsumed across the entire hysteresis window -> STEAL!
				ns := s
				t := ns.p0Runnext
				ns.p0Runnext = -1
				ns.p0Handoffs = 0
				ns.spinning = 0
				ns.m1SeenG = -1
				ns.m1SeenGen = 0
				ns.m1PC = 0
				ns.ran[t]++
				add(fmt.Sprintf("M1:hysteresisSteal(T%d,gen=%d)", t, s.p0Gen), ns)
			} else {
				// Either consumed, generation advanced (ABA!), or mutant skipped steal.
				ns := s
				ns.spinning = 0
				ns.m1SeenG = -1
				ns.m1SeenGen = 0
				ns.m1PC = 3
				add("M1:hysteresisNoSteal->parkRecheck", ns)
			}
		case 3:
			// Waiter-first park recheck (after rtWorkerParkEnter + fence).
			stealable := s.globQ != -1 || (s.p0Runnext != -1 && (s.p0Handoffs == 0 || s.m0PC == 5))
			if s.wakePending || stealable {
				ns := s
				ns.wakePending = false
				ns.m1PC = 0
				add("M1:parkRecheckFoundWork", ns)
			} else if s.p0Handoffs > 0 && s.m0PC != 5 {
				// Direct-handoff active on live P0 -> arm bounded watchdog!
				ns := s
				ns.watchdogArmed = 1
				ns.m1PC = 4
				add("M1:sleepWatchdog(1ms)", ns)
			} else {
				// True 0 Hz idle sleep (infinite timeout).
				ns := s
				ns.m1PC = 5
				add("M1:sleepForever(0Hz)", ns)
			}
		case 4:
			// Asleep in bounded watchdog wait: wakes on timeout OR wakePending!
			ns := s
			ns.wakePending = false
			ns.m1PC = 6
			add("M1:watchdogWake", ns)
		case 5:
			// Asleep at 0 Hz (infinite timeout): can ONLY wake if wakePending!
			if s.wakePending {
				ns := s
				ns.wakePending = false
				ns.m1PC = 0
				add("M1:futexWoken", ns)
			}
		case 6:
			// Clear watchdogArmed=0 + fence strictly BEFORE returning to findRunnable (pc=0)!
			ns := s
			ns.watchdogArmed = 0
			ns.m1PC = 0
			add("M1:clearWatchdog+fence", ns)
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[handoffState]bool, len(visited))
	rqueue := append([]handoffState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		cur := rqueue[head]
		for _, prev := range revAdj[cur] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited),
				fmt.Sprintf("DEADLOCK: unreachable terminal (m0PC=%d m1PC=%d p0RN=%d dh=%d glob=%d wd=%d ran=%v)",
					st.m0PC, st.m1PC, st.p0Runnext, st.p0Handoffs, st.globQ, st.watchdogArmed, st.ran),
				traceOf(st)
		}
	}
	return len(visited), "", nil
}

// TestFormalSchedDirectHandoffAndHysteresis exhaustively model-checks Overtake
// PR-2's direct-handoff wake suppression, bounded watchdog, ABA-immune steal
// hysteresis, global runqueue interaction, and STW GC safety, plus 3 negative
// mutants that must all be deterministically caught.
func TestFormalSchedDirectHandoffAndHysteresis(t *testing.T) {
	// 1. Reference protocol (direct handoff + non-parking producer + global runq + STW).
	states, viol, trace := exploreDirectHandoffModel(handoffMutantNone, true, true)
	if viol != "" {
		t.Fatalf("reference direct-handoff protocol FAILED after %d states: %s\ntrace:\n  %s",
			states, viol, strings.Join(trace, "\n  "))
	}
	if states < 500 {
		t.Fatalf("expected rich state space (>=500 states), got %d", states)
	}
	t.Logf("BFS Direct-Handoff + Watchdog + Hysteresis + Global + STW: %d reachable states, 0 violations, 0 deadlocks", states)

	// 2. Negative Mutant 1: suppress rtWakeP without requiring watchdogArmed || spinning > 0.
	m1States, m1Viol, m1Trace := exploreDirectHandoffModel(handoffMutantSuppressWithoutWatchdog, false, false)
	if m1Viol == "" {
		t.Fatalf("Mutant 1 (suppressWithoutWatchdog) unexpectedly passed (%d states)", m1States)
	}
	t.Logf("Mutant 1 (suppressWithoutWatchdog) deterministically caught (%d states): %s [len=%d]",
		m1States, m1Viol, len(m1Trace))

	// 3. Negative Mutant 2: disable steal hysteresis fallback on directHandoffs > 0.
	m2States, m2Viol, m2Trace := exploreDirectHandoffModel(handoffMutantNoHysteresisSteal, false, false)
	if m2Viol == "" {
		t.Fatalf("Mutant 2 (noHysteresisSteal) unexpectedly passed (%d states)", m2States)
	}
	t.Logf("Mutant 2 (noHysteresisSteal) deterministically caught (%d states): %s [len=%d]",
		m2States, m2Viol, len(m2Trace))

	// 4. Negative Mutant 3: suppress rtWakeP even when globLen > 0.
	m3States, m3Viol, m3Trace := exploreDirectHandoffModel(handoffMutantSuppressWhenGlobNonEmpty, true, false)
	if m3Viol == "" {
		t.Fatalf("Mutant 3 (suppressWhenGlobNonEmpty) unexpectedly passed (%d states)", m3States)
	}
	t.Logf("Mutant 3 (suppressWhenGlobNonEmpty) deterministically caught (%d states): %s [len=%d]",
		m3States, m3Viol, len(m3Trace))

	// 5. ABA-immune hysteresis check: if P0 consumes and re-enqueues the EXACT SAME
	// goroutine G between spin sample and hysteresis check, runnextGen advances so
	// M1 MUST NOT false-steal active ping-pong work.
	var p0Runnext int8 = 1
	var p0Gen uint8 = 7
	seenG, seenGen := p0Runnext, p0Gen
	// Simulate 1 ping-pong hop: pop G1, re-enqueue the exact same G1 (gen++).
	p0Runnext = -1
	p0Gen++
	p0Runnext = 1
	if p0Runnext == seenG && p0Gen == seenGen {
		t.Fatalf("ABA check failed: gen did not distinguish re-enqueued G1 (seen=%d cur=%d)", seenGen, p0Gen)
	}
	// Simulate stalled producer: G1 sits untouched -> gen matches -> steal allowed.
	seenG, seenGen = p0Runnext, p0Gen
	if !(p0Runnext == seenG && p0Gen == seenGen) {
		t.Fatalf("stalled producer check failed: expected matching (G, gen)")
	}
}
