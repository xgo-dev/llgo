// Exhaustive BFS extension to the GMP syscall handoff model verifying that
// rtReacquirePFromSyscall + STW GC + rtSysmonScanMs + rtExitIdleM can never
// livelock at 100% CPU or return to Go with mp.p == nil.
//
// Invariant:
//   - rtReacquirePFromSyscall keeps mp.p == nil (holding the acquired P slot in
//     rtRunningPMask) until AFTER rtExitIdleM transitions mp.cState to mCStateGo,
//     so rtSysmonScanMs can never observe (mCStateDetachedSTW && mp.p != nil)
//     and steal mp.p into mCStateDetachedSysmon.
//   - rtExitIdleM defensively handles mCStateDetachedSysmon/mCStateDetachedBoth.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type reacquireMutant uint8

const (
	reacquireFixed reacquireMutant = iota
	reacquireMutantOldDevAttachBeforeExitIdle
	reacquireMutantAttachBeforeExitWithExitHandleNoRecheck
	reacquireMutantExitIdleIgnoresRetakePending
	reacquireMutantExitIdleOmitsPostCASSTWCheck
)

type reacquireState struct {
	// m0PC: 0=idleNeedP, 2=inExitIdle(load+check), 3=attachP, 4=runGoDone,
	//       5=alreadyAttachedLoadCheck, 6=recheckPAfterExitIdle,
	//       7=inExitIdleCAS(postAcquire), 8=inExitIdlePostCASCheck(postAcquire),
	//       9=alreadyAttachedCAS, 10=alreadyAttachedPostCASCheck
	m0PC       uint8
	m0State    gmpCState
	m0ObsState gmpCState // Saved st loaded by rtExitIdleM before checking gcSTWRequested
	m0HasP     bool      // mp.p != nil
	pMaskBit   bool      // rtRunningPMask bit reserved
	inDet      bool      // mp.inSyscallDetached
	detCount   uint8

	stwPC   uint8 // 0=idle, 1=waitConfirm, 2=scanning, 3=done
	stwReq  bool
	stwScan bool

	// Multi-step rtSysmonRetakeOne:
	// sysPC: 0=idle, 1=publishedDetachedSysmon(pending=1,mp.p still set!),
	//        2=detachedPAndCounted(pending=1), 3=done(pending=0)
	sysPC         uint8
	retakePending bool
}

func (s reacquireState) checkSafety() string {
	if s.m0PC == 4 && s.m0State == gmpGo && (!s.m0HasP || !s.pMaskBit) {
		return fmt.Sprintf("Invariant 1 (Execution Authority): M0 entered Go without valid P (hasP=%v mask=%v st=%d)", s.m0HasP, s.pMaskBit, s.m0State)
	}
	// Assert M0 never proceeds past rtExitIdleM to attach/recheck/execute Go
	// while STW is scanning roots (transient gmpGo at m0PC==8/10 before the
	// post-CAS gcSTWRequested check -> gcSTWPark is allowed by Dekker).
	if s.stwScan && (s.m0PC == 3 || s.m0PC == 4 || s.m0PC == 6) && s.m0State == gmpGo {
		return fmt.Sprintf("Invariant 2 (STW Consistency): M0 proceeded past rtExitIdleM during STW root scan (m0PC=%d)", s.m0PC)
	}
	return ""
}

func (s reacquireState) isTerminal() bool {
	return s.m0PC == 4 && s.m0HasP && s.pMaskBit && s.m0State == gmpGo &&
		s.stwPC == 3 && !s.stwReq && !s.stwScan &&
		!s.retakePending && s.detCount == 0 && !s.inDet
}

func exploreReacquireSTWRetake(mut reacquireMutant, startAttachedDetachedSTW bool) (states int, viol string, trace []string, livelocked bool) {
	init := reacquireState{
		m0State: gmpIdle,
	}
	if startAttachedDetachedSTW {
		// Models entry into rtReacquirePFromSyscall's first branch
		// (rtAtomicLoadPtr(&mp.p) != nil) while mp.cState == mCStateDetachedSTW,
		// so sysmon may retake mp.p before rtExitIdleM runs.
		init = reacquireState{
			m0PC:     5,
			m0State:  gmpDetachedSTW,
			m0HasP:   true,
			pMaskBit: true,
		}
	}
	type pinfo struct {
		prev  reacquireState
		label string
		has   bool
	}
	visited := map[reacquireState]pinfo{init: {}}
	queue := []reacquireState{init}
	revAdj := make(map[reacquireState][]reacquireState)
	var terminals []reacquireState

	traceOf := func(st reacquireState) []string {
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
			next  reacquireState
		}
		var edges []edge
		add := func(l string, ns reacquireState) { edges = append(edges, edge{l, ns}) }

		// --- M0: rtReacquirePFromSyscall ---
		switch s.m0PC {
		case 0:
			if !s.stwReq && !s.pMaskBit {
				ns := s
				ns.pMaskBit = true
				if mut == reacquireFixed || mut == reacquireMutantExitIdleOmitsPostCASSTWCheck {
					// Keep mp.p == nil until after rtExitIdleM.
					ns.m0PC = 2
					add("M0:rtAcquireIdleP(reserveMaskOnly)", ns)
				} else {
					// Pre-fix bug: attach mp.p BEFORE rtExitIdleM.
					ns.m0HasP = true
					ns.m0PC = 2
					add("M0:mutantAttachPBeforeExitIdle", ns)
				}
			}
		case 2:
			// rtExitIdleM step 1: load st := mp.cState and observe !gcSTWRequested.
			if !s.stwReq {
				ns := s
				ns.m0ObsState = s.m0State
				ns.m0PC = 7
				add("M0:rtExitIdleM_loadState+sawSTWReq0", ns)
			}
		case 7:
			// rtExitIdleM step 2: CAS(&mp.cState, obsState, mCStateGo).
			// Compares against the saved m0ObsState loaded in step 1; if STW or
			// sysmon changed mp.cState in the meantime, CAS fails and retries.
			switch s.m0ObsState {
			case gmpIdle, gmpDetachedSTW:
				if s.m0State == s.m0ObsState {
					ns := s
					ns.m0State = gmpGo
					ns.m0ObsState = 0
					ns.m0PC = 8
					add("M0:rtExitIdleM_CAS_ok(obs->Go)", ns)
				} else {
					ns := s
					ns.m0ObsState = 0
					ns.m0PC = 2
					add("M0:rtExitIdleM_CAS_fail_retry", ns)
				}
			case gmpDetachedSysmon, gmpDetachedBoth:
				if mut == reacquireMutantOldDevAttachBeforeExitIdle {
					// Old dev rtExitIdleM ignores DetachedSysmon/Both -> 100% CPU livelock!
				} else if !s.retakePending || mut == reacquireMutantExitIdleIgnoresRetakePending {
					if s.m0State == s.m0ObsState {
						ns := s
						ns.m0State = gmpGo
						ns.m0ObsState = 0
						if ns.inDet {
							ns.inDet = false
							ns.detCount--
						}
						ns.m0PC = 8
						add("M0:rtExitIdleM_defensiveCAS_ok(obs->Go)", ns)
					} else {
						ns := s
						ns.m0ObsState = 0
						ns.m0PC = 2
						add("M0:rtExitIdleM_defensiveCAS_fail_retry", ns)
					}
				}
			}
		case 8:
			// rtExitIdleM step 3: post-CAS Dekker recheck of gcSTWRequested.
			if s.m0State == gmpSTWParked {
				if !s.stwReq {
					ns := s
					ns.m0State = gmpGo
					if mut == reacquireFixed || mut == reacquireMutantExitIdleOmitsPostCASSTWCheck {
						ns.m0PC = 3
					} else {
						ns.m0PC = 4
					}
					add("M0:rtExitIdleM_gcSTWParkResume", ns)
				}
			} else if s.stwReq && mut != reacquireMutantExitIdleOmitsPostCASSTWCheck {
				ns := s
				ns.m0State = gmpSTWParked
				add("M0:rtExitIdleM_postCAS_gcSTWPark", ns)
			} else {
				ns := s
				if mut == reacquireFixed || mut == reacquireMutantExitIdleOmitsPostCASSTWCheck {
					ns.m0PC = 3
				} else {
					ns.m0PC = 4
				}
				add("M0:rtExitIdleM_postCAS_clear", ns)
			}
		case 3:
			// Fixed post-rtExitIdleM attach
			ns := s
			ns.m0HasP = true
			ns.m0PC = 4
			add("M0:rtAttachP(afterGo)->return", ns)
		case 5:
			// Entered first branch (`if rtAtomicLoadPtr(&mp.p) != nil`): rtExitIdleM step 1.
			if !s.stwReq {
				ns := s
				ns.m0ObsState = s.m0State
				ns.m0PC = 9
				add("M0:alreadyAttached_loadState+sawSTWReq0", ns)
			}
		case 9:
			// Already-attached rtExitIdleM step 2: CAS(&mp.cState, obsState, Go).
			switch s.m0ObsState {
			case gmpIdle, gmpDetachedSTW:
				if s.m0State == s.m0ObsState {
					ns := s
					ns.m0State = gmpGo
					ns.m0ObsState = 0
					ns.m0PC = 10
					add("M0:alreadyAttached_CAS_ok(obs->Go)", ns)
				} else {
					ns := s
					ns.m0ObsState = 0
					ns.m0PC = 5
					add("M0:alreadyAttached_CAS_fail_retry", ns)
				}
			case gmpDetachedSysmon, gmpDetachedBoth:
				if mut != reacquireMutantOldDevAttachBeforeExitIdle &&
					(!s.retakePending || mut == reacquireMutantExitIdleIgnoresRetakePending) {
					if s.m0State == s.m0ObsState {
						ns := s
						ns.m0State = gmpGo
						ns.m0ObsState = 0
						if ns.inDet {
							ns.inDet = false
							ns.detCount--
						}
						ns.m0PC = 10
						add("M0:alreadyAttached_defensiveCAS_ok(obs->Go)", ns)
					} else {
						ns := s
						ns.m0ObsState = 0
						ns.m0PC = 5
						add("M0:alreadyAttached_defensiveCAS_fail_retry", ns)
					}
				}
			}
		case 10:
			// Already-attached rtExitIdleM step 3: post-CAS STW check.
			if s.m0State == gmpSTWParked {
				if !s.stwReq {
					ns := s
					ns.m0State = gmpGo
					ns.m0PC = 6
					add("M0:alreadyAttached_gcSTWParkResume", ns)
				}
			} else if s.stwReq && mut != reacquireMutantExitIdleOmitsPostCASSTWCheck {
				ns := s
				ns.m0State = gmpSTWParked
				add("M0:alreadyAttached_postCAS_gcSTWPark", ns)
			} else {
				ns := s
				ns.m0PC = 6
				add("M0:alreadyAttached_postCAS_clear", ns)
			}
		case 6:
			// Post-rtExitIdleM recheck of mp.p: return only if pp != nil; otherwise
			// transition back to mCStateIdle and loop to reacquire a P.
			if s.m0HasP {
				ns := s
				ns.m0PC = 4
				add("M0:recheckP(nonNil)->return", ns)
			} else if mut == reacquireMutantAttachBeforeExitWithExitHandleNoRecheck {
				ns := s
				ns.m0PC = 4
				add("M0:mutantReturnOnNilP", ns)
			} else {
				ns := s
				ns.m0State = gmpIdle
				ns.m0PC = 0
				add("M0:recheckP(nil)->setIdle+loopReacquire", ns)
			}
		}

		// --- Multi-step Sysmon rtSysmonRetakeOne ---
		// Step 0->1: Xadd(retakePending, +1) + CAS(cState -> DetachedSysmon)
		//            while mp.p is STILL attached.
		// Step 1->2: Xchg(&mp.p, nil) + inSyscallDetached=1 + rtDetachedMs++
		// Step 2->3: Xadd(retakePending, -1)
		switch s.sysPC {
		case 0:
			if !s.stwReq && (s.m0State == gmpInC || s.m0State == gmpDetachedSTW) && s.m0HasP {
				ns := s
				ns.retakePending = true
				ns.m0State = gmpDetachedSysmon
				ns.sysPC = 1
				add("Sysmon:retakeCAS(DetachedSTW->DetachedSysmon,pending=1)", ns)
			}
		case 1:
			ns := s
			if ns.m0HasP {
				ns.m0HasP = false
				ns.pMaskBit = false
				ns.inDet = true
				ns.detCount++
			}
			ns.sysPC = 2
			add("Sysmon:retakeDetachP+countDetached", ns)
		case 2:
			ns := s
			ns.retakePending = false
			ns.sysPC = 3
			add("Sysmon:retakeClearPending", ns)
		}

		// --- Independent STW cycle (may detach M0 from Idle -> DetachedSTW) ---
		// Note: when M0 is in m0PC==7/9 right after checking !stwReq and BEFORE
		// its CAS, STW can confirm M0 as DetachedSTW and enter stwScan, then
		// M0's CAS(DetachedSTW -> Go) succeeds during stwScan; M0's post-CAS
		// check of gcSTWRequested -> gcSTWPark is what stops M0 from proceeding.
		switch s.stwPC {
		case 0:
			ns := s
			ns.stwReq = true
			ns.stwPC = 1
			add("STW:requestSTW", ns)
		case 1:
			switch s.m0State {
			case gmpIdle:
				ns := s
				ns.m0State = gmpDetachedSTW
				add("STW:detachM0(Idle->DetachedSTW)", ns)
			case gmpDetachedSysmon:
				if !s.retakePending {
					ns := s
					ns.m0State = gmpDetachedBoth
					add("STW:confirmM0(DetachedSysmon->DetachedBoth)", ns)
				}
			case gmpDetachedSTW, gmpDetachedBoth, gmpSTWParked:
				if !s.retakePending {
					ns := s
					ns.stwScan = true
					ns.stwPC = 2
					add("STW:confirmStopped->scanRoots", ns)
				}
			case gmpGo:
				// M0 parks at safepoint once it reaches Go (or in m0PC==4).
				if s.m0PC == 4 {
					ns := s
					ns.m0State = gmpSTWParked
					add("M0:gcSTWPark(atDone)", ns)
				}
			}
		case 2:
			// STW finishes scanning only if M0 did not illegally race past rtExitIdleM.
			ns := s
			ns.stwScan = false
			ns.stwReq = false
			ns.stwPC = 3
			add("STW:releaseSTW", ns)
		case 3:
			if s.m0State == gmpSTWParked && s.m0PC == 4 {
				ns := s
				ns.m0State = gmpGo
				add("M0:gcSTWResume(atDone)", ns)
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

	canFinish := make(map[reacquireState]bool, len(visited))
	rqueue := append([]reacquireState(nil), terminals...)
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

func runGMPReacquireSTWRetakeModel(t *testing.T) {
	t.Run("Fixed_AttachAfterExitIdle", func(t *testing.T) {
		states, viol, trace, live := exploreReacquireSTWRetake(reacquireFixed, false)
		if viol != "" || live || states < 10 {
			t.Fatalf("fixed reacquire/STW/sysmon model failed (%d states, viol=%q, livelock=%v)\ntrace: %s",
				states, viol, live, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed rtReacquirePFromSyscall + STW + Sysmon PASSED: %d states, 0 violations, 0 livelocks", states)
	})

	t.Run("Fixed_AlreadyAttachedP_DetachedSTW_SysmonRetakeRecovery", func(t *testing.T) {
		states, viol, trace, live := exploreReacquireSTWRetake(reacquireFixed, true)
		if viol != "" || live || states < 15 {
			t.Fatalf("fixed already-attached retake recovery failed (%d states, viol=%q, livelock=%v)\ntrace: %s",
				states, viol, live, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed already-attached DetachedSTW sysmon-retake recovery PASSED: %d states, 0 violations, 0 livelocks", states)
	})

	t.Run("Mutant1_OldDev_AttachPBeforeExitIdle_100PctCPULivelock", func(t *testing.T) {
		states, viol, trace, live := exploreReacquireSTWRetake(reacquireMutantOldDevAttachBeforeExitIdle, false)
		if !live {
			t.Fatalf("expected old-dev attach-before-exitIdle mutant to livelock (%d states, viol=%q)", states, viol)
		}
		t.Logf("Mutant 1 caught (%d states, rtExitIdleM livelock)\n  trace: %s", states, strings.Join(trace, " -> "))
	})

	t.Run("Mutant2_AttachBeforeExitIdle_ReturnsNilP", func(t *testing.T) {
		states, viol, trace, _ := exploreReacquireSTWRetake(reacquireMutantAttachBeforeExitWithExitHandleNoRecheck, false)
		if !strings.Contains(viol, "Invariant 1") {
			t.Fatalf("expected Invariant 1 nil-P violation, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant 2 caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("Mutant3_AlreadyAttachedRetake_OldDevNilPReturn", func(t *testing.T) {
		states, viol, trace, _ := exploreReacquireSTWRetake(reacquireMutantAttachBeforeExitWithExitHandleNoRecheck, true)
		if !strings.Contains(viol, "Invariant 1") {
			t.Fatalf("expected Invariant 1 nil-P violation on already-attached retake, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant 3 caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("Mutant4_ExitIdleIgnoresRetakePending_PStolenWhileInGo", func(t *testing.T) {
		states, viol, trace, live := exploreReacquireSTWRetake(reacquireMutantExitIdleIgnoresRetakePending, true)
		if !strings.Contains(viol, "Invariant 1") && !live {
			t.Fatalf("expected Invariant 1 violation when rtExitIdleM ignores retakePending, got viol=%q live=%v (%d states)", viol, live, states)
		}
		t.Logf("Mutant 4 caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})

	t.Run("Mutant5_ExitIdleOmitsPostCASSTWCheck_RunsDuringSTWScan", func(t *testing.T) {
		// Start from already-detached DetachedSTW so M0 loads obs=DetachedSTW,
		// STW confirms M0 without modifying cState and enters stwScan, and M0's
		// CAS(DetachedSTW -> Go) genuinely succeeds during stwScan.
		states, viol, trace, _ := exploreReacquireSTWRetake(reacquireMutantExitIdleOmitsPostCASSTWCheck, true)
		if !strings.Contains(viol, "Invariant 2") {
			t.Fatalf("expected Invariant 2 STW scan violation when post-CAS STW check is omitted, got viol=%q (%d states)", viol, states)
		}
		t.Logf("Mutant 5 caught (%d states): %s\n  trace: %s", states, viol, strings.Join(trace, " -> "))
	})
}
