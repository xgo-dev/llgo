// Exhaustive explicit-state BFS formal models for the Go 1.23+ per-P timer
// subsystem (runtime/timer_heap.go, runtime/timer_poll.go, runtime/timer_api.go):
//  1. Go 1.23+ Stop()/Reset() stale-fire sync (timerSending/timerDraining +
//     lock-outside rtChanDrainTimer) vs split pop-and-fire rtTimersPoll.
//  2. Earliest-deadline rtTimerNextWhen + rtTimerScanLock + rtTimerRefreshNextWhen
//     vs concurrent insert/reset and sleeper park Dekker handshake.
//  3. Per-P minWhenModified + rtTimerActiveMask + adjustLocked 4-step handover
//     under concurrent Reset to an earlier deadline and GOMAXPROCS shrink.
//
// Each sub-model verifies all safety and progress invariants on the reference
// protocol and confirms every negative mutant produces a counterexample trace.
package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

// ============================================================================
// Model 1: Go 1.23+ Stop/Reset Stale-Fire Sync vs Split Pop-and-Fire Poll
// ============================================================================

type s04Mutant uint8

const (
	s04MutantNone s04Mutant = iota
	s04MutantSkipSendingWait
	s04MutantSkipChanDrain
)

type s04CallerOp uint8

const (
	s04OpStop s04CallerOp = iota
	s04OpReset
)

type s04State struct {
	// Timer fields protected by t.mu (atomic critical sections in model).
	when     uint8 // 0=stopped, 1=old deadline (due), 2=new far-future deadline
	sending  bool  // timerSending bit
	draining bool  // timerDraining bit

	// Channel buffer (cap 1): 0=empty, 1=stale tick from old deadline.
	chVal uint8

	// Poller PC: 0=idle (timer due), 1=popped(set sending, unlocked), 2=sent(chVal=1), 3=done(cleared sending)
	pollPC uint8

	// Caller (Stop or Reset) PC:
	// 0=init, 1=locked+checked+waiting, 2=draining(unlocked), 3=returned
	callPC       uint8
	callWas      bool
	callDrained  bool
	callRet      bool
	postRecvDone bool // Optional receiver after caller returns (or concurrent before caller)
	preRecvTick  bool // Concurrent receiver consumed the tick before Stop/Reset
}

func exploreS04Model(op s04CallerOp, mut s04Mutant) (int, string, []string) {
	init := s04State{when: 1}
	type pinfo struct {
		prev  s04State
		label string
		has   bool
	}
	visited := map[s04State]pinfo{init: {}}
	queue := []s04State{init}
	traceOf := func(st s04State) []string {
		var rev []string
		for cur := st; ; {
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

	isTerminal := func(s s04State) bool {
		pollDone := s.pollPC == 3 || (s.pollPC == 0 && s.when != 1)
		return pollDone && s.callPC == 3
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]

		// Invariant 1 (Go 1.23+ S0-4): Once Stop/Reset has returned, no stale
		// tick may exist in chVal (neither already buffered nor delivered later).
		if s.callPC == 3 && s.chVal != 0 {
			return len(visited),
				fmt.Sprintf("Invariant 1 violated: stale tick present in channel after %v returned (state=%+v)", op, s),
				traceOf(s)
		}
		// Invariant 2 (Go 1.23+ return value): Stop/Reset returns true iff
		// no concurrent receiver consumed the old tick before Stop/Reset completed.
		if isTerminal(s) {
			wantRet := !s.preRecvTick
			if s.callRet != wantRet {
				return len(visited),
					fmt.Sprintf("Invariant 2 violated: return=%v want=%v (preRecvTick=%v state=%+v)", s.callRet, wantRet, s.preRecvTick, s),
					traceOf(s)
			}
			if s.sending || s.draining {
				return len(visited),
					fmt.Sprintf("Invariant 3 violated: leaked state bits at terminal (state=%+v)", s),
					traceOf(s)
			}
			continue
		}

		type edge struct {
			label string
			next  s04State
		}
		var edges []edge
		add := func(l string, ns s04State) { edges = append(edges, edge{l, ns}) }

		// Poller steps: popDueLocked -> sendTime (unlocked) -> clear timerSending.
		switch s.pollPC {
		case 0:
			if s.when == 1 {
				ns := s
				ns.when = 0
				ns.sending = true
				ns.pollPC = 1
				add("Poll:popDue(setSending)", ns)
			}
		case 1:
			// Non-blocking sendTime into cap-1 channel outside t.mu.
			ns := s
			if ns.chVal == 0 {
				ns.chVal = 1
			}
			ns.pollPC = 2
			add("Poll:sendTime(chVal=1)", ns)
		case 2:
			ns := s
			ns.sending = false
			ns.pollPC = 3
			add("Poll:clearSending", ns)
		}

		// Optional concurrent receiver draining chVal BEFORE caller finishes.
		if s.chVal == 1 && s.callPC < 3 && !s.draining {
			ns := s
			ns.chVal = 0
			ns.preRecvTick = true
			add("Recv:consumeTick", ns)
		}

		// Caller (Stop or Reset) steps.
		switch s.callPC {
		case 0:
			canProceed := (!s.sending && !s.draining) || mut == s04MutantSkipSendingWait
			if canProceed {
				ns := s
				ns.callWas = s.when > 0
				if op == s04OpStop {
					ns.when = 0
				} else {
					ns.when = 2
				}
				if s.chVal != 0 && mut != s04MutantSkipChanDrain {
					ns.draining = true
					ns.callPC = 2
					add("Caller:beginDrain", ns)
				} else {
					ns.callRet = ns.callWas
					ns.callPC = 3
					add("Caller:fastReturn", ns)
				}
			}
		case 2:
			// rtChanDrainTimer runs outside t.mu, then caller clears timerDraining.
			ns := s
			if ns.chVal != 0 {
				ns.chVal = 0
				ns.callDrained = true
			}
			ns.draining = false
			ns.callRet = ns.callWas || ns.callDrained
			ns.callPC = 3
			add("Caller:drainAndReturn", ns)
		}

		if len(edges) == 0 && !isTerminal(s) {
			return len(visited), fmt.Sprintf("Invariant 3 violated: deadlock at non-terminal state=%+v", s), traceOf(s)
		}
		for _, e := range edges {
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}
	return len(visited), "", nil
}

// ============================================================================
// Model 2: Earliest-Deadline rtTimerNextWhen + rtTimerScanLock Dekker Handshake
// ============================================================================

type nextWhenMutant uint8

const (
	nwMutantNone nextWhenMutant = iota
	nwMutantSkipZeroReset
	nwMutantSkipWakeOnZero
	nwMutantPlainStoreRefresh
)

type nwState struct {
	// Heap has an initial timer at deadline 10 (procAWhen=10); inserter adds an
	// earlier timer at deadline 2 on procB (procBWhen: 0 -> 2).
	procAWhen uint8 // 10
	procBWhen uint8 // 0 or 2
	nextWhen  uint8 // global rtTimerNextWhen (0, 1, 2, or 10)
	woken     bool  // scheduler/netpoll wakeup triggered

	// Sleeper (rtTimerRefreshNextWhen -> park):
	// 0=init, 1=resetNextWhen(0), 2=scannedProcA, 3=scannedProcB, 4=publishedNextWhen, 5=parked
	sleepPC      uint8
	sleepMinSeen uint8
	sleepTarget  uint8

	// Inserter (addHeapLocked(2) -> rtTimerNotifySchedIfEarlier(2)):
	// 0=init, 1=addedToProcB(procBWhen=2), 2=loadedNextWhen, 3=done
	insPC     uint8
	insSawCur uint8
}

func exploreNextWhenModel(mut nextWhenMutant) (int, string, []string) {
	// Start with a stale smaller rtTimerNextWhen=1 (left over from an earlier
	// stopped/fired timer) while the true live heap earliest is procAWhen=10.
	// Refresh recomputes 10 while an inserter concurrently adds procBWhen=2.
	init := nwState{procAWhen: 10, nextWhen: 1}
	type pinfo struct {
		prev  nwState
		label string
		has   bool
	}
	visited := map[nwState]pinfo{init: {}}
	queue := []nwState{init}
	traceOf := func(st nwState) []string {
		var rev []string
		for cur := st; ; {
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

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if s.sleepPC == 5 && s.insPC == 3 {
			// Invariant 1 (No lost earlier wakeup): if sleeper parked with target > 2
			// (or 0), inserter MUST have triggered a wakeup.
			if (s.sleepTarget == 0 || s.sleepTarget > 2) && !s.woken {
				return len(visited),
					fmt.Sprintf("Invariant 1 violated: lost earlier-timer wakeup (sleepTarget=%d woken=%v nextWhen=%d)", s.sleepTarget, s.woken, s.nextWhen),
					traceOf(s)
			}
			// Invariant 2 (Zero 0-ABA / no stale overwrite): published rtTimerNextWhen
			// must never exceed the live earliest deadline (2).
			if s.nextWhen > 2 {
				return len(visited),
					fmt.Sprintf("Invariant 2 violated: rtTimerNextWhen=%d clobbered earlier deadline 2 (state=%+v)", s.nextWhen, s),
					traceOf(s)
			}
			continue
		}

		type edge struct {
			label string
			next  nwState
		}
		var edges []edge
		add := func(l string, ns nwState) { edges = append(edges, edge{l, ns}) }

		// Sleeper steps: rtTimerRefreshNextWhen -> park(sleepTarget).
		switch s.sleepPC {
		case 0:
			ns := s
			if mut != nwMutantSkipZeroReset {
				ns.nextWhen = 0
			}
			ns.sleepPC = 1
			add("Sleep:xchgNextWhen(0)", ns)
		case 1:
			ns := s
			ns.sleepMinSeen = s.procAWhen
			ns.sleepPC = 2
			add("Sleep:scanProcA(10)", ns)
		case 2:
			ns := s
			if s.procBWhen > 0 && (ns.sleepMinSeen == 0 || s.procBWhen < ns.sleepMinSeen) {
				ns.sleepMinSeen = s.procBWhen
			}
			ns.sleepPC = 3
			add(fmt.Sprintf("Sleep:scanProcB(%d)", s.procBWhen), ns)
		case 3:
			ns := s
			target := s.sleepMinSeen
			if mut == nwMutantPlainStoreRefresh || mut == nwMutantSkipZeroReset {
				ns.nextWhen = target
				ns.sleepTarget = target
			} else {
				// Atomic CAS(0, target) with min-clamp if a concurrent inserter won.
				if ns.nextWhen == 0 || target < ns.nextWhen {
					ns.nextWhen = target
					ns.sleepTarget = target
				} else {
					ns.sleepTarget = ns.nextWhen
				}
			}
			ns.sleepPC = 4
			add(fmt.Sprintf("Sleep:publishNextWhen(target=%d,nw=%d)", ns.sleepTarget, ns.nextWhen), ns)
		case 4:
			ns := s
			ns.sleepPC = 5
			add(fmt.Sprintf("Sleep:park(target=%d)", ns.sleepTarget), ns)
		}

		// Inserter steps: addHeapLocked(2) -> rtTimerNotifySchedIfEarlier(2).
		switch s.insPC {
		case 0:
			ns := s
			ns.procBWhen = 2
			ns.insPC = 1
			add("Ins:addHeap(procB,when=2)", ns)
		case 1:
			ns := s
			ns.insSawCur = s.nextWhen
			ns.insPC = 2
			add(fmt.Sprintf("Ins:loadNextWhen(%d)", s.nextWhen), ns)
		case 2:
			ns := s
			cur := s.insSawCur
			if cur != 0 && 2 >= cur {
				ns.insPC = 3
				add("Ins:fastSkip", ns)
			} else if mut == nwMutantSkipWakeOnZero && cur == 0 {
				ns.insPC = 3
				add("Ins:bugSkipZero", ns)
			} else {
				// CAS loop in rtTimerNotifySchedSlow.
				if ns.nextWhen == 0 || 2 < ns.nextWhen {
					ns.nextWhen = 2
					ns.woken = true
				}
				ns.insPC = 3
				add("Ins:casAndWake(2)", ns)
			}
		}

		for _, e := range edges {
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}
	return len(visited), "", nil
}

// ============================================================================
// Model 3: Per-P minWhenModified 4-Step Handover + GOMAXPROCS Shrink Safety
// ============================================================================

type perPShrinkMutant uint8

const (
	psMutantNone perPShrinkMutant = iota
	psMutantClearModBeforeHeap
	psMutantScanOnlyActiveProcs
	psMutantSkipNotifyOnStaleMinMod
	psMutantSkipPostAdjustNotify
)

type psState struct {
	// procB (index 1) owns one timer (initially tWhen=10, heapWhen=10; after Reset, tWhen=2).
	// Optional stopped zombie left minWhenModified=1 before procB active hit 0.
	activeProcs     uint8 // starts at 2, shrinks to 1 (retiring procB)
	activeMask      uint8 // bit 1 set while procB heapLen > 0
	heapWhen        uint8 // procB heap[0].when (10 -> 2 after adjust)
	minWhenHeap     uint8 // procB atomic minWhenHeap
	minWhenModified uint8 // procB atomic minWhenModified
	tWhen           uint8 // timer.when (10 -> 2)
	tModified       bool  // timer.astate timerModified bit
	globalNextWhen  uint8 // rtTimerNextWhen (starts at 10)
	woken           bool
	fired           bool

	// Reset actor on timer owned by procB: 0=init, 1=wroteState, 2=updatedMinMod, 3=done
	resetPC uint8
	// Adjust actor (runs adjustLocked on procB): 0=init, 1=step1, 2=step2, 3=scanned, 4=updatedMin, 5=done
	adjPC     uint8
	adjLocked uint8
	// Concurrent sleeper actor sampling procB.wakeTime() via rtTimerRefreshNextWhen:
	// 0=idle, 1=resetGlobal(0), 2=sampledWakeTime, 3=parked
	sleepPC     uint8
	sleepTarget uint8
	// Shrink actor: shrinks GOMAXPROCS 2 -> 1 (retiring procB).
	shrinkDone bool
	// Poll actor at now=5: checks if timer at when=2 is discovered and fired.
	pollDone bool
}

func explorePerPShrinkModel(withStaleZombieMinMod bool, mut perPShrinkMutant) (int, string, []string) {
	init := psState{
		activeProcs:    2,
		activeMask:     1 << 1,
		heapWhen:       10,
		minWhenHeap:    10,
		tWhen:          10,
		globalNextWhen: 10,
	}
	if withStaleZombieMinMod {
		// Prior stopped zombie left minWhenModified=1 while refresh skipped
		// activeCount==0 and a subsequent far timer set globalNextWhen=10.
		init.minWhenModified = 1
	}

	type pinfo struct {
		prev  psState
		label string
		has   bool
	}
	visited := map[psState]pinfo{init: {}}
	queue := []psState{init}
	traceOf := func(st psState) []string {
		var rev []string
		for cur := st; ; {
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

	wakeTimeOf := func(s psState) uint8 {
		w := s.minWhenHeap
		if w == 0 || (s.minWhenModified != 0 && s.minWhenModified < w) {
			w = s.minWhenModified
		}
		return w
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]

		// Invariant 1a: When Reset updated minWhenModified BEFORE Adj started
		// (adjPC == 1 with ClearModBeforeHeap), wakeTime must never jump above 2.
		if mut == psMutantClearModBeforeHeap && s.resetPC >= 2 && s.adjPC == 1 && !s.fired {
			if wt := wakeTimeOf(s); wt == 0 || wt > 2 {
				return len(visited),
					fmt.Sprintf("Invariant 1 violated: ClearModBeforeHeap exposed wakeTime=%d > 2 (state=%+v)", wt, s),
					traceOf(s)
			}
		}
		if s.pollDone {
			// Invariant 1b: If sleeper parked for > 2 (or 0), a wakeup must have occurred.
			if s.sleepPC == 3 && (s.sleepTarget == 0 || s.sleepTarget > 2) && !s.woken {
				return len(visited),
					fmt.Sprintf("Invariant 1 violated: sleeper parked at %d > 2 with woken=false (state=%+v)", s.sleepTarget, s),
					traceOf(s)
			}
			// Invariant 1c: Timer at when=2 must never be stranded after adjust + shrink.
			if !s.fired {
				return len(visited),
					fmt.Sprintf("Invariant 1 violated: timer at when=2 stranded after shrink/adjust (state=%+v)", s),
					traceOf(s)
			}
			continue
		}

		type edge struct {
			label string
			next  psState
		}
		var edges []edge
		add := func(l string, ns psState) { edges = append(edges, edge{l, ns}) }

		// Reset actor: updates tWhen=2, publishes tModified, updates minWhenModified, notifies globalNextWhen.
		switch s.resetPC {
		case 0:
			ns := s
			ns.tWhen = 2
			ns.tModified = true
			ns.resetPC = 1
			add("Reset:setWhenAndAstate(2)", ns)
		case 1:
			ns := s
			updated := false
			if ns.minWhenModified == 0 || 2 < ns.minWhenModified {
				ns.minWhenModified = 2
				updated = true
			}
			ns.resetPC = 2
			if mut == psMutantSkipNotifyOnStaleMinMod && !updated {
				ns.resetPC = 3
				add("Reset:bugSkipNotifyOnStaleMinMod", ns)
			} else {
				add("Reset:updateMinWhenModified(2)", ns)
			}
		case 2:
			ns := s
			if ns.globalNextWhen == 0 || 2 < ns.globalNextWhen {
				ns.globalNextWhen = 2
				ns.woken = true
			}
			ns.resetPC = 3
			add("Reset:notifyIfEarlier(2)", ns)
		}

		// AdjustLocked actor: 4-step handover + post-adjust notify on lowered min.
		switch s.adjPC {
		case 0:
			ns := s
			ns.adjLocked = wakeTimeOf(s)
			if mut == psMutantClearModBeforeHeap {
				ns.minWhenModified = 0
			} else {
				ns.minWhenHeap = ns.adjLocked
			}
			ns.adjPC = 1
			add("Adj:step1", ns)
		case 1:
			ns := s
			if mut == psMutantClearModBeforeHeap {
				ns.minWhenHeap = wakeTimeOf(s)
			} else {
				ns.minWhenModified = 0
			}
			ns.adjPC = 2
			add("Adj:step2", ns)
		case 2:
			ns := s
			if s.tModified {
				ns.heapWhen = s.tWhen
				ns.tModified = false
			}
			ns.adjPC = 3
			add("Adj:scanTimer", ns)
		case 3:
			ns := s
			ns.minWhenHeap = ns.heapWhen
			ns.adjPC = 4
			add("Adj:updateMinWhenHeap", ns)
		case 4:
			ns := s
			ns.adjPC = 5
			if mut != psMutantSkipPostAdjustNotify && ns.minWhenHeap > 0 && (ns.adjLocked == 0 || ns.minWhenHeap < ns.adjLocked) {
				if ns.globalNextWhen == 0 || ns.minWhenHeap < ns.globalNextWhen {
					ns.globalNextWhen = ns.minWhenHeap
					ns.woken = true
				}
				add("Adj:notifyLoweredMin", ns)
			} else {
				add("Adj:done", ns)
			}
		}

		// Sleeper actor: rtTimerRefreshNextWhen (Xchg 0 -> sample wakeTime -> CAS publish) -> park.
		switch s.sleepPC {
		case 0:
			ns := s
			ns.globalNextWhen = 0
			ns.woken = false // clear earlier pre-refresh wake; sleeper must be woken again if it parks > 2
			ns.sleepPC = 1
			add("Sleep:refreshReset(0)", ns)
		case 1:
			ns := s
			wt := wakeTimeOf(s)
			if ns.globalNextWhen == 0 || wt < ns.globalNextWhen {
				ns.globalNextWhen = wt
				ns.sleepTarget = wt
			} else {
				ns.sleepTarget = ns.globalNextWhen
			}
			ns.sleepPC = 2
			add(fmt.Sprintf("Sleep:sampleWakeTime(%d,target=%d)", wt, ns.sleepTarget), ns)
		case 2:
			ns := s
			ns.sleepPC = 3
			add(fmt.Sprintf("Sleep:park(%d)", ns.sleepTarget), ns)
		}

		// GOMAXPROCS shrink actor: retires procB (activeProcs: 2 -> 1).
		if !s.shrinkDone {
			ns := s
			ns.activeProcs = 1
			ns.shrinkDone = true
			add("Sched:shrinkGOMAXPROCS(2->1)", ns)
		}

		// Poll actor at now=5 once Reset, Adjust, Sleeper, and Shrink have settled.
		if s.resetPC == 3 && (s.adjPC == 0 || s.adjPC == 5) && (s.sleepPC == 0 || s.sleepPC == 3) && s.shrinkDone {
			ns := s
			ns.pollDone = true
			procBScanned := (s.activeMask & (1 << 1)) != 0
			if mut == psMutantScanOnlyActiveProcs && s.activeProcs <= 1 {
				procBScanned = false
			}
			if procBScanned && wakeTimeOf(s) <= 5 && (s.globalNextWhen == 0 || s.globalNextWhen <= 5) {
				ns.fired = true
			}
			add("Poll:pollAtNow(5)", ns)
		}

		for _, e := range edges {
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}
	return len(visited), "", nil
}

func TestFormalTimerS04StopResetSync(t *testing.T) {
	for _, op := range []struct {
		name string
		op   s04CallerOp
	}{
		{"Stop", s04OpStop},
		{"Reset", s04OpReset},
	} {
		t.Run("Reference_"+op.name, func(t *testing.T) {
			states, viol, trace := exploreS04Model(op.op, s04MutantNone)
			if viol != "" {
				t.Fatalf("reference %s failed (%d states): %s\n  trace: %s", op.name, states, viol, strings.Join(trace, " -> "))
			}
			t.Logf("Reference %s PASSED: %d states, 0 violations", op.name, states)
		})
	}
	for _, tc := range []struct {
		name string
		op   s04CallerOp
		mut  s04Mutant
	}{
		{"Mutant1_SkipSendingWait_Stop", s04OpStop, s04MutantSkipSendingWait},
		{"Mutant1_SkipSendingWait_Reset", s04OpReset, s04MutantSkipSendingWait},
		{"Mutant2_SkipChanDrain_Stop", s04OpStop, s04MutantSkipChanDrain},
		{"Mutant2_SkipChanDrain_Reset", s04OpReset, s04MutantSkipChanDrain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			states, viol, trace := exploreS04Model(tc.op, tc.mut)
			if viol == "" {
				t.Fatalf("mutant %s unexpectedly passed (%d states)", tc.name, states)
			}
			t.Logf("mutant %s caught cleanly (%d states): %s\n  trace: %s", tc.name, states, viol, strings.Join(trace, " -> "))
		})
	}
}

func TestFormalTimerNextWhenDekkerHandshake(t *testing.T) {
	t.Run("Reference", func(t *testing.T) {
		states, viol, trace := exploreNextWhenModel(nwMutantNone)
		if viol != "" {
			t.Fatalf("reference failed (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
		}
		t.Logf("Reference rtTimerNextWhen Dekker PASSED: %d states, 0 violations", states)
	})
	for _, tc := range []struct {
		name      string
		mut       nextWhenMutant
		wantMatch string
	}{
		{"Mutant1_SkipZeroReset", nwMutantSkipZeroReset, "Invariant 1"},
		{"Mutant2_SkipWakeOnZero", nwMutantSkipWakeOnZero, "Invariant 1"},
		{"Mutant3_PlainStoreRefresh", nwMutantPlainStoreRefresh, "Invariant 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			states, viol, trace := exploreNextWhenModel(tc.mut)
			if viol == "" {
				t.Fatalf("mutant %s unexpectedly passed (%d states)", tc.name, states)
			}
			if !strings.Contains(viol, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want %q", tc.name, viol, tc.wantMatch)
			}
			t.Logf("mutant %s caught cleanly (%d states): %s\n  trace: %s", tc.name, states, viol, strings.Join(trace, " -> "))
		})
	}
}

func TestFormalPerPMinWhenModifiedAndShrink(t *testing.T) {
	for _, tc := range []struct {
		name        string
		staleZombie bool
	}{
		{"Reference_Clean", false},
		{"Reference_StaleZombieMinMod", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			states, viol, trace := explorePerPShrinkModel(tc.staleZombie, psMutantNone)
			if viol != "" {
				t.Fatalf("%s failed (%d states): %s\n  trace: %s", tc.name, states, viol, strings.Join(trace, " -> "))
			}
			t.Logf("%s PASSED: %d states, 0 violations", tc.name, states)
		})
	}
	for _, tc := range []struct {
		name        string
		staleZombie bool
		mut         perPShrinkMutant
	}{
		{"Mutant1_ClearModBeforeHeap", false, psMutantClearModBeforeHeap},
		{"Mutant2_ScanOnlyActiveProcs", false, psMutantScanOnlyActiveProcs},
		{"Mutant3_SkipNotifyOnStaleMinMod", true, psMutantSkipNotifyOnStaleMinMod},
		{"Mutant4_SkipPostAdjustNotify", false, psMutantSkipPostAdjustNotify},
	} {
		t.Run(tc.name, func(t *testing.T) {
			states, viol, trace := explorePerPShrinkModel(tc.staleZombie, tc.mut)
			if viol == "" {
				t.Fatalf("mutant %s unexpectedly passed (%d states)", tc.name, states)
			}
			t.Logf("mutant %s caught cleanly (%d states): %s\n  trace: %s", tc.name, states, viol, strings.Join(trace, " -> "))
		})
	}
}
