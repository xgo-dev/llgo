// Exhaustive weak-memory (TSO / ARM64+rcpc store-buffer) BFS models proving
// Dekker StoreLoad ordering for:
//  1. pRunqPut (Release store to runqTail) + rtWakeP (fence before reading
//     rtRunningPMask and rtSpinningMs) vs worker rtStopSpinning +
//     rtReleasePIdle + fence + runqueue recheck.
//  2. rtPreemptEnterDispatch / rtPreemptResumeDispatch (SeqCst store to
//     preemptInStepG 0->1 + SeqCst load of rtSysmonParked) vs sysmon
//     rtSysmonParked=1 + fence + rtPreemptAnyInStepG 0 Hz park.
//
// Negative mutants reproducing the pre-fix relaxed loads before fence fail
// immediately with minimal weak-memory counterexample traces.
package coro_test

import (
	"strings"
	"testing"
)

// --- Sub-model A: pRunqPut + rtWakeP vs Worker Park (TSO / ARM64 store buffer) ---

type wakeDekkerMutant uint8

const (
	wakeDekkerFixed wakeDekkerMutant = iota
	wakeDekkerMutantRelaxedSpinBeforeFence
	wakeDekkerMutantRelaxedMaskBeforeFence
)

type wakeDekkerState struct {
	prodPC uint8 // 0=putTail, 1=preFenceCheck, 2=fence, 3=loadMask, 4=loadSpin, 5=wake, 6=done
	consPC uint8 // 0=stopSpin, 1=releaseP, 2=fence, 3=checkWork, 4=parked, 5=stoleWork

	// Main-memory visibility vs per-core store buffers (TSO / ARM64 Release-to-Relaxed).
	memTail     bool
	prodBufTail bool

	memSpin     bool
	consBufSpin bool // true when cons wrote spinning=0 but buffer not yet drained
	memRunP     bool
	consBufRunP bool // true when cons wrote runningP=0 but buffer not yet drained

	wakeSent bool
}

func exploreWakePDekkerWeakMem(mut wakeDekkerMutant) (states int, trace []string, deadlocked bool) {
	init := wakeDekkerState{
		memSpin: true, // consumer worker starts spinning while holding its P
		memRunP: true,
	}
	type pinfo struct {
		prev  wakeDekkerState
		label string
		has   bool
	}
	visited := map[wakeDekkerState]pinfo{init: {}}
	queue := []wakeDekkerState{init}
	revAdj := make(map[wakeDekkerState][]wakeDekkerState)
	var terminals []wakeDekkerState

	traceOf := func(st wakeDekkerState) []string {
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
		s := queue[head]
		if s.prodPC == 6 && s.consPC == 5 && !s.prodBufTail && !s.consBufSpin && !s.consBufRunP {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  wakeDekkerState
		}
		var edges []edge
		add := func(l string, ns wakeDekkerState) { edges = append(edges, edge{l, ns}) }

		// Asynchronous store-buffer drains (weak memory visibility).
		if s.prodBufTail {
			ns := s
			ns.prodBufTail = false
			ns.memTail = true
			add("MEM:drainProdBuf(runqTail=1)", ns)
		}
		if s.consBufSpin {
			ns := s
			ns.consBufSpin = false
			ns.memSpin = false
			add("MEM:drainConsBuf(rtSpinningMs=0)", ns)
		}
		if s.consBufRunP && !s.consBufSpin {
			// TSO/FIFO drain: stopSpin happened before releaseP.
			ns := s
			ns.consBufRunP = false
			ns.memRunP = false
			add("MEM:drainConsBuf(rtRunningPMask=idle)", ns)
		}

		// --- Producer M0: pRunqPut + rtWakeP ---
		switch s.prodPC {
		case 0:
			ns := s
			ns.prodBufTail = true // Release store buffered vs subsequent loads
			if mut == wakeDekkerFixed {
				ns.prodPC = 2
			} else {
				ns.prodPC = 1
			}
			add("M0:pRunqPut(storeRel_runqTail=1,buffered)", ns)
		case 1:
			// Old dev pre-fence relaxed early-return checks.
			if mut == wakeDekkerMutantRelaxedSpinBeforeFence {
				ns := s
				if s.memSpin {
					ns.prodPC = 6
					add("M0:mutantRelaxedLoad(rtSpinningMs==1)->earlyRet", ns)
				} else {
					ns.prodPC = 2
					add("M0:mutantRelaxedLoad(rtSpinningMs==0)->fence", ns)
				}
			} else if mut == wakeDekkerMutantRelaxedMaskBeforeFence {
				ns := s
				if s.memRunP {
					ns.prodPC = 6
					add("M0:mutantRelaxedLoad(rtRunningPMask==allBusy)->earlyRet", ns)
				} else {
					ns.prodPC = 2
					add("M0:mutantRelaxedLoad(rtRunningPMask==idle)->fence", ns)
				}
			}
		case 2:
			// Full Dekker fence drains producer store buffer before any load.
			ns := s
			if ns.prodBufTail {
				ns.prodBufTail = false
				ns.memTail = true
			}
			ns.prodPC = 3
			add("M0:rtWakeP_rtAtomicFence", ns)
		case 3:
			ns := s
			if s.memRunP {
				ns.prodPC = 6
				add("M0:rtWakeP_loadMask(allBusy)->ret", ns)
			} else {
				ns.prodPC = 4
				add("M0:rtWakeP_loadMask(hasIdleP)", ns)
			}
		case 4:
			ns := s
			if s.memSpin {
				ns.prodPC = 6
				add("M0:rtWakeP_loadSpin(spinning>0)->ret", ns)
			} else {
				ns.prodPC = 5
				add("M0:rtWakeP_loadSpin(spinning==0)", ns)
			}
		case 5:
			ns := s
			ns.wakeSent = true
			ns.prodPC = 6
			add("M0:rtWakeP_futexWake(M1)", ns)
		}

		// --- Consumer M1: rtStopSpinning + rtReleasePIdle + rtAtomicFence + recheck ---
		switch s.consPC {
		case 0:
			ns := s
			ns.consBufSpin = true
			ns.consPC = 1
			add("M1:rtStopSpinning(0,buffered)", ns)
		case 1:
			ns := s
			ns.consBufRunP = true
			ns.consPC = 2
			add("M1:rtReleasePIdle(idle,buffered)", ns)
		case 2:
			ns := s
			if ns.consBufSpin {
				ns.consBufSpin = false
				ns.memSpin = false
			}
			if ns.consBufRunP {
				ns.consBufRunP = false
				ns.memRunP = false
			}
			ns.consPC = 3
			add("M1:rtAtomicFence", ns)
		case 3:
			ns := s
			if s.memTail {
				ns.consPC = 5
				add("M1:recheckSawWork->stealAndRun", ns)
			} else {
				ns.consPC = 4
				add("M1:recheckEmpty->parkFutex", ns)
			}
		case 4:
			if s.wakeSent {
				ns := s
				ns.consPC = 5
				add("M1:wokenByWakeP->stealAndRun", ns)
			}
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[wakeDekkerState]bool, len(visited))
	rqueue := append([]wakeDekkerState(nil), terminals...)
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
			return len(visited), traceOf(st), true
		}
	}
	return len(visited), nil, false
}

// --- Sub-model B: preemptInStepG + rtSysmonWake vs Sysmon 0 Hz Park ---

type sysmonDekkerState struct {
	m0PC     uint8 // 0=storeInStepG, 1=loadParked, 2=wakeSysmon, 3=tightLoop, 4=done
	sysPC    uint8 // 0=setParked, 1=fence, 2=checkInStepG, 3=parked0Hz, 4=armPreempt, 5=done
	memInStp bool
	m0BufStp bool // buffered relaxed store of preemptInStepG=1 (mutant only)
	memPark  bool
	sysBufPk bool
	wakeSent bool
	preempt  bool
}

func exploreSysmonWakeDekkerWeakMem(relaxedMutant bool) (states int, trace []string, deadlocked bool) {
	init := sysmonDekkerState{}
	type pinfo struct {
		prev  sysmonDekkerState
		label string
		has   bool
	}
	visited := map[sysmonDekkerState]pinfo{init: {}}
	queue := []sysmonDekkerState{init}
	revAdj := make(map[sysmonDekkerState][]sysmonDekkerState)
	var terminals []sysmonDekkerState

	traceOf := func(st sysmonDekkerState) []string {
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
		s := queue[head]
		if s.m0PC == 4 && s.sysPC == 5 && !s.m0BufStp && !s.sysBufPk {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  sysmonDekkerState
		}
		var edges []edge
		add := func(l string, ns sysmonDekkerState) { edges = append(edges, edge{l, ns}) }

		if s.m0BufStp {
			ns := s
			ns.m0BufStp = false
			ns.memInStp = true
			add("MEM:drainM0Buf(preemptInStepG=1)", ns)
		}
		if s.sysBufPk {
			ns := s
			ns.sysBufPk = false
			ns.memPark = true
			add("MEM:drainSysBuf(rtSysmonParked=1)", ns)
		}

		// --- M0: rtPreemptEnterDispatch (0->1) + tight loop requiring preemption ---
		switch s.m0PC {
		case 0:
			ns := s
			if relaxedMutant {
				ns.m0BufStp = true // Relaxed store buffered relative to relaxed load
				ns.m0PC = 1
				add("M0:mutantStoreRelaxed(preemptInStepG=1,buffered)", ns)
			} else {
				// StoreSeq + LoadSeq (RCsc): drains buffer before reading rtSysmonParked.
				ns.memInStp = true
				ns.m0PC = 1
				add("M0:storeSeq(preemptInStepG=1)", ns)
			}
		case 1:
			ns := s
			if s.memPark {
				ns.m0PC = 2
				add("M0:loadParked(1)->rtSysmonWake", ns)
			} else {
				ns.m0PC = 3
				add("M0:loadParked(0)->enterTightLoop", ns)
			}
		case 2:
			ns := s
			ns.wakeSent = true
			ns.m0PC = 3
			add("M0:rtSysmonWake(futexWake)->enterTightLoop", ns)
		case 3:
			if s.preempt {
				ns := s
				ns.m0PC = 4
				add("M0:preempted->yieldToSibling->done", ns)
			}
		}

		// --- Sysmon: rtSysmonLoop 0 Hz park protocol ---
		switch s.sysPC {
		case 0:
			ns := s
			ns.sysBufPk = true
			ns.sysPC = 1
			add("Sysmon:storeSeq(rtSysmonParked=1)", ns)
		case 1:
			ns := s
			if ns.sysBufPk {
				ns.sysBufPk = false
				ns.memPark = true
			}
			ns.sysPC = 2
			add("Sysmon:rtAtomicFence", ns)
		case 2:
			ns := s
			if s.memInStp || s.wakeSent {
				ns.memPark = false
				ns.sysPC = 4
				add("Sysmon:recheckSawActive->stayAwake", ns)
			} else {
				ns.sysPC = 3
				add("Sysmon:recheckIdle->park0Hz", ns)
			}
		case 3:
			if s.wakeSent {
				ns := s
				ns.memPark = false
				ns.sysPC = 4
				add("Sysmon:futexWoken", ns)
			}
		case 4:
			ns := s
			ns.preempt = true
			ns.sysPC = 5
			add("Sysmon:armPreemptM0->done", ns)
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[sysmonDekkerState]bool, len(visited))
	rqueue := append([]sysmonDekkerState(nil), terminals...)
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
			return len(visited), traceOf(st), true
		}
	}
	return len(visited), nil, false
}

// TestFormalSchedDekkerWeakMem exhaustively verifies weak-memory StoreLoad
// Dekker ordering for rtWakeP and rtPreemptEnterDispatch/rtSysmonWake under
// TSO/ARM64 store buffers and proves all pre-fix relaxed mutants deadlock.
func TestFormalSchedDekkerWeakMem(t *testing.T) {
	t.Run("WakeP_FixedFenceBeforeMaskAndSpin", func(t *testing.T) {
		states, trace, dl := exploreWakePDekkerWeakMem(wakeDekkerFixed)
		if dl || states < 20 {
			t.Fatalf("fixed rtWakeP weak-memory model deadlocked (%d states)\ntrace: %s",
				states, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed rtWakeP weak-memory Dekker PASSED: %d states, 0 lost wakeups", states)
	})

	t.Run("WakeP_Mutant_OldDev_RelaxedSpinBeforeFence", func(t *testing.T) {
		states, trace, dl := exploreWakePDekkerWeakMem(wakeDekkerMutantRelaxedSpinBeforeFence)
		if !dl {
			t.Fatalf("expected relaxed rtSpinningMs-before-fence mutant to lose wakeup (%d states)", states)
		}
		t.Logf("Mutant caught (%d states, lost wakeup)\n  trace: %s", states, strings.Join(trace, " -> "))
	})

	t.Run("WakeP_Mutant_OldDev_RelaxedMaskBeforeFence", func(t *testing.T) {
		states, trace, dl := exploreWakePDekkerWeakMem(wakeDekkerMutantRelaxedMaskBeforeFence)
		if !dl {
			t.Fatalf("expected relaxed rtRunningPMask-before-fence mutant to lose wakeup (%d states)", states)
		}
		t.Logf("Mutant caught (%d states, lost wakeup)\n  trace: %s", states, strings.Join(trace, " -> "))
	})

	t.Run("SysmonWake_FixedSeqCstPreemptInStepG", func(t *testing.T) {
		states, trace, dl := exploreSysmonWakeDekkerWeakMem(false)
		if dl || states < 15 {
			t.Fatalf("fixed preemptInStepG/rtSysmonWake model deadlocked (%d states)\ntrace: %s",
				states, strings.Join(trace, " -> "))
		}
		t.Logf("Fixed preemptInStepG + rtSysmonWake weak-memory Dekker PASSED: %d states, 0 livelocks", states)
	})

	t.Run("SysmonWake_Mutant_OldDev_RelaxedStoreAndLoad", func(t *testing.T) {
		states, trace, dl := exploreSysmonWakeDekkerWeakMem(true)
		if !dl {
			t.Fatalf("expected relaxed preemptInStepG/rtSysmonParked mutant to livelock (%d states)", states)
		}
		t.Logf("Mutant caught (%d states, single-M preemption livelock)\n  trace: %s", states, strings.Join(trace, " -> "))
	})
}
