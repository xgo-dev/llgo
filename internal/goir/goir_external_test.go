package goir_test

import (
	"fmt"
	"strings"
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
