// Formal Verification (Part 3): Exhaustive explicit-state BFS model for
// Round-2 & Round-3 differential-verifier invariants:
//  1. rtAdvanceCursor barrier on goexitDeferResume (prevents activeFrame from
//     jumping below goexitDeferWrapFrame and dropping goexitCarry on panic).
//  2. Single-body $resume trampoline AttrWrapper/FlagWrapper transparency.
//  3. ehSupersedePanicDeferChild intervening-frame check via cframeFlagDeferUnwind
//     (never supersede outer F's panic across a normal-returning user frame H).
//  4. Unified host-selection frame walker (modelRecoverDirect) covering BOTH
//     event orders (host pops AFTER chain catches panic AND host pops BEFORE
//     resumed chain panics) for BOTH direct (F -> H) and indirect (F -> M -> H)
//     callers, catching stale fromDeferChain=1 RED in both directions.
package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

type r2Mutant uint8

const (
	r2MutNone r2Mutant = iota
	r2MutCursorSkipsGoexitWrap
	r2MutSingleBodyResumeNotWrapper
	r2MutGrandchildSkipsUserFrame
	r2MutDeferChainMissingHostFlag
	r2MutDeferChainNoClearOnHostPop
	r2MutResumedChainResurrectsFromDeferChain
)

type r2ScenarioKind uint8

const (
	r2GoexitCursorBarrier r2ScenarioKind = iota
	r2SingleBodyTest6
	r2SingleBodyIndirectReject
	r2SupersedeAcrossDeferUnwindOK
	r2SupersedeAcrossUserFrameReject
	r2DeferChainNormalHostDirect
	r2DeferChainNormalHostIndirect
	r2DeferChainPopAfterDirect
	r2DeferChainPopAfterIndirect
	r2DeferChainPopBeforeDirect
	r2DeferChainPopBeforeIndirect
)

// Explicit call-stack frame kinds walked by modelRecoverDirect (1:1 with
// fault_unix.go / eh_recover_windows_amd64.go ehRecoverDirect(true)).
type mFrameKind uint8

const (
	mfDeferUnwind      mFrameKind = iota // $deferUnwind / .$deferChain / $resumeUnwind
	mfRecoverWrap                        // ehDrivePanicDeferChild / panicDeferResume / rtRecoverWrapResume
	mfSingleBodyResume                   // H$resume single-body trampoline (FlagWrapper unless mutant)
	mfUserFrame                          // non-transparent user Go function (H or M)
	mfOuterOwner                         // F's ehDrivePanicDeferChild (outer panic owner)
)

type mFrame struct {
	kind    mFrameKind
	slotIdx int8 // index into slots slice if this frame owns a slot, else -1
}

type mSlot struct {
	exRecovered    bool
	superseded     bool
	fromDeferChain bool
}

// modelRecoverDirect executes the EXACT unified host-selection + walk-to-owner
// logic of ehRecoverDirect(true) over frames[0..] (innermost first).
func modelRecoverDirect(frames []mFrame, slots []mSlot, singleBodyWrapper bool) bool {
	if len(frames) == 0 || len(slots) == 0 {
		return false
	}
	slotIdx := len(slots) - 1 // innermost active slot
	poppedRecovered := false
	needHostAfterChain := false

	hostIdx := 0
	for hostIdx < len(frames) {
		if slotIdx >= 0 && frames[hostIdx].slotIdx == int8(slotIdx) {
			s := slots[slotIdx]
			if !s.exRecovered {
				return false
			}
			poppedRecovered = true
			if s.fromDeferChain {
				needHostAfterChain = true
			}
			slotIdx--
			for slotIdx >= 0 && slots[slotIdx].superseded {
				slotIdx--
			}
		}
		fk := frames[hostIdx].kind
		if fk == mfDeferUnwind || (needHostAfterChain && fk == mfRecoverWrap) {
			hostIdx++
			continue
		}
		break
	}
	if hostIdx >= len(frames) || slotIdx < 0 {
		return false
	}
	if slots[slotIdx].exRecovered {
		return false
	}
	// Walk upward from hostIdx+1 to the remaining active slot owner.
	for k := hostIdx + 1; k < len(frames); k++ {
		if frames[k].slotIdx == int8(slotIdx) {
			return true
		}
		switch frames[k].kind {
		case mfDeferUnwind:
			continue
		case mfSingleBodyResume:
			if !singleBodyWrapper {
				return false
			}
		case mfRecoverWrap:
			if !poppedRecovered {
				return false
			}
		default:
			return false
		}
	}
	return false
}

type r2State struct {
	step            uint8
	activeBelowWrap bool
	goexitCarried   bool
	outerFAlive     bool
	midIsDeferUnw   bool
	wFromDeferChain bool
	curFromChain    bool
	recoveredOuter  bool
	propagatedOuter bool
	returnedCleanly bool
	errCode         uint8
	done            bool
}

func checkR2Invariants(st r2State, kind r2ScenarioKind) string {
	switch st.errCode {
	case 1:
		return "LOST_GOEXIT_CURSOR_SKIP: activeFrame jumped under goexitDeferWrapFrame and dropped goexitCarry"
	case 2:
		return "MISSED_SINGLE_BODY_TEST6_RECOVER: single-body $resume trampoline lacked FlagWrapper"
	case 3:
		return "SUPERSEDED_OUTER_ACROSS_USER_FRAME: ehSupersedePanicDeferChild matched grandchild across non-unwind user frame H"
	case 4:
		return "MISSED_DEFER_CHAIN_TEST6_RECOVER: direct defer recover() failed to recover outer panic"
	case 5:
		return "ILLEGAL_INDIRECT_DEFER_CHAIN_RECOVER: indirect M -> H defer recover() illegally stole outer panic"
	}
	if !st.done {
		return ""
	}
	switch kind {
	case r2GoexitCursorBarrier:
		if st.returnedCleanly || !st.goexitCarried {
			return fmt.Sprintf("expected Goexit continuation, got clean=%v carried=%v", st.returnedCleanly, st.goexitCarried)
		}
	case r2SupersedeAcrossDeferUnwindOK:
		if st.outerFAlive || st.propagatedOuter {
			return fmt.Sprintf("expected outer F panic superseded across $deferUnwind, got alive=%v prop=%v", st.outerFAlive, st.propagatedOuter)
		}
	case r2SupersedeAcrossUserFrameReject:
		if !st.outerFAlive || !st.propagatedOuter {
			return fmt.Sprintf("expected outer F panic preserved across normal-returning user frame H, got alive=%v prop=%v", st.outerFAlive, st.propagatedOuter)
		}
	case r2SingleBodyTest6, r2DeferChainNormalHostDirect, r2DeferChainPopAfterDirect, r2DeferChainPopBeforeDirect:
		if !st.recoveredOuter || st.propagatedOuter {
			return fmt.Sprintf("expected outer panic recovery, got rec=%v prop=%v", st.recoveredOuter, st.propagatedOuter)
		}
	case r2SingleBodyIndirectReject, r2DeferChainNormalHostIndirect, r2DeferChainPopAfterIndirect, r2DeferChainPopBeforeIndirect:
		if st.recoveredOuter || !st.propagatedOuter {
			return fmt.Sprintf("expected indirect defer recover() to return nil and propagate outer, got rec=%v prop=%v", st.recoveredOuter, st.propagatedOuter)
		}
	}
	return ""
}

func exploreR2Scenario(kind r2ScenarioKind, mut r2Mutant) (states int, viol string, trace []string) {
	init := r2State{step: 0, outerFAlive: true}
	type pinfo struct {
		prev  r2State
		label string
		has   bool
	}
	seen := map[r2State]pinfo{init: {}}
	queue := []r2State{init}
	buildTrace := func(end r2State, last string) []string {
		rev := []string{last}
		for cur := end; seen[cur].has; cur = seen[cur].prev {
			rev = append(rev, seen[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}
	enqueue := func(cur, nxt r2State, label string) bool {
		if v := checkR2Invariants(nxt, kind); v != "" {
			viol, trace = v, buildTrace(cur, label)
			return false
		}
		if _, ok := seen[nxt]; !ok {
			seen[nxt] = pinfo{prev: cur, label: label, has: true}
			queue = append(queue, nxt)
		}
		return true
	}

	evalWalk := func(nxt *r2State, frames []mFrame, slots []mSlot, expectRec bool, missErr uint8) {
		rec := modelRecoverDirect(frames, slots, mut != r2MutSingleBodyResumeNotWrapper)
		nxt.recoveredOuter = rec
		nxt.propagatedOuter = !rec
		if expectRec && !rec {
			nxt.errCode = missErr
		} else if !expectRec && rec {
			nxt.errCode = 5
		}
		nxt.done = true
	}

	for head := 0; head < len(queue) && viol == ""; head++ {
		cur := queue[head]
		states++
		if cur.done {
			continue
		}
		switch kind {
		case r2GoexitCursorBarrier:
			switch cur.step {
			case 0:
				nxt := cur
				nxt.goexitCarried = true
				nxt.activeBelowWrap = (mut == r2MutCursorSkipsGoexitWrap)
				nxt.step = 1
				if !enqueue(cur, nxt, "fh_goexit_defer_parks_advance_cursor") {
					return
				}
			case 1:
				nxt := cur
				if nxt.activeBelowWrap {
					nxt.goexitCarried = false
				}
				nxt.step = 2
				if !enqueue(cur, nxt, "fhd0_resumes_panics_ex2") {
					return
				}
			case 2:
				nxt := cur
				if !nxt.goexitCarried {
					nxt.errCode, nxt.returnedCleanly = 1, true
				}
				nxt.done = true
				if !enqueue(cur, nxt, "f_recovers_ex2_check_goexit") {
					return
				}
			}

		case r2SingleBodyTest6, r2SingleBodyIndirectReject:
			nxt := cur
			slots := []mSlot{{exRecovered: false}}
			var frames []mFrame
			if kind == r2SingleBodyTest6 {
				// H (host) -> H$resume (single-body) -> F$deferChain -> F (slot 0)
				frames = []mFrame{
					{kind: mfUserFrame, slotIdx: -1},
					{kind: mfSingleBodyResume, slotIdx: -1},
					{kind: mfDeferUnwind, slotIdx: -1},
					{kind: mfOuterOwner, slotIdx: 0},
				}
			} else {
				// H -> H$resume -> M (indirect caller) -> F (slot 0)
				frames = []mFrame{
					{kind: mfUserFrame, slotIdx: -1},
					{kind: mfSingleBodyResume, slotIdx: -1},
					{kind: mfUserFrame, slotIdx: -1},
					{kind: mfOuterOwner, slotIdx: 0},
				}
			}
			evalWalk(&nxt, frames, slots, kind == r2SingleBodyTest6, 2)
			if !enqueue(cur, nxt, "single_body_test6_walk") {
				return
			}

		case r2SupersedeAcrossDeferUnwindOK, r2SupersedeAcrossUserFrameReject:
			switch cur.step {
			case 0: // wF.hdr.child == mid; mid.child == .$deferChain$frame
				nxt := cur
				nxt.midIsDeferUnw = (kind == r2SupersedeAcrossDeferUnwindOK)
				nxt.step = 1
				if !enqueue(cur, nxt, "defer_chain_parks_under_mid") {
					return
				}
			case 1: // boom resumes & panics -> ehSupersedePanicDeferChild(frame, isChain=true)
				nxt := cur
				matched := nxt.midIsDeferUnw || (mut == r2MutGrandchildSkipsUserFrame)
				if matched {
					nxt.outerFAlive = false
					if !nxt.midIsDeferUnw {
						nxt.errCode = 3
					}
				}
				nxt.step = 2
				if !enqueue(cur, nxt, "supersede_grandchild_check") {
					return
				}
			case 2: // rec recovers inner "B" -> finish wF
				nxt := cur
				nxt.propagatedOuter = nxt.outerFAlive
				nxt.done = true
				if !enqueue(cur, nxt, "wF_finish_after_inner_recover") {
					return
				}
			}

		case r2DeferChainNormalHostDirect, r2DeferChainNormalHostIndirect:
			switch cur.step {
			case 0: // Normal-returning H calls .$deferChain -> D2 panics -> D1 recovers+parks -> wChain
				nxt := cur
				nxt.wFromDeferChain = (mut != r2MutDeferChainMissingHostFlag)
				nxt.step = 1
				if !enqueue(cur, nxt, "normal_host_defer_chain_wraps") {
					return
				}
			case 1: // D0 (`defer recover()`) walks live stack via unified modelRecoverDirect!
				nxt := cur
				slots := []mSlot{
					{exRecovered: false}, // slot 0: F
					{exRecovered: true, fromDeferChain: nxt.wFromDeferChain}, // slot 1: wChain
				}
				frames := []mFrame{
					{kind: mfDeferUnwind, slotIdx: -1}, // .$deferChain$resume
					{kind: mfRecoverWrap, slotIdx: 1},  // ehDrivePanicDeferChild(wChain)
					{kind: mfRecoverWrap, slotIdx: -1}, // panicDeferResume(wChain)
					{kind: mfUserFrame, slotIdx: -1},   // live host H
					{kind: mfSingleBodyResume, slotIdx: -1},
				}
				if kind == r2DeferChainNormalHostIndirect {
					frames = append(frames, mFrame{kind: mfUserFrame, slotIdx: -1}) // caller M
				}
				frames = append(frames, mFrame{kind: mfOuterOwner, slotIdx: 0}) // F
				evalWalk(&nxt, frames, slots, kind == r2DeferChainNormalHostDirect, 4)
				if !enqueue(cur, nxt, "normal_host_d0_walk") {
					return
				}
			}

		case r2DeferChainPopAfterDirect, r2DeferChainPopAfterIndirect:
			switch cur.step {
			case 0: // H panics -> .$deferChain catches inner2 -> D1 recovers+parks -> wChain
				nxt := cur
				nxt.wFromDeferChain = (mut != r2MutDeferChainMissingHostFlag)
				nxt.step = 1
				if !enqueue(cur, nxt, "chain_catches_inner2_wraps_wChain") {
					return
				}
			case 1: // H pops AFTER chain catches panic via H.ehEndCatch (clears wChain.fromDeferChain!)
				nxt := cur
				if mut != r2MutDeferChainNoClearOnHostPop {
					nxt.wFromDeferChain = false
				}
				nxt.step = 2
				if !enqueue(cur, nxt, "host_H_pops_after_chain") {
					return
				}
			case 2: // D0 (`defer recover()`) walks stack where H is gone!
				nxt := cur
				slots := []mSlot{
					{exRecovered: false}, // slot 0: F
					{exRecovered: true, fromDeferChain: nxt.wFromDeferChain}, // slot 1: wChain
				}
				frames := []mFrame{
					{kind: mfDeferUnwind, slotIdx: -1}, // .$deferChain$resume
					{kind: mfRecoverWrap, slotIdx: 1},  // ehDrivePanicDeferChild(wChain)
					{kind: mfRecoverWrap, slotIdx: -1}, // panicDeferResume(wChain)
				}
				if kind == r2DeferChainPopAfterIndirect {
					frames = append(frames, mFrame{kind: mfUserFrame, slotIdx: -1}) // caller M!
				}
				frames = append(frames, mFrame{kind: mfOuterOwner, slotIdx: 0}) // F!
				evalWalk(&nxt, frames, slots, kind == r2DeferChainPopAfterDirect, 4)
				if !enqueue(cur, nxt, "pop_after_d0_walk") {
					return
				}
			}

		case r2DeferChainPopBeforeDirect, r2DeferChainPopBeforeIndirect:
			switch cur.step {
			case 0: // H panics "H" -> boom parks -> H pops BEFORE resumed chain panics -> wH(fromDeferChain=0)!
				nxt := cur
				nxt.wFromDeferChain = false
				nxt.step = 1
				if !enqueue(cur, nxt, "host_H_pops_before_resumed_chain_panics") {
					return
				}
			case 1: // boom resumes & panics "B" -> .$deferChain$resumeUnwind runs ehSupersedePanicDeferChild
				nxt := cur
				if mut == r2MutResumedChainResurrectsFromDeferChain {
					nxt.curFromChain = true // BUG P1 #2: blindly sets fromDeferChain=1!
				} else {
					nxt.curFromChain = nxt.wFromDeferChain // FIX: inherits 0 from wH!
				}
				nxt.step = 2
				if !enqueue(cur, nxt, "resumed_chain_supersedes_wH") {
					return
				}
			case 2: // D1 recovers "B"; D0 (`defer recover()`) runs inside .$deferChain$resumeUnwind!
				nxt := cur
				slots := []mSlot{
					{exRecovered: false},                                  // slot 0: F
					{exRecovered: false, superseded: true},                // slot 1: wH (superseded)
					{exRecovered: true, fromDeferChain: nxt.curFromChain}, // slot 2: .$deferChain$resume cur
				}
				frames := []mFrame{
					{kind: mfDeferUnwind, slotIdx: -1}, // .$deferChain (inner drain)
					{kind: mfDeferUnwind, slotIdx: -1}, // .$deferChain$resumeUnwind
					{kind: mfDeferUnwind, slotIdx: 2},  // .$deferChain$resume (owns slot 2)
					{kind: mfRecoverWrap, slotIdx: 1},  // ehDrivePanicDeferChild(wH)
					{kind: mfRecoverWrap, slotIdx: -1}, // panicDeferResume(wH)
				}
				if kind == r2DeferChainPopBeforeIndirect {
					frames = append(frames, mFrame{kind: mfUserFrame, slotIdx: -1}) // caller M!
				}
				frames = append(frames, mFrame{kind: mfOuterOwner, slotIdx: 0}) // F!
				evalWalk(&nxt, frames, slots, kind == r2DeferChainPopBeforeDirect, 4)
				if !enqueue(cur, nxt, "pop_before_d0_walk") {
					return
				}
			}
		}
	}
	return states, viol, trace
}

func TestFormalModel_DeferUnwindRound2DiffCases(t *testing.T) {
	cases := []struct {
		name string
		kind r2ScenarioKind
	}{
		{"GoexitCursorBarrier_PreservesGoexitCarryOnPanic", r2GoexitCursorBarrier},
		{"SingleBodyTest6_ResumeWrapperTransparent", r2SingleBodyTest6},
		{"SingleBodyIndirect_NonTransparentCallerRejected", r2SingleBodyIndirectReject},
		{"SupersedeGrandchild_AcrossDeferUnwind_Allowed", r2SupersedeAcrossDeferUnwindOK},
		{"SupersedeGrandchild_AcrossNormalUserFrame_Rejected", r2SupersedeAcrossUserFrameReject},
		{"DeferChainNormalHost_Direct_RecoversOuter", r2DeferChainNormalHostDirect},
		{"DeferChainNormalHost_Indirect_CallerMRejected", r2DeferChainNormalHostIndirect},
		{"DeferChainPopAfter_Direct_RecoversOuter", r2DeferChainPopAfterDirect},
		{"DeferChainPopAfter_Indirect_CallerMRejected", r2DeferChainPopAfterIndirect},
		{"DeferChainPopBefore_Direct_RecoversOuter", r2DeferChainPopBeforeDirect},
		{"DeferChainPopBefore_Indirect_CallerMRejected", r2DeferChainPopBeforeIndirect},
	}
	total := 0
	for _, tc := range cases {
		n, viol, tr := exploreR2Scenario(tc.kind, r2MutNone)
		if viol != "" {
			t.Fatalf("%s FAILED: %s (trace: %s)", tc.name, viol, strings.Join(tr, " -> "))
		}
		total += n
		t.Logf("Round2DiffModel[%s]: %d states verified GREEN", tc.name, n)
	}
	t.Logf("Round2DiffModel total: %d states verified GREEN", total)

	mutants := []struct {
		name string
		kind r2ScenarioKind
		mut  r2Mutant
		want string
	}{
		{"r2MutCursorSkipsGoexitWrap", r2GoexitCursorBarrier, r2MutCursorSkipsGoexitWrap, "LOST_GOEXIT_CURSOR_SKIP"},
		{"r2MutSingleBodyResumeNotWrapper", r2SingleBodyTest6, r2MutSingleBodyResumeNotWrapper, "MISSED_SINGLE_BODY_TEST6_RECOVER"},
		{"r2MutGrandchildSkipsUserFrame", r2SupersedeAcrossUserFrameReject, r2MutGrandchildSkipsUserFrame, "SUPERSEDED_OUTER_ACROSS_USER_FRAME"},
		{"r2MutDeferChainMissingHostFlag", r2DeferChainNormalHostDirect, r2MutDeferChainMissingHostFlag, "MISSED_DEFER_CHAIN_TEST6_RECOVER"},
		{"r2MutDeferChainNoClearOnHostPop_Direct", r2DeferChainPopAfterDirect, r2MutDeferChainNoClearOnHostPop, "MISSED_DEFER_CHAIN_TEST6_RECOVER"},
		{"r2MutDeferChainNoClearOnHostPop_Indirect", r2DeferChainPopAfterIndirect, r2MutDeferChainNoClearOnHostPop, "ILLEGAL_INDIRECT_DEFER_CHAIN_RECOVER"},
		{"r2MutResumedChainResurrectsFromDeferChain_Direct", r2DeferChainPopBeforeDirect, r2MutResumedChainResurrectsFromDeferChain, "MISSED_DEFER_CHAIN_TEST6_RECOVER"},
		{"r2MutResumedChainResurrectsFromDeferChain_Indirect", r2DeferChainPopBeforeIndirect, r2MutResumedChainResurrectsFromDeferChain, "ILLEGAL_INDIRECT_DEFER_CHAIN_RECOVER"},
	}
	for _, m := range mutants {
		_, viol, tr := exploreR2Scenario(m.kind, m.mut)
		if viol == "" {
			t.Fatalf("negative mutant %s unexpectedly PASSED", m.name)
		}
		if !strings.Contains(viol, m.want) {
			t.Fatalf("negative mutant %s got %q, want %q (trace: %s)", m.name, viol, m.want, strings.Join(tr, " -> "))
		}
		t.Logf("Negative mutant %s caught RED: %s (trace: %s)", m.name, viol, strings.Join(tr, " -> "))
	}
}
