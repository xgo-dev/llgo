package goir_test

import (
	"crypto/sha256"
	"fmt"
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
//     and same-package call, verify and freeze it.
//  2. Derive a child package, change only the callee's signature, and confirm
//     publication fails while the child stays editable and parent stays valid.
//  3. Update the caller, repeat an unchanged branch edge (verifying exact
//     left->x and right->y Phi mapping), replace a TermSwitch with TermBr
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
	calleeFB.SetTerm(cb0, goir.Ret(cArg0))
	origCallee := src.AddFunc(calleeFB)

	// Caller: diamond (entry -> {left, right} -> join) + switch block -> ret.
	// entry: CondBr(p0, left, right)
	// left:  x := p1; Br(join)
	// right: y := p2; Switch(p3, default: join, case 1: alt)
	// alt:   Br(join)  [joined via 3-way Phi: left->x, right->y, alt->z]
	// join:  phi = Phi(x, y, z); r = Call(Callee, phi); Ret(r)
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

	callerFB.SetTerm(bEntry, goir.CondBr(pCond, bLeft, bRight))
	callerFB.SetTerm(bLeft, goir.Br(bJoin))
	callerFB.SetTerm(bRight, goir.Switch(pTag, bJoin, goir.SwitchCase{Value: 1, Target: bAlt}))
	callerFB.SetTerm(bAlt, goir.Br(bJoin))

	// Join preds are [bLeft, bRight, bAlt].
	phiID := callerFB.AddPhi(bJoin, i32, pX, pY, cZ)
	callID := callerFB.AddCall(bJoin, mem0, symCallee, i32, phiID)
	callerFB.SetTerm(bJoin, goir.Ret(callID))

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
	calleeV2FB.SetTerm(cb2, goir.Ret(c2Arg0))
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

	// 3. Update Caller in dst:
	//    - First test repeated unchanged edge SetTerm(bLeft, Br(bJoin)) + Switch->Br on cloned CFG
	//      while verifying exact left->x and right->y Phi bindings & cleared switch cases.
	callerEdit := origCaller.CloneInto(dst)
	oldView := callerEdit.View()
	oldJoinBV := oldView.BlockView(bJoin)

	// Repeat exact same Br edge on bLeft: MUST NOT swap bLeft/bRight predecessor order or Phi mapping!
	callerEdit.SetTerm(bLeft, goir.Br(bJoin))
	// Replace Switch(pTag, default: bJoin, case 1: bAlt) with unconditional Br(bJoin):
	// retains (bRight, 0)->bJoin (keeping pY!), removes (bRight, 1)->bAlt, clears termArgs & swCases!
	callerEdit.SetTerm(bRight, goir.Br(bJoin))
	// Also detach unreachable bAlt from bJoin by terminating bAlt with UnreachableTerm:
	// removes bAlt from bJoin.preds AND splices cZ out of phiID!
	callerEdit.SetTerm(bAlt, goir.UnreachableTerm())

	// Recompute real dominator tree on the modified open builder BEFORE commit.
	dtEdited := callerEdit.DomTree()
	if !dtEdited.Dominates(bEntry, bJoin) || dtEdited.Dominates(bEntry, bAlt) {
		t.Fatal("bAlt should now be unreachable while bEntry still dominates bJoin")
	}
	if oldView.BlockView(bRight).NumTermArgs() != 0 {
		t.Fatalf("Switch->Br left stale termArgs=%d", oldView.BlockView(bRight).NumTermArgs())
	}
	if oldJoinBV.NumPreds() != 2 || oldJoinBV.Pred(0) != bLeft || oldJoinBV.Pred(1) != bRight {
		t.Fatalf("unexpected join preds after repeat Br + Switch->Br: n=%d", oldJoinBV.NumPreds())
	}
	if oldView.ValueArg(phiID, 0) != pX || oldView.ValueArg(phiID, 1) != pY {
		t.Fatalf("Phi mapping corrupted: got [%d, %d], want [left:%d, right:%d]",
			oldView.ValueArg(phiID, 0), oldView.ValueArg(phiID, 1), pX, pY)
	}

	// Now update Caller's signature & body to call newCallee(i64)->i64 cleanly.
	callerSigV2 := dst.AddFuncType([]goir.TypeID{boolT, i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	callerEdit.SetSigID(callerSigV2)
	callerEdit.ResetCFG()
	// ResetCFG MUST invalidate oldView and oldJoinBV immediately!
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

	callerEdit.SetTerm(nbEntry, goir.CondBr(nCond, nbLeft, nbRight))
	callerEdit.SetTerm(nbLeft, goir.Br(nbJoin))
	callerEdit.SetTerm(nbRight, goir.Br(nbJoin))
	nPhi := callerEdit.AddPhi(nbJoin, i64, nX, nY)
	// Repeat SetTerm(nbLeft, Br(nbJoin)) again on final diamond before commit.
	callerEdit.SetTerm(nbLeft, goir.Br(nbJoin))
	nCall := callerEdit.AddCall(nbJoin, nMem, symCallee, i64, nPhi)
	callerEdit.SetTerm(nbJoin, goir.Ret(nCall))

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

	// Commit Other cleanly as a valid definition, then Freeze dst.
	otherP0 := otherFB.Param(0)
	otherFB.SetTerm(0, goir.Ret(otherP0))
	_ = dst.AddFunc(otherFB)

	if err := dst.Verify(); err != nil {
		t.Fatalf("dst.Verify() failed: %v", err)
	}
	dst.Freeze()
	if !dst.IsFrozen() {
		t.Fatal("dst must be frozen")
	}

	// Verify final dst Phi mapping and Callee resolution.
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
	if origCaller.Block(bRight).Term() != goir.TermSwitch || origCaller.Block(bRight).NumSwitchCases() != 1 || origCaller.Block(bRight).NumTermArgs() != 1 {
		t.Fatal("parent src TermSwitch was mutated")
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

// TestRepeatedEdgePreservesPhiMappingAndAtomicSwitchToBr directly tests P1 #1
// (repeating SetTerm(left, Br(join)) preserves left->x, right->y) and P2 #5
// (replacing TermSwitch with TermBr clears termArgs and swCases, plus failed
// SetTerm leaves CFG untouched and multi-edge Switch->join distinguishes branches).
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

	fb.SetTerm(b0, goir.CondBr(cond, bLeft, bRight))
	fb.SetTerm(bLeft, goir.Br(bJoin))
	fb.SetTerm(bRight, goir.Switch(tag, bJoin, goir.SwitchCase{Value: 7, Target: bJoin}))
	// bJoin preds: [bLeft, (bRight,slot=0 default), (bRight,slot=1 case 7)]
	z := fb.AddConstInt(bRight, i64, 777)
	phi := fb.AddPhi(bJoin, i64, x, y, z)
	fb.SetTerm(bJoin, goir.Ret(phi))

	// Repeat exact same SetTerm(bLeft, Br(bJoin)): left MUST stay at pred[0] -> x!
	fb.SetTerm(bLeft, goir.Br(bJoin))

	// Replace TermSwitch (with 2 distinct edges to bJoin) with TermBr(bJoin):
	// retains (bRight, slot=0) -> y, removes ONLY (bRight, slot=1) -> z, clears termArgs & swCases!
	fb.SetTerm(bRight, goir.Br(bJoin))

	// A failing SetTerm (e.g. missing NewEdgePhis for a new edge into bJoin) must NOT corrupt CFG.
	bExtra := fb.AddBlock()
	assertPanics(t, "SetTerm missing NewEdgePhis into Phi block", func() {
		fb.SetTerm(bExtra, goir.Br(bJoin))
	})
	fb.SetTerm(bExtra, goir.UnreachableTerm())

	fn := pkg.AddFunc(fb)
	pkg.Freeze()

	if fn.Block(bRight).Term() != goir.TermBr || fn.Block(bRight).NumTermArgs() != 0 || fn.Block(bRight).NumSwitchCases() != 0 {
		t.Fatalf("Switch->Br left stale terminator fields: term=%v args=%d cases=%d",
			fn.Block(bRight).Term(), fn.Block(bRight).NumTermArgs(), fn.Block(bRight).NumSwitchCases())
	}
	if fn.Block(bJoin).NumPreds() != 2 || fn.Block(bJoin).Pred(0) != bLeft || fn.Block(bJoin).Pred(1) != bRight {
		t.Fatalf("unexpected bJoin preds after repeat Br + Switch->Br: count=%d", fn.Block(bJoin).NumPreds())
	}
	if got := phiArgForPred(t, fn, bJoin, phi, bLeft); got != x {
		t.Fatalf("phi(bLeft) = v%d, want x=v%d (swapped!)", got, x)
	}
	if got := phiArgForPred(t, fn, bJoin, phi, bRight); got != y {
		t.Fatalf("phi(bRight) = v%d, want y=v%d (swapped or dropped wrong switch branch!)", got, y)
	}
}

// TestRecursiveFuncTypeAndInterfaceMethodSetEquality directly tests P1 #2
// (`type Recur func(Recur)` terminates across parent/child & unrelated packages)
// and P1 #3 (`interface{ A() }` != `interface{ B() }`, plus unexported method PkgPath).
func TestRecursiveFuncTypeAndInterfaceMethodSetEquality(t *testing.T) {
	// 1. Recursive function type: `type Recur func(Recur)` across derived AND unrelated packages.
	src := goir.NewPackage("example.com/rec", 8, 8)
	voidT := src.AddBasicType(goir.TypeVoid)
	recurID := src.DeclareNamedType("example.com/rec.Recur")
	src.CompleteFuncType(recurID, []goir.TypeID{recurID}, nil, directive.CallConvGo, false)
	callerSig := src.AddFuncType([]goir.TypeID{recurID}, nil, directive.CallConvGo, false)
	symF := src.AddSymbol("example.com/rec.F")

	fFB := src.NewFuncBuilder("example.com/rec.F", recurID)
	fb0 := fFB.AddBlock()
	fFB.SetTerm(fb0, goir.Ret())
	origF := src.AddFunc(fFB)

	runFB := src.NewFuncBuilder("example.com/rec.Run", callerSig)
	rb0 := runFB.AddBlock()
	rArg := runFB.Param(0)
	runFB.AddCall(rb0, ssa.NoValue, symF, voidT, rArg)
	runFB.SetTerm(rb0, goir.Ret())
	_ = src.AddFunc(runFB)

	// Derive child, clone & replace F with same recursive signature, and freeze (must terminate!).
	dst := src.Derive()
	dst.ReplaceFunc(origF.CloneInto(dst))
	dst.Freeze()

	// Also verify recursive type equality across two completely unrelated packages (no lineage fast path!).
	other := goir.NewPackage("example.com/rec", 8, 8)
	otherRecur := other.DeclareNamedType("example.com/rec.Recur")
	other.CompleteFuncType(otherRecur, []goir.TypeID{otherRecur}, nil, directive.CallConvGo, false)
	if !src.Type(recurID).Equal(other.Type(otherRecur)) {
		t.Fatal("identical recursive `type Recur func(Recur)` across distinct packages must compare equal")
	}

	// 2. Interface method set equality: interface{ A() } vs interface{ B() } and unexported PkgPath.
	ipkg := goir.NewPackage("example.com/iface", 8, 8)
	iVoid := ipkg.AddBasicType(goir.TypeVoid)
	mSig := ipkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	ifaceA := ipkg.AddInterfaceType("", []goir.MethodDesc{{Name: "A", SigID: mSig}})
	ifaceB := ipkg.AddInterfaceType("", []goir.MethodDesc{{Name: "B", SigID: mSig}})
	ifacePrivP1 := ipkg.AddInterfaceType("", []goir.MethodDesc{{Name: "m", PkgPath: "example.com/p1", SigID: mSig}})
	ifacePrivP2 := ipkg.AddInterfaceType("", []goir.MethodDesc{{Name: "m", PkgPath: "example.com/p2", SigID: mSig}})

	if ipkg.Type(ifaceA).Equal(ipkg.Type(ifaceB)) {
		t.Fatal("interface{ A() } must NOT equal interface{ B() }")
	}
	if ipkg.Type(ifacePrivP1).Equal(ipkg.Type(ifacePrivP2)) {
		t.Fatal("unexported interface methods from distinct packages must NOT compare equal")
	}

	// Calling F(interface{ B() }) with an interface{ A() } value MUST fail VerifyCalls() and Freeze()!
	fBSig := ipkg.AddFuncType([]goir.TypeID{ifaceB}, nil, directive.CallConvGo, false)
	callerASig := ipkg.AddFuncType([]goir.TypeID{ifaceA}, nil, directive.CallConvGo, false)
	symFB := ipkg.AddSymbol("example.com/iface.TakeB")
	_ = ipkg.NewFunc("example.com/iface.TakeB", fBSig)
	badCallFB := ipkg.NewFuncBuilder("example.com/iface.BadCall", callerASig)
	bb := badCallFB.AddBlock()
	aVal := badCallFB.Param(0)
	badCallFB.AddCall(bb, ssa.NoValue, symFB, iVoid, aVal)
	badCallFB.SetTerm(bb, goir.Ret())
	_ = ipkg.AddFunc(badCallFB)

	if err := ipkg.VerifyCalls(); err == nil {
		t.Fatal("expected VerifyCalls() to reject passing interface{ A() } to interface{ B() }")
	}
	assertPanics(t, "Freeze with mismatched interface arg", func() { ipkg.Freeze() })
}

// TestGoVariadicPackedSliceCallVerification directly tests P1 #4: Go variadic
// functions require final parameter TypeSlice ([]T), reject string passed to
// F(...int32), and accept packed []int32 (including typed nil []int32).
func TestGoVariadicPackedSliceCallVerification(t *testing.T) {
	pkg := goir.NewPackage("example.com/varargs", 8, 8)
	voidT := pkg.AddBasicType(goir.TypeVoid)
	i32 := pkg.AddBasicType(goir.TypeInt32)
	strT := pkg.AddBasicType(goir.TypeString)
	sliceI32 := pkg.AddSliceType(i32)

	// Go variadic without trailing slice must panic.
	assertPanics(t, "Go variadic without trailing slice", func() {
		_ = pkg.AddFuncType([]goir.TypeID{i32}, nil, directive.CallConvGo, true)
	})

	varSig := pkg.AddFuncType([]goir.TypeID{sliceI32}, nil, directive.CallConvGo, true)
	callerSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	symF := pkg.AddSymbol("example.com/varargs.F")
	_ = pkg.NewFunc("example.com/varargs.F", varSig)

	// Passing string to F(...int32) MUST fail VerifyCalls() and Freeze()!
	badFB := pkg.NewFuncBuilder("example.com/varargs.Caller", callerSig)
	b0 := badFB.AddBlock()
	sVal := badFB.AddConstString(b0, strT, "oops")
	badFB.AddCall(b0, ssa.NoValue, symF, voidT, sVal)
	badFB.SetTerm(b0, goir.Ret())
	origCaller := pkg.AddFunc(badFB)

	if err := pkg.VerifyCalls(); err == nil {
		t.Fatal("expected VerifyCalls() to reject string passed to F(...int32)")
	}
	assertPanics(t, "Freeze with string passed to F(...int32)", func() { pkg.Freeze() })

	// Replacing caller with typed nil []int32 (representing F()) MUST pass and freeze!
	goodFB := origCaller.CloneInto(pkg)
	goodFB.ResetCFG()
	gb0 := goodFB.AddBlock()
	nilSlice := goodFB.AddConstNil(gb0, sliceI32)
	goodFB.AddCall(gb0, ssa.NoValue, symF, voidT, nilSlice)
	goodFB.SetTerm(gb0, goir.Ret())
	pkg.ReplaceFunc(goodFB)

	if err := pkg.Verify(); err != nil {
		t.Fatalf("packed nil []int32 call to F(...int32) failed Verify(): %v", err)
	}
	pkg.Freeze()
}

// TestParamSignatureBoundsAndMemTokenRejection directly tests P2 #7 (func()
// cannot fabricate Param(0); Param(i) is idempotent and signature-typed) and
// P2 #8 (OpInitMem has dedicated TypeMem and can never pass as an int64 arg).
func TestParamSignatureBoundsAndMemTokenRejection(t *testing.T) {
	pkg := goir.NewPackage("example.com/memparam", 8, 8)
	// First user type added is int64: TypeMem MUST remain distinct (TypeID 0 vs TypeID 1)!
	i64 := pkg.AddBasicType(goir.TypeInt64)
	voidT := pkg.AddBasicType(goir.TypeVoid)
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

	// P2 #7: func() calling Param(0) MUST panic immediately.
	assertPanics(t, "func() Param(0)", func() { _ = fb.Param(0) })

	// P2 #8: passing OpInitMem as an int64 data arg MUST panic immediately.
	assertPanics(t, "AddCall using OpInitMem as int64 data arg", func() {
		fb.AddCall(b0, mem, symTake, voidT, mem)
	})
	// Passing an int64 data value as mem token MUST ALSO panic.
	c42 := fb.AddConstInt(b0, i64, 42)
	assertPanics(t, "AddCall using int64 as mem token", func() {
		fb.AddCall(b0, c42, symTake, voidT, c42)
	})

	// Valid call using real constant c42 and real mem token succeeds and freezes!
	fb.AddCall(b0, mem, symTake, voidT, c42)
	fb.SetTerm(b0, goir.Ret())
	_ = pkg.AddFunc(fb)

	// Verify Param(0) idempotency on a function that actually has an int64 parameter.
	idFB := pkg.NewFuncBuilder("example.com/memparam.UseParam", takeI64Sig)
	ib0 := idFB.AddBlock()
	p0a := idFB.Param(0)
	p0b := idFB.Param(0)
	if p0a != p0b {
		t.Fatalf("Param(0) not idempotent: %d vs %d", p0a, p0b)
	}
	idFB.AddCall(ib0, ssa.NoValue, symTake, voidT, p0a)
	idFB.SetTerm(ib0, goir.Ret())
	_ = pkg.AddFunc(idFB)

	pkg.Freeze()
}

// TestFuncBuilderCopyAliasCannotBypassCommitSeal verifies that copying a
// FuncBuilder by value (alias := *fb) prior to AddFunc or ReplaceFunc cannot
// mutate the registered Func or re-commit the same record through alias.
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

// TestSummaryDeepIsolationAndReadOnlyPkgPath verifies that Package.PkgPath is
// read-only (preventing post-freeze Policy spoofing), Global/EmbedBlob payloads
// are isolated with race-free concurrent reads when frozen, and RawSummary nested
// slices are deep-isolated on both SetSummary and Summary/Func reads.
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

	// Mutate original input AND returned dst summaries; src and dst must remain untouched.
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

	// Update dst embed & verify frozen concurrent Derive() + EmbedBlob reads under -race.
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

// TestAddCallOperandCountAndValueIDValidation verifies the 65,535 / 65,536
// operand limit and invalid memory/argument ValueID rejection before arena mutation.
func TestAddCallOperandCountAndValueIDValidation(t *testing.T) {
	pkg := goir.NewPackage("example.com/callbounds", 8, 8)
	voidT := pkg.AddBasicType(goir.TypeVoid)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	extSym := pkg.AddSymbol("example.com/ext.Target")

	fb := pkg.NewFuncBuilder("example.com/callbounds.Caller", sig)
	b0 := fb.AddBlock()
	mem0 := fb.InitMem()
	argVal := fb.AddConstInt(b0, i64, 7)
	beforeValues := fb.NumValues()

	assertPanics(t, "AddCall nonexistent mem ValueID(99)", func() {
		fb.AddCall(b0, ssa.ValueID(99), extSym, voidT)
	})
	assertPanics(t, "AddCall nonexistent arg ValueID(99)", func() {
		fb.AddCall(b0, mem0, extSym, voidT, ssa.ValueID(99))
	})
	assertPanics(t, "AddCall NoValue arg", func() {
		fb.AddCall(b0, mem0, extSym, voidT, ssa.NoValue)
	})
	if fb.NumValues() != beforeValues {
		t.Fatalf("failed AddCall calls mutated fb.NumValues(): got %d, want %d", fb.NumValues(), beforeValues)
	}

	tooMany := make([]ssa.ValueID, 65536)
	for i := range tooMany {
		tooMany[i] = argVal
	}
	assertPanics(t, "AddCall 65536 args", func() {
		fb.AddCall(b0, mem0, extSym, voidT, tooMany...)
	})
	if fb.NumValues() != beforeValues {
		t.Fatalf("65536-arg AddCall mutated fb.NumValues(): got %d, want %d", fb.NumValues(), beforeValues)
	}

	maxArgs := tooMany[:65535]
	callID := fb.AddCall(b0, mem0, extSym, voidT, maxArgs...)
	fb.SetTerm(b0, goir.Ret())
	fn := pkg.AddFunc(fb)
	pkg.Freeze()
	if got := fn.Value(callID).NumArgs(); got != 65535 {
		t.Fatalf("65535-arg AddCall NumArgs() = %d, want 65535", got)
	}
	if got := fn.Value(callID).Arg(65534).ID(); got != argVal {
		t.Fatalf("last arg ID = %d, want %d", got, argVal)
	}
}

// TestFMVCloneVariantIntoConfiguresInternalPolicy verifies that creating an
// internal FMV specialization (such as $avx2) from an exported function strips
// PolicyExported by default, applies PolicyNoInline and TargetFeatures("+avx2"),
// and leaves the original exported function's policy untouched.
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

// TestTypeIDUnsignedBoundsRejectsMaxUint32 verifies that TypeID(0xffffffff)
// (which casts to -1 as signed 32-bit int on 386/arm hosts) is rejected in both
// AddFuncType (params & results) and NewFunc across 32-bit and 64-bit hosts.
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

// TestCloneIntoRejectsDivergedBranchesAndFrozenTarget verifies that CloneInto
// rejects sibling-branch cloning and cloning into a frozen target package.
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

// TestTypeConstructorsPopulateLayoutAndGCMetadata verifies that AddBasicType and
// AddFuncType fill exact target Size, Align, and HasPointers across ILP32 (4,4),
// Wasm32 W32/J32 (8,4), and LP64/J64 (8,8).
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
