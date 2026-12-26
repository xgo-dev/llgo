package coro_test

import "testing"

// TestFormalSchedDynamicGOMAXPROCSRetirementWakeup exhaustively verifies the
// gMainM-park vs dynamic-GOMAXPROCS(2->1) P-retirement handshake in
// runtime/sched_p.go (rtReleasePCommon / rtOnSetGOMAXPROCS), runtime/sched_m.go
// (rtWorkerLoop / rtNotifyMainIfAllIdle), and runtime/sched_loop.go
// (rtScheduleStepWait).
//
// Invariant: whenever runnable work exists on a retired P (id >= GOMAXPROCS)
// after GOMAXPROCS shrinks 2 -> 1 and worker M1 releases that P and parks via
// rtWorkerParkEnter, it is impossible to reach a quiescent state where both
// gMainM (parked on gMainM.parkFutex) and M1 (parked on rtWorkerWakeSeq) are
// blocked in futex wait simultaneously while globLen > 0 (zero lost wakeups).
func TestFormalSchedDynamicGOMAXPROCSRetirementWakeup(t *testing.T) {
	type m0PC uint8
	const (
		m0Start m0PC = iota
		m0ReadSeq
		m0SetIdle
		m0CheckedWork // observed globLen==0 && worker not yet parked
		m0Sleeping    // blocked in osFutexWait(&gMainM.parkFutex, seq, -1)
		m0Awake       // woke up or aborted sleep and can drain globRunq
	)
	type m1PC uint8
	const (
		m1HoldRetiredP  m1PC = iota // holding retired P (id >= GOMAXPROCS=1) with local work
		m1DrainedToGlob             // rtReleasePCommon drained local work -> globRunqPush (globLen=1)
		m1ReleasedPBit              // cleared rtRunningPMask bit and entered no-P path
		m1ParkEnter                 // rtWorkerParkEnter incremented parked worker count
		m1NotifyCheck               // rtNotifyMainIfAllIdle / rtOnSetGOMAXPROCS wake check
		m1Sleeping                  // blocked in osFutexWait(&rtWorkerWakeSeq, seq, -1)
	)
	type state struct {
		m0          m0PC
		m1          m1PC
		globLen     uint8 // 0 or 1
		parkSeq     uint8 // gMainM.parkFutex sequence (bounded mod 8)
		m0SavedSeq  uint8
		m0Idle      bool
		m1Parked    bool
		m0WokenFlag bool // osFutexWake(&gMainM.parkFutex) arrived while m0 sleeping
	}

	wakeMain := func(st state) state {
		st.parkSeq = (st.parkSeq + 1) & 7
		if st.m0Idle && st.m0 == m0Sleeping {
			st.m0WokenFlag = true
		}
		return st
	}

	explore := func(wakeMainOnShrinkAndDrain bool) (states int, deadlocked bool) {
		init := state{m0: m0Start, m1: m1HoldRetiredP}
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

			// gMainM transitions (rtScheduleStepWait while waiting for done flag).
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
				// gMainM sleeps iff globLen == 0 and worker M1 is still active.
				if cur.globLen == 0 && !cur.m1Parked {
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

			// Worker M1 transitions (observes curP.id >= rtNumProcs()==1, drains
			// retired P via rtReleasePCommon, and parks at 0 Hz via rtWorkerParkEnter).
			switch cur.m1 {
			case m1HoldRetiredP:
				next := cur
				next.globLen = 1
				next.m1 = m1DrainedToGlob
				enqueue(next)
			case m1DrainedToGlob:
				next := cur
				if wakeMainOnShrinkAndDrain && cur.globLen > 0 {
					// rtOnSetGOMAXPROCS(prev, 1) + rtWakeP() under GOMAXPROCS=1
					// routes wakeup directly to gMainM via rtWakeMainM().
					next = wakeMain(next)
				}
				next.m1 = m1ReleasedPBit
				enqueue(next)
			case m1ReleasedPBit:
				next := cur
				next.m1Parked = true
				next.m1 = m1ParkEnter
				enqueue(next)
			case m1ParkEnter:
				next := cur
				if wakeMainOnShrinkAndDrain {
					// Worker parked after releasing retired P -> rtWakeMainM()
					// when GOMAXPROCS==1 (via rtOnSetGOMAXPROCS / rtWakeP).
					next = wakeMain(next)
				} else if cur.globLen == 0 {
					// Buggy rtNotifyMainIfAllIdle skips wake because globLen > 0.
					next = wakeMain(next)
				}
				next.m1 = m1NotifyCheck
				enqueue(next)
			case m1NotifyCheck:
				next := cur
				next.m1 = m1Sleeping
				enqueue(next)
			}
		}
		return states, false
	}

	okStates, okDeadlock := explore(true)
	if okDeadlock {
		t.Fatalf("fixed P-retirement protocol still reached lost-wakeup deadlock (explored %d states)", okStates)
	}
	if okStates < 20 {
		t.Fatalf("unexpectedly small state space: %d", okStates)
	}

	mutStates, mutDeadlock := explore(false)
	if !mutDeadlock {
		t.Fatalf("mutant without rtWakeMainM on GOMAXPROCS=1 P-retire/drain unexpectedly passed (%d states)", mutStates)
	}
	t.Logf("BFS verified dynamic GOMAXPROCS P-retire wakeup: fixed=%d states (0 deadlocks), mutant caught at %d states", okStates, mutStates)
}
