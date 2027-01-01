package overlay_test

import (
	"fmt"
	"strings"
	"testing"
)

// Exhaustive BFS formal verification of GOMAXPROCS=1 cold-worker finalizer
// drain (gcWaitFinalizersAfterGC), sysmon startup contention, kernel worker
// OS-thread boot (rtSpawningMs), untracked external C/pthread helper threads,
// and bounded STW GC quiescence (preventing regressions like #3675).

type (
	finDrainScen   uint8
	finDrainMutant uint8
)

const (
	finScenFastColdSingleP finDrainScen = iota
	finScenChanBlocked
	finScenCPUBound
	finScenMultiPUpgrade
)

const (
	finMutNone finDrainMutant = iota
	finMut3675StartClockBeforeMultiM
	finMut3675StaleMultiPBeforeMultiM
	finMut3675TightWaitCapDuringWorkerSpawn
	finMut3675NoClockResetAfterSpawnWindow
	finMutMissingSTWCheckInDrainLoop
	finMutWaitForeverOnBlockedFinalizer
	finMutMissingWorkerWakeOnHandoff
)

const (
	fdCallerEnter uint8 = iota
	fdCallerEnableMultiM
	fdCallerLoop
	fdCallerYieldedP
	fdCallerSTWParked
	fdCallerDone
)

const (
	fdWorkerNone uint8 = iota
	fdWorkerSpawning
	fdWorkerBootedIdle
	fdWorkerRunningFin
	fdWorkerPreempted
	fdWorkerSTWParked
	fdWorkerDone
)

const (
	fdFinQueued uint8 = iota
	fdFinRunning
	fdFinParked
	fdFinDone
)

const (
	fdHelperIdle uint8 = iota
	fdHelperReqSTW
	fdHelperInSTW
	fdHelperDone
)

type finDrainState struct {
	scen            finDrainScen
	numProcs        uint8
	multiM          bool
	multiPCached    bool
	sysmonDelayHit  bool
	callerPC        uint8
	callerStarted   bool
	callerSawSpawn  bool
	callerClockOld  bool
	callerSteps     uint8
	workerPC        uint8
	spawningMs      uint8
	activeWorkers   uint8
	finState        uint8
	procAOwner      uint8 // 0=idle, 1=callerM0, 2=workerM1
	procBOwner      uint8 // 0=idle, 2=workerM1 (only when numProcs == 2)
	helperPC        uint8
	stwRequested    bool
	stwQuiesced     bool
	prematureReturn bool
}

func (s finDrainState) checkSafety() string {
	if s.stwQuiesced && (s.callerPC == fdCallerLoop || s.callerPC == fdCallerEnableMultiM || s.workerPC == fdWorkerRunningFin) {
		return "STW Safety Violation: Go thread active while untracked helper confirmed STW quiescence"
	}
	if s.finState == fdFinRunning &&
		s.workerPC != fdWorkerRunningFin && s.workerPC != fdWorkerPreempted && s.workerPC != fdWorkerSTWParked {
		return "Finalizer Execution Safety Violation: finState==running without worker M1"
	}
	if s.numProcs == 1 && s.procBOwner != 0 {
		return "GOMAXPROCS=1 Safety Violation: non-zero procB owner"
	}
	if s.prematureReturn {
		return fmt.Sprintf("Cold-Worker Finalizer Drain Race (#3675): caller returned while finState=%d (workerPC=%d multiM=%v multiPCached=%v)",
			s.finState, s.workerPC, s.multiM, s.multiPCached)
	}
	return ""
}

func (s finDrainState) isTerminal() bool {
	if s.callerPC != fdCallerDone || s.helperPC != fdHelperDone || s.stwRequested {
		return false
	}
	switch s.scen {
	case finScenFastColdSingleP, finScenMultiPUpgrade:
		return s.finState == fdFinDone
	case finScenChanBlocked:
		return s.finState == fdFinParked
	case finScenCPUBound:
		return s.finState == fdFinRunning || s.finState == fdFinDone
	}
	return false
}

func finDrainNext(s finDrainState, mut finDrainMutant) []livenessEdge[finDrainState] {
	var out []livenessEdge[finDrainState]
	emit := func(label string, fn func(*finDrainState)) {
		ns := s
		fn(&ns)
		out = append(out, livenessEdge[finDrainState]{label, ns})
	}

	// --- Caller M0 (gcWaitFinalizersAfterGC) ---
	switch s.callerPC {
	case fdCallerEnter:
		emit("M0:enterWaitFinalizers", func(ns *finDrainState) {
			ns.multiPCached = ns.numProcs > 1 && ns.multiM
			ns.callerPC = fdCallerEnableMultiM
		})

	case fdCallerEnableMultiM:
		emit("M0:rtEnableMultiMForce(sysmonContention)", func(ns *finDrainState) {
			ns.multiM = true
			ns.sysmonDelayHit = true
			if mut != finMut3675StaleMultiPBeforeMultiM {
				ns.multiPCached = ns.numProcs > 1
			}
			ns.callerClockOld = mut == finMut3675StartClockBeforeMultiM
			ns.callerPC = fdCallerLoop
		})

	case fdCallerLoop:
		if s.stwRequested && mut != finMutMissingSTWCheckInDrainLoop {
			emit("M0:gcSTWCheck->parkSTW", func(ns *finDrainState) {
				ns.procAOwner = 0
				ns.callerPC = fdCallerSTWParked
			})
			break
		}
		if s.finState == fdFinDone || (s.finState == fdFinParked && mut != finMutWaitForeverOnBlockedFinalizer) {
			emit("M0:finDoneOrParked->return", func(ns *finDrainState) {
				ns.procAOwner = 0
				ns.callerPC = fdCallerDone
			})
			break
		}
		if !s.callerStarted && s.finState == fdFinRunning {
			emit("M0:observeStarted", func(ns *finDrainState) {
				ns.callerStarted = true
				ns.callerClockOld = false
			})
			break
		}
		if s.callerStarted {
			if s.scen == finScenCPUBound && mut != finMutWaitForeverOnBlockedFinalizer && s.callerSteps >= 1 {
				emit("M0:activeBudgetCap->return", func(ns *finDrainState) {
					ns.procAOwner = 0
					ns.callerPC = fdCallerDone
				})
				break
			}
			if !s.multiPCached || s.numProcs == 1 {
				emit("M0:activeSinglePYield(rtLockedMYield)", func(ns *finDrainState) {
					ns.procAOwner = 0
					ns.callerPC = fdCallerYieldedP
					if ns.callerSteps < 3 {
						ns.callerSteps++
					}
				})
			} else if s.callerSteps < 3 {
				emit("M0:activeMultiPYield", func(ns *finDrainState) {
					ns.callerSteps++
				})
			}
			break
		}
		if s.callerClockOld {
			emit("M0:expiredClockBeforeStart->prematureReturn", func(ns *finDrainState) {
				ns.procAOwner = 0
				ns.callerPC = fdCallerDone
				if ns.finState == fdFinQueued {
					ns.prematureReturn = true
				}
			})
			break
		}
		if s.spawningMs > 0 {
			if mut == finMut3675TightWaitCapDuringWorkerSpawn && s.callerSteps > 0 {
				emit("M0:mutantTightCapDuringSpawn->prematureReturn", func(ns *finDrainState) {
					ns.procAOwner = 0
					ns.callerPC = fdCallerDone
					if ns.finState == fdFinQueued {
						ns.prematureReturn = true
					}
				})
				break
			}
			if !s.callerSawSpawn {
				emit("M0:waitWorkerSpawning", func(ns *finDrainState) {
					ns.callerSawSpawn = true
				})
			}
			break
		}
		if s.callerSawSpawn {
			if mut == finMut3675NoClockResetAfterSpawnWindow {
				emit("M0:mutantNoClockResetAfterSpawn->prematureReturn", func(ns *finDrainState) {
					ns.callerSawSpawn = false
					ns.procAOwner = 0
					ns.callerPC = fdCallerDone
					if ns.finState == fdFinQueued {
						ns.prematureReturn = true
					}
				})
				break
			}
			emit("M0:resetStartClockAfterSpawn", func(ns *finDrainState) {
				ns.callerSawSpawn = false
				ns.callerClockOld = false
			})
			break
		}
		if s.numProcs > 1 && s.multiPCached && s.procBOwner == 0 {
			if s.workerPC == fdWorkerNone {
				emit("M0:rtWakeP(multiP)", func(ns *finDrainState) {
					if mut != finMutMissingWorkerWakeOnHandoff {
						ns.workerPC = fdWorkerSpawning
						ns.spawningMs = 1
					}
					if ns.callerSteps < 3 {
						ns.callerSteps++
					}
				})
			}
		} else {
			if s.numProcs > 1 && !s.multiPCached && mut == finMut3675StaleMultiPBeforeMultiM {
				emit("M0:mutantStaleMultiPSkipsWakeP", func(ns *finDrainState) {
					ns.procAOwner = 0
					ns.callerPC = fdCallerDone
					ns.prematureReturn = true
				})
				break
			}
			emit("M0:rtLockedMYield(handoffP)", func(ns *finDrainState) {
				ns.procAOwner = 0
				ns.callerPC = fdCallerYieldedP
				if ns.callerSteps < 3 {
					ns.callerSteps++
				}
				if mut != finMutMissingWorkerWakeOnHandoff && ns.workerPC == fdWorkerNone {
					ns.workerPC = fdWorkerSpawning
					ns.spawningMs = 1
				}
			})
		}

	case fdCallerYieldedP:
		if s.stwRequested && mut != finMutMissingSTWCheckInDrainLoop {
			emit("M0:yielded->parkSTW", func(ns *finDrainState) {
				ns.callerPC = fdCallerSTWParked
			})
		} else if s.procAOwner == 0 && !s.stwRequested &&
			(s.finState == fdFinDone || s.finState == fdFinParked ||
				(s.finState == fdFinRunning && s.workerPC == fdWorkerPreempted) ||
				s.workerPC == fdWorkerSpawning) {
			emit("M0:reacquirePFromYield", func(ns *finDrainState) {
				ns.procAOwner = 1
				ns.callerPC = fdCallerLoop
			})
		}

	case fdCallerSTWParked:
		if !s.stwRequested && s.procAOwner == 0 {
			emit("M0:resumeFromSTW", func(ns *finDrainState) {
				ns.procAOwner = 1
				ns.callerPC = fdCallerLoop
			})
		}
	}

	// --- Cold Worker M1 ---
	switch s.workerPC {
	case fdWorkerSpawning:
		emit("M1:kernelThreadBooted(rtSpawningMs->0)", func(ns *finDrainState) {
			ns.spawningMs = 0
			ns.activeWorkers = 1
			ns.workerPC = fdWorkerBootedIdle
		})

	case fdWorkerBootedIdle:
		if s.stwRequested {
			emit("M1:booted->parkSTW", func(ns *finDrainState) {
				ns.workerPC = fdWorkerSTWParked
			})
		} else if s.finState == fdFinQueued {
			if s.procAOwner == 0 {
				emit("M1:acquireProcA+startFinG", func(ns *finDrainState) {
					ns.procAOwner = 2
					ns.workerPC = fdWorkerRunningFin
					ns.finState = fdFinRunning
				})
			} else if s.numProcs > 1 && s.procBOwner == 0 {
				emit("M1:acquireProcB+startFinG", func(ns *finDrainState) {
					ns.procBOwner = 2
					ns.workerPC = fdWorkerRunningFin
					ns.finState = fdFinRunning
				})
			}
		}

	case fdWorkerRunningFin:
		if s.stwRequested {
			emit("M1:preemptForSTW", func(ns *finDrainState) {
				if ns.procAOwner == 2 {
					ns.procAOwner = 0
				}
				if ns.procBOwner == 2 {
					ns.procBOwner = 0
				}
				ns.workerPC = fdWorkerSTWParked
			})
			break
		}
		switch s.scen {
		case finScenFastColdSingleP, finScenMultiPUpgrade:
			emit("M1:finishFastFinalizer", func(ns *finDrainState) {
				ns.finState = fdFinDone
				if ns.procAOwner == 2 {
					ns.procAOwner = 0
				}
				if ns.procBOwner == 2 {
					ns.procBOwner = 0
				}
				ns.workerPC = fdWorkerDone
			})
		case finScenChanBlocked:
			emit("M1:finalizerParksOnChan", func(ns *finDrainState) {
				ns.finState = fdFinParked
				if ns.procAOwner == 2 {
					ns.procAOwner = 0
				}
				if ns.procBOwner == 2 {
					ns.procBOwner = 0
				}
				ns.workerPC = fdWorkerDone
			})
		case finScenCPUBound:
			if s.callerPC == fdCallerDone {
				emit("M1:cpuBoundFinCompletesAfterGC", func(ns *finDrainState) {
					ns.finState = fdFinDone
					if ns.procAOwner == 2 {
						ns.procAOwner = 0
					}
					if ns.procBOwner == 2 {
						ns.procBOwner = 0
					}
					ns.workerPC = fdWorkerDone
				})
			} else if s.procAOwner == 2 {
				emit("M1:cpuBoundYieldsPBackToM0", func(ns *finDrainState) {
					ns.procAOwner = 0
					ns.workerPC = fdWorkerPreempted
				})
			}
		}

	case fdWorkerPreempted:
		if s.stwRequested {
			emit("M1:preempted->parkSTW", func(ns *finDrainState) {
				ns.workerPC = fdWorkerSTWParked
			})
		} else if s.callerPC == fdCallerDone && s.procAOwner == 0 {
			emit("M1:resumeCPUBoundAfterGC", func(ns *finDrainState) {
				ns.procAOwner = 2
				ns.workerPC = fdWorkerRunningFin
			})
		}

	case fdWorkerSTWParked:
		if !s.stwRequested {
			if s.finState == fdFinRunning {
				if s.procAOwner == 0 {
					emit("M1:resumeAfterSTW(procA)", func(ns *finDrainState) {
						ns.procAOwner = 2
						ns.workerPC = fdWorkerRunningFin
					})
				} else if s.numProcs > 1 && s.procBOwner == 0 {
					emit("M1:resumeAfterSTW(procB)", func(ns *finDrainState) {
						ns.procBOwner = 2
						ns.workerPC = fdWorkerRunningFin
					})
				}
			} else {
				emit("M1:resumeAfterSTW(idle)", func(ns *finDrainState) {
					ns.workerPC = fdWorkerBootedIdle
				})
			}
		}
	}

	// --- Untracked External C/pthread Helper Thread triggering STW ---
	switch s.helperPC {
	case fdHelperIdle:
		if s.multiM && s.callerPC != fdCallerDone {
			emit("ExtHelper:requestSTW", func(ns *finDrainState) {
				ns.stwRequested = true
				ns.helperPC = fdHelperReqSTW
			})
		} else if s.callerPC == fdCallerDone {
			emit("ExtHelper:skipSTWAfterDrain", func(ns *finDrainState) {
				ns.helperPC = fdHelperDone
			})
		}
	case fdHelperReqSTW:
		callerStopped := s.callerPC == fdCallerSTWParked || s.callerPC == fdCallerDone
		workerStopped := s.workerPC == fdWorkerNone || s.workerPC == fdWorkerSpawning ||
			s.workerPC == fdWorkerSTWParked || s.workerPC == fdWorkerDone
		if callerStopped && workerStopped {
			emit("ExtHelper:stwQuiescent", func(ns *finDrainState) {
				ns.stwQuiesced = true
				ns.helperPC = fdHelperInSTW
			})
		}
	case fdHelperInSTW:
		emit("ExtHelper:releaseSTW", func(ns *finDrainState) {
			ns.stwRequested = false
			ns.stwQuiesced = false
			ns.helperPC = fdHelperDone
		})
	}

	return out
}

func runFinDrainModel(scen finDrainScen, mut finDrainMutant) livenessResult {
	procs := uint8(1)
	if scen == finScenMultiPUpgrade {
		procs = 2
	}
	init := finDrainState{
		scen:       scen,
		numProcs:   procs,
		callerPC:   fdCallerEnter,
		workerPC:   fdWorkerNone,
		finState:   fdFinQueued,
		procAOwner: 1,
		helperPC:   fdHelperIdle,
	}
	return exploreWithLiveness(
		init,
		finDrainState.checkSafety,
		finDrainState.isTerminal,
		func(s finDrainState) bool { return s.stwRequested && !s.stwQuiesced },
		func(s finDrainState) bool { return s.stwQuiesced },
		8,
		func(s finDrainState) []livenessEdge[finDrainState] { return finDrainNext(s, mut) },
	)
}

func TestFormalFinalizerColdWorkerAndHelperSTWModel(t *testing.T) {
	t.Parallel()

	scens := []struct {
		name string
		scen finDrainScen
	}{
		{"FastColdSingleP", finScenFastColdSingleP},
		{"ChanBlocked", finScenChanBlocked},
		{"CPUBound", finScenCPUBound},
		{"MultiPUpgrade", finScenMultiPUpgrade},
	}
	totalStates := 0
	for _, sc := range scens {
		res := runFinDrainModel(sc.scen, finMutNone)
		if res.safetyViol != "" || res.deadlock || res.livelock {
			t.Fatalf("clean model %s failed: safety=%q dl=%v ll=%v trace=%s",
				sc.name, res.safetyViol, res.deadlock, res.livelock, strings.Join(res.counterexample, " -> "))
		}
		totalStates += res.states
		t.Logf("Model 1 [%s]: %d states, 0 violations, 0 deadlocks, 0 livelocks, maxSTWQuiesceDist=%d",
			sc.name, res.states, res.maxSTWSteps)
	}
	if totalStates == 0 {
		t.Fatal("Model 1 explored 0 states")
	}

	mutants := []struct {
		name    string
		scen    finDrainScen
		mut     finDrainMutant
		wantAny string
	}{
		{"Mutant_3675_StartClockBeforeMultiM", finScenFastColdSingleP, finMut3675StartClockBeforeMultiM, "safety"},
		{"Mutant_3675_StaleMultiPBeforeMultiM", finScenMultiPUpgrade, finMut3675StaleMultiPBeforeMultiM, "safety"},
		{"Mutant_3675_TightWaitCapDuringWorkerSpawn", finScenFastColdSingleP, finMut3675TightWaitCapDuringWorkerSpawn, "safety"},
		{"Mutant_3675_NoClockResetAfterSpawnWindow", finScenFastColdSingleP, finMut3675NoClockResetAfterSpawnWindow, "safety"},
		{"Mutant_MissingSTWCheckInDrainLoop", finScenFastColdSingleP, finMutMissingSTWCheckInDrainLoop, "deadlock"},
		{"Mutant_WaitForeverOnBlockedFinalizer", finScenChanBlocked, finMutWaitForeverOnBlockedFinalizer, "livelock"},
		{"Mutant_WaitForeverOnCPUBoundFinalizer", finScenCPUBound, finMutWaitForeverOnBlockedFinalizer, "livelock"},
		{"Mutant_MissingWorkerWakeOnHandoff", finScenFastColdSingleP, finMutMissingWorkerWakeOnHandoff, "deadlock"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := runFinDrainModel(tc.scen, tc.mut)
			caught := res.safetyViol != "" || res.deadlock || res.livelock
			if !caught {
				t.Fatalf("mutant %s escaped detection (%d states)", tc.name, res.states)
			}
			switch tc.wantAny {
			case "safety":
				if res.safetyViol == "" {
					t.Fatalf("mutant %s expected safety violation, got dl=%v ll=%v", tc.name, res.deadlock, res.livelock)
				}
			case "deadlock":
				if !res.deadlock && res.safetyViol == "" {
					t.Fatalf("mutant %s expected deadlock/STW-liveness failure, got ll=%v", tc.name, res.livelock)
				}
			case "livelock":
				if !res.livelock && !res.deadlock {
					t.Fatalf("mutant %s expected livelock/deadlock, got safety=%q", tc.name, res.safetyViol)
				}
			}
			t.Logf("mutant %s caught (%d states): safety=%q dl=%v ll=%v trace=%s",
				tc.name, res.states, res.safetyViol, res.deadlock, res.livelock, strings.Join(res.counterexample, " -> "))
		})
	}
}
