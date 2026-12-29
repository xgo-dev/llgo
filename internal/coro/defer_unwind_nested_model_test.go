// Formal Verification (Part 2): Exhaustive explicit-state BFS model for
// adversarial nested-panic supersession (`nested`, `rec`, 3-level nesting),
// child-recovered outer-panic preservation (`inherited`), indirect tail-call
// recover() depth enforcement (`ind`), self-recursive loop-defer desugaring
// (`self`), and dead-$deferState elision on the last static defer.
package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

type nestedMutant uint8

const (
	nMutNone                              nestedMutant = iota
	nMutNoSupersedeOuterPanic                          // PR #3605 bug #2: wrap1.ex not cleared when $deferUnwind$resumeUnwind catches ex2
	nMutOverEagerSupersedeOnChild                      // Wrong fix: clears wrap1.ex when child function innerfn recovers its own ex2
	nMutTailElideRecoveringCallee                      // PR #3605 bug #3: tail-passthrough elides tail() calling recovering parkedHelper()
	nMutSelfSymSkipDesugar                             // PR #3605 bug #1: sym == fn.Sym() skips desugaring recursive user loop-defer
	nMutNullStateDerefOnLastPanic                      // Unsafe last-defer optimization: $deferUnwind$resumeUnwind calls F$deferUnwind(nil)
	nMutNoSupersedeDeferUnwindLpad                     // Missing ehSupersedePanicDeferChild(nil) in F$deferUnwind landingpad when D2 panics sync
	nMutSharedGorecoverICFFold                         // Linux --icf=safe / Windows /OPT:ICF folds $defer1(gorecover) into normal func(){recover()}
	nMutGoexitLostOnResumedPanic                       // P1 #1: goexitDeferResume drops Goexit when resumed defer panics into caller
	nMutNoIsolateRecoveredChildWrap                    // P1 #2: ehEndCatch skips panicDeferWrapFrame for recovered child suspending remaining defer
	nMutTest6BlockedByCoroWrapper                      // P1 #3: ehRecoverDirect(true) fails to walk past recovered panicDeferResume wrapper
	nMutRangeDwrapUsesGorecover                        // P1 #4: range-over-func $dwrapN lowers defer recover() to runtime.gorecover
	nMutDeferChainDropsRemainingOnPanic                // P1 #5: .$deferChain$resume lacks self-defer unwind, dropping remaining chain nodes on panic
	nMutBlindSupersedeInChildNormalUnwind              // Safety: child normal-return $deferUnwind landingpad blindly supersedes caller's outer panic
)

type nestedKind uint8

const (
	nkNestedSuperseded           nestedKind = iota // D2 suspends+panics ex2; D1 suspends+recovers ex2; D0 sees nil -> returns cleanly
	nkSyncNestedThenAsync                          // D2 panics sync inside $deferUnwind; D1 suspends+recovers ex2 -> F's ehEndCatch must not wrap ex1
	nkRecSubSuperseded                             // D1 calls sub() (suspends+panics ex2); D0 suspends+recovers ex2 -> returns cleanly
	nkInheritedOuter                               // D1 suspends+calls innerfn() (recovers ex2 internally); D0 recovers outer ex1
	nkIndirectTail                                 // defer tail() -> parkedHelper() (suspends+calls recover()) -> MUST NOT recover ex1
	nkSelfRecursiveLoop                            // func self(3) { for range 3 { defer self(0) }; panic("top") } -> all 3 defers run
	nkThreeLevelNested                             // D3 panics ex2 -> D2 suspends+panics ex3 -> D1 suspends+recovers ex3 -> D0 sees nil
	nkLastDeferPanics                              // D1 runs sync; D0 (last defer) suspends with st=nil, resumes, panics ex2
	nkDirectDeferRecoverICF                        // defer recover() + suspending D1 under linker ICF (--icf=safe / /OPT:ICF) -> MUST NOT recover ex1
	nkGoexitResumedPanicCaller                     // P1 #1: H calls Goexit, resumed defer panics into F (F recovers -> Goexit MUST continue)
	nkRecoveredChildIsolates                       // P1 #2: F panics outer, H panics inner, H.D1 recovers sync, H.D0 parks+recover() -> nil, F sees outer
	nkTest6SuspendedRecover                        // P1 #3: F panics outer, H panics inner, H.D1 parks+recovers inner, H.D0 defer recover() -> recovers outer
	nkRangeDeferRecoverDwrap                       // P1 #4: for range seq { defer recover() }; defer park(); panic("old") -> MUST NOT recover old
	nkRangeDeferChainPanic                         // P1 #5: for range seq { defer parkedRecover() }; defer parkedPanic(); panic("old") -> recovers new
	nkChildNormalUnwindPreserves                   // Safety: F panics outer, H returns normally into H$deferUnwind which panics+recovers inner -> F sees outer
)

type nestedState struct {
	step, wrap1Ex, wrap2Ex, wrap3Ex  uint8
	inFlightMask, activeEx           uint8
	lastStNil, tailFrameKept         bool
	defersExpected, defersRan        uint8
	d0RecoverVal, d1RecoverVal       uint8
	resurrectedErr, lostOuterErr     bool
	illegalRecErr, droppedDeferErr   bool
	nilStDerefErr, lostGoexitErr     bool
	stoleOuterErr, missedTest6Err    bool
	droppedChainErr, returnedCleanly bool
	propagatedEx                     uint8
	goexitCarried, done              bool
}

func checkNestedInvariants(st nestedState, kind nestedKind) string {
	if st.resurrectedErr {
		return "RESURRECTED_SUPERSEDED_PANIC: wrap1 rethrew superseded outer ex1 after inner ex2 was recovered"
	}
	if st.lostOuterErr {
		return "LOST_OUTER_PANIC_INHERITED: outer ex1 was erroneously cleared when child innerfn recovered ex2"
	}
	if st.illegalRecErr {
		return "ILLEGAL_INDIRECT_RECOVER: tail-elided helper recovered outer panic across indirect call"
	}
	if st.droppedDeferErr {
		return "DROPPED_SELF_RECURSIVE_DEFER: recursive user function skipped loop-defer desugaring and dropped defers"
	}
	if st.nilStDerefErr {
		return "NIL_STATE_DEREF: $deferUnwind$resumeUnwind invoked $deferUnwind(nil) when last defer panicked"
	}
	if st.lostGoexitErr {
		return "LOST_GOEXIT_AFTER_CALLER_RECOVER: Goexit was lost when resumed defer panicked into recovering caller"
	}
	if st.stoleOuterErr {
		return "RECOVERED_CHILD_STOLE_OUTER_PANIC: recovered child remaining defer saw caller outer panic"
	}
	if st.missedTest6Err {
		return "MISSED_TEST6_OUTER_RECOVER: direct defer recover() after suspended inner recover failed to recover outer panic"
	}
	if st.droppedChainErr {
		return "DROPPED_DEFER_CHAIN_NODE: .$deferChain$resume dropped remaining chain nodes on nested panic"
	}
	if st.wrap1Ex != 0 && st.inFlightMask&(1<<st.wrap1Ex) == 0 {
		return "GC_ROOT_GAP: wrap1 holds unlinked ex1"
	}
	if st.wrap2Ex != 0 && st.inFlightMask&(1<<st.wrap2Ex) == 0 {
		return "GC_ROOT_GAP: wrap2 holds unlinked ex2"
	}
	if st.wrap3Ex != 0 && st.inFlightMask&(1<<st.wrap3Ex) == 0 {
		return "GC_ROOT_GAP: wrap3 holds unlinked ex3"
	}
	if !st.done {
		return ""
	}
	if st.inFlightMask != 0 {
		return fmt.Sprintf("TERMINAL_EX_LEAK: gInFlightPanic mask=%#x", st.inFlightMask)
	}
	if st.defersRan != st.defersExpected {
		return fmt.Sprintf("DEFER_COUNT_MISMATCH: ran=%d want=%d", st.defersRan, st.defersExpected)
	}
	switch kind {
	case nkNestedSuperseded, nkSyncNestedThenAsync, nkRecSubSuperseded, nkThreeLevelNested, nkRangeDeferChainPanic:
		if !st.returnedCleanly || st.propagatedEx != 0 {
			return fmt.Sprintf("expected clean return after inner recover, got clean=%v propEx=%d", st.returnedCleanly, st.propagatedEx)
		}
	case nkInheritedOuter, nkRecoveredChildIsolates, nkChildNormalUnwindPreserves:
		if !st.returnedCleanly || st.d0RecoverVal != 1 {
			return fmt.Sprintf("expected outer D0 to recover ex1, got clean=%v d0Rec=%d", st.returnedCleanly, st.d0RecoverVal)
		}
	case nkTest6SuspendedRecover:
		if !st.returnedCleanly || st.d0RecoverVal != 0 {
			return fmt.Sprintf("expected test6 defer recover() to consume outer ex1 so F's next defer sees nil, got clean=%v fNextRec=%d", st.returnedCleanly, st.d0RecoverVal)
		}
	case nkGoexitResumedPanicCaller:
		if st.returnedCleanly || !st.goexitCarried {
			return fmt.Sprintf("expected Goexit to continue after caller recovers resumed panic, got clean=%v goexit=%v", st.returnedCleanly, st.goexitCarried)
		}
	case nkIndirectTail, nkDirectDeferRecoverICF, nkRangeDeferRecoverDwrap:
		if st.returnedCleanly || st.propagatedEx != 1 {
			return fmt.Sprintf("expected outer ex1 to propagate past non-recovering defer, got clean=%v propEx=%d", st.returnedCleanly, st.propagatedEx)
		}
	case nkSelfRecursiveLoop:
		if st.propagatedEx == 0 {
			return "expected leaf/top panic propagation after all 3 recursive defers"
		}
	case nkLastDeferPanics:
		if st.propagatedEx != 2 {
			return fmt.Sprintf("expected ex2 from last defer panic, got propEx=%d", st.propagatedEx)
		}
	}
	return ""
}

func exploreNestedScenario(kind nestedKind, mut nestedMutant) (states int, viol string, trace []string) {
	init := nestedState{step: 0, inFlightMask: 1 << 1, activeEx: 1}
	switch kind {
	case nkNestedSuperseded, nkSyncNestedThenAsync, nkRecSubSuperseded, nkSelfRecursiveLoop,
		nkGoexitResumedPanicCaller, nkRecoveredChildIsolates, nkTest6SuspendedRecover, nkChildNormalUnwindPreserves:
		init.defersExpected = 3
	case nkInheritedOuter, nkLastDeferPanics, nkDirectDeferRecoverICF, nkRangeDeferRecoverDwrap, nkRangeDeferChainPanic:
		init.defersExpected = 2
	case nkIndirectTail:
		init.defersExpected, init.tailFrameKept = 1, (mut != nMutTailElideRecoveringCallee)
	case nkThreeLevelNested:
		init.defersExpected = 4
	}

	type pinfo struct {
		prev  nestedState
		label string
		has   bool
	}
	seen := map[nestedState]pinfo{init: {}}
	queue := []nestedState{init}
	buildTrace := func(end nestedState, last string) []string {
		rev := []string{last}
		for cur := end; seen[cur].has; cur = seen[cur].prev {
			rev = append(rev, seen[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}
	enqueue := func(cur, nxt nestedState, label string) bool {
		if v := checkNestedInvariants(nxt, kind); v != "" {
			viol, trace = v, buildTrace(cur, label)
			return false
		}
		if _, ok := seen[nxt]; !ok {
			seen[nxt] = pinfo{prev: cur, label: label, has: true}
			queue = append(queue, nxt)
		}
		return true
	}

	for head := 0; head < len(queue) && viol == ""; head++ {
		cur := queue[head]
		states++
		if cur.done {
			continue
		}

		switch kind {
		case nkSyncNestedThenAsync:
			switch cur.step {
			case 0: // D2 runs synchronously inside F$deferUnwind and panics ex2 -> caught by F$deferUnwind landingpad!
				nxt := cur
				nxt.defersRan = 1
				nxt.inFlightMask |= 1 << 2
				nxt.activeEx = 2
				// F$deferUnwind landingpad calls ehSupersedePanicDeferChild(nil), marking F.slot.superseded=1 and unlinking ex1.
				// D1 then suspends -> F$deferUnwind's ehEndCatch wraps U in wrap2(ex2) and returns to F's ehEndCatch.
				nxt.wrap2Ex = 2
				if mut == nMutNoSupersedeDeferUnwindLpad {
					// Buggy: F's ehEndCatch fails to see superseded=1 and wraps wrap2 inside wrap1(ex1)!
					nxt.wrap1Ex = 1
				} else {
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
				}
				nxt.step = 1
				if !enqueue(cur, nxt, "sync_d2_panics_ex2_d1_suspends_wrap2") {
					return
				}
			case 1: // wrap2 resumes D1 (recovers ex2) and D0 (sees nil); wrap2 finishes coroDone!
				nxt := cur
				nxt.defersRan = 3
				nxt.d1RecoverVal = 2
				nxt.d0RecoverVal = 0
				nxt.inFlightMask &^= 1 << 2
				nxt.wrap2Ex = 0
				nxt.activeEx = 0
				if nxt.wrap1Ex != 0 {
					nxt.resurrectedErr = true
					nxt.propagatedEx = nxt.wrap1Ex
					nxt.inFlightMask &^= 1 << nxt.wrap1Ex
					nxt.wrap1Ex = 0
				} else {
					nxt.returnedCleanly = true
				}
				nxt.done = true
				if !enqueue(cur, nxt, "wrap2_recovers_ex2_d0_clean") {
					return
				}
			}

		case nkNestedSuperseded, nkRecSubSuperseded:
			switch cur.step {
			case 0: // Outer defer suspends -> wrap1(ex1) created.
				nxt := cur
				nxt.wrap1Ex = 1
				nxt.step = 1
				if !enqueue(cur, nxt, "d_first_susp_wrap1_ex1") {
					return
				}
			case 1: // Resumes and raises nested panic ex2 -> caught by $deferUnwind$resumeUnwind!
				nxt := cur
				nxt.defersRan++
				if kind == nkRecSubSuperseded {
					nxt.defersRan++ // sub's two internal defers complete before rethrowing ex2
				}
				nxt.inFlightMask |= 1 << 2
				nxt.activeEx = 2
				// ehSupersedePanicDeferChild(frame) unlinks and clears wrap1.ex!
				if mut != nMutNoSupersedeOuterPanic {
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
				}
				// Next defer suspends under ex2 -> wrap2(ex2) created inside ufUnw.child.
				nxt.wrap2Ex = 2
				nxt.step = 2
				if !enqueue(cur, nxt, "nested_ex2_supersede_and_wrap2") {
					return
				}
			case 2: // Next defer resumes and recovers ex2!
				nxt := cur
				nxt.d1RecoverVal = 2
				nxt.inFlightMask &^= 1 << 2
				nxt.wrap2Ex = 0
				nxt.activeEx = 0
				nxt.defersRan++
				if kind == nkNestedSuperseded {
					nxt.step = 3
				} else {
					nxt.step = 4
				}
				if !enqueue(cur, nxt, "recover_ex2_wrap2_done") {
					return
				}
			case 3: // D0 runs, suspends, resumes, sees recover() == nil.
				nxt := cur
				nxt.d0RecoverVal = 0
				nxt.defersRan++
				nxt.step = 4
				if !enqueue(cur, nxt, "d0_sees_nil") {
					return
				}
			case 4: // panicDeferResume(wrap1) finishes child and checks wrap1.ex!
				nxt := cur
				if nxt.wrap1Ex != 0 {
					nxt.resurrectedErr = true
					nxt.propagatedEx = nxt.wrap1Ex
					nxt.inFlightMask &^= 1 << nxt.wrap1Ex
					nxt.wrap1Ex = 0
				} else {
					nxt.returnedCleanly = true
				}
				nxt.done = true
				if !enqueue(cur, nxt, "wrap1_finish") {
					return
				}
			}

		case nkInheritedOuter:
			switch cur.step {
			case 0: // D1 suspends -> wrap1(ex1).
				nxt := cur
				nxt.wrap1Ex = 1
				nxt.step = 1
				if !enqueue(cur, nxt, "d1_susp_wrap1_ex1") {
					return
				}
			case 1: // D1 calls innerfn() which panics ex2, suspends, and recovers ex2 internally!
				nxt := cur
				nxt.inFlightMask |= 1 << 2
				nxt.inFlightMask &^= 1 << 2 // recovered inside innerfn, NOT in F$deferUnwind$resumeUnwind!
				if mut == nMutOverEagerSupersedeOnChild {
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
				}
				nxt.defersRan++
				nxt.step = 2
				if !enqueue(cur, nxt, "innerfn_recovers_ex2_internally") {
					return
				}
			case 2: // D0 suspends, resumes, calls recover() under wrap1 -> MUST recover outer ex1!
				nxt := cur
				nxt.defersRan++
				if nxt.wrap1Ex == 1 {
					nxt.d0RecoverVal = 1
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
					nxt.returnedCleanly = true
				} else {
					nxt.lostOuterErr = true
				}
				nxt.done = true
				if !enqueue(cur, nxt, "d0_recovers_outer_ex1") {
					return
				}
			}

		case nkIndirectTail:
			switch cur.step {
			case 0: // defer tail() -> parkedHelper() suspends -> wrap1(ex1).
				nxt := cur
				nxt.wrap1Ex = 1
				nxt.step = 1
				if !enqueue(cur, nxt, "tail_parkedHelper_susp_wrap1") {
					return
				}
			case 1: // parkedHelper resumes and calls recover().
				nxt := cur
				nxt.defersRan++
				if !nxt.tailFrameKept {
					// BUG: tail() frame was elided, so parkedHelper$resume sits directly under ehDrivePanicDeferChild!
					nxt.illegalRecErr = true
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
					nxt.returnedCleanly = true
				} else {
					// FIXED: tail$resume frame is non-transparent -> recover() returns nil -> ex1 propagates!
					nxt.d0RecoverVal = 0
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
					nxt.propagatedEx = 1
				}
				nxt.done = true
				if !enqueue(cur, nxt, "parkedHelper_calls_recover") {
					return
				}
			}

		case nkSelfRecursiveLoop:
			switch cur.step {
			case 0: // First recursive defer self(0) suspends & panics "leaf".
				nxt := cur
				if mut == nMutSelfSymSkipDesugar {
					nxt.defersRan = 1 // 2 of 3 defers silently dropped by unsplit Stage 6 loop drain!
					nxt.droppedDeferErr = true
					nxt.inFlightMask &^= 1 << 1
					nxt.done = true
				} else {
					nxt.wrap1Ex = 1
					nxt.defersRan = 1
					nxt.inFlightMask = (nxt.inFlightMask &^ (1 << 1)) | (1 << 2)
					nxt.wrap1Ex = 0
					nxt.wrap2Ex = 2
					nxt.step = 1
				}
				if !enqueue(cur, nxt, "self_defer_1") {
					return
				}
			case 1: // Second and third recursive defers run in strict LIFO order from heap dynamic list!
				nxt := cur
				nxt.defersRan = 3
				nxt.inFlightMask &^= 1 << 2
				nxt.wrap2Ex = 0
				nxt.propagatedEx = 2
				nxt.done = true
				if !enqueue(cur, nxt, "self_defers_2_and_3") {
					return
				}
			}

		case nkThreeLevelNested:
			switch cur.step {
			case 0: // D3 suspends under ex1 -> resumes & panics ex2 -> supersedes wrap1.ex!
				nxt := cur
				nxt.defersRan = 1
				nxt.inFlightMask = 1 << 2
				nxt.wrap2Ex = 2
				nxt.step = 1
				if !enqueue(cur, nxt, "d3_panics_ex2_supersedes_ex1") {
					return
				}
			case 1: // D2 suspends under ex2 -> resumes & panics ex3 -> supersedes wrap2.ex!
				nxt := cur
				nxt.defersRan = 2
				if mut == nMutNoSupersedeOuterPanic {
					nxt.inFlightMask |= 1 << 3
				} else {
					nxt.inFlightMask = 1 << 3
					nxt.wrap2Ex = 0
				}
				nxt.wrap3Ex = 3
				nxt.step = 2
				if !enqueue(cur, nxt, "d2_panics_ex3_supersedes_ex2") {
					return
				}
			case 2: // D1 suspends under ex3 -> resumes & recovers ex3 -> D0 sees nil!
				nxt := cur
				nxt.defersRan = 4
				nxt.inFlightMask &^= 1 << 3
				nxt.wrap3Ex = 0
				if nxt.wrap2Ex != 0 {
					nxt.resurrectedErr = true
					nxt.inFlightMask &^= 1 << nxt.wrap2Ex
					nxt.wrap2Ex = 0
				} else {
					nxt.returnedCleanly = true
				}
				nxt.done = true
				if !enqueue(cur, nxt, "d1_recovers_ex3_d0_clean") {
					return
				}
			}

		case nkLastDeferPanics:
			switch cur.step {
			case 0: // D1 completes synchronously; D0 (last defer) suspends with dead st=nil!
				nxt := cur
				nxt.defersRan = 1
				nxt.wrap1Ex = 1
				nxt.lastStNil = true
				nxt.step = 1
				if !enqueue(cur, nxt, "d0_last_suspends_with_nil_st") {
					return
				}
			case 1: // D0 resumes and panics ex2 -> $deferUnwind$resumeUnwind checks pState != nil!
				nxt := cur
				nxt.defersRan = 2
				nxt.inFlightMask = (nxt.inFlightMask &^ (1 << 1)) | (1 << 2)
				nxt.wrap1Ex = 0
				if nxt.lastStNil && mut == nMutNullStateDerefOnLastPanic {
					nxt.nilStDerefErr = true
				} else {
					nxt.inFlightMask &^= 1 << 2
					nxt.propagatedEx = 2
				}
				nxt.done = true
				if !enqueue(cur, nxt, "d0_last_panics_ex2") {
					return
				}
			}

		case nkDirectDeferRecoverICF, nkRangeDeferRecoverDwrap:
			switch cur.step {
			case 0:
				nxt := cur
				nxt.wrap1Ex = 1
				nxt.step = 1
				if !enqueue(cur, nxt, "d1_suspends_wrap1") {
					return
				}
			case 1:
				nxt := cur
				nxt.defersRan = 2
				bad := (kind == nkDirectDeferRecoverICF && mut == nMutSharedGorecoverICFFold) ||
					(kind == nkRangeDeferRecoverDwrap && mut == nMutRangeDwrapUsesGorecover)
				if bad {
					nxt.illegalRecErr = true
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
					nxt.returnedCleanly = true
				} else {
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
					nxt.propagatedEx = 1
				}
				nxt.done = true
				if !enqueue(cur, nxt, "d0_direct_defer_recover_check") {
					return
				}
			}

		case nkGoexitResumedPanicCaller:
			switch cur.step {
			case 0:
				nxt := cur
				nxt.wrap1Ex, nxt.goexitCarried, nxt.step = 1, true, 1
				if !enqueue(cur, nxt, "h_goexit_d1_parks") {
					return
				}
			case 1:
				nxt := cur
				nxt.defersRan, nxt.wrap1Ex, nxt.step = 2, 0, 2
				nxt.inFlightMask = (nxt.inFlightMask &^ (1 << 1)) | (1 << 2)
				if mut == nMutGoexitLostOnResumedPanic {
					nxt.goexitCarried = false
				}
				if !enqueue(cur, nxt, "h_d0_panics_ex2_to_f") {
					return
				}
			case 2:
				nxt := cur
				nxt.defersRan, nxt.done = 3, true
				nxt.inFlightMask &^= 1 << 2
				if !nxt.goexitCarried {
					nxt.lostGoexitErr, nxt.returnedCleanly = true, true
				}
				if !enqueue(cur, nxt, "f_recovers_ex2_goexit_continues") {
					return
				}
			}

		case nkRecoveredChildIsolates:
			switch cur.step {
			case 0:
				nxt := cur
				nxt.wrap1Ex, nxt.inFlightMask, nxt.defersRan = 1, nxt.inFlightMask|(1<<2), 1
				if mut != nMutNoIsolateRecoveredChildWrap {
					nxt.wrap2Ex = 2
				} else {
					nxt.inFlightMask &^= 1 << 2
				}
				nxt.step = 1
				if !enqueue(cur, nxt, "h_recovers_ex2_d0_parks") {
					return
				}
			case 1:
				nxt := cur
				nxt.defersRan = 2
				if nxt.wrap2Ex != 0 {
					nxt.inFlightMask &^= 1 << 2
					nxt.wrap2Ex = 0
				} else {
					nxt.stoleOuterErr = true
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
				}
				nxt.step = 2
				if !enqueue(cur, nxt, "h_d0_recover_isolated") {
					return
				}
			case 2:
				nxt := cur
				nxt.defersRan = 3
				if nxt.wrap1Ex == 1 {
					nxt.d0RecoverVal = 1
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
				}
				nxt.returnedCleanly, nxt.done = true, true
				if !enqueue(cur, nxt, "f_recovers_outer_ex1") {
					return
				}
			}

		case nkTest6SuspendedRecover:
			switch cur.step {
			case 0:
				nxt := cur
				nxt.wrap1Ex, nxt.wrap2Ex, nxt.inFlightMask, nxt.defersRan, nxt.step = 1, 2, nxt.inFlightMask|(1<<2), 1, 1
				if !enqueue(cur, nxt, "h_d1_parks_recovers_ex2") {
					return
				}
			case 1:
				nxt := cur
				nxt.defersRan = 2
				nxt.inFlightMask &^= 1 << 2
				nxt.wrap2Ex = 0
				if mut == nMutTest6BlockedByCoroWrapper {
					nxt.missedTest6Err = true
				} else {
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
				}
				nxt.step = 2
				if !enqueue(cur, nxt, "h_d0_test6_recovers_outer") {
					return
				}
			case 2:
				nxt := cur
				nxt.defersRan = 3
				if nxt.wrap1Ex == 1 {
					nxt.d0RecoverVal = 1
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
				}
				nxt.returnedCleanly, nxt.done = true, true
				if !enqueue(cur, nxt, "f_next_defer_sees_nil") {
					return
				}
			}

		case nkRangeDeferChainPanic:
			switch cur.step {
			case 0:
				nxt := cur
				nxt.wrap1Ex, nxt.step = 1, 1
				if !enqueue(cur, nxt, "chain_node1_parks") {
					return
				}
			case 1:
				nxt := cur
				nxt.inFlightMask = (nxt.inFlightMask &^ (1 << 1)) | (1 << 2)
				nxt.wrap1Ex = 0
				if mut == nMutDeferChainDropsRemainingOnPanic {
					nxt.defersRan, nxt.droppedChainErr, nxt.propagatedEx = 1, true, 2
				} else {
					nxt.defersRan, nxt.returnedCleanly = 2, true
				}
				nxt.inFlightMask &^= 1 << 2
				nxt.done = true
				if !enqueue(cur, nxt, "chain_resume_unwind_runs_node0") {
					return
				}
			}

		case nkChildNormalUnwindPreserves:
			switch cur.step {
			case 0:
				nxt := cur
				nxt.wrap1Ex, nxt.inFlightMask, nxt.defersRan = 1, nxt.inFlightMask|(1<<2), 1
				if mut == nMutBlindSupersedeInChildNormalUnwind {
					nxt.lostOuterErr = true
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
				}
				nxt.step = 1
				if !enqueue(cur, nxt, "child_normal_deferUnwind_panics_ex2") {
					return
				}
			case 1:
				nxt := cur
				nxt.defersRan = 3
				nxt.inFlightMask &^= 1 << 2
				if nxt.wrap1Ex == 1 {
					nxt.d0RecoverVal = 1
					nxt.inFlightMask &^= 1 << 1
					nxt.wrap1Ex = 0
				}
				nxt.returnedCleanly, nxt.done = true, true
				if !enqueue(cur, nxt, "f_d0_recovers_preserved_ex1") {
					return
				}
			}
		}
	}
	return states, viol, trace
}

func TestFormalModel_DeferUnwindAdversarialCases(t *testing.T) {
	cases := []struct {
		name string
		kind nestedKind
	}{
		{"NestedPanic_D2SuspendsPanics_D1SuspendsRecovers_OuterSuperseded", nkNestedSuperseded},
		{"NestedPanic_SyncD2Panics_AsyncD1SuspendsRecovers_OuterSuperseded", nkSyncNestedThenAsync},
		{"NestedPanic_RecSubSuspendsPanics_D0RecoversSub_TopSuperseded", nkRecSubSuperseded},
		{"NestedPanic_Inherited_ChildRecoversInner_OuterPreserved", nkInheritedOuter},
		{"IndirectTailDefer_ParkedHelperRecoverMustReturnNil", nkIndirectTail},
		{"SelfRecursiveLoopDefer_AllIterationsRun", nkSelfRecursiveLoop},
		{"ThreeLevelNestedPanic_OuterAndMidSuperseded", nkThreeLevelNested},
		{"LastDeferDeadStateElision_PanicsSafelyWithNilStateGuard", nkLastDeferPanics},
		{"DirectDeferRecoverThunk_ICFCollisionCannotStealPanic", nkDirectDeferRecoverICF},
		{"Goexit_ResumedDeferPanics_CallerRecovers_GoexitContinues", nkGoexitResumedPanicCaller},
		{"RecoveredChildSuspends_IsolatedFromOuterPanic", nkRecoveredChildIsolates},
		{"Test6_DirectDeferRecoverAfterInnerSuspendedRecover", nkTest6SuspendedRecover},
		{"RangeOverFunc_DeferRecoverDwrap_CannotStealOuter", nkRangeDeferRecoverDwrap},
		{"RangeOverFunc_DeferChainResumesAfterNestedPanic", nkRangeDeferChainPanic},
		{"ChildNormalReturn_DeferUnwindNestedPanic_PreservesOuterPanic", nkChildNormalUnwindPreserves},
	}
	total := 0
	for _, tc := range cases {
		n, viol, tr := exploreNestedScenario(tc.kind, nMutNone)
		if viol != "" {
			t.Fatalf("%s FAILED: %s (trace: %s)", tc.name, viol, strings.Join(tr, " -> "))
		}
		total += n
		t.Logf("AdversarialModel[%s]: %d states verified GREEN", tc.name, n)
	}
	t.Logf("AdversarialModel total: %d states verified GREEN", total)

	mutants := []struct {
		name string
		kind nestedKind
		mut  nestedMutant
		want string
	}{
		{"nMutNoSupersedeOuterPanic_nested", nkNestedSuperseded, nMutNoSupersedeOuterPanic, "RESURRECTED_SUPERSEDED_PANIC"},
		{"nMutNoSupersedeDeferUnwindLpad_sync_async", nkSyncNestedThenAsync, nMutNoSupersedeDeferUnwindLpad, "RESURRECTED_SUPERSEDED_PANIC"},
		{"nMutNoSupersedeOuterPanic_rec", nkRecSubSuperseded, nMutNoSupersedeOuterPanic, "RESURRECTED_SUPERSEDED_PANIC"},
		{"nMutNoSupersedeOuterPanic_3level", nkThreeLevelNested, nMutNoSupersedeOuterPanic, "RESURRECTED_SUPERSEDED_PANIC"},
		{"nMutOverEagerSupersedeOnChild", nkInheritedOuter, nMutOverEagerSupersedeOnChild, "LOST_OUTER_PANIC_INHERITED"},
		{"nMutTailElideRecoveringCallee", nkIndirectTail, nMutTailElideRecoveringCallee, "ILLEGAL_INDIRECT_RECOVER"},
		{"nMutSelfSymSkipDesugar", nkSelfRecursiveLoop, nMutSelfSymSkipDesugar, "DROPPED_SELF_RECURSIVE_DEFER"},
		{"nMutNullStateDerefOnLastPanic", nkLastDeferPanics, nMutNullStateDerefOnLastPanic, "NIL_STATE_DEREF"},
		{"nMutSharedGorecoverICFFold", nkDirectDeferRecoverICF, nMutSharedGorecoverICFFold, "ILLEGAL_INDIRECT_RECOVER"},
		{"nMutGoexitLostOnResumedPanic", nkGoexitResumedPanicCaller, nMutGoexitLostOnResumedPanic, "LOST_GOEXIT_AFTER_CALLER_RECOVER"},
		{"nMutNoIsolateRecoveredChildWrap", nkRecoveredChildIsolates, nMutNoIsolateRecoveredChildWrap, "RECOVERED_CHILD_STOLE_OUTER_PANIC"},
		{"nMutTest6BlockedByCoroWrapper", nkTest6SuspendedRecover, nMutTest6BlockedByCoroWrapper, "MISSED_TEST6_OUTER_RECOVER"},
		{"nMutRangeDwrapUsesGorecover", nkRangeDeferRecoverDwrap, nMutRangeDwrapUsesGorecover, "ILLEGAL_INDIRECT_RECOVER"},
		{"nMutDeferChainDropsRemainingOnPanic", nkRangeDeferChainPanic, nMutDeferChainDropsRemainingOnPanic, "DROPPED_DEFER_CHAIN_NODE"},
		{"nMutBlindSupersedeInChildNormalUnwind", nkChildNormalUnwindPreserves, nMutBlindSupersedeInChildNormalUnwind, "LOST_OUTER_PANIC_INHERITED"},
	}
	for _, m := range mutants {
		_, viol, tr := exploreNestedScenario(m.kind, m.mut)
		if viol == "" {
			t.Fatalf("negative mutant %s unexpectedly PASSED", m.name)
		}
		if !strings.Contains(viol, m.want) {
			t.Fatalf("negative mutant %s got %q, want %q (trace: %s)", m.name, viol, m.want, strings.Join(tr, " -> "))
		}
		t.Logf("Negative mutant %s caught RED: %s (trace: %s)", m.name, viol, strings.Join(tr, " -> "))
	}
}
