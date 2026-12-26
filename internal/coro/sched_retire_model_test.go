package coro_test

import "testing"

// TestFormalSchedDynamicGOMAXPROCSRetirementWakeup exhaustively verifies the
// M0-park vs dynamic-GOMAXPROCS worker-retirement handshake in runtime/sched_m.go
// and runtime/sched_loop.go.
//
// Invariant: whenever runnable work exists in the global run queue (globLen > 0)
// and GOMAXPROCS has shrunk to 1 (so worker M1 must retire rather than run work),
// it is impossible to reach a quiescent state where both M0 and M1 are blocked
// in futex wait simultaneously (zero lost wakeups).
func TestFormalSchedDynamicGOMAXPROCSRetirementWakeup(t *testing.T) {
	type m0PC uint8
	const (
		m0Start m0PC = iota
		m0ReadSeq
		m0SetIdle
		m0CheckedWork // observed globLen==0 && activeWorker running
		m0Sleeping    // blocked in osFutexWait(&gMainM.parkFutex, seq, -1)
		m0Awake       // woke up or aborted sleep and can drain globRunq
	)
	type m1PC uint8
	const (
		m1RunningG   m1PC = iota // executing last G before observing GOMAXPROCS==1
		m1Drained                // drained runnable G into globRunq (globLen==1)
		m1Notified               // ran retirement wake hook
		m1RetiredSet             // incremented rtRetiredWorkers and set cState=Idle
		m1PostRetire             // ran post-retire main wake check
		m1Sleeping               // blocked in osFutexWait(&rtRetiredSeq, seq, -1)
	)
	type state struct {
		m0          m0PC
		m1          m1PC
		globLen     uint8 // 0 or 1
		parkSeq     uint8 // gMainM.parkFutex sequence (bounded mod 8)
		m0SavedSeq  uint8
		m0Idle      bool
		m1Retired   bool
		m0WokenFlag bool // osFutexWake(&gMainM.parkFutex) arrived while m0 sleeping
	}

	wakeMain := func(st state) state {
		st.parkSeq = (st.parkSeq + 1) & 7
		if st.m0Idle && st.m0 == m0Sleeping {
			st.m0WokenFlag = true
		}
		return st
	}

	explore := func(wakeMainOnDrainAndRetire bool) (states int, deadlocked bool) {
		init := state{m0: m0Start, m1: m1RunningG}
		visited := map[state]bool{init: true}
		queue := []state{init}

		enqueue := func(next state) {
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}

		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			states++

			if cur.m0 == m0Sleeping && !cur.m0WokenFlag && cur.m1 == m1Sleeping && cur.globLen > 0 {
				return states, true
			}

			// M0 transitions (rtScheduleStepWait while waiting for done flag).
			switch cur.m0 {
			case m0Start:
				next := cur
				next.m0SavedSeq = cur.parkSeq
				next.m0 = m0ReadSeq
				enqueue(next)
			case m0ReadSeq:
				next := cur
				next.m0Idle = true
				next.m0 = m0SetIdle
				enqueue(next)
			case m0SetIdle:
				next := cur
				// M0 only sleeps if globLen == 0 and at least one worker is not retired.
				if cur.globLen == 0 && !cur.m1Retired {
					next.m0 = m0CheckedWork
				} else {
					next.m0Idle = false
					next.m0 = m0Awake
				}
				enqueue(next)
			case m0CheckedWork:
				next := cur
				// Futex compare: sleep iff gMainM.parkFutex == savedSeq.
				if cur.parkSeq == cur.m0SavedSeq {
					next.m0 = m0Sleeping
				} else {
					next.m0Idle = false
					next.m0 = m0Awake
				}
				enqueue(next)
			case m0Sleeping:
				if cur.m0WokenFlag {
					next := cur
					next.m0Idle = false
					next.m0WokenFlag = false
					next.m0 = m0Awake
					enqueue(next)
				}
			}

			// M1 transitions (finishes G, observes mp.id >= rtMaxProcsVal == 1, retires).
			switch cur.m1 {
			case m1RunningG:
				next := cur
				next.globLen = 1
				next.m1 = m1Drained
				enqueue(next)
			case m1Drained:
				next := cur
				if wakeMainOnDrainAndRetire && cur.globLen > 0 {
					next = wakeMain(next)
				}
				next.m1 = m1Notified
				enqueue(next)
			case m1Notified:
				next := cur
				next.m1Retired = true
				next.m1 = m1RetiredSet
				enqueue(next)
			case m1RetiredSet:
				next := cur
				if wakeMainOnDrainAndRetire {
					// All active workers retired -> unconditional rtWakeMainM().
					next = wakeMain(next)
				} else if cur.globLen == 0 {
					// Buggy rtNotifyMainIfAllIdle skipped wake because globLen > 0.
					next = wakeMain(next)
				}
				next.m1 = m1PostRetire
				enqueue(next)
			case m1PostRetire:
				next := cur
				next.m1 = m1Sleeping
				enqueue(next)
			}
		}
		return states, false
	}

	okStates, okDeadlock := explore(true)
	if okDeadlock {
		t.Fatalf("fixed worker-retirement protocol still reached lost-wakeup deadlock (explored %d states)", okStates)
	}
	if okStates < 20 {
		t.Fatalf("unexpectedly small state space: %d", okStates)
	}

	mutStates, mutDeadlock := explore(false)
	if !mutDeadlock {
		t.Fatalf("mutant without rtWakeMainM on retirement/drain unexpectedly passed (%d states)", mutStates)
	}
	t.Logf("BFS verified dynamic GOMAXPROCS worker-retirement wakeup: fixed=%d states (0 deadlocks), mutant caught at %d states", okStates, mutStates)
}
