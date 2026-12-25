package lower_test

import (
	"fmt"
	"slices"
	"testing"
)

type deferAction uint8

const (
	deferNormal deferAction = iota
	deferPanics
	deferGoexit
	deferRecovers
	deferCallHelper
	deferCallHelperThenRecover
)

type deferOutcome uint8

const (
	outNormalReturn deferOutcome = iota
	outUncaughtPanic
	outGoexit
)

type deferSite struct {
	bit       uint
	action    deferAction
	panicVal  string      // non-empty for deferPanics (optional; defaults to "panic")
	incResult bool        // models mutating a named return slot (e.g., result++)
	helper    *helperSpec // nested normal call invoked by deferCallHelper*
}

type helperSpec struct {
	initialExit  deferOutcome
	initialPanic string
	initResult   int
	sites        []deferSite
}

// exitRecord models one entry on Go's unified per-goroutine runtime._panic
// stack, where both panic(v) and runtime.Goexit() push ordered records onto
// the same LIFO stack so their exact causal order is preserved across nested
// frames and defers.
type exitRecord struct {
	goexit    bool
	recovered bool
	val       string
}

// goroutineExitState models G's unified ordered abnormal-exit stack (matching
// Go's runtime.g._panic linked list), shared across nested frames on G.
type goroutineExitState struct {
	exitStack []exitRecord
}

// recoverPanic runs inside the owner's directly deferred call. Its string
// result uses the model's non-empty panic labels, with "" denoting nil.
func (g *goroutineExitState) recoverPanic(ownerDepth int) string {
	if len(g.exitStack) <= ownerDepth {
		return ""
	}
	top := &g.exitStack[len(g.exitStack)-1]
	if top.goexit || top.recovered {
		return ""
	}
	top.recovered = true
	return top.val
}

// finishDefer runs when the deferred call has returned normally to its owner.
// The call can suspend between marking a panic recovered and returning here.
func (g *goroutineExitState) finishDefer(ownerDepth int) {
	i := len(g.exitStack)
	if i <= ownerDepth || !g.exitStack[i-1].recovered {
		return
	}
	for i > ownerDepth && !g.exitStack[i-1].goexit {
		i--
	}
	g.exitStack = g.exitStack[:i]
}

type frameDeferResult struct {
	executed        []uint
	recovered       []string
	finalOutcome    deferOutcome
	finalPanic      string
	committedRetOut bool
	retOutVal       int
	helperRetVal    int
	helperRecovered []string
}

// runFrameDefer models Go's per-frame open-coded defer execution on goroutine g:
//   - Each frame records its own entry depth `baseDepth := len(g.exitStack)` on
//     G's unified ordered exitStack (matching Go's runtime._panic stack where
//     both panic(v) and runtime.Goexit() push ordered records). A normal helper
//     called from an outer defer enters with len(g.exitStack) == baseDepth
//     (not unwinding), regardless of outer panics or Goexit records below baseDepth.
//   - When frameScoped == true (the sound Go runtime.gopanic / gorecover /
//     recovery spec):
//     1. recover() succeeds iff len(g.exitStack) > baseDepth AND the top
//     record is an unrecovered panic. A later Goexit hides an earlier panic,
//     while a panic raised after Goexit is recoverable.
//     2. Recovery marks the active panic. When the deferred call returns,
//     the owner removes it and any superseded panics, stopping at the
//     nearest Goexit record or baseDepth -- NEVER clearing a prior Goexit
//     record and NEVER touching outer frames' records (< baseDepth).
//     3. *retOut is committed iff len(g.exitStack) == baseDepth after all of
//     THIS frame's defers finish (so a normal helper returns its value
//     while any unrecovered panic or pending Goexit above baseDepth
//     suppresses *retOut and continues unwinding into the caller).
//   - When frameScoped == false (negative mutant modeling the rejected G-global
//     design), recover() and *retOut consult G's raw global exitStack depth (0)
//     instead of baseDepth, falsely stealing outer panics or suppressing a
//     normal helper's *retOut.
func runFrameDefer(
	g *goroutineExitState,
	sites []deferSite,
	initialExit deferOutcome,
	initialPanic string,
	initResult int,
	hasRetOut bool,
	clearBeforeCall bool,
	frameScoped bool,
) (res frameDeferResult, err error) {
	var mask uint64
	byBit := make(map[uint]deferSite, len(sites))
	maxBit := uint(0)
	for _, s := range sites {
		mask |= 1 << s.bit
		byBit[s.bit] = s
		if s.bit >= maxBit {
			maxBit = s.bit + 1
		}
	}

	baseDepth := len(g.exitStack)
	switch initialExit {
	case outUncaughtPanic:
		pv := initialPanic
		if pv == "" {
			pv = "initial"
		}
		g.exitStack = append(g.exitStack, exitRecord{val: pv})
	case outGoexit:
		g.exitStack = append(g.exitStack, exitRecord{goexit: true})
	}

	namedResult := initResult
	frameOutcome := func() (deferOutcome, string) {
		if len(g.exitStack) > baseDepth {
			top := g.exitStack[len(g.exitStack)-1]
			if top.goexit {
				return outGoexit, ""
			}
			return outUncaughtPanic, top.val
		}
		return outNormalReturn, ""
	}

	ownerDepth := baseDepth
	if !frameScoped {
		ownerDepth = 0
	}
	for mask != 0 {
		pending := mask
		for b := int(maxBit) - 1; b >= 0; b-- {
			bit := uint(b)
			if (mask & (1 << bit)) == 0 {
				continue
			}
			if clearBeforeCall {
				mask &^= 1 << bit
			}
			res.executed = append(res.executed, bit)
			site := byBit[bit]
			switch site.action {
			case deferNormal:
				if !clearBeforeCall {
					mask &^= 1 << bit
				}
				if site.incResult {
					namedResult++
				}
			case deferPanics:
				pv := site.panicVal
				if pv == "" {
					pv = "panic"
				}
				g.exitStack = append(g.exitStack, exitRecord{val: pv})
				goto reenter
			case deferGoexit:
				g.exitStack = append(g.exitStack, exitRecord{goexit: true})
				goto reenter
			case deferRecovers:
				if !clearBeforeCall {
					mask &^= 1 << bit
				}
				res.recovered = append(res.recovered, g.recoverPanic(ownerDepth))
				if site.incResult {
					namedResult++
				}
			case deferCallHelper, deferCallHelperThenRecover:
				if !clearBeforeCall {
					mask &^= 1 << bit
				}
				if site.helper != nil {
					hRes, hErr := runFrameDefer(g, site.helper.sites, site.helper.initialExit, site.helper.initialPanic, site.helper.initResult, true, clearBeforeCall, frameScoped)
					if hErr != nil {
						return res, hErr
					}
					res.helperRecovered = append(res.helperRecovered, hRes.recovered...)
					if hRes.finalOutcome != outNormalReturn {
						// Helper unwound via panic and/or Goexit, leaving its exact
						// causal exitStack entries above baseDepth. Abort this defer
						// body and continue draining remaining parent defers.
						goto reenter
					}
					if !hRes.committedRetOut {
						return res, fmt.Errorf("normal helper failed to commit retOut while outer frame was unwinding")
					}
					res.helperRetVal = hRes.retOutVal
				}
				if site.action == deferCallHelperThenRecover {
					res.recovered = append(res.recovered, g.recoverPanic(ownerDepth))
				}
			}
			g.finishDefer(ownerDepth)
		}
	reenter:
		if mask == pending {
			return res, fmt.Errorf("defer runner made no progress (mask=0x%x, executed=%v)", mask, res.executed)
		}
	}

	res.finalOutcome, res.finalPanic = frameOutcome()
	shouldCommit := len(g.exitStack) == baseDepth
	if !frameScoped {
		shouldCommit = len(g.exitStack) == 0
	}
	if shouldCommit && hasRetOut {
		res.committedRetOut = true
		res.retOutVal = namedResult
	}
	return res, nil
}

func runOpenCodedDefer(
	sites []deferSite,
	initialExit deferOutcome,
	clearBeforeCall bool,
) (executed []uint, recovered []string, finalOutcome deferOutcome, finalPanic string, err error) {
	g := &goroutineExitState{}
	res, err := runFrameDefer(g, sites, initialExit, "", 0, false, clearBeforeCall, true)
	return res.executed, res.recovered, res.finalOutcome, res.finalPanic, err
}

func runFormalDeferModelSubtests(t *testing.T) {
	t.Helper()

	t.Run("NormalAndNestedPanicAndRecoverAndGoexit", func(t *testing.T) {
		got, rec, out, fp, err := runOpenCodedDefer([]deferSite{
			{bit: 0, action: deferNormal}, {bit: 1, action: deferNormal}, {bit: 2, action: deferNormal},
		}, outNormalReturn, true)
		if err != nil || out != outNormalReturn || fp != "" || len(rec) != 0 || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("normal defer got (%v, %v, %v, %q, %v), want ([2 1 0], [], normal, \"\", nil)", got, rec, out, fp, err)
		}

		got, rec, out, fp, err = runOpenCodedDefer([]deferSite{
			{bit: 0, action: deferNormal}, {bit: 1, action: deferRecovers}, {bit: 2, action: deferPanics, panicVal: "inner"},
		}, outUncaughtPanic, true)
		if err != nil || out != outNormalReturn || fp != "" || !slices.Equal(rec, []string{"inner"}) || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("nested panic+recover got (%v, %v, %v, %q, %v), want ([2 1 0], [inner], normal, \"\", nil)", got, rec, out, fp, err)
		}

		got, rec, out, fp, err = runOpenCodedDefer([]deferSite{
			{bit: 0, action: deferNormal}, {bit: 1, action: deferRecovers}, {bit: 2, action: deferNormal},
		}, outGoexit, true)
		if err != nil || out != outGoexit || fp != "" || !slices.Equal(rec, []string{""}) || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("Goexit defer recover got (%v, %v, %v, %q, %v), want ([2 1 0], [\"\"], Goexit, \"\", nil)", got, rec, out, fp, err)
		}
	})

	t.Run("GoexitDeferRaisesInnerPanic_RecoveredAndUncaught", func(t *testing.T) {
		got, rec, out, fp, err := runOpenCodedDefer([]deferSite{
			{bit: 0, action: deferNormal},
			{bit: 1, action: deferRecovers},
			{bit: 2, action: deferPanics, panicVal: "inner"},
		}, outGoexit, true)
		if err != nil || out != outGoexit || fp != "" || !slices.Equal(rec, []string{"inner"}) || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("Goexit+innerPanic+outerRecover got (%v, %v, %v, %q, %v), want ([2 1 0], [inner], Goexit, \"\", nil)", got, rec, out, fp, err)
		}

		got, rec, out, fp, err = runOpenCodedDefer([]deferSite{
			{bit: 0, action: deferNormal},
			{bit: 1, action: deferNormal},
			{bit: 2, action: deferPanics, panicVal: "inner"},
		}, outGoexit, true)
		if err != nil || out != outUncaughtPanic || fp != "inner" || len(rec) != 0 || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("Goexit+innerPanic+noRecover got (%v, %v, %v, %q, %v), want ([2 1 0], [], uncaughtPanic, \"inner\", nil)", got, rec, out, fp, err)
		}
	})

	t.Run("OuterUnwindCallsNormalHelperWithOwnDefer_PanicAndGoexit", func(t *testing.T) {
		helper := &helperSpec{
			initialExit: outNormalReturn,
			initResult:  41,
			sites:       []deferSite{{bit: 0, action: deferRecovers, incResult: true}},
		}
		helperSelfPanic := &helperSpec{
			initialExit:  outUncaughtPanic,
			initialPanic: "helper_inner",
			initResult:   41,
			sites:        []deferSite{{bit: 0, action: deferRecovers, incResult: true}},
		}

		g1 := &goroutineExitState{}
		res1, err := runFrameDefer(g1, []deferSite{
			{bit: 0, action: deferCallHelperThenRecover, helper: helper},
		}, outUncaughtPanic, "outer", 0, true, true, true)
		if err != nil {
			t.Fatalf("outer panic + helper failed: %v", err)
		}
		if !slices.Equal(res1.helperRecovered, []string{""}) || res1.helperRetVal != 42 {
			t.Fatalf("outer panic: helper got (recovered=%v, ret=%d), want ([\"\"], 42)", res1.helperRecovered, res1.helperRetVal)
		}
		if !slices.Equal(res1.recovered, []string{"outer"}) || res1.finalOutcome != outNormalReturn || !res1.committedRetOut {
			t.Fatalf("outer panic: outer frame got (recovered=%v, outcome=%v, committed=%v), want ([outer], normal, true)",
				res1.recovered, res1.finalOutcome, res1.committedRetOut)
		}

		g1b := &goroutineExitState{}
		res1b, err := runFrameDefer(g1b, []deferSite{
			{bit: 0, action: deferCallHelperThenRecover, helper: helperSelfPanic},
		}, outUncaughtPanic, "outer", 0, true, true, true)
		if err != nil {
			t.Fatalf("outer panic + self-recovering helper failed: %v", err)
		}
		if !slices.Equal(res1b.helperRecovered, []string{"helper_inner"}) || res1b.helperRetVal != 42 {
			t.Fatalf("outer panic + self-recovering helper: got (%v, %d), want ([helper_inner], 42)", res1b.helperRecovered, res1b.helperRetVal)
		}
		if !slices.Equal(res1b.recovered, []string{"outer"}) || res1b.finalOutcome != outNormalReturn || !res1b.committedRetOut {
			t.Fatalf("outer panic + self-recovering helper: outer got (%v, %v, %v), want ([outer], normal, true)",
				res1b.recovered, res1b.finalOutcome, res1b.committedRetOut)
		}

		g2 := &goroutineExitState{}
		res2, err := runFrameDefer(g2, []deferSite{
			{bit: 0, action: deferCallHelper, helper: helper},
		}, outGoexit, "", 0, true, true, true)
		if err != nil {
			t.Fatalf("outer Goexit + helper failed: %v", err)
		}
		if !slices.Equal(res2.helperRecovered, []string{""}) || res2.helperRetVal != 42 {
			t.Fatalf("outer Goexit: helper got (recovered=%v, ret=%d), want ([\"\"], 42)", res2.helperRecovered, res2.helperRetVal)
		}
		if res2.finalOutcome != outGoexit || res2.committedRetOut {
			t.Fatalf("outer Goexit: outer frame got (outcome=%v, committed=%v), want (Goexit, false)",
				res2.finalOutcome, res2.committedRetOut)
		}

		gm1 := &goroutineExitState{}
		resM1, errM1 := runFrameDefer(gm1, []deferSite{
			{bit: 0, action: deferCallHelperThenRecover, helper: helper},
		}, outUncaughtPanic, "outer", 0, true, true, false)
		if errM1 == nil && slices.Equal(resM1.helperRecovered, []string{""}) && slices.Equal(resM1.recovered, []string{"outer"}) {
			t.Fatalf("Global-G mutant unexpectedly preserved panic isolation: helperRec=%v outerRec=%v", resM1.helperRecovered, resM1.recovered)
		}
		gm2 := &goroutineExitState{}
		if _, errM2 := runFrameDefer(gm2, []deferSite{
			{bit: 0, action: deferCallHelper, helper: helper},
		}, outGoexit, "", 0, true, true, false); errM2 == nil {
			t.Fatal("Global-G mutant unexpectedly allowed helper to commit *retOut under outer Goexit")
		}
	})

	t.Run("HelperGoexitOrdering_PanicThenGoexitAndGoexitThenInnerPanic", func(t *testing.T) {
		helperGoexit := &helperSpec{initialExit: outGoexit}
		gA := &goroutineExitState{}
		resA, err := runFrameDefer(gA, []deferSite{
			{bit: 0, action: deferRecovers},
			{bit: 1, action: deferCallHelper, helper: helperGoexit},
		}, outUncaughtPanic, "outer", 10, true, true, true)
		if err != nil {
			t.Fatalf("Row A (outer panic -> helper Goexit -> recover) failed: %v", err)
		}
		if !slices.Equal(resA.recovered, []string{""}) || resA.finalOutcome != outGoexit || resA.committedRetOut {
			t.Fatalf("Row A got (recovered=%v, outcome=%v, committed=%v), want ([\"\"], Goexit, false)",
				resA.recovered, resA.finalOutcome, resA.committedRetOut)
		}

		helperGoexitThenInnerPanic := &helperSpec{
			initialExit: outGoexit,
			sites:       []deferSite{{bit: 0, action: deferPanics, panicVal: "inner"}},
		}
		gB := &goroutineExitState{}
		resB, err := runFrameDefer(gB, []deferSite{
			{bit: 0, action: deferRecovers},
			{bit: 1, action: deferCallHelper, helper: helperGoexitThenInnerPanic},
		}, outNormalReturn, "", 42, true, true, true)
		if err != nil {
			t.Fatalf("Row B (outer normal -> helper Goexit + inner panic -> recover) failed: %v", err)
		}
		if !slices.Equal(resB.recovered, []string{"inner"}) || resB.finalOutcome != outGoexit || resB.committedRetOut {
			t.Fatalf("Row B got (recovered=%v, outcome=%v, committed=%v), want ([inner], Goexit, false)",
				resB.recovered, resB.finalOutcome, resB.committedRetOut)
		}

		gC := &goroutineExitState{}
		resC, err := runFrameDefer(gC, []deferSite{
			{bit: 0, action: deferRecovers},
			{bit: 1, action: deferRecovers},
			{bit: 2, action: deferCallHelper, helper: helperGoexitThenInnerPanic},
		}, outUncaughtPanic, "outer", 10, true, true, true)
		if err != nil {
			t.Fatalf("Row C (outer panic -> helper Goexit + inner panic -> recover twice) failed: %v", err)
		}
		if !slices.Equal(resC.recovered, []string{"inner", ""}) || resC.finalOutcome != outGoexit || resC.committedRetOut {
			t.Fatalf("Row C got (recovered=%v, outcome=%v, committed=%v), want ([inner \"\"], Goexit, false)",
				resC.recovered, resC.finalOutcome, resC.committedRetOut)
		}
	})

	t.Run("RecoverThenSuspendBeforeDeferredCallReturns", func(t *testing.T) {
		first := make(chan any)
		resume := make(chan struct{})
		second := make(chan any, 1)
		result := make(chan int, 1)
		go func() {
			result <- func() (n int) {
				n = 41
				defer func() {
					first <- recover()
					<-resume
					second <- recover()
					n++
				}()
				panic("outer")
			}()
		}()
		firstValue := <-first
		close(resume)
		secondValue := <-second
		if n := <-result; firstValue != "outer" || secondValue != nil || n != 42 {
			t.Fatalf("stock Go recover calls = (%v, %v), result = %d", firstValue, secondValue, n)
		}

		g := goroutineExitState{exitStack: []exitRecord{{val: "outer"}}}
		const ownerDepth, deferredCallDepth = 0, 1
		if got := g.recoverPanic(ownerDepth); got != firstValue {
			t.Fatalf("first recover = %q, want %v", got, firstValue)
		}
		if depth := len(g.exitStack); depth != deferredCallDepth {
			t.Fatalf("exit depth while D is suspended = %d, want %d", depth, deferredCallDepth)
		}
		if got := g.recoverPanic(ownerDepth); got != "" {
			t.Fatalf("second recover = %q, want no active panic", got)
		}
		g.finishDefer(ownerDepth)
		if depth := len(g.exitStack); depth != ownerDepth {
			t.Fatalf("exit depth after D returned to F = %d, want %d", depth, ownerDepth)
		}
	})

	t.Run("AllMaskBitsMayReenter", func(t *testing.T) {
		sites := make([]deferSite, 64)
		for i := range sites {
			sites[i] = deferSite{bit: uint(i), action: deferPanics, panicVal: "nested"}
		}
		sites[0].action = deferRecovers
		got, rec, out, _, err := runOpenCodedDefer(sites, outNormalReturn, true)
		if err != nil || out != outNormalReturn || !slices.Equal(rec, []string{"nested"}) || len(got) != len(sites) {
			t.Fatalf("64-site drain: executed=%v recover=%v outcome=%v err=%v", got, rec, out, err)
		}
		for i, bit := range got {
			if bit != uint(len(sites)-1-i) {
				t.Fatalf("executed[%d] = %d, want %d", i, bit, len(sites)-1-i)
			}
		}
	})

	t.Run("Mutant1_ClearBitAfterCallLoopsOnNestedPanic", func(t *testing.T) {
		if _, _, _, _, err := runOpenCodedDefer([]deferSite{
			{bit: 0, action: deferNormal}, {bit: 1, action: deferPanics, panicVal: "loop"},
		}, outNormalReturn, false); err == nil {
			t.Fatal("Mutant 1 (clear bit after call) failed to be caught on nested panic")
		}
	})
}
