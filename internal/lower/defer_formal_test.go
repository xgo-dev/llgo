// Formal Verification (Group 8 - Defer & Real LIR CFG Shadow-Stack LIFO Checker):
//  1. Open-coded defer bitmask runner under normal return, nested panic, recover,
//     and runtime.Goexit() (pairs with verify/lean/Defer.lean).
//  2. Independent REAL `*lir.CGU` CFG LIFO shadow-stack identity checker
//     (`verifyLIRShadowFrameBalance`): consumes real `*lir.Func` blocks, normal
//     AND unwind edges, `OpStackAlloc` frame handles, 2-operand `OpCall`
//     (`runtime.gcPush*(tls, frame)` / `runtime.gcPop(tls, frame)`, matching
//     Proposal 02's LIR calling convention), `OpLandingPad`, `BlockRet`, and
//     `OpResume` -- verifying exact LIFO frame-handle identity (`ArgID(1)`) at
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

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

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
				wantTLSArgs := 2
				if cs, ok := f.CallSig(v.ID); ok && len(cs.Params) > 0 && cs.Params[len(cs.Params)-1].IsSwiftSelf() {
					wantTLSArgs = 3
				}
				switch {
				case strings.HasPrefix(v.AuxSym, "runtime.gcPush"):
					if v.NumArgs() != wantTLSArgs || v.ArgID(0) == ssa.NoValue || v.ArgID(1) == ssa.NoValue {
						return fmt.Errorf("%s %s %s: %s requires %d operands (tls, frame[, swiftself]), got %d", f.Spec.Sym, bid, v.ID, v.AuxSym, wantTLSArgs, v.NumArgs())
					}
					stack = append(stack, v.ArgID(1))
				case v.AuxSym == "runtime.gcPop":
					if v.NumArgs() != wantTLSArgs || v.ArgID(0) == ssa.NoValue || v.ArgID(1) == ssa.NoValue {
						return fmt.Errorf("%s %s %s: runtime.gcPop requires %d operands (tls, frame[, swiftself]), got %d", f.Spec.Sym, bid, v.ID, wantTLSArgs, v.NumArgs())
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
	runFormalDeferModelSubtests(t)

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

// verifyLIRShadowTopRestore enforces the PR-1b non-defer EH-elision soundness
// invariant over a real *lir.Func:
//   - Every reachable OpLandingPad MUST restore tls.gcFrame BEFORE any call or
//     OpResume (atomically dropping any unwound non-deferring callee frames):
//   - If this function has an active shadow frame F on entry to the landingpad,
//     the landingpad MUST emit either OpStore(tls, F) (keeping F active) or
//     runtime.gcPop(tls, F) (exiting F's region) before any call.
//   - If this function has NO active shadow frame on entry to the landingpad,
//     entry block b0 MUST save savedTop = OpLoad(tls) before any push/invoke,
//     and the landingpad MUST emit OpStore(tls, savedTop) before any call.
func verifyLIRShadowTopRestore(f *lir.Func, isResumeTLS bool) error {
	if f == nil || f.NumBlocks() == 0 {
		return nil
	}
	if err := verifyLIRShadowFrameBalance(f, nil); err != nil {
		return err
	}

	tlsVals := make(map[ssa.ValueID]bool)
	savedTops := make(map[ssa.ValueID]bool)
	entry := f.EntryBlock()
	b0 := f.Block(entry)
	entryHasPushed := false
	for vi := range b0.NumValues() {
		v := f.Value(b0.ValueID(vi))
		if isResumeTLS && v.Op == lir.OpParam && v.AuxInt == 0 {
			tlsVals[v.ID] = true
		}
		if v.Op == lir.OpCall && v.AuxSym == "runtime.tlsPtr" {
			tlsVals[v.ID] = true
		}
		if v.Op == lir.OpCall && strings.HasPrefix(v.AuxSym, "runtime.gcPush") {
			entryHasPushed = true
		}
		if !entryHasPushed && v.Op == lir.OpLoad && v.NumArgs() == 1 && tlsVals[v.ArgID(0)] {
			savedTops[v.ID] = true
		}
	}

	// Collect per-block shadow frame stack and non-entry tlsPtr definitions.
	inStack := make([][]ssa.ValueID, f.NumBlocks())
	visited := make([]bool, f.NumBlocks())
	visited[entry] = true
	queue := []ssa.BlockID{entry}
	for head := 0; head < len(queue); head++ {
		bid := queue[head]
		b := f.Block(bid)
		stack := slices.Clone(inStack[bid])
		for vi := range b.NumValues() {
			v := f.Value(b.ValueID(vi))
			if v.Op == lir.OpCall {
				switch {
				case v.AuxSym == "runtime.tlsPtr":
					tlsVals[v.ID] = true
				case strings.HasPrefix(v.AuxSym, "runtime.gcPush"):
					stack = append(stack, v.ArgID(1))
				case v.AuxSym == "runtime.gcPop":
					stack = stack[:len(stack)-1]
				}
			}
		}
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if !visited[succ] {
				visited[succ] = true
				inStack[succ] = slices.Clone(stack)
				queue = append(queue, succ)
			}
		}
	}

	for bi := range f.NumBlocks() {
		bid := ssa.BlockID(bi)
		if !visited[bid] {
			continue
		}
		b := f.Block(bid)
		lpadIdx := -1
		for vi := range b.NumValues() {
			op := f.Value(b.ValueID(vi)).Op
			if op == lir.OpPhi {
				continue
			}
			if op == lir.OpLandingPad {
				lpadIdx = vi
			}
			break
		}
		if lpadIdx < 0 {
			continue
		}
		active := inStack[bid]
		restored := false
		for vi := lpadIdx + 1; vi < b.NumValues(); vi++ {
			v := f.Value(b.ValueID(vi))
			if len(active) > 0 {
				topFrame := active[len(active)-1]
				if v.Op == lir.OpStore && v.NumArgs() == 2 && tlsVals[v.ArgID(0)] && v.ArgID(1) == topFrame {
					restored = true
					break
				}
				if v.Op == lir.OpCall && v.AuxSym == "runtime.gcPop" && v.NumArgs() == 2 && tlsVals[v.ArgID(0)] && v.ArgID(1) == topFrame {
					restored = true
					break
				}
			} else {
				if v.Op == lir.OpStore && v.NumArgs() == 2 && tlsVals[v.ArgID(0)] && savedTops[v.ArgID(1)] {
					restored = true
					break
				}
			}
			if v.Op == lir.OpCall || v.Op == lir.OpCallIndirect || v.Op == lir.OpResume {
				break
			}
		}
		if !restored {
			if len(active) > 0 {
				return fmt.Errorf("%s %s: OpLandingPad with active shadow frame %s missing tls.gcFrame restore before call/resume",
					f.Spec.Sym, bid, active[len(active)-1])
			}
			return fmt.Errorf("%s %s: OpLandingPad without own shadow frame missing entry savedTop save + tls.gcFrame restore before call/resume",
				f.Spec.Sym, bid)
		}
	}
	return nil
}

// TestFormalDeferAndGCShadow verifies the PR-1b non-defer EH-elision + catch-site
// shadowTop restoration soundness contract on real lower.Run output and catches
// negative mutants that omit entry save or landingpad restore.
func TestFormalDeferAndGCShadow(t *testing.T) {
	pkg := goir.NewPackage("formal.p1b.gcshadow", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("callee.MayPanic", voidSig)
	pkg.NewFunc("demo.defer0", voidSig)
	symMayPanic := pkg.AddSymbol("callee.MayPanic")
	symDefer0 := pkg.AddSymbol("demo.defer0")

	// 1. Non-deferring function WITH live shadow root -> 0 BlockInvoke, 0 OpLandingPad, 0 OpResume.
	nonDeferSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbND := pkg.NewFuncBuilder("formal.p1b.gcshadow.NonDeferWithRoot", nonDeferSig)
	nd0 := fbND.NewBlock()
	ndm0 := fbND.InitMem()
	ndP := fbND.Param(0)
	_, ndm1 := nd0.AddCall(ndm0, symMayPanic, nil)
	ndV, _ := nd0.AddMemOp(goir.OpLoad, ndm1.ID(), 0, 0, 0, []goir.TypeID{i64T}, ndP)
	nd0.Set(goir.Ret(ndV[0].ID()))
	pkg.AddFunc(fbND)

	// 2. Deferring function WITH its own shadow frame (Case A).
	fbWith := pkg.NewFuncBuilder("formal.p1b.gcshadow.DeferWithShadowFrame", nonDeferSig)
	w0 := fbWith.NewBlock()
	wm0 := fbWith.InitMem()
	wP := fbWith.Param(0)
	_, wm1 := w0.AddMemOp(goir.OpDeferPush, wm0, 0, symDefer0, 0, nil)
	_, wm2 := w0.AddCall(wm1.ID(), symMayPanic, nil)
	_, wm3 := w0.AddMemOp(goir.OpDeferRun, wm2.ID(), 0, 0, 0, nil)
	wV, _ := w0.AddMemOp(goir.OpLoad, wm3.ID(), 0, 0, 0, []goir.TypeID{i64T}, wP)
	w0.Set(goir.Ret(wV[0].ID()))
	pkg.AddFunc(fbWith)

	// 3. Deferring function WITHOUT its own shadow frame (Case B: pure scalar int64).
	scalarSig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbNoFrame := pkg.NewFuncBuilder("formal.p1b.gcshadow.DeferNoShadowFrame", scalarSig)
	nf0 := fbNoFrame.NewBlock()
	nfm0 := fbNoFrame.InitMem()
	nfX := fbNoFrame.Param(0)
	_, nfm1 := nf0.AddMemOp(goir.OpDeferPush, nfm0, 0, symDefer0, 0, nil)
	_, nfm2 := nf0.AddCall(nfm1.ID(), symMayPanic, nil)
	_, _ = nf0.AddMemOp(goir.OpDeferRun, nfm2.ID(), 0, 0, 0, nil)
	nf0.Set(goir.Ret(nfX))
	pkg.AddFunc(fbNoFrame)

	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	t.Run("NonDeferEmitsZeroEHAndBalancedLIFO", func(t *testing.T) {
		fn := cgu.Func("formal.p1b.gcshadow.NonDeferWithRoot")
		if countBlockKind(fn, lir.BlockInvoke) != 0 || countOp(fn, lir.OpLandingPad) != 0 || countOp(fn, lir.OpResume) != 0 {
			t.Fatalf("NonDeferWithRoot emitted EH ops: invoke=%d lpad=%d resume=%d, want 0 0 0",
				countBlockKind(fn, lir.BlockInvoke), countOp(fn, lir.OpLandingPad), countOp(fn, lir.OpResume))
		}
		if countCallSym(fn, "runtime.gcPush1") != 1 || countCallSym(fn, "runtime.gcPop") != 1 {
			t.Fatalf("NonDeferWithRoot expected 1 gcPush1 and 1 gcPop, got push=%d pop=%d",
				countCallSym(fn, "runtime.gcPush1"), countCallSym(fn, "runtime.gcPop"))
		}
		if err := verifyLIRShadowFrameBalance(fn, map[string]bool{"callee.MayPanic": true}); err != nil {
			t.Fatalf("NonDeferWithRoot LIFO balance failed: %v", err)
		}
	})

	t.Run("DeferWithAndWithoutOwnShadowFrameRestoreShadowTop", func(t *testing.T) {
		fnWith := cgu.Func("formal.p1b.gcshadow.DeferWithShadowFrame")
		if countCallSym(fnWith, "runtime.gcPush1") != 1 || countOp(fnWith, lir.OpLandingPad) < 1 {
			t.Fatalf("DeferWithShadowFrame unexpected shape: push=%d lpad=%d",
				countCallSym(fnWith, "runtime.gcPush1"), countOp(fnWith, lir.OpLandingPad))
		}
		if err := verifyLIRShadowTopRestore(fnWith, false); err != nil {
			t.Fatalf("DeferWithShadowFrame failed shadowTop restore check: %v", err)
		}

		fnNo := cgu.Func("formal.p1b.gcshadow.DeferNoShadowFrame")
		if countCallPrefix(fnNo, "runtime.gcPush") != 0 || countCallSym(fnNo, "runtime.gcPop") != 0 || countOp(fnNo, lir.OpLandingPad) < 1 {
			t.Fatalf("DeferNoShadowFrame unexpected shape: push=%d pop=%d lpad=%d",
				countCallPrefix(fnNo, "runtime.gcPush"), countCallSym(fnNo, "runtime.gcPop"), countOp(fnNo, lir.OpLandingPad))
		}
		if err := verifyLIRShadowTopRestore(fnNo, false); err != nil {
			t.Fatalf("DeferNoShadowFrame failed shadowTop restore check: %v", err)
		}
	})

	t.Run("MutantA_DeferNoShadowFrameOmitsEntrySaveAndLPadRestore", func(t *testing.T) {
		mcgu := lir.NewCGU("formal.mutant.a", 8)
		voidT := mcgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := mcgu.AddType(lir.PhysPtr, 8, 8)
		mf := mcgu.AddFunc(lir.FuncSpec{Sym: "formal.mutant.a.NoSaveNoRestore"})
		b0, bNorm, bLP := mf.AddBlock(), mf.AddBlock(), mf.AddBlock()
		inv := mf.AddValue(b0, lir.OpCall, voidT, 0, "callee.NonDeferPanic")
		mf.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bLP})
		mf.SetBlock(bNorm, lir.BlockRet, nil, nil)
		lp := mf.AddValue(bLP, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
		_ = mf.AddValue(bLP, lir.OpCall, voidT, 0, "demo.defer0")
		_ = mf.AddValue(bLP, lir.OpResume, voidT, 0, "", lp)
		mf.SetBlock(bLP, lir.BlockUnreachable, nil, nil)
		if err := mcgu.Verify(); err != nil {
			t.Fatalf("mutant A LIR invalid: %v", err)
		}
		if err := verifyLIRShadowTopRestore(mf, false); err == nil {
			t.Fatal("Mutant A (deferring func with no shadow frame omitting entry save + lpad restore) was NOT caught")
		}
	})

	t.Run("MutantB_DeferWithShadowFrameOmitsLPadRestoreBeforeDefer", func(t *testing.T) {
		mcgu := lir.NewCGU("formal.mutant.b", 8)
		voidT := mcgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := mcgu.AddType(lir.PhysPtr, 8, 8)
		mf := mcgu.AddFunc(lir.FuncSpec{Sym: "formal.mutant.b.OmitLPadRestore"})
		b0, bNorm, bLP := mf.AddBlock(), mf.AddBlock(), mf.AddBlock()
		frame := mf.AddValue(b0, lir.OpStackAlloc, ptrT, 24, "gc_shadow_frame")
		tls := mf.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.tlsPtr")
		_ = mf.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPush1", tls, frame)
		inv := mf.AddValue(b0, lir.OpCall, voidT, 0, "callee.NonDeferPanic")
		mf.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bLP})
		_ = mf.AddValue(bNorm, lir.OpCall, voidT, 0, "runtime.gcPop", tls, frame)
		mf.SetBlock(bNorm, lir.BlockRet, nil, nil)
		// Mutant B: enters OpLandingPad and calls demo.defer0 WITHOUT restoring *tls = frame first!
		lp := mf.AddValue(bLP, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
		_ = mf.AddValue(bLP, lir.OpCall, voidT, 0, "demo.defer0")
		_ = mf.AddValue(bLP, lir.OpCall, voidT, 0, "runtime.gcPop", tls, frame)
		_ = mf.AddValue(bLP, lir.OpResume, voidT, 0, "", lp)
		mf.SetBlock(bLP, lir.BlockUnreachable, nil, nil)
		if err := mcgu.Verify(); err != nil {
			t.Fatalf("mutant B LIR invalid: %v", err)
		}
		if err := verifyLIRShadowTopRestore(mf, false); err == nil {
			t.Fatal("Mutant B (deferring func with own shadow frame omitting lpad restore before defer call) was NOT caught")
		}
	})

	t.Run("CFenceAndCGOCallbackLandingPadsRestoreShadowTop", func(t *testing.T) {
		cfPkg := goir.NewPackage("formal.p1b.cgo", 8, 8)
		i64T := cfPkg.AddBasicType(goir.TypeInt64)
		ptrI64 := cfPkg.AddPointerType(i64T)
		symBsearch := cfPkg.AddSymbol("C.bsearch")

		// 1. CFence blocking C call -> verifies both caller AND cold $cfence wrapper restore shadowTop.
		sigBS := cfPkg.AddFuncType([]goir.TypeID{ptrI64, ptrI64}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
		fbBS := cfPkg.NewFuncBuilder("formal.p1b.cgo.CallBsearch", sigBS)
		bs0 := fbBS.NewBlock()
		bsm0 := fbBS.InitMem()
		resBS, _ := bs0.AddMemOp(goir.OpForeignCall, bsm0, 0, symBsearch, 0, []goir.TypeID{ptrI64}, fbBS.Param(0), fbBS.Param(1))
		fbBS.Value(resBS[0].ArgID(0)).AddFlags(goir.FlagCWrapSafe)
		bs0.Set(goir.Ret(resBS[0].ID()))
		cfPkg.AddFunc(fbBS)

		// 2. Native C-to-Go exported callback with NO pointer params/results (exRootSlot branch).
		sigCb := cfPkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvCdecl, false)
		fbCb := cfPkg.NewFuncBuilder("formal_p1b_scalar_cb", sigCb)
		fbCb.SetPolicy(goir.PolicyExported)
		cb0 := fbCb.NewBlock()
		cb0.Set(goir.Ret(fbCb.Param(0)))
		cfPkg.AddFunc(fbCb)

		cfPkg.Freeze()
		cfCGU, err := lower.Run(cfPkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
		if err != nil {
			t.Fatalf("lower.Run(cgo): %v", err)
		}
		if err := cfCGU.Verify(); err != nil {
			t.Fatalf("cfCGU.Verify: %v", err)
		}
		foundCFence := false
		for _, f := range cfCGU.Funcs {
			if strings.HasSuffix(f.Spec.Sym, "$cfence") {
				foundCFence = true
			}
			if err := verifyLIRShadowTopRestore(f, false); err != nil {
				t.Fatalf("CGO/CFence func %s failed shadowTop restore check: %v", f.Spec.Sym, err)
			}
		}
		if !foundCFence {
			t.Fatal("expected synthesized $cfence wrapper")
		}
	})

	t.Run("RuntimeNoSplitCatchBoundaryRestoresShadowTopWithoutShadowFrame", func(t *testing.T) {
		rtPkg := goir.NewPackage("runtime", 8, 8)
		ptrI64 := rtPkg.AddPointerType(rtPkg.AddBasicType(goir.TypeInt64))
		voidSig := rtPkg.AddFuncType(nil, nil, directive.CallConvGo, false)
		rtPkg.NewFunc("runtime.ehCatchStepResume", voidSig)
		rtPkg.NewFunc("runtime.rtCallResume", rtPkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false))
		symCatch := rtPkg.AddSymbol("runtime.ehCatchStepResume")
		symCall := rtPkg.AddSymbol("runtime.rtCallResume")

		sig := rtPkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
		fb := rtPkg.NewFuncBuilder("runtime.rtStepGResumeMock", sig)
		fb.AddPolicy(goir.PolicyNoSplit)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		p := fb.Param(0)
		_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, symCatch, 0, nil)
		_, m2 := b0.AddCall(m1.ID(), symCall, nil, p)
		_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
		b0.Set(goir.Ret())
		rtPkg.AddFunc(fb)
		rtPkg.Freeze()

		rtCGU, err := lower.Run(rtPkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
		if err != nil {
			t.Fatalf("lower.Run(runtime): %v", err)
		}
		if err := rtCGU.Verify(); err != nil {
			t.Fatalf("rtCGU.Verify: %v", err)
		}
		f := rtCGU.Func("runtime.rtStepGResumeMock")
		if countCallPrefix(f, "runtime.gcPush") != 0 || countCallSym(f, "runtime.gcPop") != 0 {
			t.Fatalf("runtime //go:nosplit catch boundary must not emit gcPush/gcPop, got push=%d pop=%d",
				countCallPrefix(f, "runtime.gcPush"), countCallSym(f, "runtime.gcPop"))
		}
		if err := verifyLIRShadowTopRestore(f, false); err != nil {
			t.Fatalf("runtime //go:nosplit catch boundary failed shadowTop restore check: %v", err)
		}
	})
}
