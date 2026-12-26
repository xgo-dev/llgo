package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

type netpollScenario uint8

const (
	npScenarioNormalTimeout netpollScenario = iota
	npScenarioResetToD2
	npScenarioClearToZero
	npScenarioCloseAndReuse
)

type netpollMutant uint8

const (
	npMutantNone netpollMutant = iota
	npMutantNoSeqOrIdentityCheck
	npMutantArmBeforeLockNoClosingCheck
	npMutantNoCancelFlagBeforeArm
	npMutantResetRseqOnReuse
)

// netpollModelState models the concurrent interleaving of:
//   - SetDeadline(d1): AllocUnarmed -> LockPublish(rseq, rd=d1, rt=t1) -> ArmCancelable(t1)
//   - TimerFire(t1):   PopHeap(t1, snapSeq) -> CallbackLockCheck(t1, snapSeq)
//   - Adversary op:
//   - ResetToD2:    concurrent SetDeadline(d2) (may acquire rtPollLock before or after S1)
//   - ClearToZero:  concurrent SetDeadline(0)  (may acquire rtPollLock before or after S1)
//   - CloseAndReuse: pollUnblock (races at any step of S1) -> pollClose+Reuse
//     (after S1 returns, matching internal/poll fd.incref/decref, while TimerFire(t1)
//     remains concurrently in flight across Unblock, Close, and Reuse).
//
// Timer identity values: 0=none, 1=t1 (for d1), 2=t2 (for d2).
// Deadline values (rd):  0=cleared, 1=d1, 2=d2, -1=expired.
type netpollModelState struct {
	s1PC          uint8 // 0=init, 1=allocated/armedBeforeLock, 2=publishedUnderLock, 3=done
	advPC         uint8 // 0=init, 1=unblocked(closing=true), 2=closedAndReused/done
	tmPC          uint8 // 0=idle, 1=poppedInFlight, 2=callbackDone
	lastPublisher uint8 // 0=none, 1=S1 published last, 2=Adv published last

	closing  bool
	pdGen    uint8 // 1=initial fd, 2=recycled fd after Close+Reuse
	rseq     uint8 // monotonic read-deadline generation
	rd       int8  // 0=none, 1=d1, 2=d2, -1=expired
	rt       uint8 // 0=none, 1=t1, 2=t2
	waiterOn uint8 // 0=none, 1=d1, 2=d2/cleared/gen2
	wokenOn  uint8 // 0=none, 1=d1 waiter woken, 2=new/recycled waiter spuriously woken

	t1OnHeap   bool
	t1Canceled bool
	t1Seq      uint8
	snapSeq    uint8
}

func exploreNetpollDeadlineModel(sc netpollScenario, mut netpollMutant) (states int, violation string, trace []string) {
	init := netpollModelState{
		pdGen: 1,
		rseq:  1,
	}
	type parentInfo struct {
		prev  netpollModelState
		label string
		has   bool
	}
	visited := map[netpollModelState]parentInfo{init: {}}
	queue := []netpollModelState{init}

	buildTrace := func(st netpollModelState) []string {
		var rev []string
		for cur := st; ; {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	checkInvariants := func(s netpollModelState) string {
		// Invariant 1: Whenever Adv superseded S1 (lastPublisher==2) or pd was
		// recycled (pdGen==2), stale timer t1 must NEVER expire pd.rd to -1 or
		// wake the newer/recycled waiter.
		if s.wokenOn == 2 {
			return fmt.Sprintf("Invariant 1 violated: stale timer t1 spuriously woke waiter on new/recycled fd (rd=%d rt=%d rseq=%d gen=%d)",
				s.rd, s.rt, s.rseq, s.pdGen)
		}
		if sc == npScenarioResetToD2 && s.lastPublisher == 2 && s.rd == -1 {
			return fmt.Sprintf("Invariant 1 violated: stale timer t1 overwrote active d2 with rd=-1 (rt=%d rseq=%d)",
				s.rt, s.rseq)
		}
		if sc == npScenarioClearToZero && s.lastPublisher == 2 && s.rd == -1 {
			return fmt.Sprintf("Invariant 1 violated: stale timer t1 poisoned cleared deadline with rd=-1 (rt=%d rseq=%d)",
				s.rt, s.rseq)
		}
		if sc == npScenarioCloseAndReuse && s.pdGen == 2 && s.rd == -1 {
			return fmt.Sprintf("Invariant 1 violated: stale timer t1 expired recycled pollDesc gen=2 (rt=%d rseq=%d)",
				s.rt, s.rseq)
		}

		// Invariant 2: Once Unblock/Close (or a superseding Reset/Clear) AND S1
		// have both finished, t1 must NEVER remain leaked on the live timer heap.
		if sc == npScenarioCloseAndReuse && s.advPC >= 1 && s.s1PC == 3 && s.t1OnHeap {
			return fmt.Sprintf("Invariant 2 violated: t1 leaked on live timer heap after Unblock/Close (closing=%v gen=%d t1Canceled=%v)",
				s.closing, s.pdGen, s.t1Canceled)
		}
		if (sc == npScenarioResetToD2 || sc == npScenarioClearToZero) && s.lastPublisher == 2 && s.s1PC == 3 && s.t1OnHeap {
			return fmt.Sprintf("Invariant 2 violated: superseded timer t1 leaked on live timer heap (rt=%d t1Canceled=%v)",
				s.rt, s.t1Canceled)
		}
		return ""
	}

	hasNormalTerminal := false
	normalBadTerminal := false
	var normalBadState netpollModelState

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if v := checkInvariants(s); v != "" {
			return len(visited), v, buildTrace(s)
		}

		type edge struct {
			label string
			next  netpollModelState
		}
		var edges []edge
		add := func(label string, ns netpollModelState) {
			edges = append(edges, edge{label: label, next: ns})
		}

		// --- Actor 1: SetDeadline(d1) ---
		switch s.s1PC {
		case 0:
			ns := s
			ns.s1PC = 1
			if mut == npMutantArmBeforeLockNoClosingCheck {
				// Buggy pre-fix behavior: arm t1 onto live heap BEFORE holding rtPollLock.
				ns.t1OnHeap = true
				ns.t1Seq = s.rseq
				add("S1:mutantAllocAndArmBeforeLock(t1)", ns)
			} else {
				add("S1:allocUnarmed(t1)", ns)
			}
		case 1:
			ns := s
			if mut == npMutantArmBeforeLockNoClosingCheck {
				// Buggy pre-fix behavior: skips pd.closing check and overwrites pd.rd/pd.rt.
				ns.rseq++
				ns.rd = 1
				ns.rt = 1
				ns.t1Seq = ns.rseq
				ns.lastPublisher = 1
				ns.waiterOn = 1
				ns.s1PC = 3
				add("S1:mutantPublishWithoutClosingCheck(d1)", ns)
			} else {
				if s.closing {
					ns.s1PC = 3
					add("S1:lockObservedClosing->abort", ns)
				} else {
					ns.rseq++
					ns.rd = 1
					ns.rt = 1
					ns.t1Seq = ns.rseq
					ns.lastPublisher = 1
					ns.waiterOn = 1
					ns.s1PC = 2
					add("S1:lockPublish(rseq++,rd=d1,rt=t1)", ns)
				}
			}
		case 2:
			ns := s
			ns.s1PC = 3
			if mut == npMutantNoCancelFlagBeforeArm {
				// Buggy arm without checking t1.canceled under rtTimerLock.
				ns.t1OnHeap = true
				add("S1:mutantArmUnconditional(t1)", ns)
			} else if !s.t1Canceled {
				ns.t1OnHeap = true
				add("S1:armCancelable(t1)->pushed", ns)
			} else {
				add("S1:armCancelable(t1)->skippedCanceled", ns)
			}
		}

		// --- Actor 2: Timer thread firing t1 ---
		switch s.tmPC {
		case 0:
			if s.t1OnHeap {
				ns := s
				ns.t1OnHeap = false
				ns.tmPC = 1
				ns.snapSeq = s.t1Seq
				add("Timer:popHeap(t1,snapSeq)", ns)
			}
		case 1:
			ns := s
			ns.tmPC = 2
			switch mut {
			case npMutantNoSeqOrIdentityCheck:
				// Buggy pre-fix behavior: unconditionally expires pd.rd=-1 and wakes waiter.
				ns.rd = -1
				if ns.waiterOn != 0 {
					ns.wokenOn = ns.waiterOn
					ns.waiterOn = 0
				}
				add("Timer:mutantCallbackUnconditional(rd=-1)", ns)
			case npMutantResetRseqOnReuse:
				// Seq-only guard paired with rseq reset on pool reuse (ABA regression).
				if !s.closing && s.rseq == s.snapSeq {
					ns.rd = -1
					ns.rt = 0
					if ns.waiterOn != 0 {
						ns.wokenOn = ns.waiterOn
						ns.waiterOn = 0
					}
					add("Timer:callbackSeqOnlyMatched(rd=-1)", ns)
				} else {
					add("Timer:callbackSeqOnlyRejected", ns)
				}
			default:
				if !s.closing && s.rt == 1 && s.rseq == s.snapSeq {
					ns.rd = -1
					ns.rt = 0
					if ns.waiterOn != 0 {
						ns.wokenOn = ns.waiterOn
						ns.waiterOn = 0
					}
					add("Timer:callbackMatched(rd=-1,wake)", ns)
				} else {
					add("Timer:callbackStaleIgnored", ns)
				}
			}
		}

		// --- Actor 3: Adversarial concurrent operation ---
		switch sc {
		case npScenarioResetToD2:
			if s.advPC == 0 {
				ns := s
				ns.advPC = 2
				ns.rseq++
				ns.rd = 2
				oldRT := ns.rt
				ns.rt = 2
				ns.lastPublisher = 2
				ns.waiterOn = 2
				if oldRT == 1 {
					ns.t1Canceled = true
					ns.t1OnHeap = false
				}
				add("Adv:setDeadline(d2)+cancel(oldRT)", ns)
			}
		case npScenarioClearToZero:
			if s.advPC == 0 {
				ns := s
				ns.advPC = 2
				ns.rseq++
				ns.rd = 0
				oldRT := ns.rt
				ns.rt = 0
				ns.lastPublisher = 2
				ns.waiterOn = 2
				if oldRT == 1 {
					ns.t1Canceled = true
					ns.t1OnHeap = false
				}
				add("Adv:setDeadline(0)+cancel(oldRT)", ns)
			}
		case npScenarioCloseAndReuse:
			switch s.advPC {
			case 0:
				// pollUnblock / evict can race at ANY step of S1!
				ns := s
				ns.advPC = 1
				ns.closing = true
				ns.rseq++
				oldRT := ns.rt
				ns.rt = 0
				ns.waiterOn = 0
				if oldRT == 1 {
					ns.t1Canceled = true
					ns.t1OnHeap = false
				}
				add("Adv:pollUnblock+cancel(oldRT)", ns)
			case 1:
				// pollClose + pollOpen reuse occurs after in-flight SetDeadline returns
				// (per internal/poll fd.incref/decref), while TimerFire(t1) may still be
				// popped and in flight!
				if s.s1PC == 3 {
					ns := s
					ns.advPC = 2
					ns.closing = false
					ns.pdGen = 2
					ns.rd = 0
					ns.rt = 0
					ns.waiterOn = 2
					if mut == npMutantResetRseqOnReuse {
						// Buggy reuse zeroes rseq and resets to 1, colliding with t1's seq=2 after open!
						ns.rseq = 2
						add("Adv:mutantPollReuseResetRseq(gen=2,rseq=2)", ns)
					} else {
						ns.rseq++
						add("Adv:pollCloseAndReusePreserveRseq(gen=2,rseq++)", ns)
					}
				}
			}
		}

		if len(edges) == 0 && sc == npScenarioNormalTimeout {
			if s.s1PC == 3 && s.tmPC == 2 && s.rd == -1 && s.wokenOn == 1 && !s.t1OnHeap {
				hasNormalTerminal = true
			} else {
				normalBadTerminal = true
				normalBadState = s
			}
		}

		for _, e := range edges {
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = parentInfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	if sc == npScenarioNormalTimeout && (normalBadTerminal || !hasNormalTerminal) {
		return len(visited),
			fmt.Sprintf("Invariant 3 violated: normal timeout missed expiration/wakeup (state=%+v)", normalBadState),
			buildTrace(normalBadState)
	}
	return len(visited), "", nil
}

// TestFormalNetpollDeadlineSeqProtocol exhaustively model-checks the netpoll
// deadline timer protocol in runtime/netpoll.go and runtime/timer_api.go across
// SetDeadline(d1) x TimerFire(d1) x {NormalTimeout, SetDeadline(d2), Clear(0),
// Unblock+Close+Reuse} interleavings, verifying:
//  1. A stale timer callback from d1 never expires d2, a cleared deadline, or
//     a recycled pollDesc, and never wakes a newer waiter.
//  2. Canceling, unblocking, or closing a pollDesc never leaks an armed timer
//     on the heap.
//  3. An uncontested deadline always fires and wakes its waiter.
//  4. Four negative mutants (unguarded callback, pre-lock arming without
//     closing check, missing cancel-before-arm latch, and rseq reset on pool
//     reuse) all fail cleanly.
func TestFormalNetpollDeadlineSeqProtocol(t *testing.T) {
	scenarios := []struct {
		name string
		sc   netpollScenario
	}{
		{"NormalTimeout", npScenarioNormalTimeout},
		{"ResetToD2", npScenarioResetToD2},
		{"ClearToZero", npScenarioClearToZero},
		{"CloseAndReuse", npScenarioCloseAndReuse},
	}

	totalRefStates := 0
	for _, tc := range scenarios {
		t.Run("Reference_"+tc.name, func(t *testing.T) {
			states, viol, trace := exploreNetpollDeadlineModel(tc.sc, npMutantNone)
			if viol != "" {
				t.Fatalf("reference netpoll deadline protocol failed (%d states): %s\n  trace: %s",
					states, viol, strings.Join(trace, " -> "))
			}
			totalRefStates += states
			t.Logf("Reference %s PASSED: %d reachable states, 0 violations", tc.name, states)
		})
	}
	if totalRefStates < 40 {
		t.Fatalf("model state space suspiciously small (%d states)", totalRefStates)
	}

	mutants := []struct {
		name      string
		sc        netpollScenario
		mut       netpollMutant
		wantMatch string
	}{
		{"Mutant1a_NoSeqOrIdentityCheck_ResetToD2", npScenarioResetToD2, npMutantNoSeqOrIdentityCheck, "Invariant 1"},
		{"Mutant1b_NoSeqOrIdentityCheck_ClearToZero", npScenarioClearToZero, npMutantNoSeqOrIdentityCheck, "Invariant 1"},
		{"Mutant1c_NoSeqOrIdentityCheck_CloseAndReuse", npScenarioCloseAndReuse, npMutantNoSeqOrIdentityCheck, "Invariant 1"},
		{"Mutant2_ArmBeforeLockNoClosingCheck_CloseAndReuse", npScenarioCloseAndReuse, npMutantArmBeforeLockNoClosingCheck, "Invariant 2"},
		{"Mutant3_NoCancelFlagBeforeArm_CloseAndReuse", npScenarioCloseAndReuse, npMutantNoCancelFlagBeforeArm, "Invariant 2"},
		{"Mutant4_ResetRseqOnReuse_CloseAndReuse", npScenarioCloseAndReuse, npMutantResetRseqOnReuse, "Invariant 1"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			states, viol, trace := exploreNetpollDeadlineModel(tc.sc, tc.mut)
			if viol == "" {
				t.Fatalf("mutant %s unexpectedly passed (%d states)", tc.name, states)
			}
			if !strings.Contains(viol, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want %q", tc.name, viol, tc.wantMatch)
			}
			t.Logf("mutant %s caught cleanly (%d states): %s\n  trace: %s",
				tc.name, states, viol, strings.Join(trace, " -> "))
		})
	}
}
