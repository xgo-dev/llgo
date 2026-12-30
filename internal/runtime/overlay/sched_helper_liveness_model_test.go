package overlay_test

import (
	"fmt"
	"strings"
	"testing"
)

type livenessEdge[S comparable] struct {
	label string
	next  S
}

type livenessResult struct {
	states         int
	safetyViol     string
	deadlock       bool
	livelock       bool
	maxSTWSteps    int
	counterexample []string
}

// exploreWithLiveness runs exhaustive BFS over the reachable state space from
// init, verifying:
//   - safety invariant at every reachable state
//   - deadlock freedom (100% of reachable states can reach a terminal state)
//   - livelock / starvation freedom via Tarjan SCCs (no non-terminal cycle)
//   - bounded STW quiescence (every stwActive state reaches stwQuiesced within
//     maxSTWBound steps).
func exploreWithLiveness[S comparable](
	init S,
	checkSafety func(S) string,
	isTerminal func(S) bool,
	stwActive func(S) bool,
	stwQuiesced func(S) bool,
	maxSTWBound int,
	nextFn func(S) []livenessEdge[S],
) livenessResult {
	type pinfo struct {
		prev  S
		label string
		has   bool
	}
	visited := map[S]pinfo{init: {}}
	queue := []S{init}
	adj := make(map[S][]S, 256)
	revAdj := make(map[S][]S, 256)
	var terminals []S

	traceOf := func(st S) []string {
		var rev []string
		for cur := st; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if v := checkSafety(cur); v != "" {
			return livenessResult{states: len(visited), safetyViol: v, counterexample: traceOf(cur)}
		}
		if isTerminal(cur) {
			terminals = append(terminals, cur)
			continue
		}
		edges := nextFn(cur)
		outs := make([]S, 0, len(edges))
		for _, e := range edges {
			outs = append(outs, e.next)
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
		adj[cur] = outs
	}

	// 1. Deadlock check: backward BFS from all terminal states.
	canFinish := make(map[S]bool, len(visited))
	rqueue := append([]S(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		for _, prev := range revAdj[rqueue[head]] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return livenessResult{states: len(visited), deadlock: true, counterexample: traceOf(st)}
		}
	}

	// 2. Livelock / starvation cycle check via Tarjan SCC.
	index := 0
	idxMap := make(map[S]int, len(visited))
	lowMap := make(map[S]int, len(visited))
	onStack := make(map[S]bool, len(visited))
	var stack []S
	var cycleNode S
	foundCycle := false

	var strongConnect func(v S)
	strongConnect = func(v S) {
		index++
		idxMap[v] = index
		lowMap[v] = index
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range adj[v] {
			if idxMap[w] == 0 {
				strongConnect(w)
				if lowMap[w] < lowMap[v] {
					lowMap[v] = lowMap[w]
				}
			} else if onStack[w] {
				if idxMap[w] < lowMap[v] {
					lowMap[v] = idxMap[w]
				}
			}
		}
		if lowMap[v] == idxMap[v] {
			var scc []S
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				scc = append(scc, w)
				if w == v {
					break
				}
			}
			if !foundCycle {
				isCycle := len(scc) > 1
				if !isCycle && len(scc) == 1 {
					for _, nxt := range adj[scc[0]] {
						if nxt == scc[0] {
							isCycle = true
							break
						}
					}
				}
				if isCycle {
					foundCycle = true
					cycleNode = scc[0]
				}
			}
		}
	}
	for _, st := range queue {
		if idxMap[st] == 0 {
			strongConnect(st)
		}
	}
	if foundCycle {
		return livenessResult{states: len(visited), livelock: true, counterexample: traceOf(cycleNode)}
	}

	// 3. Bounded STW quiescence check.
	maxSTW := 0
	if stwActive != nil && stwQuiesced != nil {
		dist := make(map[S]int, len(visited))
		var sq []S
		for _, st := range queue {
			if stwQuiesced(st) {
				dist[st] = 0
				sq = append(sq, st)
			}
		}
		for head := 0; head < len(sq); head++ {
			cur := sq[head]
			d := dist[cur]
			for _, prev := range revAdj[cur] {
				if !stwActive(prev) {
					continue
				}
				if _, ok := dist[prev]; !ok {
					dist[prev] = d + 1
					sq = append(sq, prev)
				}
			}
		}
		for _, st := range queue {
			if !stwActive(st) {
				continue
			}
			d, ok := dist[st]
			if !ok {
				return livenessResult{
					states:         len(visited),
					safetyViol:     "STW Quiescence Liveness Violation: stwActive state cannot reach stwQuiesced",
					counterexample: traceOf(st),
				}
			}
			if d > maxSTW {
				maxSTW = d
			}
			if maxSTWBound > 0 && d > maxSTWBound {
				return livenessResult{
					states:         len(visited),
					safetyViol:     fmt.Sprintf("STW Quiescence Bound Violation: distance %d > bound %d", d, maxSTWBound),
					counterexample: traceOf(st),
				}
			}
		}
	}
	return livenessResult{states: len(visited), maxSTWSteps: maxSTW}
}

// Exhaustive BFS formal verification of untracked external helper threads
// interacting with rtRunCoroChain's hop-loop SeqCst netpoll-owner handoff
// (preventing regressions like #3675), runnable-G starvation freedom on
// GOMAXPROCS=1, and bounded STW GC quiescence.

type chainMutant uint8

const (
	chainMutNone chainMutant = iota
	chainMut3675ExtCheckOutsideHopLoop
	chainMut3675RelaxedNetpollOwner
	chainMutHelperHogsProcStarvesG
	chainMutHopLoopIgnoresSTW
)

const (
	chM1Hop0 uint8 = iota
	chM1Hop1CheckExt
	chM1Hop1RunG2
	chM1STWParked
	chM1Done
)

const (
	chExtInit uint8 = iota
	chExtWaitingPoller
	chExtWoken
	chExtReqSTW
	chExtInSTW
	chExtDone
)

type chainLivenessState struct {
	m1PC           uint8
	extPC          uint8
	extWaiters     uint8
	netpollOwner   uint8 // 0=none, 1=M1 (released at hop 0)
	staleOwnerSeen bool  // ARM64 relaxed-load mutant sees stale 1
	extPollerWoken bool
	g1Done         bool
	g2Runnable     bool
	g2Done         bool
	stwRequested   bool
	stwQuiesced    bool
	hogTick        uint8 // toggled in starvation mutant to form a non-terminal SCC
}

func (s chainLivenessState) checkSafety() string {
	if s.stwQuiesced && (s.m1PC == chM1Hop0 || s.m1PC == chM1Hop1CheckExt || s.m1PC == chM1Hop1RunG2) {
		return "STW Safety Violation: M1 running coro hop while STW confirmed quiescent"
	}
	return ""
}

func (s chainLivenessState) isTerminal() bool {
	return s.m1PC == chM1Done && s.extPC == chExtDone && s.g1Done && s.g2Done && !s.stwRequested
}

func chainLivenessNext(s chainLivenessState, mut chainMutant) []livenessEdge[chainLivenessState] {
	var out []livenessEdge[chainLivenessState]
	emit := func(label string, fn func(*chainLivenessState)) {
		ns := s
		fn(&ns)
		out = append(out, livenessEdge[chainLivenessState]{label, ns})
	}

	// --- Worker M1 executing rtRunCoroChain (G1 -> G2) on GOMAXPROCS=1 ---
	switch s.m1PC {
	case chM1Hop0:
		emit("M1:hop0FinishG1->chainG2", func(ns *chainLivenessState) {
			ns.g1Done = true
			ns.g2Runnable = true
			ns.netpollOwner = 0
			if mut == chainMut3675RelaxedNetpollOwner {
				ns.staleOwnerSeen = true
			}
			if mut == chainMut3675ExtCheckOutsideHopLoop {
				ns.m1PC = chM1Hop1RunG2
			} else {
				ns.m1PC = chM1Hop1CheckExt
			}
		})

	case chM1Hop1CheckExt:
		if s.stwRequested && mut != chainMutHopLoopIgnoresSTW {
			emit("M1:hopLoopSTWPark", func(ns *chainLivenessState) {
				ns.m1PC = chM1STWParked
			})
			break
		}
		if s.extWaiters > 0 {
			emit("M1:hopLoopSeqCstCheckExt->rtWakeExtPoller", func(ns *chainLivenessState) {
				owner := ns.netpollOwner
				if mut == chainMut3675RelaxedNetpollOwner && ns.staleOwnerSeen {
					owner = 1
				}
				if owner == 0 {
					ns.extPollerWoken = true
				}
				ns.m1PC = chM1Hop1RunG2
			})
		} else {
			emit("M1:hopLoopNoExtYet->runG2", func(ns *chainLivenessState) {
				ns.m1PC = chM1Hop1RunG2
			})
		}

	case chM1Hop1RunG2:
		if s.stwRequested {
			if mut == chainMutHopLoopIgnoresSTW {
				emit("M1:mutantSpinIgnoringSTW", func(ns *chainLivenessState) {
					ns.hogTick ^= 1
				})
				break
			}
			emit("M1:preemptG2ForSTW", func(ns *chainLivenessState) {
				ns.m1PC = chM1STWParked
			})
			break
		}
		if mut == chainMutHelperHogsProcStarvesG && s.extPC == chExtWoken {
			break
		}
		emit("M1:runG2ToCompletion", func(ns *chainLivenessState) {
			ns.g2Runnable = false
			ns.g2Done = true
			ns.m1PC = chM1Done
		})

	case chM1STWParked:
		if !s.stwRequested {
			emit("M1:resumeFromSTW->runG2", func(ns *chainLivenessState) {
				ns.m1PC = chM1Hop1RunG2
			})
		}
	}

	// --- Untracked External Helper Thread (foreign timer / C callback + STW) ---
	switch s.extPC {
	case chExtInit:
		if s.m1PC == chM1Hop0 || s.m1PC == chM1Hop1CheckExt || s.m1PC == chM1Hop1RunG2 || s.m1PC == chM1Done {
			emit("ExtHelper:enterForeignWait(rtExtWaiters=1)", func(ns *chainLivenessState) {
				ns.extWaiters = 1
				ns.extPC = chExtWaitingPoller
				if ns.netpollOwner == 0 && (ns.m1PC == chM1Hop1RunG2 || ns.m1PC == chM1Done) {
					ns.extPollerWoken = true
				}
			})
		}

	case chExtWaitingPoller:
		if s.extPollerWoken {
			emit("ExtHelper:wokenByExtPoller", func(ns *chainLivenessState) {
				ns.extWaiters = 0
				ns.extPC = chExtWoken
			})
		}

	case chExtWoken:
		if mut == chainMutHelperHogsProcStarvesG && !s.g2Done {
			// Non-deterministic unbounded starvation loop: helper can keep
			// re-hogging procA forever (preventing G2 from running), even though
			// an exit path exists, so Tarjan SCC catches it strictly as livelock.
			emit("ExtHelper:mutantHogProcStarvingG2", func(ns *chainLivenessState) {
				ns.hogTick ^= 1
			})
		}
		emit("ExtHelper:triggerSTW", func(ns *chainLivenessState) {
			ns.stwRequested = true
			ns.extPC = chExtReqSTW
		})

	case chExtReqSTW:
		if s.m1PC == chM1STWParked || s.m1PC == chM1Done {
			emit("ExtHelper:stwQuiescent", func(ns *chainLivenessState) {
				ns.stwQuiesced = true
				ns.extPC = chExtInSTW
			})
		}

	case chExtInSTW:
		emit("ExtHelper:releaseSTW->done", func(ns *chainLivenessState) {
			ns.stwRequested = false
			ns.stwQuiesced = false
			ns.extPC = chExtDone
		})
	}

	return out
}

func runChainLivenessModel(mut chainMutant) livenessResult {
	init := chainLivenessState{
		m1PC:         chM1Hop0,
		extPC:        chExtInit,
		netpollOwner: 1,
	}
	return exploreWithLiveness(
		init,
		chainLivenessState.checkSafety,
		chainLivenessState.isTerminal,
		func(s chainLivenessState) bool { return s.stwRequested && !s.stwQuiesced },
		func(s chainLivenessState) bool { return s.stwQuiesced },
		6,
		func(s chainLivenessState) []livenessEdge[chainLivenessState] { return chainLivenessNext(s, mut) },
	)
}

func TestFormalUntrackedHelperAndRunChainLivenessModel(t *testing.T) {
	t.Parallel()

	res := runChainLivenessModel(chainMutNone)
	if res.safetyViol != "" || res.deadlock || res.livelock {
		t.Fatalf("clean chain+helper liveness model failed: safety=%q dl=%v ll=%v trace=%s",
			res.safetyViol, res.deadlock, res.livelock, strings.Join(res.counterexample, " -> "))
	}
	t.Logf("Model 2 (UntrackedHelper + rtRunCoroChain + STW Liveness): %d states, 0 violations, 0 deadlocks, 0 livelocks, maxSTWQuiesceDist=%d",
		res.states, res.maxSTWSteps)

	mutants := []struct {
		name string
		mut  chainMutant
		want string
	}{
		{"Mutant_3675_RunChainExtCheckOutsideHopLoop", chainMut3675ExtCheckOutsideHopLoop, "deadlock"},
		{"Mutant_3675_RelaxedNetpollOwnerVisibility", chainMut3675RelaxedNetpollOwner, "deadlock"},
		{"Mutant_HelperHogsProcStarvesRunnableG", chainMutHelperHogsProcStarvesG, "livelock"},
		{"Mutant_HopLoopIgnoresSTWPreempt", chainMutHopLoopIgnoresSTW, "livelock"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mres := runChainLivenessModel(tc.mut)
			caught := mres.safetyViol != "" || mres.deadlock || mres.livelock
			if !caught {
				t.Fatalf("mutant %s escaped detection (%d states)", tc.name, mres.states)
			}
			if tc.want == "deadlock" && !mres.deadlock {
				t.Fatalf("mutant %s expected deadlock, got safety=%q ll=%v", tc.name, mres.safetyViol, mres.livelock)
			}
			if tc.want == "livelock" && !mres.livelock {
				if tc.mut == chainMutHelperHogsProcStarvesG {
					t.Fatalf("mutant %s expected strict Tarjan SCC livelock, got dl=%v safety=%q", tc.name, mres.deadlock, mres.safetyViol)
				}
				if !mres.deadlock {
					t.Fatalf("mutant %s expected livelock/deadlock, got safety=%q", tc.name, mres.safetyViol)
				}
			}
			t.Logf("mutant %s caught (%d states): dl=%v ll=%v safety=%q trace=%s",
				tc.name, mres.states, mres.deadlock, mres.livelock, mres.safetyViol, strings.Join(mres.counterexample, " -> "))
		})
	}
}
