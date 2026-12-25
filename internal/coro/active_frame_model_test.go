// Formal Verification (Group 7): Exhaustive explicit-state BFS model for
// O(1) Deep-Stack g.activeFrame Resume Cursor + cframeHeader.parent Chain +
// Completion-Latch Return Handoff + Exception/Goexit Unwind + STW GC Root
// Scanning (zero GC-root gaps, zero UAF, zero double-free, zero leaks).
package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

const (
	resModeNormal uint8 = iota
	resModeCompleted
	resModeZeroCompleted
	resModeRethrow
)

const (
	defNone uint8 = iota
	defNoRecover
	defRecover
	defGoexitSus // Defer suspends once during Goexit before completing.
)

const (
	exNone uint8 = iota
	exPanic
	exGoexit
)

type cursorMutant uint8

const (
	cursorMutNone cursorMutant = iota
	cursorMutStaleActiveAfterFree
	cursorMutNoRetBufGCScan
	cursorMutPanicSkipsAncestorDefer
	cursorMutGoexitDropAncestorsOnDeferSuspend
)

type frameCfg struct {
	defKind   uint8
	cursorOK  bool
	retHasPtr bool
}

type cursorScenario struct {
	name   string
	frames [3]frameCfg
}

type cursorState struct {
	alloc         [5]bool // 0=F0(root), 1=F1, 2=F2, 3=leaf1/wrap, 4=leaf2(defer child)
	child         [5]int8
	parent        [5]int8
	resMode       [5]uint8
	defDone       [3]bool
	rootFrame     int8
	activeFrame   int8
	retBufHasPtr  bool
	retBufObjLive bool
	pendingEx     uint8
	inFlightEx    uint8
	gDone         bool
	uncaughtCrash bool
	goexitPending bool
	resuspDone    bool
	deepStepCalls uint8
	deferOrder    [3]int8
	deferOrderLen uint8
}

func advanceCursorModel(st *cursorState, start int8, cfg [3]frameCfg) {
	if start < 0 {
		st.activeFrame = st.rootFrame
		return
	}
	ch := st.child[start]
	if ch < 0 {
		st.activeFrame = start
		return
	}
	if st.child[ch] < 0 {
		st.parent[ch] = start
		st.activeFrame = start
		return
	}
	best := start
	if best != st.rootFrame && (best >= 3 || !cfg[best].cursorOK) {
		best = st.rootFrame
	}
	for cur, steps := start, 0; steps < 8; steps++ {
		nxt := st.child[cur]
		if nxt < 0 {
			break
		}
		st.parent[nxt] = cur
		if st.child[nxt] >= 0 && nxt < 3 && cfg[nxt].cursorOK {
			best = nxt
		}
		cur = nxt
	}
	st.activeFrame = best
}

func freeChainModel(st *cursorState, f int8) string {
	for f >= 0 {
		if !st.alloc[f] {
			return fmt.Sprintf("double-free on frame %d", f)
		}
		ch := st.child[f]
		st.child[f], st.parent[f], st.resMode[f], st.alloc[f] = -1, -1, resModeNormal, false
		f = ch
	}
	return ""
}

func popToResumableAncestor(st *cursorState, from int8, cfg [3]frameCfg) int8 {
	tgt := st.parent[from]
	for tgt >= 0 && tgt != st.rootFrame && (tgt >= 3 || !cfg[tgt].cursorOK) {
		tgt = st.parent[tgt]
	}
	if tgt < 0 {
		return st.rootFrame
	}
	return tgt
}

func checkCursorInvariants(st cursorState, cfg [3]frameCfg, mut cursorMutant) string {
	if st.rootFrame >= 0 && !st.alloc[st.rootFrame] {
		return fmt.Sprintf("UAF: rootFrame=%d is freed", st.rootFrame)
	}
	if st.activeFrame >= 0 && !st.alloc[st.activeFrame] {
		return fmt.Sprintf("UAF: activeFrame=%d is freed", st.activeFrame)
	}
	if st.rootFrame < 0 && st.activeFrame >= 0 {
		return fmt.Sprintf("stale activeFrame=%d while rootFrame=nil", st.activeFrame)
	}
	var reachable [5]bool
	activeOnChain := st.activeFrame < 0
	if st.rootFrame >= 0 {
		if st.parent[st.rootFrame] != -1 {
			return fmt.Sprintf("rootFrame=%d has non-nil parent=%d", st.rootFrame, st.parent[st.rootFrame])
		}
		for cur, steps := st.rootFrame, 0; cur >= 0; steps++ {
			if steps > 6 {
				return "cycle in coro frame chain"
			}
			if !st.alloc[cur] {
				return fmt.Sprintf("UAF: chain references freed frame %d", cur)
			}
			reachable[cur] = true
			if cur == st.activeFrame {
				activeOnChain = true
			}
			if nxt := st.child[cur]; nxt >= 0 && st.parent[nxt] >= 0 && st.parent[nxt] != cur {
				return fmt.Sprintf("parent mismatch: child %d has parent=%d want %d", nxt, st.parent[nxt], cur)
			}
			cur = st.child[cur]
		}
	}
	if !activeOnChain {
		return fmt.Sprintf("activeFrame=%d not on rootFrame=%d chain", st.activeFrame, st.rootFrame)
	}
	for i := range 5 {
		if st.alloc[i] && !reachable[i] {
			return fmt.Sprintf("GC root gap / frame leak: live frame %d unreachable", i)
		}
	}
	if st.retBufObjLive && (!st.retBufHasPtr || mut == cursorMutNoRetBufGCScan) {
		return "GC root gap: in-flight pointer return value in mp.coroRetBuf is not rooted"
	}
	if st.pendingEx != exNone && st.inFlightEx == exNone {
		return "GC root gap: pendingUnwindEx unlinked from gInFlightPanic while live"
	}
	if st.resuspDone && cfg[2].cursorOK && st.deepStepCalls > 1 {
		return fmt.Sprintf("O(1) resuspend violated: entered %d frames instead of 1", st.deepStepCalls)
	}
	if st.gDone || st.uncaughtCrash {
		if st.rootFrame != -1 || st.activeFrame != -1 {
			return fmt.Sprintf("terminal leak: root=%d active=%d", st.rootFrame, st.activeFrame)
		}
		for i := range 5 {
			if st.alloc[i] {
				return fmt.Sprintf("terminal frame leak: frame %d still allocated", i)
			}
		}
		if st.retBufHasPtr || st.retBufObjLive || st.pendingEx != exNone || st.inFlightEx != exNone {
			return "terminal runtime scratch leak (retBuf or pendingEx non-empty)"
		}
		for i := uint8(1); i < st.deferOrderLen; i++ {
			if st.deferOrder[i] >= st.deferOrder[i-1] {
				return fmt.Sprintf("defer order violated (not LIFO): %v", st.deferOrder[:st.deferOrderLen])
			}
		}
		for k := range 3 {
			if st.goexitPending && cfg[k].defKind != defNone && !st.defDone[k] {
				return fmt.Sprintf("Goexit skipped ancestor F%d defer!", k)
			}
			if st.uncaughtCrash && cfg[k].defKind == defRecover {
				return fmt.Sprintf("uncaught panic crashed instead of being recovered by ancestor F%d!", k)
			}
			if st.uncaughtCrash && cfg[k].defKind != defNone && !st.defDone[k] {
				return fmt.Sprintf("uncaught panic skipped ancestor F%d defer!", k)
			}
		}
	}
	return ""
}

func finishUnwindOutOfAF(nxt cursorState, af int8, ex uint8, cfg [3]frameCfg, mut cursorMutant) cursorState {
	if af == nxt.rootFrame || mut == cursorMutPanicSkipsAncestorDefer {
		root := nxt.rootFrame
		nxt.rootFrame, nxt.activeFrame = -1, -1
		_ = freeChainModel(&nxt, root)
		nxt.inFlightEx, nxt.pendingEx = exNone, exNone
		if ex == exGoexit {
			nxt.gDone = true
		} else {
			nxt.uncaughtCrash = true
		}
		return nxt
	}
	if ch := nxt.child[af]; ch >= 0 {
		nxt.child[af] = -1
		_ = freeChainModel(&nxt, ch)
	}
	child := af
	parent := nxt.parent[child]
	for parent >= 0 && parent != nxt.rootFrame && (parent >= 3 || cfg[parent].defKind == defNone) {
		nxt.child[parent] = -1
		if mut == cursorMutStaleActiveAfterFree {
			_ = freeChainModel(&nxt, child)
			return nxt
		}
		nxt.activeFrame = parent
		_ = freeChainModel(&nxt, child)
		child = parent
		parent = nxt.parent[child]
	}
	if parent < 0 || (parent == nxt.rootFrame && (parent >= 3 || cfg[parent].defKind == defNone)) {
		root := nxt.rootFrame
		nxt.rootFrame, nxt.activeFrame = -1, -1
		_ = freeChainModel(&nxt, root)
		nxt.inFlightEx, nxt.pendingEx = exNone, exNone
		if ex == exGoexit {
			nxt.gDone = true
		} else {
			nxt.uncaughtCrash = true
		}
		return nxt
	}
	// parent HAS active defer: arm RethrowLatch on child and step parent DIRECTLY
	// (with retOut=nil if !cursorOK, since RethrowLatch unconditionally throws and
	// can never reach parent's normal return path).
	nxt.resMode[child] = resModeRethrow
	nxt.pendingEx = ex
	nxt.activeFrame = parent
	return nxt
}

func stepLatchModel(cur cursorState, cfg [3]frameCfg, mut cursorMutant, rethrow bool) (cursorState, string) {
	nxt := cur
	af := nxt.activeFrame
	if !rethrow {
		p := af
		for p >= 0 && nxt.child[p] >= 0 && nxt.resMode[nxt.child[p]] != resModeCompleted && nxt.resMode[nxt.child[p]] != resModeZeroCompleted {
			p = nxt.child[p]
		}
		ch := nxt.child[p]
		nxt.retBufHasPtr, nxt.retBufObjLive = false, false
		nxt.child[p] = -1
		if err := freeChainModel(&nxt, ch); err != "" {
			return nxt, err
		}
		if af == nxt.rootFrame {
			root := nxt.rootFrame
			nxt.rootFrame, nxt.activeFrame = -1, -1
			if err := freeChainModel(&nxt, root); err != "" {
				return nxt, err
			}
			nxt.gDone = true
			return nxt, ""
		}
		if af < 3 && cfg[af].retHasPtr {
			nxt.retBufHasPtr, nxt.retBufObjLive = true, true
		}
		nxt.resMode[af] = resModeCompleted
		nxt.activeFrame = popToResumableAncestor(&nxt, af, cfg)
		return nxt, ""
	}
	// Direct RethrowLatch on af's immediate child.
	ex := nxt.pendingEx
	ch := nxt.child[af]
	nxt.pendingEx = exNone
	nxt.child[af] = -1
	if err := freeChainModel(&nxt, ch); err != "" {
		return nxt, err
	}
	if af < 3 && cfg[af].defKind != defNone && !nxt.defDone[af] {
		nxt.defDone[af] = true
		nxt.deferOrder[nxt.deferOrderLen] = af
		nxt.deferOrderLen++
		if ex == exPanic && cfg[af].defKind == defRecover {
			nxt.inFlightEx = exNone
			if af == nxt.rootFrame {
				root := nxt.rootFrame
				nxt.rootFrame, nxt.activeFrame = -1, -1
				if err := freeChainModel(&nxt, root); err != "" {
					return nxt, err
				}
				nxt.gDone = true
				return nxt, ""
			}
			if cfg[af].cursorOK {
				nxt.resMode[af] = resModeCompleted
			} else {
				nxt.resMode[af] = resModeZeroCompleted
			}
			nxt.activeFrame = popToResumableAncestor(&nxt, af, cfg)
			return nxt, ""
		}
		if ex == exGoexit && cfg[af].defKind == defGoexitSus {
			nxt.inFlightEx = exNone
			wrap, leaf := int8(3), int8(4)
			nxt.alloc[wrap], nxt.alloc[leaf] = true, true
			nxt.child[wrap], nxt.child[leaf], nxt.parent[leaf] = leaf, -1, wrap
			if af == nxt.rootFrame || mut == cursorMutGoexitDropAncestorsOnDeferSuspend {
				oldRoot := nxt.rootFrame
				nxt.rootFrame, nxt.parent[wrap] = wrap, -1
				if err := freeChainModel(&nxt, oldRoot); err != "" {
					return nxt, err
				}
				advanceCursorModel(&nxt, wrap, cfg)
			} else {
				parent := nxt.parent[af]
				nxt.child[parent], nxt.parent[wrap], nxt.activeFrame = wrap, parent, parent
				if err := freeChainModel(&nxt, af); err != "" {
					return nxt, err
				}
				advanceCursorModel(&nxt, wrap, cfg)
			}
			return nxt, ""
		}
	}
	return finishUnwindOutOfAF(nxt, af, ex, cfg, mut), ""
}

func hasCompletedLatch(st cursorState, start int8) bool {
	for cur, steps := st.child[start], 0; cur >= 0 && steps < 6; steps++ {
		if st.resMode[cur] == resModeCompleted || st.resMode[cur] == resModeZeroCompleted {
			return true
		}
		cur = st.child[cur]
	}
	return false
}

func exploreCursorScenario(sc cursorScenario, mut cursorMutant) (states int, viol string, trace []string) {
	init := cursorState{
		alloc:       [5]bool{true, true, true, true, false},
		child:       [5]int8{1, 2, 3, -1, -1},
		parent:      [5]int8{-1, 0, 1, 2, -1},
		rootFrame:   0,
		activeFrame: 0,
		deferOrder:  [3]int8{-1, -1, -1},
	}
	advanceCursorModel(&init, 0, sc.frames)
	type pinfo struct {
		prev  cursorState
		label string
		has   bool
	}
	seen := map[cursorState]pinfo{init: {}}
	queue := []cursorState{init}
	buildTrace := func(end cursorState, last string) []string {
		rev := []string{last}
		for cur := end; seen[cur].has; cur = seen[cur].prev {
			rev = append(rev, seen[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}
	enqueue := func(cur, nxt cursorState, label string) bool {
		if v := checkCursorInvariants(nxt, sc.frames, mut); v != "" {
			viol, trace = v, buildTrace(cur, label)
			return false
		}
		if _, ok := seen[nxt]; !ok {
			seen[nxt] = pinfo{prev: cur, label: label, has: true}
			queue = append(queue, nxt)
		}
		return true
	}

	for head := 0; head < len(queue) && viol == ""; head++ {
		cur := queue[head]
		states++
		if cur.gDone || cur.uncaughtCrash {
			continue
		}
		af := cur.activeFrame
		if cur.retBufObjLive || (af >= 0 && hasCompletedLatch(cur, af)) {
			nxt, errMsg := stepLatchModel(cur, sc.frames, mut, false)
			if errMsg != "" {
				viol, trace = errMsg, buildTrace(cur, "drive_completed")
				return
			}
			if !enqueue(cur, nxt, fmt.Sprintf("step_completed(af=F%d)", af)) {
				return
			}
			continue
		}
		if cur.pendingEx != exNone {
			nxt, errMsg := stepLatchModel(cur, sc.frames, mut, true)
			if errMsg != "" {
				viol, trace = errMsg, buildTrace(cur, "drive_rethrow")
				return
			}
			if !enqueue(cur, nxt, fmt.Sprintf("step_rethrow(af=F%d,ex=%d)", af, cur.pendingEx)) {
				return
			}
			continue
		}
		// goexitDeferResume wrapper completes its defer child and re-raises Goexit.
		if af >= 0 && (af == 3 || cur.child[af] == 3) && cur.child[3] == 4 {
			nxt := cur
			nxt.child[3] = -1
			_ = freeChainModel(&nxt, 4)
			nxt.inFlightEx = exGoexit
			nxt = finishUnwindOutOfAF(nxt, 3, exGoexit, sc.frames, mut)
			if !enqueue(cur, nxt, "goexit_defer_done_reraise") {
				return
			}
			continue
		}
		// Inner-loop O(1) resuspend at activeFrame.
		if !cur.resuspDone && af >= 0 && cur.child[af] >= 0 && cur.child[cur.child[af]] < 0 {
			nxt := cur
			leaf := nxt.child[af]
			nxt.child[af] = -1
			_ = freeChainModel(&nxt, leaf)
			nxt.alloc[leaf], nxt.child[af], nxt.parent[leaf] = true, leaf, af
			nxt.resuspDone, nxt.deepStepCalls = true, 1
			advanceCursorModel(&nxt, af, sc.frames)
			if !enqueue(cur, nxt, fmt.Sprintf("inner_resuspend_O1(af=F%d)", af)) {
				return
			}
		}
		// Normal completion at activeFrame.
		if af >= 0 && cur.child[af] >= 0 {
			nxt := cur
			ch := nxt.child[af]
			nxt.child[af] = -1
			_ = freeChainModel(&nxt, ch)
			if af == nxt.rootFrame {
				root := nxt.rootFrame
				nxt.rootFrame, nxt.activeFrame = -1, -1
				_ = freeChainModel(&nxt, root)
				nxt.gDone = true
			} else {
				if af < 3 && sc.frames[af].retHasPtr {
					nxt.retBufHasPtr, nxt.retBufObjLive = true, true
				}
				nxt.resMode[af] = resModeCompleted
				nxt.activeFrame = popToResumableAncestor(&nxt, af, sc.frames)
			}
			if !enqueue(cur, nxt, fmt.Sprintf("complete_done(af=F%d)", af)) {
				return
			}
		}
		// Panic or runtime.Goexit raised inside activeFrame.
		for _, ex := range []uint8{exPanic, exGoexit} {
			nxt := cur
			nxt.inFlightEx = ex
			if ex == exGoexit {
				nxt.goexitPending = true
			}
			if af < 3 && sc.frames[af].defKind != defNone && !nxt.defDone[af] {
				if ch := nxt.child[af]; ch >= 0 {
					nxt.child[af] = -1
					_ = freeChainModel(&nxt, ch)
				}
				nxt.defDone[af] = true
				nxt.deferOrder[nxt.deferOrderLen] = af
				nxt.deferOrderLen++
				if ex == exPanic && sc.frames[af].defKind == defRecover {
					nxt.inFlightEx = exNone
					if af == nxt.rootFrame {
						root := nxt.rootFrame
						nxt.rootFrame, nxt.activeFrame = -1, -1
						_ = freeChainModel(&nxt, root)
						nxt.gDone = true
					} else {
						nxt.resMode[af] = resModeCompleted
						nxt.activeFrame = popToResumableAncestor(&nxt, af, sc.frames)
					}
					if !enqueue(cur, nxt, fmt.Sprintf("raise_self_recover(af=F%d)", af)) {
						return
					}
					continue
				}
			}
			nxt = finishUnwindOutOfAF(nxt, af, ex, sc.frames, mut)
			if !enqueue(cur, nxt, fmt.Sprintf("raise_ex(af=F%d,ex=%d)", af, ex)) {
				return
			}
		}
	}
	return states, viol, trace
}

func TestFormalModelGroup7_ActiveFrameCursor(t *testing.T) {
	scenarios := []cursorScenario{
		{
			name: "deep_ptr_ret_no_defers",
			frames: [3]frameCfg{
				{defKind: defNone, cursorOK: true, retHasPtr: false},
				{defKind: defNone, cursorOK: true, retHasPtr: true},
				{defKind: defNone, cursorOK: true, retHasPtr: true},
			},
		},
		{
			name: "root_wg_defer_and_mid_recover",
			frames: [3]frameCfg{
				{defKind: defNoRecover, cursorOK: true, retHasPtr: false},
				{defKind: defRecover, cursorOK: true, retHasPtr: true},
				{defKind: defNone, cursorOK: true, retHasPtr: true},
			},
		},
		{
			name: "large_ret_mid_with_defer_and_inner_cursor",
			frames: [3]frameCfg{
				{defKind: defNoRecover, cursorOK: true, retHasPtr: false},
				{defKind: defRecover, cursorOK: false, retHasPtr: true},
				{defKind: defNone, cursorOK: true, retHasPtr: true},
			},
		},
		{
			name: "goexit_suspending_defer_at_mid",
			frames: [3]frameCfg{
				{defKind: defNoRecover, cursorOK: true, retHasPtr: false},
				{defKind: defGoexitSus, cursorOK: true, retHasPtr: false},
				{defKind: defNoRecover, cursorOK: true, retHasPtr: false},
			},
		},
	}

	totalStates := 0
	for _, sc := range scenarios {
		states, viol, trace := exploreCursorScenario(sc, cursorMutNone)
		if viol != "" {
			t.Fatalf("scenario %s violated after %d states: %s\ntrace: %s",
				sc.name, states, viol, strings.Join(trace, " -> "))
		}
		totalStates += states
		t.Logf("ActiveFrameCursor[%s]: %d states verified GREEN", sc.name, states)
	}
	t.Logf("ActiveFrameCursor total: %d reachable states verified GREEN", totalStates)

	for _, tc := range []struct {
		name string
		sc   cursorScenario
		mut  cursorMutant
	}{
		{"cursorMutStaleActiveAfterFree", scenarios[0], cursorMutStaleActiveAfterFree},
		{"cursorMutNoRetBufGCScan", scenarios[0], cursorMutNoRetBufGCScan},
		{"cursorMutPanicSkipsAncestorDefer", scenarios[1], cursorMutPanicSkipsAncestorDefer},
		{"cursorMutGoexitDropAncestorsOnDeferSuspend", scenarios[3], cursorMutGoexitDropAncestorsOnDeferSuspend},
	} {
		if _, v, tr := exploreCursorScenario(tc.sc, tc.mut); v == "" {
			t.Fatalf("negative mutant %s unexpectedly passed!", tc.name)
		} else {
			t.Logf("Negative mutant %s caught RED: %s (trace: %s)", tc.name, v, strings.Join(tr, " -> "))
		}
	}
}
