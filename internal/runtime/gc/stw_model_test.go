// Formal Verification (Group 4): Exhaustive explicit-state BFS models for:
//  1. STW x C-Call x C->Go Callback (allocating & registering `oldHolder`) x
//     C-Return (Normal Go-heap-ptr Return & Panic Unwind carrying `ex.val.data`
//     via runtime-owned `@runtime.ehPayloadData`) x sysmon Retake x Explicit
//     3-Step Adversarial Root Scanner Observation Completeness.
//     Bounds: 2 Ms (M0 = C-calling mutator, M1 = competing mutator / STW collector),
//     1 P (P0), 1 STW cycle, 1 C call which may execute a C->Go callback that
//     allocates a fresh Go heap payload (normal Go-ptr return OR panic unwind
//     `ex.val.data`) and registers `oldHolder` BEFORE re-entering `cInC`.
//     Memory order: Sequentially Consistent (SC) atomics on a single M state word;
//     ZERO artificial root-table freeze assumptions!
//     Root representation rule: On unwind, the GC-traceable pointer stored into
//     the temporary shadow root slot is the Go heap payload `ex.val.data`
//     extracted via runtime-owned `@runtime.ehPayloadData` (NOT the raw foreign
//     `_Unwind_Exception` header or a hardcoded byte offset). On normal C->Go
//     heap-pointer return, the same monotonic overlap rule holds for the returned
//     Go heap pointer.
//  2. BeforeFork x Cooperative STW x Runtime Mutex lock-order composition
//     Bounds: 1 fork thread, 1 GC STW collector, 1 mutator acquiring a runtime mutex.
//
// Safety invariants checked on EVERY reachable state of Model 1:
//   - Invariant 1 (Execution Authority): Any M executing Go mutator code (C->Go
//     callback Go body, Go defer, or Go heap access) holds valid P0 whose owner
//     is that M, and P0 authorizes at most one M at any time.
//   - Invariant 2 (STW Consistency): Once GC has confirmed an M as safely parked
//     for the current STW round (gcConfirmedM0 == true), that M MUST NOT execute
//     Go callback code, Go defer, or access the Go heap until confirmation is
//     released.
//   - Invariant 3 (Scanner Observation Completeness): STW scans the three root
//     sources sequentially in the adversarial order (newHolder -> tempRoot -> oldHolder)
//     so an un-synchronized moving root can slip past! At the end of STW scan, if
//     `payloadAlive == true`, the scanner MUST have actually observed the payload
//     (`payloadSeenByScanner == true`).
//
// Progress property (explicitly separated from fairness-dependent termination):
//   - Reachability of terminal state: From EVERY reachable state, there exists a
//     finite path to a terminal state where all participants complete.
//     (Termination of all infinite executions additionally requires fair scheduling
//     and that the external C call eventually returns.)
//
// Scope note on `oldHolder` vs `tempRoot` (`%ex_root_slot`):
//   - The verified safety criterion is Scanner Observation Completeness
//     (`payloadSeenByScanner == true` at the end of STW scan). Keeping `oldHolder`
//     rooted across `CAS(cInC -> cGo)`/`exitsyscall` until `newHolder` is installed
//     already satisfies this criterion in the model; publishing `tempRoot` before
//     `CAS` is an additional runtime ABI safeguard for paths whose `oldHolder`
//     cannot survive `exitsyscall` (do NOT drop `tempRoot` from runtime code based
//     on this model). Mutant 3a isolates releasing the last enumerable root before
//     exiting C.
//
// Negative mutant tests (Criterion #2):
//   - Mutant 1: Split cur_p / detached retake (mirrors llgo2's retake order) -> violates Invariant 1.
//   - Mutant 2: Unwind path ignores STW confirmation -> violates Invariant 2.
//   - Mutant 3a: Releases the last enumerable root (`oldHolder`, without a
//     synchronized replacement) before exiting C -> violates Invariant 3.
//   - Mutant 3b: Unsynchronized root handoff DURING multi-step STW scan (even while
//     `oldHolder || tempRoot || newHolder` stays true at every state!) -> violates Invariant 3!
//   - Mutant 3c: C->Go callback allocates fresh Go heap payload and re-enters C
//     WITHOUT registering `oldHolder` before re-entering `cInC` -> violates Invariant 3!
//   - Mutant 4: BeforeFork acquires gcHardLock before fork-STW state -> AB-BA deadlock.
//   - Mutant 5: Mutator holding runtime mutex blocks waiting for GC -> AB-BA deadlock.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

// --- Model 1: 2M / 1P / 1-STW / C->Go Callback / Normal-Ptr & Unwind-ex.val.data / 3-Step Scanner ---

type mCState uint8

const (
	cGo mCState = iota
	cInC
	cDetachedSysmon
	cDetachedSTW
	cDetachedBoth
	cGCIdle
)

type m0PC uint8

const (
	m0Start m0PC = iota
	m0InC        // entered C with NO live C-returned payload yet (payloadAlive == false)

	// Explicit C->Go callback sub-protocol (establishes oldHolder dynamically rather
	// than assuming it before entering C!):
	//   1. Exit C via single-state-word SC CAS(cInC -> cGo) (or slow wait STW + reacquire P).
	//   2. Execute Go callback while holding P0 & !gcConfirmedM0: allocate fresh Go heap
	//      payload (panic `ex.val.data` OR returned Go ptr) AND register `oldHolder = true`
	//      BEFORE transitioning back to `cInC` to return/unwind through C!
	m0CBEnterExitC  // callback boundary: CAS(cInC -> cGo)
	m0CBSlowWaitSTW // callback slow exit: wait for STW release
	m0CBSlowReacqP  // callback slow exit: reacquire P0
	m0CBRunGo       // callback executing Go: allocates payload, registers oldHolder, re-enters cInC
	m0InCAfterCB    // back in C carrying the callback-allocated payload (unwinding or returning)

	// Unified post-C root-handoff + single-state-word exit sequence covering BOTH:
	//   - Normal C return carrying a Go heap pointer (isUnwind == false)
	//   - Panic unwind carrying Go heap panic value `ex.val.data` (isUnwind == true)
	// Real-hardware-implementable monotonic order (ZERO artificial freeze assumptions!):
	//   1. publishTempRoot (purely additive — oldHolder stays rooted!)
	//   2. CAS(cInC -> cGo) [on failure: slow wait STW + reacquire P; BOTH oldHolder
	//      AND tempRoot stay rooted throughout STW!]
	//   3. ONLY AFTER exiting C & STW (m0State == cGo): install newHolder (caller Go
	//      slot or eh_catch_slot), then release oldHolder and pop tempRoot -> RunGo.
	m0EnterReturnBoundary // received payload; oldHolder still roots payload
	m0TryFastExitC        // tempRoot published (oldHolder still true); CAS(cInC -> cGo)
	m0SlowWaitSTW         // wait for STW release (both oldHolder & tempRoot stay active!)
	m0SlowReacquireP      // reacquire P0 (both oldHolder & tempRoot stay active!)
	m0InstallNewHolder    // AFTER exiting C & STW: publish newHolder, then clear oldHolder & tempRoot
	m0RunGoDeferOrMutator // executing Go code / defer / Go heap access
	m0Done
)

type m1PC uint8

const (
	m1IdleNoP          m1PC = iota
	m1RunGo                 // executing Go mutator code while holding P0
	m1STWStart              // requests STW (sets stwActive = true)
	m1STWObserveM0          // observes/confirms M0 safely parked
	m1STWScanNewHolder      // Step 1 of multi-step scan: scans newHolder (catch / caller slot)
	m1STWScanTempRoot       // Step 2 of multi-step scan: scans tempRoot (%ex_root_slot)
	m1STWScanOldHolder      // Step 3 of multi-step scan: scans oldHolder (EH runtime / pinned C ret)
	m1STWScanDoneCheck      // Step 4: verifies payloadSeenByScanner == true whenever payloadAlive!
	m1STWRelease            // releases STW confirmation & stwActive
	m1Done
)

const (
	ownerNone int8 = -1
	ownerM0   int8 = 0
	ownerM1   int8 = 1
)

type stwState struct {
	// Actual M0 state & program counter
	m0State  mCState
	m0PC     m0PC
	m0HasP   bool
	isUnwind bool // distinguishes normal Go-ptr C return vs panic unwind (`ex.val.data`)

	// Actual M1 state & program counter (competing mutator that also drives 1 STW cycle)
	m1PC   m1PC
	m1HasP bool

	// Shared P0 owner & sysmon retake handoff state
	pOwner        int8
	retakePending bool
	sysmonDid     bool

	// GC STW state (separately tracks GC's confirmed view of M0 and multi-step scan result!)
	stwActive            bool
	stwDone              bool
	gcConfirmedM0        bool
	payloadSeenByScanner bool

	// Split-field mutant support (reproduces llgo2 cur_p vs detached race)
	mutantDetachedBit bool

	// Go heap payload liveness & three separately enumerated root sources
	payloadAlive     bool
	payloadOldHolder bool
	payloadTempRoot  bool
	payloadNewHolder bool
}

type stwMutant uint8

const (
	mutantNone stwMutant = iota
	mutantSplitCurPDetached
	mutantIgnoreSTWConfirmation
	mutantEarlyDropLastRootBeforeExitCAS
	mutantUnfrozenHandoffDuringScan
	mutantCallbackOmitsOldHolder
)

func (s stwState) isTerminal() bool {
	return s.m0PC == m0Done && s.m1PC == m1Done && s.stwDone && !s.stwActive && !s.retakePending
}

func (s stwState) checkInvariants() string {
	// Invariant 1 (Execution Authority):
	// Any M executing Go mutator code (including C->Go callback body, Go defer,
	// or Go heap access) MUST hold valid P0 whose owner is that M; and P0
	// authorizes at most one M.
	m0ExecGo := s.m0PC == m0CBRunGo || s.m0PC == m0RunGoDeferOrMutator
	m1ExecGo := s.m1PC == m1RunGo
	if s.m0HasP && s.m1HasP {
		return "Invariant 1 (Execution Authority): BOTH M0 and M1 claim ownership of P0"
	}
	if m0ExecGo && (!s.m0HasP || s.pOwner != ownerM0) {
		return fmt.Sprintf("Invariant 1 (Execution Authority): M0 executing Go/callback/defer without owning P0 (m0PC=%d, m0HasP=%v, pOwner=%d)", s.m0PC, s.m0HasP, s.pOwner)
	}
	if m1ExecGo && (!s.m1HasP || s.pOwner != ownerM1) {
		return fmt.Sprintf("Invariant 1 (Execution Authority): M1 executing Go without owning P0 (m1HasP=%v, pOwner=%d)", s.m1HasP, s.pOwner)
	}
	if m0ExecGo && m1ExecGo {
		return "Invariant 1 (Execution Authority): M0 and M1 simultaneously executing Go code on 1 P"
	}

	// Invariant 2 (STW Consistency):
	// Once GC has confirmed M0 as safely parked for this STW, M0 MUST NOT execute
	// Go callback code, Go defer, or access the Go heap until confirmation is released.
	if s.gcConfirmedM0 && m0ExecGo {
		return fmt.Sprintf("Invariant 2 (STW Consistency): M0 executing Go/callback/defer while gcConfirmedM0=true (m0PC=%d, m0State=%d, stwActive=%v)", s.m0PC, s.m0State, s.stwActive)
	}

	// Invariant 3 (Scanner Observation Completeness):
	// At the completion of the multi-step root scan (m1STWScanDoneCheck), every
	// live Go heap payload (whether from normal C return or unwind `ex.val.data`)
	// MUST have actually been observed by the scanner!
	if s.m1PC == m1STWScanDoneCheck && s.payloadAlive && !s.payloadSeenByScanner {
		return fmt.Sprintf("Invariant 3 (Scanner Observation Completeness): STW scan finished WITHOUT seeing live payload (isUnwind=%v, old=%v, temp=%v, new=%v, m0PC=%d)",
			s.isUnwind, s.payloadOldHolder, s.payloadTempRoot, s.payloadNewHolder, s.m0PC)
	}
	return ""
}

type stwEdge struct {
	label string
	next  stwState
}

func stwNextStates(s stwState, mut stwMutant) []stwEdge {
	var out []stwEdge
	add := func(label string, ns stwState) {
		out = append(out, stwEdge{label: label, next: ns})
	}

	// --- M0 transitions (C call -> optional C->Go callback allocating payload -> return/unwind) ---
	switch s.m0PC {
	case m0Start:
		// M0 enters C: single SC atomic state transition cGo -> cInC.
		// No Go heap return/panic payload exists yet!
		ns := s
		ns.m0State = cInC
		ns.m0PC = m0InC
		ns.payloadAlive = false
		ns.payloadOldHolder = false
		add("M0:enterC(cGo->cInC)", ns)

	case m0InC:
		// Path A: C invokes a Go callback which will allocate a Go heap payload
		// (normal Go-ptr return OR panic `ex.val.data`) and establish oldHolder
		// BEFORE re-entering C!
		nsCB := s
		nsCB.m0PC = m0CBEnterExitC
		add("M0:cInvokesGoCallback", nsCB)

		// Path B: Plain C return carrying no Go heap payload (direct exit C).
		nsPlain := s
		nsPlain.isUnwind = false
		nsPlain.m0PC = m0TryFastExitC
		add("M0:cReturnPlainNoPayload", nsPlain)

	case m0CBEnterExitC:
		// Callback entry exits C via single-state-word SC CAS(cInC -> cGo).
		if s.m0State == cInC {
			ns := s
			ns.m0State = cGo
			ns.m0PC = m0CBRunGo
			add("M0:cbExitC_CAS(cInC->cGo)", ns)
		} else {
			ns := s
			ns.m0PC = m0CBSlowWaitSTW
			add("M0:cbExitCFailed->SlowWaitSTW", ns)
		}

	case m0CBSlowWaitSTW:
		if !s.stwActive {
			if s.m0State == cDetachedSTW && s.m0HasP {
				ns := s
				ns.m0State = cGo
				ns.m0PC = m0CBRunGo
				add("M0:cbSlowReclaimP(cDetachedSTW->cGo)", ns)
			} else if !s.retakePending {
				ns := s
				ns.m0State = cGCIdle
				ns.m0PC = m0CBSlowReacqP
				add("M0:cbSlowParkToReacquireP(cGCIdle)", ns)
			}
		}

	case m0CBSlowReacqP:
		if !s.stwActive && !s.gcConfirmedM0 && s.pOwner == ownerNone {
			ns := s
			ns.pOwner = ownerM0
			ns.m0HasP = true
			ns.m0State = cGo
			ns.m0PC = m0CBRunGo
			add("M0:cbReacquireP0", ns)
		}

	case m0CBRunGo:
		// Callback executes in Go (holding P0, !gcConfirmedM0), allocates a fresh
		// Go heap payload, registers `oldHolder` BEFORE transitioning back to `cInC`,
		// and returns/unwinds back through C frames!
		// Branch 1: Normal C->Go->C return carrying Go heap pointer.
		nsNorm := s
		nsNorm.isUnwind = false
		nsNorm.payloadAlive = true
		nsNorm.payloadOldHolder = mut != mutantCallbackOmitsOldHolder
		nsNorm.m0State = cInC
		nsNorm.m0PC = m0InCAfterCB
		if mut == mutantCallbackOmitsOldHolder {
			add("M0:cbMutantReturnGoPtrWithoutOldHolder->cInC", nsNorm)
		} else {
			add("M0:cbAllocGoPtr+RegisterOldHolder->reenterC", nsNorm)
		}

		// Branch 2: C->Go callback panics with Go heap value `ex.val.data` and unwinds through C.
		nsUnw := s
		nsUnw.isUnwind = true
		nsUnw.payloadAlive = true
		nsUnw.payloadOldHolder = mut != mutantCallbackOmitsOldHolder
		nsUnw.m0State = cInC
		nsUnw.m0PC = m0InCAfterCB
		if mut == mutantCallbackOmitsOldHolder {
			add("M0:cbMutantPanicWithoutOldHolder->cInC", nsUnw)
		} else {
			add("M0:cbAllocPanicExValData+RegisterOldHolder->reenterC", nsUnw)
		}

	case m0InCAfterCB:
		ns := s
		ns.m0PC = m0EnterReturnBoundary
		if s.isUnwind {
			add("M0:cReturnUnwindExValData", ns)
		} else {
			add("M0:cReturnNormalWithGoPtr", ns)
		}

	case m0EnterReturnBoundary:
		if mut == mutantIgnoreSTWConfirmation && s.isUnwind {
			// Mutant 2: isolates STW Consistency — respects P0/sysmon, publishes tempRoot,
			// clears m0State=cGo, but ignores cDetachedSTW / gcConfirmedM0!
			if s.m0HasP && !s.retakePending && s.m0State != cDetachedSysmon && s.m0State != cDetachedBoth {
				ns := s
				ns.m0State = cGo
				ns.payloadTempRoot = true
				ns.m0PC = m0RunGoDeferOrMutator
				add("M0:mutantIgnoreSTWConfirmation->RunGoDefer", ns)
			}
		} else if mut == mutantEarlyDropLastRootBeforeExitCAS {
			// Mutant 3a: releases the last enumerable root (`oldHolder`) BEFORE exiting C
			// without a synchronized replacement -> scanner misses live payload!
			ns := s
			ns.payloadOldHolder = false
			ns.m0PC = m0TryFastExitC
			add("M0:mutantEarlyDropLastRootBeforeExitCAS", ns)
		} else if mut == mutantUnfrozenHandoffDuringScan {
			// Mutant 3b: publishes tempRoot AND releases oldHolder BEFORE CAS(cInC->cGo)!
			// Even though `oldHolder || tempRoot || newHolder` stays true at every state,
			// releasing oldHolder before synchronizing with STW allows a moving root to slip
			// between STW:scanStep2_TempRoot (empty) and STW:scanStep3_OldHolder (cleared)!
			if !s.payloadTempRoot {
				ns := s
				ns.payloadTempRoot = true
				add("M0:mutantPublishTempBeforeExitCAS", ns)
			} else {
				ns := s
				ns.payloadOldHolder = false
				ns.m0PC = m0TryFastExitC
				add("M0:mutantReleaseOldHolderBeforeExitCAS", ns)
			}
		} else {
			// Reference Step 1: extract traceable payload (via `@runtime.ehPayloadData`
			// for unwind or returned Go ptr) into tempRoot while KEEPING oldHolder
			// rooted until AFTER CAS(cInC->cGo) / exitsyscall succeeds!
			ns := s
			ns.payloadTempRoot = true
			ns.m0PC = m0TryFastExitC
			add("M0:publishTempRoot(keepOldHolderUntilExitedC)", ns)
		}

	case m0TryFastExitC:
		if mut == mutantSplitCurPDetached && !s.isUnwind {
			// Mutant 1 (mirrors llgo2 split cur_p / detached fast path):
			// checks ONLY mutantDetachedBit, ignoring that sysmon already stole P0!
			if !s.mutantDetachedBit {
				ns := s
				ns.m0State = cGo
				ns.m0PC = m0RunGoDeferOrMutator
				add("M0:mutantFastExit(detachedBit==0)->RunGo", ns)
			} else {
				ns := s
				ns.m0PC = m0SlowWaitSTW
				add("M0:mutantSlowExit(detachedBit!=0)", ns)
			}
		} else {
			// Reference single-state-word SC protocol: CAS(cInC -> cGo).
			if s.m0State == cInC {
				ns := s
				ns.m0State = cGo
				if s.payloadAlive {
					ns.m0PC = m0InstallNewHolder
				} else {
					ns.m0PC = m0RunGoDeferOrMutator
				}
				add("M0:exitCAS(cInC->cGo)", ns)
			} else {
				ns := s
				ns.m0PC = m0SlowWaitSTW
				add("M0:exitCASFailed->SlowWaitSTW", ns)
			}
		}

	case m0SlowWaitSTW:
		if !s.stwActive {
			if s.m0State == cDetachedSTW && s.m0HasP {
				ns := s
				ns.m0State = cGo
				if s.payloadAlive {
					ns.m0PC = m0InstallNewHolder
				} else {
					ns.m0PC = m0RunGoDeferOrMutator
				}
				add("M0:slowReclaimP(cDetachedSTW->cGo)", ns)
			} else if !s.retakePending {
				ns := s
				ns.m0State = cGCIdle
				ns.m0PC = m0SlowReacquireP
				add("M0:slowParkToReacquireP(cGCIdle)", ns)
			}
		}

	case m0SlowReacquireP:
		if !s.stwActive && !s.gcConfirmedM0 && s.pOwner == ownerNone {
			ns := s
			ns.pOwner = ownerM0
			ns.m0HasP = true
			ns.m0State = cGo
			if s.payloadAlive {
				ns.m0PC = m0InstallNewHolder
			} else {
				ns.m0PC = m0RunGoDeferOrMutator
			}
			add("M0:reacquireP0", ns)
		}

	case m0InstallNewHolder:
		// AFTER exiting C & STW (m0State == cGo): publish newHolder BEFORE clearing oldHolder & tempRoot!
		if !s.payloadNewHolder {
			ns := s
			ns.payloadNewHolder = true
			add("M0:publishNewHolder(catch/callerSlot)", ns)
		} else {
			ns := s
			ns.payloadOldHolder = false
			ns.payloadTempRoot = false
			ns.m0PC = m0RunGoDeferOrMutator
			add("M0:releaseOldAndPopTempRoot->RunGo", ns)
		}

	case m0RunGoDeferOrMutator:
		ns := s
		ns.m0PC = m0Done
		ns.m0State = cGCIdle
		ns.payloadAlive = false
		ns.payloadOldHolder = false
		ns.payloadTempRoot = false
		ns.payloadNewHolder = false
		if ns.m0HasP {
			ns.m0HasP = false
			if ns.pOwner == ownerM0 {
				ns.pOwner = ownerNone
			}
		}
		add("M0:finishGoAndReleaseP0", ns)
	}

	// --- sysmon transitions ---
	if !s.sysmonDid && !s.stwActive {
		if mut == mutantSplitCurPDetached {
			if s.m0State == cInC && s.m0HasP && s.pOwner == ownerM0 && !s.retakePending {
				ns := s
				ns.m0HasP = false
				ns.pOwner = ownerNone
				ns.retakePending = true
				add("sysmon:mutantStealCurPBeforeDetached", ns)
			}
		} else {
			if s.m0State == cInC && s.m0HasP && !s.retakePending {
				ns := s
				ns.m0State = cDetachedSysmon
				ns.retakePending = true
				add("sysmon:claimRetakeCAS(cInC->cDetachedSysmon)", ns)
			}
		}
	}
	if s.retakePending {
		if mut == mutantSplitCurPDetached {
			ns := s
			ns.mutantDetachedBit = true
			ns.retakePending = false
			ns.sysmonDid = true
			add("sysmon:mutantSetDetachedBitLate", ns)
		} else {
			ns := s
			ns.m0HasP = false
			if ns.pOwner == ownerM0 {
				ns.pOwner = ownerNone
			}
			ns.retakePending = false
			ns.sysmonDid = true
			add("sysmon:releaseP0ToIdle", ns)
		}
	}

	// --- M1 transitions (competing mutator + 1 STW cycle with explicit 3-step root scan) ---
	switch s.m1PC {
	case m1IdleNoP:
		if s.pOwner == ownerNone && !s.stwActive {
			ns := s
			ns.pOwner = ownerM1
			ns.m1HasP = true
			ns.m1PC = m1RunGo
			add("M1:acquireP0->RunGo", ns)
		}
		if !s.stwDone && !s.stwActive {
			ns := s
			ns.stwActive = true
			ns.m1PC = m1STWObserveM0
			add("M1:startSTW(stwActive=true)", ns)
		}

	case m1RunGo:
		ns := s
		ns.m1HasP = false
		if ns.pOwner == ownerM1 {
			ns.pOwner = ownerNone
		}
		if !s.stwDone {
			ns.m1PC = m1STWStart
		} else {
			ns.m1PC = m1Done
		}
		add("M1:finishGoAndReleaseP0", ns)

	case m1STWStart:
		ns := s
		ns.stwActive = true
		ns.m1PC = m1STWObserveM0
		add("M1:startSTW(stwActive=true)", ns)

	case m1STWObserveM0:
		switch s.m0State {
		case cInC:
			if !s.retakePending {
				ns := s
				ns.m0State = cDetachedSTW
				ns.gcConfirmedM0 = true
				ns.payloadSeenByScanner = false
				ns.m1PC = m1STWScanNewHolder
				add("STW:confirmM0InC_CAS(cInC->cDetachedSTW)", ns)
			}
		case cDetachedSysmon:
			if !s.retakePending {
				ns := s
				ns.m0State = cDetachedBoth
				ns.gcConfirmedM0 = true
				ns.payloadSeenByScanner = false
				ns.m1PC = m1STWScanNewHolder
				add("STW:confirmM0Detached_CAS(cDetachedSysmon->cDetachedBoth)", ns)
			}
		case cGCIdle:
			ns := s
			ns.gcConfirmedM0 = true
			ns.payloadSeenByScanner = false
			ns.m1PC = m1STWScanNewHolder
			add("STW:confirmM0GCIdle", ns)
		}

	case m1STWScanNewHolder:
		// Adversarial scan order Step 1: scan newHolder (catch / caller slot) FIRST.
		ns := s
		if ns.payloadNewHolder {
			ns.payloadSeenByScanner = true
		}
		ns.m1PC = m1STWScanTempRoot
		add("STW:scanStep1_NewHolder", ns)

	case m1STWScanTempRoot:
		// Adversarial scan order Step 2: scan tempRoot (%ex_root_slot) SECOND.
		ns := s
		if ns.payloadTempRoot {
			ns.payloadSeenByScanner = true
		}
		ns.m1PC = m1STWScanOldHolder
		add("STW:scanStep2_TempRoot", ns)

	case m1STWScanOldHolder:
		// Adversarial scan order Step 3: scan oldHolder LAST.
		ns := s
		if ns.payloadOldHolder {
			ns.payloadSeenByScanner = true
		}
		ns.m1PC = m1STWScanDoneCheck
		add("STW:scanStep3_OldHolder", ns)

	case m1STWScanDoneCheck:
		// Invariant 3 is verified at this exact state before releasing STW!
		ns := s
		ns.m1PC = m1STWRelease
		add("STW:scanVerifiedOK", ns)

	case m1STWRelease:
		ns := s
		ns.gcConfirmedM0 = false
		ns.stwActive = false
		ns.stwDone = true
		ns.m1PC = m1Done
		add("STW:releaseSTW", ns)
	}

	return out
}

type bfsReport struct {
	states         int
	violation      string
	violationTrace []string
	deadlockState  *stwState
	deadlockTrace  []string
}

func exploreSTWModel(mut stwMutant) bfsReport {
	init := stwState{
		m0State: cGo,
		m0PC:    m0Start,
		m0HasP:  true,
		m1PC:    m1IdleNoP,
		m1HasP:  false,
		pOwner:  ownerM0,
	}

	type parentInfo struct {
		prev  stwState
		label string
		has   bool
	}
	visited := map[stwState]parentInfo{init: {has: false}}
	queue := []stwState{init}
	revAdj := make(map[stwState][]stwState)
	var terminals []stwState

	traceOf := func(target stwState) []string {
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
			return bfsReport{
				states:         len(visited),
				violation:      viol,
				violationTrace: traceOf(cur),
			}
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, edge := range stwNextStates(cur, mut) {
			revAdj[edge.next] = append(revAdj[edge.next], cur)
			if _, seen := visited[edge.next]; !seen {
				visited[edge.next] = parentInfo{prev: cur, label: edge.label, has: true}
				queue = append(queue, edge.next)
			}
		}
	}

	canFinish := make(map[stwState]bool, len(visited))
	rqueue := append([]stwState(nil), terminals...)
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
			return bfsReport{
				states:        len(visited),
				deadlockState: &sCopy,
				deadlockTrace: traceOf(st),
			}
		}
	}
	return bfsReport{states: len(visited)}
}

// TestFormalModelGroup4_STWAndCReturn explores ALL interleavings of the 2M/1P/1-STW
// single-state-word SC protocol across explicit C->Go callbacks (allocating and
// registering oldHolder before re-entering C), normal Go-pointer C return, and
// panic unwind (`ex.val.data`) with explicit 3-step adversarial-order root scanning,
// and confirms all 5 mutants produce minimal readable counterexample traces.
func TestFormalModelGroup4_STWAndCReturn(t *testing.T) {
	rep := exploreSTWModel(mutantNone)
	if rep.violation != "" {
		t.Fatalf("reference protocol violated safety after %d states: %s\ntrace: %s",
			rep.states, rep.violation, strings.Join(rep.violationTrace, " -> "))
	}
	if rep.deadlockState != nil {
		t.Fatalf("reference protocol has state unable to reach terminal after %d states: %+v\ntrace: %s",
			rep.states, *rep.deadlockState, strings.Join(rep.deadlockTrace, " -> "))
	}
	if rep.states < 200 {
		t.Fatalf("model state space suspiciously small (%d states)", rep.states)
	}
	t.Logf("Group 4 STW x C->Go Callback x C-Return (normal Go-ptr + unwind ex.val.data + 3-step scanner) PASSED: %d reachable states, 0 violations, 100%% terminal-reachable", rep.states)

	mutants := []struct {
		name      string
		mut       stwMutant
		wantMatch string
	}{
		{"Mutant1_SplitCurPDetached_ExecutionAuthority", mutantSplitCurPDetached, "Invariant 1"},
		{"Mutant2_IgnoreSTWConfirmation_STWConsistency", mutantIgnoreSTWConfirmation, "Invariant 2"},
		{"Mutant3a_EarlyDropLastRootBeforeExitCAS_ScannerMiss", mutantEarlyDropLastRootBeforeExitCAS, "Invariant 3"},
		{"Mutant3b_UnfrozenHandoffDuringScan_ScannerMiss", mutantUnfrozenHandoffDuringScan, "Invariant 3"},
		{"Mutant3c_CallbackOmitsOldHolder_ScannerMiss", mutantCallbackOmitsOldHolder, "Invariant 3"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			mrep := exploreSTWModel(tc.mut)
			if mrep.violation == "" {
				t.Fatalf("mutant %s unexpectedly passed all safety invariants (%d states)", tc.name, mrep.states)
			}
			if !strings.Contains(mrep.violation, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want match %q", tc.name, mrep.violation, tc.wantMatch)
			}
			t.Logf("mutant %s rejected cleanly (%s)\n  counterexample trace (%d steps): %s",
				tc.name, mrep.violation, len(mrep.violationTrace), strings.Join(mrep.violationTrace, " -> "))
		})
	}
}

// --- Model 2: BeforeFork x Cooperative STW x Runtime Mutex Composition ---

type forkGCState struct {
	forkPC uint8
	stwPC  uint8
	mutPC  uint8

	forkActiveBit bool
	stwWantBit    bool
	gcHardHeldBy  int8
	rtLockHeld    bool
}

type forkMutant uint8

const (
	forkMutantNone forkMutant = iota
	forkMutantLockBeforeCoord
	forkMutantMutatorWaitInLock
)

func exploreForkGCModel(mut forkMutant) (states int, deadlockTrace []string) {
	init := forkGCState{gcHardHeldBy: -1}
	type pinfo struct {
		prev  forkGCState
		label string
		has   bool
	}
	visited := map[forkGCState]pinfo{init: {}}
	queue := []forkGCState{init}
	revAdj := make(map[forkGCState][]forkGCState)
	var terminals []forkGCState

	isTerm := func(s forkGCState) bool {
		return s.forkPC == 4 && s.stwPC == 5 && s.mutPC == 3 &&
			!s.forkActiveBit && !s.stwWantBit && s.gcHardHeldBy == -1 && !s.rtLockHeld
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if isTerm(s) {
			terminals = append(terminals, s)
			continue
		}
		var edges []struct {
			label string
			next  forkGCState
		}
		add := func(l string, ns forkGCState) {
			edges = append(edges, struct {
				label string
				next  forkGCState
			}{l, ns})
		}

		switch s.forkPC {
		case 0:
			if mut == forkMutantLockBeforeCoord {
				if s.gcHardHeldBy == -1 {
					ns := s
					ns.gcHardHeldBy = 0
					ns.forkPC = 1
					add("Fork:mutantAcquireGCHardFirst", ns)
				}
			} else {
				if !s.stwWantBit {
					ns := s
					ns.forkActiveBit = true
					ns.forkPC = 2
					add("Fork:CAS(forkState:0->FORK_ACTIVE)", ns)
				}
			}
		case 1:
			if !s.stwWantBit {
				ns := s
				ns.forkActiveBit = true
				ns.forkPC = 3
				add("Fork:setForkActiveAfterLock", ns)
			}
		case 2:
			if s.gcHardHeldBy == -1 {
				ns := s
				ns.gcHardHeldBy = 0
				ns.forkPC = 3
				add("Fork:acquireGCHardLock", ns)
			}
		case 3:
			ns := s
			ns.gcHardHeldBy = -1
			ns.forkActiveBit = false
			ns.forkPC = 4
			add("Fork:afterForkReleaseAll", ns)
		}

		switch s.stwPC {
		case 0:
			ns := s
			ns.stwWantBit = true
			ns.stwPC = 2
			add("STW:setSTWWant", ns)
		case 2:
			if !s.forkActiveBit {
				ns := s
				ns.stwPC = 3
				add("STW:forkClearObserved", ns)
			}
		case 3:
			if !s.rtLockHeld {
				ns := s
				ns.stwPC = 4
				add("STW:mutatorsParked(rtLockFree)", ns)
			}
		case 4:
			if s.gcHardHeldBy == -1 {
				ns := s
				ns.gcHardHeldBy = -1
				ns.stwWantBit = false
				ns.stwPC = 5
				add("STW:acquireGCHard_Scan_ReleaseAll", ns)
			}
		}

		switch s.mutPC {
		case 0:
			ns := s
			ns.rtLockHeld = true
			ns.mutPC = 1
			add("Mut:acquireRTLock", ns)
		case 1:
			if mut == forkMutantMutatorWaitInLock {
				if s.stwPC >= 2 && s.stwPC < 5 {
					ns := s
					ns.mutPC = 2
					add("Mut:mutantWaitSTWWhileHoldingRTLock", ns)
				}
			}
			ns := s
			ns.rtLockHeld = false
			ns.mutPC = 3
			add("Mut:releaseRTLock->Done", ns)
		case 2:
			if s.stwPC == 5 {
				ns := s
				ns.rtLockHeld = false
				ns.mutPC = 3
				add("Mut:wakeAfterSTW->ReleaseRTLock", ns)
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

	canFinish := make(map[forkGCState]bool, len(visited))
	rqueue := append([]forkGCState(nil), terminals...)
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
			var rev []string
			cur := st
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
			return len(visited), rev
		}
	}
	return len(visited), nil
}

func TestFormalModelGroup4_BeforeForkAndRuntimeLockComposition(t *testing.T) {
	states, dl := exploreForkGCModel(forkMutantNone)
	if dl != nil {
		t.Fatalf("reference BeforeFork x STW x RTLock protocol deadlocked (%d states): %s",
			states, strings.Join(dl, " -> "))
	}
	t.Logf("Group 4 BeforeFork x STW x RTLock model PASSED: %d reachable states, 0 deadlocks", states)

	for _, tc := range []struct {
		name string
		mut  forkMutant
	}{
		{"Mutant4_ForkAcquiresGCHardBeforeCoord", forkMutantLockBeforeCoord},
		{"Mutant5_MutatorWaitsSTWWhileHoldingRTLock", forkMutantMutatorWaitInLock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms, mdl := exploreForkGCModel(tc.mut)
			if mdl == nil {
				t.Fatalf("mutant %s unexpectedly passed without deadlock (%d states)", tc.name, ms)
			}
			t.Logf("mutant %s deadlock caught cleanly (%d states)\n  trace: %s",
				tc.name, ms, strings.Join(mdl, " -> "))
		})
	}
}
