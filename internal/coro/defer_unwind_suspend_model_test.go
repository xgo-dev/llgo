// Formal Verification: Exhaustive explicit-state BFS model for multi-defer
// unwind suspension across Goexit, unrecovered panic, post-suspend recover(),
// nested panic inside defer, initial stack-allocated $deferState vs resumed
// inline-in-frame $deferState, single-body callee entry tls.suspFrame==nil
// contract, panicDeferWrapFrame / goexitDeferResume wrapping, activeFrame
// cursor barriers, ehSlot splicing, and STW GC root / leak / UAF invariants.
package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

type unwindCause uint8

const (
	ucGoexit unwindCause = iota
	ucPanic
)

type unwindEntryKind uint8

const (
	ueInitialStack   unwindEntryKind = iota // F on initial OS stack (stack FlagDStack $deferState)
	ueResumedInline                         // F$resume with inline $deferState inside F$frame
	uePanicOnlyStack                        // Panic-only F with no OpDeferRun / no body suspend sites
)

type deferBehavior uint8

const (
	dbSync           deferBehavior = iota // Completes synchronously without suspending
	dbSuspend                             // Suspends once, then completes on resume
	dbRecover                             // Calls recover() directly (and writes named result)
	dbSuspendRecover                      // Suspends once, then calls recover() on resume
	dbNestedPanic                         // Raises a nested panic (ex2) synchronously
	dbSuspendPanic                        // Suspends once, then raises nested panic (ex2) on resume
)

type unwindMutant uint8

const (
	uMutNone                        unwindMutant = iota
	uMutUnwindNotSplit                           // Exact CI bug: F$deferUnwind not split, calls single-body D0 with tls.suspFrame != nil
	uMutNoHeapPromoteDeferState                  // Hazard 2: F$deferUnwind spills stack/inline st without heap copy -> UAF
	uMutEhEndCatchNoPanicWrap                    // Hazard 3: ehEndCatch skips wrapping unrecovered panic when tls.suspFrame != nil
	uMutPanicOnlySkipDesugar                     // Hazard 4: panic-only multi-defer skips desugaring -> Stage 6 drain ignores suspFrame
	uMutCursorSkipsPanicWrap                     // Hazard 5: cursor advances under panicDeferWrapFrame -> recover() misses ehSlot
	uMutNoSpliceEhSlotOnNestedPanic              // Exit-B bug: nested panic unwind restores unspliced popped ehSlot
	uMutNoUnlinkExOnFreeWrap                     // Leak bug: freeing panicDeferWrapFrame forgets ehUnlinkInFlight(w.ex)
)

type unwindScenario struct {
	name            string
	entry           unwindEntryKind
	cause           unwindCause
	d1, d0          deferBehavior // LIFO: d1 runs first, d0 runs second
	d0SingleBody    bool
	parentHasDefer  bool
	parentRecovers  bool
	expectRecovered bool
	expectParentRec bool
	expectCrash     bool
	expectGoexit    bool
}

// Frame slots: 0=Parent$frame, 1=F$frame, 2=wrap, 3=F$deferUnwind$frame, 4=defer$frame, 5=leaf.
const (
	uNumFrames      = 6
	ufParent   int8 = 0
	ufF        int8 = 1
	ufWrap     int8 = 2
	ufUnw      int8 = 3
	ufDefer    int8 = 4
	ufLeaf     int8 = 5
)

type (
	wrapKind uint8
	stLoc    uint8
	uPhase   uint8
)

const (
	wkNone wrapKind = iota
	wkGoexit
	wkPanic
	wkRecover
)

const (
	stLocNone stLoc = iota
	stLocFStack
	stLocFFrameInline
	stLocHeap
)

const (
	upStart uPhase = iota
	upRunD1
	upParked
	upResumeD1
	upRunD0
	upResumeD0
	upUnwindParent
	upDone
)

type unwindModelState struct {
	phase uPhase

	// Execution / stack / heap / frame / EH / defer / terminal state.
	fStackLive, fFrameAlloc, heapStAlloc bool
	stLocation                           stLoc
	deferMask                            uint8 // bit 0 = D0, bit 1 = D1
	alloc                                [uNumFrames]bool
	child, parent                        [uNumFrames]int8
	cursorOK                             [uNumFrames]bool
	wKind                                [uNumFrames]wrapKind
	wExID                                [uNumFrames]uint8 // 0=none, 1=ex1, 2=ex2
	rootFrame, activeFrame, tlsSuspFrame int8
	inFlightExMask, exRecoveredMask      uint8 // bit 1 = ex1, bit 2 = ex2
	activeExID                           uint8 // 0=none, 1=ex1, 2=ex2, 3=goexit
	ehSlotOwnerLive, ehSlotDangling      bool
	d1Started, d1Done, d0Started, d0Done bool
	parentDone                           bool
	order                                [4]uint8 // 1=D1, 2=D0, 3=ParentDefer
	orderLen, namedRes                   uint8
	gDone, forceKilled, uncaughtCrash    bool
	parentGotRes                         bool
	singleBodyErr, uafStErr, lifoErr     bool
}

func uFreeFrame(st *unwindModelState, f int8, mut unwindMutant) string {
	for f >= 0 {
		if !st.alloc[f] {
			return fmt.Sprintf("double-free on frame %d", f)
		}
		if st.wKind[f] == wkPanic && st.wExID[f] != 0 {
			if mut != uMutNoUnlinkExOnFreeWrap {
				st.inFlightExMask &^= 1 << st.wExID[f]
			}
			st.wExID[f] = 0
		}
		ch := st.child[f]
		st.alloc[f], st.child[f], st.parent[f], st.cursorOK[f], st.wKind[f] = false, -1, -1, false, wkNone
		if f == ufF {
			st.fFrameAlloc = false
		}
		f = ch
	}
	return ""
}

func uAdvanceCursor(st *unwindModelState, mut unwindMutant) {
	if st.rootFrame < 0 {
		st.activeFrame = -1
		return
	}
	best := st.rootFrame
	underPanic := st.wKind[best] == wkPanic
	for cur, steps := st.rootFrame, 0; cur >= 0 && steps < 10; steps++ {
		nxt := st.child[cur]
		if nxt < 0 {
			break
		}
		st.parent[nxt] = cur
		if st.wKind[nxt] == wkPanic && mut != uMutCursorSkipsPanicWrap {
			underPanic = true
		}
		if (!underPanic || mut == uMutCursorSkipsPanicWrap) && st.cursorOK[nxt] && st.child[nxt] >= 0 {
			best = nxt
		}
		cur = nxt
	}
	st.activeFrame = best
}

func uReadDeferState(st *unwindModelState) {
	switch st.stLocation {
	case stLocFStack:
		if !st.fStackLive {
			st.uafStErr = true
		}
	case stLocFFrameInline:
		if !st.fFrameAlloc {
			st.uafStErr = true
		}
	case stLocHeap:
		if !st.heapStAlloc {
			st.uafStErr = true
		}
	default:
		st.uafStErr = true
	}
}

func checkUnwindInvariants(st unwindModelState, sc unwindScenario) string {
	if st.singleBodyErr {
		return "SINGLE_BODY_ENTRY_CONTAMINATION: tls.suspFrame != nil on normal entry -> frame confusion / skipped Close() hang or SIGSEGV"
	}
	if st.uafStErr {
		return "UAF_DEFER_STATE: $deferUnwind accessed popped F stack frame or freed F$frame inline $deferState"
	}
	if st.lifoErr {
		return "LIFO_ORDER_VIOLATION: outer defer started before inner defer completed"
	}
	if st.ehSlotDangling {
		return "DANGLING_EH_SLOT: ehEndCatch restored unspliced popped ehSlot after nested panic"
	}

	// Chain integrity + GC rootability at every state.
	var reachable [uNumFrames]bool
	markChain := func(start int8) string {
		for cur, steps := start, 0; cur >= 0; steps++ {
			if steps > uNumFrames {
				return "cycle in coroutine frame chain"
			}
			if !st.alloc[cur] {
				return fmt.Sprintf("UAF: chain references freed frame %d", cur)
			}
			reachable[cur] = true
			cur = st.child[cur]
		}
		return ""
	}
	if err := markChain(st.rootFrame); err != "" {
		return err
	}
	if err := markChain(st.tlsSuspFrame); err != "" {
		return err
	}
	for i := range uNumFrames {
		if st.alloc[i] && !reachable[i] {
			return fmt.Sprintf("GC root gap / frame leak: live frame %d unreachable", i)
		}
		if st.alloc[i] && st.wKind[i] == wkPanic && st.wExID[i] != 0 {
			if st.inFlightExMask&(1<<st.wExID[i]) == 0 {
				return fmt.Sprintf("GC root gap: panicWrap frame %d holds unlinked ex%d", i, st.wExID[i])
			}
		}
	}

	if st.phase == upDone {
		if st.tlsSuspFrame != -1 || st.rootFrame != -1 || st.activeFrame != -1 {
			return fmt.Sprintf("terminal frame leak: root=%d active=%d tls=%d", st.rootFrame, st.activeFrame, st.tlsSuspFrame)
		}
		for i := range uNumFrames {
			if st.alloc[i] {
				return fmt.Sprintf("terminal frame leak: frame %d still allocated", i)
			}
		}
		if st.inFlightExMask != 0 {
			return fmt.Sprintf("terminal gInFlightPanic leak: mask=%#x", st.inFlightExMask)
		}
		if st.forceKilled {
			return ""
		}
		if !st.d1Done || !st.d0Done {
			return fmt.Sprintf("terminal skipped defer: d1Done=%v d0Done=%v", st.d1Done, st.d0Done)
		}
		if st.orderLen < 2 || st.order[0] != 1 || st.order[1] != 2 {
			return fmt.Sprintf("terminal defer order not LIFO (D1 then D0): %v", st.order[:st.orderLen])
		}
		if sc.expectRecovered && (!st.gDone || !st.parentGotRes || st.namedRes != 42) {
			return fmt.Sprintf("expected F recover with namedRes=42, got gDone=%v parentGotRes=%v namedRes=%d crash=%v",
				st.gDone, st.parentGotRes, st.namedRes, st.uncaughtCrash)
		}
		if sc.expectParentRec && (!st.gDone || !st.parentDone || st.uncaughtCrash) {
			return fmt.Sprintf("expected Parent recover, got gDone=%v parentDone=%v crash=%v",
				st.gDone, st.parentDone, st.uncaughtCrash)
		}
		if sc.expectCrash && !st.uncaughtCrash {
			return fmt.Sprintf("expected uncaught panic crash, got gDone=%v", st.gDone)
		}
		if sc.expectGoexit && (!st.gDone || st.uncaughtCrash || (sc.parentHasDefer && !st.parentDone)) {
			return fmt.Sprintf("expected clean Goexit with parent defer, got gDone=%v crash=%v parentDone=%v",
				st.gDone, st.uncaughtCrash, st.parentDone)
		}
	}
	return ""
}

func exploreUnwindScenario(sc unwindScenario, mut unwindMutant) (states int, viol string, trace []string) {
	init := unwindModelState{
		phase:           upStart,
		fStackLive:      sc.entry != ueResumedInline,
		fFrameAlloc:     sc.entry == ueResumedInline,
		deferMask:       0b11, // D1 (bit 1) and D0 (bit 0) active
		child:           [uNumFrames]int8{-1, -1, -1, -1, -1, -1},
		parent:          [uNumFrames]int8{-1, -1, -1, -1, -1, -1},
		rootFrame:       -1,
		activeFrame:     -1,
		tlsSuspFrame:    -1,
		ehSlotOwnerLive: true,
	}
	if sc.entry == ueResumedInline {
		init.stLocation = stLocFFrameInline
		init.alloc[ufParent], init.alloc[ufF] = true, true
		init.child[ufParent], init.parent[ufF] = ufF, ufParent
		init.cursorOK[ufParent], init.cursorOK[ufF] = true, true
		init.rootFrame, init.activeFrame = ufParent, ufF
	} else {
		init.stLocation = stLocFStack
		if sc.parentHasDefer {
			init.alloc[ufParent], init.cursorOK[ufParent] = true, true
			init.rootFrame, init.activeFrame = ufParent, ufParent
		}
	}

	unwindIsSplit := mut != uMutUnwindNotSplit && !(sc.entry == uePanicOnlyStack && mut == uMutPanicOnlySkipDesugar)

	type pinfo struct {
		prev  unwindModelState
		label string
		has   bool
	}
	seen := map[unwindModelState]pinfo{init: {}}
	queue := []unwindModelState{init}
	buildTrace := func(end unwindModelState, last string) []string {
		rev := []string{last}
		for cur := end; seen[cur].has; cur = seen[cur].prev {
			rev = append(rev, seen[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}
	enqueue := func(cur, nxt unwindModelState, label string) bool {
		if v := checkUnwindInvariants(nxt, sc); v != "" {
			viol, trace = v, buildTrace(cur, label)
			return false
		}
		if _, ok := seen[nxt]; !ok {
			seen[nxt] = pinfo{prev: cur, label: label, has: true}
			queue = append(queue, nxt)
		}
		return true
	}

	// Helper: finish F's unwind landingpad (ehEndCatch) when F$deferUnwind returns.
	finishFLandingpad := func(nxt *unwindModelState) {
		ex := nxt.activeExID
		if nxt.tlsSuspFrame >= 0 {
			isGoexit := sc.cause == ucGoexit
			exRec := ex == 1 && (nxt.exRecoveredMask&(1<<1)) != 0
			if isGoexit {
				nxt.inFlightExMask &^= 1 << 1
				nxt.alloc[ufWrap], nxt.wKind[ufWrap] = true, wkGoexit
			} else if exRec {
				nxt.inFlightExMask &^= 1 << 1
				nxt.alloc[ufWrap], nxt.wKind[ufWrap] = true, wkRecover
			} else {
				if mut == uMutEhEndCatchNoPanicWrap {
					nxt.fStackLive, nxt.phase = false, upUnwindParent
					return
				}
				nxt.alloc[ufWrap], nxt.wKind[ufWrap], nxt.wExID[ufWrap] = true, wkPanic, ex
			}
			nxt.child[ufWrap], nxt.parent[nxt.tlsSuspFrame] = nxt.tlsSuspFrame, ufWrap
			nxt.tlsSuspFrame = ufWrap
			nxt.fStackLive = false
			if sc.entry == ueResumedInline {
				// Model rtStepGHandleDoneSusp freeing F$frame immediately (worst-case UAF test).
				nxt.alloc[ufF], nxt.fFrameAlloc = false, false
				nxt.child[ufF], nxt.parent[ufF] = -1, -1
			}
			if nxt.alloc[ufParent] {
				nxt.child[ufParent], nxt.parent[nxt.tlsSuspFrame] = nxt.tlsSuspFrame, ufParent
			} else {
				nxt.rootFrame, nxt.parent[nxt.tlsSuspFrame] = nxt.tlsSuspFrame, -1
			}
			nxt.tlsSuspFrame = -1
			uAdvanceCursor(nxt, mut)
			nxt.phase = upParked
			return
		}
		nxt.fStackLive = false
		if sc.cause == ucPanic && ex == 1 && (nxt.exRecoveredMask&(1<<1)) != 0 {
			nxt.inFlightExMask &^= 1 << 1
			if nxt.rootFrame >= 0 {
				_ = uFreeFrame(nxt, nxt.rootFrame, mut)
				nxt.rootFrame, nxt.activeFrame = -1, -1
			}
			nxt.parentGotRes, nxt.gDone, nxt.phase = true, true, upDone
			return
		}
		nxt.phase = upUnwindParent
	}

	for head := 0; head < len(queue) && viol == ""; head++ {
		cur := queue[head]
		states++
		if cur.phase == upDone {
			continue
		}

		switch cur.phase {
		case upStart:
			nxt := cur
			if sc.cause == ucGoexit {
				nxt.activeExID = 3
				nxt.inFlightExMask |= 1 << 1 // Goexit ex object
			} else {
				nxt.activeExID = 1
				nxt.inFlightExMask |= 1 << 1
			}
			nxt.phase = upRunD1
			if !enqueue(cur, nxt, "enter_F_landingpad") {
				return
			}

		case upRunD1:
			nxt := cur
			uReadDeferState(&nxt)
			// Pop D1 bit BEFORE calling D1.
			nxt.deferMask &^= 0b10
			if nxt.tlsSuspFrame >= 0 {
				nxt.singleBodyErr = true
			}
			nxt.d1Started = true
			switch sc.d1 {
			case dbSync, dbRecover, dbNestedPanic:
				if sc.d1 == dbRecover && sc.cause == ucPanic && nxt.ehSlotOwnerLive && nxt.activeExID == 1 {
					nxt.exRecoveredMask |= 1 << 1
					nxt.namedRes = 42
				}
				if sc.d1 == dbNestedPanic {
					nxt.inFlightExMask = (nxt.inFlightExMask &^ (1 << 1)) | (1 << 2)
					nxt.activeExID = 2
				}
				nxt.d1Done = true
				nxt.order[nxt.orderLen], nxt.orderLen = 1, nxt.orderLen+1
				nxt.phase = upRunD0
			case dbSuspend, dbSuspendRecover, dbSuspendPanic:
				nxt.alloc[ufDefer], nxt.alloc[ufLeaf], nxt.cursorOK[ufDefer] = true, true, true
				nxt.child[ufDefer], nxt.parent[ufLeaf], nxt.tlsSuspFrame = ufLeaf, ufDefer, ufDefer
				if !unwindIsSplit {
					nxt.phase = upRunD0
				} else {
					if mut != uMutNoHeapPromoteDeferState {
						nxt.heapStAlloc, nxt.stLocation = true, stLocHeap
					}
					nxt.alloc[ufUnw], nxt.cursorOK[ufUnw] = true, (mut == uMutCursorSkipsPanicWrap)
					nxt.child[ufUnw], nxt.parent[ufDefer], nxt.tlsSuspFrame = ufDefer, ufUnw, ufUnw
					finishFLandingpad(&nxt)
				}
			}
			if !enqueue(cur, nxt, "run_D1") {
				return
			}

		case upParked:
			// Goroutine wakes up and resumes from activeFrame!
			nxt := cur
			// Check whether panicDeferResume (ufWrap) is on the native stack above resumed defer.
			if nxt.alloc[ufWrap] && nxt.wKind[ufWrap] == wkPanic {
				// If activeFrame jumped underneath ufWrap, panicDeferResume is NOT on stack!
				nxt.ehSlotOwnerLive = (nxt.activeFrame == nxt.rootFrame || nxt.activeFrame == ufWrap ||
					(nxt.activeFrame == ufParent))
			} else {
				nxt.ehSlotOwnerLive = false
			}
			if !nxt.d1Done {
				nxt.phase = upResumeD1
			} else if !nxt.d0Done {
				nxt.phase = upResumeD0
			} else {
				nxt.phase = upUnwindParent
			}
			if !enqueue(cur, nxt, fmt.Sprintf("wake_resume(active=%d)", nxt.activeFrame)) {
				return
			}
			fk := cur
			if fk.rootFrame >= 0 {
				if err := uFreeFrame(&fk, fk.rootFrame, mut); err != "" {
					viol, trace = err, buildTrace(cur, "force_kill")
					return
				}
				fk.rootFrame, fk.activeFrame = -1, -1
			}
			fk.forceKilled, fk.gDone, fk.phase = true, true, upDone
			if !enqueue(cur, fk, "force_kill_parked") {
				return
			}

		case upResumeD1:
			nxt := cur
			// D1 resumes and finishes (freeing D1$frame, returning to F$deferUnwind$resume).
			if err := uFreeFrame(&nxt, ufDefer, mut); err != "" {
				viol, trace = err, buildTrace(cur, "free_D1")
				return
			}
			if nxt.alloc[ufUnw] {
				nxt.child[ufUnw] = -1
			}
			nxt.d1Done = true
			nxt.order[nxt.orderLen] = 1
			nxt.orderLen++
			switch sc.d1 {
			case dbSuspendRecover:
				if sc.cause == ucPanic && nxt.ehSlotOwnerLive && nxt.activeExID == 1 {
					nxt.exRecoveredMask |= 1 << 1
					nxt.namedRes = 42
				}
				nxt.phase = upRunD0
			case dbSuspendPanic:
				// D1 raises nested panic ex2 on resume!
				// F$deferUnwind$resume catches ex2 in its own landingpad (setting a live
				// ehSlot owned by F$deferUnwind$resume) -> calls F$deferUnwind$resumeUnwind -> runs D0!
				nxt.inFlightExMask |= 1 << 2
				nxt.activeExID = 2
				nxt.ehSlotOwnerLive = true
				if mut == uMutNoSpliceEhSlotOnNestedPanic && nxt.alloc[ufWrap] && nxt.wKind[ufWrap] == wkPanic {
					nxt.ehSlotDangling = true
				}
				nxt.phase = upRunD0
			default:
				nxt.phase = upRunD0
			}
			if !enqueue(cur, nxt, "resume_D1_done") {
				return
			}
			// Nondeterministic branch: D1 re-suspends a second time before finishing
			// (verifies repeated re-suspension under panicWrap/goexitWrap keeps ehSlot & frames intact).
			if sc.d1 == dbSuspend || sc.d1 == dbSuspendRecover {
				re := cur
				uAdvanceCursor(&re, mut)
				re.phase = upParked
				if !enqueue(cur, re, "resume_D1_resuspend") {
					return
				}
			}

		case upRunD0:
			nxt := cur
			uReadDeferState(&nxt)
			nxt.deferMask &^= 0b01
			if nxt.tlsSuspFrame >= 0 && sc.d0SingleBody {
				nxt.singleBodyErr = true
			}
			if !nxt.d1Done {
				nxt.lifoErr = true
			}
			nxt.d0Started = true
			switch sc.d0 {
			case dbSync, dbRecover:
				if sc.d0 == dbRecover && (sc.cause == ucPanic || nxt.activeExID == 2) && nxt.ehSlotOwnerLive {
					if nxt.activeExID == 1 {
						nxt.exRecoveredMask |= 1 << 1
						nxt.namedRes = 42
					} else if nxt.activeExID == 2 {
						nxt.exRecoveredMask |= 1 << 2
						nxt.inFlightExMask &^= 1 << 2
						if sc.cause == ucPanic {
							nxt.activeExID = 1
						} else {
							nxt.activeExID = 3
						}
					}
				}
				nxt.d0Done = true
				nxt.order[nxt.orderLen] = 2
				nxt.orderLen++
				if nxt.alloc[ufUnw] {
					if nxt.alloc[ufWrap] {
						nxt.child[ufWrap] = -1
					}
					if err := uFreeFrame(&nxt, ufUnw, mut); err != "" {
						viol, trace = err, buildTrace(cur, "free_unw")
						return
					}
					if nxt.alloc[ufWrap] && nxt.wKind[ufWrap] == wkPanic {
						if nxt.activeExID == 2 {
							if mut != uMutNoUnlinkExOnFreeWrap {
								nxt.inFlightExMask &^= 1 << nxt.wExID[ufWrap]
								nxt.wExID[ufWrap] = 0
							}
							nxt.phase = upUnwindParent
						} else if (nxt.exRecoveredMask & (1 << nxt.wExID[ufWrap])) != 0 {
							nxt.inFlightExMask &^= 1 << nxt.wExID[ufWrap]
							nxt.wExID[ufWrap] = 0
							_ = uFreeFrame(&nxt, nxt.rootFrame, mut)
							nxt.rootFrame, nxt.activeFrame = -1, -1
							nxt.parentGotRes, nxt.gDone, nxt.phase = true, true, upDone
						} else {
							nxt.wExID[ufWrap] = 0
							nxt.phase = upUnwindParent
						}
					} else if nxt.alloc[ufWrap] && nxt.wKind[ufWrap] == wkRecover {
						_ = uFreeFrame(&nxt, nxt.rootFrame, mut)
						nxt.rootFrame, nxt.activeFrame = -1, -1
						nxt.parentGotRes, nxt.gDone, nxt.phase = true, true, upDone
					} else {
						nxt.phase = upUnwindParent
					}
				} else {
					finishFLandingpad(&nxt)
				}
			case dbSuspend:
				nxt.alloc[ufDefer], nxt.alloc[ufLeaf], nxt.cursorOK[ufDefer] = true, true, true
				nxt.child[ufDefer], nxt.parent[ufLeaf] = ufLeaf, ufDefer
				if nxt.alloc[ufUnw] {
					nxt.child[ufUnw], nxt.parent[ufDefer] = ufDefer, ufUnw
					uAdvanceCursor(&nxt, mut)
					nxt.phase = upParked
				} else {
					nxt.tlsSuspFrame = ufDefer
					finishFLandingpad(&nxt)
				}
			}
			if !enqueue(cur, nxt, "run_D0") {
				return
			}

		case upResumeD0:
			nxt := cur
			_ = uFreeFrame(&nxt, ufDefer, mut)
			if nxt.alloc[ufUnw] {
				nxt.child[ufUnw] = -1
				if nxt.alloc[ufWrap] {
					nxt.child[ufWrap] = -1
				}
				_ = uFreeFrame(&nxt, ufUnw, mut)
			} else if nxt.alloc[ufWrap] {
				nxt.child[ufWrap] = -1
			}
			nxt.d0Done = true
			nxt.order[nxt.orderLen] = 2
			nxt.orderLen++
			if nxt.alloc[ufWrap] && nxt.wKind[ufWrap] == wkRecover {
				_ = uFreeFrame(&nxt, nxt.rootFrame, mut)
				nxt.rootFrame, nxt.activeFrame = -1, -1
				nxt.parentGotRes = true
				nxt.gDone = true
				nxt.phase = upDone
			} else if nxt.alloc[ufWrap] && nxt.wKind[ufWrap] == wkPanic {
				nxt.wExID[ufWrap] = 0
				nxt.phase = upUnwindParent
			} else {
				nxt.phase = upUnwindParent
			}
			if !enqueue(cur, nxt, "resume_D0_done") {
				return
			}
			// Nondeterministic branch: D0 re-suspends before finishing.
			re0 := cur
			uAdvanceCursor(&re0, mut)
			re0.phase = upParked
			if !enqueue(cur, re0, "resume_D0_resuspend") {
				return
			}

		case upUnwindParent:
			nxt := cur
			// If Parent has a defer, check single-body entry invariant on Parent's defer!
			if sc.parentHasDefer {
				if nxt.tlsSuspFrame >= 0 {
					nxt.singleBodyErr = true
				}
				nxt.parentDone = true
				nxt.order[nxt.orderLen] = 3
				nxt.orderLen++
			}
			// Free all remaining frames along rootFrame (Parent's resumeUnwind / rtStepGHandleUnwind).
			if nxt.rootFrame >= 0 {
				_ = uFreeFrame(&nxt, nxt.rootFrame, mut)
				nxt.rootFrame, nxt.activeFrame = -1, -1
			}
			if nxt.tlsSuspFrame >= 0 {
				_ = uFreeFrame(&nxt, nxt.tlsSuspFrame, mut)
				nxt.tlsSuspFrame = -1
			}
			if sc.cause == ucGoexit && nxt.activeExID != 2 {
				nxt.inFlightExMask &^= 1 << 1
				nxt.gDone = true
			} else if sc.parentHasDefer && sc.parentRecovers {
				nxt.inFlightExMask &^= 1 << nxt.activeExID
				nxt.gDone = true
			} else {
				nxt.inFlightExMask &^= 1 << nxt.activeExID
				nxt.uncaughtCrash = true
			}
			nxt.phase = upDone
			if !enqueue(cur, nxt, "unwind_parent") {
				return
			}
		}
	}
	return states, viol, trace
}

func TestFormalModel_DeferUnwindSuspend(t *testing.T) {
	scenarios := []unwindScenario{
		{name: "CI_Goexit_ResumedInline_D1Susp_D0SingleBody", entry: ueResumedInline, cause: ucGoexit, d1: dbSuspend, d0: dbSync, d0SingleBody: true, expectGoexit: true},
		{name: "Goexit_InitialStack_D1Susp_D0Susp_ParentDefer", entry: ueInitialStack, cause: ucGoexit, d1: dbSuspend, d0: dbSuspend, d0SingleBody: true, parentHasDefer: true, expectGoexit: true},
		{name: "Panic_InitialStack_D1Susp_D0Sync_ParentRecovers", entry: ueInitialStack, cause: ucPanic, d1: dbSuspend, d0: dbSync, d0SingleBody: true, parentHasDefer: true, parentRecovers: true, expectParentRec: true},
		{name: "Panic_ResumedInline_D1Susp_D0Recovers", entry: ueResumedInline, cause: ucPanic, d1: dbSuspend, d0: dbRecover, parentHasDefer: true, expectRecovered: true},
		{name: "Panic_InitialStack_D1SuspendThenRecovers_D0Sync", entry: ueInitialStack, cause: ucPanic, d1: dbSuspendRecover, d0: dbSync, d0SingleBody: true, parentHasDefer: true, expectRecovered: true},
		{name: "Panic_ResumedInline_D1RecoversSync_D0Suspends", entry: ueResumedInline, cause: ucPanic, d1: dbRecover, d0: dbSuspend, d0SingleBody: true, parentHasDefer: true, expectRecovered: true},
		{name: "PanicOnly_NoDeferRun_D1Susp_D0SingleBody_ParentRecovers", entry: uePanicOnlyStack, cause: ucPanic, d1: dbSuspend, d0: dbSync, d0SingleBody: true, parentHasDefer: true, parentRecovers: true, expectParentRec: true},
		{name: "Panic_D1SuspendsThenNestedPanic_D0Sync_Crash", entry: ueResumedInline, cause: ucPanic, d1: dbSuspendPanic, d0: dbSync, d0SingleBody: true, expectCrash: true},
		{name: "Goexit_D1NestedPanic_D0RecoversInner_GoexitResumes", entry: ueResumedInline, cause: ucGoexit, d1: dbSuspendPanic, d0: dbRecover, parentHasDefer: true, expectGoexit: true},
	}

	totalStates := 0
	for _, sc := range scenarios {
		states, viol, trace := exploreUnwindScenario(sc, uMutNone)
		if viol != "" {
			t.Fatalf("scenario %s FAILED after %d states: %s\ntrace: %s",
				sc.name, states, viol, strings.Join(trace, " -> "))
		}
		totalStates += states
		t.Logf("DeferUnwindSuspend[%s]: %d states verified GREEN", sc.name, states)
	}
	t.Logf("DeferUnwindSuspend total: %d states verified GREEN", totalStates)

	// Negative mutants: EVERY bug identified in our root-cause audit MUST be caught RED!
	mutants := []struct {
		name string
		sc   unwindScenario
		mut  unwindMutant
		want string
	}{
		{"uMutUnwindNotSplit", scenarios[0], uMutUnwindNotSplit, "SINGLE_BODY_ENTRY_CONTAMINATION"},
		{"uMutNoHeapPromoteDeferState_ResumedInline", scenarios[0], uMutNoHeapPromoteDeferState, "UAF_DEFER_STATE"},
		{"uMutNoHeapPromoteDeferState_InitialStack", scenarios[1], uMutNoHeapPromoteDeferState, "UAF_DEFER_STATE"},
		{"uMutEhEndCatchNoPanicWrap", scenarios[2], uMutEhEndCatchNoPanicWrap, "SINGLE_BODY_ENTRY_CONTAMINATION"},
		{"uMutPanicOnlySkipDesugar", scenarios[6], uMutPanicOnlySkipDesugar, "SINGLE_BODY_ENTRY_CONTAMINATION"},
		{"uMutCursorSkipsPanicWrap_D0Recovers", scenarios[3], uMutCursorSkipsPanicWrap, "expected F recover"},
		{"uMutCursorSkipsPanicWrap_D1PostSuspRecovers", scenarios[4], uMutCursorSkipsPanicWrap, "expected F recover"},
		{"uMutNoSpliceEhSlotOnNestedPanic", scenarios[7], uMutNoSpliceEhSlotOnNestedPanic, "DANGLING_EH_SLOT"},
		{"uMutNoUnlinkExOnFreeWrap", scenarios[7], uMutNoUnlinkExOnFreeWrap, "gInFlightPanic leak"},
	}
	for _, tc := range mutants {
		_, viol, tr := exploreUnwindScenario(tc.sc, tc.mut)
		if viol == "" {
			t.Fatalf("negative mutant %s unexpectedly PASSED!", tc.name)
		}
		if !strings.Contains(viol, tc.want) {
			t.Fatalf("negative mutant %s caught wrong violation: got %q, want substring %q (trace: %s)",
				tc.name, viol, tc.want, strings.Join(tr, " -> "))
		}
		t.Logf("Negative mutant %s caught RED: %s (trace: %s)", tc.name, viol, strings.Join(tr, " -> "))
	}
}
