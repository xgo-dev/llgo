package coro_test

import "fmt"

// --- Model B: DWARF Itanium 2-Phase Exception Isolation & Outer cbUnwindRoot ---

const (
	exClassNone uint8 = 0
	exClassGo   uint8 = 1 // "LLGOGOEH"
	exClassCpp  uint8 = 2 // "GNUCC++\0" / "CLNGC++\0"
)

type ehIsolationState struct {
	phase          uint8 // 0=raise, 1=searchPhase, 2=cleanupPhase, 3=done
	frameIdx       int8  // 2=GoBody(defer recover), 1=GoWrapper(cleanup), 0=CppTryCatch
	exClass        uint8
	goHasRecover   bool
	hasOuterGoRoot bool // outer saved cbSavedFrame.unwindRoot != nil
	cbUnwindRoot   bool // current mp.cbUnwindRoot != nil
	handlerFrame   int8
	shadowDepth    uint8
	cState         uint8
	activePanic    uint8
	caughtByGo     bool
	caughtByCpp    bool
	abortedClean   bool
	rawToC         bool
}

func exploreDwarfEHIsolationModel(mut cgoInteropMutant, exClass uint8, goRecovers, hasOuterRoot bool) (states int, viol string, trace []string) {
	init := ehIsolationState{
		phase: 0, frameIdx: 2, exClass: exClass, goHasRecover: goRecovers,
		hasOuterGoRoot: hasOuterRoot, handlerFrame: -1, shadowDepth: 2, cState: modCStateGo,
	}

	type pinfo struct {
		prev  ehIsolationState
		label string
		has   bool
	}
	visited := map[ehIsolationState]pinfo{init: {}}
	queue := []ehIsolationState{init}
	var terminals []ehIsolationState

	traceOf := func(st ehIsolationState) []string {
		var rev []string
		for cur := st; ; {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]

		if s.activePanic == exClassCpp {
			return len(visited), "EH ISOLATION VIOLATION: foreign C++ exception installed into Go gActivePanic", traceOf(s)
		}
		if s.exClass == exClassCpp && s.caughtByGo {
			return len(visited), "EH ISOLATION VIOLATION: foreign C++ exception erroneously swallowed by Go recover()", traceOf(s)
		}
		if s.rawToC {
			return len(visited), "C-BOUNDARY VIOLATION: uncaught Go panic unwound raw across outermost C frame", traceOf(s)
		}
		if s.phase == 3 {
			if s.exClass == exClassCpp {
				if !s.caughtByCpp || s.shadowDepth != 0 || s.cState != modCStateIdle {
					return len(visited), fmt.Sprintf("EH ISOLATION VIOLATION: caughtByCpp=%v shadow=%d cState=%d",
						s.caughtByCpp, s.shadowDepth, s.cState), traceOf(s)
				}
				if s.hasOuterGoRoot && !s.cbUnwindRoot {
					return len(visited), "OUTER UNWIND ROOT DROPPED: foreign C++ unwind zeroed saved outer cbUnwindRoot", traceOf(s)
				}
			} else if s.exClass == exClassGo {
				if s.goHasRecover && !s.caughtByGo {
					return len(visited), "GO PANIC LOST: expected Go recover() to catch Go panic", traceOf(s)
				}
				if !s.goHasRecover && !s.abortedClean {
					return len(visited), "UNCAUGHT GO PANIC NOT CONTAINED at outermost C boundary", traceOf(s)
				}
			}
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  ehIsolationState
		}
		var edges []edge
		add := func(l string, ns ehIsolationState) { edges = append(edges, edge{l, ns}) }

		switch s.phase {
		case 0:
			ns := s
			if s.exClass == exClassGo {
				ns.phase = 2
				add("Go:gopanic(_Unwind_ForcedUnwind)", ns)
			} else {
				ns.phase = 1
				add("Cpp:__cxa_throw(_Unwind_RaiseException)", ns)
			}
		case 1:
			switch s.frameIdx {
			case 2:
				ns := s
				if mut == cgoMutantCatchForeignCppEx {
					ns.handlerFrame, ns.phase, ns.frameIdx = 2, 2, 2
					add("MUTANT:GoPersonalityClaimsForeignCppEx", ns)
				} else {
					ns.frameIdx = 1
					add("Phase1:GoBody->URC_CONTINUE_UNWIND(foreign)", ns)
				}
			case 1:
				ns := s
				ns.frameIdx = 0
				add("Phase1:GoWrapper(cleanup)->URC_CONTINUE_UNWIND", ns)
			case 0:
				ns := s
				ns.handlerFrame, ns.phase, ns.frameIdx = 0, 2, 2
				add("Phase1:CppTryCatch->URC_HANDLER_FOUND", ns)
			}
		case 2:
			switch s.frameIdx {
			case 2:
				ns := s
				if s.exClass == exClassGo {
					ns.activePanic = exClassGo
					if s.goHasRecover {
						ns.caughtByGo, ns.activePanic, ns.shadowDepth, ns.cState, ns.phase = true, exClassNone, 0, modCStateIdle, 3
						add("Phase2:GoBody->recover(GoPanic)", ns)
					} else {
						ns.activePanic = exClassNone
						ns.shadowDepth--
						ns.frameIdx = 1
						add("Phase2:GoBody->unrecovered->gcPop+_Unwind_Resume", ns)
					}
				} else if mut == cgoMutantCatchForeignCppEx {
					ns.activePanic, ns.caughtByGo, ns.phase = exClassCpp, true, 3
					add("MUTANT:GoDeferSwallowsCppEx", ns)
				} else {
					ns.activePanic = exClassNone
					ns.shadowDepth--
					ns.frameIdx = 1
					add("Phase2:GoBody->foreignCleanup(recover=nil,gcPop)+_Unwind_Resume", ns)
				}
			case 1:
				ns := s
				ns.shadowDepth--
				if s.exClass == exClassGo {
					if mut == cgoMutantRawUnwindGoPanicToC {
						ns.cState, ns.frameIdx = modCStateIdle, 0
						add("MUTANT:WrapperResumesUncaughtGoPanicIntoC", ns)
					} else {
						ns.abortedClean, ns.cState, ns.phase = true, modCStateIdle, 3
						add("Phase2:GoWrapper->cgocallbackUnwind(abortClean)", ns)
					}
				} else {
					if mut == cgoMutantForeignUnwindDropsOuterRoot {
						ns.cbUnwindRoot = false
					} else {
						ns.cbUnwindRoot = s.hasOuterGoRoot
					}
					ns.cState, ns.frameIdx = modCStateIdle, 0
					add("Phase2:GoWrapper->cgocallbackUnwind(foreign,restoreOuterRoot)+_Unwind_Resume", ns)
				}
			case 0:
				ns := s
				if s.exClass == exClassCpp {
					ns.caughtByCpp, ns.phase = true, 3
					add("Phase2:CppCatch(intactCppException)", ns)
				} else {
					ns.rawToC, ns.phase = true, 3
					add("Phase2:BUG_GoPanicReachedCFrame", ns)
				}
			}
		}

		for _, e := range edges {
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	if len(terminals) == 0 {
		return len(visited), "DEADLOCK: EH model reached zero terminal states", nil
	}
	return len(visited), "", nil
}

// --- Model C: Single-M -> Multi-M Atomic Handoff (gcInProgress 0/1/2) ---

type multiMHandoffState struct {
	rtMultiM      bool
	rtSingleMainM bool
	gcInProgress  uint8 // 0=idle, 1=GC active, 2=gcExtEnableMultiM barrier
	gcPhase       uint8 // 0=off, 1=mark/sweep
	m0PC          uint8
	extPC         uint8
}

func exploreSingleToMultiMHandoffModel(mut cgoInteropMutant) (states int, viol string, trace []string) {
	init := multiMHandoffState{rtSingleMainM: true}

	type pinfo struct {
		prev  multiMHandoffState
		label string
		has   bool
	}
	visited := map[multiMHandoffState]pinfo{init: {}}
	queue := []multiMHandoffState{init}
	revAdj := make(map[multiMHandoffState][]multiMHandoffState)
	var terminals []multiMHandoffState

	traceOf := func(st multiMHandoffState) []string {
		var rev []string
		for cur := st; ; {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]

		if s.m0PC == 2 && s.extPC == 3 {
			return len(visited), "SINGLE-M GC RACE: external thread mutated heap concurrently with non-STW single-M GC", traceOf(s)
		}
		if s.m0PC == 2 && !s.rtSingleMainM {
			return len(visited), "SINGLE-M INVARIANT VIOLATION: rtSingleMainM cleared while single-M GC active", traceOf(s)
		}
		if s.m0PC == 4 && s.extPC == 4 && s.rtMultiM && !s.rtSingleMainM && s.gcInProgress == 0 {
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  multiMHandoffState
		}
		var edges []edge
		add := func(l string, ns multiMHandoffState) { edges = append(edges, edge{l, ns}) }

		switch s.m0PC {
		case 0:
			if mut == cgoMutantSingleMToMultiMTOCTOU {
				if !s.rtMultiM {
					ns := s
					ns.m0PC = 1
					add("M0:observe(rtMultiM==0)", ns)
				} else {
					ns := s
					ns.m0PC = 3
					add("M0:observe(rtMultiM==1)->multiMSTW", ns)
				}
			} else if !s.rtMultiM {
				if s.gcInProgress == 0 {
					ns := s
					ns.gcInProgress, ns.m0PC = 1, 1
					add("M0:CAS(gcInProgress,0->1)", ns)
				}
			} else {
				ns := s
				ns.m0PC = 3
				add("M0:observe(rtMultiM==1)->multiMSTW", ns)
			}
		case 1:
			if mut == cgoMutantSingleMToMultiMTOCTOU {
				ns := s
				ns.gcInProgress, ns.gcPhase, ns.m0PC = 1, 1, 2
				add("M0:enterSingleMGC(noSTW)", ns)
			} else if !s.rtMultiM {
				ns := s
				ns.gcPhase, ns.m0PC = 1, 2
				add("M0:recheck(rtMultiM==0)->singleMGC", ns)
			} else {
				ns := s
				ns.gcInProgress, ns.m0PC = 0, 3
				add("M0:recheck(rtMultiM==1)->releaseToMultiMSTW", ns)
			}
		case 2:
			ns := s
			ns.gcPhase, ns.gcInProgress, ns.m0PC = 0, 0, 4
			add("M0:finishSingleMGC", ns)
		case 3:
			if s.gcInProgress == 0 {
				ns := s
				ns.m0PC = 4
				add("M0:runMultiMSTWGC", ns)
			}
		}

		switch s.extPC {
		case 0:
			if mut == cgoMutantSingleMToMultiMTOCTOU {
				if s.gcPhase == 0 {
					ns := s
					ns.rtSingleMainM, ns.extPC = false, 1
					add("MUTANT:ExtObserve(gcPhase==0)&clearSingleMainM", ns)
				}
			} else if s.rtMultiM {
				ns := s
				ns.extPC = 3
				add("Ext:alreadyMultiM->mutateHeap", ns)
			} else if s.gcInProgress == 0 {
				ns := s
				ns.gcInProgress, ns.extPC = 2, 1
				add("Ext:CAS(gcInProgress,0->2)", ns)
			}
		case 1:
			ns := s
			ns.rtSingleMainM, ns.rtMultiM, ns.extPC = false, true, 2
			add("Ext:storeSeq(rtSingleMainM=0,rtMultiM=1)", ns)
		case 2:
			ns := s
			if mut != cgoMutantSingleMToMultiMTOCTOU {
				ns.gcInProgress = 0
			}
			ns.extPC = 3
			add("Ext:releaseBarrier->enterGoAndMutateHeap", ns)
		case 3:
			ns := s
			ns.extPC = 4
			add("Ext:done", ns)
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[multiMHandoffState]bool, len(visited))
	rqueue := append([]multiMHandoffState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		cur := rqueue[head]
		for _, prev := range revAdj[cur] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited), fmt.Sprintf("DEADLOCK: m0PC=%d extPC=%d multiM=%v gcInProg=%d",
				st.m0PC, st.extPC, st.rtMultiM, st.gcInProgress), traceOf(st)
		}
	}
	return len(visited), "", nil
}
