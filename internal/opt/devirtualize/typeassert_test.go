package devirtualize_test

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/opt/devirtualize"
)

func buildTypeSwitchPkg(t *testing.T, pkgPath string) (*goir.Package, *goir.RawSummary) {
	t.Helper()

	p := goir.NewPackage(pkgPath, 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	f64T := p.AddBasicType(goir.TypeFloat64)
	c128T := p.AddBasicType(goir.TypeComplex128)
	boolT := p.AddBasicType(goir.TypeBool)
	i64T := p.AddBasicType(goir.TypeInt64)
	bigArrT := p.AddArrayType(i64T, 16) // 128 B large aggregate
	anyT := p.AddInterfaceType("", nil)
	writerSig := p.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)
	writerT := p.AddInterfaceType(pkgPath+".Writer", []goir.MethodDesc{{Name: "Write", SigID: writerSig}})

	addHelper := func(sym string, argT goir.TypeID) {
		sig := p.AddFuncType([]goir.TypeID{argT}, []goir.TypeID{intT}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder(sym, sig)
		fb.SetPolicy(goir.PolicyNoInline)
		b0 := fb.NewBlock()
		c := b0.AddConstInt(intT, 1)
		b0.Set(goir.Ret(c.ID()))
		p.AddFunc(fb)
	}
	addHelper(pkgPath+".fmtFloat", f64T)
	addHelper(pkgPath+".fmtComplex", c128T)
	addHelper(pkgPath+".fmtInt", intT)
	addHelper(pkgPath+".fmtBig", bigArrT)

	// 1. FormatSwitch(x any) int:
	//    switch v := x.(type) {
	//    case float64:    return fmtFloat(v)
	//    case [16]int64:  return fmtBig(v)
	//    case int:        return fmtInt(v)
	//    case complex128: return fmtComplex(v)
	//    default:         return 0
	//    }
	swSig := p.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder(pkgPath+".FormatSwitch", swSig)
	b0 := fb.NewBlock()
	bFloat := fb.NewBlock()
	bNext1 := fb.NewBlock()
	bBig := fb.NewBlock()
	bNext2 := fb.NewBlock()
	bInt := fb.NewBlock()
	bNext3 := fb.NewBlock()
	bComp := fb.NewBlock()
	bDef := fb.NewBlock()
	bDone := fb.NewBlock()

	x := fb.Param(0)
	mem0 := fb.InitMem()

	resF, memF := b0.AddMemOp(goir.OpTypeAssert, mem0, 0, 0, f64T, []goir.TypeID{f64T, boolT}, x)
	b0.Set(goir.If(resF[1].ID(), bFloat.BlockID(), bNext1.BlockID()))

	callF, callFMem := bFloat.AddCall(memF.ID(), p.InternSymbol(pkgPath+".fmtFloat"), []goir.TypeID{intT}, resF[0].ID())
	bFloat.Set(goir.Plain(bDone.BlockID()))

	resB, memB := bNext1.AddMemOp(goir.OpTypeAssert, memF.ID(), 0, 0, bigArrT, []goir.TypeID{bigArrT, boolT}, x)
	bNext1.Set(goir.If(resB[1].ID(), bBig.BlockID(), bNext2.BlockID()))

	callB, callBMem := bBig.AddCall(memB.ID(), p.InternSymbol(pkgPath+".fmtBig"), []goir.TypeID{intT}, resB[0].ID())
	bBig.Set(goir.Plain(bDone.BlockID()))

	resI, memI := bNext2.AddMemOp(goir.OpTypeAssert, memB.ID(), 0, 0, intT, []goir.TypeID{intT, boolT}, x)
	bNext2.Set(goir.If(resI[1].ID(), bInt.BlockID(), bNext3.BlockID()))

	callI, callIMem := bInt.AddCall(memI.ID(), p.InternSymbol(pkgPath+".fmtInt"), []goir.TypeID{intT}, resI[0].ID())
	bInt.Set(goir.Plain(bDone.BlockID()))

	resC, memC := bNext3.AddMemOp(goir.OpTypeAssert, memI.ID(), 0, 0, c128T, []goir.TypeID{c128T, boolT}, x)
	bNext3.Set(goir.If(resC[1].ID(), bComp.BlockID(), bDef.BlockID()))

	callC, callCMem := bComp.AddCall(memC.ID(), p.InternSymbol(pkgPath+".fmtComplex"), []goir.TypeID{intT}, resC[0].ID())
	bComp.Set(goir.Plain(bDone.BlockID()))

	defZero := bDef.AddConstInt(intT, 0)
	bDef.Set(goir.Plain(bDone.BlockID()))

	// bDone merges all 5 paths with data + mem Phis.
	_ = bDone.AddPhi(p.MemType(), callFMem.ID(), callBMem.ID(), callIMem.ID(), callCMem.ID(), memC.ID())
	outPhi := bDone.AddPhi(intT, callF[0].ID(), callB[0].ID(), callI[0].ID(), callC[0].ID(), defZero.ID())
	bDone.Set(goir.Ret(outPhi.ID()))
	p.AddFunc(fb)

	// 2. CommaOKReturn(x any) (float64, bool): uses BOTH extracted value and bool.
	okSig := p.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{f64T, boolT}, directive.CallConvGo, false)
	okFB := p.NewFuncBuilder(pkgPath+".CommaOKReturn", okSig)
	ob0 := okFB.NewBlock()
	oRes, _ := ob0.AddMemOp(goir.OpTypeAssert, okFB.InitMem(), 0, 0, f64T, []goir.TypeID{f64T, boolT}, okFB.Param(0))
	ob0.Set(goir.Ret(oRes[0].ID(), oRes[1].ID()))
	p.AddFunc(okFB)

	// 3. DirectPanicAssert(x any) float64: non-comma-ok (must NOT be folded!).
	panSig := p.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{f64T}, directive.CallConvGo, false)
	panFB := p.NewFuncBuilder(pkgPath+".DirectPanicAssert", panSig)
	pb0 := panFB.NewBlock()
	pRes, _ := pb0.AddMemOp(goir.OpTypeAssert, panFB.InitMem(), 0, 0, f64T, []goir.TypeID{f64T}, panFB.Param(0))
	pb0.Set(goir.Ret(pRes[0].ID()))
	p.AddFunc(panFB)

	// 4. IfaceTargetAssert(x any) bool: interface target (must NOT be folded!).
	ifSig := p.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	ifFB := p.NewFuncBuilder(pkgPath+".IfaceTargetAssert", ifSig)
	ib0 := ifFB.NewBlock()
	iRes, _ := ib0.AddMemOp(goir.OpTypeAssert, ifFB.InitMem(), 0, 0, writerT, []goir.TypeID{writerT, boolT}, ifFB.Param(0))
	ib0.Set(goir.Ret(iRes[1].ID()))
	p.AddFunc(ifFB)

	p.Freeze()
	return p, goir.ComputeSummary(p)
}

func buildMainBoxingIntOnly(t *testing.T, depPkg string) *goir.RawSummary {
	t.Helper()
	app := goir.NewPackage("main", 8, 8)
	intT := app.AddBasicType(goir.TypeInt)
	f64T := app.AddBasicType(goir.TypeFloat64)
	boolT := app.AddBasicType(goir.TypeBool)
	anyT := app.AddInterfaceType("", nil)
	voidSig := app.AddFuncType(nil, nil, directive.CallConvGo, false)
	fb := app.NewFuncBuilder("main.main", voidSig)
	b0 := fb.NewBlock()
	c42 := b0.AddConstInt(intT, 42)
	boxed, m1 := b0.AddMemOp(goir.OpMakeIface, fb.InitMem(), 0, 0, intT, []goir.TypeID{anyT}, c42.ID())
	_, m2 := b0.AddCall(m1.ID(), app.InternSymbol(depPkg+".FormatSwitch"), []goir.TypeID{intT}, boxed[0].ID())
	_, m3 := b0.AddCall(m2.ID(), app.InternSymbol(depPkg+".CommaOKReturn"), []goir.TypeID{f64T, boolT}, boxed[0].ID())
	_, m4 := b0.AddCall(m3.ID(), app.InternSymbol(depPkg+".DirectPanicAssert"), []goir.TypeID{f64T}, boxed[0].ID())
	_, _ = b0.AddCall(m4.ID(), app.InternSymbol(depPkg+".IfaceTargetAssert"), []goir.TypeID{boolT}, boxed[0].ID())
	b0.Set(goir.Ret())
	app.AddFunc(fb)
	app.SetSummary(&goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{Imports: []string{depPkg}, InitPure: true}})
	app.Freeze()
	return goir.ComputeSummary(app)
}

func TestClosedWorldTypeAssertFoldingAndDeadBranchPruning(t *testing.T) {
	const depPkg = "example.com/fmtlike"
	dep, depSum := buildTypeSwitchPkg(t, depPkg)
	mainSum := buildMainBoxingIntOnly(t, depPkg)
	salt := sha256.Sum256([]byte("ta-fold-test"))
	facts := ipa.Analyze([]*goir.RawSummary{mainSum, depSum}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})

	// Run full Stage 4 opt pipeline with CheckIR enabled!
	optPkg, err := opt.Run(dep, facts, opt.Options{CheckIR: true})
	if err != nil {
		t.Fatalf("opt.Run failed: %v", err)
	}

	// 1. FormatSwitch: dead arms (float64, [16]int64, complex128) and their calls
	//    MUST be completely pruned; ONLY OpTypeAssert<int> and fmtInt survive.
	sw := optPkg.Func(depPkg + ".FormatSwitch")
	var liveAsserts []string
	var liveCalls []string
	var sawBigConstZero bool
	for bi := range sw.NumBlocks() {
		b := sw.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpTypeAssert:
				liveAsserts = append(liveAsserts, goir.CanonicalTypeKey(optPkg.Type(v.AuxType())))
			case goir.OpCall:
				liveCalls = append(liveCalls, v.SymName())
			case goir.OpConstZero:
				if v.Type().Kind() == goir.TypeArray && v.Type().Size() > 64 {
					sawBigConstZero = true
				}
			}
		}
	}
	if len(liveAsserts) != 1 || liveAsserts[0] != "int" {
		t.Fatalf("FormatSwitch surviving OpTypeAssert = %v, want [int]", liveAsserts)
	}
	if len(liveCalls) != 1 || liveCalls[0] != depPkg+".fmtInt" {
		t.Fatalf("FormatSwitch surviving OpCall = %v, want [%s.fmtInt]", liveCalls, depPkg)
	}
	if sawBigConstZero {
		t.Fatal("FormatSwitch must NOT emit dead large-aggregate OpConstZero when dead branch is pruned")
	}

	// 2. CommaOKReturn: OpTypeAssert<float64> folded to (OpConstZero<float64>, OpConstInt<bool>(0)).
	okFn := optPkg.Func(depPkg + ".CommaOKReturn")
	var okAsserts, okZeros, okFalse int
	for bi := range okFn.NumBlocks() {
		b := okFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpTypeAssert:
				okAsserts++
			case goir.OpConstZero:
				if v.Type().Kind() == goir.TypeFloat64 {
					okZeros++
				}
			case goir.OpConstInt:
				if v.Type().Kind() == goir.TypeBool && v.AuxInt() == 0 {
					okFalse++
				}
			}
		}
	}
	if okAsserts != 0 || okZeros == 0 || okFalse == 0 {
		t.Fatalf("CommaOKReturn expected folded (0.0, false): asserts=%d zeros=%d false=%d", okAsserts, okZeros, okFalse)
	}

	// 3. DirectPanicAssert (non-comma-ok): MUST retain OpTypeAssert<float64>.
	panFn := optPkg.Func(depPkg + ".DirectPanicAssert")
	panAsserts := 0
	for bi := range panFn.NumBlocks() {
		b := panFn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpTypeAssert {
				panAsserts++
			}
		}
	}
	if panAsserts != 1 {
		t.Fatalf("DirectPanicAssert OpTypeAssert count = %d, want 1 (must preserve panic)", panAsserts)
	}

	// 4. IfaceTargetAssert (interface target): MUST retain OpTypeAssert<Writer>.
	ifFn := optPkg.Func(depPkg + ".IfaceTargetAssert")
	ifAsserts := 0
	for bi := range ifFn.NumBlocks() {
		b := ifFn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpTypeAssert {
				ifAsserts++
			}
		}
	}
	if ifAsserts != 1 {
		t.Fatalf("IfaceTargetAssert OpTypeAssert count = %d, want 1", ifAsserts)
	}

	// 5. KeepAllSafeStd shared stdlib package MUST NOT fold OpTypeAssert.
	sharedFacts := ipa.Analyze([]*goir.RawSummary{mainSum, depSum}, ipa.PlanOptions{
		EntryID:         "main",
		KeepAllSafeStd:  []string{depPkg},
		BuildConfigSalt: salt,
	})
	workShared := dep.Derive()
	if err := devirtualize.Run(workShared, sharedFacts, devirtualize.Options{IfaceOnly: true}); err != nil {
		t.Fatalf("devirtualize.Run(shared): %v", err)
	}
	workShared.Freeze()
	sharedSw := workShared.Func(depPkg + ".FormatSwitch")
	sharedAsserts := 0
	for bi := range sharedSw.NumBlocks() {
		b := sharedSw.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpTypeAssert {
				sharedAsserts++
			}
		}
	}
	if sharedAsserts != 4 {
		t.Fatalf("KeepAllSafeStd FormatSwitch OpTypeAssert count = %d, want 4", sharedAsserts)
	}

	// 6. Partial facts (NewFactsFromSummaries, !ClosedTypeDomain) and direct typelinks
	//    skip FeatHasTypeAssert and leave FormatSwitch completely untouched.
	partialFacts := ipa.NewFactsFromSummaries([]*goir.RawSummary{mainSum, depSum}, salt)
	workPartial := dep.Derive()
	if err := devirtualize.Run(workPartial, partialFacts, devirtualize.Options{IfaceOnly: true}); err != nil {
		t.Fatalf("devirtualize.Run(partial): %v", err)
	}
	workPartial.Freeze()
	partialAsserts := 0
	partialSw := workPartial.Func(depPkg + ".FormatSwitch")
	for bi := range partialSw.NumBlocks() {
		b := partialSw.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpTypeAssert {
				partialAsserts++
			}
		}
	}
	if partialAsserts != 4 {
		t.Fatalf("partial-facts FormatSwitch OpTypeAssert count = %d, want 4", partialAsserts)
	}
}
