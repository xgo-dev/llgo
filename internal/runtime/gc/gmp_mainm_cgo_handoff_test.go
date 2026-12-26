// Exhaustive BFS extension to the GMP syscall handoff model verifying that
// mainG waiting on a fast goroutine (gFast) is NEVER trapped behind a child
// goroutine (gSlowC) entering blocking C (cUsleep) on gMainM.
//
// Models a single-P scheduler (gMainM, workerA, workerB, lazy sysmon, mainG,
// gFast, and gSlowC whose cUsleep does not return before mainG completes):
//  1. Fixed_SkipMainStepHandoff (current dev production mechanism in
//     sched_loop.go): mainG is stack-pinned (rtCanSuspend is false for
//     isMain && !isCoro), so gMainM releases the single P and parks in
//     mCStateIdle without stepping child goroutines on top of mainG's OS
//     stack; workers run gSlowC/gFast with sysmon P retake.
//  2. DesignModel_StacklessMainGWithSysmonRetake (stackless mainG coroutine
//     design model, not active on current dev where mainG is stack-pinned):
//     verifies that if mainG can suspend off gMainM's OS stack and run on
//     workers, gMainM stepping gSlowC into cUsleep still allows sysmon P
//     retake + workerA to finish gFast and mainG while gMainM stays in cUsleep.
//  3. Negative mutant (DirectStepBlockingCOnPinnedMainM): gMainM steps gSlowC
//     directly on top of stack-pinned mainG without skipMainStep -> mainG is
//     trapped underneath cUsleep even after sysmon retakes the P and workerA
//     finishes gFast.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type mainCMMode uint8

const (
	mainModeSkipMainStep mainCMMode = iota
	mainModeStacklessMainG
	mainModeMutantDirectStepPinned
)

type mainGStatus uint8

const (
	mgInit mainGStatus = iota
	mgWaitingFast
	mgRunnable
	mgDone
)

type childCStatus uint8

const (
	ccQueued childCStatus = iota
	ccInC
	ccDone
)

type gmCMState uint8

const (
	gmCGo gmCMState = iota
	gmCIdle
	gmCInC
	gmCDetached
)

type gmCState struct {
	mainG   mainGStatus
	gSlowC  childCStatus
	gFast   childCStatus
	mState  [3]gmCMState // 0=gMainM, 1=workerA, 2=workerB
	mHasP   [3]bool      // independent per-M P ownership flags for mutual-exclusion checks
	mWoken  [3]bool
	pOwner  int8 // -1=free, 0=gMainM, 1=workerA, 2=workerB
	mainPin bool // true while mainG's stack frame is pinned underneath gMainM
}

func (s gmCState) isTerminal() bool {
	return s.mainG == mgDone && s.gFast == ccDone
}

func (s gmCState) checkSafety() string {
	if s.pOwner < -1 || s.pOwner > 2 {
		return fmt.Sprintf("Invariant 1 (P Owner Range): invalid pOwner=%d", s.pOwner)
	}
	owners := 0
	for i := range 3 {
		if s.mHasP[i] {
			owners++
			if s.mState[i] == gmCIdle || s.mState[i] == gmCDetached {
				return fmt.Sprintf("Invariant 1 (P Ownership): idle/detached M%d still owns P", i)
			}
		}
		if s.mHasP[i] != (s.pOwner == int8(i)) {
			return fmt.Sprintf("Invariant 1 (P Ownership Consistency): mHasP[%d]=%v disagrees with pOwner=%d", i, s.mHasP[i], s.pOwner)
		}
	}
	if owners > 1 {
		return fmt.Sprintf("Invariant 1 (P Mutual Exclusion): %d Ms simultaneously claim P (%v)", owners, s.mHasP)
	}
	return ""
}

type gmCEdge struct {
	label string
	next  gmCState
}

func gmCNextStates(s gmCState, mode mainCMMode) []gmCEdge {
	var out []gmCEdge
	add := func(label string, ns gmCState) {
		out = append(out, gmCEdge{label: label, next: ns})
	}

	hasWorkerRunnable := func(st gmCState) bool {
		if st.gFast == ccQueued || st.gSlowC == ccQueued {
			return true
		}
		return mode == mainModeStacklessMainG && st.mainG == mgRunnable
	}

	wakeOneIdleWorker := func(ns *gmCState) {
		for w := 1; w <= 2; w++ {
			if ns.mState[w] == gmCIdle && !ns.mWoken[w] {
				ns.mWoken[w] = true
				return
			}
		}
	}

	// --- gMainM (M0) ---
	if s.mainG == mgInit && s.pOwner == 0 && s.mState[0] == gmCGo {
		ns := s
		ns.mainG = mgWaitingFast
		if mode == mainModeSkipMainStep {
			// Production skipMainStep: release P, wake worker, park gMainM.
			ns.mHasP[0] = false
			ns.pOwner = -1
			ns.mState[0] = gmCIdle
			ns.mWoken[0] = false
			wakeOneIdleWorker(&ns)
			add("gMainM:waitFast->skipMainStep_releaseP+park", ns)
		} else if mode == mainModeStacklessMainG {
			// Stackless mainG suspends off gMainM's OS stack.
			ns.mainPin = false
			add("gMainM:mainGSuspend(stackless)", ns)
		} else {
			// Negative mutant: mainG stays pinned on gMainM stack while gMainM steps children.
			add("gMainM:mutantWaitFast_keepStackPinned", ns)
		}
	}

	// gMainM running a goroutine when holding P in gmCGo (stackless or mutant).
	if s.pOwner == 0 && s.mState[0] == gmCGo && s.mainG != mgInit {
		if s.mainG == mgRunnable {
			ns := s
			ns.mainG = mgDone
			add("gMainM:resumeMainG->done", ns)
		}
		if mode != mainModeSkipMainStep {
			if s.gSlowC == ccQueued {
				ns := s
				ns.gSlowC = ccInC
				ns.mState[0] = gmCInC // enters blocking cUsleep
				add("gMainM:stepChild(gSlowC)->cUsleep(inC)", ns)
			}
			if s.gFast == ccQueued {
				ns := s
				ns.gFast = ccDone
				ns.mainG = mgRunnable
				add("gMainM:stepChild(gFast)->readyMainG", ns)
			}
		}
	}

	// gMainM waking from idle to reacquire P when mainG is runnable.
	if s.mState[0] == gmCIdle && s.pOwner == -1 && (s.mWoken[0] || s.mainG == mgRunnable) {
		ns := s
		ns.mState[0] = gmCGo
		ns.mWoken[0] = false
		ns.mHasP[0] = true
		ns.pOwner = 0
		add("gMainM:wake+reacquireP", ns)
	}

	// --- Workers (M1, M2) ---
	for w := 1; w <= 2; w++ {
		wName := "workerA"
		if w == 2 {
			wName = "workerB"
		}
		if s.mState[w] == gmCIdle && s.mWoken[w] && s.pOwner == -1 {
			ns := s
			ns.mState[w] = gmCGo
			ns.mWoken[w] = false
			ns.mHasP[w] = true
			ns.pOwner = int8(w)
			add(wName+":acquireP", ns)
			continue
		}
		if s.pOwner == int8(w) && s.mState[w] == gmCGo {
			if s.gSlowC == ccQueued {
				ns := s
				ns.gSlowC = ccInC
				ns.mState[w] = gmCInC // child enters blocking cUsleep
				add(wName+":runChild(gSlowC)->cUsleep(inC)", ns)
			}
			if s.gFast == ccQueued {
				ns := s
				ns.gFast = ccDone
				ns.mainG = mgRunnable
				if ns.mState[0] == gmCIdle {
					ns.mWoken[0] = true
				}
				add(wName+":runChild(gFast)->readyMainG", ns)
			}
			if mode == mainModeStacklessMainG && s.mainG == mgRunnable && !s.mainPin {
				ns := s
				ns.mainG = mgDone
				add(wName+":resumeStacklessMainG->done", ns)
			}
			// Release P when mainG needs gMainM (pinned) or no worker-runnable work remains.
			if !hasWorkerRunnable(s) || (s.mainG == mgRunnable && s.mainPin) {
				ns := s
				ns.mHasP[w] = false
				ns.pOwner = -1
				ns.mState[w] = gmCIdle
				if ns.mainG == mgRunnable && ns.mState[0] == gmCIdle {
					ns.mWoken[0] = true
				}
				add(wName+":releaseP->idle", ns)
			}
		}
	}

	// --- Lazy sysmon P retake from any M blocked in cUsleep (gmCInC) ---
	if s.pOwner >= 0 && s.mState[s.pOwner] == gmCInC {
		needProgress := hasWorkerRunnable(s) || (s.mainG == mgRunnable && s.mState[0] == gmCIdle)
		if needProgress {
			holder := s.pOwner
			ns := s
			ns.mState[holder] = gmCDetached
			ns.mHasP[holder] = false
			ns.pOwner = -1
			if hasWorkerRunnable(ns) {
				wakeOneIdleWorker(&ns)
			}
			if ns.mainG == mgRunnable && ns.mState[0] == gmCIdle {
				ns.mWoken[0] = true
			}
			add(fmt.Sprintf("sysmon:retakeP(M%d_inC->detached)+wake", holder), ns)
		}
	}

	return out
}

type gmCReport struct {
	states         int
	violation      string
	violationTrace []string
	trappedState   *gmCState
	trappedTrace   []string
}

func exploreMainMChildBlockingC(mode mainCMMode) gmCReport {
	init := gmCState{
		mainG:   mgInit,
		gSlowC:  ccQueued,
		gFast:   ccQueued,
		mState:  [3]gmCMState{gmCGo, gmCIdle, gmCIdle},
		mHasP:   [3]bool{true, false, false},
		pOwner:  0,
		mainPin: true,
	}
	type pinfo struct {
		prev  gmCState
		label string
		has   bool
	}
	visited := map[gmCState]pinfo{init: {}}
	queue := []gmCState{init}
	revAdj := make(map[gmCState][]gmCState)
	var terminals []gmCState

	traceOf := func(target gmCState) []string {
		var rev []string
		for cur := target; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if viol := cur.checkSafety(); viol != "" {
			return gmCReport{states: len(visited), violation: viol, violationTrace: traceOf(cur)}
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range gmCNextStates(cur, mode) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[gmCState]bool, len(visited))
	rqueue := append([]gmCState(nil), terminals...)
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
			cp := st
			return gmCReport{states: len(visited), trappedState: &cp, trappedTrace: traceOf(st)}
		}
	}
	return gmCReport{states: len(visited)}
}

func runGMPMainMChildBlockingCModel(t *testing.T) {
	t.Run("Fixed_SkipMainStepHandoff", func(t *testing.T) {
		rep := exploreMainMChildBlockingC(mainModeSkipMainStep)
		if rep.violation != "" || rep.trappedState != nil || rep.states < 8 {
			t.Fatalf("skipMainStep handoff failed (%d states, viol=%q, trapped=%v)\ntrace: %s",
				rep.states, rep.violation, rep.trappedState, strings.Join(append(rep.violationTrace, rep.trappedTrace...), " -> "))
		}
		t.Logf("Fixed_SkipMainStepHandoff PASSED: %d states, 0 violations, mainG never trapped by child cUsleep", rep.states)
	})

	t.Run("DesignModel_StacklessMainGWithSysmonRetake", func(t *testing.T) {
		rep := exploreMainMChildBlockingC(mainModeStacklessMainG)
		if rep.violation != "" || rep.trappedState != nil || rep.states < 8 {
			t.Fatalf("stackless mainG design model failed (%d states, viol=%q, trapped=%v)\ntrace: %s",
				rep.states, rep.violation, rep.trappedState, strings.Join(append(rep.violationTrace, rep.trappedTrace...), " -> "))
		}
		t.Logf("DesignModel_StacklessMainGWithSysmonRetake PASSED: %d states, 0 violations, mainG completes even while gMainM blocks in cUsleep", rep.states)
	})

	t.Run("Mutant_DirectStepBlockingCOnPinnedMainM_TrapsMainG", func(t *testing.T) {
		rep := exploreMainMChildBlockingC(mainModeMutantDirectStepPinned)
		if rep.trappedState == nil {
			t.Fatalf("mutant unexpectedly finished without trapping mainG (%d states)", rep.states)
		}
		t.Logf("Mutant caught cleanly (%d states, mainG trapped behind gSlowC cUsleep)\n  counterexample: %s",
			rep.states, strings.Join(rep.trappedTrace, " -> "))
	})
}
