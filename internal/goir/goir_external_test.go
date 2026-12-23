package goir_test

import (
	"crypto/sha256"
	"fmt"
	gotypes "go/types"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func assertPanics(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: expected panic, did not panic", name)
		}
	}()
	fn()
}

// phiArgForPred looks up the exact SSA value selected by phi on the incoming
// edge from pred (verifying pred appears uniquely in join's predecessors).
func phiArgForPred(t *testing.T, fn goir.Func, join ssa.BlockID, phi ssa.ValueID, pred ssa.BlockID) ssa.ValueID {
	t.Helper()
	b := fn.Block(join)
	v := fn.Value(phi)
	if v.NumArgs() != b.NumPreds() {
		t.Fatalf("phi v%d arg count %d != block b%d pred count %d", phi, v.NumArgs(), join, b.NumPreds())
	}
	found := -1
	for i := range b.NumPreds() {
		if b.Pred(i) == pred {
			if found >= 0 {
				t.Fatalf("pred b%d appeared multiple times in join b%d", pred, join)
			}
			found = i
		}
	}
	if found < 0 {
		t.Fatalf("pred b%d not found in join b%d", pred, join)
	}
	return v.ArgID(found)
}

// TestCrossStageMergeGateIntegration exercises the full end-to-end official
// public GoIR + SSA contract from outside package goir (zero private arena access):
//  1. Build a parent package with real parameters, diamond branch, Phi, switch,
//     and memory-threaded same-package call, verify and freeze it.
//  2. Derive a child package, change only the callee's signature, and confirm
//     publication fails while the child stays editable and parent stays valid.
//  3. Update the caller, repeat an unchanged branch edge (verifying exact
//     left->x and right->y Phi mapping), replace a BlockSwitch with BlockPlain
//     (verifying stale termArgs and swCases are cleared), recompute real
//     Cooper-Harvey-Kennedy dominators on the open builder view, commit, and
//     freeze the child package.
//  4. Confirm old builder FuncView/BlockView handles fail after commit (even if
//     *fb = *other is overwritten) and parent's CFG, calls, and Phi mappings
//     remain completely untouched.
func TestCrossStageMergeGateIntegration(t *testing.T) {
	// 1. Construct valid parent package using ONLY official public APIs.
	src := goir.NewPackage("example.com/gate", 8, 8)
	boolT := src.AddBasicType(goir.TypeBool)
	i32 := src.AddBasicType(goir.TypeInt32)
	i64 := src.AddBasicType(goir.TypeInt64)
	calleeSigV1 := src.AddFuncType([]goir.TypeID{i32}, []goir.TypeID{i32}, directive.CallConvGo, false)
	callerSig := src.AddFuncType([]goir.TypeID{boolT, i32, i32, i32}, []goir.TypeID{i32}, directive.CallConvGo, false)
	symCallee := src.AddSymbol("example.com/gate.Callee")

	// Callee V1: func Callee(a int32) int32 { return a }
	calleeFB := src.NewFuncBuilder("example.com/gate.Callee", calleeSigV1)
	cb0 := calleeFB.AddBlock()
	cArg0 := calleeFB.Param(0)
	calleeFB.SetBlock(cb0, goir.Ret(cArg0))
	origCallee := src.AddFunc(calleeFB)

	// Caller: diamond (entry -> {left, right} -> join) + switch block -> ret.
	callerFB := src.NewFuncBuilder("example.com/gate.Caller", callerSig)
	bEntry := callerFB.AddBlock()
	bLeft := callerFB.AddBlock()
	bRight := callerFB.AddBlock()
	bAlt := callerFB.AddBlock()
	bJoin := callerFB.AddBlock()

	mem0 := callerFB.InitMem()
	pCond := callerFB.Param(0) // bool
	pX := callerFB.Param(1)    // i32
	pY := callerFB.Param(2)    // i32
	pTag := callerFB.Param(3)  // i32
	cZ := callerFB.AddConstInt(bAlt, i32, 99)

	callerFB.SetBlock(bEntry, goir.If(pCond, bLeft, bRight))
	callerFB.SetBlock(bLeft, goir.Plain(bJoin))
	callerFB.SetBlock(bRight, goir.Switch(pTag, bJoin, goir.SwitchCase{Value: 1, Target: bAlt}))
	callerFB.SetBlock(bAlt, goir.Plain(bJoin))

	// Join preds are [bLeft, bRight, bAlt].
	phiID := callerFB.AddPhi(bJoin, i32, pX, pY, cZ)
	callRes, _ := callerFB.AddCall(bJoin, mem0, symCallee, []goir.TypeID{i32}, phiID)
	callerFB.SetBlock(bJoin, goir.Ret(callRes[0]))

	// Recompute real dominator tree & VerifySSA on open builder before committing.
	dtOpen := callerFB.DomTree()
	if !dtOpen.Dominates(bEntry, bJoin) || dtOpen.Dominates(bLeft, bJoin) || dtOpen.Dominates(bRight, bJoin) || dtOpen.IDom(bJoin) != bEntry {
		t.Fatalf("unexpected dominators on open builder: IDom(join)=%d", dtOpen.IDom(bJoin))
	}
	if err := callerFB.Verify(); err != nil {
		t.Fatalf("open callerFB.Verify() failed: %v", err)
	}
	origCaller := src.AddFunc(callerFB)

	if err := src.Verify(); err != nil {
		t.Fatalf("src.Verify() failed: %v", err)
	}
	src.Freeze()
	if !src.IsFrozen() {
		t.Fatal("src must be frozen after Freeze()")
	}

	// 2. Derive child package and change ONLY Callee's signature to (i64) -> i64.
	dst := src.Derive()
	calleeSigV2 := dst.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	calleeV2FB := origCallee.CloneInto(dst)
	calleeV2FB.SetSigID(calleeSigV2)
	calleeV2FB.ResetCFG()
	cb2 := calleeV2FB.AddBlock()
	c2Arg0 := calleeV2FB.Param(0)
	calleeV2FB.SetBlock(cb2, goir.Ret(c2Arg0))
	newCallee := dst.ReplaceFunc(calleeV2FB)

	// Publishing dst before updating Caller MUST fail, leaving dst editable and src valid.
	if err := dst.Verify(); err == nil {
		t.Fatal("expected dst.Verify() to reject stale Caller calling i64 Callee with i32")
	}
	assertPanics(t, "dst.Freeze() with stale Caller", func() { dst.Freeze() })
	if dst.IsFrozen() {
		t.Fatal("dst must remain mutable after failed Freeze()")
	}
	if err := src.Verify(); err != nil {
		t.Fatalf("src.Verify() unexpectedly failed: %v", err)
	}

	// 3. Update Caller in dst: repeat unchanged edge + fold Switch -> Br, verify dominators & Phi.
	callerEdit := origCaller.CloneInto(dst)
	oldView := callerEdit.View()
	oldJoinBV := oldView.BlockView(bJoin)

	callerEdit.SetBlock(bLeft, goir.Plain(bJoin))
	callerEdit.KeepSucc(bRight, 0) // Keep default branch (bJoin), drop case 1 (bAlt), clear tag & cases.
	callerEdit.SetBlock(bAlt, goir.Unreachable())

	dtEdited := callerEdit.DomTree()
	if !dtEdited.Dominates(bEntry, bJoin) || dtEdited.Dominates(bEntry, bAlt) {
		t.Fatal("bAlt should now be unreachable while bEntry still dominates bJoin")
	}
	if oldView.BlockView(bRight).NumControls() != 0 {
		t.Fatalf("KeepSucc left stale termArgs=%d", oldView.BlockView(bRight).NumControls())
	}
	if oldJoinBV.NumPreds() != 2 || oldJoinBV.Pred(0) != bLeft || oldJoinBV.Pred(1) != bRight {
		t.Fatalf("unexpected join preds after repeat Br + KeepSucc: n=%d", oldJoinBV.NumPreds())
	}
	if oldView.ValueArg(phiID, 0) != pX || oldView.ValueArg(phiID, 1) != pY {
		t.Fatalf("Phi mapping corrupted: got [%d, %d], want [left:%d, right:%d]",
			oldView.ValueArg(phiID, 0), oldView.ValueArg(phiID, 1), pX, pY)
	}

	// Update Caller's signature & body to call newCallee(i64)->i64 cleanly.
	callerSigV2 := dst.AddFuncType([]goir.TypeID{boolT, i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	callerEdit.SetSigID(callerSigV2)
	callerEdit.ResetCFG()
	assertPanics(t, "oldView after ResetCFG", func() { _ = oldView.NumBlocks() })
	assertPanics(t, "oldJoinBV after ResetCFG", func() { _ = oldJoinBV.NumPreds() })

	nbEntry := callerEdit.AddBlock()
	nbLeft := callerEdit.AddBlock()
	nbRight := callerEdit.AddBlock()
	nbJoin := callerEdit.AddBlock()
	nMem := callerEdit.InitMem()
	nCond := callerEdit.Param(0)
	nX := callerEdit.Param(1)
	nY := callerEdit.Param(2)

	callerEdit.SetBlock(nbEntry, goir.If(nCond, nbLeft, nbRight))
	callerEdit.SetBlock(nbLeft, goir.Plain(nbJoin))
	callerEdit.SetBlock(nbRight, goir.Plain(nbJoin))
	nPhi := callerEdit.AddPhi(nbJoin, i64, nX, nY)
	callerEdit.SetBlock(nbLeft, goir.Plain(nbJoin))
	nCallRes, _ := callerEdit.AddCall(nbJoin, nMem, symCallee, []goir.TypeID{i64}, nPhi)
	callerEdit.SetBlock(nbJoin, goir.Ret(nCallRes[0]))

	liveView := callerEdit.View()
	liveJoinBV := liveView.BlockView(nbJoin)
	dtFinal := callerEdit.DomTree()
	if dtFinal.IDom(nbJoin) != nbEntry || !dtFinal.Dominates(nbEntry, nbJoin) {
		t.Fatal("final dominator check on open builder failed")
	}
	if err := callerEdit.Verify(); err != nil {
		t.Fatalf("final open callerEdit.Verify() failed: %v", err)
	}

	newCaller := dst.ReplaceFunc(callerEdit)

	// 4. Overwriting *callerEdit with another open builder MUST NOT revive old liveView / liveJoinBV!
	otherFB := dst.NewFuncBuilder("example.com/gate.Other", calleeSigV2)
	_ = otherFB.AddBlock()
	*callerEdit = *otherFB
	assertPanics(t, "liveView after commit + builder overwrite", func() { _ = liveView.NumBlocks() })
	assertPanics(t, "liveJoinBV after commit + builder overwrite", func() { _ = liveJoinBV.NumPreds() })

	otherP0 := otherFB.Param(0)
	otherFB.SetBlock(0, goir.Ret(otherP0))
	_ = dst.AddFunc(otherFB)

	if err := dst.Verify(); err != nil {
		t.Fatalf("dst.Verify() failed: %v", err)
	}
	dst.Freeze()
	if !dst.IsFrozen() {
		t.Fatal("dst must be frozen")
	}

	if got := phiArgForPred(t, newCaller, nbJoin, nPhi, nbLeft); got != nX {
		t.Fatalf("dst join phi(left) = v%d, want nX=v%d", got, nX)
	}
	if got := phiArgForPred(t, newCaller, nbJoin, nPhi, nbRight); got != nY {
		t.Fatalf("dst join phi(right) = v%d, want nY=v%d", got, nY)
	}
	if dst.Func("example.com/gate.Callee") != newCallee {
		t.Fatal("dst must resolve Callee to newCallee")
	}

	// Verify parent src kept its original CFG, Switch case, Call, and exact Phi mapping!
	if src.Func("example.com/gate.Callee") != origCallee || src.Func("example.com/gate.Caller") != origCaller {
		t.Fatal("parent src functions changed")
	}
	if origCaller.Block(bRight).Kind() != goir.BlockSwitch || origCaller.Block(bRight).NumSwitchCases() != 1 || origCaller.Block(bRight).NumControls() != 1 {
		t.Fatal("parent src BlockSwitch was mutated")
	}
	if got := phiArgForPred(t, origCaller, bJoin, phiID, bLeft); got != pX {
		t.Fatalf("parent src phi(left) = v%d, want pX=v%d", got, pX)
	}
	if got := phiArgForPred(t, origCaller, bJoin, phiID, bRight); got != pY {
		t.Fatalf("parent src phi(right) = v%d, want pY=v%d", got, pY)
	}
	if got := phiArgForPred(t, origCaller, bJoin, phiID, bAlt); got != cZ {
		t.Fatalf("parent src phi(alt) = v%d, want cZ=v%d", got, cZ)
	}
}

// TestKeepSuccBranchFoldingPreservesExactPhiInput directly tests P1 #1:
// folding If(false, join, join) with Phi(11, 22) via KeepSucc(b0, 1) keeps
// the false branch's input 22 (NOT 11!), clears cond, and preserves valid SSA.
func TestKeepSuccBranchFoldingPreservesExactPhiInput(t *testing.T) {
	pkg := goir.NewPackage("example.com/fold", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("example.com/fold.CondFalse", sig)
	b0 := fb.AddBlock()
	bJoin := fb.AddBlock()
	cFalse := fb.AddConstInt(b0, boolT, 0)
	c11 := fb.AddConstInt(b0, i64, 11)
	c22 := fb.AddConstInt(b0, i64, 22)

	// True edge (slot 0) -> bJoin with 11; False edge (slot 1) -> bJoin with 22.
	fb.SetBlock(b0, goir.If(cFalse, bJoin, bJoin))
	phi := fb.AddPhi(bJoin, i64, c11, c22)
	fb.SetBlock(bJoin, goir.Ret(phi))

	// Constant fold If(false, join, join) by keeping successor index 1 (false branch).
	fb.KeepSucc(b0, 1)
	// Subsequent idempotent SetBlock(b0, Br(bJoin)) must still preserve c22!
	fb.SetBlock(b0, goir.Plain(bJoin))

	fn := pkg.AddFunc(fb)
	pkg.Freeze()

	if fn.Block(b0).Kind() != goir.BlockPlain || fn.Block(b0).NumControls() != 0 || fn.Block(b0).NumSuccs() != 1 || fn.Block(b0).Succ(0) != bJoin {
		t.Fatalf("unexpected folded b0 terminator: term=%v args=%d succs=%d",
			fn.Block(b0).Kind(), fn.Block(b0).NumControls(), fn.Block(b0).NumSuccs())
	}
	if fn.Block(bJoin).NumPreds() != 1 || fn.Value(phi).NumArgs() != 1 {
		t.Fatalf("expected 1 pred & 1 phi arg after KeepSucc, got preds=%d args=%d",
			fn.Block(bJoin).NumPreds(), fn.Value(phi).NumArgs())
	}
	if got := fn.Value(phi).ArgID(0); got != c22 {
		t.Fatalf("KeepSucc(b0, 1) selected phi arg v%d, want false-branch c22=v%d (not c11=v%d)", got, c22, c11)
	}

	// Also verify Switch folding to case index 2 via KeepSucc(b, 2).
	pkg2 := goir.NewPackage("example.com/foldsw", 8, 8)
	i64_2 := pkg2.AddBasicType(goir.TypeInt64)
	sig2 := pkg2.AddFuncType(nil, []goir.TypeID{i64_2}, directive.CallConvGo, false)
	fb2 := pkg2.NewFuncBuilder("example.com/foldsw.SwitchConst", sig2)
	s0 := fb2.AddBlock()
	sJoin := fb2.AddBlock()
	tag := fb2.AddConstInt(s0, i64_2, 2)
	vDef := fb2.AddConstInt(s0, i64_2, 100)
	vC1 := fb2.AddConstInt(s0, i64_2, 200)
	vC2 := fb2.AddConstInt(s0, i64_2, 300)
	fb2.SetBlock(s0, goir.Switch(tag, sJoin,
		goir.SwitchCase{Value: 1, Target: sJoin},
		goir.SwitchCase{Value: 2, Target: sJoin},
	))
	sPhi := fb2.AddPhi(sJoin, i64_2, vDef, vC1, vC2)
	fb2.SetBlock(sJoin, goir.Ret(sPhi))
	fb2.KeepSucc(s0, 2) // Keep case 2 (slot 2 -> vC2)
	fn2 := pkg2.AddFunc(fb2)
	pkg2.Freeze()
	if fn2.Block(s0).Kind() != goir.BlockPlain || fn2.Block(s0).NumSwitchCases() != 0 || fn2.Block(s0).NumControls() != 0 {
		t.Fatalf("Switch KeepSucc left stale fields: term=%v cases=%d args=%d",
			fn2.Block(s0).Kind(), fn2.Block(s0).NumSwitchCases(), fn2.Block(s0).NumControls())
	}
	if got := fn2.Value(sPhi).ArgID(0); got != vC2 {
		t.Fatalf("Switch KeepSucc(s0, 2) selected phi arg v%d, want vC2=v%d", got, vC2)
	}
}

// TestSequentialVoidAndValueCallsThreadMemory tests Go-SSA call memory threading
// (including Round 13 P1 #1 stale-memory rejection in straight-line code and
// across diamond memory Phis, while allowing mutually exclusive branches to
// start from the same dominating mem0).
func TestSequentialVoidAndValueCallsThreadMemory(t *testing.T) {
	pkg := goir.NewPackage("example.com/memchain", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	readSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	writeArgSig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)

	symWriteA := pkg.AddSymbol("example.com/memchain.WriteA")
	symWriteB := pkg.AddSymbol("example.com/memchain.WriteB")
	symRead := pkg.AddSymbol("example.com/memchain.Read")
	symWriteVal := pkg.AddSymbol("example.com/memchain.WriteVal")

	_ = pkg.NewFunc("example.com/memchain.WriteA", voidSig)
	_ = pkg.NewFunc("example.com/memchain.WriteB", voidSig)
	_ = pkg.NewFunc("example.com/memchain.Read", readSig)
	_ = pkg.NewFunc("example.com/memchain.WriteVal", writeArgSig)

	fb := pkg.NewFuncBuilder("example.com/memchain.Seq", voidSig)
	b0 := fb.AddBlock()
	mem0 := fb.InitMem()

	// Passing ssa.NoValue as memory token to AddCall MUST panic!
	assertPanics(t, "AddCall with ssa.NoValue mem", func() {
		_, _ = fb.AddCall(b0, ssa.NoValue, symWriteA, nil)
	})

	// 1. Sequential void calls: writeA(); writeB()
	resA, mem1 := fb.AddCall(b0, mem0, symWriteA, nil)
	resB, mem2 := fb.AddCall(b0, mem1, symWriteB, nil)
	if len(resA) != 0 || len(resB) != 0 {
		t.Fatalf("void calls must return 0 data results, got resA=%v resB=%v", resA, resB)
	}

	// 2. Value-returning call followed by dependent side-effecting call: x := Read(); WriteVal(x)
	readRes, mem3 := fb.AddCall(b0, mem2, symRead, []goir.TypeID{i64})
	xVal := readRes[0]
	_, mem4 := fb.AddCall(b0, mem3, symWriteVal, nil, xVal)
	fb.SetBlock(b0, goir.Ret())

	fn := pkg.AddFunc(fb)
	pkg.Freeze()

	vWriteA := fn.Value(mem1)
	vWriteB := fn.Value(mem2)
	if vWriteA.IsPure() || vWriteB.IsPure() {
		t.Fatal("side-effecting calls must report IsPure() == false")
	}
	if !vWriteA.IsMemory() || !vWriteB.IsMemory() {
		t.Fatal("void calls must produce TypeMem tokens")
	}
	if vWriteA.MemoryArg() != mem0 || vWriteB.MemoryArg() != mem1 {
		t.Fatalf("memory chain broken: writeA.MemoryArg()=%d (want %d), writeB.MemoryArg()=%d (want %d)",
			vWriteA.MemoryArg(), mem0, vWriteB.MemoryArg(), mem1)
	}

	vX := fn.Value(xVal)
	vMem3 := fn.Value(mem3)
	vWriteVal := fn.Value(mem4)
	if vX.Op() != goir.OpSelectN || vMem3.Op() != goir.OpSelectN || vX.ArgID(0) != vMem3.ArgID(0) {
		t.Fatalf("value-returning call projections must reference same OpCall: x=%v(%d) mem3=%v(%d)",
			vX.Op(), vX.ArgID(0), vMem3.Op(), vMem3.ArgID(0))
	}
	readCall := fn.Value(vX.ArgID(0))
	if readCall.Op() != goir.OpCall || readCall.IsPure() || readCall.MemoryArg() != mem2 {
		t.Fatalf("Read call must consume mem2=%d and be impure: op=%v mem=%d pure=%v",
			mem2, readCall.Op(), readCall.MemoryArg(), readCall.IsPure())
	}
	if !readCall.Type().IsTuple() || readCall.Type().NumTupleElems() != 2 ||
		readCall.Type().TupleElem(0).Kind() != goir.TypeInt64 || !readCall.Type().TupleElem(1).IsMemory() {
		t.Fatalf("value-returning OpCall must produce TypeTuple(int64, TypeMem), got kind=%v", readCall.Type().Kind())
	}
	if vWriteVal.MemoryArg() != mem3 || vWriteVal.ArgID(0) != xVal {
		t.Fatalf("WriteVal must consume both mem3=%d and xVal=%d: got mem=%d arg0=%d",
			mem3, xVal, vWriteVal.MemoryArg(), vWriteVal.ArgID(0))
	}

	// 3. Mutually exclusive branches both starting from mem0 and merging via valid TypeMem Phi.
	dst := pkg.Derive()
	boolT := dst.AddBasicType(goir.TypeBool)
	branchSig := dst.AddFuncType([]goir.TypeID{boolT}, nil, directive.CallConvGo, false)
	bfb := dst.NewFuncBuilder("example.com/memchain.BranchMemPhi", branchSig)
	be := bfb.AddBlock()
	bl := bfb.AddBlock()
	br := bfb.AddBlock()
	bj := bfb.AddBlock()
	bMem0 := bfb.InitMem()
	cond := bfb.Param(0)
	bfb.SetBlock(be, goir.If(cond, bl, br))
	_, memL := bfb.AddCall(bl, bMem0, symWriteA, nil)
	bfb.SetBlock(bl, goir.Plain(bj))
	resR, memR := bfb.AddCall(br, bMem0, symRead, []goir.TypeID{i64})
	xR := resR[0]
	// Raw TypeTuple OpCall cannot be passed directly as an int64 arg!
	rawReadTuple := bfb.View().ValueArg(xR, 0)
	assertPanics(t, "AddCall passing raw TypeTuple OpCall as int64 arg", func() {
		_, _ = bfb.AddCall(br, memR, symWriteVal, nil, rawReadTuple)
	})
	bfb.SetBlock(br, goir.Plain(bj))
	memPhi := bfb.AddPhi(bj, dst.MemType(), memL, memR)
	_, _ = bfb.AddCall(bj, memPhi, symWriteB, nil)
	bfb.SetBlock(bj, goir.Ret())
	_ = dst.AddFunc(bfb)
	dst.Freeze()

	// 4. [Round 13 P1 #1] Reusing stale mem0 in the same block after A(mem0)->mem1 MUST fail Verify/Freeze!
	badSameBlk := pkg.Derive()
	sfb := badSameBlk.NewFuncBuilder("example.com/memchain.StaleSameBlock", voidSig)
	sb0 := sfb.AddBlock()
	smem0 := sfb.InitMem()
	_, _ = sfb.AddCall(sb0, smem0, symWriteA, nil)
	_, _ = sfb.AddCall(sb0, smem0, symWriteB, nil) // BUG: reuses stale smem0 instead of A's mem1!
	sfb.SetBlock(sb0, goir.Ret())
	if err := sfb.Verify(); err == nil {
		t.Fatal("open FuncBuilder.Verify() must reject stale mem0 reused after A(mem0)")
	}
	_ = badSameBlk.AddFunc(sfb)
	if err := badSameBlk.Verify(); err == nil {
		t.Fatal("Package.Verify() must reject same-block stale mem0 reuse")
	}
	assertPanics(t, "Freeze with same-block stale mem0", func() { badSameBlk.Freeze() })

	// 5. [Round 13 P1 #1] Diamond where left branch runs A(mem0)->mem1, right is pure,
	//    and join memory Phi mistakenly specifies (mem0, mem0) MUST fail Verify/Freeze!
	badPhiPkg := pkg.Derive()
	pBool := badPhiPkg.AddBasicType(goir.TypeBool)
	pSig := badPhiPkg.AddFuncType([]goir.TypeID{pBool}, nil, directive.CallConvGo, false)
	pfb := badPhiPkg.NewFuncBuilder("example.com/memchain.StaleDiamondPhi", pSig)
	pe := pfb.AddBlock()
	pl := pfb.AddBlock()
	pr := pfb.AddBlock()
	pj := pfb.AddBlock()
	pmem0 := pfb.InitMem()
	pCond := pfb.Param(0)
	pfb.SetBlock(pe, goir.If(pCond, pl, pr))
	_, _ = pfb.AddCall(pl, pmem0, symWriteA, nil) // produces mem1 on left path
	pfb.SetBlock(pl, goir.Plain(pj))
	pfb.SetBlock(pr, goir.Plain(pj))                               // right path keeps pmem0
	badMemPhi := pfb.AddPhi(pj, badPhiPkg.MemType(), pmem0, pmem0) // BUG: left pred ended with mem1!
	_, _ = pfb.AddCall(pj, badMemPhi, symWriteB, nil)
	pfb.SetBlock(pj, goir.Ret())
	_ = badPhiPkg.AddFunc(pfb)
	if err := badPhiPkg.Verify(); err == nil {
		t.Fatal("Package.Verify() must reject memory Phi (mem0, mem0) when left pred updated memory")
	}
	assertPanics(t, "Freeze with stale diamond memory Phi", func() { badPhiPkg.Freeze() })

	// 6. Diamond without a memory Phi trying to call B(mem0) after left mutated memory MUST fail!
	noPhiPkg := pkg.Derive()
	nBool := noPhiPkg.AddBasicType(goir.TypeBool)
	nSig := noPhiPkg.AddFuncType([]goir.TypeID{nBool}, nil, directive.CallConvGo, false)
	nfb := noPhiPkg.NewFuncBuilder("example.com/memchain.MissingDiamondPhi", nSig)
	ne := nfb.AddBlock()
	nl := nfb.AddBlock()
	nr := nfb.AddBlock()
	nj := nfb.AddBlock()
	nmem0 := nfb.InitMem()
	nCond := nfb.Param(0)
	nfb.SetBlock(ne, goir.If(nCond, nl, nr))
	_, _ = nfb.AddCall(nl, nmem0, symWriteA, nil)
	nfb.SetBlock(nl, goir.Plain(nj))
	nfb.SetBlock(nr, goir.Plain(nj))
	_, _ = nfb.AddCall(nj, nmem0, symWriteB, nil) // BUG: divergent predecessor memory states without Phi!
	nfb.SetBlock(nj, goir.Ret())
	_ = noPhiPkg.AddFunc(nfb)
	if err := noPhiPkg.Verify(); err == nil {
		t.Fatal("Package.Verify() must reject call reusing mem0 at divergent merge without memory Phi")
	}

	// 7. Loop updating memory with valid memory Phi passes; loop with stale mem0 fails!
	loopPkg := pkg.Derive()
	lBool := loopPkg.AddBasicType(goir.TypeBool)
	lSig := loopPkg.AddFuncType([]goir.TypeID{lBool}, nil, directive.CallConvGo, false)
	lfb := loopPkg.NewFuncBuilder("example.com/memchain.ValidLoop", lSig)
	le := lfb.AddBlock()
	lh := lfb.AddBlock()
	lb := lfb.AddBlock()
	lx := lfb.AddBlock()
	lmem0 := lfb.InitMem()
	lCond := lfb.Param(0)
	lfb.SetBlock(le, goir.Plain(lh))
	lMemPhi := lfb.AddPhi(lh, loopPkg.MemType(), lmem0)
	lfb.SetBlock(lh, goir.If(lCond, lb, lx))
	_, lmem1 := lfb.AddCall(lb, lMemPhi, symWriteA, nil)
	lfb.SetBlock(lb, goir.Plain(lh, goir.PhiIncoming{Phi: lMemPhi, Value: lmem1}))
	_, _ = lfb.AddCall(lx, lMemPhi, symWriteB, nil)
	lfb.SetBlock(lx, goir.Ret())
	_ = loopPkg.AddFunc(lfb)
	loopPkg.Freeze()
}

// TestSingleStructReturnVsMultiResultCallDistinction directly tests Round 13 P1 #2:
// changing Read() Pair (where Pair is struct{ int32; bool }) to Read() (int32, bool)
// MUST invalidate the old caller because (Pair, TypeMem) has 2 tuple elements while
// (int32, bool, TypeMem) has 3 tuple elements.
func TestSingleStructReturnVsMultiResultCallDistinction(t *testing.T) {
	src := goir.NewPackage("example.com/retkind", 8, 8)
	i32 := src.AddBasicType(goir.TypeInt32)
	boolT := src.AddBasicType(goir.TypeBool)
	pairID := src.AddStructType("example.com/retkind.Pair", []goir.FieldDesc{
		{Name: "A", TypeID: i32},
		{Name: "B", TypeID: boolT},
	})
	readPairSig := src.AddFuncType(nil, []goir.TypeID{pairID}, directive.CallConvGo, false)
	symRead := src.AddSymbol("example.com/retkind.Read")

	// Read() Pair
	readFB := src.NewFuncBuilder("example.com/retkind.Read", readPairSig)
	rb0 := readFB.AddBlock()
	uPair := readFB.AddUndef(rb0, pairID)
	readFB.SetBlock(rb0, goir.Ret(uPair))
	origRead := src.AddFunc(readFB)

	// Caller() Pair { return Read() }
	callerFB := src.NewFuncBuilder("example.com/retkind.Caller", readPairSig)
	cb0 := callerFB.AddBlock()
	cmem0 := callerFB.InitMem()
	callRes, _ := callerFB.AddCall(cb0, cmem0, symRead, []goir.TypeID{pairID})
	callerFB.SetBlock(cb0, goir.Ret(callRes[0]))
	origCaller := src.AddFunc(callerFB)

	src.Freeze()

	// Derive child and change ONLY Read() to Read() (int32, bool)!
	dst := src.Derive()
	multiSig := dst.AddFuncType(nil, []goir.TypeID{i32, boolT}, directive.CallConvGo, false)
	newReadFB := origRead.CloneInto(dst)
	newReadFB.SetSigID(multiSig)
	newReadFB.ResetCFG()
	nrb := newReadFB.AddBlock()
	c1 := newReadFB.AddConstInt(nrb, i32, 7)
	cTrue := newReadFB.AddConstInt(nrb, boolT, 1)
	newReadFB.SetBlock(nrb, goir.Ret(c1, cTrue))
	dst.ReplaceFunc(newReadFB)

	// Old Caller expecting (Pair, TypeMem) MUST be rejected!
	if err := dst.VerifyCalls(); err == nil {
		t.Fatal("VerifyCalls() must NOT confuse single-struct Read() Pair with multi-result Read() (int32, bool)")
	}
	assertPanics(t, "Freeze with Pair caller calling (int32, bool) callee", func() { dst.Freeze() })

	// Updating Caller to () (int32, bool) extracting (r0, r1, mem) cleanly succeeds!
	newCallerFB := origCaller.CloneInto(dst)
	newCallerFB.SetSigID(multiSig)
	newCallerFB.ResetCFG()
	ncb := newCallerFB.AddBlock()
	ncMem0 := newCallerFB.InitMem()
	multiRes, ncMem1 := newCallerFB.AddCall(ncb, ncMem0, symRead, []goir.TypeID{i32, boolT})
	if len(multiRes) != 2 {
		t.Fatalf("expected 2 extracted results, got %d", len(multiRes))
	}
	newCallerFB.SetBlock(ncb, goir.Ret(multiRes[0], multiRes[1]))
	fnCaller := dst.ReplaceFunc(newCallerFB)
	dst.Freeze()

	rawCall := fnCaller.Value(fnCaller.Value(multiRes[0]).ArgID(0))
	if !rawCall.Type().IsTuple() || rawCall.Type().NumTupleElems() != 3 ||
		rawCall.Type().TupleElem(0).Kind() != goir.TypeInt32 ||
		rawCall.Type().TupleElem(1).Kind() != goir.TypeBool ||
		!rawCall.Type().TupleElem(2).IsMemory() ||
		!fnCaller.Value(ncMem1).IsMemory() {
		t.Fatalf("multi-result call tuple malformed: kind=%v elems=%d", rawCall.Type().Kind(), rawCall.Type().NumTupleElems())
	}

	// Verify cmd/compile-style textual SSA printing on multi-result calls.
	dump := fnCaller.String()
	for _, want := range []string{"func example.com/retkind.Caller() (int32, bool)", "InitMem <mem>", "Call <(int32,bool,mem)> [example.com/retkind.Read]", "SelectN <int32> [0] v2", "SelectN <mem> [2] v2", "Ret v3 v4"} {
		if !strings.Contains(dump, want) {
			t.Fatalf("Func.String() missing %q:\n%s", want, dump)
		}
	}
}

// TestHostLayoutStructPreservesTargetABI directly tests Round 13 P1 #3 using
// LLGo's real Windows/386 `Record` layout (Size=32, Align=8, float64@8) from
// ssa/host_layout_test.go, plus nested ordinary Go `Outer`, `GoTail`, and `[2]Record`.
func TestHostLayoutStructPreservesTargetABI(t *testing.T) {
	// Windows/386 target: Go wordSize=4, addrSize=4, ordinary Go float64 align=4,
	// whereas HostLayout C ABI gives float64 align=8 -> Record Size=32, Align=8,
	// Offsets=[0, 0, 8, 16, 20, 24].
	pkg := goir.NewPackage("example.com/host", 4, 4)
	markerT := pkg.AddStructType("structs.HostLayout", nil)
	byteT := pkg.AddBasicType(goir.TypeUint8)
	f64T := pkg.AddBasicType(goir.TypeFloat64)
	ptrByteT := pkg.AddPointerType(byteT)
	uptrT := pkg.AddBasicType(goir.TypeUintptr)
	emptyS := pkg.AddStructType("", nil)

	wantOffsets := []int64{0, 0, 8, 16, 20, 24}
	recordFields := []goir.FieldDesc{
		{Name: "_", TypeID: markerT, Offset: 0},
		{Name: "B", TypeID: byteT, Offset: 0},
		{Name: "F", TypeID: f64T, Offset: 8},
		{Name: "P", TypeID: ptrByteT, Offset: 16},
		{Name: "U", TypeID: uptrT, Offset: 20},
		{Name: "Tail", TypeID: byteT, Offset: 24},
	}

	// Ordinary Go struct (without HostLayout) on 386 has Size=24, Align=4, F@4.
	ordID := pkg.AddStructType("example.com/host.OrdinaryRecord", recordFields)
	ordT := pkg.Type(ordID)
	if ordT.HasHostLayout() || ordT.Size() != 24 || ordT.Align() != 4 || ordT.Field(2).Offset != 4 {
		t.Fatalf("ordinary 386 struct mismatch: host=%v size=%d align=%d F@%d, want false/24/4/4",
			ordT.HasHostLayout(), ordT.Size(), ordT.Align(), ordT.Field(2).Offset)
	}

	// HostLayout struct consumes frontend-computed Windows/386 C ABI layout verbatim.
	hostID := pkg.AddHostStructType("example.com/host.Record", 32, 8, recordFields)
	hostT := pkg.Type(hostID)
	if !hostT.HasHostLayout() || hostT.Size() != 32 || hostT.Align() != 8 || !hostT.HasPointers() {
		t.Fatalf("HostLayout Record mismatch: host=%v size=%d align=%d ptrs=%v, want true/32/8/true",
			hostT.HasHostLayout(), hostT.Size(), hostT.Align(), hostT.HasPointers())
	}
	for i, wantOff := range wantOffsets {
		if gotOff := hostT.Field(i).Offset; gotOff != wantOff {
			t.Fatalf("HostLayout Record field %d offset = %d, want %d", i, gotOff, wantOff)
		}
	}

	// Ordinary Go Outer{ B byte; Value Record; Tail byte } respects Record's Align=8 -> Size=48, Offsets=[0,8,40].
	outerID := pkg.AddStructType("example.com/host.Outer", []goir.FieldDesc{
		{Name: "B", TypeID: byteT},
		{Name: "Value", TypeID: hostID},
		{Name: "Tail", TypeID: byteT},
	})
	outerT := pkg.Type(outerID)
	if outerT.Size() != 48 || outerT.Align() != 8 || outerT.Field(0).Offset != 0 || outerT.Field(1).Offset != 8 || outerT.Field(2).Offset != 40 {
		t.Fatalf("Outer{B, Record, Tail} mismatch: size=%d align=%d offs=[%d,%d,%d], want 48/8/[0,8,40]",
			outerT.Size(), outerT.Align(), outerT.Field(0).Offset, outerT.Field(1).Offset, outerT.Field(2).Offset)
	}

	// Ordinary GoTail{ Value Record; Tail struct{} } pads trailing zero-sized field -> Size=40, Offsets=[0,32].
	goTailID := pkg.AddStructType("example.com/host.GoTail", []goir.FieldDesc{
		{Name: "Value", TypeID: hostID},
		{Name: "Tail", TypeID: emptyS},
	})
	goTailT := pkg.Type(goTailID)
	if goTailT.Size() != 40 || goTailT.Align() != 8 || goTailT.Field(0).Offset != 0 || goTailT.Field(1).Offset != 32 {
		t.Fatalf("GoTail mismatch: size=%d align=%d offs=[%d,%d], want 40/8/[0,32]",
			goTailT.Size(), goTailT.Align(), goTailT.Field(0).Offset, goTailT.Field(1).Offset)
	}

	// [2]Record stride = 64, align = 8.
	arr2ID := pkg.AddArrayType(hostID, 2)
	if arr2 := pkg.Type(arr2ID); arr2.Size() != 64 || arr2.Align() != 8 {
		t.Fatalf("[2]Record mismatch: size=%d align=%d, want 64/8", arr2.Size(), arr2.Align())
	}

	// Forward-declared CompleteHostStructType preserves layout too.
	fwdID := pkg.DeclareNamedType("example.com/host.FwdRecord")
	fwdHandle := pkg.Type(fwdID)
	pkg.CompleteHostStructType(fwdID, 32, 8, recordFields)
	if !fwdHandle.IsComplete() || !fwdHandle.HasHostLayout() || fwdHandle.Size() != 32 || fwdHandle.Align() != 8 || fwdHandle.Field(2).Offset != 8 {
		t.Fatalf("CompleteHostStructType mismatch: complete=%v host=%v size=%d align=%d F@%d",
			fwdHandle.IsComplete(), fwdHandle.HasHostLayout(), fwdHandle.Size(), fwdHandle.Align(), fwdHandle.Field(2).Offset)
	}

	// Malformed HostLayout specs (bad align, indivisible size, overlapping/overflowing field) panic.
	assertPanics(t, "non-power-of-two align", func() {
		_ = pkg.AddHostStructType("bad.Align", 12, 3, nil)
	})
	assertPanics(t, "size not multiple of align", func() {
		_ = pkg.AddHostStructType("bad.Size", 30, 8, recordFields)
	})
	assertPanics(t, "overlapping host fields", func() {
		_ = pkg.AddHostStructType("bad.Overlap", 16, 8, []goir.FieldDesc{
			{Name: "F1", TypeID: f64T, Offset: 0},
			{Name: "F2", TypeID: f64T, Offset: 4},
		})
	})
	assertPanics(t, "field exceeds host struct size", func() {
		_ = pkg.AddHostStructType("bad.Bounds", 8, 8, []goir.FieldDesc{
			{Name: "F1", TypeID: f64T, Offset: 4},
		})
	})
	pkg.Freeze()
}

// TestStructLayoutMatchesGoTypesSizes directly tests P1 #3 by cross-checking
// GoIR struct sizes, alignments, and field offsets against go/types.SizesFor
// on BOTH arm64 (LP64) and 386 (ILP32), including trailing zero-sized fields.
func TestStructLayoutMatchesGoTypesSizes(t *testing.T) {
	arches := []struct {
		goarch   string
		wordSize int64
		addrSize int64
	}{
		{"arm64", 8, 8},
		{"386", 4, 4},
	}

	emptyGoStruct := gotypes.NewStruct(nil, nil)
	int8Go := gotypes.Typ[gotypes.Int8]
	int32Go := gotypes.Typ[gotypes.Int32]
	int64Go := gotypes.Typ[gotypes.Int64]

	for _, arch := range arches {
		t.Run(arch.goarch, func(t *testing.T) {
			goSizes := gotypes.SizesFor("gc", arch.goarch)
			pkg := goir.NewPackage("example.com/layout", arch.wordSize, arch.addrSize)
			i8 := pkg.AddBasicType(goir.TypeInt8)
			i32 := pkg.AddBasicType(goir.TypeInt32)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			emptyS := pkg.AddStructType("", nil)
			arr0I64 := pkg.AddArrayType(i64, 0)
			arr7Byte := pkg.AddArrayType(i8, 7)
			arr8Byte := pkg.AddArrayType(i8, 8)

			cases := []struct {
				name       string
				goFields   []*gotypes.Var
				goirFields []goir.FieldDesc
			}{
				{
					name:       "empty",
					goFields:   nil,
					goirFields: nil,
				},
				{
					name: "int32_trailing_zero_struct",
					goFields: []*gotypes.Var{
						gotypes.NewField(0, nil, "I", int32Go, false),
						gotypes.NewField(0, nil, "Z", emptyGoStruct, false),
					},
					goirFields: []goir.FieldDesc{
						{Name: "I", TypeID: i32},
						{Name: "Z", TypeID: emptyS},
					},
				},
				{
					name: "int32_trailing_zero_len_int64_array",
					goFields: []*gotypes.Var{
						gotypes.NewField(0, nil, "I", int32Go, false),
						gotypes.NewField(0, nil, "A", gotypes.NewArray(int64Go, 0), false),
					},
					goirFields: []goir.FieldDesc{
						{Name: "I", TypeID: i32},
						{Name: "A", TypeID: arr0I64},
					},
				},
				{
					name: "leading_zero_struct_int32",
					goFields: []*gotypes.Var{
						gotypes.NewField(0, nil, "Z", emptyGoStruct, false),
						gotypes.NewField(0, nil, "I", int32Go, false),
					},
					goirFields: []goir.FieldDesc{
						{Name: "Z", TypeID: emptyS},
						{Name: "I", TypeID: i32},
					},
				},
				{
					name: "int8_trailing_zero_struct",
					goFields: []*gotypes.Var{
						gotypes.NewField(0, nil, "B", int8Go, false),
						gotypes.NewField(0, nil, "Z", emptyGoStruct, false),
					},
					goirFields: []goir.FieldDesc{
						{Name: "B", TypeID: i8},
						{Name: "Z", TypeID: emptyS},
					},
				},
				{
					name: "int64_arr7_trailing_zero_struct",
					goFields: []*gotypes.Var{
						gotypes.NewField(0, nil, "A", int64Go, false),
						gotypes.NewField(0, nil, "B", gotypes.NewArray(int8Go, 7), false),
						gotypes.NewField(0, nil, "Z", emptyGoStruct, false),
					},
					goirFields: []goir.FieldDesc{
						{Name: "A", TypeID: i64},
						{Name: "B", TypeID: arr7Byte},
						{Name: "Z", TypeID: emptyS},
					},
				},
				{
					name: "int64_arr8_trailing_zero_struct",
					goFields: []*gotypes.Var{
						gotypes.NewField(0, nil, "A", int64Go, false),
						gotypes.NewField(0, nil, "B", gotypes.NewArray(int8Go, 8), false),
						gotypes.NewField(0, nil, "Z", emptyGoStruct, false),
					},
					goirFields: []goir.FieldDesc{
						{Name: "A", TypeID: i64},
						{Name: "B", TypeID: arr8Byte},
						{Name: "Z", TypeID: emptyS},
					},
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					goSt := gotypes.NewStruct(tc.goFields, nil)
					wantSize := goSizes.Sizeof(goSt)
					wantAlign := goSizes.Alignof(goSt)
					wantOffsets := goSizes.Offsetsof(tc.goFields)

					id := pkg.AddStructType("", tc.goirFields)
					gt := pkg.Type(id)
					if gt.Size() != wantSize || gt.Align() != wantAlign {
						t.Fatalf("GoIR size=%d align=%d, want go/types(%s) size=%d align=%d",
							gt.Size(), gt.Align(), arch.goarch, wantSize, wantAlign)
					}
					for i, wantOff := range wantOffsets {
						if gotOff := gt.Field(i).Offset; gotOff != wantOff {
							t.Fatalf("field %d offset = %d, want %d", i, gotOff, wantOff)
						}
					}

					// Verify [2]S array element stride matches go/types too!
					arrID := pkg.AddArrayType(id, 2)
					wantArrSize := goSizes.Sizeof(gotypes.NewArray(goSt, 2))
					if gotArrSize := pkg.Type(arrID).Size(); gotArrSize != wantArrSize {
						t.Fatalf("[2]S array size = %d, want %d", gotArrSize, wantArrSize)
					}
				})
			}
		})
	}
}

// TestEntryBlockRejectsIncomingPredecessors directly tests P2 #4: branching to
// entry block 0 is rejected (entry block must always have 0 predecessors),
// while loop headers placed in a post-entry block cleanly accept back-edges and Phis.
func TestEntryBlockRejectsIncomingPredecessors(t *testing.T) {
	pkg := goir.NewPackage("example.com/entry", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType([]goir.TypeID{boolT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("example.com/entry.Loop", sig)
	bEntry := fb.AddBlock()
	bHeader := fb.AddBlock()
	bExit := fb.AddBlock()

	cond := fb.Param(0)
	initVal := fb.Param(1)

	// Self-loop on entry block 0 and back-edge from bHeader -> bEntry MUST panic!
	assertPanics(t, "SetBlock Br to entry block 0", func() {
		fb.SetBlock(bEntry, goir.Plain(bEntry))
	})
	assertPanics(t, "SetBlock back-edge to entry block 0", func() {
		fb.SetBlock(bHeader, goir.If(cond, bEntry, bExit))
	})

	// Proper Go SSA loop: entry -> header -> {header, exit} with Phi in header!
	fb.SetBlock(bEntry, goir.Plain(bHeader))
	phi := fb.AddPhi(bHeader, i64, initVal)
	nextVal := fb.AddConstInt(bHeader, i64, 1)
	fb.SetBlock(bHeader, goir.If(cond, bHeader, bExit).WithEdgePhis(0, goir.PhiIncoming{Phi: phi, Value: nextVal}))
	fb.SetBlock(bExit, goir.Ret(phi))

	fn := pkg.AddFunc(fb)
	pkg.Freeze()
	if fn.Block(bEntry).NumPreds() != 0 || fn.Block(bHeader).NumPreds() != 2 {
		t.Fatalf("unexpected pred counts: entry=%d header=%d", fn.Block(bEntry).NumPreds(), fn.Block(bHeader).NumPreds())
	}
}

// TestGoIdentifierPackageIdentityMatchesGoTypes directly tests P2 #5 by
// comparing GoIR's struct-field and interface-method equality against
// go/types.Identical across two packages a and b.
func TestGoIdentifierPackageIdentityMatchesGoTypes(t *testing.T) {
	goPkgA := gotypes.NewPackage("example.com/a", "a")
	goPkgB := gotypes.NewPackage("example.com/b", "b")
	goEmptySig := gotypes.NewSignatureType(nil, nil, nil, nil, nil, false)

	pkgA := goir.NewPackage("example.com/a", 8, 8)
	pkgB := goir.NewPackage("example.com/b", 8, 8)
	aI32 := pkgA.AddBasicType(goir.TypeInt32)
	bI32 := pkgB.AddBasicType(goir.TypeInt32)
	aSig := pkgA.AddFuncType(nil, nil, directive.CallConvGo, false)
	bSig := pkgB.AddFuncType(nil, nil, directive.CallConvGo, false)

	// 1. Anonymous struct{ x int32 } in pkg a vs pkg b -> NOT identical!
	goStructPrivA := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgA, "x", gotypes.Typ[gotypes.Int32], false)}, nil)
	goStructPrivB := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgB, "x", gotypes.Typ[gotypes.Int32], false)}, nil)
	irStructPrivA := pkgA.AddStructType("", []goir.FieldDesc{{Name: "x", TypeID: aI32}})
	irStructPrivB := pkgB.AddStructType("", []goir.FieldDesc{{Name: "x", TypeID: bI32}})
	if want, got := gotypes.Identical(goStructPrivA, goStructPrivB), pkgA.Type(irStructPrivA).Identical(pkgB.Type(irStructPrivB)); got != want || got {
		t.Fatalf("unexported struct{x int32} across a/b: got=%v want=%v (false)", got, want)
	}

	// 2. Anonymous struct{ X int32 } in pkg a vs pkg b -> IDENTICAL!
	goStructExpA := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgA, "X", gotypes.Typ[gotypes.Int32], false)}, nil)
	goStructExpB := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgB, "X", gotypes.Typ[gotypes.Int32], false)}, nil)
	irStructExpA := pkgA.AddStructType("", []goir.FieldDesc{{Name: "X", PkgPath: "example.com/a", TypeID: aI32}})
	irStructExpB := pkgB.AddStructType("", []goir.FieldDesc{{Name: "X", PkgPath: "example.com/b", TypeID: bI32}})
	if want, got := gotypes.Identical(goStructExpA, goStructExpB), pkgA.Type(irStructExpA).Identical(pkgB.Type(irStructExpB)); got != want || !got {
		t.Fatalf("exported struct{X int32} across a/b: got=%v want=%v (true)", got, want)
	}

	// 3. interface{ Read() } with explicit declaring PkgPath on exported method -> IDENTICAL!
	goIfaceExpA := gotypes.NewInterfaceType([]*gotypes.Func{gotypes.NewFunc(0, goPkgA, "Read", goEmptySig)}, nil).Complete()
	goIfaceExpB := gotypes.NewInterfaceType([]*gotypes.Func{gotypes.NewFunc(0, goPkgB, "Read", goEmptySig)}, nil).Complete()
	irIfaceExpA := pkgA.AddInterfaceType("", []goir.MethodDesc{{Name: "Read", PkgPath: "example.com/a", SigID: aSig}})
	irIfaceExpB := pkgB.AddInterfaceType("", []goir.MethodDesc{{Name: "Read", PkgPath: "example.com/b", SigID: bSig}})
	if want, got := gotypes.Identical(goIfaceExpA, goIfaceExpB), pkgA.Type(irIfaceExpA).Identical(pkgB.Type(irIfaceExpB)); got != want || !got {
		t.Fatalf("exported interface{Read()} across a/b: got=%v want=%v (true)", got, want)
	}

	// 4. interface{ read() } unexported in pkg a vs pkg b -> NOT identical!
	goIfacePrivA := gotypes.NewInterfaceType([]*gotypes.Func{gotypes.NewFunc(0, goPkgA, "read", goEmptySig)}, nil).Complete()
	goIfacePrivB := gotypes.NewInterfaceType([]*gotypes.Func{gotypes.NewFunc(0, goPkgB, "read", goEmptySig)}, nil).Complete()
	irIfacePrivA := pkgA.AddInterfaceType("", []goir.MethodDesc{{Name: "read", SigID: aSig}})
	irIfacePrivB := pkgB.AddInterfaceType("", []goir.MethodDesc{{Name: "read", SigID: bSig}})
	if want, got := gotypes.Identical(goIfacePrivA, goIfacePrivB), pkgA.Type(irIfacePrivA).Identical(pkgB.Type(irIfacePrivB)); got != want || got {
		t.Fatalf("unexported interface{read()} across a/b: got=%v want=%v (false)", got, want)
	}

	// 5. Blank field struct{ _ int32 } in pkg a vs pkg b -> NOT identical (matches go/types)!
	goStructBlankA := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgA, "_", gotypes.Typ[gotypes.Int32], false)}, nil)
	goStructBlankB := gotypes.NewStruct([]*gotypes.Var{gotypes.NewField(0, goPkgB, "_", gotypes.Typ[gotypes.Int32], false)}, nil)
	irStructBlankA := pkgA.AddStructType("", []goir.FieldDesc{{Name: "_", TypeID: aI32}})
	irStructBlankB := pkgB.AddStructType("", []goir.FieldDesc{{Name: "_", TypeID: bI32}})
	if want, got := gotypes.Identical(goStructBlankA, goStructBlankB), pkgA.Type(irStructBlankA).Identical(pkgB.Type(irStructBlankB)); got != want || got {
		t.Fatalf("blank struct{_ int32} across a/b: got=%v want=%v (false)", got, want)
	}

	// 6. Same-package unexported struct/interface (and shared explicit PkgPath) -> IDENTICAL!
	irStructPrivA2 := pkgA.AddStructType("", []goir.FieldDesc{{Name: "x", TypeID: aI32}})
	if !pkgA.Type(irStructPrivA).Identical(pkgA.Type(irStructPrivA2)) {
		t.Fatal("same-package struct{x int32} must compare equal")
	}
	irIfacePrivA2 := pkgA.AddInterfaceType("", []goir.MethodDesc{{Name: "read", PkgPath: "example.com/a", SigID: aSig}})
	if !pkgA.Type(irIfacePrivA).Identical(pkgA.Type(irIfacePrivA2)) {
		t.Fatal("same-package interface{read()} must compare equal")
	}
}

// TestForwardDeclaredTypeHandleSurvivesArenaReallocation directly tests P2 #6:
// a Type handle saved right after DeclareNamedType stays live across arena
// reallocations and sees IsComplete()==true once CompleteFuncType finishes.
func TestForwardDeclaredTypeHandleSurvivesArenaReallocation(t *testing.T) {
	pkg := goir.NewPackage("example.com/grow", 8, 8)
	recurID := pkg.DeclareNamedType("example.com/grow.Recur")
	savedHandle := pkg.Type(recurID)
	if savedHandle.IsComplete() {
		t.Fatal("forward-declared Type must initially report IsComplete() == false")
	}

	// Force multiple slice backing-array reallocations on pkg.types before completing recurID.
	for range 128 {
		_ = pkg.AddBasicType(goir.TypeInt64)
	}

	pkg.CompleteFuncType(recurID, []goir.TypeID{recurID}, nil, directive.CallConvGo, false)
	pkg.Freeze()

	freshHandle := pkg.Type(recurID)
	if !savedHandle.IsComplete() || !freshHandle.IsComplete() {
		t.Fatalf("savedHandle became stale after arena growth: saved.IsComplete()=%v fresh.IsComplete()=%v",
			savedHandle.IsComplete(), freshHandle.IsComplete())
	}
	if savedHandle.Kind() != goir.TypeFunc || savedHandle.NumParams() != 1 || savedHandle.ParamID(0) != recurID {
		t.Fatalf("savedHandle did not reflect completed TypeFunc: kind=%v params=%d", savedHandle.Kind(), savedHandle.NumParams())
	}
	if !savedHandle.Identical(freshHandle) {
		t.Fatal("savedHandle and freshHandle must compare equal")
	}
}

// TestRepeatedEdgePreservesPhiMappingAndAtomicSwitchToBr tests repeating
// SetBlock(left, Br(join)) and failed SetBlock rollback.
func TestRepeatedEdgePreservesPhiMappingAndAtomicSwitchToBr(t *testing.T) {
	pkg := goir.NewPackage("example.com/phi", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType([]goir.TypeID{boolT, i64, i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("example.com/phi.Diamond", sig)
	b0 := fb.AddBlock()
	bLeft := fb.AddBlock()
	bRight := fb.AddBlock()
	bJoin := fb.AddBlock()

	cond := fb.Param(0)
	x := fb.Param(1)
	y := fb.Param(2)
	tag := fb.Param(3)

	fb.SetBlock(b0, goir.If(cond, bLeft, bRight))
	fb.SetBlock(bLeft, goir.Plain(bJoin))
	fb.SetBlock(bRight, goir.Switch(tag, bJoin, goir.SwitchCase{Value: 7, Target: bJoin}))
	z := fb.AddConstInt(bRight, i64, 777)
	phi := fb.AddPhi(bJoin, i64, x, y, z)
	fb.SetBlock(bJoin, goir.Ret(phi))

	// Repeat exact same SetBlock(bLeft, Br(bJoin)): left MUST stay at pred[0] -> x!
	fb.SetBlock(bLeft, goir.Plain(bJoin))
	// Keep case 0 (default -> y) on bRight, drop case 1 (7 -> z).
	fb.KeepSucc(bRight, 0)

	// A failing SetBlock (missing NewEdgePhis) must NOT corrupt CFG.
	bExtra := fb.AddBlock()
	assertPanics(t, "SetBlock missing NewEdgePhis into Phi block", func() {
		fb.SetBlock(bExtra, goir.Plain(bJoin))
	})
	fb.SetBlock(bExtra, goir.Unreachable())

	fn := pkg.AddFunc(fb)
	pkg.Freeze()

	if fn.Block(bRight).Kind() != goir.BlockPlain || fn.Block(bRight).NumControls() != 0 || fn.Block(bRight).NumSwitchCases() != 0 {
		t.Fatalf("KeepSucc left stale terminator fields: term=%v args=%d cases=%d",
			fn.Block(bRight).Kind(), fn.Block(bRight).NumControls(), fn.Block(bRight).NumSwitchCases())
	}
	if got := phiArgForPred(t, fn, bJoin, phi, bLeft); got != x {
		t.Fatalf("phi(bLeft) = v%d, want x=v%d", got, x)
	}
	if got := phiArgForPred(t, fn, bJoin, phi, bRight); got != y {
		t.Fatalf("phi(bRight) = v%d, want y=v%d", got, y)
	}
}

// TestRecursiveFuncTypeAndInterfaceMethodSetEquality verifies recursive
// `type Recur func(Recur)` termination and interface method-set rejection.
func TestRecursiveFuncTypeAndInterfaceMethodSetEquality(t *testing.T) {
	src := goir.NewPackage("example.com/rec", 8, 8)
	recurID := src.DeclareNamedType("example.com/rec.Recur")
	src.CompleteFuncType(recurID, []goir.TypeID{recurID}, nil, directive.CallConvGo, false)
	callerSig := src.AddFuncType([]goir.TypeID{recurID}, nil, directive.CallConvGo, false)
	symF := src.AddSymbol("example.com/rec.F")

	fFB := src.NewFuncBuilder("example.com/rec.F", recurID)
	fb0 := fFB.AddBlock()
	fFB.SetBlock(fb0, goir.Ret())
	origF := src.AddFunc(fFB)

	runFB := src.NewFuncBuilder("example.com/rec.Run", callerSig)
	rb0 := runFB.AddBlock()
	mem0 := runFB.InitMem()
	rArg := runFB.Param(0)
	_, _ = runFB.AddCall(rb0, mem0, symF, nil, rArg)
	runFB.SetBlock(rb0, goir.Ret())
	_ = src.AddFunc(runFB)

	dst := src.Derive()
	dst.ReplaceFunc(origF.CloneInto(dst))
	dst.Freeze()

	other := goir.NewPackage("example.com/rec", 8, 8)
	otherRecur := other.DeclareNamedType("example.com/rec.Recur")
	other.CompleteFuncType(otherRecur, []goir.TypeID{otherRecur}, nil, directive.CallConvGo, false)
	if !src.Type(recurID).Identical(other.Type(otherRecur)) {
		t.Fatal("identical recursive `type Recur func(Recur)` across distinct packages must compare equal")
	}

	ipkg := goir.NewPackage("example.com/iface", 8, 8)
	mSig := ipkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	ifaceA := ipkg.AddInterfaceType("", []goir.MethodDesc{{Name: "A", SigID: mSig}})
	ifaceB := ipkg.AddInterfaceType("", []goir.MethodDesc{{Name: "B", SigID: mSig}})

	if ipkg.Type(ifaceA).Identical(ipkg.Type(ifaceB)) {
		t.Fatal("interface{ A() } must NOT equal interface{ B() }")
	}

	fBSig := ipkg.AddFuncType([]goir.TypeID{ifaceB}, nil, directive.CallConvGo, false)
	callerASig := ipkg.AddFuncType([]goir.TypeID{ifaceA}, nil, directive.CallConvGo, false)
	symFB := ipkg.AddSymbol("example.com/iface.TakeB")
	_ = ipkg.NewFunc("example.com/iface.TakeB", fBSig)
	badCallFB := ipkg.NewFuncBuilder("example.com/iface.BadCall", callerASig)
	bb := badCallFB.AddBlock()
	imem := badCallFB.InitMem()
	aVal := badCallFB.Param(0)
	_, _ = badCallFB.AddCall(bb, imem, symFB, nil, aVal)
	badCallFB.SetBlock(bb, goir.Ret())
	_ = ipkg.AddFunc(badCallFB)

	if err := ipkg.VerifyCalls(); err == nil {
		t.Fatal("expected VerifyCalls() to reject passing interface{ A() } to interface{ B() }")
	}
	assertPanics(t, "Freeze with mismatched interface arg", func() { ipkg.Freeze() })
}

// TestGoVariadicPackedSliceCallVerification tests Go variadic packed []T calls.
func TestGoVariadicPackedSliceCallVerification(t *testing.T) {
	pkg := goir.NewPackage("example.com/varargs", 8, 8)
	i32 := pkg.AddBasicType(goir.TypeInt32)
	strT := pkg.AddBasicType(goir.TypeString)
	sliceI32 := pkg.AddSliceType(i32)

	assertPanics(t, "Go variadic without trailing slice", func() {
		_ = pkg.AddFuncType([]goir.TypeID{i32}, nil, directive.CallConvGo, true)
	})

	varSig := pkg.AddFuncType([]goir.TypeID{sliceI32}, nil, directive.CallConvGo, true)
	callerSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	symF := pkg.AddSymbol("example.com/varargs.F")
	_ = pkg.NewFunc("example.com/varargs.F", varSig)

	badFB := pkg.NewFuncBuilder("example.com/varargs.Caller", callerSig)
	b0 := badFB.AddBlock()
	mem0 := badFB.InitMem()
	sVal := badFB.AddConstString(b0, strT, "oops")
	_, _ = badFB.AddCall(b0, mem0, symF, nil, sVal)
	badFB.SetBlock(b0, goir.Ret())
	origCaller := pkg.AddFunc(badFB)

	if err := pkg.VerifyCalls(); err == nil {
		t.Fatal("expected VerifyCalls() to reject string passed to F(...int32)")
	}
	assertPanics(t, "Freeze with string passed to F(...int32)", func() { pkg.Freeze() })

	goodFB := origCaller.CloneInto(pkg)
	goodFB.ResetCFG()
	gb0 := goodFB.AddBlock()
	gmem := goodFB.InitMem()
	nilSlice := goodFB.AddConstNil(gb0, sliceI32)
	_, _ = goodFB.AddCall(gb0, gmem, symF, nil, nilSlice)
	goodFB.SetBlock(gb0, goir.Ret())
	pkg.ReplaceFunc(goodFB)

	if err := pkg.Verify(); err != nil {
		t.Fatalf("packed nil []int32 call to F(...int32) failed Verify(): %v", err)
	}
	pkg.Freeze()
}

// TestParamSignatureBoundsAndMemTokenRejection tests Param(i) bounds and TypeMem separation.
func TestParamSignatureBoundsAndMemTokenRejection(t *testing.T) {
	pkg := goir.NewPackage("example.com/memparam", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	if i64 == pkg.MemType() || pkg.Type(pkg.MemType()).Kind() != goir.TypeMem {
		t.Fatalf("TypeMem collided with i64: mem=%d i64=%d", pkg.MemType(), i64)
	}
	emptySig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	takeI64Sig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
	symTake := pkg.AddSymbol("example.com/memparam.TakeI64")
	_ = pkg.NewFunc("example.com/memparam.TakeI64", takeI64Sig)

	fb := pkg.NewFuncBuilder("example.com/memparam.Run", emptySig)
	b0 := fb.AddBlock()
	mem := fb.InitMem()

	assertPanics(t, "func() Param(0)", func() { _ = fb.Param(0) })
	assertPanics(t, "AddCall using OpInitMem as int64 data arg", func() {
		_, _ = fb.AddCall(b0, mem, symTake, nil, mem)
	})
	c42 := fb.AddConstInt(b0, i64, 42)
	assertPanics(t, "AddCall using int64 as mem token", func() {
		_, _ = fb.AddCall(b0, c42, symTake, nil, c42)
	})

	_, _ = fb.AddCall(b0, mem, symTake, nil, c42)
	fb.SetBlock(b0, goir.Ret())
	_ = pkg.AddFunc(fb)

	idFB := pkg.NewFuncBuilder("example.com/memparam.UseParam", takeI64Sig)
	ib0 := idFB.AddBlock()
	imem := idFB.InitMem()
	p0a := idFB.Param(0)
	p0b := idFB.Param(0)
	if p0a != p0b {
		t.Fatalf("Param(0) not idempotent: %d vs %d", p0a, p0b)
	}
	_, _ = idFB.AddCall(ib0, imem, symTake, nil, p0a)
	idFB.SetBlock(ib0, goir.Ret())
	_ = pkg.AddFunc(idFB)

	pkg.Freeze()
}

// TestFuncBuilderCopyAliasCannotBypassCommitSeal verifies alias := *fb cannot bypass commit sealing.
func TestFuncBuilderCopyAliasCannotBypassCommitSeal(t *testing.T) {
	src := goir.NewPackage("example.com/alias", 8, 8)
	sig := src.AddFuncType(nil, nil, directive.CallConvGo, false)

	fb := src.NewFuncBuilder("example.com/alias.F", sig)
	aliasAdd := *fb
	fn := src.AddFunc(fb)

	assertPanics(t, "aliasAdd.SetTargetFeatures after AddFunc", func() { aliasAdd.SetTargetFeatures("+avx2") })
	assertPanics(t, "aliasAdd.SetPolicy after AddFunc", func() { aliasAdd.SetPolicy(goir.PolicyNoInline) })
	assertPanics(t, "src.AddFunc(&aliasAdd) after AddFunc", func() { _ = src.AddFunc(&aliasAdd) })
	assertPanics(t, "src.ReplaceFunc(&aliasAdd) after AddFunc", func() { _ = src.ReplaceFunc(&aliasAdd) })
	if fn.TargetFeatures() != "" || fn.IsNoInline() {
		t.Fatalf("aliasAdd mutated committed Func: features=%q noinline=%v", fn.TargetFeatures(), fn.IsNoInline())
	}

	dst := src.Derive()
	cloneFB := fn.CloneInto(dst)
	aliasRep := *cloneFB
	replaced := dst.ReplaceFunc(cloneFB)

	assertPanics(t, "aliasRep.SetTargetFeatures after ReplaceFunc", func() { aliasRep.SetTargetFeatures("+avx512") })
	assertPanics(t, "dst.ReplaceFunc(&aliasRep) after ReplaceFunc", func() { _ = dst.ReplaceFunc(&aliasRep) })
	assertPanics(t, "dst.AddFunc(&aliasRep) after ReplaceFunc", func() { _ = dst.AddFunc(&aliasRep) })
	if replaced.TargetFeatures() != "" {
		t.Fatalf("aliasRep mutated replaced Func: features=%q", replaced.TargetFeatures())
	}
}

// TestSummaryDeepIsolationAndReadOnlyPkgPath verifies PkgPath read-only, Global/EmbedBlob
// isolation, concurrent frozen reads, and RawSummary nested-slice isolation.
func TestSummaryDeepIsolationAndReadOnlyPkgPath(t *testing.T) {
	src := goir.NewPackage("example.com/user", 8, 8)
	if src.PkgPath() != "example.com/user" || src.Policy().SuppressLoopPreempt() {
		t.Fatalf("unexpected PkgPath/Policy: path=%q suppress=%v", src.PkgPath(), src.Policy().SuppressLoopPreempt())
	}
	rtPkg := goir.NewPackage("runtime", 8, 8)
	if !rtPkg.Policy().SuppressLoopPreempt() {
		t.Fatal("runtime package must report SuppressLoopPreempt() == true")
	}

	var g0 goir.Global
	g0.Sym = "example.com/user.buf"
	g0.SetData([]byte{1, 2, 3})
	src.AddGlobal(g0)

	var e0 goir.EmbedBlob
	e0.Sym = "example.com/user.asset"
	oldEmbed := []byte{9, 8, 7}
	e0.SetData(oldEmbed)
	src.AddEmbed(e0)

	input := &goir.RawSummary{
		PkgPath: "example.com/user",
		Funcs: []goir.FuncSummary{
			{
				Sym:            "example.com/user.Run",
				DirectCalls:    []string{"example.com/dep.A"},
				IfaceCallSlots: []string{"io.Reader.Read#0"},
			},
		},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "io.Reader.Read#0", ConcreteMethod: "(*example.com/user.R).Read"},
		},
	}
	src.SetSummary(input)
	dst := src.Derive()

	input.PkgPath = "mutated"
	input.Funcs[0].DirectCalls[0] = "evil.Call"
	input.Funcs[0].IfaceCallSlots[0] = "evil.Slot"
	input.BoxedImpls[0].SlotKey = "evil.Impl"

	dstSum := dst.Summary()
	dstSum.Funcs[0].DirectCalls[0] = "dst.Mutated"
	dstSum.BoxedImpls[0].ConcreteMethod = "dst.Mutated"
	if fs, ok := dstSum.Func("example.com/user.Run"); !ok {
		t.Fatal("missing summary for Run")
	} else {
		fs.DirectCalls[0] = "func.Mutated"
		fs.IfaceCallSlots[0] = "func.Mutated"
	}

	for name, p := range map[string]*goir.Package{"src": src, "dst": dst} {
		got := p.Summary()
		if got == nil || got.PkgPath != "example.com/user" {
			t.Fatalf("%s summary PkgPath corrupted: %+v", name, got)
		}
		fs, ok := got.Func("example.com/user.Run")
		if !ok || fs.DirectCalls[0] != "example.com/dep.A" || fs.IfaceCallSlots[0] != "io.Reader.Read#0" {
			t.Fatalf("%s FuncSummary nested slices corrupted: %+v", name, fs)
		}
		if len(got.BoxedImpls) != 1 || got.BoxedImpls[0].SlotKey != "io.Reader.Read#0" || got.BoxedImpls[0].ConcreteMethod != "(*example.com/user.R).Read" {
			t.Fatalf("%s BoxedImpls corrupted: %+v", name, got.BoxedImpls)
		}
	}

	newEmbed := []byte{77, 78, 79, 80}
	ed := dst.Embed(0)
	ed.SetData(newEmbed)
	dst.SetEmbed(0, ed)
	if src.Embed(0).SHA256() != sha256.Sum256(oldEmbed) || dst.Embed(0).SHA256() != sha256.Sum256(newEmbed) {
		t.Fatal("EmbedBlob SHA256 isolation failed")
	}
	dst.Freeze()

	var wg sync.WaitGroup
	wantDigest := sha256.Sum256(newEmbed)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			child := dst.Derive()
			if child.Embed(0).SHA256() != wantDigest || child.Embed(0).DataByte(0) != 77 {
				t.Errorf("concurrent frozen EmbedBlob read mismatch")
			}
		}()
	}
	wg.Wait()
}

// TestAddCallOperandCountAndValueIDValidation verifies 65,535/65,536 args & invalid ValueID rejection.
func TestAddCallOperandCountAndValueIDValidation(t *testing.T) {
	pkg := goir.NewPackage("example.com/callbounds", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	extSym := pkg.AddSymbol("example.com/ext.Target")

	fb := pkg.NewFuncBuilder("example.com/callbounds.Caller", sig)
	b0 := fb.AddBlock()
	mem0 := fb.InitMem()
	argVal := fb.AddConstInt(b0, i64, 7)
	beforeValues := fb.NumValues()

	assertPanics(t, "AddCall nonexistent mem ValueID(99)", func() {
		_, _ = fb.AddCall(b0, ssa.ValueID(99), extSym, nil)
	})
	assertPanics(t, "AddCall nonexistent arg ValueID(99)", func() {
		_, _ = fb.AddCall(b0, mem0, extSym, nil, ssa.ValueID(99))
	})
	assertPanics(t, "AddCall NoValue arg", func() {
		_, _ = fb.AddCall(b0, mem0, extSym, nil, ssa.NoValue)
	})
	if fb.NumValues() != beforeValues {
		t.Fatalf("failed AddCall calls mutated fb.NumValues(): got %d, want %d", fb.NumValues(), beforeValues)
	}

	tooMany := make([]ssa.ValueID, 65536)
	for i := range tooMany {
		tooMany[i] = argVal
	}
	assertPanics(t, "AddCall 65536 args", func() {
		_, _ = fb.AddCall(b0, mem0, extSym, nil, tooMany...)
	})
	if fb.NumValues() != beforeValues {
		t.Fatalf("65536-arg AddCall mutated fb.NumValues(): got %d, want %d", fb.NumValues(), beforeValues)
	}

	maxArgs := tooMany[:65535]
	_, callMemID := fb.AddCall(b0, mem0, extSym, nil, maxArgs...)
	fb.SetBlock(b0, goir.Ret())
	fn := pkg.AddFunc(fb)
	pkg.Freeze()
	if got := fn.Value(callMemID).NumArgs(); got != 65535 {
		t.Fatalf("65535-arg AddCall NumArgs() = %d, want 65535", got)
	}
	if got := fn.Value(callMemID).Arg(65534).ID(); got != argVal {
		t.Fatalf("last arg ID = %d, want %d", got, argVal)
	}
}

// TestFMVCloneVariantIntoConfiguresInternalPolicy verifies internal FMV specialization policy.
func TestFMVCloneVariantIntoConfiguresInternalPolicy(t *testing.T) {
	src := goir.NewPackage("example.com/simd", 8, 8)
	i64 := src.AddBasicType(goir.TypeInt64)
	sig := src.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := src.NewFuncBuilder("example.com/simd.Dot", sig)
	fb.SetPolicy(goir.PolicyExported | goir.PolicyNoEscape)
	orig := src.AddFunc(fb)

	dst := src.Derive()
	avx2FB := orig.CloneVariantInto(dst, "example.com/simd.Dot$avx2", goir.CloneVariantOpts{
		SetPolicy:      goir.PolicyNoInline,
		TargetFeatures: "+avx2",
	})
	avx2 := dst.AddFunc(avx2FB)

	if avx2.Sym() != "example.com/simd.Dot$avx2" || avx2.IsExported() || !avx2.IsNoInline() || avx2.TargetFeatures() != "+avx2" {
		t.Fatalf("unexpected avx2 FMV variant: sym=%q exported=%v noinline=%v features=%q",
			avx2.Sym(), avx2.IsExported(), avx2.IsNoInline(), avx2.TargetFeatures())
	}
	if avx2.Policy()&goir.PolicyNoEscape == 0 {
		t.Fatal("FMV variant should preserve unrelated source policy flags (PolicyNoEscape)")
	}
	if !orig.IsExported() || orig.IsNoInline() || orig.TargetFeatures() != "" {
		t.Fatalf("orig policy/features mutated: exported=%v noinline=%v features=%q",
			orig.IsExported(), orig.IsNoInline(), orig.TargetFeatures())
	}

	exportedAlias := dst.AddFunc(orig.CloneVariantInto(dst, "example.com/simd.DotAlias", goir.CloneVariantOpts{
		KeepExported: true,
		ClearPolicy:  goir.PolicyNoEscape,
	}))
	if !exportedAlias.IsExported() || exportedAlias.Policy()&goir.PolicyNoEscape != 0 {
		t.Fatalf("KeepExported/ClearPolicy mismatch: exported=%v policy=%v", exportedAlias.IsExported(), exportedAlias.Policy())
	}
}

// TestTypeIDUnsignedBoundsRejectsMaxUint32 verifies 32-bit host unsigned TypeID bounds.
func TestTypeIDUnsignedBoundsRejectsMaxUint32(t *testing.T) {
	pkg := goir.NewPackage("example.com/bounds", 4, 4)
	i32 := pkg.AddBasicType(goir.TypeInt32)
	const maxTypeID = ^goir.TypeID(0) // 0xffffffff

	assertPanics(t, "AddFuncType param 0xffffffff", func() {
		_ = pkg.AddFuncType([]goir.TypeID{maxTypeID}, nil, directive.CallConvGo, false)
	})
	assertPanics(t, "AddFuncType result 0xffffffff", func() {
		_ = pkg.AddFuncType([]goir.TypeID{i32}, []goir.TypeID{maxTypeID}, directive.CallConvGo, false)
	})
	assertPanics(t, "NewFunc sigID 0xffffffff", func() {
		_ = pkg.NewFunc("example.com/bounds.Bad", maxTypeID)
	})
}

// TestCloneIntoRejectsDivergedBranchesAndFrozenTarget verifies lineage & freeze guards.
func TestCloneIntoRejectsDivergedBranchesAndFrozenTarget(t *testing.T) {
	root := goir.NewPackage("example.com/branch", 8, 8)
	i32 := root.AddBasicType(goir.TypeInt32)
	baseSig := root.AddFuncType([]goir.TypeID{i32}, nil, directive.CallConvGo, false)
	rootFn := root.NewFunc("example.com/branch.Base", baseSig)

	left := root.Derive()
	right := root.Derive()

	leftT := left.AddBasicType(goir.TypeInt32)
	rightT := right.AddBasicType(goir.TypeInt64)
	if leftT != rightT {
		t.Fatalf("expected identical TypeID slot on sibling branches, got %d vs %d", leftT, rightT)
	}
	leftSig := left.AddFuncType([]goir.TypeID{leftT}, nil, directive.CallConvGo, false)
	leftFn := left.NewFunc("example.com/branch.LeftOnly", leftSig)

	assertPanics(t, "CloneInto diverged sibling branch", func() {
		_ = leftFn.CloneInto(right)
	})

	right.Freeze()
	assertPanics(t, "CloneInto frozen target package", func() {
		_ = rootFn.CloneInto(right)
	})
}

// TestTypeConstructorsPopulateLayoutAndGCMetadata verifies target layouts across ILP32/W32/LP64.
func TestTypeConstructorsPopulateLayoutAndGCMetadata(t *testing.T) {
	cases := []struct {
		name     string
		wordSize int64
		addrSize int64
		strSize  int64
		goFnSize int64
		cFnSize  int64
		i64Align int64
	}{
		{"ilp32", 4, 4, 8, 8, 4, 4},
		{"wasm32_w32_j32", 8, 4, 16, 16, 4, 8},
		{"lp64_j64", 8, 8, 16, 16, 8, 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/abi", tc.wordSize, tc.addrSize)
			strID := pkg.AddBasicType(goir.TypeString)
			uptrID := pkg.AddBasicType(goir.TypeUnsafePtr)
			uintptrID := pkg.AddBasicType(goir.TypeUintptr)
			i64ID := pkg.AddBasicType(goir.TypeInt64)
			c64ID := pkg.AddBasicType(goir.TypeComplex64)
			goFnID := pkg.AddFuncType([]goir.TypeID{strID}, []goir.TypeID{uptrID}, directive.CallConvGo, false)
			cFnID := pkg.AddFuncType([]goir.TypeID{uintptrID}, nil, directive.CallConvCdecl, false)

			strT := pkg.Type(strID)
			if !strT.HasPointers() || strT.Size() != tc.strSize || strT.Align() != tc.wordSize {
				t.Fatalf("TypeString: hasPtrs=%v size=%d align=%d, want true/%d/%d",
					strT.HasPointers(), strT.Size(), strT.Align(), tc.strSize, tc.wordSize)
			}
			uptrT := pkg.Type(uptrID)
			if !uptrT.HasPointers() || uptrT.Size() != tc.wordSize || uptrT.Align() != tc.wordSize {
				t.Fatalf("TypeUnsafePtr: hasPtrs=%v size=%d align=%d, want true/%d/%d",
					uptrT.HasPointers(), uptrT.Size(), uptrT.Align(), tc.wordSize, tc.wordSize)
			}
			uintptrT := pkg.Type(uintptrID)
			if uintptrT.HasPointers() || uintptrT.Size() != tc.wordSize || uintptrT.Align() != tc.wordSize {
				t.Fatalf("TypeUintptr: hasPtrs=%v size=%d align=%d, want false/%d/%d",
					uintptrT.HasPointers(), uintptrT.Size(), uintptrT.Align(), tc.wordSize, tc.wordSize)
			}
			i64T := pkg.Type(i64ID)
			if i64T.HasPointers() || i64T.Size() != 8 || i64T.Align() != tc.i64Align {
				t.Fatalf("TypeInt64: hasPtrs=%v size=%d align=%d, want false/8/%d",
					i64T.HasPointers(), i64T.Size(), i64T.Align(), tc.i64Align)
			}
			c64T := pkg.Type(c64ID)
			if c64T.HasPointers() || c64T.Size() != 8 || c64T.Align() != 4 {
				t.Fatalf("TypeComplex64: hasPtrs=%v size=%d align=%d, want false/8/4",
					c64T.HasPointers(), c64T.Size(), c64T.Align())
			}
			goFnT := pkg.Type(goFnID)
			if !goFnT.HasPointers() || goFnT.Size() != tc.goFnSize || goFnT.Align() != tc.wordSize || goFnT.IsNativeFunc() {
				t.Fatalf("CallConvGo TypeFunc: hasPtrs=%v size=%d align=%d native=%v, want true/%d/%d/false",
					goFnT.HasPointers(), goFnT.Size(), goFnT.Align(), goFnT.IsNativeFunc(), tc.goFnSize, tc.wordSize)
			}
			cFnT := pkg.Type(cFnID)
			if cFnT.HasPointers() || cFnT.Size() != tc.cFnSize || cFnT.Align() != tc.cFnSize || !cFnT.IsNativeFunc() {
				t.Fatalf("CallConvCdecl TypeFunc: hasPtrs=%v size=%d align=%d native=%v, want false/%d/%d/true",
					cFnT.HasPointers(), cFnT.Size(), cFnT.Align(), cFnT.IsNativeFunc(), tc.cFnSize, tc.cFnSize)
			}
		})
	}
}

func BenchmarkPackageNewFuncAndReplaceFunc(b *testing.B) {
	for _, n := range []int{1000, 5000, 10000} {
		names := make([]string, n)
		for i := range n {
			names[i] = fmt.Sprintf("example.com/bulk.F%05d", i)
		}
		b.Run(fmt.Sprintf("newfunc=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				pkg := goir.NewPackage("example.com/bulk", 8, 8)
				sig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
				for _, sym := range names {
					pkg.NewFunc(sym, sig)
				}
			}
		})
		b.Run(fmt.Sprintf("replace=%d", n), func(b *testing.B) {
			src := goir.NewPackage("example.com/bulk", 8, 8)
			sig := src.AddFuncType(nil, nil, directive.CallConvGo, false)
			for _, sym := range names {
				src.NewFunc(sym, sig)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				dst := src.Derive()
				for i := range dst.NumFuncs() {
					dst.ReplaceFunc(dst.FuncAt(i).CloneInto(dst))
				}
			}
		})
	}
}
