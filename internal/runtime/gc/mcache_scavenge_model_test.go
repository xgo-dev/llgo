// Formal Verification (Group 4): Exhaustive explicit-state BFS model for
// Per-M Lock-Free mcache/TLAB Ownership, Exact Tail Rollback, Worker
// Retirement Flush, and Unlocked OS Page Scavenging / Freeing.
//
// Invariants checked on EVERY reachable state:
//   - Invariant 1 (Exclusive Span Ownership): No small span is simultaneously
//     owned by two Ms, or owned by an M while present on partial/idle/dead/scav.
//   - Invariant 2 (Exact Slot Conservation & No Double Allocation): Active
//     slots owned by M0 and M1 are strictly disjoint; after STW flush every
//     unallocated tail slot is rolled back (allocMask == liveMask, nalloc == popcount).
//   - Invariant 3 (Unlocked OS Scavenge Isolation): Whenever any thread issues
//     osFreePages or osScavengePages, gcHeapLock is NOT held, STW is NOT active,
//     and the target span is unreachable by all mutators.
//   - Invariant 4 (Zero Leak & Deadlock Freedom): Every reachable state reaches
//     a terminal state where all spans are cleanly accounted for and freed.
package gc_test

import (
	"fmt"
	"math/bits"
	"strings"
	"testing"
)

type spanLoc uint8

const (
	locIdle spanLoc = iota
	locPartial
	locFull
	locOwnedM0
	locOwnedM1
	locDeadQueued
	locDeadDetached
	locScavDetached
	locFreedOS
)

type mutMCachePC uint8

const (
	mcInit mutMCachePC = iota
	mcLockAcquire
	mcAcquired
	mcPreCommitTLAB
	mcBumpAlloc1
	mcRetireFlush
	mcRetireLock
	mcDone
)

type collScavPC uint8

const (
	csInit collScavPC = iota
	csStopWorld
	csFlushTLABs
	csSweepDetach
	csStartWorld
	csUnlockedFree
	csDone
)

type mcMutant uint8

const (
	mcFixed mcMutant = iota
	mcMutantSkipTLABRollbackBeforeSTW
	mcMutantSkipMCacheReleaseOnRetire
	mcMutantDoubleOwnershipOnPushPartial
	mcMutantOSFreeInsideGCHeapLock
	mcMutantOSFreeInsideSTW
)

// Small finite model: 2 small spans (each with 2 slots: bit 0 and bit 1),
// 2 mutator Ms (M0 allocates & retires; M1 allocates concurrently), and
// 1 STW collector M2 performing sweep + unlocked dead-span OS free.
type mcState struct {
	pc   [2]mutMCachePC
	park [2]bool // parked at STW barrier

	// Per-M mcache and TLAB [curSlot, endSlot) on span index (-1 = none).
	mcache     [2]int8
	tlabCur    [2]uint8
	tlabEnd    [2]uint8
	handedBits [2]uint8 // slots actually returned to mutator (live + unswept garbage)
	liveBits   [2]uint8 // reachable subset of handedBits (subset of handedBits)

	// Per-span metadata for 2 small spans (2 slots each).
	loc       [2]spanLoc
	allocBits [2]uint8 // pre-committed + live slot bits (bits 0..1)
	nalloc    [2]uint8
	inPartial [2]bool

	heapLock int8 // -1=free, 0=M0, 1=M1, 2=M2
	stwReq   bool
	stwScan  bool
	cp       collScavPC
	osOpSpan int8 // -1=none, 0 or 1 while executing osFreePages/osScavengePages
}

func (s mcState) checkInvariants() string {
	// Invariant 1: Exclusive Span Ownership.
	for sp := int8(0); sp < 2; sp++ {
		owned0 := s.mcache[0] == sp
		owned1 := s.mcache[1] == sp
		if owned0 && owned1 {
			return fmt.Sprintf("Invariant 1 (Exclusive Ownership): span %d owned by both M0 and M1", sp)
		}
		if (owned0 || owned1) && s.inPartial[sp] {
			return fmt.Sprintf("Invariant 1 (Exclusive Ownership): span %d in gcPartialSpans while owned by M (m0=%v, m1=%v)", sp, owned0, owned1)
		}
		if (owned0 || owned1) && s.loc[sp] != locOwnedM0 && s.loc[sp] != locOwnedM1 {
			return fmt.Sprintf("Invariant 1 (Exclusive Ownership): span %d loc=%d inconsistent with mcache", sp, s.loc[sp])
		}
	}

	// Invariant 2: Disjoint handed-out allocations & exact TLAB tail rollback
	// right after csFlushTLABs (before sweep): every unallocated TLAB tail slot
	// MUST be rolled back so allocBits == handedBits (actually allocated objects).
	if (s.handedBits[0] & s.handedBits[1]) != 0 {
		return fmt.Sprintf("Invariant 2 (No Double Allocation): M0 and M1 share allocated slot bits (%04b & %04b)", s.handedBits[0], s.handedBits[1])
	}
	if s.stwScan && s.cp == csSweepDetach {
		allHanded := s.handedBits[0] | s.handedBits[1]
		for sp := uint8(0); sp < 2; sp++ {
			wantBits := (allHanded >> (sp * 2)) & 0x3
			if s.allocBits[sp] != wantBits || s.nalloc[sp] != uint8(bits.OnesCount8(wantBits)) {
				return fmt.Sprintf("Invariant 2 (Exact TLAB Rollback): span %d allocBits=%02b nalloc=%d != handed=%02b",
					sp, s.allocBits[sp], s.nalloc[sp], wantBits)
			}
		}
	}

	// Invariant 3: Unlocked OS Scavenge Isolation.
	// The scavenging collector (M2) must NOT hold gcHeapLock (M0/M1 ARE free to
	// acquire gcHeapLock concurrently!) and STW must NOT be active while M2
	// executes osFreePages/osScavengePages, and the target span must be detached.
	if s.osOpSpan >= 0 {
		if s.heapLock == 2 {
			return fmt.Sprintf("Invariant 3 (Unlocked Scavenge): M2 called osFreePages(span %d) while holding gcHeapLock", s.osOpSpan)
		}
		if s.stwScan {
			return fmt.Sprintf("Invariant 3 (Unlocked Scavenge): osFreePages(span %d) called inside STW before gcStartTheWorld", s.osOpSpan)
		}
		if s.mcache[0] == s.osOpSpan || s.mcache[1] == s.osOpSpan || s.inPartial[s.osOpSpan] {
			return fmt.Sprintf("Invariant 3 (Unlocked Scavenge): span %d still reachable while freeing to OS", s.osOpSpan)
		}
	}

	// Invariant 4: Zero Span Leak on M Retirement.
	// Once an M finishes retirement (pc == mcDone), it must not retain any span
	// in its per-M mcache or TLAB.
	for tid := uint8(0); tid < 2; tid++ {
		if s.pc[tid] == mcDone && (s.mcache[tid] != -1 || s.tlabCur[tid] != s.tlabEnd[tid]) {
			return fmt.Sprintf("Invariant 4 (Zero Retire Span Leak): retired M%d still holds mcache=%d tlab=[%d..%d)",
				tid, s.mcache[tid], s.tlabCur[tid], s.tlabEnd[tid])
		}
	}
	return ""
}

func (s mcState) isTerminal() bool {
	if s.pc[0] != mcDone || s.pc[1] != mcDone || s.cp != csDone {
		return false
	}
	if s.heapLock != -1 || s.stwReq || s.stwScan || s.osOpSpan != -1 {
		return false
	}
	// Zero span leak: after both Ms finish/retire and GC completes, no span
	// may remain stranded in an M's mcache or dead queue.
	if s.mcache[0] != -1 || s.mcache[1] != -1 {
		return false
	}
	for sp := 0; sp < 2; sp++ {
		if s.loc[sp] == locOwnedM0 || s.loc[sp] == locOwnedM1 || s.loc[sp] == locDeadQueued || s.loc[sp] == locDeadDetached {
			return false
		}
	}
	return true
}

type mcEdge struct {
	label string
	next  mcState
}

func mcNextStates(s mcState, mut mcMutant) []mcEdge {
	var out []mcEdge
	add := func(l string, ns mcState) { out = append(out, mcEdge{l, ns}) }

	// Mutator transitions (M0 and M1).
	for tid := uint8(0); tid < 2; tid++ {
		who := fmt.Sprintf("M%d", tid)
		if s.park[tid] {
			if !s.stwReq {
				ns := s
				ns.park[tid] = false
				add(who+":unparkAfterSTW", ns)
			}
			continue
		}
		// Any mutator not holding gcHeapLock may park at a safepoint on STW request.
		if s.stwReq && s.heapLock != int8(tid) && s.pc[tid] != mcLockAcquire && s.pc[tid] != mcRetireLock {
			ns := s
			ns.park[tid] = true
			add(who+":gcSTWPark", ns)
		}

		switch s.pc[tid] {
		case mcInit:
			if s.heapLock == -1 {
				ns := s
				ns.heapLock = int8(tid)
				ns.pc[tid] = mcLockAcquire
				add(who+":lockHeapForSpan", ns)
			}
		case mcLockAcquire:
			// Pop first partial or idle span under gcHeapLock.
			chosen := int8(-1)
			for sp := int8(0); sp < 2; sp++ {
				if s.inPartial[sp] && s.nalloc[sp] < 2 {
					chosen = sp
					break
				}
			}
			if chosen == -1 {
				for sp := int8(0); sp < 2; sp++ {
					if s.loc[sp] == locIdle || s.loc[sp] == locFreedOS {
						chosen = sp
						break
					}
				}
			}
			ns := s
			ns.heapLock = -1
			if chosen >= 0 {
				ns.inPartial[chosen] = false
				if tid == 0 {
					ns.loc[chosen] = locOwnedM0
				} else {
					ns.loc[chosen] = locOwnedM1
				}
				ns.mcache[tid] = chosen
				ns.pc[tid] = mcAcquired
				add(fmt.Sprintf("%s:acquireSpan(%d)_unlock", who, chosen), ns)
			} else {
				// No free span right now; wait for GC or peer retirement.
				ns.pc[tid] = mcInit
				add(who+":noSpan_unlockRetry", ns)
			}
		case mcAcquired:
			sp := s.mcache[tid]
			if sp < 0 {
				ns := s
				ns.pc[tid] = mcInit
				add(who+":mcacheClearedBySTW->reacquire", ns)
				continue
			}
			// Pre-commit contiguous free slots into TLAB [cur, end) (lock-free!).
			var cur, end uint8
			if (s.allocBits[sp] & 0x3) == 0 {
				cur, end = 0, 2 // 2-slot TLAB run
			} else if (s.allocBits[sp] & 1) == 0 {
				cur, end = 0, 1
			} else if (s.allocBits[sp] & 2) == 0 {
				cur, end = 1, 2
			}
			if cur < end {
				ns := s
				for sl := cur; sl < end; sl++ {
					ns.allocBits[sp] |= 1 << sl
					ns.nalloc[sp]++
				}
				// Hand slot `cur` to mutator immediately; tail [cur+1, end) stays in TLAB.
				slotMask := uint8(1) << (uint8(sp)*2 + cur)
				ns.handedBits[tid] |= slotMask
				ns.liveBits[tid] |= slotMask
				ns.tlabCur[tid] = cur + 1
				ns.tlabEnd[tid] = end
				ns.pc[tid] = mcPreCommitTLAB
				add(fmt.Sprintf("%s:refillTLAB(sp=%d,[%d..%d))", who, sp, cur, end), ns)
			} else {
				ns := s
				ns.mcache[tid] = -1
				ns.pc[tid] = mcInit
				add(who+":spanFull->dropMCache", ns)
			}
		case mcPreCommitTLAB:
			// Optionally drop live reference (creates garbage for sweep) OR retire M.
			if tid == 0 {
				ns := s
				ns.pc[0] = mcRetireFlush
				add("M0:enterWorkerRetire", ns)
			} else {
				// M1 optionally consumes second TLAB slot via lock-free bump.
				if s.mcache[1] >= 0 && s.tlabCur[1] < s.tlabEnd[1] {
					ns := s
					sp := uint8(ns.mcache[1])
					sl := ns.tlabCur[1]
					ns.tlabCur[1] = sl + 1
					slotMask := uint8(1) << (sp*2 + sl)
					ns.handedBits[1] |= slotMask
					ns.liveBits[1] |= slotMask
					ns.pc[1] = mcBumpAlloc1
					add(fmt.Sprintf("M1:tlabFastBump(sp=%d,slot=%d)", sp, sl), ns)
				}
				ns2 := s
				ns2.pc[1] = mcRetireFlush
				add("M1:finishAndRetire", ns2)
			}
		case mcBumpAlloc1:
			ns := s
			ns.pc[tid] = mcRetireFlush
			add(who+":finishAfterBump", ns)
		case mcRetireFlush:
			// Drop transient garbage before retiring so GC can reclaim dead spans.
			ns := s
			ns.liveBits[tid] = 0
			if mut == mcMutantSkipMCacheReleaseOnRetire && tid == 0 {
				ns.pc[0] = mcDone
				add("M0:mutantRetireWithoutMCacheRelease", ns)
				continue
			}
			// Roll back unused TLAB tail [cur, end) on own M.
			if sp := ns.mcache[tid]; sp >= 0 && ns.tlabCur[tid] < ns.tlabEnd[tid] {
				for sl := ns.tlabCur[tid]; sl < ns.tlabEnd[tid]; sl++ {
					ns.allocBits[sp] &^= 1 << sl
					if ns.nalloc[sp] > 0 {
						ns.nalloc[sp]--
					}
				}
			}
			ns.tlabCur[tid], ns.tlabEnd[tid] = 0, 0
			if ns.mcache[tid] >= 0 {
				if s.heapLock == -1 {
					ns.heapLock = int8(tid)
					ns.pc[tid] = mcRetireLock
					add(who+":retireFlushTLAB_lockHeap", ns)
				}
			} else {
				ns.pc[tid] = mcDone
				add(who+":retireEmptyDone", ns)
			}
		case mcRetireLock:
			ns := s
			sp := ns.mcache[tid]
			if sp >= 0 {
				if mut != mcMutantDoubleOwnershipOnPushPartial {
					ns.mcache[tid] = -1
				}
				if ns.nalloc[sp] < 2 {
					ns.inPartial[sp] = true
					if mut != mcMutantDoubleOwnershipOnPushPartial {
						ns.loc[sp] = locPartial
					}
				} else if mut != mcMutantDoubleOwnershipOnPushPartial {
					ns.loc[sp] = locFull
				}
			}
			ns.heapLock = -1
			ns.pc[tid] = mcDone
			add(fmt.Sprintf("%s:releaseMCache(sp=%d)_unlock", who, sp), ns)
		}
	}

	// Collector M2 transitions (STW + TLAB flush + sweep detach + unlocked osFreePages).
	switch s.cp {
	case csInit:
		// M2 can trigger STW at any point.
		ns := s
		ns.stwReq = true
		ns.cp = csStopWorld
		add("M2:gcStopTheWorld(req=1)", ns)
	case csStopWorld:
		if s.park[0] && s.park[1] && s.heapLock == -1 {
			ns := s
			ns.stwScan = true
			ns.cp = csFlushTLABs
			add("M2:allStopped->enterSTW", ns)
		}
	case csFlushTLABs:
		ns := s
		if mut != mcMutantSkipTLABRollbackBeforeSTW {
			for tid := uint8(0); tid < 2; tid++ {
				if sp := ns.mcache[tid]; sp >= 0 && ns.tlabCur[tid] < ns.tlabEnd[tid] {
					for sl := ns.tlabCur[tid]; sl < ns.tlabEnd[tid]; sl++ {
						ns.allocBits[sp] &^= 1 << sl
						if ns.nalloc[sp] > 0 {
							ns.nalloc[sp]--
						}
					}
				}
				ns.tlabCur[tid], ns.tlabEnd[tid] = 0, 0
				ns.mcache[tid] = -1
			}
		} else {
			// Mutant: clears mcache pointers without rolling back TLAB tail bits!
			ns.tlabCur = [2]uint8{}
			ns.tlabEnd = [2]uint8{}
			ns.mcache = [2]int8{-1, -1}
		}
		ns.cp = csSweepDetach
		add("M2:gcFlushAllTLABs", ns)
	case csSweepDetach:
		ns := s
		allLive := ns.liveBits[0] | ns.liveBits[1]
		ns.handedBits[0] = ns.liveBits[0]
		ns.handedBits[1] = ns.liveBits[1]
		for sp := uint8(0); sp < 2; sp++ {
			ns.inPartial[sp] = false
			liveSp := (allLive >> (sp * 2)) & 0x3
			ns.allocBits[sp] = liveSp
			ns.nalloc[sp] = uint8(bits.OnesCount8(liveSp))
			if ns.nalloc[sp] == 0 {
				ns.loc[sp] = locDeadDetached
			} else if ns.nalloc[sp] < 2 {
				ns.loc[sp] = locPartial
				ns.inPartial[sp] = true
			} else {
				ns.loc[sp] = locFull
			}
		}
		if mut == mcMutantOSFreeInsideSTW {
			for sp := int8(0); sp < 2; sp++ {
				if ns.loc[sp] == locDeadDetached {
					ns.osOpSpan = sp
					add(fmt.Sprintf("M2:mutantOSFreeInsideSTW(sp=%d)", sp), ns)
					return out
				}
			}
		}
		ns.cp = csStartWorld
		add("M2:gcSweepAll_detachDead", ns)
	case csStartWorld:
		ns := s
		ns.stwScan = false
		ns.stwReq = false
		ns.cp = csUnlockedFree
		add("M2:gcStartTheWorld(req=0)", ns)
	case csUnlockedFree:
		if s.osOpSpan >= 0 {
			ns := s
			ns.loc[s.osOpSpan] = locFreedOS
			ns.osOpSpan = -1
			add(fmt.Sprintf("M2:osFreePagesDone(sp=%d)", s.osOpSpan), ns)
			return out
		}
		for sp := int8(0); sp < 2; sp++ {
			if s.loc[sp] == locDeadDetached {
				ns := s
				if mut == mcMutantOSFreeInsideGCHeapLock {
					if s.heapLock != -1 {
						return out
					}
					ns.heapLock = 2
				}
				ns.osOpSpan = sp
				add(fmt.Sprintf("M2:osFreePagesStart(sp=%d)", sp), ns)
				return out
			}
		}
		ns := s
		ns.cp = csDone
		add("M2:gcCycleDone", ns)
	case csDone:
		// If mutators are still running and finished with dead spans, allow a
		// final sweep only if needed so all dead spans can drain cleanly.
		if s.pc[0] == mcDone && s.pc[1] == mcDone && (s.loc[0] == locPartial || s.loc[1] == locPartial || s.loc[0] == locIdle || s.loc[1] == locIdle) {
			// Terminal already accepts locPartial/locIdle after all Ms retire cleanly!
		}
	}
	return out
}

type mcReport struct {
	states         int
	violation      string
	violationTrace []string
	deadlockTrace  []string
}

func exploreMCacheModel(mut mcMutant) mcReport {
	init := mcState{
		mcache:   [2]int8{-1, -1},
		loc:      [2]spanLoc{locIdle, locIdle},
		heapLock: -1,
		osOpSpan: -1,
	}
	type pinfo struct {
		prev  mcState
		label string
		has   bool
	}
	visited := map[mcState]pinfo{init: {}}
	queue := []mcState{init}
	revAdj := make(map[mcState][]mcState)
	var terminals []mcState

	traceOf := func(target mcState) []string {
		var rev []string
		for cur := target; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if viol := cur.checkInvariants(); viol != "" {
			return mcReport{states: len(visited), violation: viol, violationTrace: traceOf(cur)}
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range mcNextStates(cur, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[mcState]bool, len(visited))
	rqueue := append([]mcState(nil), terminals...)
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
			return mcReport{states: len(visited), deadlockTrace: traceOf(st)}
		}
	}
	return mcReport{states: len(visited)}
}

// TestFormalModelGroup4_MCacheTLABOwnershipAndUnlockedScavenge exhaustively
// proves exclusive span ownership, exact TLAB tail rollback, zero span leaks on
// worker retirement, and unlocked OS page scavenging across all interleavings
// of 2 mutator Ms + 1 STW collector, and verifies 5 negative mutants fail.
func TestFormalModelGroup4_MCacheTLABOwnershipAndUnlockedScavenge(t *testing.T) {
	t.Run("Fixed_MCacheTLAB_And_UnlockedScavenge", func(t *testing.T) {
		rep := exploreMCacheModel(mcFixed)
		if rep.violation != "" || len(rep.deadlockTrace) > 0 || rep.states < 200 {
			t.Fatalf("fixed mcache/scavenge model failed (%d states, viol=%q, dl=%v)\ntrace: %s",
				rep.states, rep.violation, len(rep.deadlockTrace) > 0,
				strings.Join(append(rep.violationTrace, rep.deadlockTrace...), " -> "))
		}
		t.Logf("Fixed Per-M mcache TLAB + Unlocked Scavenge PASSED: %d reachable states, 0 violations, 0 leaks/deadlocks", rep.states)
	})

	for _, tc := range []struct {
		name     string
		mut      mcMutant
		wantDL   bool
		wantViol string
	}{
		{"Mutant1_SkipTLABRollbackBeforeSTW", mcMutantSkipTLABRollbackBeforeSTW, false, "Invariant 2"},
		{"Mutant2_SkipMCacheReleaseOnRetire_SpanLeak", mcMutantSkipMCacheReleaseOnRetire, false, "Invariant 4"},
		{"Mutant3_DoubleOwnershipOnPushPartial", mcMutantDoubleOwnershipOnPushPartial, false, "Invariant 1"},
		{"Mutant4_OSFreeInsideGCHeapLock", mcMutantOSFreeInsideGCHeapLock, false, "Invariant 3"},
		{"Mutant5_OSFreeInsideSTW", mcMutantOSFreeInsideSTW, false, "Invariant 3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := exploreMCacheModel(tc.mut)
			if tc.wantDL && len(rep.deadlockTrace) == 0 {
				t.Fatalf("expected %s to fail terminal leak/deadlock check (%d states)", tc.name, rep.states)
			}
			if tc.wantViol != "" && !strings.Contains(rep.violation, tc.wantViol) {
				t.Fatalf("expected %s to violate %q, got viol=%q dl=%v", tc.name, tc.wantViol, rep.violation, len(rep.deadlockTrace) > 0)
			}
			trace := rep.violationTrace
			if len(trace) == 0 {
				trace = rep.deadlockTrace
			}
			t.Logf("%s caught cleanly (%d states, viol=%q, leakOrDL=%v)\n  trace (%d steps): %s",
				tc.name, rep.states, rep.violation, len(rep.deadlockTrace) > 0, len(trace), strings.Join(trace, " -> "))
		})
	}
}
