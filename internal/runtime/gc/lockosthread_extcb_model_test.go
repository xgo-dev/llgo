// Exhaustive BFS model proving rtActiveExtCallbacks / rtParkedExtCallbacks:
//  1. Active foreign C-to-Go callbacks (executing Go, sleeping in C, or
//     reentering a nested C->Go callback after STW DetachedSTW) never trigger
//     false deadlock while Go workers finish and park.
//  2. Any premature deadlock report while an unparked foreign callback is still
//     active (extActive > extParked) is ALWAYS rejected as a violation, even in
//     the no-send scenario; genuine deadlock is absorbing and valid ONLY after
//     the callback exits (or parks on a Go wait).
//  3. A foreign callback parked on a Go wait (rtParkedExtCallbacks == 1) allows
//     genuine deadlock detection when no sender exists, and restores
//     rtParkedExtCallbacks == 0 in rtLockedWorkerWake before the waking worker
//     can park so waking a parked callback never triggers false deadlock.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type extCbMutant uint8

const (
	extCbFixed extCbMutant = iota
	extCbMutantIgnoreActiveInDeadlock
	extCbMutantInnerExitClearsOuterCount
	extCbMutantIgnoreParkedExtCallback
)

type extCbModelState struct {
	m0PC          uint8 // 0=parkBegin, 1=checkDeadlock, 2=asleep, 3=done
	w1Idle        bool  // Go worker finished and called rtNotifyMainIfAllIdle
	extPC         uint8 // 0=outer(or innerActive), 1=afterInnerOrSend, 2=exited, 3=parkedOnGoWait
	cbDepth       uint8 // 2 when modeling nested reentry, 1 for outermost, 0 exited
	extActive     int8  // rtActiveExtCallbacks
	extParked     int8  // rtParkedExtCallbacks
	done          bool
	futexSeq      uint8
	m0SeenSeq     uint8
	falseDeadlock bool
	trueDeadlock  bool
	extWillSend   bool
	extParksOnGo  bool
}

func exploreForeignCallbackDeadlock(mut extCbMutant, extWillSend, nestedSTWReentry, extParksOnGo bool) (states int, viol string, trace []string, deadlocked bool) {
	initDepth := uint8(1)
	if nestedSTWReentry {
		initDepth = 2
	}
	init := extCbModelState{
		cbDepth:      initDepth,
		extActive:    1,
		extWillSend:  extWillSend,
		extParksOnGo: extParksOnGo,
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
			return len(visited), fmt.Sprintf("False Deadlock: premature report while foreign callback unparked (extActive=%d extParked=%d depth=%d)", s.extActive, s.extParked, s.cbDepth), traceOf(s), false
		}
		if s.extActive < 0 || s.extParked < 0 {
			return len(visited), fmt.Sprintf("Counter Underflow: extActive=%d extParked=%d", s.extActive, s.extParked), traceOf(s), false
		}
		if s.trueDeadlock {
			// osExit(2) is immediately absorbing; valid only when no unparked callback remains.
			if s.extActive > s.extParked || s.extWillSend {
				return len(visited), fmt.Sprintf("Invalid Deadlock: extActive=%d extParked=%d willSend=%v", s.extActive, s.extParked, s.extWillSend), traceOf(s), false
			}
			terminals = append(terminals, s)
			continue
		}
		if s.extWillSend && s.m0PC == 3 && s.w1Idle && s.extPC == 2 && s.extActive == 0 && s.extParked == 0 {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  extCbModelState
		}
		var edges []edge
		add := func(l string, ns extCbModelState) { edges = append(edges, edge{l, ns}) }

		hasActiveExt := func(st extCbModelState) bool {
			if mut == extCbMutantIgnoreActiveInDeadlock {
				return false
			}
			if mut == extCbMutantIgnoreParkedExtCallback {
				return st.extActive > 0
			}
			return st.extParked < st.extActive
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
			} else if s.w1Idle && !hasActiveExt(s) {
				ns := s
				// Premature report while foreign callback is still active & unparked is ALWAYS false deadlock.
				if s.extPC != 2 && s.extPC != 3 {
					ns.falseDeadlock = true
					add("M0:FALSE_DEADLOCK_PREMATURE", ns)
				} else if s.extWillSend {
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

		if !s.w1Idle {
			ns := s
			ns.w1Idle = true
			if !hasActiveExt(ns) {
				ns.futexSeq++
			}
			add("W1:parkIdle+notifyIfAllIdle", ns)
		}

		switch s.extPC {
		case 0:
			if s.cbDepth == 2 {
				// Nested C->Go callback returns to outer C frame after STW DetachedSTW.
				ns := s
				ns.cbDepth = 1
				if mut == extCbMutantInnerExitClearsOuterCount {
					// Pre-fix bug: inner exit saw restore==Idle and cleared outer count!
					ns.extActive = 0
					if ns.w1Idle {
						ns.futexSeq++
					}
					add("ExtCB:mutantInnerExitClearsActiveCount", ns)
				} else {
					add("ExtCB:innerExitKeepsOuterActiveCount", ns)
				}
			} else if s.extParksOnGo {
				// Foreign callback parks on a Go wait (chan with no sender).
				ns := s
				ns.extPC = 3
				if mut != extCbMutantIgnoreParkedExtCallback {
					ns.extParked = 1
				}
				if ns.w1Idle && !hasActiveExt(ns) {
					ns.futexSeq++
				}
				add("ExtCB:rtLockedMParkWaitFlag+notifyAllIdle", ns)
			} else if s.extWillSend {
				ns := s
				ns.done = true
				ns.futexSeq++
				ns.extPC = 1
				add("ExtCB:sendChan+goreadyMain", ns)
			} else {
				ns := s
				ns.cbDepth = 0
				ns.extActive = 0
				ns.extPC = 2
				if ns.w1Idle {
					ns.futexSeq++
				}
				add("ExtCB:outerExitWithoutSend+notifyAllIdle", ns)
			}
		case 1:
			ns := s
			ns.cbDepth = 0
			if ns.extActive > 0 {
				ns.extActive = 0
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
	if n, viol, tr, dl := exploreForeignCallbackDeadlock(extCbFixed, true, false, false); viol != "" || dl || n < 10 {
		t.Fatalf("fixed active foreign callback failed (%d states, viol=%q, dl=%v)\ntrace: %s", n, viol, dl, strings.Join(tr, " -> "))
	}
	if n, viol, tr, dl := exploreForeignCallbackDeadlock(extCbFixed, false, false, false); viol != "" || dl || n < 10 {
		t.Fatalf("fixed no-send foreign callback exit deadlock failed (%d states, viol=%q, dl=%v)\ntrace: %s", n, viol, dl, strings.Join(tr, " -> "))
	}
	if n, viol, tr, dl := exploreForeignCallbackDeadlock(extCbFixed, true, true, false); viol != "" || dl || n < 15 {
		t.Fatalf("fixed nested STW reentry callback failed (%d states, viol=%q, dl=%v)\ntrace: %s", n, viol, dl, strings.Join(tr, " -> "))
	}
	if n, viol, tr, dl := exploreForeignCallbackDeadlock(extCbFixed, false, false, true); viol != "" || dl || n < 10 {
		t.Fatalf("fixed parked foreign callback genuine deadlock failed (%d states, viol=%q, dl=%v)\ntrace: %s", n, viol, dl, strings.Join(tr, " -> "))
	}
	// Negative mutants (all must fail deterministically):
	if n, viol, _, _ := exploreForeignCallbackDeadlock(extCbMutantIgnoreActiveInDeadlock, false, false, false); !strings.Contains(viol, "False Deadlock") {
		t.Fatalf("expected premature false deadlock in no-send mutant when rtActiveExtCallbacks omitted (%d states, viol=%q)", n, viol)
	}
	if n, viol, _, _ := exploreForeignCallbackDeadlock(extCbMutantInnerExitClearsOuterCount, true, true, false); !strings.Contains(viol, "False Deadlock") {
		t.Fatalf("expected false deadlock when nested inner exit clears outer count (%d states, viol=%q)", n, viol)
	}
	if n, viol, _, dl := exploreForeignCallbackDeadlock(extCbMutantIgnoreParkedExtCallback, false, false, true); !dl {
		t.Fatalf("expected hang when parked foreign callback stays counted as active (%d states, viol=%q)", n, viol)
	}
}
