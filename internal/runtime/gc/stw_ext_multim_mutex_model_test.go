// Exhaustive BFS formal model verifying rtMutex x gcExtEnableMultiM (rtMultiM
// 0 -> 1, rtSingleMainM 1 -> 0) x cooperative STW GC.
//
// Proves that when rtMutex.lock()/unlock() always updates mu.state atomically
// and maintains mp.locks symmetrically (never bypassing on rtMultiM == 0):
//   - Invariant 1 (Mutual Exclusion): M0 and foreign thread F never hold mu
//     simultaneously.
//   - Invariant 2 (Zero Lock Underflow): gMainM.locks >= 0 in every state.
//   - Invariant 3 (No Foreign Unlock Corruption): M0 never clears mu.state
//     while F is inside mu's critical section.
//   - Invariant 4 (STW Isolation): M0 never parks in gcSTWPark while holding mu.
//   - Progress: 100% of reachable states complete without deadlock.
//
// Negative mutant reproducing old dev's `if rtMultiM == 0 { return }` bypass
// immediately fails with mutual-exclusion, underflow, and STW violations.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type extMutexState struct {
	rtMultiM      bool
	rtSingleMainM bool

	// M0 executes critical section 1 (may start while rtMultiM==0), then
	// critical section 2 (with a gcSTWCheck safepoint poll inside).
	m0PC    uint8 // 0=lock1, 1=cs1, 2=unlock1, 3=lock2, 4=cs2STWCheck, 5=unlock2, 6=done
	m0InCS  bool
	m0Locks int8 // signed to detect underflow (0 -> -1)
	m0State rmCState

	// Foreign C thread F calls gcExtEnableMultiM, then acquires/releases mu.
	extPC    uint8 // 0=enableMultiM, 1=lockMu, 2=csMu, 3=unlockMu, 4=done
	extInCS  bool
	extLocks int8 // signed to detect F's own mState.locks underflow or misattribution

	// Independent STW GC collector (starts after rtMultiM == true).
	stwPC   uint8 // 0=idle, 1=waitM0, 2=scan, 3=done
	stwReq  bool
	stwScan bool

	muState uint8 // 0=unlocked, 1=locked, 2=contended
	muOwner int8  // -1=none, 0=M0, 1=F
}

func (s extMutexState) checkSafety() string {
	if s.m0InCS && s.extInCS {
		return "Invariant 1 (Mutual Exclusion): M0 and foreign thread F simultaneously inside rtMutex CS"
	}
	if s.m0Locks < 0 {
		return fmt.Sprintf("Invariant 2 (Lock Underflow): gMainM.locks=%d < 0", s.m0Locks)
	}
	if s.extLocks < 0 {
		return fmt.Sprintf("Invariant 2b (Foreign Lock Underflow): F.locks=%d < 0 (rtSingleMainM misattribution)", s.extLocks)
	}
	if s.extInCS && s.muState == 0 {
		return "Invariant 3 (Foreign Unlock Corruption): mu.state cleared to 0 while F holds mu"
	}
	if s.stwScan && s.m0InCS {
		return fmt.Sprintf("Invariant 4 (STW Isolation): M0 parked for STW while holding rtMutex (m0Locks=%d)", s.m0Locks)
	}
	return ""
}

func (s extMutexState) isTerminal() bool {
	return s.m0PC == 6 && s.extPC == 4 && s.stwPC == 3 &&
		!s.m0InCS && !s.extInCS && s.m0Locks == 0 && s.extLocks == 0 &&
		s.muState == 0 && s.muOwner == -1 && !s.stwReq && !s.stwScan
}

type extMutexMutant uint8

const (
	extMutexFixed extMutexMutant = iota
	extMutexMutantBypassOnSingleM
	extMutexMutantDelayClearSingleMainM
)

func exploreExtEnableMultiMRTMutex(mut extMutexMutant, extAcquiresSameMu bool) (states int, viol string, trace []string, deadlocked bool) {
	bypassOnSingleM := mut == extMutexMutantBypassOnSingleM
	init := extMutexState{
		rtSingleMainM: true,
		m0State:       rmGo,
		muOwner:       -1,
	}
	type pinfo struct {
		prev  extMutexState
		label string
		has   bool
	}
	visited := map[extMutexState]pinfo{init: {}}
	queue := []extMutexState{init}
	revAdj := make(map[extMutexState][]extMutexState)
	var terminals []extMutexState

	traceOf := func(st extMutexState) []string {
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
			next  extMutexState
		}
		var edges []edge
		add := func(l string, ns extMutexState) { edges = append(edges, edge{l, ns}) }

		// --- M0 (gMainM) ---
		switch s.m0PC {
		case 0: // lock1
			if bypassOnSingleM && !s.rtMultiM {
				ns := s
				ns.m0InCS = true
				ns.m0PC = 1
				add("M0:mutantBypassLock1(rtMultiM==0)", ns)
			} else if s.muState == 0 {
				ns := s
				ns.muState = 1
				ns.muOwner = 0
				ns.m0Locks++
				ns.m0InCS = true
				ns.m0PC = 1
				add("M0:atomicLock1(CAS 0->1,locks++)", ns)
			}
		case 1: // cs1
			ns := s
			ns.m0PC = 2
			add("M0:finishCS1", ns)
		case 2: // unlock1
			ns := s
			ns.m0InCS = false
			if bypassOnSingleM && !s.rtMultiM {
				ns.m0PC = 3
				add("M0:mutantBypassUnlock1(rtMultiM==0)", ns)
			} else {
				ns.muState = 0
				ns.muOwner = -1
				ns.m0Locks--
				ns.m0PC = 3
				add("M0:atomicUnlock1(Xchg 0,locks--)", ns)
			}
		case 3: // lock2 (may park for STW before acquiring lock2)
			if s.stwReq && s.m0Locks == 0 && s.m0State == rmGo {
				ns := s
				ns.m0State = rmSTWParked
				add("M0:gcSTWPark(betweenLocks)", ns)
				break
			}
			if !s.stwReq && s.m0State == rmSTWParked {
				ns := s
				ns.m0State = rmGo
				add("M0:gcSTWResume(betweenLocks)", ns)
				break
			}
			if s.m0State != rmGo {
				break
			}
			if bypassOnSingleM && !s.rtMultiM {
				ns := s
				ns.m0InCS = true
				ns.m0PC = 4
				add("M0:mutantBypassLock2(rtMultiM==0)", ns)
			} else if s.muState == 0 {
				ns := s
				ns.muState = 1
				ns.muOwner = 0
				ns.m0Locks++
				ns.m0InCS = true
				ns.m0PC = 4
				add("M0:atomicLock2(CAS 0->1,locks++)", ns)
			}
		case 4: // cs2 + gcSTWCheck()
			if s.rtMultiM && s.stwReq && s.m0Locks <= 0 && s.m0State == rmGo {
				// If m0Locks underflowed to -1 before lock2, lock2 raised it to 0,
				// causing gcSTWCheck() to illegally park M0 while holding mu!
				ns := s
				ns.m0State = rmSTWParked
				add("M0:gcSTWCheck_ILLEGAL_PARK_HOLDING_MUTEX", ns)
				break
			}
			if s.m0State == rmSTWParked {
				if !s.stwReq {
					ns := s
					ns.m0State = rmGo
					add("M0:gcSTWResume(inCS2)", ns)
				}
				break
			}
			ns := s
			ns.m0PC = 5
			add("M0:cs2STWCheckSkipped(locks>0)->unlock2", ns)
		case 5: // unlock2
			ns := s
			ns.m0InCS = false
			if bypassOnSingleM && !s.rtMultiM {
				ns.m0PC = 6
				add("M0:mutantBypassUnlock2", ns)
			} else {
				ns.muState = 0
				ns.muOwner = -1
				ns.m0Locks--
				ns.m0PC = 6
				add("M0:atomicUnlock2(Xchg 0,locks--)", ns)
			}
		case 6: // done (still participates in STW until STW finishes)
			if s.stwReq && s.m0State == rmGo {
				ns := s
				ns.m0State = rmSTWParked
				add("M0:gcSTWPark(atDone)", ns)
			} else if !s.stwReq && s.m0State == rmSTWParked {
				ns := s
				ns.m0State = rmGo
				add("M0:gcSTWResume(atDone)", ns)
			}
		}

		// --- Foreign C thread F ---
		// Models atomic.go's rtSingleMainM check: when rtSingleMainM is true,
		// rtMutex.lock/unlock resolves mp = &gMainM (m0Locks); once cleared,
		// F resolves mp = gTLS.m (extLocks).
		switch s.extPC {
		case 0:
			ns := s
			if mut == extMutexMutantDelayClearSingleMainM {
				// Buggy ordering: flip rtMultiM=1 without clearing rtSingleMainM
				// before F acquires its first rtMutex (e.g. gcExtMLock).
				ns.rtMultiM = true
			} else {
				ns.rtSingleMainM = false
				ns.rtMultiM = true
			}
			if extAcquiresSameMu {
				ns.extPC = 1
			} else {
				ns.extPC = 4
			}
			if mut == extMutexMutantDelayClearSingleMainM {
				add("F:mutantEnableMultiM(rtMultiM=1,rtSingleMainM=1)", ns)
			} else {
				add("F:gcExtEnableMultiM(rtSingleMainM=0,rtMultiM=1)", ns)
			}
		case 1:
			if s.muState == 0 {
				ns := s
				ns.muState = 1
				ns.muOwner = 1
				if ns.rtSingleMainM {
					ns.m0Locks++
				} else {
					ns.extLocks++
				}
				ns.extInCS = true
				ns.extPC = 2
				add("F:atomicLockMu(CAS 0->1)", ns)
			}
		case 2:
			ns := s
			if mut == extMutexMutantDelayClearSingleMainM && ns.rtSingleMainM {
				ns.rtSingleMainM = false
				add("F:mutantLateClearSingleMainM", ns)
				break
			}
			ns.extPC = 3
			add("F:finishCS", ns)
		case 3:
			ns := s
			ns.extInCS = false
			ns.muState = 0
			ns.muOwner = -1
			if ns.rtSingleMainM {
				ns.m0Locks--
			} else {
				ns.extLocks--
			}
			ns.extPC = 4
			add("F:atomicUnlockMu(Xchg 0)", ns)
		}

		// --- Independent STW Collector (may start any time after rtMultiM==1) ---
		switch s.stwPC {
		case 0:
			if s.rtMultiM {
				ns := s
				ns.stwReq = true
				ns.stwPC = 1
				add("STW:requestSTW", ns)
			}
		case 1:
			if s.m0State == rmSTWParked {
				ns := s
				ns.stwScan = true
				ns.stwPC = 2
				add("STW:m0Parked->scanRoots", ns)
			}
		case 2:
			ns := s
			ns.stwScan = false
			ns.stwReq = false
			ns.stwPC = 3
			add("STW:releaseSTW", ns)
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[extMutexState]bool, len(visited))
	rqueue := append([]extMutexState(nil), terminals...)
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

// TestFormalModel_ExtEnableMultiM_RTMutexAndSTW proves that removing the racy
// rtMultiM==0 bypass from rtMutex eliminates mutual-exclusion corruption,
// foreign unlock corruption, gMainM.locks underflow, and STW isolation bugs
// when a foreign C thread triggers gcExtEnableMultiM concurrently with M0.
func TestFormalModel_ExtEnableMultiM_RTMutexAndSTW(t *testing.T) {
	t.Run("Fixed_AlwaysAtomicRTMutexAndSymmetricLocks", func(t *testing.T) {
		states, viol, trace, dl := exploreExtEnableMultiMRTMutex(extMutexFixed, true)
		if viol != "" || dl || states < 40 {
			t.Fatalf("fixed gcExtEnableMultiM x rtMutex model failed (%d states, viol=%q, dl=%v)\ntrace: %s",
				states, viol, dl, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed gcExtEnableMultiM x rtMutex x STW PASSED: %d states, 0 violations, 0 deadlocks", states)
	})

	t.Run("Mutant1_OldDev_BypassRTMutex_SameMutexCorruption", func(t *testing.T) {
		states, viol, trace, _ := exploreExtEnableMultiMRTMutex(extMutexMutantBypassOnSingleM, true)
		if !strings.Contains(viol, "Invariant 1") {
			t.Fatalf("expected Invariant 1 mutual-exclusion violation, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant 1 caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("Mutant2_OldDev_BypassRTMutex_DisjointLocksUnderflow", func(t *testing.T) {
		states, viol, trace, _ := exploreExtEnableMultiMRTMutex(extMutexMutantBypassOnSingleM, false)
		if !strings.Contains(viol, "Invariant 2") {
			t.Fatalf("expected Invariant 2 gMainM.locks underflow violation, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant 2 caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("Mutant3_LateClearSingleMainM_ForeignLockMisattribution", func(t *testing.T) {
		states, viol, trace, _ := exploreExtEnableMultiMRTMutex(extMutexMutantDelayClearSingleMainM, true)
		if !strings.Contains(viol, "Invariant 2b") {
			t.Fatalf("expected Invariant 2b foreign lock underflow violation, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant 3 caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})
}
