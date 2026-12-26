// Tarjan SCC anti-starvation and livelock checker for the rtMutex x STW
// explicit-state graph defined in stw_mutex_model_test.go.
//
// A naive dead-end detector (out-degree == 0) misses livelock cycles where a
// mutator keeps spinning without yielding to an active STW request (stwReq==1)
// or mutex waiters cycle forever without acquiring. Tarjan SCC detects every
// terminal (bottom/sink) non-progress SCC and every non-trivial STW-blocking
// cycle in O(V + E).
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

func tarjanSCC(adj [][]int) [][]int {
	n := len(adj)
	index := make([]int, n)
	low := make([]int, n)
	onStack := make([]bool, n)
	for i := range n {
		index[i] = -1
	}
	var stack []int
	var sccs [][]int
	nextIdx := 0

	type frame struct {
		v  int
		ei int
	}
	var callStack []frame

	for start := range n {
		if index[start] != -1 {
			continue
		}
		index[start] = nextIdx
		low[start] = nextIdx
		nextIdx++
		stack = append(stack, start)
		onStack[start] = true
		callStack = append(callStack, frame{v: start, ei: 0})

		for len(callStack) > 0 {
			top := &callStack[len(callStack)-1]
			v := top.v
			if top.ei < len(adj[v]) {
				w := adj[v][top.ei]
				top.ei++
				if index[w] == -1 {
					index[w] = nextIdx
					low[w] = nextIdx
					nextIdx++
					stack = append(stack, w)
					onStack[w] = true
					callStack = append(callStack, frame{v: w, ei: 0})
				} else if onStack[w] && index[w] < low[v] {
					low[v] = index[w]
				}
				continue
			}
			callStack = callStack[:len(callStack)-1]
			if len(callStack) > 0 {
				parent := callStack[len(callStack)-1].v
				if low[v] < low[parent] {
					low[parent] = low[v]
				}
			}
			if low[v] == index[v] {
				var comp []int
				for {
					w := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					onStack[w] = false
					comp = append(comp, w)
					if w == v {
						break
					}
				}
				sccs = append(sccs, comp)
			}
		}
	}
	return sccs
}

type sccLivenessReport struct {
	states             int
	terminalBadSCCs    int
	stwCycleSCCs       int
	sampleBadSCCSize   int
	sampleBadDeadEnds  int
	sampleBadSTWActive bool
	sampleTrace        []string
}

type rmSpinState struct {
	base     rmState
	spinStep uint8 // 0=normal, 1=spinCheck, 2=spinPause (mutant-only livelock cycle)
}

func checkRTMutexGraphSCC(mut rmMutant, spinNoSTWYield bool) sccLivenessReport {
	init := rmSpinState{base: rmState{l1Owner: -1, l2Owner: -1}}
	type pinfo struct {
		prev  int
		label string
	}
	idOf := map[rmSpinState]int{init: 0}
	states := []rmSpinState{init}
	parents := []pinfo{{prev: -1}}
	var adj [][]int

	getID := func(ns rmSpinState, from int, label string) int {
		if id, ok := idOf[ns]; ok {
			return id
		}
		id := len(states)
		idOf[ns] = id
		states = append(states, ns)
		parents = append(parents, pinfo{prev: from, label: label})
		return id
	}

	for curID := 0; curID < len(states); curID++ {
		cur := states[curID]
		var nextIDs []int
		if !cur.base.isTerminal() {
			if spinNoSTWYield && cur.spinStep > 0 {
				// Mutant spin loop: stays in rmGo and oscillates 1 <-> 2 without
				// checking stwReq or calling gcSTWPark.
				ns := cur
				lbl := "M0:mutantSpinPause(noSTWCheck)"
				if cur.spinStep == 1 {
					ns.spinStep = 2
				} else {
					ns.spinStep = 1
					lbl = "M0:mutantSpinRetry(noSTWCheck)"
				}
				nextIDs = append(nextIDs, getID(ns, curID, lbl))
				// Peer threads (M1 and collector M2) still progress normally while M0 spins.
				for _, e := range rmNextStates(cur.base, mut) {
					if strings.HasPrefix(e.label, "M0:") {
						continue
					}
					peer := rmSpinState{base: e.next, spinStep: cur.spinStep}
					nextIDs = append(nextIDs, getID(peer, curID, e.label))
				}
			} else {
				for _, e := range rmNextStates(cur.base, mut) {
					if spinNoSTWYield && cur.base.pc[0] == tpSafepoint && cur.base.stwReq && e.label == "M0:gcSTWPark" {
						// Mutant replaces cooperative gcSTWPark with a busy spin loop.
						ns := rmSpinState{base: cur.base, spinStep: 1}
						nextIDs = append(nextIDs, getID(ns, curID, "M0:mutantEnterSpinIgnoringSTW"))
						continue
					}
					nextIDs = append(nextIDs, getID(rmSpinState{base: e.next}, curID, e.label))
				}
			}
		}
		adj = append(adj, nextIDs)
	}

	traceOf := func(id int) []string {
		var rev []string
		for cur := id; cur >= 0 && parents[cur].prev >= 0; cur = parents[cur].prev {
			rev = append(rev, parents[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	sccs := tarjanSCC(adj)
	compOf := make([]int, len(states))
	for cid, comp := range sccs {
		for _, u := range comp {
			compOf[u] = cid
		}
	}

	rep := sccLivenessReport{states: len(states)}
	sampleSet := false
	for cid, comp := range sccs {
		isBottom := true
		hasNonTerminal := false
		hasSelfLoop := false
		deadEnds := 0
		stwActive := false
		for _, u := range comp {
			if !states[u].base.isTerminal() {
				hasNonTerminal = true
			}
			if states[u].base.stwReq && !states[u].base.stwDone {
				stwActive = true
			}
			if len(adj[u]) == 0 {
				deadEnds++
			}
			for _, w := range adj[u] {
				if w == u {
					hasSelfLoop = true
				}
				if compOf[w] != cid {
					isBottom = false
				}
			}
		}
		isBadBottom := isBottom && hasNonTerminal
		isSTWCycle := stwActive && (len(comp) > 1 || hasSelfLoop)
		if isBadBottom {
			rep.terminalBadSCCs++
		}
		if isSTWCycle {
			rep.stwCycleSCCs++
		}
		if (isBadBottom || isSTWCycle) && !sampleSet {
			sampleSet = true
			rep.sampleBadSCCSize = len(comp)
			rep.sampleBadDeadEnds = deadEnds
			rep.sampleBadSTWActive = stwActive
			rep.sampleTrace = traceOf(comp[0])
		}
	}
	return rep
}

func assertRTMutexSCCLiveness(t *testing.T, mut rmMutant) {
	t.Helper()
	rep := checkRTMutexGraphSCC(mut, false)
	if rep.terminalBadSCCs != 0 || rep.stwCycleSCCs != 0 {
		t.Fatalf("Tarjan SCC liveness check failed (%d states, terminalBadSCCs=%d, stwCycleSCCs=%d)\ntrace: %s",
			rep.states, rep.terminalBadSCCs, rep.stwCycleSCCs, strings.Join(rep.sampleTrace, " -> "))
	}
}

// TestFormalModelGroup4_RTMutexSpinNoSTWYieldSCCMutant proves that the Tarjan
// SCC anti-starvation checker catches a mutator spinning without yielding to
// stwReq==1 even though every state in the livelock cycle has out-degree >= 1
// (zero dead-end states).
func TestFormalModelGroup4_RTMutexSpinNoSTWYieldSCCMutant(t *testing.T) {
	rep := checkRTMutexGraphSCC(rmFixedNoNesting, true)
	if rep.terminalBadSCCs == 0 || rep.stwCycleSCCs == 0 {
		t.Fatalf("Tarjan SCC checker failed to catch spin-without-STW-yield mutant (%+v)", rep)
	}
	if rep.sampleBadSCCSize < 2 || rep.sampleBadDeadEnds != 0 || !rep.sampleBadSTWActive {
		t.Fatalf("expected non-trivial livelock SCC with stwReq==1 and 0 dead-ends, got size=%d deadEnds=%d stw=%v",
			rep.sampleBadSCCSize, rep.sampleBadDeadEnds, rep.sampleBadSTWActive)
	}
	t.Logf("Spin-without-STW-yield livelock caught by Tarjan SCC (%d states, badSCCs=%d, stwCycles=%d, sampleSize=%d, deadEnds=%d)\n  trace: %s",
		rep.states, rep.terminalBadSCCs, rep.stwCycleSCCs, rep.sampleBadSCCSize, rep.sampleBadDeadEnds,
		fmt.Sprintf("%s", strings.Join(rep.sampleTrace, " -> ")))
}
