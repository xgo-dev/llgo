// Exhaustive BFS formal models verifying:
//  1. Worker LockOSThread 6-state commit/leave handshake
//     (rtLockedWorkerTryCommit / rtLockedWorkerWake / rtLockedWorkerLeave with
//     Entering/Committing/Parked/Leaving/Woken) against racing wakes for BOTH
//     channel waits (done != nil) AND netpoll waits (done == nil, mParkFutex
//     only), with CAS, counter decrement, and state publication split into
//     separate interleavable steps.
//  2. Main-owned rtMainLockedParkG lifetime across consecutive waits: a
//     delayed old waker from wait #1 can NEVER erase main's registration for
//     wait #2, so a genuine deadlock on wait #2 is always woken and reported.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type workerRaceMutant uint8

const (
	workerRaceFixed workerRaceMutant = iota
	workerRaceMutantEarlyCountBeforeLoop
	workerRaceMutantLeaveNoneBeforeDec
	workerRaceMutantWakeBeforeIncFutex
)

// gp.lockedParked states matching sched_main.go:
// 0=None, 1=Entering, 2=Committing, 3=Parked, 4=Woken, 5=Leaving.
type wrkState struct {
	// Worker M1 (id > 0, activeWorkers == 1) entering rtLockedMParkWaitFlag/Poll.
	// wPC: 0=init, 1=loopTop, 2=entering, 3=committing, 4=postCommitCheck,
	//      5=futexCheck, 6=asleep, 7=leaveCAS, 8=leaveDec, 9=leavePublishNone,
	//      10=done
	wPC           uint8
	wHasP         bool
	lockedParked  uint8
	lockedWorkers int8

	// Main M0 wakes worker via goreadyMode, then enters rtScheduleStepWait
	// deadlock check.
	// mPC: 0=publishEvent, 1=stepA, 2=stepB, 3=wakeDec, 4=wakePublishWoken,
	//      5=osFutexWake, 6=checkDeadlock, 7=done
	mPC           uint8
	hasDoneFlag   bool // true=WaitFlag(done!=nil), false=Netpoll(done==nil)
	done          bool // channel done flag (or netpoll ready predicate)
	futexSeq      uint8
	wSeenSeq      uint8
	wWoken        bool
	falseDeadlock bool
}

func findUnreachable[S comparable](queue, terminals []S, revAdj map[S][]S) (S, bool) {
	canFinish := make(map[S]bool, len(queue))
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
			return st, true
		}
	}
	var zero S
	return zero, false
}

func reverseTrace(rev []string) []string {
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func exploreWorkerLockedRacingWake(mut workerRaceMutant, hasDoneFlag bool) (states int, viol string, trace []string, deadlocked bool) {
	init := wrkState{wHasP: true, hasDoneFlag: hasDoneFlag}
	type pinfo struct {
		prev  wrkState
		label string
		has   bool
	}
	visited := map[wrkState]pinfo{init: {}}
	queue := []wrkState{init}
	revAdj := make(map[wrkState][]wrkState)
	var terminals []wrkState

	traceOf := func(st wrkState) []string {
		var rev []string
		for cur := st; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		return reverseTrace(rev)
	}

	wakeBeforeFutex := mut == workerRaceMutantWakeBeforeIncFutex

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if s.lockedWorkers < 0 {
			return len(visited), fmt.Sprintf("Underflow: rtLockedWorkerMs=%d < 0", s.lockedWorkers), traceOf(s), false
		}
		if s.falseDeadlock {
			return len(visited), fmt.Sprintf("False Deadlock: main crashed while worker ready to resume (wPC=%d done=%v hasDone=%v)", s.wPC, s.done, s.hasDoneFlag), traceOf(s), false
		}
		if s.wPC == 10 && s.mPC == 7 && s.lockedWorkers == 0 && s.lockedParked == 0 {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  wrkState
		}
		var edges []edge
		add := func(l string, ns wrkState) { edges = append(edges, edge{l, ns}) }

		// --- Worker M1 (id > 0) ---
		switch s.wPC {
		case 0:
			ns := s
			ns.wHasP = false
			// For netpoll (done == nil), wSeenSeq (0) was captured under
			// rtPollLock before gp became visible to M0 (netpoll.go:rtPollWait).
			if mut == workerRaceMutantEarlyCountBeforeLoop {
				ns.lockedWorkers++
				ns.lockedParked = 3
				ns.wPC = 1
				add("W1:mutantCountWorkerBeforeReleaseP", ns)
			} else {
				ns.wPC = 1
				add("W1:beginPark(rtLockedMsOnly)+releaseP", ns)
			}
		case 1:
			if s.hasDoneFlag && s.done {
				ns := s
				ns.wPC = 7
				add("W1:sawDoneBeforeLoop->exit", ns)
			} else if mut == workerRaceMutantEarlyCountBeforeLoop {
				ns := s
				if s.hasDoneFlag {
					ns.wSeenSeq = s.futexSeq
				}
				ns.wPC = 5
				add("W1:mutantEnterWait(alreadyCounted)", ns)
			} else {
				ns := s
				if s.hasDoneFlag {
					ns.wSeenSeq = s.futexSeq
				}
				ns.lockedParked = 1 // Entering
				ns.wPC = 2
				add("W1:storeSeq(Entering)", ns)
			}
		case 2: // Entering -> check done/seq then CAS(Entering -> Committing)
			woke := (s.hasDoneFlag && s.done) || s.futexSeq != s.wSeenSeq
			if woke {
				ns := s
				if ns.lockedParked == 1 || ns.lockedParked == 4 {
					ns.lockedParked = 0
				}
				if s.hasDoneFlag {
					ns.wPC = 1
				} else {
					ns.wHasP = true
					ns.wPC = 10
				}
				add("W1:enteringSawDoneOrSeq->abortCommit", ns)
			} else if s.lockedParked == 1 {
				ns := s
				ns.lockedParked = 2 // Committing
				ns.wPC = 3
				add("W1:CAS(Entering->Committing)", ns)
			} else {
				// goreadyMode flipped Entering -> Woken
				ns := s
				ns.lockedParked = 0
				if s.hasDoneFlag {
					ns.wPC = 1
				} else {
					ns.wHasP = true
					ns.wPC = 10
				}
				add("W1:CAS_EnteringFailed(Woken)->abortCommit", ns)
			}
		case 3: // Committing -> increment rtLockedWorkerMs and publish Parked
			ns := s
			ns.lockedWorkers++
			ns.lockedParked = 3 // Parked
			ns.wPC = 4
			add("W1:incLockedWorkers+storeSeq(Parked)", ns)
		case 4: // Post-commit Dekker check
			woke := (s.hasDoneFlag && s.done) || s.futexSeq != s.wSeenSeq
			if woke {
				ns := s
				ns.wPC = 7
				add("W1:postCommitSawDoneOrSeq->leave", ns)
			} else {
				ns := s
				ns.wPC = 5
				add("W1:postCommitClear->futexCheck", ns)
			}
		case 5: // Kernel futex value check before sleep
			if s.futexSeq != s.wSeenSeq {
				ns := s
				ns.wPC = 7
				add("W1:futexEAGAIN->leave", ns)
			} else {
				ns := s
				ns.wPC = 6
				add("W1:futexKernelSleep", ns)
			}
		case 6: // Kernel asleep: ONLY osFutexWake can unblock
			if s.wWoken {
				ns := s
				ns.wWoken = false
				ns.wPC = 7
				add("W1:futexWoken->leave", ns)
			}
		case 7: // rtLockedWorkerLeave step 1: CAS out of Parked / clear Woken
			switch s.lockedParked {
			case 0:
				ns := s
				if ns.done {
					ns.wHasP = true
					ns.wPC = 10
					add("W1:leave(None)+reacquireP->done", ns)
				} else {
					ns.wPC = 1
					add("W1:leave(None)->loop", ns)
				}
			case 3: // Parked
				ns := s
				if mut == workerRaceMutantLeaveNoneBeforeDec {
					// Pre-fix bug: published None BEFORE decrementing rtLockedWorkerMs!
					ns.lockedParked = 0
					ns.wPC = 8
					add("W1:mutantLeaveCAS(Parked->None)_beforeDec", ns)
				} else {
					// Fixed: CAS(Parked -> Leaving) so wakers wait until dec completes!
					ns.lockedParked = 5 // Leaving
					ns.wPC = 8
					add("W1:leaveCAS(Parked->Leaving)", ns)
				}
			case 4: // Woken (waker already finished decrement)
				ns := s
				ns.lockedParked = 0
				if ns.done {
					ns.wHasP = true
					ns.wPC = 10
					add("W1:leaveCAS(Woken->None)+reacquireP->done", ns)
				} else {
					ns.wPC = 1
					add("W1:leaveCAS(Woken->None)->loop", ns)
				}
			case 5: // Leaving (waker is decrementing rtLockedWorkerMs) -> pause
			}
		case 8: // rtLockedWorkerLeave step 2: decrement rtLockedWorkerMs
			ns := s
			ns.lockedWorkers--
			ns.wPC = 9
			add("W1:leaveDec(rtLockedWorkerMs--)", ns)
		case 9: // rtLockedWorkerLeave step 3: publish None (after dec!)
			ns := s
			ns.lockedParked = 0
			if ns.done {
				ns.wHasP = true
				ns.wPC = 10
				add("W1:leaveStoreSeq(None)+reacquireP->done", ns)
			} else {
				ns.wPC = 1
				add("W1:leaveStoreSeq(None)->loop", ns)
			}
		}

		// --- Main M0: publishes wake, runs goreadyMode, then checks deadlock ---
		switch s.mPC {
		case 0:
			ns := s
			ns.done = true
			ns.mPC = 1
			add("M0:publishEvent(done=1)", ns)
		case 1:
			if !wakeBeforeFutex {
				// Fixed: increment mParkFutex BEFORE rtLockedWorkerWake (Dekker!).
				ns := s
				ns.futexSeq = (ns.futexSeq + 1) & 3
				ns.mPC = 2
				add("M0:goready(Xadd_mParkFutex+Fence)", ns)
			} else {
				// Mutant: call rtLockedWorkerWake BEFORE incrementing mParkFutex.
				switch s.lockedParked {
				case 0, 4:
					ns := s
					ns.mPC = 2
					add("M0:mutantWakeBeforeFutex(None/Woken)", ns)
				case 1:
					ns := s
					ns.lockedParked = 4
					ns.mPC = 2
					add("M0:mutantWakeBeforeFutex(Entering->Woken)", ns)
				case 2, 5: // wait out Committing / Leaving
				case 3:
					ns := s
					ns.lockedParked = 5
					ns.mPC = 3
					add("M0:mutantWakeBeforeFutex(Parked->Leaving)", ns)
				}
			}
		case 2:
			if !wakeBeforeFutex {
				// Fixed: rtLockedWorkerWake AFTER mParkFutex increment.
				switch s.lockedParked {
				case 0, 4:
					ns := s
					ns.mPC = 5
					add("M0:rtLockedWorkerWake(None/Woken)", ns)
				case 1:
					ns := s
					ns.lockedParked = 4
					ns.mPC = 5
					add("M0:rtLockedWorkerWake(Entering->Woken)", ns)
				case 2, 5: // wait out Committing / Leaving
				case 3:
					ns := s
					ns.lockedParked = 5 // Leaving
					ns.mPC = 3
					add("M0:rtLockedWorkerWake(Parked->Leaving)", ns)
				}
			} else {
				// Mutant: increment mParkFutex AFTER rtLockedWorkerWake already ran!
				ns := s
				ns.futexSeq = (ns.futexSeq + 1) & 3
				ns.mPC = 5
				add("M0:mutantLateXadd_mParkFutex", ns)
			}
		case 3: // rtLockedWorkerWake step 2: decrement rtLockedWorkerMs
			ns := s
			ns.lockedWorkers--
			ns.mPC = 4
			add("M0:wakeDec(rtLockedWorkerMs--)", ns)
		case 4: // rtLockedWorkerWake step 3: publish Woken
			ns := s
			ns.lockedParked = 4
			if wakeBeforeFutex {
				ns.mPC = 2
			} else {
				ns.mPC = 5
			}
			add("M0:wakeStoreSeq(Woken)", ns)
		case 5: // osFutexWake(&gp.mParkFutex, 1)
			ns := s
			ns.wWoken = true
			ns.mPC = 6
			add("M0:osFutexWake(W1)", ns)
		case 6: // M0 blocks on reply and runs rtScheduleStepWait deadlock check
			if s.lockedWorkers >= 1 && !s.wHasP {
				ns := s
				ns.falseDeadlock = true
				add("M0:FALSE_DEADLOCK_ON_ALREADY_WOKEN_WORKER", ns)
			} else if s.wPC == 10 {
				ns := s
				ns.mPC = 7
				add("M0:workerResumedAndReplied->done", ns)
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

	if st, stuck := findUnreachable(queue, terminals, revAdj); stuck {
		return len(visited), "", traceOf(st), true
	}
	return len(visited), "", nil, false
}

// --- Sub-model: Main-Owned rtMainLockedParkG Across Two Consecutive Waits ---

type regLifetimeState struct {
	// Main performs wait #1 (woken by W1), then wait #2 (genuine deadlock after W2 exits).
	// mPC: 0=regWait1, 1=wait1Done, 2=regWait2, 3=sleepWait2, 4=deadlockDetected
	mPC         uint8
	regPtr      bool  // rtMainLockedParkG == mainG
	w1PC        uint8 // 0=setDone1, 1=delayedClearRegMutant, 2=done
	w2PC        uint8 // 0=running, 1=exitAndNotifyAllIdle
	done1       bool
	mWokenWait2 bool
	futexSeq    uint8
	mWait2Seq   uint8
}

func exploreMainRegLifetime(wakerClearsRegMutant bool) (states int, trace []string, hung bool) {
	init := regLifetimeState{}
	type pinfo struct {
		prev  regLifetimeState
		label string
		has   bool
	}
	visited := map[regLifetimeState]pinfo{init: {}}
	queue := []regLifetimeState{init}
	revAdj := make(map[regLifetimeState][]regLifetimeState)
	var terminals []regLifetimeState

	traceOf := func(st regLifetimeState) []string {
		var rev []string
		for cur := st; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		return reverseTrace(rev)
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if s.mPC == 4 && s.w1PC == 2 && s.w2PC == 1 && !s.regPtr {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  regLifetimeState
		}
		var edges []edge
		add := func(l string, ns regLifetimeState) { edges = append(edges, edge{l, ns}) }

		switch s.mPC {
		case 0:
			ns := s
			ns.regPtr = true
			ns.mPC = 1
			add("M0:beginWait1(reg=mainG)", ns)
		case 1:
			if s.done1 {
				ns := s
				ns.regPtr = false
				ns.mPC = 2
				add("M0:endWait1(reg=nil)", ns)
			}
		case 2:
			ns := s
			ns.regPtr = true
			ns.mWait2Seq = s.futexSeq
			if s.w2PC == 1 {
				ns.regPtr = false
				ns.mPC = 4
				add("M0:beginWait2->immediateDeadlockDetect", ns)
			} else {
				ns.mPC = 3
				add("M0:beginWait2(reg=mainG)+sleep", ns)
			}
		case 3:
			if s.w2PC == 1 && (s.mWokenWait2 || s.futexSeq != s.mWait2Seq) {
				ns := s
				ns.regPtr = false
				ns.mPC = 4
				add("M0:wokeOnWait2->detectGenuineDeadlock", ns)
			}
		}

		// Delayed waker from wait #1.
		switch s.w1PC {
		case 0:
			ns := s
			ns.done1 = true
			ns.futexSeq = (ns.futexSeq + 1) & 3
			if wakerClearsRegMutant {
				ns.w1PC = 1
				add("W1:wakeWait1(done1=1,deferCASClearReg)", ns)
			} else {
				ns.w1PC = 2
				add("W1:wakeWait1(done1=1,neverTouchesReg)", ns)
			}
		case 1:
			ns := s
			ns.regPtr = false
			ns.w1PC = 2
			add("W1:mutantDelayedCAS_ClearsWait2Reg", ns)
		}

		// Worker W2 exits without sending on wait #2's channel.
		if s.w2PC == 0 && s.mPC >= 2 {
			ns := s
			ns.w2PC = 1
			if ns.regPtr {
				ns.futexSeq = (ns.futexSeq + 1) & 3
				ns.mWokenWait2 = true
			}
			add("W2:exitAndNotifyAllIdle", ns)
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	if st, stuck := findUnreachable(queue, terminals, revAdj); stuck {
		return len(visited), traceOf(st), true
	}
	return len(visited), nil, false
}

// TestFormalLockOSThreadWorkerRaceAndRegLifetime verifies the 6-state worker
// locked-park commit/leave handshake for both channel and netpoll waits, plus
// main-owned rtMainLockedParkG lifetime across consecutive waits.
func TestFormalLockOSThreadWorkerRaceAndRegLifetime(t *testing.T) {
	t.Run("WorkerLocked_WaitFlag_Fixed6StateHandshake", func(t *testing.T) {
		states, viol, trace, dl := exploreWorkerLockedRacingWake(workerRaceFixed, true)
		if viol != "" || dl || states < 40 {
			t.Fatalf("fixed WaitFlag worker racing-wake model failed (%d states, viol=%q, dl=%v)\ntrace: %s",
				states, viol, dl, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed worker WaitFlag 6-state handshake PASSED: %d states, 0 false deadlocks, 0 underflows", states)
	})

	t.Run("WorkerLocked_Netpoll_NoDone_Fixed6StateHandshake", func(t *testing.T) {
		states, viol, trace, dl := exploreWorkerLockedRacingWake(workerRaceFixed, false)
		if viol != "" || dl || states < 30 {
			t.Fatalf("fixed Netpoll(done==nil) worker racing-wake model failed (%d states, viol=%q, dl=%v)\ntrace: %s",
				states, viol, dl, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed worker Netpoll(done==nil) 6-state handshake PASSED: %d states, 0 false deadlocks, 0 underflows", states)
	})

	t.Run("Mutant1_EarlyWorkerDeadlockCount_FalseDeadlock", func(t *testing.T) {
		states, viol, trace, _ := exploreWorkerLockedRacingWake(workerRaceMutantEarlyCountBeforeLoop, true)
		if !strings.Contains(viol, "False Deadlock") {
			t.Fatalf("expected false deadlock violation, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant 1 caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("Mutant2_LeavePublishesNoneBeforeDec_FalseDeadlock", func(t *testing.T) {
		states, viol, trace, _ := exploreWorkerLockedRacingWake(workerRaceMutantLeaveNoneBeforeDec, true)
		if !strings.Contains(viol, "False Deadlock") {
			t.Fatalf("expected false deadlock when Leave publishes None before dec, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant 2 caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("Mutant3_NetpollWakeBeforeIncFutex_FalseDeadlock", func(t *testing.T) {
		states, viol, trace, _ := exploreWorkerLockedRacingWake(workerRaceMutantWakeBeforeIncFutex, false)
		if !strings.Contains(viol, "False Deadlock") {
			t.Fatalf("expected false deadlock when goreadyMode calls Wake before Xadd(mParkFutex), got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant 3 caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("MainRegLifetime_FixedMainOwned_SecondWaitDeadlockDetected", func(t *testing.T) {
		states, trace, hung := exploreMainRegLifetime(false)
		if hung || states < 8 {
			t.Fatalf("fixed main-owned rtMainLockedParkG model hung (%d states)\ntrace: %s",
				states, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed main-owned rtMainLockedParkG across consecutive waits PASSED: %d states", states)
	})

	t.Run("Mutant4_DelayedOldWakerClearsWait2Reg_DeadlockHangs", func(t *testing.T) {
		states, trace, hung := exploreMainRegLifetime(true)
		if !hung {
			t.Fatalf("expected delayed-waker CAS mutant to hang wait #2 deadlock (%d states)", states)
		}
		t.Logf("Mutant 4 caught (%d states, wait #2 genuine deadlock hung)\n  trace: %s", states, strings.Join(trace, " -> "))
	})

	t.Run("WorkerTwoConsecutiveWaits_FixedGenerationGuard", func(t *testing.T) {
		states, trace, hung := exploreWorkerTwoWaitGeneration(true)
		if hung || states < 10 {
			t.Fatalf("fixed generation-bound worker wake model hung (%d states)\ntrace: %s",
				states, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed generation-bound worker wake across two waits PASSED: %d states", states)
	})

	t.Run("Mutant5_UngeneratedWakeStripsWait2_DeadlockHangs", func(t *testing.T) {
		states, trace, hung := exploreWorkerTwoWaitGeneration(false)
		if !hung {
			t.Fatalf("expected ungenerated-wake mutant to strip wait #2 and hang genuine deadlock (%d states)", states)
		}
		t.Logf("Mutant 5 caught (%d states, wait #2 genuine deadlock hung)\n  trace: %s", states, strings.Join(trace, " -> "))
	})
}

// --- Sub-model: Two Consecutive Worker Waits x Delayed Wait #1 Waker ---

type workerTwoWaitState struct {
	// Worker runs wait #1 (seq=0), observes done1, starts wait #2 (seq=1,
	// genuine deadlock where nobody ever wakes wait #2).
	// wPC: 0=wait1Done, 1=wait2CommitParked, 2=wait2FutexCheck, 3=wait2Asleep
	wPC           uint8
	lockedState   uint8 // 0=None, 3=Parked, 4=Woken
	lockedGen     uint8 // packed wait generation (seq of committed wait)
	lockedWorkers int8

	// Delayed waker from wait #1 already set done1=true and Xadd(mParkFutex, 1)
	// returning wakeSeq=1, and has not yet run rtLockedWorkerWake + osFutexWake.
	// dPC: 0=pendingWake, 1=pendingFutexWake, 2=done
	dPC     uint8
	wakeSeq uint8 // 1

	// Main checks genuine deadlock once worker is asleep in wait #2.
	// mPC: 0=idle, 1=deadlockDetected
	mPC      uint8
	futexSeq uint8
	w2Seq    uint8
}

func exploreWorkerTwoWaitGeneration(checkGen bool) (states int, trace []string, hung bool) {
	init := workerTwoWaitState{
		wakeSeq:  1,
		futexSeq: 1, // wait #1 waker already incremented mParkFutex 0->1
	}
	type pinfo struct {
		prev  workerTwoWaitState
		label string
		has   bool
	}
	visited := map[workerTwoWaitState]pinfo{init: {}}
	queue := []workerTwoWaitState{init}
	revAdj := make(map[workerTwoWaitState][]workerTwoWaitState)
	var terminals []workerTwoWaitState

	traceOf := func(st workerTwoWaitState) []string {
		var rev []string
		for cur := st; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		return reverseTrace(rev)
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if s.wPC == 3 && s.dPC == 2 && s.mPC == 1 {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  workerTwoWaitState
		}
		var edges []edge
		add := func(l string, ns workerTwoWaitState) { edges = append(edges, edge{l, ns}) }

		switch s.wPC {
		case 0:
			ns := s
			ns.w2Seq = s.futexSeq
			ns.lockedGen = s.futexSeq
			ns.lockedState = 3 // Parked
			ns.lockedWorkers++
			ns.wPC = 1
			add("W1:startWait2(commitParked,gen=1)", ns)
		case 1:
			// Proceed to osFutexWait(&mParkFutex, w2Seq)
			ns := s
			if s.futexSeq == s.w2Seq {
				ns.wPC = 3 // enters kernel sleep (no futex wake pending)
				add("W1:wait2_osFutexWait->asleep", ns)
			}
		case 3:
			// Asleep forever on wait #2's genuinely deadlocked channel.
		}

		// Delayed waker from wait #1 (wakeSeq == 1).
		switch s.dPC {
		case 0:
			ns := s
			if s.lockedState == 3 {
				if checkGen && s.lockedGen >= s.wakeSeq {
					// Fixed: parkGen (1) >= wakeSeq (1) -> ignore wait #2!
					ns.dPC = 1
					add("D1:rtLockedWorkerWake(gen=1>=wakeSeq=1)->ignore", ns)
				} else {
					// Mutant: strips wait #2 from rtLockedWorkerMs!
					ns.lockedState = 4
					ns.lockedWorkers--
					ns.dPC = 1
					add("D1:mutantWakeStripsWait2(decWorkers)", ns)
				}
			} else {
				ns.dPC = 1
				add("D1:rtLockedWorkerWake(None)", ns)
			}
		case 1:
			// Delayed osFutexWake from wait #1 arrives BEFORE W1 enters kernel sleep
			// (wPC < 3), so W1 still goes to sleep with matching futexSeq == w2Seq.
			if s.wPC < 3 {
				ns := s
				ns.dPC = 2
				add("D1:osFutexWake(preSleep,noEffectOnWait2)", ns)
			} else {
				// If D1 wakes W1 while asleep, W1 re-checks and re-commits wait #2.
				ns := s
				ns.dPC = 2
				if ns.lockedState == 3 {
					ns.lockedWorkers--
				}
				ns.lockedState = 0
				ns.wPC = 0
				add("D1:osFutexWake(wakesWait2->reloop)", ns)
			}
		}

		// Main checks genuine deadlock once W1 is asleep and D1 finished.
		if s.mPC == 0 && s.wPC == 3 && s.dPC == 2 && s.lockedWorkers >= 1 {
			ns := s
			ns.mPC = 1
			add("M0:allWorkersParked->detectGenuineDeadlock", ns)
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	if st, stuck := findUnreachable(queue, terminals, revAdj); stuck {
		return len(visited), traceOf(st), true
	}
	return len(visited), nil, false
}
