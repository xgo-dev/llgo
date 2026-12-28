// Formal Verification: Exhaustive explicit-state BFS model for LLGo's
// concurrent mark scanner (gcConcScanSlice + gcWorkerRunDedicatedMark) across
// STW2 (gcWorkTrimSlabsSTW), back-to-back Cycle 2 STW1 (gcConcSetupMarkSTW),
// and mid-mark non-GC STW (GOMAXPROCS shrink / runtime.Stack).
//
// Model bounds & participants:
//   - 3 workbufs across 2 slabs: Buf0..Buf1 (warm slab, retained across STW2)
//     and Buf2 (excess slab, detached and unmapped by gcWorkTrimSlabsSTW).
//   - 2 concurrent mark workers: W0 (dedicated background mark worker holding
//     gcConcBgWorkers + gcConcWorkersActive) and W1 (idle/assist worker holding
//     gcConcWorkersActive).
//   - 1 STW coordinator executing cooperative gcStopTheWorld / gcStartTheWorld
//     for STW2, back-to-back Cycle 2 STW1, and non-GC STW.
//   - Exact lock-free pool accounting: per-buffer mapped bit, entry count,
//     freelist multiplicity, full-queue multiplicity, and per-worker curBuf
//     and localBuf ownership.
//
// Verified invariants across every reachable state:
//  1. Exclusive WorkBuf Ownership (Zero UAF / Double-Push / Aliasing / Count Underflow).
//  2. Cross-Cycle Counter Integrity: gcConcWorkersActive and gcConcBgWorkers >= 0.
//  3. No Premature Mark Termination on STW Break (drained cleared on hitSTW).
//  4. Deadlock Freedom: 100% of reachable states reach terminal Done (reverse BFS).
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

const (
	csNumBufs    = 3
	csWarmBufs   = 2
	csNoBuf      = int8(-1)
	csMaxCycles  = 2
	csNumWorkers = 2
)

type csConcState uint8
type csSTWKind uint8
type csWorkerPC uint8
type csMutant uint8
type csScenario uint8

const (
	csConcIdle csConcState = iota
	csConcSetup
	csConcMarking
	csConcMarkTerm
)

const (
	csSTWNone csSTWKind = iota
	csSTWGC1
	csSTWGC2
	csSTWNonGC
)

const (
	csWIdle csWorkerPC = iota
	csWDedEnter
	csWScanActive
	csWScanCleanup
	csWDedExit
	csWPostScanPark
	csWParkedClean
	csWParkedInLoop
	csWParkedHoldWorkersActive
	csWParkedHoldBgWorkers
)

const (
	csMutantNone csMutant = iota
	csMutantSkipReleaseEmptyCurBufBeforeSTW
	csMutantSTWCheckWhileHoldingWorkersActive
	csMutantSTWCheckWhileHoldingBgWorkers
	csMutantSetTermWantedOnSTWBreak
)

const (
	csScenBackToBackCyclesTrimSTW csScenario = iota
	csScenNonGCSTWWithPendingWB
)

type csWorker struct {
	pc        csWorkerPC
	curBuf    int8
	localBuf  int8
	hitSTW    bool
	drained   bool
	wbGrey    bool
	dedicated bool
}

type csSTWState struct {
	concState       csConcState
	cycleSeq        uint8
	stwReq          bool
	stwActive       bool
	stwKind         csSTWKind
	nonGCSTWCount   uint8
	newSpanOverflow bool
	termWanted      bool
	workersActive   int8
	bgWorkers       int8
	workFullCnt     int8
	childSpawnLeft  uint8

	bufMapped    [csNumBufs]bool
	bufCount     [csNumBufs]int8
	bufFreeCnt   [csNumBufs]uint8
	bufFullCnt   [csNumBufs]uint8
	uafBuf       int8
	underflowBuf int8
	w            [csNumWorkers]csWorker
}

func (s csSTWState) isDone(scen csScenario) bool {
	if s.concState != csConcIdle || s.stwReq || s.stwActive {
		return false
	}
	wantSeq := uint8(csMaxCycles)
	if scen == csScenNonGCSTWWithPendingWB {
		wantSeq = 1
	}
	return s.cycleSeq == wantSeq && s.w[0].pc == csWIdle && s.w[1].pc == csWIdle
}

func (s csSTWState) isStoppedForSTW(wi int) bool {
	switch s.w[wi].pc {
	case csWIdle, csWParkedClean, csWParkedInLoop, csWParkedHoldWorkersActive, csWParkedHoldBgWorkers:
		return true
	}
	return false
}

func (s csSTWState) checkInvariants(scen csScenario) string {
	if s.uafBuf != csNoBuf {
		return fmt.Sprintf("Invariant 1 (UAF): accessed unmapped Buf%d (mapped=%v)", s.uafBuf, s.bufMapped)
	}
	if s.underflowBuf != csNoBuf {
		return fmt.Sprintf("Invariant 1 (Count Underflow): Buf%d count underflowed (%v)", s.underflowBuf, s.bufCount)
	}
	for b := range csNumBufs {
		if s.bufCount[b] < 0 {
			return fmt.Sprintf("Invariant 1 (Count Underflow): Buf%d count=%d", b, s.bufCount[b])
		}
		if s.bufFreeCnt[b] > 1 {
			return fmt.Sprintf("Invariant 1 (Double-Push Free): Buf%d mult=%d", b, s.bufFreeCnt[b])
		}
		if s.bufFullCnt[b] > 1 {
			return fmt.Sprintf("Invariant 1 (Double-Push Full): Buf%d mult=%d", b, s.bufFullCnt[b])
		}
		owners := int(s.bufFreeCnt[b]) + int(s.bufFullCnt[b])
		for wi := range csNumWorkers {
			if s.w[wi].curBuf == int8(b) {
				owners++
			}
			if s.w[wi].localBuf == int8(b) {
				owners++
			}
		}
		if s.bufMapped[b] && owners > 1 {
			return fmt.Sprintf("Invariant 1 (Aliasing): Buf%d owners=%d (free=%d full=%d w0=%+v w1=%+v)",
				b, owners, s.bufFreeCnt[b], s.bufFullCnt[b], s.w[0], s.w[1])
		}
		if !s.bufMapped[b] && owners > 0 {
			return fmt.Sprintf("Invariant 1 (Dangling Unmapped Ref): Buf%d owners=%d (w0=%+v w1=%+v)", b, owners, s.w[0], s.w[1])
		}
	}
	if s.workersActive < 0 {
		return fmt.Sprintf("Invariant 2 (WorkersActive Underflow): gcConcWorkersActive=%d (seq=%d)", s.workersActive, s.cycleSeq)
	}
	if s.bgWorkers < 0 {
		return fmt.Sprintf("Invariant 2 (BgWorkers Underflow): gcConcBgWorkers=%d (seq=%d)", s.bgWorkers, s.cycleSeq)
	}
	if scen == csScenNonGCSTWWithPendingWB && s.w[0].wbGrey && (s.termWanted || s.concState == csConcMarkTerm) {
		return fmt.Sprintf("Invariant 3 (Premature Mark Termination): termWanted=%v state=%d with W0 wbGrey (w0=%+v)",
			s.termWanted, s.concState, s.w[0])
	}
	return ""
}

func csPutEmpty(s *csSTWState, b int8) {
	if b == csNoBuf {
		return
	}
	if !s.bufMapped[b] {
		s.uafBuf = b
		return
	}
	s.bufCount[b] = 0
	s.bufFreeCnt[b]++
}

func csPushFull(s *csSTWState, b int8) {
	if b == csNoBuf {
		return
	}
	if !s.bufMapped[b] {
		s.uafBuf = b
		return
	}
	if s.bufCount[b] <= 0 {
		csPutEmpty(s, b)
		return
	}
	s.bufFullCnt[b]++
	s.workFullCnt++
}

func csFlushLocal(s *csSTWState, wi int) {
	b := s.w[wi].localBuf
	if b == csNoBuf {
		return
	}
	s.w[wi].localBuf = csNoBuf
	if !s.bufMapped[b] {
		s.uafBuf = b
		return
	}
	if s.bufCount[b] > 0 {
		csPushFull(s, b)
	} else {
		csPutEmpty(s, b)
	}
}

func csPopFree(s *csSTWState) int8 {
	for b := int8(0); b < csNumBufs; b++ {
		if s.bufFreeCnt[b] > 0 {
			s.bufFreeCnt[b]--
			if !s.bufMapped[b] {
				s.uafBuf = b
				return csNoBuf
			}
			s.bufCount[b] = 0
			return b
		}
	}
	return csNoBuf
}

type csEdge struct {
	label string
	next  csSTWState
}

func csExecSTWBody(s csSTWState) csEdge {
	ns := s
	switch s.stwKind {
	case csSTWGC2:
		for b := int8(0); b < csNumBufs; b++ {
			for ns.bufFullCnt[b] > 0 {
				ns.bufFullCnt[b]--
				csPutEmpty(&ns, b)
			}
		}
		for wi := range csNumWorkers {
			if ns.w[wi].localBuf != csNoBuf {
				b := ns.w[wi].localBuf
				ns.w[wi].localBuf = csNoBuf
				csPutEmpty(&ns, b)
			}
		}
		ns.workFullCnt = 0
		hasExcess := false
		for b := csWarmBufs; b < csNumBufs; b++ {
			if ns.bufMapped[b] {
				hasExcess = true
			}
		}
		if hasExcess {
			for b := csWarmBufs; b < csNumBufs; b++ {
				ns.bufMapped[b], ns.bufCount[b], ns.bufFreeCnt[b], ns.bufFullCnt[b] = false, 0, 0, 0
			}
			for b := range csWarmBufs {
				ns.bufCount[b], ns.bufFullCnt[b], ns.bufFreeCnt[b] = 0, 0, 1
			}
		}
		ns.termWanted, ns.newSpanOverflow = false, false
		ns.cycleSeq++
		ns.concState = csConcIdle
		ns.stwActive, ns.stwReq, ns.stwKind = false, false, csSTWNone
		return csEdge{"STW2:drain_trimSlabs_startWorld", ns}

	case csSTWGC1:
		ns.workersActive, ns.bgWorkers, ns.termWanted = 0, 0, false
		for wi := range csNumWorkers {
			if ns.w[wi].localBuf != csNoBuf {
				b := ns.w[wi].localBuf
				ns.w[wi].localBuf = csNoBuf
				csPutEmpty(&ns, b)
			}
		}
		if b := csPopFree(&ns); b != csNoBuf {
			ns.bufCount[b] = 1
			csPushFull(&ns, b)
		}
		ns.concState = csConcMarking
		ns.stwActive, ns.stwReq, ns.stwKind = false, false, csSTWNone
		return csEdge{"STW1:resetCounters_seed_startWorld", ns}

	default:
		ns.stwActive, ns.stwReq, ns.stwKind = false, false, csSTWNone
		return csEdge{"NonGCSTW:startWorld", ns}
	}
}

func csNextStates(s csSTWState, scen csScenario, mut csMutant) []csEdge {
	var out []csEdge
	add := func(label string, ns csSTWState) { out = append(out, csEdge{label, ns}) }

	if s.stwActive {
		return []csEdge{csExecSTWBody(s)}
	}

	// Coordinator transitions.
	canTerm := s.termWanted || (scen == csScenBackToBackCyclesTrimSTW && s.workersActive == 0)
	if !s.stwReq && s.concState == csConcMarking && s.workFullCnt == 0 && canTerm {
		ns := s
		ns.concState, ns.stwReq, ns.stwKind = csConcMarkTerm, true, csSTWGC2
		add("Coord:tryMarkTerm->reqSTW2", ns)
	}
	if scen == csScenNonGCSTWWithPendingWB && !s.stwReq && s.concState == csConcMarking &&
		s.workFullCnt == 0 && s.workersActive == 0 && s.w[0].pc == csWIdle && s.w[0].localBuf == csNoBuf && !s.w[0].wbGrey {
		ns := s
		ns.concState, ns.stwReq, ns.stwKind = csConcMarkTerm, true, csSTWGC2
		add("W0:idleMarkTerm->reqSTW2", ns)
	}
	if scen == csScenNonGCSTWWithPendingWB && !s.stwReq && s.concState == csConcMarking && s.nonGCSTWCount == 0 {
		ns := s
		ns.stwReq, ns.stwKind, ns.nonGCSTWCount = true, csSTWNonGC, 1
		add("Coord:reqNonGCSTW", ns)
	}
	if scen == csScenBackToBackCyclesTrimSTW && s.concState == csConcMarking &&
		s.newSpanOverflow && !s.termWanted && !s.stwReq && s.workFullCnt == 0 {
		ns := s
		ns.termWanted = true
		add("Mut:newSpanOverflow->setTermWanted", ns)
	}
	if scen == csScenBackToBackCyclesTrimSTW && !s.stwReq && s.concState == csConcIdle && s.cycleSeq < csMaxCycles {
		ns := s
		ns.concState, ns.stwReq, ns.stwKind = csConcSetup, true, csSTWGC1
		add("Coord:startNextCycle->reqSTW1", ns)
	}
	if s.stwReq && s.isStoppedForSTW(0) && s.isStoppedForSTW(1) {
		ns := s
		ns.stwActive = true
		add("Coord:stopTheWorldComplete", ns)
	}

	// Worker transitions (W0 = dedicated, W1 = idle/assist).
	for wi := range csNumWorkers {
		if scen == csScenNonGCSTWWithPendingWB && wi == 1 {
			continue
		}
		w := s.w[wi]
		switch w.pc {
		case csWIdle:
			if s.concState != csConcMarking || s.stwReq || (s.workFullCnt == 0 && w.localBuf == csNoBuf && !w.wbGrey) {
				continue
			}
			if wi == 0 {
				if s.bgWorkers < 1 {
					ns := s
					ns.bgWorkers++
					ns.w[wi].dedicated, ns.w[wi].pc = true, csWDedEnter
					add("W0:dedClaimBgWorker", ns)
				}
			} else {
				ns := s
				ns.workersActive++
				ns.w[wi].pc, ns.w[wi].hitSTW, ns.w[wi].drained = csWScanActive, false, false
				add("W1:enterScanSlice", ns)
			}

		case csWDedEnter:
			ns := s
			if s.concState != csConcMarking || s.stwReq {
				ns.w[wi].hitSTW = s.stwReq
				if ns.w[wi].hitSTW {
					csFlushLocal(&ns, wi)
				}
				ns.w[wi].pc = csWDedExit
				add("W0:scanEntryAbort->dedExit", ns)
			} else {
				ns.workersActive++
				ns.w[wi].pc, ns.w[wi].hitSTW, ns.w[wi].drained = csWScanActive, false, false
				add("W0:enterScanSlice", ns)
			}

		case csWScanActive:
			if s.stwReq {
				ns := s
				switch mut {
				case csMutantSkipReleaseEmptyCurBufBeforeSTW:
					if ns.w[wi].curBuf != csNoBuf && ns.bufCount[ns.w[wi].curBuf] > 0 {
						csPushFull(&ns, ns.w[wi].curBuf)
						ns.w[wi].curBuf = csNoBuf
					}
					ns.w[wi].pc = csWParkedInLoop
					add(fmt.Sprintf("W%d:mutantSkipEmptyCurBuf->parkSTW", wi), ns)
				case csMutantSTWCheckWhileHoldingWorkersActive:
					if ns.w[wi].curBuf != csNoBuf {
						if ns.bufCount[ns.w[wi].curBuf] > 0 {
							csPushFull(&ns, ns.w[wi].curBuf)
						} else {
							csPutEmpty(&ns, ns.w[wi].curBuf)
						}
						ns.w[wi].curBuf = csNoBuf
					}
					csFlushLocal(&ns, wi)
					ns.w[wi].hitSTW, ns.w[wi].drained, ns.w[wi].pc = true, false, csWParkedHoldWorkersActive
					add(fmt.Sprintf("W%d:mutantHoldWorkersActive->parkSTW", wi), ns)
				default:
					ns.w[wi].hitSTW, ns.w[wi].pc = true, csWScanCleanup
					add(fmt.Sprintf("W%d:hitSTW->breakToCleanup", wi), ns)
				}
				continue
			}
			if s.concState != csConcMarking {
				ns := s
				ns.w[wi].hitSTW, ns.w[wi].pc = true, csWScanCleanup
				add(fmt.Sprintf("W%d:stateNotMarking->breakToCleanup", wi), ns)
				continue
			}
			if w.curBuf == csNoBuf || (s.bufMapped[w.curBuf] && s.bufCount[w.curBuf] == 0) {
				if w.curBuf != csNoBuf {
					ns := s
					csPutEmpty(&ns, ns.w[wi].curBuf)
					ns.w[wi].curBuf = csNoBuf
					add(fmt.Sprintf("W%d:putEmptyCurBuf", wi), ns)
					continue
				}
				if w.localBuf != csNoBuf {
					ns := s
					ns.w[wi].curBuf, ns.w[wi].localBuf = ns.w[wi].localBuf, csNoBuf
					add(fmt.Sprintf("W%d:takeLocalBuf", wi), ns)
					continue
				}
				popped := false
				for b := int8(0); b < csNumBufs; b++ {
					if s.bufFullCnt[b] > 0 {
						popped = true
						ns := s
						ns.bufFullCnt[b]--
						ns.workFullCnt--
						if !ns.bufMapped[b] {
							ns.uafBuf = b
						}
						ns.w[wi].curBuf = b
						add(fmt.Sprintf("W%d:popGlobal(Buf%d)", wi, b), ns)
					}
				}
				if popped {
					continue
				}
				if w.wbGrey {
					ns := s
					ns.w[wi].wbGrey = false
					if fb := csPopFree(&ns); fb != csNoBuf {
						ns.bufCount[fb] = 1
						ns.w[wi].curBuf = fb
					}
					add(fmt.Sprintf("W%d:flushWB->curBuf", wi), ns)
					continue
				}
				ns := s
				ns.w[wi].drained, ns.w[wi].pc = true, csWScanCleanup
				add(fmt.Sprintf("W%d:drained->cleanup", wi), ns)
				continue
			}

			b := w.curBuf
			ns := s
			if !ns.bufMapped[b] {
				ns.uafBuf = b
				add(fmt.Sprintf("W%d:scanUnmapped(Buf%d)", wi, b), ns)
				continue
			}
			if ns.bufCount[b] <= 0 {
				ns.underflowBuf = b
				ns.bufCount[b]--
				add(fmt.Sprintf("W%d:scanUnderflow(Buf%d)", wi, b), ns)
				continue
			}
			ns.bufCount[b]--
			add(fmt.Sprintf("W%d:scanOne(Buf%d,rem=%d)", wi, b, ns.bufCount[b]), ns)
			if s.childSpawnLeft > 0 && w.localBuf == csNoBuf {
				ns2 := ns
				if lb := csPopFree(&ns2); lb != csNoBuf {
					ns2.bufCount[lb] = 1
					ns2.w[wi].localBuf = lb
					ns2.childSpawnLeft--
					add(fmt.Sprintf("W%d:scanOne+pushLocal(Buf%d)", wi, lb), ns2)
				}
			}

		case csWScanCleanup:
			ns := s
			if ns.w[wi].curBuf != csNoBuf {
				cb := ns.w[wi].curBuf
				ns.w[wi].curBuf = csNoBuf
				if !ns.bufMapped[cb] {
					ns.uafBuf = cb
				} else if ns.bufCount[cb] > 0 {
					csPushFull(&ns, cb)
					ns.w[wi].drained = false
				} else {
					csPutEmpty(&ns, cb)
				}
			}
			if ns.w[wi].hitSTW {
				csFlushLocal(&ns, wi)
				if mut != csMutantSetTermWantedOnSTWBreak {
					ns.w[wi].drained = false
				} else if !ns.w[wi].drained && ns.w[wi].localBuf == csNoBuf && ns.workFullCnt == 0 {
					ns.w[wi].drained = true
				}
			} else {
				if ns.w[wi].localBuf != csNoBuf {
					lb := ns.w[wi].localBuf
					if ns.bufMapped[lb] && ns.bufCount[lb] > 0 && (ns.w[wi].drained || ns.workFullCnt == 0) {
						ns.w[wi].localBuf = csNoBuf
						csPushFull(&ns, lb)
						ns.w[wi].drained = false
					}
				}
				if !ns.w[wi].drained && ns.w[wi].localBuf == csNoBuf && ns.workFullCnt == 0 {
					ns.w[wi].drained = true
				}
			}
			ns.workersActive--
			allowTerm := !ns.w[wi].hitSTW || mut == csMutantSetTermWantedOnSTWBreak
			if allowTerm && ns.w[wi].drained && ns.workersActive == 0 && ns.workFullCnt == 0 && ns.concState == csConcMarking {
				ns.termWanted = true
			}
			switch {
			case mut == csMutantSTWCheckWhileHoldingBgWorkers && ns.w[wi].hitSTW && ns.w[wi].dedicated:
				ns.w[wi].pc = csWParkedHoldBgWorkers
				add(fmt.Sprintf("W%d:cleanup->mutantParkHoldingBgWorkers", wi), ns)
			case ns.w[wi].dedicated:
				ns.w[wi].pc = csWDedExit
				add(fmt.Sprintf("W%d:cleanup->dedExit", wi), ns)
			case ns.w[wi].hitSTW:
				ns.w[wi].pc = csWPostScanPark
				add(fmt.Sprintf("W%d:cleanup->postScanPark", wi), ns)
			default:
				ns.w[wi].pc, ns.w[wi].hitSTW, ns.w[wi].drained = csWIdle, false, false
				add(fmt.Sprintf("W%d:cleanup->idle", wi), ns)
			}

		case csWDedExit:
			ns := s
			ns.bgWorkers--
			ns.w[wi].dedicated = false
			if ns.w[wi].hitSTW {
				ns.w[wi].pc = csWPostScanPark
				add("W0:decBgWorkers->postScanPark", ns)
			} else {
				ns.w[wi].pc, ns.w[wi].drained = csWIdle, false
				add("W0:decBgWorkers->idle", ns)
			}

		case csWPostScanPark:
			ns := s
			if ns.stwReq {
				ns.w[wi].pc = csWParkedClean
				add(fmt.Sprintf("W%d:parkCleanSTW", wi), ns)
			} else {
				ns.w[wi].pc, ns.w[wi].hitSTW, ns.w[wi].drained = csWIdle, false, false
				add(fmt.Sprintf("W%d:stwCleared->idle", wi), ns)
			}

		case csWParkedClean, csWParkedInLoop, csWParkedHoldWorkersActive, csWParkedHoldBgWorkers:
			if s.stwReq {
				continue
			}
			ns := s
			switch w.pc {
			case csWParkedClean:
				ns.w[wi].pc, ns.w[wi].hitSTW, ns.w[wi].drained = csWIdle, false, false
				add(fmt.Sprintf("W%d:wakeClean->idle", wi), ns)
			case csWParkedInLoop:
				if ns.concState != csConcMarking {
					ns.w[wi].pc = csWScanCleanup
					add(fmt.Sprintf("W%d:mutantWake->cleanupStaleCurBuf", wi), ns)
				} else {
					ns.w[wi].pc = csWScanActive
					add(fmt.Sprintf("W%d:mutantWake->loopStaleCurBuf", wi), ns)
				}
			case csWParkedHoldWorkersActive:
				ns.workersActive--
				if ns.w[wi].dedicated {
					ns.w[wi].pc = csWDedExit
				} else {
					ns.w[wi].pc, ns.w[wi].hitSTW = csWIdle, false
				}
				add(fmt.Sprintf("W%d:mutantWake->decStaleWorkersActive", wi), ns)
			case csWParkedHoldBgWorkers:
				ns.w[wi].hitSTW, ns.w[wi].pc = false, csWDedExit
				add(fmt.Sprintf("W%d:mutantWake->decStaleBgWorkers", wi), ns)
			}
		}
	}
	return out
}

func exploreCSSTWBFS(init csSTWState, scen csScenario, mut csMutant) (states int, viol string, trace []string) {
	type parentRec struct {
		prev  csSTWState
		label string
		has   bool
	}
	visited := map[csSTWState]parentRec{init: {}}
	queue := []csSTWState{init}
	revAdj := make(map[csSTWState][]csSTWState)
	var terminals []csSTWState

	traceOf := func(st csSTWState) []string {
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
		if v := cur.checkInvariants(scen); v != "" {
			return len(visited), v, traceOf(cur)
		}
		if cur.isDone(scen) {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range csNextStates(cur, scen, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = parentRec{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[csSTWState]bool, len(visited))
	rqueue := append([]csSTWState(nil), terminals...)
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
			return len(visited), "Invariant 4 (Deadlock): reachable state cannot reach Done", traceOf(st)
		}
	}
	return len(visited), "", nil
}

// TestFormalGCConcScanSTWWorkBufModel exhaustively verifies concurrent mark
// scanner workbuf ownership, gcWorkTrimSlabsSTW slab reclamation, cross-cycle
// gcConcWorkersActive / gcConcBgWorkers accounting, and non-GC STW break
// handling across all reachable interleavings, and proves all negative mutants
// are caught RED from real state invariants.
func TestFormalGCConcScanSTWWorkBufModel(t *testing.T) {
	noW := [csNumWorkers]csWorker{{curBuf: csNoBuf, localBuf: csNoBuf}, {curBuf: csNoBuf, localBuf: csNoBuf}}
	initExcessAndWarm := csSTWState{
		concState: csConcMarking, newSpanOverflow: true, workFullCnt: 2, childSpawnLeft: 1,
		bufMapped: [csNumBufs]bool{true, true, true}, bufCount: [csNumBufs]int8{1, 0, 1},
		bufFreeCnt: [csNumBufs]uint8{0, 1, 0}, bufFullCnt: [csNumBufs]uint8{1, 0, 1},
		uafBuf: csNoBuf, underflowBuf: csNoBuf, w: noW,
	}
	initWarmOnlyActive := csSTWState{
		concState: csConcMarking, newSpanOverflow: true, workFullCnt: 1,
		bufMapped: [csNumBufs]bool{true, true, true}, bufCount: [csNumBufs]int8{1, 0, 0},
		bufFreeCnt: [csNumBufs]uint8{0, 1, 1}, bufFullCnt: [csNumBufs]uint8{1, 0, 0},
		uafBuf: csNoBuf, underflowBuf: csNoBuf, w: noW,
	}
	initNonGCSTW := csSTWState{
		concState: csConcMarking, workFullCnt: 1,
		bufMapped: [csNumBufs]bool{true, true, false}, bufCount: [csNumBufs]int8{1, 0, 0},
		bufFreeCnt: [csNumBufs]uint8{0, 1, 0}, bufFullCnt: [csNumBufs]uint8{1, 0, 0},
		uafBuf: csNoBuf, underflowBuf: csNoBuf,
		w: [csNumWorkers]csWorker{{curBuf: csNoBuf, localBuf: csNoBuf, wbGrey: true}, {curBuf: csNoBuf, localBuf: csNoBuf}},
	}

	totalClean := 0
	for _, tc := range []struct {
		name string
		scen csScenario
		init csSTWState
	}{
		{"Clean_BackToBackCyclesTrimSTW", csScenBackToBackCyclesTrimSTW, initExcessAndWarm},
		{"Clean_WarmSlabRebuildBackToBack", csScenBackToBackCyclesTrimSTW, initWarmOnlyActive},
		{"Clean_NonGCSTWWithPendingWB", csScenNonGCSTWWithPendingWB, initNonGCSTW},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, tr := exploreCSSTWBFS(tc.init, tc.scen, csMutantNone)
			totalClean += n
			if viol != "" {
				t.Fatalf("%s failed (%d states): %s\ntrace: %s", tc.name, n, viol, strings.Join(tr, " -> "))
			}
			t.Logf("%s PASSED: %d reachable states, 0 violations, 100%% Done-reachable", tc.name, n)
		})
	}
	t.Logf("Total clean states explored: %d (0 violations)", totalClean)

	mutants := []struct {
		name      string
		scen      csScenario
		init      csSTWState
		mut       csMutant
		wantMatch string
	}{
		{"Mutant_SkipReleaseEmptyCurBufBeforeSTW_ExcessSlabUAF", csScenBackToBackCyclesTrimSTW, initExcessAndWarm, csMutantSkipReleaseEmptyCurBufBeforeSTW, "Invariant 1 (Dangling Unmapped Ref)"},
		{"Mutant_SkipReleaseEmptyCurBufBeforeSTW_WarmSlabDoublePush", csScenBackToBackCyclesTrimSTW, initWarmOnlyActive, csMutantSkipReleaseEmptyCurBufBeforeSTW, "Invariant 1 (Aliasing)"},
		{"Mutant_STWCheckWhileHoldingWorkersActive", csScenBackToBackCyclesTrimSTW, initWarmOnlyActive, csMutantSTWCheckWhileHoldingWorkersActive, "Invariant 2 (WorkersActive Underflow)"},
		{"Mutant_STWCheckWhileHoldingBgWorkers", csScenBackToBackCyclesTrimSTW, initWarmOnlyActive, csMutantSTWCheckWhileHoldingBgWorkers, "Invariant 2 (BgWorkers Underflow)"},
		{"Mutant_SetTermWantedOnSTWBreak", csScenNonGCSTWWithPendingWB, initNonGCSTW, csMutantSetTermWantedOnSTWBreak, "Invariant 3 (Premature Mark Termination)"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, tr := exploreCSSTWBFS(tc.init, tc.scen, tc.mut)
			if viol == "" {
				t.Fatalf("mutant %s unexpectedly passed (%d states)", tc.name, n)
			}
			if !strings.Contains(viol, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want substring %q", tc.name, viol, tc.wantMatch)
			}
			t.Logf("CAUGHT %s (%d states): %s\n  counterexample (%d steps): %s",
				tc.name, n, viol, len(tr), strings.Join(tr, " -> "))
		})
	}
}
