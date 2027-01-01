package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

// TestFormalSysmonSpawnHandoffLiveness exhaustively verifies the 3-state
// rtSysmonStarted (0=not started, 1=starting/disabled, 2=running) protocol,
// rtSpawnHandoffPush / rtDrainSpawnHandoffs clean worker handoff, and
// rtWakeExtPoller helper-spawn progress across runtime/sched_sysmon.go,
// runtime/sched_mexit.go, and runtime/sched_main.go.
//
// Properties proved over all reachable interleavings:
//  1. Zero stranded handoffs: no terminal/quiescent state ever leaves an
//     unstarted worker mState in rtSpawnHandoffHead (handoffCount == 0).
//  2. Zero leaked rtSpawningMs: whenever rtSpawnHandoffPush rejects a handoff
//     (e.g., sysmon starting, failed osThreadStart, or disabled at state 1) or
//     sysmon's worker osThreadStart fails, rtSpawningMs and rtActiveWorkers
//     roll back cleanly so subsequent rtWakeExtPoller calls are never blocked.
//  3. Zero lost wakeups between rtSpawnHandoffPush (rtSysmonWakeSpawn) and
//     rtSysmonLoop's 0 Hz park Dekker handshake (rtSysmonCanParkIdle).
//  4. Progress / liveness: every reachable state can reach a clean terminal
//     state where the helper worker started, decremented rtSpawningMs to 0,
//     and served the pending external waiter.
//
// Negative mutants inject the pre-fix rtSysmonStarted != 0 check (both under
// concurrent osThreadStart failure and test-suppressed state 1), missing
// rtSysmonWakeSpawn, conditional wake without canPark handoff recheck, and
// missing drain-failure rollback, proving each fails deterministically with a
// concrete counterexample trace.
func TestFormalSysmonSpawnHandoffLiveness(t *testing.T) {
	t.Parallel()

	type starterPC uint8
	const (
		stIdle          starterPC = iota // rtSysmonEnsureStarted before CAS(0->1)
		stCASed                          // CAS(0->1) won; calling osThreadStart(sysmon)
		stThreadSpawned                  // osThreadStart(sysmon) succeeded; storing state 2
		stDone                           // finished (state 2, failed->0, or disabled=1)
	)
	type sysmonPC uint8
	const (
		smNotStarted sysmonPC = iota // no sysmon OS thread exists
		smLoop                       // top of rtSysmonLoop
		smDraining                   // popped mp in rtDrainSpawnHandoffs; calling osThreadStart(worker)
		smReadSeq                    // read savedSeq = rtSysmonFutex before 0 Hz park
		smParkedSet                  // stored rtSysmonParked=1 + fence; rechecking canPark && futex
		smSleeping                   // parked in osFutexWait(&rtSysmonFutex, savedSeq, -1)
	)
	type foreignPC uint8
	const (
		fgIdle          foreignPC = iota // entering rtWakeExtPoller with extWaiters > 0
		fgCheckSpawning                  // CAS(&rtSpawningMs, 0, 1) + rtActiveWorkers++
		fgCheckSysmon                    // inside rtSpawnHandoffPush checking rtSysmonStarted
		fgPushing                        // pushing mp onto rtSpawnHandoffHead & handoffCount++
		fgWakingSysmon                   // calling rtSysmonWakeSpawn()
		fgRollback                       // rtSpawnHandoffPush returned false; rolling back counters
		fgDone                           // rtWakeExtPoller returned
	)
	type retryPC uint8
	const (
		rtPending retryPC = iota // follow-up rtWakeExtPoller call awaiting retry window
		rtDone                   // follow-up rtWakeExtPoller completed
	)
	type workerPC uint8
	const (
		wkNone     workerPC = iota // helper worker OS thread not started
		wkStarting                 // OS thread running toward rtWorkerLoop (rtSpawningMs--)
		wkServed                   // decremented rtSpawningMs and served external waiter
	)

	type state struct {
		starter        starterPC
		sysmon         sysmonPC
		foreign        foreignPC
		retry          retryPC
		worker         workerPC
		sysmonStarted  uint8 // 0=not started, 1=starting/disabled, 2=running
		sysmonParked   bool
		futexSeq       uint8 // mod 4
		sysmonSavedSeq uint8
		sysmonWoken    bool
		handoffCount   uint8
		spawningMs     uint8
		activeWorkers  uint8
		workerFailUsed bool
	}

	type config struct {
		initSysmonStarted     uint8
		initStarter           starterPC
		initSysmon            sysmonPC
		allowSysmonStartFail  bool
		allowWorkerStartFail  bool
		retryIsClean          bool
		oldNonZeroSysmonCheck bool // mutant: rtSysmonStarted != 0 instead of == 2
		omitWakeSpawn         bool // mutant: rtSpawnHandoffPush skips rtSysmonWakeSpawn
		weakWakeSkipParkCheck bool // mutant: rtSysmonWake (only if parked) + omit handoffCount in canPark
		omitDrainFailRollback bool // mutant: rtDrainSpawnHandoffs forgets rtSpawningMs-- on fail
	}

	type edge struct {
		from   state
		action string
	}

	formatTrace := func(parent map[state]edge, end state) string {
		var steps []string
		cur := end
		for {
			e, ok := parent[cur]
			if !ok {
				break
			}
			steps = append(steps, e.action)
			cur = e.from
		}
		for i, j := 0, len(steps)-1; i < j; i, j = i+1, j-1 {
			steps[i], steps[j] = steps[j], steps[i]
		}
		return strings.Join(steps, " -> ")
	}

	explore := func(cfg config) (states int, violation string) {
		init := state{
			starter:       cfg.initStarter,
			sysmon:        cfg.initSysmon,
			foreign:       fgIdle,
			retry:         rtPending,
			worker:        wkNone,
			sysmonStarted: cfg.initSysmonStarted,
		}
		visited := map[state]bool{init: true}
		parent := make(map[state]edge)
		rev := make(map[state][]state)
		queue := []state{init}

		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			states++

			var nexts []struct {
				st     state
				action string
			}
			add := func(ns state, act string) {
				nexts = append(nexts, struct {
					st     state
					action string
				}{ns, act})
			}

			// 1. Starter thread running rtSysmonEnsureStarted.
			switch cur.starter {
			case stIdle:
				if cur.sysmonStarted == 0 {
					ns := cur
					ns.sysmonStarted = 1
					ns.starter = stCASed
					add(ns, "starter:CAS(sysmonStarted:0->1)")
				} else {
					ns := cur
					ns.starter = stDone
					add(ns, "starter:alreadyStarted")
				}
			case stCASed:
				// osThreadStart(sysmon) succeeds.
				nsOK := cur
				nsOK.sysmon = smLoop
				nsOK.starter = stThreadSpawned
				add(nsOK, "starter:osThreadStart(sysmon)=ok")
				// osThreadStart(sysmon) fails -> reset rtSysmonStarted=0.
				if cfg.allowSysmonStartFail {
					nsFail := cur
					nsFail.sysmonStarted = 0
					nsFail.starter = stDone
					add(nsFail, "starter:osThreadStart(sysmon)=fail->store(0)")
				}
			case stThreadSpawned:
				ns := cur
				ns.sysmonStarted = 2
				ns.starter = stDone
				add(ns, "starter:store(sysmonStarted=2)")
			}

			// 2. Sysmon OS thread running rtSysmonLoop + rtDrainSpawnHandoffs.
			switch cur.sysmon {
			case smLoop:
				if cur.handoffCount > 0 {
					ns := cur
					ns.handoffCount--
					ns.sysmon = smDraining
					add(ns, "sysmon:popHandoff")
				} else if cur.worker == wkNone || cur.worker == wkServed {
					// Sysmon enters 0 Hz park sequence when no handoff is queued.
					ns := cur
					ns.sysmonSavedSeq = cur.futexSeq
					ns.sysmon = smReadSeq
					add(ns, "sysmon:readFutexSeq")
				}
			case smDraining:
				// osThreadStart(worker) succeeds.
				nsOK := cur
				nsOK.worker = wkStarting
				nsOK.sysmon = smLoop
				add(nsOK, "sysmon:osThreadStart(worker)=ok")
				// osThreadStart(worker) fails (bounded once).
				if cfg.allowWorkerStartFail && !cur.workerFailUsed {
					nsFail := cur
					nsFail.workerFailUsed = true
					nsFail.sysmon = smLoop
					if nsFail.activeWorkers > 0 {
						nsFail.activeWorkers--
					}
					if !cfg.omitDrainFailRollback && nsFail.spawningMs > 0 {
						nsFail.spawningMs--
					}
					add(nsFail, "sysmon:osThreadStart(worker)=fail")
				}
			case smReadSeq:
				ns := cur
				ns.sysmonParked = true
				ns.sysmon = smParkedSet
				add(ns, "sysmon:setParked=1+fence")
			case smParkedSet:
				canPark := cur.futexSeq == cur.sysmonSavedSeq
				if !cfg.weakWakeSkipParkCheck {
					canPark = canPark && cur.handoffCount == 0
				}
				ns := cur
				if canPark {
					ns.sysmon = smSleeping
					add(ns, "sysmon:futexWait(parked)")
				} else {
					ns.sysmonParked = false
					ns.sysmon = smLoop
					add(ns, "sysmon:abortPark")
				}
			case smSleeping:
				if cur.sysmonWoken {
					ns := cur
					ns.sysmonWoken = false
					ns.sysmonParked = false
					ns.sysmon = smLoop
					add(ns, "sysmon:wakeFromFutex")
				}
			}

			// 3. Foreign C thread calling rtWakeExtPoller -> rtStartWorkerMThread -> rtSpawnHandoffPush.
			switch cur.foreign {
			case fgIdle:
				ns := cur
				ns.foreign = fgCheckSpawning
				add(ns, "foreign:enterWakeExtPoller")
			case fgCheckSpawning:
				if cur.spawningMs > 0 || cur.worker != wkNone {
					ns := cur
					ns.foreign = fgDone
					add(ns, "foreign:skipAlreadySpawning")
				} else {
					ns := cur
					ns.spawningMs = 1
					ns.activeWorkers++
					ns.foreign = fgCheckSysmon
					add(ns, "foreign:CAS(spawningMs:0->1)")
				}
			case fgCheckSysmon:
				allowPush := cur.sysmonStarted == 2
				if cfg.oldNonZeroSysmonCheck {
					allowPush = cur.sysmonStarted != 0
				}
				ns := cur
				if allowPush {
					ns.foreign = fgPushing
					add(ns, fmt.Sprintf("foreign:checkSysmonStarted(%d)=ok", cur.sysmonStarted))
				} else {
					ns.foreign = fgRollback
					add(ns, fmt.Sprintf("foreign:checkSysmonStarted(%d)=reject", cur.sysmonStarted))
				}
			case fgPushing:
				ns := cur
				ns.handoffCount++
				ns.foreign = fgWakingSysmon
				add(ns, "foreign:handoffPush(count++)")
			case fgWakingSysmon:
				ns := cur
				ns.foreign = fgDone
				if !cfg.omitWakeSpawn {
					if cfg.weakWakeSkipParkCheck {
						// Buggy rtSysmonWake only bumps futex when sysmonParked == true.
						if ns.sysmonParked {
							ns.sysmonParked = false
							ns.futexSeq = (ns.futexSeq + 1) & 3
							if ns.sysmon == smSleeping {
								ns.sysmonWoken = true
							}
						}
					} else {
						// Real rtSysmonWakeSpawn unconditionally bumps futexSeq & wakes.
						ns.sysmonParked = false
						ns.futexSeq = (ns.futexSeq + 1) & 3
						if ns.sysmon == smSleeping {
							ns.sysmonWoken = true
						}
					}
				}
				add(ns, "foreign:wakeSysmon+return")
			case fgRollback:
				ns := cur
				if ns.activeWorkers > 0 {
					ns.activeWorkers--
				}
				if ns.spawningMs > 0 {
					ns.spawningMs--
				}
				ns.foreign = fgDone
				add(ns, "foreign:rollback(spawningMs--,active--)")
			}

			// 4. Follow-up rtWakeExtPoller retry once initial foreign attempt has returned
			// and no live drain is already progressing.
			if cur.retry == rtPending && cur.foreign == fgDone && cur.worker == wkNone {
				quiescentSysmon := cur.sysmon == smNotStarted ||
					(cur.sysmon == smSleeping && !cur.sysmonWoken) ||
					(cur.sysmon == smLoop && cur.handoffCount == 0)
				if quiescentSysmon && (cur.starter == stDone || cfg.retryIsClean) {
					if cur.spawningMs > 0 {
						// Exact production line in rtWakeExtPoller:
						// if rtAtomicLoad32(&rtSpawningMs) > 0 { return }
						ns := cur
						ns.retry = rtDone
						add(ns, "retry:blockedBy(spawningMs>0)")
					} else if cfg.retryIsClean {
						ns := cur
						ns.spawningMs = 1
						ns.activeWorkers++
						ns.worker = wkStarting
						ns.retry = rtDone
						add(ns, "retry:cleanDirectSpawnWorker")
					} else if cur.sysmonStarted == 2 {
						ns := cur
						ns.spawningMs = 1
						ns.activeWorkers++
						ns.handoffCount++
						ns.sysmonParked = false
						ns.futexSeq = (ns.futexSeq + 1) & 3
						if ns.sysmon == smSleeping {
							ns.sysmonWoken = true
						}
						ns.retry = rtDone
						add(ns, "retry:handoffPush+wakeSysmon")
					}
				}
			}

			// 5. Started helper worker enters rtWorkerLoop, decrements rtSpawningMs, and serves ext waiter.
			if cur.worker == wkStarting {
				ns := cur
				if ns.spawningMs > 0 {
					ns.spawningMs--
				}
				ns.worker = wkServed
				add(ns, "worker:enterLoop(spawningMs--,served)")
			}

			if len(nexts) == 0 {
				// Terminal state: verify zero stranded handoffs, zero leaked rtSpawningMs,
				// exact activeWorkers accounting, and helper-worker progress.
				if cur.handoffCount != 0 || cur.spawningMs != 0 || cur.worker != wkServed || cur.activeWorkers != 1 {
					return states, fmt.Sprintf(
						"bad terminal state (handoff=%d spawningMs=%d activeWorkers=%d worker=%d sysmonStarted=%d sysmon=%d): %s",
						cur.handoffCount, cur.spawningMs, cur.activeWorkers, cur.worker,
						cur.sysmonStarted, cur.sysmon, formatTrace(parent, cur),
					)
				}
			}

			for _, nx := range nexts {
				rev[nx.st] = append(rev[nx.st], cur)
				if !visited[nx.st] {
					visited[nx.st] = true
					parent[nx.st] = edge{from: cur, action: nx.action}
					queue = append(queue, nx.st)
				}
			}
		}

		// Liveness check (AG EF goodTerminal): every reachable state must have a
		// path to a clean progress state (worker == wkServed, spawningMs == 0,
		// handoffCount == 0, activeWorkers == 1), catching any livelock trap SCC.
		canReachGood := make(map[state]bool, len(visited))
		var rqueue []state
		for st := range visited {
			if st.worker == wkServed && st.spawningMs == 0 && st.handoffCount == 0 && st.activeWorkers == 1 {
				canReachGood[st] = true
				rqueue = append(rqueue, st)
			}
		}
		for len(rqueue) > 0 {
			cur := rqueue[0]
			rqueue = rqueue[1:]
			for _, prev := range rev[cur] {
				if !canReachGood[prev] {
					canReachGood[prev] = true
					rqueue = append(rqueue, prev)
				}
			}
		}
		for st := range visited {
			if !canReachGood[st] {
				return states, fmt.Sprintf(
					"liveness trap state cannot reach helper progress (handoff=%d spawningMs=%d worker=%d sysmonStarted=%d sysmon=%d): %s",
					st.handoffCount, st.spawningMs, st.worker, st.sysmonStarted, st.sysmon, formatTrace(parent, st),
				)
			}
		}
		return states, ""
	}

	t.Run("Fixed_ConcurrentSysmonStartAndFailure", func(t *testing.T) {
		t.Parallel()
		n, viol := explore(config{
			initSysmonStarted:    0,
			initStarter:          stIdle,
			initSysmon:           smNotStarted,
			allowSysmonStartFail: true,
			allowWorkerStartFail: true,
			retryIsClean:         true,
		})
		if viol != "" {
			t.Fatalf("fixed 3-state rtSysmonStarted protocol violated: %s", viol)
		}
		if n < 50 {
			t.Fatalf("unexpectedly small state space: %d", n)
		}
		t.Logf("BFS verified concurrent 3-state sysmon startup + failure rollback: %d states, 0 violations", n)
	})

	t.Run("Fixed_SuppressedSysmonState1", func(t *testing.T) {
		t.Parallel()
		n, viol := explore(config{
			initSysmonStarted: 1,
			initStarter:       stDone,
			initSysmon:        smNotStarted,
			retryIsClean:      true,
		})
		if viol != "" {
			t.Fatalf("fixed protocol failed under test-suppressed rtSysmonStarted=1: %s", viol)
		}
		t.Logf("BFS verified suppressed rtSysmonStarted=1 clean rollback: %d states, 0 violations", n)
	})

	t.Run("Fixed_RunningSysmonDekkerParkWake", func(t *testing.T) {
		t.Parallel()
		n, viol := explore(config{
			initSysmonStarted:    2,
			initStarter:          stDone,
			initSysmon:           smLoop,
			allowWorkerStartFail: true,
			retryIsClean:         false,
		})
		if viol != "" {
			t.Fatalf("fixed running sysmon handoff Dekker park/wake violated: %s", viol)
		}
		t.Logf("BFS verified running sysmon handoff Dekker handshake: %d states, 0 violations", n)
	})

	mutants := []struct {
		name        string
		cfg         config
		wantSubstrs []string
	}{
		{
			name: "Mutant_OldNonZeroSysmonCheck_ConcurrentFail",
			cfg: config{
				initSysmonStarted:     0,
				initStarter:           stIdle,
				initSysmon:            smNotStarted,
				allowSysmonStartFail:  true,
				retryIsClean:          true,
				oldNonZeroSysmonCheck: true,
			},
			wantSubstrs: []string{"handoff=1", "spawningMs=1", "blockedBy(spawningMs>0)"},
		},
		{
			name: "Mutant_OldNonZeroSysmonCheck_SuppressedState1",
			cfg: config{
				initSysmonStarted:     1,
				initStarter:           stDone,
				initSysmon:            smNotStarted,
				retryIsClean:          true,
				oldNonZeroSysmonCheck: true,
			},
			wantSubstrs: []string{"handoff=1", "spawningMs=1", "checkSysmonStarted(1)=ok"},
		},
		{
			name: "Mutant_OmitSysmonWakeSpawn",
			cfg: config{
				initSysmonStarted: 2,
				initStarter:       stDone,
				initSysmon:        smLoop,
				retryIsClean:      false,
				omitWakeSpawn:     true,
			},
			wantSubstrs: []string{"handoff=1", "spawningMs=1"},
		},
		{
			name: "Mutant_WeakWakeWithoutCanParkHandoffRecheck",
			cfg: config{
				initSysmonStarted:     2,
				initStarter:           stDone,
				initSysmon:            smLoop,
				retryIsClean:          false,
				weakWakeSkipParkCheck: true,
			},
			wantSubstrs: []string{"handoff=1", "spawningMs=1"},
		},
		{
			name: "Mutant_OmitDrainFailureSpawningRollback",
			cfg: config{
				initSysmonStarted:     2,
				initStarter:           stDone,
				initSysmon:            smLoop,
				allowWorkerStartFail:  true,
				retryIsClean:          false,
				omitDrainFailRollback: true,
			},
			wantSubstrs: []string{"spawningMs=1", "osThreadStart(worker)=fail"},
		},
	}

	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n, viol := explore(tc.cfg)
			if viol == "" {
				t.Fatalf("mutant %s unexpectedly passed all %d states without counterexample", tc.name, n)
			}
			for _, sub := range tc.wantSubstrs {
				if !strings.Contains(viol, sub) {
					t.Fatalf("mutant %s counterexample missing %q: %s", tc.name, sub, viol)
				}
			}
			t.Logf("mutant %s deterministically caught at %d states: %s", tc.name, n, viol)
		})
	}
}
