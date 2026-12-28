// Formal Verification: Exhaustive explicit-state BFS model for LLGo's
// concurrent mark scanner (gcConcScanSlice + gcWorkerRunDedicatedMark) across
// STW2 (gcWorkDrainAllToMarkStackSTW + gcWBDrainAllMsSTW + gcWorkTrimSlabsSTW),
// the split MarkTerm-claim -> STW2-request window, back-to-back Cycle 2 STW1
// (gcConcSetupMarkSTW), and mid-mark / mid-MarkTerm non-GC STW
// (GOMAXPROCS shrink / runtime.Stack).
//
// Model bounds & participants:
//   - 3 workbufs across 2 slabs: Buf0..Buf1 (warm slab, retained across STW2)
//     and Buf2 (excess slab, detached and unmapped by gcWorkTrimSlabsSTW).
//   - 2 concurrent mark workers always enabled in every scenario:
//     W0 (dedicated background worker holding gcConcBgWorkers +
//     gcConcWorkersActive) and W1 (idle/assist worker holding
//     gcConcWorkersActive).
//   - 1 STW coordinator executing cooperative gcStopTheWorld / gcStartTheWorld
//     for STW2, Cycle 2 STW1, and non-GC STW, with claiming csConcMarkTerm
//     modeled separately from requesting STW2 (gcSTWRequested = 1).
//   - Exact per-buffer ownership partition, grey-entry conservation across
//     cleanup + STW2 WB/workbuf drainage to sweep, and exact worker counter
//     equality at every STW stop and idle state.
package gc_test

import "fmt"

const (
	csNumBufs    = 3
	csWarmBufs   = 2
	csNoBuf      = int8(-1)
	csNoSetter   = int8(-1)
	csSpanSetter = int8(2)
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
	csMutantLeakEmptyCurBufOnCleanup
	csMutantDropNonEmptyCurBufOnCleanup
	csMutantSTWCheckWhileHoldingWorkersActive
	csMutantSTWCheckWhileHoldingBgWorkers
	csMutantLeakWorkersActiveOnExit
	csMutantSetTermWantedOnSTWBreak
	csMutantSkipSTW2WBDrain
)

const (
	csScenBackToBackCyclesTrimSTW csScenario = iota
	csScenNonGCSTWAndMarkTermOverlap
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
	nonGCSTWLeft    uint8
	newSpanOverflow bool
	termWanted      bool
	termSetter      int8
	workersActive   int8
	bgWorkers       int8
	workFullCnt     int8
	childSpawnLeft  uint8
	totalGreyRem    int8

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
	if scen == csScenNonGCSTWAndMarkTermOverlap {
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

func csExecSTWBody(s csSTWState, mut csMutant) csEdge {
	ns := s
	switch s.stwKind {
	case csSTWGC2:
		// gcWorkDrainAllToMarkStackSTW: drain global full buffers and per-M localBufs.
		for b := int8(0); b < csNumBufs; b++ {
			for ns.bufFullCnt[b] > 0 {
				ns.bufFullCnt[b]--
				ns.totalGreyRem -= ns.bufCount[b]
				csPutEmpty(&ns, b)
			}
		}
		for wi := range csNumWorkers {
			if ns.w[wi].localBuf != csNoBuf {
				b := ns.w[wi].localBuf
				ns.w[wi].localBuf = csNoBuf
				ns.totalGreyRem -= ns.bufCount[b]
				csPutEmpty(&ns, b)
			}
		}
		ns.workFullCnt = 0
		// gcWBDrainAllMsSTW: drain every M's private write-barrier buffer before sweep.
		if mut != csMutantSkipSTW2WBDrain {
			for wi := range csNumWorkers {
				if ns.w[wi].wbGrey {
					ns.w[wi].wbGrey = false
					ns.totalGreyRem--
				}
			}
		}
		// gcWorkTrimSlabsSTW: detach excess slabs and rebuild warm freelist.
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
		ns.termWanted, ns.termSetter, ns.newSpanOverflow = false, csNoSetter, false
		ns.cycleSeq++
		ns.concState = csConcIdle
		ns.stwActive, ns.stwReq, ns.stwKind = false, false, csSTWNone
		return csEdge{"STW2:drainWorkAndWB_sweep_trimSlabs_startWorld", ns}

	case csSTWGC1:
		ns.workersActive, ns.bgWorkers, ns.termWanted, ns.termSetter = 0, 0, false, csNoSetter
		for wi := range csNumWorkers {
			if ns.w[wi].localBuf != csNoBuf {
				b := ns.w[wi].localBuf
				ns.w[wi].localBuf = csNoBuf
				csPutEmpty(&ns, b)
			}
		}
		if b := csPopFree(&ns); b != csNoBuf {
			ns.bufCount[b] = 1
			ns.totalGreyRem = 1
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
		return []csEdge{csExecSTWBody(s, mut)}
	}

	// --- Coordinator transitions ---

	// Mirrors gcConcTryMarkTerm L571-573: if gcConcTermWanted is set while
	// global full work is non-empty, clear gcConcTermWanted before continuing.
	if !s.stwReq && s.concState == csConcMarking && s.termWanted && s.workFullCnt > 0 {
		ns := s
		ns.termWanted, ns.termSetter = false, csNoSetter
		add("Coord:clearStaleTermWanted", ns)
	}
	// Split claiming csConcMarkTerm (gcConcTryMarkTerm CAS) from requesting STW2
	// (gcFinishConcurrentMarkSTW -> gcStopTheWorld), so workers and non-GC STWs
	// can observe concState == csConcMarkTerm while stwReq == false.
	if s.concState == csConcMarking && s.workFullCnt == 0 && (s.termWanted || s.workersActive == 0) {
		ns := s
		ns.concState = csConcMarkTerm
		add("Coord:claimMarkTerm", ns)
	}
	if !s.stwReq && s.concState == csConcMarkTerm {
		ns := s
		ns.stwReq, ns.stwKind = true, csSTWGC2
		add("Coord:markTermReqSTW2", ns)
	}

	// Non-GC STW (GOMAXPROCS shrink / runtime.Stack) may occur during Marking
	// OR in the MarkTerm -> STW2 interval before STW2 acquires gcInProgress.
	if s.nonGCSTWLeft > 0 && !s.stwReq && (s.concState == csConcMarking || s.concState == csConcMarkTerm) {
		ns := s
		ns.stwReq, ns.stwKind = true, csSTWNonGC
		ns.nonGCSTWLeft--
		add("Coord:reqNonGCSTW", ns)
	}

	if scen == csScenBackToBackCyclesTrimSTW && s.concState == csConcMarking &&
		s.newSpanOverflow && !s.termWanted && !s.stwReq && s.workFullCnt == 0 {
		ns := s
		ns.termWanted, ns.termSetter = true, csSpanSetter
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

	// --- Worker transitions (BOTH W0 and W1 always enabled) ---
	for wi := range csNumWorkers {
		w := s.w[wi]
		switch w.pc {
		case csWIdle:
			if s.concState != csConcMarking || s.stwReq || s.termWanted {
				continue
			}
			// Fast-empty check in gcConcScanSlice (L214-231): an idle worker with
			// empty local/wb queues may observe workFullCnt == 0 && workersActive == 0
			// and legally set gcConcTermWanted = 1 even while another M holds wbGrey
			// (STW2's gcWBDrainAllMsSTW drains all per-M WB buffers before sweep).
			if s.workFullCnt == 0 && w.localBuf == csNoBuf && !w.wbGrey {
				if wi == 1 && !s.termWanted && s.workersActive == 0 {
					ns := s
					ns.termWanted, ns.termSetter = true, int8(wi)
					add("W1:fastEmpty->setTermWanted", ns)
				}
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
					// Isolates Bug A: releases non-empty curBuf, flushes localBuf,
					// and decrements worker counters cleanly, ONLY failing to
					// release curBuf when curBuf.count == 0 across gcSTWCheck().
					if ns.w[wi].curBuf != csNoBuf && ns.bufCount[ns.w[wi].curBuf] > 0 {
						csPushFull(&ns, ns.w[wi].curBuf)
						ns.w[wi].curBuf = csNoBuf
					}
					csFlushLocal(&ns, wi)
					ns.workersActive--
					if ns.w[wi].dedicated {
						ns.bgWorkers--
						ns.w[wi].dedicated = false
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
			// Mirrors gcConcScanSlice L251: when MarkTerm is claimed before STW2
			// raises gcSTWRequested, break with hitSTW = false.
			if s.concState != csConcMarking {
				ns := s
				ns.w[wi].hitSTW, ns.w[wi].pc = false, csWScanCleanup
				add(fmt.Sprintf("W%d:stateNotMarkingNoSTW->breakToCleanup", wi), ns)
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
			ns.totalGreyRem--
			add(fmt.Sprintf("W%d:scanOne(Buf%d,rem=%d)", wi, b, ns.bufCount[b]), ns)
			// Legal non-STW early slice exit (done/maxBytes/maxObjs/yield,
			// hitSTW=false): mirrors gc_mark_concurrent.go L237-238, L322-334
			// where a worker may set gcConcTermWanted=1 even if it still owns
			// wbGrey (STW2's gcWBDrainAllMsSTW drains all per-M WB buffers).
			if scen == csScenNonGCSTWAndMarkTermOverlap && ns.bufCount[b] == 0 {
				nsExit := ns
				nsExit.w[wi].hitSTW = false
				nsExit.w[wi].drained = false
				nsExit.w[wi].pc = csWScanCleanup
				add(fmt.Sprintf("W%d:earlySliceExit->cleanup", wi), nsExit)
			}
			if s.childSpawnLeft > 0 && w.localBuf == csNoBuf {
				ns2 := ns
				if lb := csPopFree(&ns2); lb != csNoBuf {
					ns2.bufCount[lb] = 1
					ns2.totalGreyRem++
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
					if mut == csMutantDropNonEmptyCurBufOnCleanup {
						csPutEmpty(&ns, cb)
					} else {
						csPushFull(&ns, cb)
					}
					ns.w[wi].drained = false
				} else if mut != csMutantLeakEmptyCurBufOnCleanup {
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
			if mut != csMutantLeakWorkersActiveOnExit {
				ns.workersActive--
			}
			allowTerm := !ns.w[wi].hitSTW || mut == csMutantSetTermWantedOnSTWBreak
			if allowTerm && ns.w[wi].drained && ns.workersActive == 0 && ns.workFullCnt == 0 && ns.concState == csConcMarking {
				ns.termWanted, ns.termSetter = true, int8(wi)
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
				ns.workersActive++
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
