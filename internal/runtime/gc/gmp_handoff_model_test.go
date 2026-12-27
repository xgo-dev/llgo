// Exhaustive BFS formal model verifying LLGo's decoupled G/M/P scheduler,
// blocking syscall P handoff (entersyscall + entersyscallblock), lazy sysmon
// retake, P-waiter anti-livelock reacquisition, and STW GC root safety.
//
// Scenario (1 P, M0 running G0 -> syscall waiting on G1, M1 replacement worker,
// lazy sysmon, and an independent STW GC cycle interleaving at any point):
//   - Invariant 1: At most one M holds proc0; runningPMask matches pOwner; any M
//     executing Go owns proc0.
//   - Invariant 2: Confirmed Ms never execute Go during STW; STW never scans
//     while sysmonInRetake or M0.retakePending > 0.
//   - Invariant 3: Multi-step STW scanner observes every live root (M0's
//     syscall root and G1's work root).
//   - Progress: Every reachable state can reach the terminal state (G1 done,
//     M0 finished, M1 parked, STW complete).
//
// Mutants: (1) no sysmon retake -> deadlock; (2) detach P before CAS -> Inv 1;
// (3) exitsyscall ignores retakePending -> Inv 1; (4) clear root before
// reacquire -> Inv 3; (5) worker ignores rtPWaiters -> deadlock.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type gmpCState uint8

const (
	gmpGo gmpCState = iota
	gmpInC
	gmpDetachedSTW
	gmpIdle
	gmpSTWParked
	gmpDetachedSysmon
	gmpDetachedBoth
)

type gmpM0PC uint8

const (
	gm0Start gmpM0PC = iota
	gm0InSyscallWait
	gm0BlockDetachP
	gm0ExitFastCAS
	gm0ExitWaitRetake
	gm0ExitWaitSTW
	gm0ExitReacquireP
	gm0RunPostSyscallGo
	gm0Done
)

type gmpM1PC uint8

const (
	gm1Parked gmpM1PC = iota
	gm1AcquireP
	gm1RunG1
	gm1HoldPAfterG1
	gm1Done
)

type gmpSysmonPC uint8

const (
	gsysIdle gmpSysmonPC = iota
	gsysClaimedCAS
	gsysReleasedP
	gsysDone
)

type gmpSTWPC uint8

const (
	gstwIdle gmpSTWPC = iota
	gstwConfirmM0
	gstwConfirmM1
	gstwScanM0Root
	gstwScanG1Root
	gstwVerify
	gstwRelease
	gstwDone
)

type gmpMutant uint8

const (
	gmpMutantNone gmpMutant = iota
	gmpMutantNoSysmonRetake
	gmpMutantSplitDetachBeforeCAS
	gmpMutantExitIgnoresRetakePending
	gmpMutantClearRootBeforeReacquire
	gmpMutantWorkerIgnoresPWaiters
)

type gmpState struct {
	m0State         gmpCState
	m0PC            gmpM0PC
	m0HasP          bool
	m0RetakePending bool
	m0RootAlive     bool
	m0RootPublished bool

	m1State gmpCState
	m1PC    gmpM1PC
	m1HasP  bool

	sysPC          gmpSysmonPC
	sysmonInRetake bool

	stwPC         gmpSTWPC
	stwActive     bool
	gcConfirmedM0 bool
	gcConfirmedM1 bool
	seenM0Root    bool
	seenG1Root    bool

	pOwner          int8 // -1=none, 0=M0, 1=M1
	runningPMask    bool
	pWaiters        uint8
	pYieldTickets   uint8
	workerWoken     bool
	g1Queued        bool
	g1Done          bool
	g1RootAlive     bool
	wantEagerBlock  bool
	mutantStolePBit bool
}

func (s gmpState) isTerminal() bool {
	return s.m0PC == gm0Done &&
		s.m1PC == gm1Done &&
		s.g1Done &&
		s.stwPC == gstwDone &&
		!s.stwActive &&
		!s.sysmonInRetake &&
		!s.m0RetakePending
}

func (s gmpState) checkInvariants() string {
	if s.m0HasP && s.m1HasP {
		return "Invariant 1 (P Mutual Exclusion): both M0 and M1 claim proc0"
	}
	if (s.pOwner == 0) != s.m0HasP || (s.pOwner == 1) != s.m1HasP {
		return fmt.Sprintf("Invariant 1 (P Ownership): pOwner=%d disagrees with m0HasP=%v m1HasP=%v", s.pOwner, s.m0HasP, s.m1HasP)
	}
	if s.runningPMask != (s.pOwner != -1) {
		return fmt.Sprintf("Invariant 1 (runningPMask): runningPMask=%v disagrees with pOwner=%d", s.runningPMask, s.pOwner)
	}
	if s.pYieldTickets > s.pWaiters {
		return fmt.Sprintf("Invariant 1 (Yield Ticket Bound): pYieldTickets=%d > pWaiters=%d", s.pYieldTickets, s.pWaiters)
	}
	m0ExecGo := s.m0PC == gm0RunPostSyscallGo && s.m0State == gmpGo
	m1ExecGo := s.m1PC == gm1RunG1 && s.m1State == gmpGo
	if m0ExecGo && (!s.m0HasP || s.pOwner != 0) {
		return fmt.Sprintf("Invariant 1 (Execution Authority): M0 running Go without proc0 (m0State=%d m0HasP=%v pOwner=%d)", s.m0State, s.m0HasP, s.pOwner)
	}
	if m1ExecGo && (!s.m1HasP || s.pOwner != 1) {
		return fmt.Sprintf("Invariant 1 (Execution Authority): M1 running Go without proc0 (m1HasP=%v pOwner=%d)", s.m1HasP, s.pOwner)
	}
	if m0ExecGo && m1ExecGo {
		return "Invariant 1 (Execution Authority): M0 and M1 both executing Go on 1 P"
	}
	if s.gcConfirmedM0 && m0ExecGo {
		return fmt.Sprintf("Invariant 2 (STW Consistency): M0 executing Go while gcConfirmedM0=true (m0State=%d)", s.m0State)
	}
	if s.gcConfirmedM1 && m1ExecGo {
		return fmt.Sprintf("Invariant 2 (STW Consistency): M1 executing Go while gcConfirmedM1=true (m1State=%d)", s.m1State)
	}
	inScan := s.stwPC == gstwScanM0Root || s.stwPC == gstwScanG1Root || s.stwPC == gstwVerify
	if inScan && (s.sysmonInRetake || s.m0RetakePending) {
		return fmt.Sprintf("Invariant 2 (STW Retake Sync): STW scanning while sysmonInRetake=%v m0RetakePending=%v", s.sysmonInRetake, s.m0RetakePending)
	}
	if s.stwPC == gstwVerify {
		if s.m0RootAlive && !s.seenM0Root {
			return fmt.Sprintf("Invariant 3 (Root Safety): STW missed live M0 syscall root (m0PC=%d m0State=%d pub=%v)", s.m0PC, s.m0State, s.m0RootPublished)
		}
		if s.g1RootAlive && !s.seenG1Root {
			return "Invariant 3 (Root Safety): STW missed live G1 work root"
		}
	}
	return ""
}

type gmpEdge struct {
	label string
	next  gmpState
}

func gmpNextStates(s gmpState, mut gmpMutant) []gmpEdge {
	var out []gmpEdge
	add := func(label string, ns gmpState) {
		out = append(out, gmpEdge{label: label, next: ns})
	}

	// --- M0 transitions ---
	switch s.m0PC {
	case gm0Start:
		if s.stwActive {
			// Cooperative STW park before entering syscall.
			if s.m0State == gmpGo {
				ns := s
				ns.m0State = gmpSTWParked
				add("M0:gcSTWPark(atStart)", ns)
			}
			break
		}
		if s.m0State == gmpSTWParked {
			ns := s
			ns.m0State = gmpGo
			add("M0:gcSTWResume(atStart)", ns)
			break
		}
		// Branch A: entersyscall() fast path (proc0 stays attached; sysmon must retake).
		nsFast := s
		nsFast.m0State = gmpInC
		nsFast.m0RootAlive = true
		nsFast.m0RootPublished = true
		nsFast.m0PC = gm0InSyscallWait
		add("M0:entersyscall(cGo->cInC)", nsFast)

		// Branch B: entersyscallblock() eager P handoff.
		if mut != gmpMutantNoSysmonRetake && mut != gmpMutantSplitDetachBeforeCAS &&
			mut != gmpMutantExitIgnoresRetakePending && mut != gmpMutantWorkerIgnoresPWaiters {
			nsBlock := s
			nsBlock.wantEagerBlock = true
			nsBlock.m0RetakePending = true
			nsBlock.m0State = gmpDetachedSysmon
			nsBlock.m0RootAlive = true
			nsBlock.m0RootPublished = true
			nsBlock.m0PC = gm0BlockDetachP
			add("M0:entersyscallblock(setDetachedSysmon+pending)", nsBlock)
		}

	case gm0BlockDetachP:
		ns := s
		if ns.m0HasP {
			ns.m0HasP = false
			ns.pOwner = -1
			ns.runningPMask = false
		}
		ns.workerWoken = true
		ns.m0RetakePending = false
		ns.m0PC = gm0InSyscallWait
		add("M0:entersyscallblockReleaseP+wakeM1", ns)

	case gm0InSyscallWait:
		// Kernel syscall unblocks once G1 finishes writing stdin EOF, OR an
		// independent syscall returns right as sysmon is mid-retake
		// (gsysClaimedCAS), directly exercising the retakePending race.
		if s.g1Done || s.sysPC == gsysClaimedCAS {
			ns := s
			ns.m0PC = gm0ExitFastCAS
			add("M0:syscallReturned", ns)
		}

	case gm0ExitFastCAS:
		if mut == gmpMutantSplitDetachBeforeCAS && s.mutantStolePBit {
			ns := s
			ns.m0State = gmpGo
			ns.m0PC = gm0RunPostSyscallGo
			add("M0:mutantFastCAS(sawCInC_afterPStolen)->RunGo", ns)
		} else if s.m0State == gmpInC {
			ns := s
			ns.m0State = gmpGo
			ns.m0PC = gm0RunPostSyscallGo
			add("M0:exitsyscallFastCAS(cInC->cGo)", ns)
		} else {
			ns := s
			if mut == gmpMutantClearRootBeforeReacquire {
				ns.m0RootPublished = false
			}
			ns.m0PC = gm0ExitWaitRetake
			add("M0:exitsyscallFastCASFailed->Slow", ns)
		}

	case gm0ExitWaitRetake:
		if mut == gmpMutantExitIgnoresRetakePending && s.m0RetakePending && s.m0HasP {
			ns := s
			ns.m0State = gmpGo
			ns.m0PC = gm0RunPostSyscallGo
			add("M0:mutantIgnoreRetakePending->ReclaimP0", ns)
		} else if !s.m0RetakePending {
			ns := s
			ns.m0PC = gm0ExitWaitSTW
			add("M0:retakePendingClear->WaitSTW", ns)
		}

	case gm0ExitWaitSTW:
		if !s.stwActive {
			if s.m0State == gmpDetachedSTW && s.m0HasP {
				ns := s
				ns.m0State = gmpGo
				ns.m0PC = gm0RunPostSyscallGo
				add("M0:slowReclaimOwnP(cDetachedSTW->cGo)", ns)
			} else if s.m0State == gmpDetachedSysmon || s.m0State == gmpDetachedBoth || s.m0State == gmpIdle {
				ns := s
				ns.m0State = gmpIdle
				ns.pWaiters++
				if ns.pYieldTickets < ns.pWaiters {
					ns.pYieldTickets++
				}
				ns.m0PC = gm0ExitReacquireP
				add("M0:enterReacquireP(cIdle,pWaiters++,ticket++)", ns)
			}
		}

	case gm0ExitReacquireP:
		if !s.stwActive && !s.gcConfirmedM0 && s.pOwner == -1 && !s.runningPMask {
			ns := s
			ns.pOwner = 0
			ns.m0HasP = true
			ns.runningPMask = true
			if ns.pWaiters > 0 {
				ns.pWaiters--
			}
			if ns.pYieldTickets > ns.pWaiters {
				ns.pYieldTickets = ns.pWaiters
			}
			ns.m0State = gmpGo
			ns.m0PC = gm0RunPostSyscallGo
			add("M0:reacquiredP0(cIdle->cGo)", ns)
		}

	case gm0RunPostSyscallGo:
		if s.stwActive {
			if s.m0State == gmpGo {
				ns := s
				ns.m0State = gmpSTWParked
				add("M0:gcSTWPark(postSyscall)", ns)
			}
			break
		}
		if s.m0State == gmpSTWParked {
			ns := s
			ns.m0State = gmpGo
			add("M0:gcSTWResume(postSyscall)", ns)
			break
		}
		ns := s
		ns.m0RootAlive = false
		ns.m0RootPublished = false
		if ns.m0HasP {
			ns.m0HasP = false
			ns.pOwner = -1
			ns.runningPMask = false
		}
		ns.m0State = gmpIdle
		ns.m0PC = gm0Done
		add("M0:finishGo+releaseP0", ns)
	}

	// --- Sysmon transitions ---
	if mut != gmpMutantNoSysmonRetake && !s.wantEagerBlock {
		switch s.sysPC {
		case gsysIdle:
			if !s.stwActive && (s.m0State == gmpInC || s.m0State == gmpDetachedSTW) && s.m0HasP && s.g1Queued {
				if mut == gmpMutantSplitDetachBeforeCAS {
					ns := s
					ns.m0HasP = false
					ns.pOwner = -1
					ns.runningPMask = false
					ns.workerWoken = true
					ns.mutantStolePBit = true
					ns.sysPC = gsysClaimedCAS
					add("sysmon:mutantDetachPBeforeCAS", ns)
				} else {
					ns := s
					ns.sysmonInRetake = true
					ns.m0RetakePending = true
					ns.m0State = gmpDetachedSysmon
					ns.sysPC = gsysClaimedCAS
					add("sysmon:CAS(cInC/cDetachedSTW->cDetachedSysmon)+pending", ns)
				}
			}
		case gsysClaimedCAS:
			ns := s
			if mut == gmpMutantSplitDetachBeforeCAS {
				ns.m0State = gmpDetachedSysmon
				ns.mutantStolePBit = false
				ns.sysPC = gsysDone
				add("sysmon:mutantSetDetachedLate", ns)
			} else {
				if ns.m0HasP {
					ns.m0HasP = false
					ns.pOwner = -1
					ns.runningPMask = false
				}
				ns.m0RetakePending = false
				ns.sysmonInRetake = false
				ns.sysPC = gsysReleasedP
				add("sysmon:detachP0ToIdle+clearPending", ns)
			}
		case gsysReleasedP:
			ns := s
			ns.workerWoken = true
			ns.sysPC = gsysDone
			add("sysmon:rtWakeP->wakeM1", ns)
		}
	}

	// --- M1 (dynamic replacement worker) transitions ---
	switch s.m1PC {
	case gm1Parked:
		if s.workerWoken && !s.stwActive && !s.gcConfirmedM1 {
			ns := s
			ns.m1State = gmpGo
			ns.m1PC = gm1AcquireP
			add("M1:wokenByWakeP(rtExitIdleM)", ns)
		}

	case gm1AcquireP:
		if s.stwActive {
			if s.m1State == gmpGo {
				ns := s
				ns.m1State = gmpSTWParked
				add("M1:gcSTWPark(beforeAcquireP)", ns)
			}
			break
		}
		if s.m1State == gmpSTWParked {
			ns := s
			ns.m1State = gmpGo
			add("M1:gcSTWResume(beforeAcquireP)", ns)
			break
		}
		if s.pOwner == -1 && !s.runningPMask {
			ns := s
			ns.pOwner = 1
			ns.m1HasP = true
			ns.runningPMask = true
			ns.m1PC = gm1RunG1
			add("M1:rtAcquireIdleP(proc0)->RunG1", ns)
		}

	case gm1RunG1:
		if s.stwActive {
			if s.m1State == gmpGo {
				ns := s
				ns.m1State = gmpSTWParked
				add("M1:gcSTWPark(duringG1)", ns)
			}
			break
		}
		if s.m1State == gmpSTWParked {
			ns := s
			ns.m1State = gmpGo
			add("M1:gcSTWResume(duringG1)", ns)
			break
		}
		// M1 executes G1 (io.Copy stdin -> closes pipe -> unblocks M0's wait4).
		ns := s
		ns.g1Queued = false
		ns.g1Done = true
		ns.g1RootAlive = false
		ns.m1PC = gm1HoldPAfterG1
		add("M1:finishG1(unblocksM0Syscall)", ns)

	case gm1HoldPAfterG1:
		if s.stwActive {
			if s.m1State == gmpGo {
				ns := s
				ns.m1State = gmpSTWParked
				add("M1:gcSTWPark(afterG1)", ns)
			}
			break
		}
		if s.m1State == gmpSTWParked {
			ns := s
			ns.m1State = gmpGo
			add("M1:gcSTWResume(afterG1)", ns)
			break
		}
		if mut == gmpMutantWorkerIgnoresPWaiters {
			if s.m0PC == gm0Done {
				ns := s
				ns.m1HasP = false
				ns.pOwner = -1
				ns.runningPMask = false
				ns.m1State = gmpIdle
				ns.m1PC = gm1Done
				add("M1:mutantOnlyReleaseAfterM0Done", ns)
			}
		} else {
			ns := s
			if ns.pYieldTickets > 0 {
				ns.pYieldTickets--
			}
			if ns.m1HasP {
				ns.m1HasP = false
				ns.pOwner = -1
				ns.runningPMask = false
			}
			ns.m1State = gmpIdle
			ns.m1PC = gm1Done
			add("M1:claimTicketOrIdleReleaseP->ParkIdle", ns)
		}
	}

	// --- Independent STW GC collector (1 cycle, may trigger at any point) ---
	switch s.stwPC {
	case gstwIdle:
		ns := s
		ns.stwActive = true
		ns.stwPC = gstwConfirmM0
		add("STW:requestSTW", ns)

	case gstwConfirmM0:
		if s.sysmonInRetake {
			break
		}
		switch s.m0State {
		case gmpInC:
			ns := s
			ns.m0State = gmpDetachedSTW
			ns.gcConfirmedM0 = true
			ns.stwPC = gstwConfirmM1
			add("STW:confirmM0(cInC->cDetachedSTW)", ns)
		case gmpDetachedSysmon:
			if !s.m0RetakePending {
				ns := s
				ns.m0State = gmpDetachedBoth
				ns.gcConfirmedM0 = true
				ns.stwPC = gstwConfirmM1
				add("STW:confirmM0(cDetachedSysmon->cDetachedBoth)", ns)
			}
		case gmpIdle:
			ns := s
			ns.m0State = gmpDetachedSTW
			ns.gcConfirmedM0 = true
			ns.stwPC = gstwConfirmM1
			add("STW:confirmM0(cIdle->cDetachedSTW)", ns)
		case gmpSTWParked, gmpDetachedSTW, gmpDetachedBoth:
			ns := s
			ns.gcConfirmedM0 = true
			ns.stwPC = gstwConfirmM1
			add("STW:confirmM0ParkedOrDetached", ns)
		}

	case gstwConfirmM1:
		switch s.m1State {
		case gmpIdle:
			ns := s
			ns.m1State = gmpDetachedSTW
			ns.gcConfirmedM1 = true
			ns.seenM0Root = false
			ns.seenG1Root = false
			ns.stwPC = gstwScanM0Root
			add("STW:confirmM1(cIdle->cDetachedSTW)", ns)
		case gmpSTWParked, gmpDetachedSTW:
			ns := s
			ns.gcConfirmedM1 = true
			ns.seenM0Root = false
			ns.seenG1Root = false
			ns.stwPC = gstwScanM0Root
			add("STW:confirmM1ParkedOrDetached", ns)
		}

	case gstwScanM0Root:
		ns := s
		if ns.m0RootPublished {
			ns.seenM0Root = true
		}
		ns.stwPC = gstwScanG1Root
		add("STW:scanM0SyscallRoot", ns)

	case gstwScanG1Root:
		ns := s
		if ns.g1RootAlive {
			ns.seenG1Root = true
		}
		ns.stwPC = gstwVerify
		add("STW:scanG1WorkRoot", ns)

	case gstwVerify:
		ns := s
		ns.stwPC = gstwRelease
		add("STW:rootsVerifiedOK", ns)

	case gstwRelease:
		ns := s
		ns.gcConfirmedM0 = false
		ns.gcConfirmedM1 = false
		ns.stwActive = false
		ns.stwPC = gstwDone
		add("STW:releaseSTW", ns)
	}

	return out
}

type gmpBFSReport struct {
	states         int
	violation      string
	violationTrace []string
	deadlockState  *gmpState
	deadlockTrace  []string
}

func exploreGMPHandoffModel(mut gmpMutant) gmpBFSReport {
	init := gmpState{
		m0State:      gmpGo,
		m0PC:         gm0Start,
		m0HasP:       true,
		m1State:      gmpIdle,
		m1PC:         gm1Parked,
		sysPC:        gsysIdle,
		stwPC:        gstwIdle,
		pOwner:       0,
		runningPMask: true,
		g1Queued:     true,
		g1RootAlive:  true,
	}
	type pinfo struct {
		prev  gmpState
		label string
		has   bool
	}
	visited := map[gmpState]pinfo{init: {}}
	queue := []gmpState{init}
	revAdj := make(map[gmpState][]gmpState)
	var terminals []gmpState

	traceOf := func(target gmpState) []string {
		var rev []string
		cur := target
		for {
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

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if viol := cur.checkInvariants(); viol != "" {
			return gmpBFSReport{
				states:         len(visited),
				violation:      viol,
				violationTrace: traceOf(cur),
			}
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range gmpNextStates(cur, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[gmpState]bool, len(visited))
	rqueue := append([]gmpState(nil), terminals...)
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
			sCopy := st
			return gmpBFSReport{
				states:        len(visited),
				deadlockState: &sCopy,
				deadlockTrace: traceOf(st),
			}
		}
	}
	return gmpBFSReport{states: len(visited)}
}

// TestFormalModel_GMPSyscallHandoffAndSysmon explores ALL interleavings of
// entersyscall / entersyscallblock x sysmon retake x rtAcquireIdleP x
// exitsyscall x rtPWaiters x STW GC and confirms all 5 negative mutants fail.
func TestFormalModel_GMPSyscallHandoffAndSysmon(t *testing.T) {
	rep := exploreGMPHandoffModel(gmpMutantNone)
	if rep.violation != "" {
		t.Fatalf("reference GMP handoff protocol violated safety (%d states): %s\ntrace: %s",
			rep.states, rep.violation, strings.Join(rep.violationTrace, " -> "))
	}
	if rep.deadlockState != nil {
		t.Fatalf("reference GMP handoff protocol deadlocked (%d states): %+v\ntrace: %s",
			rep.states, *rep.deadlockState, strings.Join(rep.deadlockTrace, " -> "))
	}
	if rep.states < 200 {
		t.Fatalf("state space unexpectedly small (%d states)", rep.states)
	}
	t.Logf("GMP Syscall Handoff x Sysmon x STW formal model PASSED: %d reachable states, 0 violations, 100%% terminal-reachable", rep.states)

	mutants := []struct {
		name         string
		mut          gmpMutant
		wantDeadlock bool
		wantMatch    string
	}{
		{"Mutant1_NoSysmonRetake_Wait4Deadlock", gmpMutantNoSysmonRetake, true, ""},
		{"Mutant2_SplitDetachPBeforeCAS_ExecAuthority", gmpMutantSplitDetachBeforeCAS, false, "Invariant 1"},
		{"Mutant3_ExitIgnoresRetakePending_ExecAuthority", gmpMutantExitIgnoresRetakePending, false, "Invariant 1"},
		{"Mutant4_ClearRootBeforeReacquire_ScannerMiss", gmpMutantClearRootBeforeReacquire, false, "Invariant 3"},
		{"Mutant5_WorkerIgnoresPWaiters_LivelockDeadlock", gmpMutantWorkerIgnoresPWaiters, true, ""},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			mrep := exploreGMPHandoffModel(tc.mut)
			if tc.wantDeadlock {
				if mrep.deadlockState == nil {
					t.Fatalf("mutant %s unexpectedly finished without deadlock (%d states)", tc.name, mrep.states)
				}
				t.Logf("mutant %s deadlock caught (%d states)\n  trace: %s",
					tc.name, mrep.states, strings.Join(mrep.deadlockTrace, " -> "))
				return
			}
			if mrep.violation == "" {
				t.Fatalf("mutant %s unexpectedly passed safety invariants (%d states)", tc.name, mrep.states)
			}
			if !strings.Contains(mrep.violation, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want match %q", tc.name, mrep.violation, tc.wantMatch)
			}
			t.Logf("mutant %s rejected cleanly (%s)\n  counterexample (%d steps): %s",
				tc.name, mrep.violation, len(mrep.violationTrace), strings.Join(mrep.violationTrace, " -> "))
		})
	}
	t.Run("MainM_ChildBlockingC_NoMainGTrap", runGMPMainMChildBlockingCModel)
	t.Run("ReacquireP_STW_SysmonRetake_NoLivelock", runGMPReacquireSTWRetakeModel)
}
