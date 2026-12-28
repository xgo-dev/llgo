package gc_test

import (
	"fmt"
	"testing"
)

// Model E: Exhaustive BFS verification of iter.Pull (coroswitch) producer
// blocking on scheduler operations (<-ch, time.Sleep, Gosched) with concurrent
// goreadyMode/goreadyNoWake wakeups (Submodel E1) and single-P (rtMultiM==0)
// cooperative preemption of spinning iter.Pull producers (Submodel E2).

type coroSwitchMutant uint8

const (
	coroMutantNone coroSwitchMutant = iota
	coroMutantIgnoreSwitchedFlag
	coroMutantGoreadyEnqueuesCoroG
	coroMutantCommitGPBeforePrepareCaller
	coroMutantIgnoreEarlyWokenCASFail
	coroMutantPreemptPollSkipsSingleMCoro
)

const (
	csCallerInit       uint8 = 0 // Calling coroswitch(c)
	csCallerPrepCaller uint8 = 1 // Preparing caller parkState / waitDone before committing c.gp
	csCallerCommitGP   uint8 = 2 // CAS c.gp.parkState gParkParking -> gParkWaiting
	csCallerUnwindPark uint8 = 3 // Caller unwinding to rtCommitParkedG / rtLockedMParkWaitFlag
	csCallerParked     uint8 = 4 // Caller parked (waiting on coroSwitchWaitFrame or mParkFutex)
	csCallerRunnable   uint8 = 5 // Caller runnable on runq (ready to resume coroSwitchWaitResume)
	csCallerDone       uint8 = 6 // Caller received yielded value from coroswitch(c)
	csCallerBadReturn  uint8 = 7 // Premature return without producer explicit yield
)

const (
	csProdRunningPreBlock uint8 = 0 // Running producer before blocking op
	csProdBlocked         uint8 = 1 // Suspended inside <-ch / time.Sleep (parked) or Gosched (yield)
	csProdRunningToYield  uint8 = 2 // Resumed after blocking op, about to execute yield(7)
	csProdYielded         uint8 = 3 // Producer explicitly called coroswitch(c) with switched=true
)

const (
	csWakerIdle     uint8 = 0 // Blocking op not published yet
	csWakerReady    uint8 = 1 // Channel send / timer fire ready to call goreadyMode(c.gp)
	csWakerFinished uint8 = 2 // goreadyMode(c.gp) completed
)

type coroSwitchState struct {
	callerDirect  bool // true: LockOSThread / foreign M / direct mainG; false: stackless
	blockIsYield  bool // true: Gosched (non-parked); false: <-ch / time.Sleep (parked)
	callerPC      uint8
	prodPC        uint8
	wakerPC       uint8
	gpParkState   uint8 // modelGParkNone..modelGParkWoken
	callParkState uint8 // modelGParkNone..modelGParkWoken
	gpParked      bool
	gpOnRunq      bool
	switched      bool
	waitDone      bool
	futexSeq      uint8
	seenFutexSeq  uint8
	yieldedVal    uint8
}

func (s coroSwitchState) checkSafety() string {
	if s.gpOnRunq {
		return "CoroEnqueuedOnRunq Violation: coro producer G was enqueued onto a P runqueue"
	}
	if s.callerPC == csCallerBadReturn {
		return "PrematureZeroFalseReturn Violation: coroswitch returned before explicit producer yield"
	}
	if s.callerPC == csCallerDone && (!s.switched || s.yieldedVal != 7) {
		return fmt.Sprintf("WrongYieldValue Violation: switched=%v val=%d", s.switched, s.yieldedVal)
	}
	return ""
}

func (s coroSwitchState) isTerminal() bool {
	if s.blockIsYield {
		return s.callerPC == csCallerDone && s.prodPC == csProdYielded && s.switched && s.yieldedVal == 7
	}
	return s.callerPC == csCallerDone && s.prodPC == csProdYielded && s.wakerPC == csWakerFinished &&
		s.switched && s.yieldedVal == 7
}

func wakeCallerFromCoro(ns *coroSwitchState) {
	ns.waitDone = true
	if ns.callerDirect {
		ns.futexSeq++
		if ns.callerPC == csCallerParked {
			ns.callerPC = csCallerRunnable
		}
		return
	}
	switch ns.callParkState {
	case uint8(modelGParkParking):
		ns.callParkState = uint8(modelGParkWoken)
	case uint8(modelGParkWaiting):
		ns.callParkState = uint8(modelGParkNone)
		if ns.callerPC == csCallerParked {
			ns.callerPC = csCallerRunnable
		}
	}
}

func coroSwitchNextStates(s coroSwitchState, mut coroSwitchMutant) []bfsEdge[coroSwitchState] {
	var out []bfsEdge[coroSwitchState]
	emit := func(l string, f func(*coroSwitchState)) {
		ns := s
		f(&ns)
		out = append(out, bfsEdge[coroSwitchState]{l, ns})
	}

	switch s.callerPC {
	case csCallerInit:
		if s.prodPC == csProdRunningPreBlock {
			if s.blockIsYield {
				emit("Prod:Gosched(nonParked)->suspendToCoroswitch", func(ns *coroSwitchState) {
					ns.switched = false
					ns.gpParked = false
					ns.gpParkState = uint8(modelGParkNone)
					ns.prodPC = csProdBlocked
					if mut == coroMutantIgnoreSwitchedFlag {
						ns.callerPC = csCallerBadReturn
					} else if ns.callerDirect {
						ns.callerPC = csCallerRunnable
					} else {
						ns.callerPC = csCallerUnwindPark
					}
				})
			} else {
				emit("Prod:gopark(<-ch/Sleep)+publish->suspendToCoroswitch", func(ns *coroSwitchState) {
					ns.switched = false
					ns.gpParked = true
					ns.gpParkState = uint8(modelGParkParking)
					ns.prodPC = csProdBlocked
					ns.wakerPC = csWakerReady
					if mut == coroMutantIgnoreSwitchedFlag {
						ns.callerPC = csCallerBadReturn
					} else if mut == coroMutantCommitGPBeforePrepareCaller {
						ns.callerPC = csCallerCommitGP
					} else {
						ns.callerPC = csCallerPrepCaller
					}
				})
			}
		} else if s.prodPC == csProdRunningToYield {
			emit("Prod:explicitCoroswitch(yield=7)->returnCaller", func(ns *coroSwitchState) {
				ns.switched = true
				ns.yieldedVal = 7
				ns.gpParked = true
				ns.gpParkState = uint8(modelGParkNone)
				ns.prodPC = csProdYielded
				ns.callerPC = csCallerDone
			})
		}

	case csCallerPrepCaller:
		emit("CoroDrive:prepareCallerBeforeGPCommit", func(ns *coroSwitchState) {
			ns.waitDone = false
			if ns.callerDirect {
				ns.seenFutexSeq = ns.futexSeq
			} else {
				ns.callParkState = uint8(modelGParkParking)
			}
			if mut == coroMutantCommitGPBeforePrepareCaller {
				ns.callerPC = csCallerUnwindPark
			} else {
				ns.callerPC = csCallerCommitGP
			}
		})

	case csCallerCommitGP:
		if s.gpParkState == uint8(modelGParkParking) {
			emit("CoroDrive:CAS(gp.parkState,Parking->Waiting)", func(ns *coroSwitchState) {
				ns.gpParkState = uint8(modelGParkWaiting)
				if mut == coroMutantCommitGPBeforePrepareCaller {
					ns.callerPC = csCallerPrepCaller
				} else {
					ns.callerPC = csCallerUnwindPark
				}
			})
		} else if s.gpParkState == uint8(modelGParkWoken) {
			if mut == coroMutantIgnoreEarlyWokenCASFail {
				emit("CoroDrive:mutantIgnoreEarlyWoken->parkCaller", func(ns *coroSwitchState) {
					ns.callerPC = csCallerUnwindPark
				})
			} else {
				emit("CoroDrive:earlyWokenCASFail->undoCaller+resumeProd", func(ns *coroSwitchState) {
					ns.gpParkState = uint8(modelGParkNone)
					ns.gpParked = false
					ns.callParkState = uint8(modelGParkNone)
					ns.prodPC = csProdRunningToYield
					ns.callerPC = csCallerInit
				})
			}
		}

	case csCallerUnwindPark:
		if s.blockIsYield {
			emit("Caller:rtCommitParkedG(yield)->runnable", func(ns *coroSwitchState) {
				ns.callerPC = csCallerRunnable
			})
		} else if s.callerDirect {
			if s.waitDone || s.futexSeq != s.seenFutexSeq {
				emit("Caller(direct):rtLockedMParkWaitFlag(waitDone)->resume", func(ns *coroSwitchState) {
					ns.callerPC = csCallerRunnable
				})
			} else {
				emit("Caller(direct):rtLockedMParkWaitFlag->sleep", func(ns *coroSwitchState) {
					ns.callerPC = csCallerParked
				})
			}
		} else {
			if s.callParkState == uint8(modelGParkParking) {
				emit("Caller:rtCommitParkedG(Parking->Waiting)", func(ns *coroSwitchState) {
					ns.callParkState = uint8(modelGParkWaiting)
					ns.callerPC = csCallerParked
				})
			} else if s.callParkState == uint8(modelGParkWoken) {
				emit("Caller:rtCommitParkedG(alreadyWoken)->runnable", func(ns *coroSwitchState) {
					ns.callParkState = uint8(modelGParkNone)
					ns.callerPC = csCallerRunnable
				})
			}
		}

	case csCallerRunnable:
		emit("Caller:coroSwitchWaitResume->resumeProd", func(ns *coroSwitchState) {
			ns.prodPC = csProdRunningToYield
			ns.callerPC = csCallerInit
		})
	}

	if s.wakerPC == csWakerReady {
		switch s.gpParkState {
		case uint8(modelGParkParking):
			emit("Waker:goreadyMode(gp,Parking->Woken)", func(ns *coroSwitchState) {
				ns.gpParkState = uint8(modelGParkWoken)
				ns.wakerPC = csWakerFinished
			})
		case uint8(modelGParkWaiting):
			if mut == coroMutantGoreadyEnqueuesCoroG {
				emit("Waker:mutantGoreadyEnqueuesCoroG", func(ns *coroSwitchState) {
					ns.gpParkState = uint8(modelGParkNone)
					ns.gpParked = false
					ns.gpOnRunq = true
					ns.wakerPC = csWakerFinished
				})
			} else {
				emit("Waker:goreadyMode(gp,Waiting->None)->rtGoreadyCoro(caller)", func(ns *coroSwitchState) {
					ns.gpParkState = uint8(modelGParkNone)
					ns.gpParked = false
					ns.wakerPC = csWakerFinished
					wakeCallerFromCoro(ns)
				})
			}
		}
	}

	return out
}

func TestFormalCoroSwitchBlockingProtocol(t *testing.T) {
	configs := []struct {
		name string
		init coroSwitchState
	}{
		{"StacklessCaller_BlockedOnChanOrSleep", coroSwitchState{callerDirect: false, blockIsYield: false}},
		{"DirectCaller_BlockedOnChanOrSleep", coroSwitchState{callerDirect: true, blockIsYield: false}},
		{"StacklessCaller_GoschedYield", coroSwitchState{callerDirect: false, blockIsYield: true}},
		{"DirectCaller_GoschedYield", coroSwitchState{callerDirect: true, blockIsYield: true}},
	}
	total := 0
	for _, cfg := range configs {
		n, viol, dl, tr := exploreBFS(cfg.init, coroSwitchState.checkSafety, coroSwitchState.isTerminal,
			func(s coroSwitchState) []bfsEdge[coroSwitchState] { return coroSwitchNextStates(s, coroMutantNone) })
		if viol != "" || dl {
			t.Fatalf("%s failed: viol=%q dl=%v trace=%v", cfg.name, viol, dl, tr)
		}
		total += n
	}
	t.Logf("Model E1 (CoroSwitchBlockingProtocol): %d states across %d configs, 0 violations, 100%% progress", total, len(configs))

	for _, tc := range []struct {
		name      string
		init      coroSwitchState
		mut       coroSwitchMutant
		wantDL    bool
		wantMatch string
	}{
		{"Mutant_CoroswitchIgnoresSwitchedFlag", coroSwitchState{}, coroMutantIgnoreSwitchedFlag, false, "PrematureZeroFalseReturn"},
		{"Mutant_GoreadyEnqueuesCoroGDirectly", coroSwitchState{}, coroMutantGoreadyEnqueuesCoroG, false, "CoroEnqueuedOnRunq"},
		{"Mutant_CoroDriveCommitsGPBeforePreparingCaller", coroSwitchState{}, coroMutantCommitGPBeforePrepareCaller, true, ""},
		{"Mutant_CoroDriveIgnoresEarlyWokenCASFail", coroSwitchState{}, coroMutantIgnoreEarlyWokenCASFail, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, dl, tr := exploreBFS(tc.init, coroSwitchState.checkSafety, coroSwitchState.isTerminal,
				func(s coroSwitchState) []bfsEdge[coroSwitchState] { return coroSwitchNextStates(s, tc.mut) })
			assertMutantCaught(t, tc.name, n, viol, dl, tr, tc.wantDL, tc.wantMatch)
		})
	}
}

// Model E2: Single-P (rtMultiM == 0) spinning iter.Pull producer preemptPoll
// liveness while G2 waits on a timer to set the exit flag.
type singlePCoroPreemptState struct {
	timerDue       bool
	timerFired     bool
	g2FlagSet      bool
	preemptArmed   bool
	prodExitedLoop bool
}

func (s singlePCoroPreemptState) checkSafety() string { return "" }
func (s singlePCoroPreemptState) isTerminal() bool    { return s.prodExitedLoop && s.g2FlagSet }

func singlePCoroPreemptNext(s singlePCoroPreemptState, mut coroSwitchMutant) []bfsEdge[singlePCoroPreemptState] {
	var out []bfsEdge[singlePCoroPreemptState]
	emit := func(l string, f func(*singlePCoroPreemptState)) {
		ns := s
		f(&ns)
		out = append(out, bfsEdge[singlePCoroPreemptState]{l, ns})
	}
	if !s.timerDue {
		emit("Clock:g2TimerDue", func(ns *singlePCoroPreemptState) { ns.timerDue = true })
	}
	if s.timerDue && !s.timerFired && !s.preemptArmed && !s.prodExitedLoop {
		emit("Sysmon:rtPreemptArmM(gMainM)", func(ns *singlePCoroPreemptState) { ns.preemptArmed = true })
	}
	if s.preemptArmed && !s.prodExitedLoop {
		if mut == coroMutantPreemptPollSkipsSingleMCoro {
			emit("Prod:mutantPreemptPollSkipsSingleMCoro", func(ns *singlePCoroPreemptState) {
				ns.preemptArmed = false
			})
		} else {
			emit("Prod:preemptPoll->rtScheduleStep(false)+rtTimersPoll", func(ns *singlePCoroPreemptState) {
				ns.preemptArmed = false
				if ns.timerDue && !ns.timerFired {
					ns.timerFired = true
					ns.g2FlagSet = true
				}
			})
		}
	}
	if s.g2FlagSet && !s.prodExitedLoop {
		emit("Prod:sawFlag->yield(1)", func(ns *singlePCoroPreemptState) { ns.prodExitedLoop = true })
	}
	return out
}

func TestFormalSinglePCoroPreemptProtocol(t *testing.T) {
	n, viol, dl, tr := exploreBFS(singlePCoroPreemptState{}, singlePCoroPreemptState.checkSafety,
		singlePCoroPreemptState.isTerminal,
		func(s singlePCoroPreemptState) []bfsEdge[singlePCoroPreemptState] {
			return singlePCoroPreemptNext(s, coroMutantNone)
		})
	if viol != "" || dl {
		t.Fatalf("SinglePCoroPreempt failed: viol=%q dl=%v trace=%v", viol, dl, tr)
	}
	t.Logf("Model E2 (SinglePCoroPreempt): %d states, 0 violations, 100%% progress", n)

	t.Run("Mutant_PreemptPollSkipsSingleMCoro", func(t *testing.T) {
		mn, mviol, mdl, mtr := exploreBFS(singlePCoroPreemptState{}, singlePCoroPreemptState.checkSafety,
			singlePCoroPreemptState.isTerminal,
			func(s singlePCoroPreemptState) []bfsEdge[singlePCoroPreemptState] {
				return singlePCoroPreemptNext(s, coroMutantPreemptPollSkipsSingleMCoro)
			})
		assertMutantCaught(t, "Mutant_PreemptPollSkipsSingleMCoro", mn, mviol, mdl, mtr, true, "")
	})
}
