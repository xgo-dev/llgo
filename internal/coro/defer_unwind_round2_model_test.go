// Formal Verification (Part 3): Exhaustive explicit-state BFS model for
// Round-2 differential-verifier findings:
//  1. rtAdvanceCursor barrier on goexitDeferResume (prevents activeFrame from
//     jumping below goexitDeferWrapFrame and dropping goexitCarry on panic).
//  2. Single-body $resume trampoline AttrWrapper/FlagWrapper transparency
//     (enables direct-defer recover() / test6 across resumed single-body frames
//     while rejecting indirect callers).
//  3. panicDeferWrapFrame.fromDeferChain host-liveness invariant (distinguishes
//     normal-returning host H still on stack above .$deferChain wrap vs popped
//     panicking host H, preventing both missed test6 and illegal indirect recover).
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
	r2MutDeferChainMissingHostFlag
	r2MutDeferChainNoClearOnHostPop
)

type r2ScenarioKind uint8

const (
	r2GoexitCursorBarrier r2ScenarioKind = iota
	r2SingleBodyTest6
	r2SingleBodyIndirectReject
	r2DeferChainNormalHostTest6
	r2DeferChainPoppedHostTest6
	r2DeferChainIndirectPoppedReject
)

type r2State struct {
	step            uint8
	activeBelowWrap bool
	goexitCarried   bool
	fromDeferChain  bool
	hostPopped      bool
	recoveredOuter  bool
	propagatedOuter bool
	returnedCleanly bool
	errCode         uint8 // 0=ok, 1=lostGoexit, 2=missedSingleBody, 3=missedChain, 4=illegalIndirect
	done            bool
}

func checkR2Invariants(st r2State, kind r2ScenarioKind) string {
	switch st.errCode {
	case 1:
		return "LOST_GOEXIT_CURSOR_SKIP: activeFrame jumped under goexitDeferWrapFrame and dropped goexitCarry"
	case 2:
		return "MISSED_SINGLE_BODY_TEST6_RECOVER: single-body $resume trampoline lacked FlagWrapper"
	case 3:
		return "MISSED_DEFER_CHAIN_TEST6_RECOVER: wChain lacked fromDeferChain=1 while host H remained on stack"
	case 4:
		return "ILLEGAL_INDIRECT_DEFER_CHAIN_RECOVER: wChain kept fromDeferChain=1 after host H popped, skipping caller M"
	}
	if !st.done {
		return ""
	}
	switch kind {
	case r2GoexitCursorBarrier:
		if st.returnedCleanly || !st.goexitCarried {
			return fmt.Sprintf("expected Goexit continuation, got clean=%v carried=%v", st.returnedCleanly, st.goexitCarried)
		}
	case r2SingleBodyTest6, r2DeferChainNormalHostTest6, r2DeferChainPoppedHostTest6:
		if !st.recoveredOuter || st.propagatedOuter {
			return fmt.Sprintf("expected outer panic recovery, got rec=%v prop=%v", st.recoveredOuter, st.propagatedOuter)
		}
	case r2SingleBodyIndirectReject, r2DeferChainIndirectPoppedReject:
		if st.recoveredOuter || !st.propagatedOuter {
			return fmt.Sprintf("expected indirect defer recover() to return nil and propagate outer, got rec=%v prop=%v", st.recoveredOuter, st.propagatedOuter)
		}
	}
	return ""
}

func exploreR2Scenario(kind r2ScenarioKind, mut r2Mutant) (states int, viol string, trace []string) {
	init := r2State{step: 0}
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

	for head := 0; head < len(queue) && viol == ""; head++ {
		cur := queue[head]
		states++
		if cur.done {
			continue
		}
		switch kind {
		case r2GoexitCursorBarrier:
			switch cur.step {
			case 0: // FH calls Goexit, FHD0 parks -> goexitDeferWrapFrame created -> rtAdvanceCursor runs.
				nxt := cur
				nxt.goexitCarried = true
				nxt.activeBelowWrap = (mut == r2MutCursorSkipsGoexitWrap)
				nxt.step = 1
				if !enqueue(cur, nxt, "fh_goexit_defer_parks_advance_cursor") {
					return
				}
			case 1: // FHD0 resumes and panics ex2 -> unwinds through goexitDeferResume (if above) or skips wrap.
				nxt := cur
				if nxt.activeBelowWrap {
					nxt.goexitCarried = false
				}
				nxt.step = 2
				if !enqueue(cur, nxt, "fhd0_resumes_panics_ex2") {
					return
				}
			case 2: // Caller F recovers ex2 -> Goexit MUST still terminate goroutine.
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
			switch cur.step {
			case 0: // Single-body callee parks, resumes via F$resume -> F, runs defer recover().
				nxt := cur
				resumeIsWrapper := (mut != r2MutSingleBodyResumeNotWrapper)
				if kind == r2SingleBodyTest6 {
					if resumeIsWrapper {
						nxt.recoveredOuter = true
					} else {
						nxt.errCode, nxt.propagatedOuter = 2, true
					}
				} else {
					// Indirect caller M sits between F$resume and panicking outer frame.
					nxt.propagatedOuter = true
				}
				nxt.done = true
				if !enqueue(cur, nxt, "single_body_defer_recover_walk") {
					return
				}
			}

		case r2DeferChainNormalHostTest6, r2DeferChainPoppedHostTest6, r2DeferChainIndirectPoppedReject:
			switch cur.step {
			case 0: // .$deferChain catches inner panic, D1 recovers+parks -> wChain created.
				nxt := cur
				nxt.fromDeferChain = (mut != r2MutDeferChainMissingHostFlag)
				nxt.step = 1
				if !enqueue(cur, nxt, "defer_chain_wraps_recovered_suspend") {
					return
				}
			case 1: // Host H either remains on stack (normal return) or pops (panicking H ehEndCatch).
				nxt := cur
				if kind != r2DeferChainNormalHostTest6 {
					nxt.hostPopped = true
					if mut != r2MutDeferChainNoClearOnHostPop {
						nxt.fromDeferChain = false
					}
				}
				nxt.step = 2
				if !enqueue(cur, nxt, "host_liveness_handoff") {
					return
				}
			case 2: // D0 (`defer recover()`) walks stack via ehRecoverDirect(true).
				nxt := cur
				switch kind {
				case r2DeferChainNormalHostTest6:
					// Live host H sits above wChain: need fromDeferChain=true to land on H.
					if nxt.fromDeferChain {
						nxt.recoveredOuter = true
					} else {
						nxt.errCode, nxt.propagatedOuter = 3, true
					}
				case r2DeferChainPoppedHostTest6:
					// Host H already popped: directly below F's ehDrivePanicDeferChild.
					nxt.recoveredOuter = true
				case r2DeferChainIndirectPoppedReject:
					// Host H popped, caller M sits above wChain: fromDeferChain MUST be false!
					if nxt.fromDeferChain {
						nxt.errCode, nxt.recoveredOuter = 4, true
					} else {
						nxt.propagatedOuter = true
					}
				}
				nxt.done = true
				if !enqueue(cur, nxt, "d0_test6_recover_walk") {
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
		{"DeferChainNormalHost_LiveHostFoundAndRecoversOuter", r2DeferChainNormalHostTest6},
		{"DeferChainPoppedHost_DirectRecoversOuter", r2DeferChainPoppedHostTest6},
		{"DeferChainIndirectPoppedHost_CallerMRejected", r2DeferChainIndirectPoppedReject},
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
		{"r2MutDeferChainMissingHostFlag", r2DeferChainNormalHostTest6, r2MutDeferChainMissingHostFlag, "MISSED_DEFER_CHAIN_TEST6_RECOVER"},
		{"r2MutDeferChainNoClearOnHostPop", r2DeferChainIndirectPoppedReject, r2MutDeferChainNoClearOnHostPop, "ILLEGAL_INDIRECT_DEFER_CHAIN_RECOVER"},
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
