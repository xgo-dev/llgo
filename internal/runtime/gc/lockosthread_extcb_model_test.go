// Exhaustive BFS model proving single-counter rtRunnableExtCallbacks:
//  1. Active foreign C-to-Go callbacks (executing Go, sleeping in C, or
//     reentering a nested C->Go callback after STW DetachedSTW) never trigger
//     false deadlock while Go workers finish and park.
//  2. Any premature deadlock report while a foreign callback is runnable
//     (not exited and not parked on a Go wait) is ALWAYS rejected as a
//     violation, even in the no-send scenario; genuine deadlock is absorbing
//     and valid ONLY after the callback exits or parks on a Go wait.
//  3. A foreign callback parked on a Go wait deducts 1 from
//     rtRunnableExtCallbacks (allowing genuine deadlock detection when no
//     sender exists). When a worker wakes a parked foreign callback,
//     rtLockedWorkerWake restores rtRunnableExtCallbacks (+1) BEFORE the waking
//     worker can park idle, preventing false deadlock before the callback
//     resumes and wakes main.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type extCbMutant uint8

const (
	extCbFixed extCbMutant = iota
	extCbMutantIgnoreRunnableInDeadlock
	extCbMutantDropCountBetweenCallbacks
	extCbMutantIgnoreParkedExtCallback
	extCbMutantWakeOmitsRestore
)

type extCbModelState struct {
	m0PC             uint8 // 0=parkBegin, 1=checkDeadlock, 2=asleep, 3=done
	w1PC             uint8 // 0=running, 1=wokeExt(stillRunning), 2=parkedIdle
	extPC            uint8 // 0=runningOuterOrInner, 1=sentDone, 2=exited, 3=parkedOnGoWait, 4=wokenResuming
	cbDepth          uint8 // 2 for nested reentry, 1 for outermost, 0 exited
	runnableExt      int8  // single atomic counter rtRunnableExtCallbacks
	done             bool
	futexSeq         uint8
	m0SeenSeq        uint8
	falseDeadlock    bool
	trueDeadlock     bool
	extWillSend      bool
	extParksOnGo     bool
	extWokenByWorker bool
}

func exploreForeignCallbackDeadlock(mut extCbMutant, extWillSend, nestedSTWReentry, extParksOnGo, extWokenByWorker bool) (states int, viol string, trace []string, deadlocked bool) {
	initDepth := uint8(1)
	if nestedSTWReentry {
		initDepth = 2
	}
	init := extCbModelState{
		cbDepth:          initDepth,
		runnableExt:      1,
		extWillSend:      extWillSend,
		extParksOnGo:     extParksOnGo,
		extWokenByWorker: extWokenByWorker,
	}
	type pinfo struct {
		prev  extCbModelState
		label string
		has   bool
	}
	visited := map[extCbModelState]pinfo{init: {}}
	queue := []extCbModelState{init}
	revAdj := make(map[extCbModelState][]extCbModelState)
	var terminals []extCbModelState
	traceOf := func(st extCbModelState) []string {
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
		s := queue[head]
		if s.falseDeadlock {
			return len(visited), fmt.Sprintf("False Deadlock: premature report (extPC=%d w1PC=%d runnableExt=%d depth=%d)", s.extPC, s.w1PC, s.runnableExt, s.cbDepth), traceOf(s), false
		}
		if s.runnableExt < 0 {
			return len(visited), fmt.Sprintf("Counter Underflow: rtRunnableExtCallbacks=%d < 0", s.runnableExt), traceOf(s), false
		}
		if s.trueDeadlock {
			// osExit(2) is immediately absorbing; valid only when no runnable callback remains.
			if s.extPC != 2 && s.extPC != 3 {
				return len(visited), fmt.Sprintf("Invalid Deadlock while callback runnable (extPC=%d)", s.extPC), traceOf(s), false
			}
			if s.extWillSend || s.extWokenByWorker {
				return len(visited), fmt.Sprintf("Invalid Deadlock when wakeup pending (willSend=%v woken=%v)", s.extWillSend, s.extWokenByWorker), traceOf(s), false
			}
			terminals = append(terminals, s)
			continue
		}
		if (s.extWillSend || s.extWokenByWorker) && s.m0PC == 3 && s.w1PC == 2 && s.extPC == 2 && s.runnableExt == 0 {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  extCbModelState
		}
		var edges []edge
		add := func(l string, ns extCbModelState) { edges = append(edges, edge{l, ns}) }

		hasRunnableExt := func(st extCbModelState) bool {
			if mut == extCbMutantIgnoreRunnableInDeadlock {
				return false
			}
			return st.runnableExt > 0
		}

		switch s.m0PC {
		case 0:
			ns := s
			ns.m0SeenSeq = s.futexSeq
			ns.m0PC = 1
			add("M0:rtLockedParkBegin", ns)
		case 1:
			if s.done {
				ns := s
				ns.m0PC = 3
				add("M0:sawDone->done", ns)
			} else if s.futexSeq != s.m0SeenSeq {
				ns := s
				ns.m0SeenSeq = s.futexSeq
				add("M0:seqChanged->recheck", ns)
			} else if s.w1PC == 2 && !hasRunnableExt(s) {
				ns := s
				// Any deadlock report while callback is runnable (or woken) is ALWAYS false deadlock.
				if s.extPC != 2 && s.extPC != 3 {
					ns.falseDeadlock = true
					add("M0:FALSE_DEADLOCK_PREMATURE", ns)
				} else if s.extWillSend || s.extWokenByWorker {
					ns.falseDeadlock = true
					add("M0:FALSE_DEADLOCK_WILLSEND", ns)
				} else {
					ns.trueDeadlock = true
					add("M0:trueDeadlock(osExit2)", ns)
				}
			} else {
				ns := s
				ns.m0PC = 2
				add("M0:futexSleep", ns)
			}
		case 2:
			if s.futexSeq != s.m0SeenSeq {
				ns := s
				ns.m0SeenSeq = s.futexSeq
				ns.m0PC = 1
				add("M0:futexWake", ns)
			}
		}

		// --- Worker W1 ---
		switch s.w1PC {
		case 0:
			if s.extWokenByWorker {
				// W1 wakes parked foreign callback (only after ExtCB parks at extPC==3).
				if s.extPC == 3 {
					ns := s
					ns.w1PC = 1
					ns.extPC = 4
					if mut != extCbMutantWakeOmitsRestore {
						// Fixed rtLockedWorkerWake restores rtRunnableExtCallbacks (+1)
						// BEFORE goreadyMode returns and BEFORE W1 can park idle.
						ns.runnableExt++
						add("W1:goready(ExtCB)+restoreRunnableExt", ns)
					} else {
						// Buggy mutant defers restore until ExtCB resumes after futex wait.
						add("W1:mutantGoready(ExtCB)_noRestore", ns)
					}
				}
			} else {
				ns := s
				ns.w1PC = 2
				if !hasRunnableExt(ns) {
					ns.futexSeq++
				}
				add("W1:parkIdle+notifyIfAllIdle", ns)
			}
		case 1:
			// W1 parks idle after waking ExtCB (possibly BEFORE ExtCB resumes from futex!).
			ns := s
			ns.w1PC = 2
			if !hasRunnableExt(ns) {
				ns.futexSeq++
			}
			add("W1:parkIdleAfterWakeExt+notifyIfAllIdle", ns)
		}

		// --- Foreign Callback ExtCB ---
		switch s.extPC {
		case 0:
			if s.cbDepth == 2 {
				// Persistent pthread returns from callback #1 to C before entering callback #2.
				ns := s
				ns.cbDepth = 1
				if mut == extCbMutantDropCountBetweenCallbacks {
					// Pre-fix bug: dropping rtRunnableExtCallbacks on callback return
					// causes false deadlock during C intervals between callbacks.
					ns.runnableExt--
					if ns.w1PC == 2 && !hasRunnableExt(ns) {
						ns.futexSeq++
					}
					add("ExtCB:mutantReturnToCDropsRunnableCount", ns)
				} else {
					add("ExtCB:returnToCKeepsAttachedRunnableCount", ns)
				}
			} else if s.extParksOnGo {
				ns := s
				ns.extPC = 3
				if mut != extCbMutantIgnoreParkedExtCallback {
					ns.runnableExt--
				}
				if ns.w1PC == 2 && !hasRunnableExt(ns) {
					ns.futexSeq++
				}
				add("ExtCB:rtLockedMParkWaitFlag(decRunnable)+notifyAllIdle", ns)
			} else if s.extWillSend {
				ns := s
				ns.done = true
				ns.futexSeq++
				ns.extPC = 1
				add("ExtCB:sendChan+goreadyMain", ns)
			} else {
				ns := s
				ns.cbDepth = 0
				ns.runnableExt--
				ns.extPC = 2
				if ns.w1PC == 2 && !hasRunnableExt(ns) {
					ns.futexSeq++
				}
				add("ExtCB:outerExitWithoutSend+notifyAllIdle", ns)
			}
		case 4:
			// Woken ExtCB resumes from osFutexWait, sends to main, and moves to outer exit.
			ns := s
			if mut == extCbMutantWakeOmitsRestore {
				ns.runnableExt++
			}
			ns.done = true
			ns.futexSeq++
			ns.extPC = 1
			add("ExtCB:resumedAfterWake->sendChan+goreadyMain", ns)
		case 1:
			ns := s
			ns.cbDepth = 0
			if ns.runnableExt > 0 {
				ns.runnableExt--
			}
			ns.extPC = 2
			add("ExtCB:outerExit", ns)
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}
	canFinish := make(map[extCbModelState]bool, len(visited))
	rqueue := append([]extCbModelState(nil), terminals...)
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
			return len(visited), "", traceOf(st), true
		}
	}
	return len(visited), "", nil, false
}

func runForeignCallbackDeadlockModel(t *testing.T) {
	if n, viol, tr, dl := exploreForeignCallbackDeadlock(extCbFixed, true, false, false, false); viol != "" || dl || n < 10 {
		t.Fatalf("fixed active foreign callback failed (%d states, viol=%q, dl=%v)\ntrace: %s", n, viol, dl, strings.Join(tr, " -> "))
	}
	if n, viol, tr, dl := exploreForeignCallbackDeadlock(extCbFixed, false, false, false, false); viol != "" || dl || n < 10 {
		t.Fatalf("fixed no-send foreign callback exit deadlock failed (%d states, viol=%q, dl=%v)\ntrace: %s", n, viol, dl, strings.Join(tr, " -> "))
	}
	if n, viol, tr, dl := exploreForeignCallbackDeadlock(extCbFixed, true, true, false, false); viol != "" || dl || n < 15 {
		t.Fatalf("fixed persistent two-callback pthread failed (%d states, viol=%q, dl=%v)\ntrace: %s", n, viol, dl, strings.Join(tr, " -> "))
	}
	if n, viol, tr, dl := exploreForeignCallbackDeadlock(extCbFixed, false, false, true, false); viol != "" || dl || n < 10 {
		t.Fatalf("fixed parked foreign callback genuine deadlock failed (%d states, viol=%q, dl=%v)\ntrace: %s", n, viol, dl, strings.Join(tr, " -> "))
	}
	if n, viol, tr, dl := exploreForeignCallbackDeadlock(extCbFixed, false, false, true, true); viol != "" || dl || n < 15 {
		t.Fatalf("fixed worker-wakes-parked-foreign-callback failed (%d states, viol=%q, dl=%v)\ntrace: %s", n, viol, dl, strings.Join(tr, " -> "))
	}
	// Negative mutants (all must fail deterministically):
	if n, viol, _, _ := exploreForeignCallbackDeadlock(extCbMutantIgnoreRunnableInDeadlock, false, false, false, false); !strings.Contains(viol, "False Deadlock") {
		t.Fatalf("expected premature false deadlock in no-send mutant when rtRunnableExtCallbacks omitted (%d states, viol=%q)", n, viol)
	}
	if n, viol, _, _ := exploreForeignCallbackDeadlock(extCbMutantDropCountBetweenCallbacks, true, true, false, false); !strings.Contains(viol, "False Deadlock") {
		t.Fatalf("expected false deadlock when callback #1 return drops runnable count before callback #2 (%d states, viol=%q)", n, viol)
	}
	if n, viol, _, dl := exploreForeignCallbackDeadlock(extCbMutantIgnoreParkedExtCallback, false, false, true, false); !dl {
		t.Fatalf("expected hang when parked foreign callback stays counted as runnable (%d states, viol=%q)", n, viol)
	}
	if n, viol, _, _ := exploreForeignCallbackDeadlock(extCbMutantWakeOmitsRestore, false, false, true, true); !strings.Contains(viol, "False Deadlock") {
		t.Fatalf("expected false deadlock when worker wake omits rtRunnableExtCallbacks restore (%d states, viol=%q)", n, viol)
	}
}
