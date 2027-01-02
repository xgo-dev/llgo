package inline_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/inline"
)

func TestSizeOptInlinerDiscipline(t *testing.T) {
	buildPkg := func() (*goir.Package, *ipa.ProgramFacts) {
		pkg := goir.NewPackage("example.com/szinl", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		anyT := pkg.AddInterfaceType("", nil)
		fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		suspSig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		// 1. Tiny leaf getter (cost ~ 3): should inline even at multiple sites under -Os.
		fbTiny := pkg.NewFuncBuilder("example.com/szinl.tinyAdd", fnSig)
		bt := fbTiny.NewBlock()
		bt.Set(goir.Ret(bt.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fbTiny.Param(0), bt.AddConstInt(i64, 1).ID()).ID()))
		pkg.AddFunc(fbTiny)

		// 2. Medium leaf (~24 ops): inlines at -O2 multi-site, rejected at -Os multi-site.
		fbMed := pkg.NewFuncBuilder("example.com/szinl.medLeaf", fnSig)
		bm := fbMed.NewBlock()
		acc := fbMed.Param(0)
		c1 := bm.AddConstInt(i64, 1).ID()
		for range 22 {
			acc = bm.AddOp(goir.OpXor, i64, 0, 0, 0, 0, acc, c1).ID()
		}
		bm.Set(goir.Ret(acc))
		pkg.AddFunc(fbMed)

		// 3. Callee with cold panic path: inlines at -O2, rejected at multi-site -Os.
		fbPanic := pkg.NewFuncBuilder("example.com/szinl.checkedAdd", fnSig)
		bp0 := fbPanic.NewBlock()
		bpCold := fbPanic.NewBlock()
		bpFast := fbPanic.NewBlock()
		lt := bp0.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, fbPanic.Param(0), bp0.AddConstInt(i64, 0).ID())
		bp0.Set(goir.If(lt.ID(), bpCold.BlockID(), bpFast.BlockID()))
		nilAny := bpCold.AddConstNil(anyT).ID()
		_, _ = bpCold.AddMemOp(goir.OpPanic, fbPanic.InitMem(), 0, 0, 0, nil, nilAny)
		bpCold.Set(goir.Exit(nilAny))
		bpFast.Set(goir.Ret(bpFast.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fbPanic.Param(0), bpFast.AddConstInt(i64, 1).ID()).ID()))
		pkg.AddFunc(fbPanic)

		// 4. MaySuspend callee called from two sites (must not inline under -Os).
		fbSusp := pkg.NewFuncBuilder("example.com/szinl.suspHelper", suspSig)
		bs := fbSusp.NewBlock()
		rv, _ := bs.AddMemOp(goir.OpChanRecv, fbSusp.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fbSusp.Param(0))
		bs.Set(goir.Ret(bs.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, rv[0].ID(), fbSusp.Param(1)).ID()))
		pkg.AddFunc(fbSusp)

		symTiny := pkg.AddSymbol("example.com/szinl.tinyAdd")
		symMed := pkg.AddSymbol("example.com/szinl.medLeaf")
		symPanic := pkg.AddSymbol("example.com/szinl.checkedAdd")
		symSusp := pkg.AddSymbol("example.com/szinl.suspHelper")

		// Caller A and B both call tinyAdd, medLeaf, checkedAdd, and suspHelper.
		for _, cname := range []string{"example.com/szinl.CallerA", "example.com/szinl.CallerB"} {
			fc := pkg.NewFuncBuilder(cname, suspSig)
			cb := fc.NewBlock()
			m := fc.InitMem()
			r1, m1 := cb.AddCall(m, symTiny, []goir.TypeID{i64}, fc.Param(1))
			r2, m2 := cb.AddCall(m1.ID(), symMed, []goir.TypeID{i64}, r1[0].ID())
			r3, m3 := cb.AddCall(m2.ID(), symPanic, []goir.TypeID{i64}, r2[0].ID())
			r4, _ := cb.AddCall(m3.ID(), symSusp, []goir.TypeID{i64}, fc.Param(0), r3[0].ID())
			cb.Set(goir.Ret(r4[0].ID()))
			pkg.AddFunc(fc)
		}

		pkg.Freeze()
		sum := goir.ComputeSummary(pkg)
		facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{9})
		return pkg, facts
	}

	// Default (-O2): all four callees inline into CallerA.
	pkgO2, factsO2 := buildPkg()
	workO2 := pkgO2.Derive()
	if err := inline.Run(workO2, factsO2, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run(-O2): %v", err)
	}
	irO2 := workO2.Func("example.com/szinl.CallerA").String()
	for _, sym := range []string{"tinyAdd", "medLeaf", "checkedAdd", "suspHelper"} {
		if strings.Contains(irO2, sym) {
			t.Fatalf("-O2 expected %s inlined into CallerA:\n%s", sym, irO2)
		}
	}

	// OptimizeSize (-Os): tinyAdd inlines; medLeaf, checkedAdd, and suspHelper stay out-of-line.
	pkgOs, factsOs := buildPkg()
	workOs := pkgOs.Derive()
	if err := inline.Run(workOs, factsOs, inline.Options{OptimizeSize: true}); err != nil {
		t.Fatalf("inline.Run(-Os): %v", err)
	}
	if err := workOs.Verify(); err != nil {
		t.Fatalf("workOs.Verify: %v", err)
	}
	irOs := workOs.Func("example.com/szinl.CallerA").String()
	if strings.Contains(irOs, "tinyAdd") {
		t.Fatalf("-Os expected tinyAdd inlined into CallerA:\n%s", irOs)
	}
	for _, sym := range []string{"medLeaf", "checkedAdd", "suspHelper"} {
		if !strings.Contains(irOs, sym) {
			t.Fatalf("-Os must NOT inline multi-site %s into CallerA:\n%s", sym, irOs)
		}
	}
}

func TestSizeOptSingleUsePrivateAndDevirtWrapper(t *testing.T) {
	// Verify:
	// 1. A single-use private helper with cost ~44 (like reflect.mapassign_faststr)
	//    inlines under -Os because inlining eliminates the helper without duplication.
	// 2. A compact straight-line wrapper that locally creates an interface via a
	//    non-suspending call and dispatches an interface method (like sha256.Sum256)
	//    inlines under -Os even when IPA conservatively marks OpIfaceCall MaySuspend.
	pkg := goir.NewPackage("example.com/szopt2", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	writerMeth := goir.MethodDesc{Name: "Write", SigID: pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)}
	writerIface := pkg.AddInterfaceType("example.com/szopt2.Writer", []goir.MethodDesc{writerMeth})

	fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	newSig := pkg.AddFuncType(nil, []goir.TypeID{writerIface}, directive.CallConvGo, false)
	paramIfaceSig := pkg.AddFuncType([]goir.TypeID{writerIface, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Single-use private helper (~42 ops): must inline into OnlyCaller under -Os.
	fbSingle := pkg.NewFuncBuilder("example.com/szopt2.singleUseHelper", fnSig)
	bs := fbSingle.NewBlock()
	acc := fbSingle.Param(0)
	c1 := bs.AddConstInt(i64, 1).ID()
	for range 40 {
		acc = bs.AddOp(goir.OpXor, i64, 0, 0, 0, 0, acc, c1).ID()
	}
	bs.Set(goir.Ret(acc))
	pkg.AddFunc(fbSingle)

	// Non-suspending constructor returning Writer interface (PolicyNoInline keeps
	// OpCall newWriter inside sumWrapper, matching L2 cross-package sha256.Sum256).
	fbNew := pkg.NewFuncBuilder("example.com/szopt2.newWriter", newSig)
	fbNew.SetPolicy(goir.PolicyNoInline)
	bn := fbNew.NewBlock()
	bn.Set(goir.Ret(bn.AddConstNil(writerIface).ID()))
	pkg.AddFunc(fbNew)
	symNew := pkg.AddSymbol("example.com/szopt2.newWriter")

	// Local-interface devirt wrapper (like sha256.Sum256): calls newWriter + Write.
	fbDevirt := pkg.NewFuncBuilder("example.com/szopt2.sumWrapper", fnSig)
	bd := fbDevirt.NewBlock()
	wRes, m1 := bd.AddCall(fbDevirt.InitMem(), symNew, []goir.TypeID{writerIface})
	rRes, _ := bd.AddMemOp(goir.OpIfaceCall, m1.ID(), 0, pkg.AddSymbol("Write"), 0, []goir.TypeID{i64}, wRes[0].ID(), fbDevirt.Param(0))
	bd.Set(goir.Ret(rRes[0].ID()))
	pkg.AddFunc(fbDevirt)

	// Caller-supplied interface wrapper (NO local interface construction):
	// must NOT inline at multi-site when IPA marks it MaySuspend.
	fbParamIface := pkg.NewFuncBuilder("example.com/szopt2.paramIfaceWrapper", paramIfaceSig)
	bp := fbParamIface.NewBlock()
	pRes, _ := bp.AddMemOp(goir.OpIfaceCall, fbParamIface.InitMem(), 0, pkg.AddSymbol("Write"), 0, []goir.TypeID{i64}, fbParamIface.Param(0), fbParamIface.Param(1))
	bp.Set(goir.Ret(pRes[0].ID()))
	pkg.AddFunc(fbParamIface)

	symSingle := pkg.AddSymbol("example.com/szopt2.singleUseHelper")
	symDevirt := pkg.AddSymbol("example.com/szopt2.sumWrapper")
	symParamIface := pkg.AddSymbol("example.com/szopt2.paramIfaceWrapper")

	// Two callers invoke sumWrapper and paramIfaceWrapper; only Caller1 invokes singleUseHelper.
	fbC1 := pkg.NewFuncBuilder("example.com/szopt2.Caller1", paramIfaceSig)
	bc1 := fbC1.NewBlock()
	r1, mc1 := bc1.AddCall(fbC1.InitMem(), symSingle, []goir.TypeID{i64}, fbC1.Param(1))
	r2, mc2 := bc1.AddCall(mc1.ID(), symDevirt, []goir.TypeID{i64}, r1[0].ID())
	r3, _ := bc1.AddCall(mc2.ID(), symParamIface, []goir.TypeID{i64}, fbC1.Param(0), r2[0].ID())
	bc1.Set(goir.Ret(r3[0].ID()))
	pkg.AddFunc(fbC1)

	fbC2 := pkg.NewFuncBuilder("example.com/szopt2.Caller2", paramIfaceSig)
	bc2 := fbC2.NewBlock()
	q1, mq1 := bc2.AddCall(fbC2.InitMem(), symDevirt, []goir.TypeID{i64}, fbC2.Param(1))
	q2, _ := bc2.AddCall(mq1.ID(), symParamIface, []goir.TypeID{i64}, fbC2.Param(0), q1[0].ID())
	bc2.Set(goir.Ret(q2[0].ID()))
	pkg.AddFunc(fbC2)

	pkg.Freeze()
	sum := goir.ComputeSummary(pkg)
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{11})

	work := pkg.Derive()
	if err := inline.Run(work, facts, inline.Options{OptimizeSize: true}); err != nil {
		t.Fatalf("inline.Run(-Os): %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}
	irC1 := work.Func("example.com/szopt2.Caller1").String()
	if strings.Contains(irC1, "singleUseHelper") {
		t.Fatalf("-Os expected singleUseHelper inlined into Caller1:\n%s", irC1)
	}
	if strings.Contains(irC1, "sumWrapper") {
		t.Fatalf("-Os expected local-interface sumWrapper inlined into Caller1:\n%s", irC1)
	}
	if !strings.Contains(irC1, "paramIfaceWrapper") {
		t.Fatalf("-Os must NOT inline caller-supplied MaySuspend paramIfaceWrapper:\n%s", irC1)
	}
}

func TestSizeOptFastPathClosureGuard(t *testing.T) {
	// Models cross-package sync.Once.Do under -Os:
	//   - FastPathDo checks a non-suspending flag and only invokes suspending
	//     doSlow(f) on the cold branch (f is untouched on the fast path).
	//   - UncondDo always invokes suspending doSlow(f) (no fast path).
	// Under -Os:
	//   - CallerWithClosure passing local OpMakeClosure to FastPathDo MUST inline
	//     FastPathDo (enabling cold closure/cell sinking and eliminating fast-path allocs).
	//   - CallerWithFuncAddr passing static OpFuncAddr to FastPathDo MUST keep
	//     FastPathDo out-of-line (zero size bloat for non-allocating callers).
	//   - CallerUncond passing local OpMakeClosure to UncondDo MUST NOT inline.
	lib := goir.NewPackage("example.com/once", 8, 8)
	boolT := lib.AddBasicType(goir.TypeBool)
	i64 := lib.AddBasicType(goir.TypeInt64)
	ptrI64 := lib.AddPointerType(i64)
	uptr := lib.AddBasicType(goir.TypeUnsafePtr)
	fn0Sig := lib.AddFuncType(nil, nil, directive.CallConvGo, false)
	loadSig := lib.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	doSig := lib.AddFuncType([]goir.TypeID{ptrI64, uptr, fn0Sig}, nil, directive.CallConvGo, false)

	// Non-suspending fast-path check.
	fbLoad := lib.NewFuncBuilder("example.com/once.fastDone", loadSig)
	fbLoad.SetPolicy(goir.PolicyNoInline)
	bl := fbLoad.NewBlock()
	lv := bl.AddOp(goir.OpLoad, i64, fbLoad.InitMem(), 0, 0, 0, fbLoad.Param(0))
	bl.Set(goir.Ret(bl.AddOp(goir.OpCmpNE, boolT, 0, 0, 0, 0, lv.ID(), bl.AddConstInt(i64, 0).ID()).ID()))
	lib.AddFunc(fbLoad)
	symLoad := lib.AddSymbol("example.com/once.fastDone")

	// Suspending slow path.
	fbSlow := lib.NewFuncBuilder("example.com/once.doSlow", doSig)
	fbSlow.SetPolicy(goir.PolicyNoInline)
	bs := fbSlow.NewBlock()
	_, m1 := bs.AddMemOp(goir.OpChanRecv, fbSlow.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fbSlow.Param(1))
	_, _ = bs.AddMemOp(goir.OpCallIndirect, m1.ID(), 0, 0, 0, nil, fbSlow.Param(2))
	bs.Set(goir.Ret())
	lib.AddFunc(fbSlow)
	symSlow := lib.AddSymbol("example.com/once.doSlow")

	// FastPathDo: if !fastDone(p) { doSlow(p, ch, f) }.
	fbFast := lib.NewFuncBuilder("example.com/once.FastPathDo", doSig)
	bf0 := fbFast.NewBlock()
	bfSlow := fbFast.NewBlock()
	bfRet := fbFast.NewBlock()
	doneRes, mf1 := bf0.AddCall(fbFast.InitMem(), symLoad, []goir.TypeID{boolT}, fbFast.Param(0))
	notDone := bf0.AddOp(goir.OpNot, boolT, 0, 0, 0, 0, doneRes[0].ID())
	bf0.Set(goir.If(notDone.ID(), bfSlow.BlockID(), bfRet.BlockID()))
	_, mf2 := bfSlow.AddCall(mf1.ID(), symSlow, nil, fbFast.Param(0), fbFast.Param(1), fbFast.Param(2))
	bfSlow.Set(goir.Plain(bfRet.BlockID()))
	bfRet.AddPhi(lib.MemType(), mf1.ID(), mf2.ID())
	bfRet.Set(goir.Ret())
	lib.AddFunc(fbFast)

	// UncondDo: unconditional suspending doSlow(p, ch, f).
	fbUncond := lib.NewFuncBuilder("example.com/once.UncondDo", doSig)
	bu0 := fbUncond.NewBlock()
	_, _ = bu0.AddCall(fbUncond.InitMem(), symSlow, nil, fbUncond.Param(0), fbUncond.Param(1), fbUncond.Param(2))
	bu0.Set(goir.Ret())
	lib.AddFunc(fbUncond)
	lib.Freeze()

	callerPkg := goir.NewPackage("example.com/app", 8, 8)
	cBool := callerPkg.AddBasicType(goir.TypeBool)
	cI64 := callerPkg.AddBasicType(goir.TypeInt64)
	cPtrI64 := callerPkg.AddPointerType(cI64)
	cUPtr := callerPkg.AddBasicType(goir.TypeUnsafePtr)
	cFn0Sig := callerPkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	cLoadSig := callerPkg.AddFuncType([]goir.TypeID{cPtrI64}, []goir.TypeID{cBool}, directive.CallConvGo, false)
	cDoSig := callerPkg.AddFuncType([]goir.TypeID{cPtrI64, cUPtr, cFn0Sig}, nil, directive.CallConvGo, false)
	cRetPtrSig := callerPkg.AddFuncType([]goir.TypeID{cPtrI64, cUPtr}, []goir.TypeID{cPtrI64}, directive.CallConvGo, false)
	cVoidCallerSig := callerPkg.AddFuncType([]goir.TypeID{cPtrI64, cUPtr}, nil, directive.CallConvGo, false)
	callerPkg.NewFunc("example.com/once.FastPathDo", cDoSig)
	callerPkg.NewFunc("example.com/once.UncondDo", cDoSig)
	callerPkg.NewFunc("example.com/once.fastDone", cLoadSig)
	callerPkg.NewFunc("example.com/once.doSlow", cDoSig)
	symFastDo := callerPkg.AddSymbol("example.com/once.FastPathDo")
	symUncondDo := callerPkg.AddSymbol("example.com/once.UncondDo")
	symCLoad := callerPkg.AddSymbol("example.com/once.fastDone")
	symCSlow := callerPkg.AddSymbol("example.com/once.doSlow")

	fbCloBody := callerPkg.NewFuncBuilder("example.com/app.body", cFn0Sig)
	fbCloBody.NewBlock().Set(goir.Ret())
	callerPkg.AddFunc(fbCloBody)
	symBody := callerPkg.AddSymbol("example.com/app.body")

	// Non-tail-return caller (`FastPathDo(p, ch, clo); return p`, like lazyInit):
	// MUST inline FastPathDo under -Os.
	fbWithClo := callerPkg.NewFuncBuilder("example.com/app.CallerWithClosure", cRetPtrSig)
	bc0 := fbWithClo.NewBlock()
	clo, mc1 := bc0.AddMemOp(goir.OpMakeClosure, fbWithClo.InitMem(), 0, symBody, 0, []goir.TypeID{cFn0Sig}, fbWithClo.Param(0))
	_, _ = bc0.AddCall(mc1.ID(), symFastDo, nil, fbWithClo.Param(0), fbWithClo.Param(1), clo[0].ID())
	bc0.Set(goir.Ret(fbWithClo.Param(0)))
	callerPkg.AddFunc(fbWithClo)

	// Pure void tail-return caller (`FastPathDo(p, ch, clo); return`):
	// MUST NOT inline (preserves zero-$resume tail-passthrough).
	fbTailRet := callerPkg.NewFuncBuilder("example.com/app.CallerTailRet", cVoidCallerSig)
	bt0 := fbTailRet.NewBlock()
	tclo, mt1 := bt0.AddMemOp(goir.OpMakeClosure, fbTailRet.InitMem(), 0, symBody, 0, []goir.TypeID{cFn0Sig}, fbTailRet.Param(0))
	_, _ = bt0.AddCall(mt1.ID(), symFastDo, nil, fbTailRet.Param(0), fbTailRet.Param(1), tclo[0].ID())
	bt0.Set(goir.Ret())
	callerPkg.AddFunc(fbTailRet)

	// Loop caller (`for ... { FastPathDo(p, ch, clo) }`):
	// MUST NOT inline suspending callee into a loop under -Os.
	fbInLoop := callerPkg.NewFuncBuilder("example.com/app.CallerInLoop", cRetPtrSig)
	blEntry := fbInLoop.NewBlock()
	blHead := fbInLoop.NewBlock()
	blBody := fbInLoop.NewBlock()
	blExit := fbInLoop.NewBlock()
	blEntry.Set(goir.Plain(blHead.BlockID()))
	cond := blHead.AddOp(goir.OpCmpNE, cBool, 0, 0, 0, 0, blHead.AddConstInt(cI64, 1).ID(), blHead.AddConstInt(cI64, 0).ID())
	blHead.Set(goir.If(cond.ID(), blBody.BlockID(), blExit.BlockID()))
	blBody.Set(goir.Plain(blHead.BlockID()))
	loopMem := blHead.AddPhi(callerPkg.MemType(), fbInLoop.InitMem(), fbInLoop.InitMem())
	lclo, ml1 := blBody.AddMemOp(goir.OpMakeClosure, loopMem.ID(), 0, symBody, 0, []goir.TypeID{cFn0Sig}, fbInLoop.Param(0))
	_, ml2 := blBody.AddCall(ml1.ID(), symFastDo, nil, fbInLoop.Param(0), fbInLoop.Param(1), lclo[0].ID())
	loopMem.SetArg(1, ml2.ID())
	blExit.Set(goir.Ret(fbInLoop.Param(0)))
	callerPkg.AddFunc(fbInLoop)

	fbWithFunc := callerPkg.NewFuncBuilder("example.com/app.CallerWithFuncAddr", cRetPtrSig)
	bfn0 := fbWithFunc.NewBlock()
	faddr := bfn0.AddOp(goir.OpFuncAddr, cFn0Sig, 0, 0, symBody, 0)
	_, _ = bfn0.AddCall(fbWithFunc.InitMem(), symFastDo, nil, fbWithFunc.Param(0), fbWithFunc.Param(1), faddr.ID())
	bfn0.Set(goir.Ret(fbWithFunc.Param(0)))
	callerPkg.AddFunc(fbWithFunc)

	fbCallerUncond := callerPkg.NewFuncBuilder("example.com/app.CallerUncond", cRetPtrSig)
	bcu0 := fbCallerUncond.NewBlock()
	uclo, mcu1 := bcu0.AddMemOp(goir.OpMakeClosure, fbCallerUncond.InitMem(), 0, symBody, 0, []goir.TypeID{cFn0Sig}, fbCallerUncond.Param(0))
	_, _ = bcu0.AddCall(mcu1.ID(), symUncondDo, nil, fbCallerUncond.Param(0), fbCallerUncond.Param(1), uclo[0].ID())
	bcu0.Set(goir.Ret(fbCallerUncond.Param(0)))
	callerPkg.AddFunc(fbCallerUncond)

	// Local fast-path guard with TypeFunc as param 0 (bit 0) to verify
	// OpCallIndirect argOffset==1 does not confuse callee ArgID(0) with param 0.
	cIndGuardSig := callerPkg.AddFuncType([]goir.TypeID{cFn0Sig, cPtrI64, cUPtr}, nil, directive.CallConvGo, false)
	fbIndGuard := callerPkg.NewFuncBuilder("example.com/app.LocalFastGuard", cIndGuardSig)
	ig0 := fbIndGuard.NewBlock()
	igSlow := fbIndGuard.NewBlock()
	igRet := fbIndGuard.NewBlock()
	igDone, mig1 := ig0.AddCall(fbIndGuard.InitMem(), symCLoad, []goir.TypeID{cBool}, fbIndGuard.Param(1))
	igNot := ig0.AddOp(goir.OpNot, cBool, 0, 0, 0, 0, igDone[0].ID())
	ig0.Set(goir.If(igNot.ID(), igSlow.BlockID(), igRet.BlockID()))
	_, mig2 := igSlow.AddCall(mig1.ID(), symCSlow, nil, fbIndGuard.Param(1), fbIndGuard.Param(2), fbIndGuard.Param(0))
	igSlow.Set(goir.Plain(igRet.BlockID()))
	igRet.AddPhi(callerPkg.MemType(), mig1.ID(), mig2.ID())
	igRet.Set(goir.Ret())
	callerPkg.AddFunc(fbIndGuard)
	symIndGuard := callerPkg.AddSymbol("example.com/app.LocalFastGuard")

	// Indirect call site passing local OpMakeClosure in param 0 (ArgID(1)): MUST inline.
	fbIndClo := callerPkg.NewFuncBuilder("example.com/app.CallerIndirectClosure", cRetPtrSig)
	bic0 := fbIndClo.NewBlock()
	gVal1 := bic0.AddOp(goir.OpFuncAddr, cIndGuardSig, 0, 0, symIndGuard, 0)
	iclo, mic1 := bic0.AddMemOp(goir.OpMakeClosure, fbIndClo.InitMem(), 0, symBody, 0, []goir.TypeID{cFn0Sig}, fbIndClo.Param(0))
	_, _ = bic0.AddMemOp(goir.OpCallIndirect, mic1.ID(), 0, 0, 0, nil, gVal1.ID(), iclo[0].ID(), fbIndClo.Param(0), fbIndClo.Param(1))
	bic0.Set(goir.Ret(fbIndClo.Param(0)))
	callerPkg.AddFunc(fbIndClo)

	// Indirect call site where callee ArgID(0) is OpMakeClosure (not param 0!)
	// while param 0 (ArgID(1)) is static OpFuncAddr: MUST NOT inline!
	fbIndStatic := callerPkg.NewFuncBuilder("example.com/app.CallerIndirectFuncAddr", cRetPtrSig)
	bis0 := fbIndStatic.NewBlock()
	gClo, mis1 := bis0.AddMemOp(goir.OpMakeClosure, fbIndStatic.InitMem(), 0, symIndGuard, 0, []goir.TypeID{cIndGuardSig})
	sfaddr := bis0.AddOp(goir.OpFuncAddr, cFn0Sig, 0, 0, symBody, 0)
	_, _ = bis0.AddMemOp(goir.OpCallIndirect, mis1.ID(), 0, 0, 0, nil, gClo[0].ID(), sfaddr.ID(), fbIndStatic.Param(0), fbIndStatic.Param(1))
	bis0.Set(goir.Ret(fbIndStatic.Param(0)))
	callerPkg.AddFunc(fbIndStatic)
	callerPkg.Freeze()

	sumLib := goir.ComputeSummary(lib)
	sumApp := goir.ComputeSummary(callerPkg)
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{sumLib, sumApp}, [32]byte{12})

	work := callerPkg.Derive()
	readLib := func(sym string) (goir.Func, bool) {
		f := lib.Func(sym)
		return f, f.Valid() && f.IsDefined()
	}
	if err := inline.Run(work, facts, inline.Options{OptimizeSize: true, ReadBody: readLib}); err != nil {
		t.Fatalf("inline.Run(-Os): %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}
	if ir := work.Func("example.com/app.CallerWithClosure").String(); strings.Contains(ir, "FastPathDo") {
		t.Fatalf("-Os expected FastPathDo inlined at non-tail local OpMakeClosure site:\n%s", ir)
	}
	if ir := work.Func("example.com/app.CallerTailRet").String(); !strings.Contains(ir, "FastPathDo") {
		t.Fatalf("-Os must NOT inline FastPathDo at pure tail-return site:\n%s", ir)
	}
	if ir := work.Func("example.com/app.CallerInLoop").String(); !strings.Contains(ir, "FastPathDo") {
		t.Fatalf("-Os must NOT inline suspending FastPathDo inside a loop:\n%s", ir)
	}
	if ir := work.Func("example.com/app.CallerWithFuncAddr").String(); !strings.Contains(ir, "FastPathDo") {
		t.Fatalf("-Os must NOT inline FastPathDo at static OpFuncAddr site:\n%s", ir)
	}
	if ir := work.Func("example.com/app.CallerUncond").String(); !strings.Contains(ir, "UncondDo") {
		t.Fatalf("-Os must NOT inline unconditional suspending UncondDo:\n%s", ir)
	}
	if ir := work.Func("example.com/app.CallerIndirectClosure").String(); strings.Contains(ir, "CallIndirect") {
		t.Fatalf("-Os expected indirect LocalFastGuard inlined when param 0 (ArgID(1)) is OpMakeClosure:\n%s", ir)
	}
	if ir := work.Func("example.com/app.CallerIndirectFuncAddr").String(); !strings.Contains(ir, "CallIndirect") {
		t.Fatalf("-Os must NOT confuse OpCallIndirect callee ArgID(0) with param 0:\n%s", ir)
	}
}

func TestInitCallerSkipsNonTinySingleUsePrivateInlining(t *testing.T) {
	buildPkg := func() (*goir.Package, *ipa.ProgramFacts) {
		pkg := goir.NewPackage("example.com/initinl", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		initSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)

		// Tiny leaf helper (cost <= 14): still allowed in init().
		fbTiny := pkg.NewFuncBuilder("example.com/initinl.tinyLeaf", fnSig)
		bt := fbTiny.NewBlock()
		bt.Set(goir.Ret(bt.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fbTiny.Param(0), bt.AddConstInt(i64, 1).ID()).ID()))
		pkg.AddFunc(fbTiny)

		// Non-tiny single-use private helper (cost ~ 32, like edge.info[*ast.X]):
		// must NOT inline into init() even though localCalls == 1.
		fbMed := pkg.NewFuncBuilder("example.com/initinl.singleUseInitHelper", fnSig)
		bm := fbMed.NewBlock()
		acc := fbMed.Param(0)
		c1 := bm.AddConstInt(i64, 1).ID()
		for range 30 {
			acc = bm.AddOp(goir.OpXor, i64, 0, 0, 0, 0, acc, c1).ID()
		}
		bm.Set(goir.Ret(acc))
		pkg.AddFunc(fbMed)

		symTiny := pkg.AddSymbol("example.com/initinl.tinyLeaf")
		symMed := pkg.AddSymbol("example.com/initinl.singleUseInitHelper")

		fbInit := pkg.NewFuncBuilder("example.com/initinl.init", initSig)
		bi := fbInit.NewBlock()
		c0 := bi.AddConstInt(i64, 7).ID()
		r1, m1 := bi.AddCall(fbInit.InitMem(), symTiny, []goir.TypeID{i64}, c0)
		_, _ = bi.AddCall(m1.ID(), symMed, []goir.TypeID{i64}, r1[0].ID())
		bi.Set(goir.Ret())
		pkg.AddFunc(fbInit)

		pkg.Freeze()
		sum := goir.ComputeSummary(pkg)
		facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{13})
		return pkg, facts
	}

	for _, tc := range []struct {
		name string
		opts inline.Options
	}{
		{"O2", inline.Options{MaxCost: inline.DefaultMaxCost}},
		{"Os", inline.Options{OptimizeSize: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg, facts := buildPkg()
			work := pkg.Derive()
			if err := inline.Run(work, facts, tc.opts); err != nil {
				t.Fatalf("inline.Run(%s): %v", tc.name, err)
			}
			if err := work.Verify(); err != nil {
				t.Fatalf("work.Verify(%s): %v", tc.name, err)
			}
			initIR := work.Func("example.com/initinl.init").String()
			if strings.Contains(initIR, "tinyLeaf") {
				t.Fatalf("%s expected tinyLeaf inlined into init():\n%s", tc.name, initIR)
			}
			if !strings.Contains(initIR, "singleUseInitHelper") {
				t.Fatalf("%s must NOT inline single-use non-tiny helper into init():\n%s", tc.name, initIR)
			}
		})
	}
}

func TestSizeOptRefusesMultiCallerWBAndCallBloat(t *testing.T) {
	buildPkg := func() (*goir.Package, *ipa.ProgramFacts) {
		pkg := goir.NewPackage("example.com/szwb", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		ptrPtrI64 := pkg.AddPointerType(ptrI64)
		wbSig := pkg.AddFuncType([]goir.TypeID{ptrPtrI64, ptrI64}, nil, directive.CallConvGo, false)
		fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		callerSig := pkg.AddFuncType([]goir.TypeID{ptrPtrI64, ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		// 1. Multi-caller pointer write-barrier helper (cost ~ 2):
		//    inlines at -O2, rejected under -Os/-Oz to avoid WB duplication.
		fbWB := pkg.NewFuncBuilder("example.com/szwb.wbStore", wbSig)
		bwb := fbWB.NewBlock()
		_, _ = bwb.AddMemOp(goir.OpStore, fbWB.InitMem(), 0, 0, 0, nil, fbWB.Param(0), fbWB.Param(1))
		bwb.Set(goir.Ret())
		pkg.AddFunc(fbWB)

		// 2. Noinline sink + multi-caller call-bearing wrapper (cost ~ 9 > 6):
		//    inlines at -O2, rejected under -Os/-Oz.
		fbSink := pkg.NewFuncBuilder("example.com/szwb.extSink", fnSig)
		fbSink.SetPolicy(goir.PolicyNoInline)
		bsk := fbSink.NewBlock()
		bsk.Set(goir.Ret(fbSink.Param(0)))
		pkg.AddFunc(fbSink)
		symSink := pkg.AddSymbol("example.com/szwb.extSink")

		fbWrap := pkg.NewFuncBuilder("example.com/szwb.callWrap", fnSig)
		bw := fbWrap.NewBlock()
		x := bw.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fbWrap.Param(0), bw.AddConstInt(i64, 1).ID()).ID()
		x = bw.AddOp(goir.OpXor, i64, 0, 0, 0, 0, x, bw.AddConstInt(i64, 3).ID()).ID()
		x = bw.AddOp(goir.OpMul, i64, 0, 0, 0, 0, x, bw.AddConstInt(i64, 5).ID()).ID()
		r, _ := bw.AddCall(fbWrap.InitMem(), symSink, []goir.TypeID{i64}, x)
		bw.Set(goir.Ret(bw.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, r[0].ID(), bw.AddConstInt(i64, 7).ID()).ID()))
		pkg.AddFunc(fbWrap)

		// 3. Address-taken single-use private helper (cost ~ 22):
		//    inlines at -O2, rejected under -Os/-Oz because callee cannot be DCE'd.
		fbAddr := pkg.NewFuncBuilder("example.com/szwb.addrTakenHelper", fnSig)
		ba := fbAddr.NewBlock()
		acc := fbAddr.Param(0)
		c1 := ba.AddConstInt(i64, 1).ID()
		for range 20 {
			acc = ba.AddOp(goir.OpXor, i64, 0, 0, 0, 0, acc, c1).ID()
		}
		ba.Set(goir.Ret(acc))
		pkg.AddFunc(fbAddr)

		// 4. Tiny pure leaf (cost ~ 3): inlines at -O2, -Os, and -Oz.
		fbTiny := pkg.NewFuncBuilder("example.com/szwb.tinyPure", fnSig)
		bt := fbTiny.NewBlock()
		bt.Set(goir.Ret(bt.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fbTiny.Param(0), bt.AddConstInt(i64, 2).ID()).ID()))
		pkg.AddFunc(fbTiny)

		symWB := pkg.AddSymbol("example.com/szwb.wbStore")
		symWrap := pkg.AddSymbol("example.com/szwb.callWrap")
		symAddr := pkg.AddSymbol("example.com/szwb.addrTakenHelper")
		symTiny := pkg.AddSymbol("example.com/szwb.tinyPure")

		// CallerA invokes wbStore, callWrap, addrTakenHelper, tinyPure (and takes addrTakenHelper's address).
		fbA := pkg.NewFuncBuilder("example.com/szwb.CallerA", callerSig)
		ba0 := fbA.NewBlock()
		_ = ba0.AddOp(goir.OpFuncAddr, fnSig, 0, 0, symAddr, 0)
		_, ma1 := ba0.AddCall(fbA.InitMem(), symWB, nil, fbA.Param(0), fbA.Param(1))
		ra1, ma2 := ba0.AddCall(ma1.ID(), symWrap, []goir.TypeID{i64}, fbA.Param(2))
		ra2, ma3 := ba0.AddCall(ma2.ID(), symAddr, []goir.TypeID{i64}, ra1[0].ID())
		ra3, _ := ba0.AddCall(ma3.ID(), symTiny, []goir.TypeID{i64}, ra2[0].ID())
		ba0.Set(goir.Ret(ra3[0].ID()))
		pkg.AddFunc(fbA)

		// CallerB invokes wbStore, callWrap, tinyPure (multi-caller).
		fbB := pkg.NewFuncBuilder("example.com/szwb.CallerB", callerSig)
		bb0 := fbB.NewBlock()
		_, mb1 := bb0.AddCall(fbB.InitMem(), symWB, nil, fbB.Param(0), fbB.Param(1))
		rb1, mb2 := bb0.AddCall(mb1.ID(), symWrap, []goir.TypeID{i64}, fbB.Param(2))
		rb2, _ := bb0.AddCall(mb2.ID(), symTiny, []goir.TypeID{i64}, rb1[0].ID())
		bb0.Set(goir.Ret(rb2[0].ID()))
		pkg.AddFunc(fbB)

		pkg.Freeze()
		sum := goir.ComputeSummary(pkg)
		facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{19})
		return pkg, facts
	}

	hasCallTo := func(ir, sym string) bool {
		for _, line := range strings.Split(ir, "\n") {
			if strings.Contains(line, "Call ") && strings.Contains(line, sym) {
				return true
			}
		}
		return false
	}

	// -O2: unchanged, inlines all four callees into CallerA.
	pkgO2, factsO2 := buildPkg()
	workO2 := pkgO2.Derive()
	if err := inline.Run(workO2, factsO2, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run(-O2): %v", err)
	}
	irO2 := workO2.Func("example.com/szwb.CallerA").String()
	for _, sym := range []string{"wbStore", "callWrap", "addrTakenHelper", "tinyPure"} {
		if hasCallTo(irO2, sym) {
			t.Fatalf("-O2 expected %s inlined into CallerA:\n%s", sym, irO2)
		}
	}

	// -Os and -Oz: inline tinyPure, refuse wbStore, callWrap, and addrTakenHelper.
	for _, tc := range []struct {
		name string
		opts inline.Options
	}{
		{"Os", inline.Options{OptimizeSize: true}},
		{"Oz", inline.Options{OptimizeSize: true, MinSize: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg, facts := buildPkg()
			work := pkg.Derive()
			if err := inline.Run(work, facts, tc.opts); err != nil {
				t.Fatalf("inline.Run(%s): %v", tc.name, err)
			}
			if err := work.Verify(); err != nil {
				t.Fatalf("work.Verify(%s): %v", tc.name, err)
			}
			irA := work.Func("example.com/szwb.CallerA").String()
			if hasCallTo(irA, "tinyPure") {
				t.Fatalf("%s expected tinyPure inlined:\n%s", tc.name, irA)
			}
			for _, sym := range []string{"wbStore", "callWrap", "addrTakenHelper"} {
				if !hasCallTo(irA, sym) {
					t.Fatalf("%s must NOT inline %s into CallerA:\n%s", tc.name, sym, irA)
				}
			}
		})
	}
}

func TestSizeOptPreservesEscapeEnablingHelpersAndConstructors(t *testing.T) {
	buildPkg := func() (*goir.Package, *ipa.ProgramFacts) {
		pkg := goir.NewPackage("example.com/szesc", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		sinkSig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
		initSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
		ctorSig := pkg.AddFuncType(nil, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
		ptrHelperSig := pkg.AddFuncType([]goir.TypeID{ptrI64, boolT}, nil, directive.CallConvGo, false)
		callerSig := pkg.AddFuncType([]goir.TypeID{ptrI64, boolT}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)

		fbSink := pkg.NewFuncBuilder("example.com/szesc.extSink", sinkSig)
		fbSink.SetPolicy(goir.PolicyNoInline)
		fbSink.NewBlock().Set(goir.Ret())
		pkg.AddFunc(fbSink)
		symSink := pkg.AddSymbol("example.com/szesc.extSink")

		fbInit := pkg.NewFuncBuilder("example.com/szesc.initObj", initSig)
		fbInit.SetPolicy(goir.PolicyNoInline)
		fbInit.NewBlock().Set(goir.Ret())
		pkg.AddFunc(fbInit)
		symInit := pkg.AddSymbol("example.com/szesc.initObj")

		// 1. Multi-caller exported new(T) constructor (OpHeapAlloc + 1 call):
		//    inlines under -Os (escape promotion), refused under -Oz.
		fbCtor := pkg.NewFuncBuilder("example.com/szesc.NewObj", ctorSig)
		bc := fbCtor.NewBlock()
		ptr, mem1 := bc.AddMemOp(goir.OpHeapAlloc, fbCtor.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
		_, _ = bc.AddCall(mem1.ID(), symInit, nil, ptr[0].ID())
		bc.Set(goir.Ret(ptr[0].ID()))
		pkg.AddFunc(fbCtor)

		// 2. Multi-caller private pointer-param helper with 1 guarded call
		//    (like reflect.contentEscapes): inlines under -Os, refused under -Oz.
		fbPtr := pkg.NewFuncBuilder("example.com/szesc.guardEscape", ptrHelperSig)
		bp0, bp1, bp2 := fbPtr.NewBlock(), fbPtr.NewBlock(), fbPtr.NewBlock()
		bp0.Set(goir.If(fbPtr.Param(1), bp1.BlockID(), bp2.BlockID()))
		ld, memLd := bp1.AddMemOp(goir.OpLoad, fbPtr.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fbPtr.Param(0))
		_, _ = bp1.AddCall(memLd.ID(), symSink, nil, ld[0].ID())
		bp1.Set(goir.Ret())
		bp2.Set(goir.Ret())
		pkg.AddFunc(fbPtr)

		symCtor := pkg.AddSymbol("example.com/szesc.NewObj")
		symPtr := pkg.AddSymbol("example.com/szesc.guardEscape")

		for _, name := range []string{"example.com/szesc.CallerA", "example.com/szesc.CallerB"} {
			fb := pkg.NewFuncBuilder(name, callerSig)
			b := fb.NewBlock()
			_, m1 := b.AddCall(fb.InitMem(), symPtr, nil, fb.Param(0), fb.Param(1))
			res, _ := b.AddCall(m1.ID(), symCtor, []goir.TypeID{ptrI64})
			b.Set(goir.Ret(res[0].ID()))
			pkg.AddFunc(fb)
		}

		pkg.Freeze()
		sum := goir.ComputeSummary(pkg)
		return pkg, ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{23})
	}
	hasCallTo := func(ir, sym string) bool {
		for _, line := range strings.Split(ir, "\n") {
			if strings.Contains(line, "Call ") && strings.Contains(line, sym) {
				return true
			}
		}
		return false
	}

	// -Os: inlines both NewObj and guardEscape to preserve zero-alloc escape analysis.
	pkgOs, factsOs := buildPkg()
	workOs := pkgOs.Derive()
	if err := inline.Run(workOs, factsOs, inline.Options{OptimizeSize: true}); err != nil {
		t.Fatalf("inline.Run(-Os): %v", err)
	}
	irOs := workOs.Func("example.com/szesc.CallerA").String()
	for _, sym := range []string{"NewObj", "guardEscape"} {
		if hasCallTo(irOs, sym) {
			t.Fatalf("-Os expected %s inlined into CallerA:\n%s", sym, irOs)
		}
	}

	// -Oz: stays tighter and keeps both out-of-line across multiple callers.
	pkgOz, factsOz := buildPkg()
	workOz := pkgOz.Derive()
	if err := inline.Run(workOz, factsOz, inline.Options{OptimizeSize: true, MinSize: true}); err != nil {
		t.Fatalf("inline.Run(-Oz): %v", err)
	}
	irOz := workOz.Func("example.com/szesc.CallerA").String()
	for _, sym := range []string{"NewObj", "guardEscape"} {
		if !hasCallTo(irOz, sym) {
			t.Fatalf("-Oz must NOT inline %s into CallerA:\n%s", sym, irOz)
		}
	}
}
