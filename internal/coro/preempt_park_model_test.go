package coro_test

import "fmt"

// --- Sub-model C: Idle-worker 0 Hz park (rtNumG > 1) + Dekker wakeup ---
//
// Models a program with a long-lived blocked worker goroutine (rtNumG == 2)
// where runqueues are empty and no M is in rtStepG:
//   - Sysmon parks at 0 Hz even though rtNumG > 1 (quiescence)
//   - Later, mainG unparks the worker (goready) and spawns sibling G2; worker
//     runs a tight loop until G2 finishes.
//   - Dekker ordering between rtSysmonParked=1 / re-check and goready/inStepG
//     guarantees sysmon wakes and preempts the tight loop with zero deadlock.
type preemptBlockedWorkerState struct {
	wState       uint8 // 0=blocked, 1=runnable, 2=runningLoop, 3=done
	g2State      uint8 // 0=notSpawned, 1=runnable, 2=running, 3=done
	inStepG      bool
	runSeq       uint8 // mod 4
	m0Preempt    uint8 // 0=clear, 1=arming, 2=armed
	flag         uint16
	sysmonPC     uint8 // 0=awake, 1=setParked_recheck, 2=parked0Hz
	sysmonWake   bool
	sysmonLast   uint8
	sysmonStall  uint8
	everParked   bool
	mainUnparked bool
}

func exploreBlockedWorkerParkModel(mut preemptMutant) (states int, viol string, trace []string) {
	init := preemptBlockedWorkerState{
		wState:   0, // worker initially blocked on channel (rtNumG == 2)
		g2State:  0,
		runSeq:   1,
		sysmonPC: 0,
	}
	type pinfo struct {
		prev  preemptBlockedWorkerState
		label string
		has   bool
	}
	visited := map[preemptBlockedWorkerState]pinfo{init: {}}
	queue := []preemptBlockedWorkerState{init}
	revAdj := make(map[preemptBlockedWorkerState][]preemptBlockedWorkerState)
	var terminals []preemptBlockedWorkerState

	traceOf := func(st preemptBlockedWorkerState) []string {
		var rev []string
		cur := st
		for visited[cur].has {
			rev = append(rev, visited[cur].label)
			cur = visited[cur].prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	shouldPark := func(s preemptBlockedWorkerState) bool {
		return s.wState != 1 && s.g2State != 1 && !s.inStepG
	}

	clearM0 := func(ns *preemptBlockedWorkerState) {
		if ns.m0Preempt == pmArmed {
			ns.m0Preempt = pmClear
			ns.flag -= pmSchedInc
		}
	}

	isTerm := func(s preemptBlockedWorkerState) bool {
		return s.mainUnparked && s.wState == 3 && s.g2State == 3 && !s.inStepG &&
			s.sysmonPC == 2 && s.flag == 0 && s.m0Preempt == pmClear
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if isTerm(s) {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  preemptBlockedWorkerState
		}
		var edges []edge
		add := func(l string, ns preemptBlockedWorkerState) { edges = append(edges, edge{l, ns}) }

		// Wait until sysmon reaches 0 Hz park while worker is blocked (proving
		// quiescence with rtNumG > 1), then let mainG unpark worker and spawn G2.
		if !s.mainUnparked && s.everParked {
			ns := s
			ns.mainUnparked = true
			ns.wState = 1
			ns.g2State = 1
			if mut != preemptMutMissedWakeOnBlockedWorkerPark && ns.sysmonPC >= 1 {
				ns.sysmonWake = true
			}
			add("M0:goready(W)+spawn(G2)", ns)
		}

		// Scheduler transitions on M0 (GOMAXPROCS=1).
		if !s.inStepG {
			if s.wState == 1 {
				ns := s
				ns.wState = 2
				ns.inStepG = true
				ns.runSeq = (ns.runSeq + 1) & 3
				clearM0(&ns)
				if mut != preemptMutMissedWakeOnBlockedWorkerPark && ns.sysmonPC >= 1 {
					ns.sysmonWake = true
				}
				add("M0:rtStepG(W)", ns)
			}
			if s.g2State == 1 {
				ns := s
				ns.g2State = 2
				ns.inStepG = true
				ns.runSeq = (ns.runSeq + 1) & 3
				clearM0(&ns)
				if mut != preemptMutMissedWakeOnBlockedWorkerPark && ns.sysmonPC >= 1 {
					ns.sysmonWake = true
				}
				add("M0:rtStepG(G2)", ns)
			}
		} else if s.wState == 2 {
			if s.g2State == 3 {
				ns := s
				ns.wState = 3
				ns.inStepG = false
				ns.runSeq = (ns.runSeq + 1) & 3
				clearM0(&ns)
				add("M0:W_exit", ns)
			} else if s.flag != 0 && s.m0Preempt == pmArmed {
				ns := s
				clearM0(&ns)
				ns.wState = 1
				ns.inStepG = false
				ns.runSeq = (ns.runSeq + 1) & 3
				add("M0:W_preemptYield", ns)
			}
		} else if s.g2State == 2 {
			ns := s
			ns.g2State = 3
			ns.inStepG = false
			ns.runSeq = (ns.runSeq + 1) & 3
			clearM0(&ns)
			add("M0:G2_complete", ns)
		}

		// Sysmon transitions with Dekker 0 Hz park on shouldPark().
		switch s.sysmonPC {
		case 0:
			if s.m0Preempt == pmArming {
				ns := s
				ns.flag += pmSchedInc
				ns.m0Preempt = pmArmed
				add("Sysmon:finishArm(M0,+2)", ns)
			} else if shouldPark(s) {
				ns := s
				clearM0(&ns)
				ns.sysmonStall = 0
				ns.sysmonWake = false
				ns.sysmonPC = 1
				add("Sysmon:setParked=1", ns)
			} else if s.inStepG && s.m0Preempt == pmClear {
				if s.sysmonStall == 0 || s.sysmonLast != s.runSeq {
					ns := s
					ns.sysmonLast = s.runSeq
					ns.sysmonStall = 1
					add("Sysmon:observeTick1", ns)
				} else {
					ns := s
					ns.m0Preempt = pmArming
					ns.sysmonStall = 0
					add("Sysmon:beginArm(M0,0->1)", ns)
				}
			}
		case 1:
			ns := s
			if shouldPark(s) && !s.sysmonWake {
				ns.sysmonPC = 2
				ns.everParked = true
				add("Sysmon:dekkerConfirmPark0Hz", ns)
			} else {
				ns.sysmonPC = 0
				ns.sysmonWake = false
				add("Sysmon:dekkerAbortPark", ns)
			}
		case 2:
			if s.sysmonWake {
				ns := s
				ns.sysmonPC = 0
				ns.sysmonWake = false
				add("Sysmon:futexWake", ns)
			}
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[preemptBlockedWorkerState]bool, len(visited))
	rqueue := append([]preemptBlockedWorkerState(nil), terminals...)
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
				fmt.Sprintf("DEADLOCK/MISSED-WAKE on idle-worker 0Hz park (w=%d g2=%d inStepG=%v sysmonPC=%d wake=%v flag=0x%x)",
					st.wState, st.g2State, st.inStepG, st.sysmonPC, st.sysmonWake, st.flag),
				traceOf(st)
		}
	}
	return len(visited), "", nil
}
