// Formal Verification (Group 8 - Defer & Real LIR CFG Shadow-Stack LIFO Checker):
//  1. Open-coded defer bitmask runner under normal return, nested panic, recover,
//     and runtime.Goexit() (pairs with verify/lean/Defer.lean).
//  2. Independent REAL `*lir.CGU` CFG LIFO shadow-stack identity checker
//     (`verifyLIRShadowFrameBalance`): consumes real `*lir.Func` blocks, normal
//     AND unwind edges, `OpStackAlloc` frame handles, 2-operand `OpCall`
//     (`runtime.gcPush*(tls, frame)` / `runtime.gcPop(tls, frame)`, matching
//     Proposal 02's LIR calling convention), `OpLandingPad`, `BlockRet`, and
//     `OpResume` — verifying exact LIFO frame-handle identity (`ArgID(1)`) at
//     every pop and CFG merge!
//  3. Negative mutants on BOTH open-coded defer runner and real `*lir.CGU` CFGs:
//     - Mutant 1: Clear defer bit AFTER invoking defer -> infinite loop on nested panic.
//     - Mutant 2 (Real LIR): Premature `runtime.gcPop(tls, outer)` inside an internal-
//     continuing landingpad BEFORE deferred Go call -> rejected by CFG balance checker!
//     - Mutant 3 (Real LIR): Missing `runtime.gcPop(tls, outer)` on frame-exiting unwind
//     (`OpResume`) -> rejected by CFG balance checker!
//     - Mutant 4 (Real LIR): Unbalanced shadow stack across diamond CFG merge
//     -> rejected by CFG balance checker!
//     - Mutant 5 (Real LIR): Swapped LIFO pop order sharing identical `tls`
//     (`gcPush1(tls, A), gcPush1(tls, B), gcPop(tls, A), gcPop(tls, B)`) -> passes
//     `CGU.Verify()` and integer depth, REJECTED by LIFO frame-identity (`ArgID(1)`) checker!
//     - Mutant 6 (Real LIR): Malformed 1-operand `runtime.gcPush1(frame)` omitting
//     the required TLS operand -> REJECTED by 2-arg ABI check!
package lower_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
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
//     nearest Goexit record or baseDepth — NEVER clearing a prior Goexit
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

// verifyLIRShadowFrameBalance walks a REAL `*lir.Func` CFG from EntryBlock along
// EVERY normal and unwind edge, enforcing Proposal 02's documented 2-operand
// shadow-stack helper ABI and tracking an explicit LIFO stack of pushed frame
// operand IDs (`[]ssa.ValueID`), NOT merely an integer counter:
//   - `runtime.gcPush*(tls, frame)`: requires `NumArgs() == 2` with valid
//     `tls = ArgID(0)` and `frame = ArgID(1)`, pushing `frame` onto the LIFO stack;
//   - `runtime.gcPop(tls, frame)`: requires `NumArgs() == 2` with valid
//     `tls = ArgID(0)` and `frame = ArgID(1)`, non-empty stack, AND `top == frame`
//     (rejecting out-of-order pops like `push(tls, A), push(tls, B), pop(tls, A),
//     pop(tls, B)` even when all calls share the same `tls` and depth stays >= 0!);
//   - Any Go defer/safepoint call marked in `requiresRootedCall`: requires `len(stack) >= 1`;
//   - `BlockRet` (normal exit) and `OpResume` (frame-exiting unwind): require `len(stack) == 0`;
//   - Any CFG merge block: all incoming normal and unwind edges MUST agree on the
//     exact ordered active frame stack (`slices.Equal`).
//
// Crucially, for a BlockInvoke terminator calling a Go function, the active
// shadow-frame stack entering BOTH the normal successor AND the unwind successor
// is the stack at the invoke site (so an internal-continuing landingpad keeps the
// outer frame active while pushing/popping temporary unwind roots and running
// deferred Go calls, popping the outer frame ONLY on true frame exit!).
func verifyLIRShadowFrameBalance(f *lir.Func, requiresRootedCall map[string]bool) error {
	if f == nil || f.NumBlocks() == 0 {
		return nil
	}
	inStack := make([][]ssa.ValueID, f.NumBlocks())
	visited := make([]bool, f.NumBlocks())

	entry := f.EntryBlock()
	inStack[entry] = nil
	visited[entry] = true
	queue := []ssa.BlockID{entry}

	for head := 0; head < len(queue); head++ {
		bid := queue[head]
		b := f.Block(bid)
		stack := slices.Clone(inStack[bid])

		for vi := range b.NumValues() {
			v := f.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpCall, lir.OpCallIndirect:
				switch {
				case strings.HasPrefix(v.AuxSym, "runtime.gcPush"):
					if v.NumArgs() != 2 || v.ArgID(0) == ssa.NoValue || v.ArgID(1) == ssa.NoValue {
						return fmt.Errorf("%s %s %s: %s requires 2 operands (tls, frame), got %d", f.Spec.Sym, bid, v.ID, v.AuxSym, v.NumArgs())
					}
					stack = append(stack, v.ArgID(1))
				case v.AuxSym == "runtime.gcPop":
					if v.NumArgs() != 2 || v.ArgID(0) == ssa.NoValue || v.ArgID(1) == ssa.NoValue {
						return fmt.Errorf("%s %s %s: runtime.gcPop requires 2 operands (tls, frame), got %d", f.Spec.Sym, bid, v.ID, v.NumArgs())
					}
					frameID := v.ArgID(1)
					if len(stack) == 0 {
						return fmt.Errorf("%s %s %s: runtime.gcPop(tls=%s, frame=%s) underflow (empty stack)", f.Spec.Sym, bid, v.ID, v.ArgID(0), frameID)
					}
					top := stack[len(stack)-1]
					if top != frameID {
						return fmt.Errorf("%s %s %s: runtime.gcPop(tls=%s, frame=%s) violates LIFO order (top of shadow stack is %s, full stack=%v)",
							f.Spec.Sym, bid, v.ID, v.ArgID(0), frameID, top, stack)
					}
					stack = stack[:len(stack)-1]
				default:
					if requiresRootedCall[v.AuxSym] && len(stack) < 1 {
						return fmt.Errorf("%s %s %s: Go call %q executed without active shadow frame (stack=%v)",
							f.Spec.Sym, bid, v.ID, v.AuxSym, stack)
					}
				}
			case lir.OpResume:
				if len(stack) != 0 {
					return fmt.Errorf("%s %s %s: OpResume (frame-exiting unwind) leaves leaked shadow frame(s) %v",
						f.Spec.Sym, bid, v.ID, stack)
				}
			}
		}

		if b.Kind() == lir.BlockRet && len(stack) != 0 {
			return fmt.Errorf("%s %s: BlockRet leaves leaked shadow frame(s) %v",
				f.Spec.Sym, bid, stack)
		}

		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if !visited[succ] {
				visited[succ] = true
				inStack[succ] = slices.Clone(stack)
				queue = append(queue, succ)
			} else if !slices.Equal(inStack[succ], stack) {
				return fmt.Errorf("%s %s -> %s: mismatched shadow frame stack at CFG merge (%v vs %v)",
					f.Spec.Sym, bid, succ, stack, inStack[succ])
			}
		}
	}
	return nil
}

type deferLIRMutant uint8

const (
	deferLIRValid deferLIRMutant = iota
	deferLIRPrematurePopInLPad
	deferLIROmitPopOnResume
	deferLIRUnbalancedDiamond
	deferLIRSwappedFramePopOrder
	deferLIRMissingTLSArg
)

// buildDeferCleanupLIR constructs a REAL *lir.CGU following Proposal 02's exact
// 2-operand `gcPush1(tls, frame)` / `gcPop(tls, frame)` calling convention with
// a single shared `tls` param and explicit `OpStackAlloc` shadow-frame handles
// (`outerSlot`, `tempExSlot`):
//   - Entry: tls, recovered, outerSlot, tempExSlot, gcPush1(tls, outerSlot),
//     invoke callee.MayPanic -> (bNorm, bLPad)
//   - bNorm: call demo.defer0, gcPop(tls, outerSlot), ret
//   - bLPad (internal-continuing landingpad): OpLandingPad, nested gcPush1(tls, tempExSlot),
//     gcPop(tls, tempExSlot) (LIFO!), call demo.defer0, branch on recovered -> (bRecExit, bUnwExit)
//   - bRecExit (recovered normal return): gcPop(tls, outerSlot), ret
//   - bUnwExit (frame-exiting unwind): gcPop(tls, outerSlot), OpResume, BlockUnreachable
func buildDeferCleanupLIR(t *testing.T, mut deferLIRMutant) (*lir.CGU, *lir.Func) {
	t.Helper()
	cgu := lir.NewCGU("formal.defer.lir", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "formal.defer.WithCleanup",
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i1}}},
	})
	bEntry := f.AddBlock()
	bNorm := f.AddBlock()
	bLPad := f.AddBlock()
	bRecExit := f.AddBlock()
	bUnwExit := f.AddBlock()

	tls := f.AddValue(bEntry, lir.OpParam, ptrT, 0, "tls")
	recovered := f.AddValue(bEntry, lir.OpParam, i1, 1, "recovered")
	outerSlot := f.AddValue(bEntry, lir.OpStackAlloc, ptrT, 24, "outer_gc_slot")
	tempExSlot := f.AddValue(bEntry, lir.OpStackAlloc, ptrT, 24, "temp_ex_root_slot")
	if mut == deferLIRMissingTLSArg {
		// Mutant 6: passes only 1 operand (omitting tls) -> rejected by 2-arg ABI check!
		_ = f.AddValue(bEntry, lir.OpCall, voidT, 0, "runtime.gcPush1", outerSlot)
	} else {
		_ = f.AddValue(bEntry, lir.OpCall, voidT, 0, "runtime.gcPush1", tls, outerSlot)
	}
	inv := f.AddValue(bEntry, lir.OpCall, voidT, 0, "callee.MayPanic")
	f.SetBlock(bEntry, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bLPad})

	// Normal successor: run defer, pop outer shadow frame, return.
	_ = f.AddValue(bNorm, lir.OpCall, voidT, 0, "demo.defer0")
	if mut != deferLIRUnbalancedDiamond {
		_ = f.AddValue(bNorm, lir.OpCall, voidT, 0, "runtime.gcPop", tls, outerSlot)
		f.SetBlock(bNorm, lir.BlockRet, nil, nil)
	} else {
		// Mutant 4: bNorm jumps to bRecExit WITHOUT popping while bLPad pops before bRecExit!
		f.SetBlock(bNorm, lir.BlockPlain, nil, []ssa.BlockID{bRecExit})
	}

	// Internal-continuing landingpad:
	//   - Valid path pushes nested `tempExSlot`, pops `tempExSlot` in LIFO order,
	//     and keeps `outerSlot` active across `demo.defer0`!
	lp := f.AddValue(bLPad, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
	switch mut {
	case deferLIRPrematurePopInLPad:
		// Mutant 2: pops outer shadow frame BEFORE running deferred Go call!
		_ = f.AddValue(bLPad, lir.OpCall, voidT, 0, "runtime.gcPop", tls, outerSlot)
	case deferLIRSwappedFramePopOrder:
		// Mutant 5: gcPush1(tls, outer), gcPush1(tls, temp), gcPop(tls, outer), gcPop(tls, temp)
		// -> shares identical `tls` and ends at depth 0, yet violates LIFO frame identity!
		_ = f.AddValue(bLPad, lir.OpCall, voidT, 0, "runtime.gcPush1", tls, tempExSlot)
		_ = f.AddValue(bLPad, lir.OpCall, voidT, 0, "runtime.gcPop", tls, outerSlot)
	default:
		// Reference: nested LIFO push(tls, tempExSlot) -> pop(tls, tempExSlot) while outerSlot stays active.
		_ = f.AddValue(bLPad, lir.OpCall, voidT, 0, "runtime.gcPush1", tls, tempExSlot)
		_ = f.AddValue(bLPad, lir.OpCall, voidT, 0, "runtime.gcPop", tls, tempExSlot)
	}
	_ = f.AddValue(bLPad, lir.OpCall, voidT, 0, "demo.defer0")
	if mut == deferLIRUnbalancedDiamond {
		_ = f.AddValue(bLPad, lir.OpCall, voidT, 0, "runtime.gcPop", tls, outerSlot)
	}
	f.SetBlock(bLPad, lir.BlockIf, []ssa.ValueID{recovered}, []ssa.BlockID{bRecExit, bUnwExit})

	// Recovered exit: pop remaining active frame and return.
	switch mut {
	case deferLIRPrematurePopInLPad, deferLIRUnbalancedDiamond:
		// already popped
	case deferLIRSwappedFramePopOrder:
		_ = f.AddValue(bRecExit, lir.OpCall, voidT, 0, "runtime.gcPop", tls, tempExSlot)
	default:
		_ = f.AddValue(bRecExit, lir.OpCall, voidT, 0, "runtime.gcPop", tls, outerSlot)
	}
	f.SetBlock(bRecExit, lir.BlockRet, nil, nil)

	// Frame-exiting unwind: pop remaining active frame BEFORE OpResume (unless omitPopOnResume mutant!).
	switch mut {
	case deferLIRPrematurePopInLPad, deferLIROmitPopOnResume, deferLIRUnbalancedDiamond:
		// omitted or already popped
	case deferLIRSwappedFramePopOrder:
		_ = f.AddValue(bUnwExit, lir.OpCall, voidT, 0, "runtime.gcPop", tls, tempExSlot)
	default:
		_ = f.AddValue(bUnwExit, lir.OpCall, voidT, 0, "runtime.gcPop", tls, outerSlot)
	}
	_ = f.AddValue(bUnwExit, lir.OpResume, voidT, 0, "", lp)
	f.SetBlock(bUnwExit, lir.BlockUnreachable, nil, nil)

	// All variants are structurally valid physical LIR!
	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify failed on test LIR: %v", err)
	}
	return cgu, f
}

// TestFormalGroup8_OpenCodedDeferAndLandingPadBalance verifies open-coded defer
// LIFO once-only semantics AND runs the real *lir.CGU CFG LIFO shadow-stack
// identity checker (2-arg `(tls, frame)` ABI) on valid and mutated LIR functions.
func TestFormalGroup8_OpenCodedDeferAndLandingPadBalance(t *testing.T) {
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
		// Case A: during runtime.Goexit(), inner defer panics("inner") and an outer
		// defer calls recover() -> observes "inner", then continues original Goexit
		// (NEVER outNormalReturn!).
		got, rec, out, fp, err := runOpenCodedDefer([]deferSite{
			{bit: 0, action: deferNormal},
			{bit: 1, action: deferRecovers},
			{bit: 2, action: deferPanics, panicVal: "inner"},
		}, outGoexit, true)
		if err != nil || out != outGoexit || fp != "" || !slices.Equal(rec, []string{"inner"}) || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("Goexit+innerPanic+outerRecover got (%v, %v, %v, %q, %v), want ([2 1 0], [inner], Goexit, \"\", nil)", got, rec, out, fp, err)
		}

		// Case B: during runtime.Goexit(), inner defer panics("inner") and NO outer
		// defer recovers -> uncaught panic "inner" supersedes Goexit (exit code 2).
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
		// Go 1.27.4 verified contract: an outer defer calls a normal helper returning
		// named result 41 whose own defer suspends, calls recover(), and increments
		// result to 42. Because the helper frame itself is NOT unwinding, helper's
		// recover() MUST observe nil and helper MUST commit 42 to its own *retOut!
		helper := &helperSpec{
			initialExit: outNormalReturn,
			initResult:  41,
			sites: []deferSite{
				{bit: 0, action: deferRecovers, incResult: true},
			},
		}
		// Helper that raises and recovers its own panic while outer unwind is active:
		// must recover "helper_inner", commit 42, and preserve outer panic / Goexit.
		helperSelfPanic := &helperSpec{
			initialExit:  outUncaughtPanic,
			initialPanic: "helper_inner",
			initResult:   41,
			sites: []deferSite{
				{bit: 0, action: deferRecovers, incResult: true},
			},
		}

		// Row 1: outer frame unwinding panic("outer") -> helper's defer sees nil &
		// returns 42, and outer defer still recovers "outer"!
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

		// Row 1b: helper raises and recovers its own "helper_inner" during outer panic("outer") ->
		// helper commits 42 and outer defer still recovers "outer"!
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

		// Row 2: outer frame unwinding runtime.Goexit() -> helper's defer sees nil &
		// returns 42 to outer defer, then outer frame continues Goexit without committing outer retOut!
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

		// The frameScoped=false mutant checks g.exitStack from depth zero for
		// both recover() and *retOut, ignoring the helper's entry depth.
		//  - Under panic("outer"): helper's defer falsely steals "outer" (outer sees nil)!
		//  - Under Goexit: helper refuses to commit *retOut (returns error)!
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
		// Go 1.27.4 verified causal ordering between panic and runtime.Goexit()
		// across helper unwinds (matching Go's unified g._panic LIFO stack):
		//
		// Row A: parent panic("outer") -> defer calls helper -> helper calls Goexit() ->
		// parent's remaining defer calls recover(). Goexit supersedes "outer", so
		// remaining defer MUST observe recover() == nil, parent exits via outGoexit,
		// and parent MUST NOT commit *retOut.
		helperGoexit := &helperSpec{
			initialExit: outGoexit,
		}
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

		// Row B: parent normal return -> defer calls helper -> helper calls Goexit() ->
		// helper's defer panics("inner") -> parent's remaining defer calls recover().
		// Parent MUST recover "inner" AND continue the pending Goexit (NOT outNormalReturn,
		// and MUST NOT commit parent *retOut!).
		helperGoexitThenInnerPanic := &helperSpec{
			initialExit: outGoexit,
			sites: []deferSite{
				{bit: 0, action: deferPanics, panicVal: "inner"},
			},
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

		// Row C: parent panic("outer") -> defer calls helper -> helper calls Goexit() ->
		// helper's defer panics("inner") -> parent defer1 recovers("inner"), parent defer2
		// calls recover() -> observes ["inner", ""] (outer panic stays superseded by Goexit),
		// finalOutcome == outGoexit, committedRetOut == false.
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
		// Stock Go: the same deferred invocation continues after recover and a wait.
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

		// F is unwinding. Its deferred call D has entered at depth 1 and may
		// suspend after recovering F's panic, before control returns to F.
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

	rootedCalls := map[string]bool{
		"callee.MayPanic": true,
		"demo.defer0":     true,
	}

	t.Run("RealLIR_ValidNormalNestedTempAndResumeBalance", func(t *testing.T) {
		_, f := buildDeferCleanupLIR(t, deferLIRValid)
		if err := verifyLIRShadowFrameBalance(f, rootedCalls); err != nil {
			t.Fatalf("valid real LIR shadow-frame LIFO balance rejected: %v", err)
		}
	})

	t.Run("Mutant2_RealLIR_PrematureGCPopInInternalLandingPad", func(t *testing.T) {
		_, f := buildDeferCleanupLIR(t, deferLIRPrematurePopInLPad)
		err := verifyLIRShadowFrameBalance(f, rootedCalls)
		if err == nil {
			t.Fatal("Mutant 2 (premature gcPop before defer0 in internal landingpad) was not rejected")
		}
		t.Logf("Mutant 2 rejected cleanly on real *lir.Func: %v", err)
	})

	t.Run("Mutant3_RealLIR_MissingGCPopOnUnwindResume", func(t *testing.T) {
		_, f := buildDeferCleanupLIR(t, deferLIROmitPopOnResume)
		err := verifyLIRShadowFrameBalance(f, rootedCalls)
		if err == nil {
			t.Fatal("Mutant 3 (missing gcPop before OpResume) was not rejected")
		}
		t.Logf("Mutant 3 rejected cleanly on real *lir.Func: %v", err)
	})

	t.Run("Mutant4_RealLIR_UnbalancedDiamondMerge", func(t *testing.T) {
		_, f := buildDeferCleanupLIR(t, deferLIRUnbalancedDiamond)
		err := verifyLIRShadowFrameBalance(f, rootedCalls)
		if err == nil {
			t.Fatal("Mutant 4 (unbalanced shadow frame stack across CFG merge) was not rejected")
		}
		t.Logf("Mutant 4 rejected cleanly on real *lir.Func: %v", err)
	})

	t.Run("Mutant5_RealLIR_SwappedFramePopOrder", func(t *testing.T) {
		_, f := buildDeferCleanupLIR(t, deferLIRSwappedFramePopOrder)
		err := verifyLIRShadowFrameBalance(f, rootedCalls)
		if err == nil {
			t.Fatal("Mutant 5 (gcPush1(tls,A), gcPush1(tls,B), gcPop(tls,A), gcPop(tls,B)) was not rejected")
		}
		t.Logf("Mutant 5 rejected cleanly on real *lir.Func: %v", err)
	})

	t.Run("Mutant6_RealLIR_MissingTLSArg", func(t *testing.T) {
		_, f := buildDeferCleanupLIR(t, deferLIRMissingTLSArg)
		err := verifyLIRShadowFrameBalance(f, rootedCalls)
		if err == nil {
			t.Fatal("Mutant 6 (1-operand gcPush1 missing tls) was not rejected")
		}
		t.Logf("Mutant 6 rejected cleanly on real *lir.Func: %v", err)
	})
}
