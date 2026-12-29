package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

// Exhaustive BFS formal specification and verification of LLGo's unified
// minimal scheduler core:
//   - Immutable g.role (gRoleNormal=0, gRoleMain=1, gRoleForeignExt=2) and
//     explicit atomic g.execKind (gExecDirectThread=0, gExecStackless=1,
//     reserved gExecStackful=2), published as debugabi layout v4
//     (0 = direct OS thread, 1 = stackless coroutine, 2 = stackful).
//   - Single suspendability predicate:
//       canSuspendOn(mp, gp) = mp.activeLoop && gp.execKind == gExecStackless && gp.lockedCount == 0
//     exact complement needsDirectMPark(mp, gp) = !canSuspendOn(mp, gp), and
//     ready routing usesDirectPark(gp) = gp.lockedCount > 0 || gp.execKind != gExecStackless.
//   - Model A (this file): unified stackless/direct-thread park/wake,
//     LockOSThread, mainG lifecycle, Go->C->Go callbacks, modeled
//     gRoleForeignExt direct park/wake, and foreign C thread deadlock safety.
//   - Model B (sched_shrunk_ext_model_test.go): GOMAXPROCS shrink (2->1) under
//     STW GC, organic post-STW resume, warmed idle worker, mainG migration onto
//     worker M1, nosplit spin, foreign timer wait, netpoll release/handoff
//     races, and standalone sysmon rescue.

const (
	modelGExecDirectThread, modelGExecStackless, modelGExecStackful uint32 = 0, 1, 2
	modelGRoleNormal, modelGRoleMain, modelGRoleForeignExt          uint8  = 0, 1, 2
	modelGParkNone, modelGParkParking, modelGParkWaiting            uint32 = 0, 1, 2
	modelGParkWoken                                                 uint32 = 3
)

type modelGSpec struct {
	role        uint8
	execKind    uint32
	lockedCount uint16
}

func (g modelGSpec) usesDirectPark() bool {
	return g.lockedCount > 0 || g.execKind != modelGExecStackless
}
func modelCanSuspendOn(activeLoop bool, g modelGSpec) bool {
	return activeLoop && g.execKind == modelGExecStackless && g.lockedCount == 0
}
func modelNeedsDirectMPark(activeLoop bool, g modelGSpec) bool {
	return !modelCanSuspendOn(activeLoop, g)
}

type bfsEdge[S comparable] struct {
	label string
	next  S
}

func exploreBFS[S comparable](init S, check func(S) string, term func(S) bool, nextFn func(S) []bfsEdge[S]) (int, string, bool, []string) {
	type pinfo struct {
		prev  S
		label string
		has   bool
	}
	visited := map[S]pinfo{init: {}}
	queue := []S{init}
	revAdj := make(map[S][]S)
	var terminals []S
	traceOf := func(st S) []string {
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
		cur := queue[head]
		if v := check(cur); v != "" {
			return len(visited), v, false, traceOf(cur)
		}
		if term(cur) {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range nextFn(cur) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}
	canFinish := make(map[S]bool, len(visited))
	rqueue := append([]S(nil), terminals...)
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
			return len(visited), "", true, traceOf(st)
		}
	}
	return len(visited), "", false, nil
}

func assertMutantCaught(t *testing.T, name string, n int, viol string, dl bool, tr []string, wantDL bool, wantMatch string) {
	t.Helper()
	if wantDL {
		if !dl {
			t.Fatalf("mutant %s was not caught as deadlock (%d states)", name, n)
		}
		t.Logf("mutant %s caught deadlock (%d states): %s", name, n, strings.Join(tr, " -> "))
		return
	}
	if !strings.Contains(viol, wantMatch) {
		t.Fatalf("mutant %s viol=%q, want %q (%d states)", name, viol, wantMatch, n)
	}
	t.Logf("mutant %s rejected (%s): %s", name, viol, strings.Join(tr, " -> "))
}

// --- Model A: Unified Park / Wake, LockOSThread, mainG & ForeignExt ---

type (
	pwMutant   uint8
	pwScenario uint8
)

const (
	pwMutantNone, pwMutantDirectWakeOmitted, pwMutantStacklessParkNoCAS pwMutant = 0, 1, 2
	pwMutantFalseDeadlockForeignActive, pwMutantForeignExtStackless     pwMutant = 3, 4

	pwScenMainStacklessWake, pwScenMainLockOSThread, pwScenMainDirectInit pwScenario = 0, 1, 2
	pwScenMainCallbackNoLoop, pwScenForeignExtActiveSend                  pwScenario = 3, 4
	pwScenForeignExtTimerWait, pwScenForeignExtExitDeadlock               pwScenario = 5, 6
	pwScenForeignExtDirectParkWake                                        pwScenario = 7
)

type pwState struct {
	scen                                 pwScenario
	gRole, gPC, wakerPC, extPC           uint8
	gExecKind, gParkState                uint32
	gFutexSeq, gSeenSeq                  uint32
	gLockedCount                         uint16
	extRole                              uint8
	extExecKind                          uint32
	runnableExt                          int8
	gActiveLoop, extTimerWait, eventDone bool
	m0Deadlock, falseDeadlock            bool
}

func (s pwState) targetSpec() modelGSpec { return modelGSpec{s.gRole, s.gExecKind, s.gLockedCount} }
func (s pwState) extSpec() modelGSpec    { return modelGSpec{s.extRole, s.extExecKind, 0} }

func (s pwState) checkSafety() string {
	for _, pair := range []struct {
		active bool
		sp     modelGSpec
	}{
		{s.gActiveLoop, s.targetSpec()},
		{false, s.extSpec()},
	} {
		if modelCanSuspendOn(pair.active, pair.sp) == modelNeedsDirectMPark(pair.active, pair.sp) {
			return "Split-Brain Predicate: canSuspendOn and needsDirectMPark disagree"
		}
		if pair.sp.role == modelGRoleForeignExt && pair.sp.execKind != modelGExecDirectThread {
			return "Role Safety: gRoleForeignExt entered non-direct execution mode"
		}
		if pair.sp.role == modelGRoleForeignExt && !pair.sp.usesDirectPark() {
			return "Role Safety: gRoleForeignExt must always use direct park"
		}
		if pair.sp.role > modelGRoleForeignExt {
			return fmt.Sprintf("Role Safety: invalid g.role=%d", pair.sp.role)
		}
	}
	if s.runnableExt < 0 {
		return fmt.Sprintf("Counter Underflow: runnableExt=%d", s.runnableExt)
	}
	if s.falseDeadlock {
		return fmt.Sprintf("False Deadlock: extPC=%d runnableExt=%d extTimer=%v", s.extPC, s.runnableExt, s.extTimerWait)
	}
	return ""
}

func (s pwState) isTerminal() bool {
	if s.scen == pwScenForeignExtExitDeadlock {
		return s.m0Deadlock && s.extPC == 0 && s.runnableExt == 0 && !s.extTimerWait
	}
	if s.scen == pwScenForeignExtDirectParkWake {
		return s.gPC == 4 && s.gRole == modelGRoleForeignExt && s.gExecKind == modelGExecDirectThread && s.wakerPC == 2
	}
	if s.scen <= pwScenMainCallbackNoLoop {
		return s.gPC == 4 && s.gExecKind == modelGExecDirectThread && s.wakerPC == 2 && s.gLockedCount == 0
	}
	return s.gPC == 4 && s.wakerPC == 2 && s.extPC == 0 && s.runnableExt == 0 && !s.extTimerWait
}

func pwNextStates(s pwState, mut pwMutant) []bfsEdge[pwState] {
	var out []bfsEdge[pwState]
	emit := func(l string, f func(*pwState)) {
		ns := s
		f(&ns)
		out = append(out, bfsEdge[pwState]{l, ns})
	}
	exitTarget := func(ns *pwState) {
		ns.gLockedCount, ns.gExecKind, ns.gActiveLoop, ns.gPC = 0, modelGExecDirectThread, false, 4
	}
	canSusp := modelCanSuspendOn(s.gActiveLoop, s.targetSpec())

	switch s.gPC {
	case 0:
		switch s.scen {
		case pwScenMainLockOSThread:
			emit("mainG:LockOSThread", func(ns *pwState) {
				ns.gExecKind, ns.gActiveLoop, ns.gLockedCount, ns.gPC = modelGExecStackless, true, 1, 1
			})
		case pwScenMainDirectInit:
			emit("mainG:initDirect", func(ns *pwState) { ns.gExecKind, ns.gActiveLoop, ns.gPC = modelGExecDirectThread, false, 1 })
		case pwScenMainCallbackNoLoop:
			emit("mainG:callbackNoLoop", func(ns *pwState) { ns.gExecKind, ns.gActiveLoop, ns.gPC = modelGExecStackless, false, 1 })
		case pwScenForeignExtDirectParkWake:
			emit("extG:attachForeignCallback", func(ns *pwState) {
				ns.gActiveLoop, ns.gPC = false, 1
				if mut == pwMutantForeignExtStackless {
					ns.gExecKind = modelGExecStackless
				}
			})
		default:
			emit("mainG:rtRunMain(Stackless)", func(ns *pwState) { ns.gExecKind, ns.gActiveLoop, ns.gPC = modelGExecStackless, true, 1 })
		}
	case 1:
		if s.eventDone {
			emit("targetG:sawDone->exit", exitTarget)
		} else if canSusp {
			emit("targetG:gopark(Parking)", func(ns *pwState) { ns.gParkState, ns.gPC = modelGParkParking, 2 })
		} else {
			emit("targetG:directParkSeq", func(ns *pwState) { ns.gSeenSeq, ns.gPC = s.gFutexSeq, 2 })
		}
	case 2:
		if canSusp {
			if mut == pwMutantStacklessParkNoCAS || s.gParkState == modelGParkParking {
				emit("targetG:commitWaiting", func(ns *pwState) { ns.gParkState, ns.gPC = modelGParkWaiting, 3 })
			} else {
				emit("targetG:commitSawWoken", func(ns *pwState) { ns.gParkState, ns.gPC = modelGParkNone, 1 })
			}
		} else if s.eventDone {
			emit("targetG:directSawDone", exitTarget)
		} else if s.gFutexSeq != s.gSeenSeq {
			emit("targetG:directSeqChanged", func(ns *pwState) { ns.gPC = 1 })
		} else {
			emit("targetG:osFutexWait", func(ns *pwState) { ns.gPC = 3 })
		}
	case 3:
		if canSusp {
			if s.gParkState == modelGParkNone {
				emit("targetG:stacklessResumed", func(ns *pwState) { ns.gPC = 1 })
			} else if s.scen >= pwScenForeignExtActiveSend && s.scen <= pwScenForeignExtExitDeadlock {
				hasExt := (s.runnableExt > 0 || s.extTimerWait) && mut != pwMutantFalseDeadlockForeignActive
				if s.wakerPC == 2 && !hasExt && !s.eventDone {
					if s.extPC != 0 || s.extTimerWait {
						emit("M0:FALSE_DEADLOCK", func(ns *pwState) { ns.falseDeadlock = true })
					} else {
						emit("M0:trueDeadlock", func(ns *pwState) { ns.m0Deadlock = true })
					}
				}
			}
		} else if s.gFutexSeq != s.gSeenSeq {
			emit("targetG:directFutexWoken", func(ns *pwState) { ns.gPC = 1 })
		}
	}

	wakeTarget := func(ns *pwState) string {
		if ns.targetSpec().usesDirectPark() {
			if mut == pwMutantDirectWakeOmitted {
				return "mutantSkipDirectWake"
			}
			ns.gFutexSeq++
			return "rtWakeDirectParkedG"
		}
		switch ns.gParkState {
		case modelGParkParking:
			ns.gParkState = modelGParkWoken
			return "goready(Parking->Woken)"
		case modelGParkWaiting:
			ns.gParkState = modelGParkNone
			return "goready(Waiting->None)"
		default:
			if mut == pwMutantDirectWakeOmitted {
				return "mutantColdDirectWakeOmitted"
			}
			ns.gFutexSeq++
			return "goready(cold->rtWakeDirectParkedG)"
		}
	}

	switch s.scen {
	case pwScenMainStacklessWake, pwScenMainLockOSThread, pwScenMainDirectInit,
		pwScenMainCallbackNoLoop, pwScenForeignExtDirectParkWake:
		if s.wakerPC == 0 {
			emit("waker:publishDone", func(ns *pwState) { ns.eventDone, ns.wakerPC = true, 1 })
		} else if s.wakerPC == 1 {
			ns := s
			tag := wakeTarget(&ns)
			ns.wakerPC = 2
			out = append(out, bfsEdge[pwState]{"waker:" + tag, ns})
		}
	case pwScenForeignExtActiveSend:
		if s.extPC == 1 {
			ns := s
			ns.eventDone = true
			tag := wakeTarget(&ns)
			ns.runnableExt--
			ns.extPC = 0
			out = append(out, bfsEdge[pwState]{"foreignExt:send+" + tag, ns})
		}
	case pwScenForeignExtTimerWait:
		switch s.extPC {
		case 1:
			emit("foreignExt:time.Sleep", func(ns *pwState) { ns.extTimerWait, ns.extPC = true, 2; ns.runnableExt-- })
		case 2:
			emit("timerPoll:fireForeignTimer", func(ns *pwState) { ns.extTimerWait, ns.extPC = false, 3; ns.runnableExt++ })
		case 3:
			ns := s
			ns.eventDone = true
			tag := wakeTarget(&ns)
			ns.runnableExt--
			ns.extPC = 0
			out = append(out, bfsEdge[pwState]{"foreignExt:sendAfterSleep+" + tag, ns})
		}
	case pwScenForeignExtExitDeadlock:
		if s.extPC == 1 {
			emit("foreignExt:exitNoSend", func(ns *pwState) { ns.runnableExt--; ns.extPC = 0 })
		}
	}
	return out
}

func runParkWakeModel(scen pwScenario, mut pwMutant) (int, string, bool, []string) {
	init := pwState{
		scen:        scen,
		gRole:       modelGRoleMain,
		gExecKind:   modelGExecDirectThread,
		extRole:     modelGRoleForeignExt,
		extExecKind: modelGExecDirectThread,
	}
	if scen == pwScenForeignExtDirectParkWake {
		init.gRole = modelGRoleForeignExt
		init.gExecKind = modelGExecDirectThread
	} else if scen >= pwScenForeignExtActiveSend && scen <= pwScenForeignExtExitDeadlock {
		init.wakerPC, init.extPC, init.runnableExt = 2, 1, 1
	}
	return exploreBFS(init, pwState.checkSafety, pwState.isTerminal, func(s pwState) []bfsEdge[pwState] {
		return pwNextStates(s, mut)
	})
}

func TestFormalUnifiedSchedulerCore(t *testing.T) {
	t.Run("ParkWakeAndRoleLifecycle", func(t *testing.T) {
		scenarios := []struct {
			name string
			scen pwScenario
		}{
			{"MainStacklessWake", pwScenMainStacklessWake},
			{"MainLockOSThread", pwScenMainLockOSThread},
			{"MainDirectInit", pwScenMainDirectInit},
			{"MainCallbackNoLoop", pwScenMainCallbackNoLoop},
			{"ForeignExtActiveSend", pwScenForeignExtActiveSend},
			{"ForeignExtTimerWait", pwScenForeignExtTimerWait},
			{"ForeignExtExitDeadlock", pwScenForeignExtExitDeadlock},
			{"ForeignExtDirectParkWake", pwScenForeignExtDirectParkWake},
		}
		total := 0
		for _, sc := range scenarios {
			n, viol, dl, tr := runParkWakeModel(sc.scen, pwMutantNone)
			if viol != "" || dl {
				t.Fatalf("%s failed: viol=%q dl=%v trace=%v", sc.name, viol, dl, tr)
			}
			total += n
		}
		t.Logf("Model A (ParkWakeAndRoleLifecycle): %d states across %d scenarios, 0 violations", total, len(scenarios))

		for _, tc := range []struct {
			name      string
			scen      pwScenario
			mut       pwMutant
			wantDL    bool
			wantMatch string
		}{
			{"Mutant_DirectWakeOmitted_LockOSThread", pwScenMainLockOSThread, pwMutantDirectWakeOmitted, true, ""},
			{"Mutant_DirectWakeOmitted_CallbackNoLoop", pwScenMainCallbackNoLoop, pwMutantDirectWakeOmitted, true, ""},
			{"Mutant_DirectWakeOmitted_ForeignExt", pwScenForeignExtDirectParkWake, pwMutantDirectWakeOmitted, true, ""},
			{"Mutant_StacklessParkNoCAS_LostWake", pwScenMainStacklessWake, pwMutantStacklessParkNoCAS, true, ""},
			{"Mutant_FalseDeadlock_ForeignActive", pwScenForeignExtActiveSend, pwMutantFalseDeadlockForeignActive, false, "False Deadlock"},
			{"Mutant_FalseDeadlock_ForeignTimer", pwScenForeignExtTimerWait, pwMutantFalseDeadlockForeignActive, false, "False Deadlock"},
			{"Mutant_ForeignExtRoleSafetyViolation", pwScenForeignExtDirectParkWake, pwMutantForeignExtStackless, false, "Role Safety"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				n, viol, dl, tr := runParkWakeModel(tc.scen, tc.mut)
				assertMutantCaught(t, tc.name, n, viol, dl, tr, tc.wantDL, tc.wantMatch)
			})
		}
	})
}

// Model D: Exhaustive BFS verification of gcConcBgWorkers cycle-epoch safety
// across STW shrink + rtEnsurePForGo + mark termination + next cycle STW1.
type bgWorkerMutant uint8

const (
	bgWorkerMutantNone bgWorkerMutant = iota
	bgWorkerMutantHeldAcrossSTWUncheckedDec
)

type bgWorkerState struct {
	cycleSeq        uint8 // 0 -> 1 -> 2
	gcState         uint8 // 0=idle, 1=marking
	bgWorkers       int8  // must never underflow (< 0)
	workerPC        uint8 // 0=idle, 1=acquired, 3=parkedSTW, 4=done
	workerCycle     uint8
	workerHoldSlot  bool
	secondStarted   bool
	secondCompleted bool
}

func (s bgWorkerState) checkSafety() string {
	if s.bgWorkers < 0 {
		return fmt.Sprintf("gcConcBgWorkers UNDERFLOW: bgWorkers=%d (unsigned 0xFFFFFFFF blocks next cycle)", s.bgWorkers)
	}
	if s.bgWorkers > 1 {
		return fmt.Sprintf("gcConcBgWorkers OVERFLOW: bgWorkers=%d > target=1", s.bgWorkers)
	}
	return ""
}

func (s bgWorkerState) isTerminal() bool {
	return s.cycleSeq == 2 && s.gcState == 0 && s.workerPC == 4 && s.bgWorkers == 0 && s.secondCompleted
}

func runBgWorkerModel(mut bgWorkerMutant) (int, string, bool, []string) {
	init := bgWorkerState{cycleSeq: 0, gcState: 1}
	return exploreBFS(init, bgWorkerState.checkSafety, bgWorkerState.isTerminal, func(s bgWorkerState) []bfsEdge[bgWorkerState] {
		var out []bfsEdge[bgWorkerState]
		emit := func(l string, f func(*bgWorkerState)) {
			ns := s
			f(&ns)
			out = append(out, bfsEdge[bgWorkerState]{l, ns})
		}
		switch s.workerPC {
		case 0:
			if s.gcState == 1 && s.bgWorkers < 1 {
				emit("W1:acquireBgWorkerSlot", func(ns *bgWorkerState) {
					ns.bgWorkers++
					ns.workerCycle = s.cycleSeq
					ns.workerHoldSlot = true
					ns.workerPC = 1
				})
			}
		case 1:
			if mut == bgWorkerMutantHeldAcrossSTWUncheckedDec {
				emit("W1:mutantParkInSTWWhileHoldingBgSlot", func(ns *bgWorkerState) {
					ns.workerPC = 3
				})
			} else {
				emit("W1:releaseBgSlotBeforeSTWPark", func(ns *bgWorkerState) {
					if ns.workerHoldSlot && ns.bgWorkers > 0 && ns.cycleSeq == ns.workerCycle {
						ns.bgWorkers--
					}
					ns.workerHoldSlot = false
					ns.workerPC = 3
				})
			}
		case 3:
			emit("W1:exitSTWPark+finish", func(ns *bgWorkerState) {
				if ns.workerHoldSlot {
					if mut == bgWorkerMutantHeldAcrossSTWUncheckedDec {
						ns.bgWorkers--
					} else if ns.bgWorkers > 0 && ns.cycleSeq == ns.workerCycle {
						ns.bgWorkers--
					}
					ns.workerHoldSlot = false
				}
				ns.workerPC = 4
			})
		}
		if s.cycleSeq == 0 && s.gcState == 1 && (s.workerPC == 3 || s.workerPC == 4) {
			emit("GC:STW2_finishCycle0", func(ns *bgWorkerState) {
				ns.cycleSeq = 1
				ns.gcState = 0
			})
		}
		if s.cycleSeq == 1 && s.gcState == 0 {
			emit("GC:STW1_startCycle1(resetBgWorkers=0)", func(ns *bgWorkerState) {
				ns.bgWorkers = 0
				ns.gcState = 1
			})
		}
		if s.cycleSeq == 1 && s.gcState == 1 && !s.secondStarted && s.bgWorkers < 1 {
			emit("W2:runCycle1DedicatedMark", func(ns *bgWorkerState) {
				ns.secondStarted = true
				ns.secondCompleted = true
			})
		}
		if s.cycleSeq == 1 && s.gcState == 1 && s.secondCompleted {
			emit("GC:STW2_finishCycle1", func(ns *bgWorkerState) {
				ns.cycleSeq = 2
				ns.gcState = 0
			})
		}
		return out
	})
}

func TestFormalGCConcBgWorkersCycleEpoch(t *testing.T) {
	n, viol, dl, tr := runBgWorkerModel(bgWorkerMutantNone)
	if viol != "" || dl {
		t.Fatalf("clean bgWorkers model failed: viol=%q dl=%v trace=%v", viol, dl, tr)
	}
	t.Logf("Model D (GCConcBgWorkersCycleEpoch): %d states, 0 violations, 100%% progress", n)
	t.Run("Mutant_BgWorkersHeldAcrossSTWUncheckedDec", func(t *testing.T) {
		n, viol, dl, tr := runBgWorkerModel(bgWorkerMutantHeldAcrossSTWUncheckedDec)
		assertMutantCaught(t, "Mutant_BgWorkersHeldAcrossSTWUncheckedDec", n, viol, dl, tr, false, "UNDERFLOW")
	})
}
