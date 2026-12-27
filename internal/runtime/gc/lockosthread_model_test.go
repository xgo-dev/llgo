// Exhaustive BFS formal models verifying LockOSThread synchronous M-parking
// invariants:
//  1. Main LockOSThread + active worker M running child G1 never triggers false
//     deadlock (rtTotalParkedWorkers counts only rtLockedWorkerMs + idleWorkers,
//     excluding gMainM, and deadlock checks require rtRunningPMask == 0), while
//     rtLockedParkBegin/End never underflows rtLockedMs or rtLockedWorkerMs
//     under concurrent goreadyMode, and genuine deadlocks remain detected.
//  2. GOMAXPROCS=1 + LockOSThread on main + pending timer publishes rtLockedMs
//     before releasing P (so rtSpawnWorkerMIfAllowed spawns a replacement M) and
//     keeps sysmon awake when a timer has zero pollers so the timer always fires.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type lockMainMutant uint8

const (
	lockMainFixed lockMainMutant = iota
	lockMainMutantCountMainInParkedWorkers
	lockMainMutantPublishFlagBeforeCountInc
	lockMainMutantWrongFutexOnAllIdle
	lockMainMutantCountForeignThreadAsWorker
)

type lockMainPC uint8

const (
	lmInit lockMainPC = iota
	lmWaitFlagIncCount
	lmWaitFlagSetFlag
	lmWaitFlagCheckDeadlock
	lmWaitFlagFutexCheck
	lmWaitFlagAsleep
	lmWaitFlagLeave
	lmDone
)

type lockW1PC uint8

const (
	lwRunningG1 lockW1PC = iota
	lwReadySetDone
	lwReadyClearFlag
	lwReadyDecCount
	lwReadyWakeFutex
	lwFinishG1
	lwParkedIdle
)

type lockMainState struct {
	m0PC            lockMainPC
	w1PC            lockW1PC
	m0HasP          bool
	w1HasP          bool
	lockedParked    uint8 // 0=none, 1=main
	lockedMs        int8  // signed in model to catch negative underflow immediately
	lockedWorkers   int8
	idleWorkers     int8
	done            bool
	futexSeq        uint8
	m0SeenSeq       uint8
	m0Woken         bool
	mainLockedParkG bool  // rtMainLockedParkG != nil
	foreignPC       uint8 // 0=absent, 1=running, 2=parked via LockOSThread, 3=exited
	falseDeadlock   bool
	trueDeadlock    bool
	g1WillSend      bool
}

func (s lockMainState) checkSafety() string {
	if s.lockedMs < 0 {
		return fmt.Sprintf("Counter Underflow: rtLockedMs=%d < 0", s.lockedMs)
	}
	if s.lockedWorkers < 0 {
		return fmt.Sprintf("Counter Underflow: rtLockedWorkerMs=%d < 0", s.lockedWorkers)
	}
	if s.falseDeadlock {
		return fmt.Sprintf("False Deadlock: main crashed while worker M1 active (w1PC=%d w1HasP=%v done=%v)", s.w1PC, s.w1HasP, s.done)
	}
	return ""
}

func (s lockMainState) isTerminal() bool {
	if s.foreignPC != 0 && s.foreignPC != 3 {
		return false
	}
	if !s.g1WillSend {
		return s.trueDeadlock && s.lockedMs == 0 && s.lockedWorkers == 0 && !s.mainLockedParkG
	}
	return s.m0PC == lmDone && s.w1PC == lwParkedIdle &&
		s.lockedMs == 0 && s.lockedWorkers == 0 && s.lockedParked == 0 && !s.mainLockedParkG
}

func exploreLockMainWorkerModel(mut lockMainMutant, g1WillSend, withForeignLocked bool) (states int, viol string, trace []string, deadlocked bool) {
	init := lockMainState{
		m0PC:       lmInit,
		w1PC:       lwRunningG1,
		m0HasP:     true,
		w1HasP:     true,
		g1WillSend: g1WillSend,
	}
	if withForeignLocked {
		init.foreignPC = 1
	}
	type pinfo struct {
		prev  lockMainState
		label string
		has   bool
	}
	visited := map[lockMainState]pinfo{init: {}}
	queue := []lockMainState{init}
	revAdj := make(map[lockMainState][]lockMainState)
	var terminals []lockMainState

	traceOf := func(st lockMainState) []string {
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
		if v := s.checkSafety(); v != "" {
			return len(visited), v, traceOf(s), false
		}
		if s.isTerminal() {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  lockMainState
		}
		var edges []edge
		add := func(l string, ns lockMainState) { edges = append(edges, edge{l, ns}) }

		// --- gMainM (M0, isMain=true, LockOSThread) ---
		switch s.m0PC {
		case lmInit:
			ns := s
			ns.m0HasP = false
			ns.m0SeenSeq = s.futexSeq
			if mut == lockMainMutantPublishFlagBeforeCountInc {
				// Old buggy order: CAS(lockedParked, 0->1) before Xadd(rtLockedMs, +1).
				ns.lockedParked = 1
				ns.m0PC = lmWaitFlagIncCount
				add("M0:mutantCAS(lockedParked=1)_beforeInc", ns)
			} else {
				// Fixed runtime (rtLockedParkBegin): M0 exclusively owns
				// rtMainLockedParkG and rtLockedMs; gp.lockedParked stays 0
				// because rtLockedWorkerTryCommit skips worker state for M0.
				ns.mainLockedParkG = true
				ns.lockedMs++
				ns.m0PC = lmWaitFlagCheckDeadlock
				add("M0:rtLockedParkBegin(main)", ns)
			}
		case lmWaitFlagIncCount:
			ns := s
			ns.lockedMs++
			ns.m0PC = lmWaitFlagCheckDeadlock
			add("M0:lateIncLockedMs", ns)
		case lmWaitFlagSetFlag:
			ns := s
			ns.lockedParked = 1
			ns.m0PC = lmWaitFlagCheckDeadlock
			add("M0:storeSeq(lockedParked=main)", ns)
		case lmWaitFlagCheckDeadlock:
			if s.done {
				ns := s
				ns.m0PC = lmWaitFlagLeave
				add("M0:sawDone->leave", ns)
				break
			}
			if s.futexSeq != s.m0SeenSeq {
				// Matches sched_p.go: continue with fresh seq while done == 0
				// (M0 retains rtMainLockedParkG and rtLockedMs until rtLockedParkEnd).
				ns := s
				ns.m0SeenSeq = s.futexSeq
				ns.m0PC = lmWaitFlagCheckDeadlock
				add("M0:sawSeqChanged(done==0)->continue", ns)
				break
			}
			// Evaluate deadlock predicate with activeWorkers == 1.
			var totalParked int8
			var runningP bool
			if mut == lockMainMutantCountMainInParkedWorkers {
				// Old dev bug: rtTotalParkedWorkers used rtLockedMs (including gMainM)
				// and did not require rtRunningPMask == 0.
				totalParked = s.idleWorkers + s.lockedMs
				runningP = false
			} else if mut == lockMainMutantCountForeignThreadAsWorker {
				// rtScheduleStepWait (sched_loop.go) checks rtTotalParkedWorkers() >=
				// rtActiveWorkers without checking rtRunningPMask; a foreign callback
				// thread (id == -1) miscounted in rtLockedWorkerMs falsely satisfies it.
				totalParked = s.idleWorkers + s.lockedWorkers
				runningP = false
			} else {
				totalParked = s.idleWorkers + s.lockedWorkers
				runningP = s.m0HasP || s.w1HasP
			}
			if totalParked >= 1 && !runningP {
				ns := s
				if mut == lockMainMutantPublishFlagBeforeCountInc {
					if ns.lockedParked != 0 {
						ns.lockedParked = 0
						ns.lockedMs--
					}
				} else {
					ns.mainLockedParkG = false
					ns.lockedMs--
				}
				if s.g1WillSend {
					ns.falseDeadlock = true
					add("M0:FALSE_DEADLOCK_CRASH", ns)
				} else {
					ns.trueDeadlock = true
					add("M0:trueDeadlockDetected", ns)
				}
			} else {
				ns := s
				ns.m0PC = lmWaitFlagFutexCheck
				add("M0:workersBusy->futexWaitCheck", ns)
			}
		case lmWaitFlagFutexCheck:
			// Kernel futex atomic value check before sleeping: returns EAGAIN
			// if *(&gp.mParkFutex) != seq; otherwise transitions to true sleep.
			if s.futexSeq != s.m0SeenSeq {
				ns := s
				ns.m0Woken = false
				if ns.done {
					ns.m0PC = lmWaitFlagLeave
					add("M0:futexEAGAIN(done=1)->leave", ns)
				} else {
					ns.m0SeenSeq = s.futexSeq
					ns.m0PC = lmWaitFlagCheckDeadlock
					add("M0:futexEAGAIN(recheckDeadlock)", ns)
				}
			} else {
				ns := s
				ns.m0PC = lmWaitFlagAsleep
				add("M0:futexKernelSleep", ns)
			}
		case lmWaitFlagAsleep:
			// Once asleep in osFutexWait(&gp.mParkFutex, ...), ONLY a futex
			// wake on gp.mParkFutex (m0Woken) can unblock M0; s.done alone cannot.
			if s.m0Woken {
				ns := s
				ns.m0Woken = false
				if ns.done {
					ns.m0PC = lmWaitFlagLeave
					add("M0:futexWoke(done=1)->leave", ns)
				} else {
					ns.m0SeenSeq = s.futexSeq
					ns.m0PC = lmWaitFlagCheckDeadlock
					add("M0:futexWoke(recheckDeadlock)", ns)
				}
			}
		case lmWaitFlagLeave:
			ns := s
			if mut == lockMainMutantPublishFlagBeforeCountInc {
				if ns.lockedParked != 0 {
					ns.lockedParked = 0
					ns.lockedMs--
				}
			} else {
				// Fixed rtLockedParkEnd: M0 alone clears rtMainLockedParkG and
				// decrements rtLockedMs.
				ns.mainLockedParkG = false
				ns.lockedMs--
			}
			ns.m0HasP = true
			ns.m0PC = lmDone
			add("M0:rtLockedParkEnd->done", ns)
		}

		// --- Worker M1 (activeWorkers == 1) running child G1 ---
		switch s.w1PC {
		case lwRunningG1:
			ns := s
			if s.g1WillSend {
				ns.w1PC = lwReadySetDone
				add("W1:G1_sendOnChan", ns)
			} else {
				ns.w1PC = lwFinishG1
				add("W1:G1_exitWithoutSend", ns)
			}
		case lwReadySetDone:
			ns := s
			ns.done = true
			ns.w1PC = lwReadyClearFlag
			add("W1:goready(setDone=1)", ns)
		case lwReadyClearFlag:
			ns := s
			if mut == lockMainMutantPublishFlagBeforeCountInc && s.lockedParked != 0 {
				// Old-dev mutant only: waker cleared gp.lockedParked and decremented rtLockedMs.
				ns.lockedParked = 0
				ns.w1PC = lwReadyDecCount
				add("W1:mutantGoready(xchgLockedParked->0)", ns)
			} else {
				// Fixed runtime: goreadyMode never touches main's rtMainLockedParkG
				// or rtLockedMs; gp.lockedParked is None for M0.
				ns.w1PC = lwReadyWakeFutex
				add("W1:goready(mainSkippedWorkerWake)", ns)
			}
		case lwReadyDecCount:
			ns := s
			ns.lockedMs--
			ns.w1PC = lwReadyWakeFutex
			add("W1:goready(decLockedMs)", ns)
		case lwReadyWakeFutex:
			ns := s
			ns.futexSeq = (ns.futexSeq + 1) & 3
			ns.m0Woken = true
			ns.w1PC = lwFinishG1
			add("W1:goready(futexWakeMain)", ns)
		case lwFinishG1:
			ns := s
			ns.w1HasP = false
			ns.idleWorkers = 1
			ns.w1PC = lwParkedIdle
			// rtNotifyMainIfAllIdle -> rtWakeMainM wakes gp.mParkFutex via
			// rtMainLockedParkG (incrementing futexSeq so a wake right before
			// osFutexWait is never lost).
			if ns.idleWorkers >= 1 && !ns.m0HasP && !ns.w1HasP &&
				ns.mainLockedParkG && mut != lockMainMutantWrongFutexOnAllIdle {
				ns.futexSeq = (ns.futexSeq + 1) & 3
				ns.m0Woken = true
			}
			add("W1:releaseP+parkIdle+notifyMain", ns)
		}

		// --- Foreign C callback thread (mp.id == -1) parking via LockOSThread ---
		switch s.foreignPC {
		case 1:
			ns := s
			ns.foreignPC = 2
			if mut == lockMainMutantCountForeignThreadAsWorker {
				// Buggy !mp.isMain classification counts foreign C thread (id == -1)
				// in rtLockedWorkerMs even though rtActiveWorkers excludes it.
				ns.lockedWorkers++
				add("F:mutantPark(lockedWorkers++)", ns)
			} else {
				// Fixed runtime: mp.id < 0 is excluded from rtLockedMs and rtLockedWorkerMs.
				add("F:rtLockedParkBegin(id=-1,excluded)", ns)
			}
		case 2:
			ns := s
			ns.foreignPC = 3
			if mut == lockMainMutantCountForeignThreadAsWorker {
				ns.lockedWorkers--
				add("F:mutantLeave(lockedWorkers--)", ns)
			} else {
				add("F:rtLockedParkEnd(id=-1)", ns)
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

	canFinish := make(map[lockMainState]bool, len(visited))
	rqueue := append([]lockMainState(nil), terminals...)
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

// --- Sub-model B: GOMAXPROCS=1 + LockOSThread + Pending Timer ---

type singlePLockMutant uint8

const (
	singlePLockFixed singlePLockMutant = iota
	singlePLockMutantReleasePBeforeLockedMs
	singlePLockMutantSysmonIgnoresTimers
)

type singlePLockState struct {
	m0PC          uint8 // 0=start, 1=pubLocked, 2=releasedP, 3=sleeping, 4=done
	w1PC          uint8 // 0=notSpawned, 1=spawning, 2=acquiringP, 3=pollingTimer, 4=parked
	sysPC         uint8 // 0=awake, 1=parked0Hz
	pOwner        int8  // -1=idle, 0=M0, 1=W1
	lockedMs      uint8
	activeWorkers uint8
	idleWorkers   uint8
	timerPending  bool
	done          bool
	spawnFailed   bool // models one transient osThreadStart failure on first wake
}

func exploreSinglePLockTimerModel(mut singlePLockMutant, allowTransientSpawnFail bool) (states int, trace []string, deadlocked bool) {
	init := singlePLockState{
		pOwner:       0,
		timerPending: true,
	}
	type pinfo struct {
		prev  singlePLockState
		label string
		has   bool
	}
	visited := map[singlePLockState]pinfo{init: {}}
	queue := []singlePLockState{init}
	revAdj := make(map[singlePLockState][]singlePLockState)
	var terminals []singlePLockState

	traceOf := func(st singlePLockState) []string {
		var rev []string
		for cur := st; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	canSpawnWorker := func(s singlePLockState) bool {
		// GOMAXPROCS == 1: maxWorkers = (1 - 1) + lockedMs = lockedMs.
		return s.pOwner == -1 && s.activeWorkers < s.lockedMs
	}

	sysmonCanPark := func(s singlePLockState) bool {
		if s.pOwner != -1 {
			return false
		}
		if mut != singlePLockMutantReleasePBeforeLockedMs && mut != singlePLockMutantSysmonIgnoresTimers {
			// Fixed rtSysmonCanParkIdle: never park while a timer has zero pollers.
			if s.timerPending && s.idleWorkers == 0 {
				return false
			}
		}
		return true
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if s.m0PC == 4 && s.done && !s.timerPending && s.lockedMs == 0 {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  singlePLockState
		}
		var edges []edge
		add := func(l string, ns singlePLockState) { edges = append(edges, edge{l, ns}) }

		// --- gMainM (M0) ---
		switch s.m0PC {
		case 0:
			if mut == singlePLockMutantReleasePBeforeLockedMs {
				// Old dev bug: release P + rtWakeP BEFORE incrementing rtLockedMs.
				ns := s
				ns.pOwner = -1
				if canSpawnWorker(ns) {
					ns.activeWorkers = 1
					ns.w1PC = 1
				}
				ns.m0PC = 2
				add("M0:mutantReleaseP+wakeP(lockedMs==0)", ns)
			} else {
				// Fixed: publish rtLockedMs BEFORE rtReleasePCommon.
				ns := s
				ns.lockedMs = 1
				ns.m0PC = 1
				add("M0:rtLockedParkBegin(lockedMs=1)", ns)
			}
		case 1:
			ns := s
			ns.pOwner = -1
			ns.sysPC = 0 // rtWakeP wakes sysmon
			if canSpawnWorker(ns) {
				nsOK := ns
				nsOK.activeWorkers = 1
				nsOK.w1PC = 1
				nsOK.m0PC = 3
				add("M0:releaseP+rtWakeP->spawnW1", nsOK)
				if allowTransientSpawnFail && !s.spawnFailed {
					nsFail := ns
					nsFail.spawnFailed = true
					nsFail.m0PC = 3
					add("M0:releaseP+rtWakeP->transientSpawnFail", nsFail)
				}
			} else {
				ns.m0PC = 3
				add("M0:releaseP+rtWakeP(noSpawn)->sleep", ns)
			}
		case 2:
			// Mutant late increment of rtLockedMs after rtReleasePCommon already returned.
			ns := s
			ns.lockedMs = 1
			ns.m0PC = 3
			add("M0:mutantLateIncLockedMs->sleep", ns)
		case 3:
			if s.done && s.pOwner == -1 {
				ns := s
				ns.lockedMs = 0
				ns.pOwner = 0
				ns.m0PC = 4
				add("M0:wake+reacquireP->done", ns)
			}
		}

		// --- Dynamic Worker M1 ---
		switch s.w1PC {
		case 1:
			ns := s
			ns.w1PC = 2
			add("W1:rtWorkerEntry", ns)
		case 2:
			if s.pOwner == -1 {
				ns := s
				ns.pOwner = 1
				ns.w1PC = 3
				add("W1:rtAcquireIdleP", ns)
			}
		case 3:
			if s.timerPending {
				ns := s
				ns.timerPending = false
				ns.done = true
				ns.pOwner = -1
				ns.idleWorkers = 1
				ns.w1PC = 4
				add("W1:rtTimersPoll->fireTimer+releaseP+park", ns)
			}
		}

		// --- Sysmon ---
		if s.sysPC == 0 {
			if sysmonCanPark(s) {
				ns := s
				ns.sysPC = 1
				add("Sysmon:park0Hz", ns)
			} else if s.pOwner == -1 && s.timerPending && s.idleWorkers == 0 && canSpawnWorker(s) {
				// rtSysmonKickIdleLocked sees unpolled timer and kicks rtWakeP -> spawns W1.
				ns := s
				ns.activeWorkers = 1
				ns.w1PC = 1
				add("Sysmon:kickIdle->rtWakeP->spawnW1", ns)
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

	canFinish := make(map[singlePLockState]bool, len(visited))
	rqueue := append([]singlePLockState(nil), terminals...)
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
			return len(visited), traceOf(st), true
		}
	}
	return len(visited), nil, false
}

// TestFormalLockOSThreadMainAndSingleP exhaustively verifies LockOSThread
// deadlock accounting for gMainM vs worker Ms and single-P timer wakeups, and
// proves all pre-fix mutants fail deterministically.
func TestFormalLockOSThreadMainAndSingleP(t *testing.T) {
	t.Run("MainLocked_WorkerRunningG1_NoFalseDeadlock", func(t *testing.T) {
		states, viol, trace, dl := exploreLockMainWorkerModel(lockMainFixed, true, false)
		if viol != "" || dl || states < 20 {
			t.Fatalf("fixed main-locked model failed (%d states, viol=%q, dl=%v)\ntrace: %s",
				states, viol, dl, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed MainLocked + WorkerRunningG1 PASSED: %d states, 0 false deadlocks, 0 underflows", states)
	})

	t.Run("MainLocked_WithForeignCallbackLocked_NoFalseDeadlock", func(t *testing.T) {
		states, viol, trace, dl := exploreLockMainWorkerModel(lockMainFixed, true, true)
		if viol != "" || dl || states < 20 {
			t.Fatalf("fixed foreign-locked model failed (%d states, viol=%q, dl=%v)\ntrace: %s",
				states, viol, dl, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed MainLocked + ForeignCallback(id=-1) PASSED: %d states, 0 false deadlocks", states)
	})

	t.Run("MainLocked_GenuineDeadlockStillDetected", func(t *testing.T) {
		states, viol, trace, dl := exploreLockMainWorkerModel(lockMainFixed, false, false)
		if viol != "" || dl || states < 5 {
			t.Fatalf("genuine deadlock detection failed (%d states, viol=%q, dl=%v)\ntrace: %s",
				states, viol, dl, strings.Join(trace, " -> "))
		}
		t.Logf("MainLocked genuine deadlock detection PASSED: %d states", states)
	})

	t.Run("Mutant_OldDev_CountMainInTotalParkedWorkers", func(t *testing.T) {
		states, viol, trace, _ := exploreLockMainWorkerModel(lockMainMutantCountMainInParkedWorkers, true, false)
		if !strings.Contains(viol, "False Deadlock") {
			t.Fatalf("expected false deadlock violation, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("Mutant_OldDev_PublishLockedParkedBeforeCountInc", func(t *testing.T) {
		states, viol, trace, _ := exploreLockMainWorkerModel(lockMainMutantPublishFlagBeforeCountInc, true, false)
		if !strings.Contains(viol, "Underflow") {
			t.Fatalf("expected underflow violation, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("Mutant_WrongFutexOnAllIdle_GenuineDeadlockHangs", func(t *testing.T) {
		states, viol, trace, dl := exploreLockMainWorkerModel(lockMainMutantWrongFutexOnAllIdle, false, false)
		if !dl {
			t.Fatalf("expected wrong-futex all-idle mutant to hang genuine deadlock (%d states, viol=%q)", states, viol)
		}
		t.Logf("Mutant caught (%d states, genuine deadlock hung)\n  trace: %s", states, strings.Join(trace, " -> "))
	})

	t.Run("Mutant_ForeignCallbackCountedAsParkedWorker", func(t *testing.T) {
		states, viol, trace, _ := exploreLockMainWorkerModel(lockMainMutantCountForeignThreadAsWorker, true, true)
		if !strings.Contains(viol, "False Deadlock") {
			t.Fatalf("expected foreign-callback false deadlock violation, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("SingleP_MainLocked_PendingTimer_Fixed", func(t *testing.T) {
		states, trace, dl := exploreSinglePLockTimerModel(singlePLockFixed, true)
		if dl || states < 10 {
			t.Fatalf("fixed single-P LockOSThread timer model deadlocked (%d states)\ntrace: %s",
				states, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed GOMAXPROCS=1 + LockOSThread + Timer PASSED: %d states, 0 deadlocks", states)
	})

	t.Run("Mutant_OldDev_ReleasePBeforeLockedMsInc", func(t *testing.T) {
		states, trace, dl := exploreSinglePLockTimerModel(singlePLockMutantReleasePBeforeLockedMs, false)
		if !dl {
			t.Fatalf("expected old-dev release-before-inc mutant to deadlock (%d states)", states)
		}
		t.Logf("Mutant caught (%d states, permanent deadlock)\n  trace: %s", states, strings.Join(trace, " -> "))
	})

	t.Run("Mutant_OldDev_SysmonParksWithUnpolledTimer", func(t *testing.T) {
		states, trace, dl := exploreSinglePLockTimerModel(singlePLockMutantSysmonIgnoresTimers, true)
		if !dl {
			t.Fatalf("expected sysmon-ignores-timers mutant to deadlock on transient spawn fail (%d states)", states)
		}
		t.Logf("Mutant caught (%d states, sysmon parked with unpolled timer)\n  trace: %s", states, strings.Join(trace, " -> "))
	})

	t.Run("MainLocked_ActiveForeignCallback_NoFalseDeadlockAndGenuineDeadlockOnExit", func(t *testing.T) {
		runForeignCallbackDeadlockModel(t)
	})
}
