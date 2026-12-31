package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

// TestFormalWinSTWSnapBusyFreeSafety exhaustively verifies the Windows STW
// backtrace snapshot refcount protocol in runtime/callers_stw_windows.go
// (rtWinSTWSnapActive, rtWinSTWSnapBusy, rtWinSTWSnapPtr) between M0 executing
// rtSTWSnapPrepare / rtSTWSnapRelease (around gcStopTheWorld / gcStartTheWorld
// in runtime.Stack) and two concurrent mutator/worker Ms executing
// rtSaveSTWFrame.
//
// Properties proved over all reachable interleavings (including relaxed stale-1
// fast-path reads of rtWinSTWSnapActive and back-to-back snapshot cycles):
//  1. Zero use-after-free / cross-generation write: no M ever writes
//     slot.pcs/slot.fps/slot.n after the cached generation's pages are freed
//     by osFreePages(raw, bytes).
//  2. Exact refcount discipline: rtWinSTWSnapBusy stays >= 0 and returns to 0
//     on every terminal state with all snapshot pages freed.
//  3. Bounded termination (zero deadlock): rtSTWSnapRelease always drains
//     rtWinSTWSnapBusy to 0 and frees the snapshot buffer.
//
// Negative mutants inject omitting the rtWinSTWSnapBusy drain (pre-fix UAF),
// omitting the SeqCst rtWinSTWSnapActive recheck after busy++, draining busy
// before clearing rtWinSTWSnapActive, and leaking rtWinSTWSnapBusy on the
// early-abort path, proving each fails deterministically with a minimal trace.
func TestFormalWinSTWSnapBusyFreeSafety(t *testing.T) {
	t.Parallel()

	type dumperPC uint8
	const (
		dmPrepared      dumperPC = iota // snapFreed=false, snapPtrValid=true, snapActive=true
		dmClearedActive                 // StoreSeq(&rtWinSTWSnapActive, 0) completed
		dmDrainedBusy                   // observed LoadSeq(&rtWinSTWSnapBusy) == 0
		dmClearedPtr                    // XchgPtr(&rtWinSTWSnapPtr, nil) completed
		dmFreed                         // osFreePages(raw, bytes) completed (snapFreed=true)
	)
	type mutatorPC uint8
	const (
		msInit            mutatorPC = iota // fast-path LoadRelaxed(&rtWinSTWSnapActive)
		msPassedFast                       // observed active!=0; calling Xadd(&rtWinSTWSnapBusy, +1)
		msBusyInc                          // calling LoadSeq(&rtWinSTWSnapActive) recheck
		msActiveConfirmed                  // calling LoadPtr(&rtWinSTWSnapPtr)
		msHasPtr                           // cached raw != nil; writing backtrace into *raw
		msWrote                            // finished write; calling Xadd(&rtWinSTWSnapBusy, -1)
		msAborting                         // early exit; calling Xadd(&rtWinSTWSnapBusy, -1)
		msDone                             // returned from rtSaveSTWFrame
	)

	type state struct {
		dumper       dumperPC
		m            [2]mutatorPC
		mGen         [2]uint8 // snapshot generation cached by m[i] at LoadPtr
		snapGen      uint8    // current snapshot allocation generation (1..maxCycles)
		snapActive   bool
		snapPtrValid bool
		snapFreed    bool
		busy         int8
	}

	type config struct {
		maxCycles                 uint8 // 1 or 2 consecutive runtime.Stack cycles
		relaxedFastLoad           bool  // allow LoadRelaxed(&rtWinSTWSnapActive) to observe stale 1
		omitBusyDrain             bool  // mutant: omit `for LoadSeq(&rtWinSTWSnapBusy) != 0`
		omitActiveRecheck         bool  // mutant: omit SeqCst rtWinSTWSnapActive==0 check after busy++
		swapClearActiveAfterDrain bool  // mutant: drain busy==0 before clearing rtWinSTWSnapActive
		leakBusyOnAbort           bool  // mutant: omit busy-- on early-abort path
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
		if cfg.maxCycles == 0 {
			cfg.maxCycles = 1
		}
		init := state{
			dumper:       dmPrepared,
			m:            [2]mutatorPC{msInit, msInit},
			snapGen:      1,
			snapActive:   true,
			snapPtrValid: true,
			snapFreed:    false,
			busy:         0,
		}
		visited := map[state]bool{init: true}
		parent := make(map[state]edge)
		queue := []state{init}

		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			states++

			if cur.busy < 0 {
				return states, fmt.Sprintf("refcount underflow (busy=%d): %s", cur.busy, formatTrace(parent, cur))
			}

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

			// 1. Dumper M0 executing rtSTWSnapRelease() (and optional next rtSTWSnapPrepare()).
			switch cur.dumper {
			case dmPrepared:
				if cfg.swapClearActiveAfterDrain {
					if cur.busy == 0 {
						ns := cur
						ns.dumper = dmDrainedBusy
						add(ns, "dumper:drainBusy(==0)_beforeClearActive")
					}
				} else {
					ns := cur
					ns.snapActive = false
					ns.dumper = dmClearedActive
					add(ns, "dumper:storeSeq(snapActive=0)")
				}
			case dmClearedActive:
				if cfg.omitBusyDrain || cfg.swapClearActiveAfterDrain {
					ns := cur
					ns.snapPtrValid = false
					ns.dumper = dmClearedPtr
					add(ns, "dumper:xchgPtr(snapPtr=nil)")
				} else if cur.busy == 0 {
					ns := cur
					ns.dumper = dmDrainedBusy
					add(ns, "dumper:drainBusy(==0)")
				}
			case dmDrainedBusy:
				if cfg.swapClearActiveAfterDrain {
					ns := cur
					ns.snapActive = false
					ns.dumper = dmClearedActive
					add(ns, "dumper:storeSeq(snapActive=0)")
				} else {
					ns := cur
					ns.snapPtrValid = false
					ns.dumper = dmClearedPtr
					add(ns, "dumper:xchgPtr(snapPtr=nil)")
				}
			case dmClearedPtr:
				ns := cur
				ns.snapFreed = true
				ns.dumper = dmFreed
				add(ns, fmt.Sprintf("dumper:osFreePages(gen=%d)", cur.snapGen))
			case dmFreed:
				if cur.snapGen < cfg.maxCycles {
					ns := cur
					ns.snapGen++
					ns.snapFreed = false
					ns.snapPtrValid = true
					ns.snapActive = true
					ns.dumper = dmPrepared
					add(ns, fmt.Sprintf("dumper:rtSTWSnapPrepare(gen=%d)", ns.snapGen))
				}
			}

			// 2. Concurrent mutator Ms (M1, M2) executing rtSaveSTWFrame(mp).
			for i := range 2 {
				tag := fmt.Sprintf("m%d", i+1)
				switch cur.m[i] {
				case msInit:
					if cur.snapActive {
						ns := cur
						ns.m[i] = msPassedFast
						add(ns, tag+":fastCheck(active==1)")
					} else {
						nsDone := cur
						nsDone.m[i] = msDone
						add(nsDone, tag+":fastCheck(active==0)->return")
						if cfg.relaxedFastLoad {
							nsStale := cur
							nsStale.m[i] = msPassedFast
							add(nsStale, tag+":fastCheckRelaxed(stale1)")
						}
					}
				case msPassedFast:
					ns := cur
					ns.busy++
					ns.m[i] = msBusyInc
					add(ns, tag+":xadd(busy,+1)")
				case msBusyInc:
					ns := cur
					if !cur.snapActive && !cfg.omitActiveRecheck {
						ns.m[i] = msAborting
						add(ns, tag+":recheckSeq(active==0)->abort")
					} else {
						ns.m[i] = msActiveConfirmed
						add(ns, tag+":recheckSeq(proceed)")
					}
				case msActiveConfirmed:
					ns := cur
					if !cur.snapPtrValid {
						ns.m[i] = msAborting
						add(ns, tag+":loadPtr(nil)->abort")
					} else {
						ns.mGen[i] = cur.snapGen
						ns.m[i] = msHasPtr
						add(ns, fmt.Sprintf("%s:loadPtr(gen=%d)", tag, cur.snapGen))
					}
				case msHasPtr:
					if cur.snapFreed || cur.mGen[i] != cur.snapGen {
						return states, fmt.Sprintf(
							"UAF: %s writes slot into freed/stale gen=%d (curGen=%d freed=%v busy=%d): %s -> %s:writeSlot(*raw)",
							tag, cur.mGen[i], cur.snapGen, cur.snapFreed, cur.busy, formatTrace(parent, cur), tag,
						)
					}
					ns := cur
					ns.m[i] = msWrote
					ns.mGen[i] = 0
					add(ns, tag+":writeSlot(*raw)")
				case msWrote:
					ns := cur
					ns.busy--
					ns.m[i] = msDone
					add(ns, tag+":xadd(busy,-1)->return")
				case msAborting:
					ns := cur
					if !cfg.leakBusyOnAbort {
						ns.busy--
					}
					ns.m[i] = msDone
					add(ns, tag+":abortReturn")
				}
			}

			if len(nexts) == 0 {
				if cur.dumper != dmFreed || cur.snapGen != cfg.maxCycles ||
					cur.m[0] != msDone || cur.m[1] != msDone ||
					cur.busy != 0 || cur.snapActive || cur.snapPtrValid || !cur.snapFreed {
					return states, fmt.Sprintf(
						"deadlock/leak (dumper=%d gen=%d/%d m=[%d,%d] busy=%d freed=%v): %s",
						cur.dumper, cur.snapGen, cfg.maxCycles, cur.m[0], cur.m[1],
						cur.busy, cur.snapFreed, formatTrace(parent, cur),
					)
				}
			}

			for _, nx := range nexts {
				if !visited[nx.st] {
					visited[nx.st] = true
					parent[nx.st] = edge{from: cur, action: nx.action}
					queue = append(queue, nx.st)
				}
			}
		}
		return states, ""
	}

	t.Run("Fixed_BusyRefcountDrainAndSeqCstRecheck", func(t *testing.T) {
		t.Parallel()
		n, viol := explore(config{maxCycles: 1, relaxedFastLoad: true})
		if viol != "" {
			t.Fatalf("fixed rtWinSTWSnapBusy protocol violated: %s", viol)
		}
		if n < 100 {
			t.Fatalf("unexpectedly small state space: %d", n)
		}
		t.Logf("BFS verified Windows STW snapshot refcount free safety (1 cycle, 2 concurrent Ms): %d states, 0 violations", n)
	})

	t.Run("Fixed_TwoConsecutiveStackCycles", func(t *testing.T) {
		t.Parallel()
		n, viol := explore(config{maxCycles: 2, relaxedFastLoad: true})
		if viol != "" {
			t.Fatalf("fixed 2-cycle rtWinSTWSnapBusy protocol violated: %s", viol)
		}
		if n < 200 {
			t.Fatalf("unexpectedly small 2-cycle state space: %d", n)
		}
		t.Logf("BFS verified 2 back-to-back Windows STW snapshot cycles (0 UAF/ABA): %d states, 0 violations", n)
	})

	mutants := []struct {
		name        string
		cfg         config
		wantSubstrs []string
	}{
		{
			name:        "Mutant_OmitBusyDrain_PreFixUAF",
			cfg:         config{maxCycles: 1, relaxedFastLoad: true, omitBusyDrain: true},
			wantSubstrs: []string{"UAF:", "osFreePages(gen=1)", "writeSlot(*raw)"},
		},
		{
			name:        "Mutant_OmitActiveRecheckAfterBusyInc_UAF",
			cfg:         config{maxCycles: 1, relaxedFastLoad: true, omitActiveRecheck: true},
			wantSubstrs: []string{"UAF:", "drainBusy(==0)", "writeSlot(*raw)"},
		},
		{
			name:        "Mutant_SwapClearActiveAfterDrain_UAF",
			cfg:         config{maxCycles: 1, relaxedFastLoad: true, swapClearActiveAfterDrain: true},
			wantSubstrs: []string{"UAF:", "drainBusy(==0)_beforeClearActive", "writeSlot(*raw)"},
		},
		{
			name:        "Mutant_LeakBusyOnAbort_Deadlock",
			cfg:         config{maxCycles: 1, relaxedFastLoad: true, leakBusyOnAbort: true},
			wantSubstrs: []string{"deadlock/leak", "busy=1", "freed=false"},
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
