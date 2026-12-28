package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

// Exhaustive explicit-state BFS formal model of the 2-word (m.cState, m.cSlow)
// asymmetric memory-barrier C-call boundary protocol (Linux sys_membarrier
// PRIVATE_EXPEDITED and Windows FlushProcessWriteBuffers).
//
// Models real weak-memory hardware behavior (ARM64 & x86-64 TSO):
//   - Buffered monotonic stores from mutator M0 to m.cState (m0StateLocal vs m0StateMem).
//   - Buffered prior Go shadow-root / heap writes on M0 before entering C
//     (m0HeapWritten vs m0HeapVisibleToSTW).
//   - Stale-cache visibility of m.cSlow on M0 (m0CSlowVis vs m0CSlowMem) until
//     spontaneous propagation or an asymmetric barrier IPI flushes all cores.
//   - Acquire visibility of STW heap metadata mutations on M0 (stwHeapMod vs m0SawSTWHeap).
//   - Concurrent sysmon P-retake (and retake abort), C->Go callback reentry
//     (cgocallbackEnter -> exitsyscall), and back-to-back STW GC cycles.
//
// Safety invariants verified on EVERY reachable state:
//   - Invariant 1 (Execution Authority): proc0 has at most one owner; any M
//     executing Go code (M0 Go body, M0 C->Go callback, or M1 Go body) owns proc0.
//   - Invariant 2 (STW Exclusion): While STW has confirmed M0 stopped, M0
//     never executes Go code or mutates Go heap/root state.
//   - Invariant 3 (Enter Root Visibility): Whenever STW scans M0, every Go
//     shadow-root write issued by M0 prior to entering C is globally visible.
//   - Invariant 4 (Exit Acquire Visibility): Whenever M0 executes Go code after
//     STW mutated heap metadata, M0 has executed a full Acquire/SeqCst barrier.
//   - Progress (Zero Deadlock): From every reachable state, a finite path
//     reaches a terminal state where M0, sysmon, and M1 all complete.

const (
	asymCSlowSysmon      uint8 = 1 << 0
	asymCSlowSTW         uint8 = 1 << 1
	asymCSlowNeedAcquire uint8 = 1 << 2
)

type asymCState uint8

const (
	asymCGo asymCState = iota
	asymCInC
	asymCIdle
	asymCSTWParked
)

type asymM0PC uint8

const (
	am0Start asymM0PC = iota
	am0InC
	am0CBEnterCAS   // C->Go callback calls exitsyscall() (CAS InC->Go + cSlow check)
	am0CBSlow       // C->Go callback in exitsyscallSlow
	am0CBRunGo      // C->Go callback executing Go body, then SeqCst store InC
	am0ExitE1       // E1: monotonic store m.cState = Go (buffered)
	am0ExitE2       // E2: monotonic load m.cSlow (can read stale visible bits)
	am0ExitSlowLoop // exitsyscallSlow loop: wait retakePending, park on STW, clear NeedAcquire, reacquire P
	am0ExitSlowPark // parked in STW inside exitsyscallSlow (m.cState = STWParked)
	am0ExitReacqP   // reacquiring proc0 from mCStateIdle
	am0RunGo        // executing Go code after C return (checks all 4 invariants!)
	am0Done
)

type asymSysmonPC uint8

const (
	asysIdle asymSysmonPC = iota
	asysSetSlow
	asysBarrier
	asysRecheck
	asysStealP
	asysDone
)

type asymM1PC uint8

const (
	am1Idle asymM1PC = iota
	am1RunGo
	am1STWSetSlow
	am1STWPreBarrier
	am1STWWaitM0
	am1STWPostBarrier
	am1STWScan
	am1STWRelease
	am1Done
)

type asymMutant uint8

const (
	asymMutantNone asymMutant = iota
	asymMutantOmitSysmonBarrier
	asymMutantOmitSTWPreBarrier
	asymMutantReorderExitE1E2
	asymMutantOmitSTWPostBarrier
	asymMutantOmitNeedAcquire
	asymMutantSkipCallbackCSlowCheck
	asymMutantSkipRetakePendingWait
)

type asymState struct {
	// Mutator M0 state and weak-memory buffers
	m0PC               asymM0PC
	m0StateLocal       asymCState
	m0StateMem         asymCState
	m0CSlowMem         uint8
	m0CSlowVis         uint8
	m0HasP             bool
	m0InSyscallDet     bool
	m0HeapWritten      bool
	m0HeapVisibleToSTW bool
	m0SawSTWHeap       bool
	m0DidCallback      bool
	m0CallsDone        uint8
	m0CbReturnToC      bool // distinguishes exitsyscallSlow invoked from C->Go callback vs C return
	m0MutantSawSlow0   bool // used by Mutant3 (reordered E2 before E1)

	// Sysmon state
	sysPC         asymSysmonPC
	retakePending bool
	sysmonInRet   bool

	// Competing M1 + STW collector state
	m1PC          asymM1PC
	m1HasP        bool
	pOwner        int8
	stwActive     bool
	gcConfirmedM0 bool
	stwHeapMod    bool
	stwCount      uint8
}

func (s asymState) isTerminal() bool {
	return s.m0PC == am0Done &&
		(s.sysPC == asysIdle || s.sysPC == asysDone) &&
		s.m1PC == am1Done &&
		!s.stwActive && !s.retakePending && !s.sysmonInRet
}

func (s asymState) checkInvariants() string {
	m0ExecGo := s.m0PC == am0RunGo || s.m0PC == am0CBRunGo
	m1ExecGo := s.m1PC == am1RunGo

	if s.m0HasP && s.m1HasP {
		return "Invariant 1 (Execution Authority): both M0 and M1 claim proc0"
	}
	if m0ExecGo && (!s.m0HasP || s.pOwner != ownerM0) {
		return fmt.Sprintf("Invariant 1 (Execution Authority): M0 executing Go without proc0 (m0PC=%d m0HasP=%v pOwner=%d)", s.m0PC, s.m0HasP, s.pOwner)
	}
	if m1ExecGo && (!s.m1HasP || s.pOwner != ownerM1) {
		return fmt.Sprintf("Invariant 1 (Execution Authority): M1 executing Go without proc0 (m1HasP=%v pOwner=%d)", s.m1HasP, s.pOwner)
	}
	if m0ExecGo && m1ExecGo {
		return "Invariant 1 (Execution Authority): M0 and M1 simultaneously executing Go on 1 P"
	}
	if s.gcConfirmedM0 && m0ExecGo {
		return fmt.Sprintf("Invariant 2 (STW Exclusion): M0 executing Go while gcConfirmedM0=true (m0PC=%d stwActive=%v)", s.m0PC, s.stwActive)
	}
	if s.m1PC == am1STWScan && s.m0HeapWritten && !s.m0HeapVisibleToSTW {
		return "Invariant 3 (Enter Root Visibility): STW scanned M0 before buffered shadow-root write drained"
	}
	if m0ExecGo && s.stwHeapMod && !s.m0SawSTWHeap {
		return fmt.Sprintf("Invariant 4 (Exit Acquire Visibility): M0 entered Go after STW without Acquire barrier (m0PC=%d)", s.m0PC)
	}
	return ""
}

type asymEdge struct {
	label string
	next  asymState
}

// flushAsymBarrier models OS IPI membarrier / FlushProcessWriteBuffers:
// drains all architecturally retired M0 store-buffer writes to memory and
// forces all memory writes to m0.cSlow to become visible to M0.
func flushAsymBarrier(ns asymState) asymState {
	ns.m0StateMem = ns.m0StateLocal
	ns.m0HeapVisibleToSTW = ns.m0HeapWritten
	ns.m0CSlowVis = ns.m0CSlowMem
	return ns
}

// seqCstFenceM0 models M0 executing a full SeqCst operation (CAS / StoreSeq / LoadSeq)
// in exitsyscall / exitsyscallSlow / cgocallbackExit.
func seqCstFenceM0(ns asymState) asymState {
	ns.m0StateMem = ns.m0StateLocal
	ns.m0HeapVisibleToSTW = ns.m0HeapWritten
	ns.m0CSlowVis = ns.m0CSlowMem
	if ns.stwHeapMod {
		ns.m0SawSTWHeap = true
	}
	return ns
}

func asymNextStates(s asymState, mut asymMutant) []asymEdge {
	var out []asymEdge
	add := func(label string, ns asymState) {
		out = append(out, asymEdge{label: label, next: ns})
	}

	// --- Hardware background store-buffer drain / cache propagation ---
	// Models out-of-order draining on ARM64: m0StateMem can drain independently
	// of m0HeapVisibleToSTW!
	if s.m0StateMem != s.m0StateLocal {
		ns := s
		ns.m0StateMem = ns.m0StateLocal
		add("HW:drainM0CState", ns)
	}
	if s.m0HeapWritten && !s.m0HeapVisibleToSTW {
		ns := s
		ns.m0HeapVisibleToSTW = true
		add("HW:drainM0HeapRoot", ns)
	}
	if s.m0CSlowVis != s.m0CSlowMem {
		ns := s
		ns.m0CSlowVis = ns.m0CSlowMem
		add("HW:propagateCSlowToM0", ns)
	}

	// --- M0 transitions ---
	switch s.m0PC {
	case am0Start:
		// Write Go shadow-root (buffered on ARM64) and enter C via monotonic store
		// m.cState = InC (buffered).
		ns := s
		ns.m0HeapWritten = true
		ns.m0HeapVisibleToSTW = false
		ns.m0StateLocal = asymCInC
		ns.m0PC = am0InC
		add("M0:writeRoot+enterC(monotonic InC)", ns)

	case am0InC:
		// Branch A: C returns normally -> begin asymmetric exit.
		if mut == asymMutantReorderExitE1E2 {
			// Mutant 3: reads m.cSlow BEFORE storing m.cState = Go (missing compiler barrier!).
			if s.m0CSlowVis == 0 {
				ns := s
				ns.m0MutantSawSlow0 = true
				ns.m0PC = am0ExitE1
				add("M0:mutantReadCSlowBeforeE1(saw 0)", ns)
			}
			if s.m0CSlowMem != 0 {
				ns := s
				ns.m0MutantSawSlow0 = false
				ns.m0PC = am0ExitE1
				add("M0:mutantReadCSlowBeforeE1(saw nonzero)", ns)
			}
		} else {
			ns := s
			ns.m0PC = am0ExitE1
			add("M0:cReturn->E1", ns)
		}

		// Branch B: C invokes a Go callback (once per run to keep state space crisp).
		if !s.m0DidCallback {
			ns := s
			ns.m0DidCallback = true
			ns.m0PC = am0CBEnterCAS
			add("M0:cInvokesGoCallback", ns)
		}

	case am0CBEnterCAS:
		// cgocallbackEnter reads local m0StateLocal == InC and calls exitsyscall(),
		// which executes SeqCst CAS(InC -> Go) and then checks m.cSlow and gcSTWRequested.
		ns := seqCstFenceM0(s)
		if ns.m0StateMem == asymCInC {
			ns.m0StateLocal = asymCGo
			ns.m0StateMem = asymCGo
			if mut == asymMutantSkipCallbackCSlowCheck {
				// Mutant 6: exitsyscall skips checking m.cSlow after CAS(InC -> Go)!
				if !ns.stwActive {
					ns.m0PC = am0CBRunGo
					add("M0:mutantCallbackCAS_SkipCSlow->RunGo", ns)
				} else {
					ns.m0CbReturnToC = true
					ns.m0PC = am0ExitSlowLoop
					add("M0:mutantCallbackCAS_STW->Slow", ns)
				}
			} else if ns.m0CSlowMem != 0 || ns.stwActive {
				ns.m0CbReturnToC = true
				ns.m0PC = am0ExitSlowLoop
				add("M0:cbCAS_Slow(cSlow|stw)", ns)
			} else {
				ns.m0PC = am0CBRunGo
				add("M0:cbCAS_Fast->CBRunGo", ns)
			}
		} else {
			ns.m0CbReturnToC = true
			ns.m0PC = am0ExitSlowLoop
			add("M0:cbCAS_Fail->Slow", ns)
		}

	case am0CBRunGo:
		// Callback finishes Go work and re-enters C via cgocallbackExit
		// (SeqCst store m.cState = InC).
		ns := seqCstFenceM0(s)
		ns.m0StateLocal = asymCInC
		ns.m0StateMem = asymCInC
		ns.m0PC = am0InC
		add("M0:cbExit(SeqCst InC)->InC", ns)

	case am0ExitE1:
		// E1: monotonic store m.cState = Go (remains buffered in store buffer!).
		ns := s
		ns.m0StateLocal = asymCGo
		if mut == asymMutantReorderExitE1E2 {
			if ns.m0MutantSawSlow0 {
				ns.m0PC = am0RunGo
				add("M0:mutantE1AfterStaleZero->RunGo", ns)
			} else {
				ns.m0CbReturnToC = false
				ns.m0PC = am0ExitSlowLoop
				add("M0:mutantE1AfterNonZero->Slow", ns)
			}
		} else {
			ns.m0PC = am0ExitE2
			add("M0:E1(monotonic Go)", ns)
		}

	case am0ExitE2:
		// E2: monotonic load m.cSlow AFTER compiler fence.
		// Because m0CSlowVis <= m0CSlowMem (subset of set bits already visible to M0),
		// M0 may observe 0 ONLY when m0CSlowVis == 0, and may observe non-zero whenever
		// m0CSlowMem != 0!
		if s.m0CSlowVis == 0 {
			ns := s
			ns.m0PC = am0RunGo
			add("M0:E2(load cSlow==0)->FastRunGo", ns)
		}
		if s.m0CSlowMem != 0 {
			ns := s
			ns.m0CbReturnToC = false
			ns.m0PC = am0ExitSlowLoop
			add("M0:E2(load cSlow!=0)->exitsyscallSlow", ns)
		}

	case am0ExitSlowLoop:
		// exitsyscallSlow:
		// 1. Wait for retakePending == 0.
		if mut != asymMutantSkipRetakePendingWait && s.retakePending {
			break
		}
		// Full SeqCst ordering inside exitsyscallSlow.
		ns := seqCstFenceM0(s)
		// 2. If STW is active, park cleanly as STWParked without mutating roots.
		if ns.stwActive {
			ns.m0StateLocal = asymCSTWParked
			ns.m0StateMem = asymCSTWParked
			ns.m0PC = am0ExitSlowPark
			add("M0:slowParkForSTW(STWParked)", ns)
			break
		}
		// 3. Clear mCSlowNeedAcquire (SeqCst CAS).
		if (ns.m0CSlowMem & asymCSlowNeedAcquire) != 0 {
			ns.m0CSlowMem &^= asymCSlowNeedAcquire
			ns.m0CSlowVis &^= asymCSlowNeedAcquire
		}
		// 4. If sysmon detached P, transition to Idle, clear mCSlowSysmon, and reacquire P.
		if ns.m0InSyscallDet || !ns.m0HasP {
			ns.m0StateLocal = asymCIdle
			ns.m0StateMem = asymCIdle
			ns.m0InSyscallDet = false
			ns.m0CSlowMem &^= asymCSlowSysmon
			ns.m0CSlowVis &^= asymCSlowSysmon
			ns.m0PC = am0ExitReacqP
			add("M0:slowDetached->Idle+ReacqP", ns)
			break
		}
		// 5. Return to Go (or callback Go body).
		if ns.m0CbReturnToC {
			ns.m0CbReturnToC = false
			ns.m0PC = am0CBRunGo
			add("M0:slowDone->CBRunGo", ns)
		} else {
			ns.m0PC = am0RunGo
			add("M0:slowDone->RunGo", ns)
		}

	case am0ExitSlowPark:
		if !s.stwActive {
			ns := seqCstFenceM0(s)
			ns.m0StateLocal = asymCGo
			ns.m0StateMem = asymCGo
			ns.m0PC = am0ExitSlowLoop
			add("M0:slowWakeFromSTW->Go+Loop", ns)
		}

	case am0ExitReacqP:
		if !s.stwActive && !s.gcConfirmedM0 && s.pOwner == ownerNone {
			ns := seqCstFenceM0(s)
			ns.pOwner = ownerM0
			ns.m0HasP = true
			ns.m0StateLocal = asymCGo
			ns.m0StateMem = asymCGo
			if ns.m0CbReturnToC {
				ns.m0CbReturnToC = false
				ns.m0PC = am0CBRunGo
				add("M0:reacqproc0->CBRunGo", ns)
			} else {
				ns.m0PC = am0RunGo
				add("M0:reacqproc0->RunGo", ns)
			}
		}

	case am0RunGo:
		// Branch A: Execute a 2nd back-to-back C call (tests ABA across consecutive
		// C calls against sysmon abort/retake and back-to-back STW cycles).
		if s.m0CallsDone < 1 {
			ns := s
			ns.m0CallsDone++
			ns.m0PC = am0Start
			add("M0:nextCCall", ns)
		}
		// Branch B: M0 finishes Go execution, releases proc0, and enters Idle/Done.
		ns := seqCstFenceM0(s)
		ns.m0StateLocal = asymCIdle
		ns.m0StateMem = asymCIdle
		ns.m0HasP = false
		if ns.pOwner == ownerM0 {
			ns.pOwner = ownerNone
		}
		ns.m0PC = am0Done
		add("M0:finishGoAndIdle", ns)
	}

	// --- Sysmon transitions (mutually exclusive with STW scan via sysmonInRet) ---
	switch s.sysPC {
	case asysIdle:
		if !s.stwActive && s.m0StateMem == asymCInC && s.m0HasP {
			ns := s
			ns.sysmonInRet = true
			ns.retakePending = true
			ns.sysPC = asysSetSlow
			add("sysmon:enterRetake", ns)
		}

	case asysSetSlow:
		ns := s
		ns.m0CSlowMem |= asymCSlowSysmon
		if mut == asymMutantOmitSysmonBarrier {
			// Mutant 1: omits osAsymBarrier() before rechecking m.cState!
			ns.sysPC = asysRecheck
			add("sysmon:setCSlowSysmon(mutantNoBarrier)", ns)
		} else {
			ns.sysPC = asysBarrier
			add("sysmon:setCSlowSysmon", ns)
		}

	case asysBarrier:
		ns := flushAsymBarrier(s)
		ns.sysPC = asysRecheck
		add("sysmon:osAsymBarrier", ns)

	case asysRecheck:
		ns := s
		if ns.m0StateMem == asymCInC && ns.m0HasP {
			// Confirmed M0 still in C: commit to stealing proc0 in a separate
			// non-atomic step while retakePending remains true.
			ns.sysPC = asysStealP
			add("sysmon:recheckInC->CommitSteal", ns)
		} else {
			// M0 already exited C: abort retake and clear mCSlowSysmon.
			ns.m0CSlowMem &^= asymCSlowSysmon
			ns.m0CSlowVis &^= asymCSlowSysmon
			ns.retakePending = false
			ns.sysmonInRet = false
			ns.sysPC = asysDone
			add("sysmon:recheckLeftC->Abort", ns)
		}

	case asysStealP:
		// Non-atomic P detach step after recheck succeeded (leaving mCSlowSysmon set).
		ns := s
		ns.m0HasP = false
		if ns.pOwner == ownerM0 {
			ns.pOwner = ownerNone
		}
		ns.m0InSyscallDet = true
		ns.retakePending = false
		ns.sysmonInRet = false
		ns.sysPC = asysDone
		add("sysmon:stealproc0+clearRetakePending", ns)
	}

	// --- M1 (competing mutator + STW GC, up to 2 STW cycles) ---
	switch s.m1PC {
	case am1Idle:
		if s.pOwner == ownerNone && !s.stwActive {
			ns := s
			ns.pOwner = ownerM1
			ns.m1HasP = true
			ns.m1PC = am1RunGo
			add("M1:acquireproc0->RunGo", ns)
		}
		if s.stwCount < 2 && !s.stwActive {
			ns := s
			ns.stwActive = true
			ns.m1PC = am1STWSetSlow
			add("M1:startSTW", ns)
		} else if s.stwCount >= 1 && s.m0PC == am0Done {
			ns := s
			ns.m1PC = am1Done
			add("M1:done", ns)
		}

	case am1RunGo:
		ns := s
		ns.m1HasP = false
		if ns.pOwner == ownerM1 {
			ns.pOwner = ownerNone
		}
		ns.m1PC = am1Idle
		add("M1:releaseproc0", ns)

	case am1STWSetSlow:
		ns := s
		ns.m0CSlowMem |= asymCSlowSTW
		if mut == asymMutantOmitSTWPreBarrier {
			// Mutant 2: omits pre-barrier after setting mCSlowSTW!
			ns.m1PC = am1STWWaitM0
			add("STW:setCSlowSTW(mutantNoPreBarrier)", ns)
		} else {
			ns.m1PC = am1STWPreBarrier
			add("STW:setCSlowSTW", ns)
		}

	case am1STWPreBarrier:
		ns := flushAsymBarrier(s)
		ns.m1PC = am1STWWaitM0
		add("STW:preAsymBarrier", ns)

	case am1STWWaitM0:
		if s.sysmonInRet || s.retakePending {
			break
		}
		switch s.m0StateMem {
		case asymCInC:
			ns := s
			ns.gcConfirmedM0 = true
			if mut != asymMutantOmitNeedAcquire {
				ns.m0CSlowMem |= asymCSlowNeedAcquire
			}
			if mut == asymMutantOmitSTWPostBarrier {
				ns.m1PC = am1STWScan
				add("STW:confirmM0InC(mutantNoPostBarrier)", ns)
			} else {
				ns.m1PC = am1STWPostBarrier
				add("STW:confirmM0InC+SetNeedAcquire", ns)
			}
		case asymCSTWParked, asymCIdle:
			ns := s
			ns.gcConfirmedM0 = true
			if mut == asymMutantOmitSTWPostBarrier {
				ns.m1PC = am1STWScan
				add("STW:confirmM0ParkedOrIdle(mutantNoPostBarrier)", ns)
			} else {
				ns.m1PC = am1STWPostBarrier
				add("STW:confirmM0ParkedOrIdle", ns)
			}
		}

	case am1STWPostBarrier:
		ns := flushAsymBarrier(s)
		ns.m1PC = am1STWScan
		add("STW:postAsymBarrier", ns)

	case am1STWScan:
		// Invariant 3 is verified at this exact state. STW mutates heap metadata,
		// requiring any M0 that stayed in C to execute an Acquire barrier before
		// accessing Go heap metadata.
		ns := s
		ns.stwHeapMod = true
		ns.m0SawSTWHeap = false
		ns.m1PC = am1STWRelease
		add("STW:scanAndSweepHeap", ns)

	case am1STWRelease:
		ns := s
		ns.m0CSlowMem &^= asymCSlowSTW
		ns.m0CSlowVis &^= asymCSlowSTW
		ns.gcConfirmedM0 = false
		ns.stwActive = false
		ns.stwCount++
		if ns.stwCount >= 2 {
			ns.m1PC = am1Done
		} else {
			ns.m1PC = am1Idle
		}
		add("STW:releaseSTW", ns)
	}

	return out
}

type asymBFSReport struct {
	states         int
	violation      string
	violationTrace []string
	deadlockState  *asymState
	deadlockTrace  []string
}

func exploreAsymCBarrierModel(mut asymMutant) asymBFSReport {
	init := asymState{
		m0PC:         am0Start,
		m0StateLocal: asymCGo,
		m0StateMem:   asymCGo,
		m0HasP:       true,
		m0SawSTWHeap: true,
		sysPC:        asysIdle,
		m1PC:         am1Idle,
		pOwner:       ownerM0,
	}

	type parentInfo struct {
		prev  asymState
		label string
		has   bool
	}
	visited := map[asymState]parentInfo{init: {}}
	queue := []asymState{init}
	revAdj := make(map[asymState][]asymState)
	var terminals []asymState

	traceOf := func(target asymState) []string {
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
			return asymBFSReport{
				states:         len(visited),
				violation:      viol,
				violationTrace: traceOf(cur),
			}
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, edge := range asymNextStates(cur, mut) {
			revAdj[edge.next] = append(revAdj[edge.next], cur)
			if _, seen := visited[edge.next]; !seen {
				visited[edge.next] = parentInfo{prev: cur, label: edge.label, has: true}
				queue = append(queue, edge.next)
			}
		}
	}

	canFinish := make(map[asymState]bool, len(visited))
	rqueue := append([]asymState(nil), terminals...)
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
			cp := st
			return asymBFSReport{
				states:        len(visited),
				deadlockState: &cp,
				deadlockTrace: traceOf(st),
			}
		}
	}
	return asymBFSReport{states: len(visited)}
}

func TestFormalAsymmetricCBarrierModel(t *testing.T) {
	rep := exploreAsymCBarrierModel(asymMutantNone)
	if rep.violation != "" {
		t.Fatalf("reference asymmetric C-barrier protocol violated safety after %d states: %s\ntrace: %s",
			rep.states, rep.violation, strings.Join(rep.violationTrace, " -> "))
	}
	if rep.deadlockState != nil {
		t.Fatalf("reference asymmetric C-barrier protocol deadlocked after %d states: %+v\ntrace: %s",
			rep.states, *rep.deadlockState, strings.Join(rep.deadlockTrace, " -> "))
	}
	if rep.states < 500 {
		t.Fatalf("state space unexpectedly small: %d", rep.states)
	}
	t.Logf("Asymmetric C-barrier formal model PASSED: %d reachable states, 0 violations, 100%% terminal-reachable", rep.states)

	mutants := []struct {
		name      string
		mut       asymMutant
		wantMatch string
	}{
		{"Mutant1_OmitSysmonBarrier", asymMutantOmitSysmonBarrier, "Invariant 1"},
		{"Mutant2_OmitSTWPreBarrier", asymMutantOmitSTWPreBarrier, "Invariant 2"},
		{"Mutant3_ReorderExitE1E2", asymMutantReorderExitE1E2, "Invariant "},
		{"Mutant4_OmitSTWPostBarrier", asymMutantOmitSTWPostBarrier, "Invariant 3"},
		{"Mutant5_OmitNeedAcquire", asymMutantOmitNeedAcquire, "Invariant 4"},
		{"Mutant6_SkipCallbackCSlowCheck", asymMutantSkipCallbackCSlowCheck, "Invariant "},
		{"Mutant7_SkipRetakePendingWait", asymMutantSkipRetakePendingWait, "Invariant 1"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			mrep := exploreAsymCBarrierModel(tc.mut)
			if mrep.violation == "" {
				t.Fatalf("mutant %s unexpectedly passed (%d states)", tc.name, mrep.states)
			}
			if !strings.Contains(mrep.violation, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want match %q", tc.name, mrep.violation, tc.wantMatch)
			}
			t.Logf("mutant %s caught cleanly (%s)\n  trace (%d steps): %s",
				tc.name, mrep.violation, len(mrep.violationTrace), strings.Join(mrep.violationTrace, " -> "))
		})
	}
}
