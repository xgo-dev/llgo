package ipa_test

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type boxFixtureCfg struct {
	boxFloatDirect  bool
	boxFloatPanic   bool
	boxFloatGlobal  bool
	boxFloatReflect bool
	boxFloatHolder  bool
	boxHiddenDirect bool
	boxOuterEmbed   bool
	boxSliceOfInner bool
	boxIfaceParam   bool
	boxMethodOwner  bool
	observeMethod   bool
	callStructOf    bool
	callPointerTo   bool
	callDirectTL    bool
	callSliceOf     bool
}

func buildBoxAndAssertFixture(t *testing.T, opts boxFixtureCfg) (*goir.RawSummary, *goir.RawSummary, string, string, string) {
	t.Helper()

	dep := goir.NewPackage("example.com/dep", 8, 8)
	intT := dep.AddBasicType(goir.TypeInt)
	f64T := dep.AddBasicType(goir.TypeFloat64)
	c128T := dep.AddBasicType(goir.TypeComplex128)
	strT := dep.AddBasicType(goir.TypeString)
	boolT := dep.AddBasicType(goir.TypeBool)
	u8T := dep.AddBasicType(goir.TypeUint8)
	byteSliceT := dep.AddSliceType(u8T)
	anyT := dep.AddInterfaceType("", nil)

	hiddenT := dep.DeclareNamedType("example.com/dep.Hidden")
	dep.CompleteStructType(hiddenT, []goir.FieldDesc{
		{Name: "Secret", TypeID: intT, Offset: 0},
	})
	innerT := dep.DeclareNamedType("example.com/dep.Inner")
	dep.CompleteStructType(innerT, []goir.FieldDesc{
		{Name: "Code", TypeID: intT, Offset: 0},
	})
	outerT := dep.DeclareNamedType("example.com/dep.Outer")
	dep.CompleteStructType(outerT, []goir.FieldDesc{
		{Name: "Inner", TypeID: innerT, Offset: 0, Embedded: true},
		{Name: "Name", TypeID: strT, Offset: 8},
	})
	holderT := dep.DeclareNamedType("example.com/dep.FloatHolder")
	dep.CompleteStructType(holderT, []goir.FieldDesc{
		{Name: "Val", TypeID: f64T, Offset: 0},
	})
	anonStructT := dep.AddStructType("", []goir.FieldDesc{
		{Name: "A", TypeID: intT, Offset: 0},
	})
	ownerT := dep.DeclareNamedType("example.com/dep.MethodOwner")
	dep.CompleteStructType(ownerT, []goir.FieldDesc{
		{Name: "N", TypeID: intT, Offset: 0},
	})

	// Method (MethodOwner).Make() Inner
	makeSig := dep.AddFuncType([]goir.TypeID{ownerT}, []goir.TypeID{innerT}, directive.CallConvGo, false)
	mfb := dep.NewFuncBuilder("(example.com/dep.MethodOwner).Make", makeSig)
	mb0 := mfb.NewBlock()
	mz := mb0.AddOp(goir.OpConstZero, innerT, ssa.NoValue, 0, 0, 0)
	mb0.Set(goir.Ret(mz.ID()))
	dep.AddFunc(mfb)

	// Interface with method taking Inner: type Consumer interface { Do(Inner) }
	doSig := dep.AddFuncType([]goir.TypeID{innerT}, nil, directive.CallConvGo, false)
	consumerIfaceT := dep.DeclareNamedType("example.com/dep.Consumer")
	dep.CompleteInterfaceType(consumerIfaceT, []goir.MethodDesc{
		{Name: "Do", SigID: doSig},
	})

	// dep.Check(x any) (bool): performs comma-ok OpTypeAssert for float64, complex128, []byte, int, string.
	checkSig := dep.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	cfb := dep.NewFuncBuilder("example.com/dep.Check", checkSig)
	cb0 := cfb.NewBlock()
	mem := cfb.InitMem()
	p0 := cfb.Param(0)
	_, m1 := cb0.AddMemOp(goir.OpTypeAssert, mem, 0, 0, f64T, []goir.TypeID{f64T, boolT}, p0)
	_, m2 := cb0.AddMemOp(goir.OpTypeAssert, m1.ID(), 0, 0, c128T, []goir.TypeID{c128T, boolT}, p0)
	_, m3 := cb0.AddMemOp(goir.OpTypeAssert, m2.ID(), 0, 0, byteSliceT, []goir.TypeID{byteSliceT, boolT}, p0)
	_, m4 := cb0.AddMemOp(goir.OpTypeAssert, m3.ID(), 0, 0, intT, []goir.TypeID{intT, boolT}, p0)
	res5, _ := cb0.AddMemOp(goir.OpTypeAssert, m4.ID(), 0, 0, strT, []goir.TypeID{strT, boolT}, p0)
	cb0.Set(goir.Ret(res5[1].ID()))
	dep.AddFunc(cfb)

	dep.Freeze()
	depSum := goir.ComputeSummary(dep)
	hiddenKey := goir.CanonicalTypeKey(dep.Type(hiddenT))
	innerKey := goir.CanonicalTypeKey(dep.Type(innerT))
	anonKey := goir.CanonicalTypeKey(dep.Type(anonStructT))

	// Entry package main.
	app := goir.NewPackage("main", 8, 8)
	aInt := app.AddBasicType(goir.TypeInt)
	aF64 := app.AddBasicType(goir.TypeFloat64)
	aStr := app.AddBasicType(goir.TypeString)
	aBool := app.AddBasicType(goir.TypeBool)
	aAny := app.AddInterfaceType("", nil)

	aHidden := app.DeclareNamedType("example.com/dep.Hidden")
	app.CompleteStructType(aHidden, []goir.FieldDesc{{Name: "Secret", TypeID: aInt, Offset: 0}})
	aInner := app.DeclareNamedType("example.com/dep.Inner")
	app.CompleteStructType(aInner, []goir.FieldDesc{{Name: "Code", TypeID: aInt, Offset: 0}})
	aOuter := app.DeclareNamedType("example.com/dep.Outer")
	app.CompleteStructType(aOuter, []goir.FieldDesc{
		{Name: "Inner", TypeID: aInner, Offset: 0, Embedded: true},
		{Name: "Name", TypeID: aStr, Offset: 8},
	})
	aHolder := app.DeclareNamedType("example.com/dep.FloatHolder")
	app.CompleteStructType(aHolder, []goir.FieldDesc{{Name: "Val", TypeID: aF64, Offset: 0}})
	aOwner := app.DeclareNamedType("example.com/dep.MethodOwner")
	app.CompleteStructType(aOwner, []goir.FieldDesc{{Name: "N", TypeID: aInt, Offset: 0}})
	aSliceInner := app.AddSliceType(aInner)
	aDoSig := app.AddFuncType([]goir.TypeID{aInner}, nil, directive.CallConvGo, false)
	aConsumer := app.DeclareNamedType("example.com/dep.Consumer")
	app.CompleteInterfaceType(aConsumer, []goir.MethodDesc{{Name: "Do", SigID: aDoSig}})
	aPtrConsumer := app.AddPointerType(aConsumer)

	voidSig := app.AddFuncType(nil, nil, directive.CallConvGo, false)
	if opts.boxFloatGlobal {
		initFB := app.NewFuncBuilder("main.init", voidSig)
		ib0 := initFB.NewBlock()
		zf := ib0.AddOp(goir.OpConstZero, aF64, ssa.NoValue, 0, 0, 0)
		_, _ = ib0.AddMemOp(goir.OpMakeIface, initFB.InitMem(), 0, 0, aF64, []goir.TypeID{aAny}, zf.ID())
		ib0.Set(goir.Ret())
		app.AddFunc(initFB)
	}

	mainFB := app.NewFuncBuilder("main.main", voidSig)
	b0 := mainFB.NewBlock()
	curMem := mainFB.InitMem()

	boxVal := func(tid goir.TypeID) ssa.ValueID {
		z := b0.AddOp(goir.OpConstZero, tid, ssa.NoValue, 0, 0, 0)
		mk, next := b0.AddMemOp(goir.OpMakeIface, curMem, 0, 0, tid, []goir.TypeID{aAny}, z.ID())
		curMem = next.ID()
		return mk[0].ID()
	}

	iBox := boxVal(aInt)
	sBox := boxVal(aStr)
	checkSym := app.InternSymbol("example.com/dep.Check")
	_, curMemV := b0.AddCall(curMem, checkSym, []goir.TypeID{aBool}, iBox)
	curMem = curMemV.ID()
	_, curMemV = b0.AddCall(curMem, checkSym, []goir.TypeID{aBool}, sBox)
	curMem = curMemV.ID()

	if opts.boxFloatDirect {
		_ = boxVal(aF64)
	}
	if opts.boxFloatReflect {
		fBox := boxVal(aF64)
		_, next := b0.AddCall(curMem, app.InternSymbol("reflect.ValueOf"), nil, fBox)
		curMem = next.ID()
	}
	if opts.boxFloatHolder {
		_ = boxVal(aHolder)
	}
	if opts.boxHiddenDirect {
		_ = boxVal(aHidden)
	}
	if opts.boxOuterEmbed {
		_ = boxVal(aOuter)
	}
	if opts.boxSliceOfInner {
		_ = boxVal(aSliceInner)
	}
	if opts.boxIfaceParam {
		_ = boxVal(aPtrConsumer)
	}
	if opts.boxMethodOwner {
		_ = boxVal(aOwner)
	}
	if opts.observeMethod {
		_, next := b0.AddCall(curMem, app.InternSymbol("(*reflect.rtype).NumMethod"), nil)
		curMem = next.ID()
	}
	if opts.callStructOf {
		_, next := b0.AddCall(curMem, app.InternSymbol("reflect.StructOf"), nil)
		curMem = next.ID()
	}
	if opts.callPointerTo {
		_, next := b0.AddCall(curMem, app.InternSymbol("reflect.PointerTo"), nil)
		curMem = next.ID()
	}
	if opts.callSliceOf {
		_, next := b0.AddCall(curMem, app.InternSymbol("reflect.SliceOf"), nil)
		curMem = next.ID()
	}
	if opts.callDirectTL {
		_, next := b0.AddCall(curMem, app.InternSymbol("reflect.typelinks"), nil)
		curMem = next.ID()
	}
	if opts.boxFloatPanic {
		pBox := boxVal(aF64)
		_, next := b0.AddMemOp(goir.OpPanic, curMem, 0, 0, 0, nil, pBox)
		curMem = next.ID()
		b0.Set(goir.Exit(pBox))
	} else {
		b0.Set(goir.Ret())
	}
	app.AddFunc(mainFB)

	reach := &goir.ReachSummary{
		Imports:  []string{"example.com/dep"},
		InitPure: !opts.boxFloatGlobal,
	}
	if opts.boxFloatGlobal {
		reach.InitStmts = []goir.InitStmtSummary{{Pure: false, Defines: []string{"main.g"}}}
	}
	app.SetSummary(&goir.RawSummary{PkgPath: "main", Reach: reach})
	app.Freeze()
	appSum := goir.ComputeSummary(app)

	return appSum, depSum, hiddenKey, innerKey, anonKey
}

func TestClosedWorldIfaceDomainAndStructFieldsSoundness(t *testing.T) {
	salt := sha256.Sum256([]byte("abi-rtti-dce-test"))

	// 1. Clean closed world: only int & string boxed, no reflect constructors.
	appSum, depSum, hiddenKey, innerKey, anonKey := buildBoxAndAssertFixture(t, boxFixtureCfg{})
	pf := ipa.Analyze([]*goir.RawSummary{appSum, depSum}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})

	if !pf.CanRejectInterfaceType("float64") || !pf.CanRejectInterfaceType("complex128") || !pf.CanRejectInterfaceType("[]uint8") {
		t.Fatalf("expected unboxed float64/complex128/[]uint8 to be rejectable")
	}
	if pf.CanRejectInterfaceType("int") || pf.CanRejectInterfaceType("string") {
		t.Fatalf("boxed int/string must NOT be rejectable")
	}
	if !pf.CanDropStructFields(hiddenKey) || !pf.CanDropStructFields(innerKey) || !pf.CanDropStructFields(anonKey) {
		t.Fatalf("expected unobserved structs to allow dropping fields")
	}
	if pf.ProgramCaps().NeedsTypeLinks {
		t.Fatalf("expected NeedsTypeLinks=false when no reflect typelink lookup is reachable")
	}

	// 2. Negative soundness tests: boxing float64 by ANY mechanism MUST make CanRejectInterfaceType("float64") == false.
	floatCases := []struct {
		name string
		cfg  boxFixtureCfg
	}{
		{"direct_any", boxFixtureCfg{boxFloatDirect: true}},
		{"panic_float64", boxFixtureCfg{boxFloatPanic: true}},
		{"global_var_init", boxFixtureCfg{boxFloatGlobal: true}},
		{"reflect_ValueOf", boxFixtureCfg{boxFloatReflect: true}},
		{"struct_field_transitive", boxFixtureCfg{boxFloatHolder: true}},
	}
	for _, tc := range floatCases {
		t.Run("float64_"+tc.name, func(t *testing.T) {
			a, d, _, _, _ := buildBoxAndAssertFixture(t, tc.cfg)
			facts := ipa.Analyze([]*goir.RawSummary{a, d}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
			if facts.CanRejectInterfaceType("float64") {
				t.Fatalf("%s: CanRejectInterfaceType(float64) = true, want false", tc.name)
			}
			if !facts.CanRejectInterfaceType("complex128") {
				t.Fatalf("%s: unboxed complex128 should remain rejectable", tc.name)
			}
			if facts.SliceHash("example.com/dep") == pf.SliceHash("example.com/dep") {
				t.Fatalf("%s: dep SliceHash MUST change when float64 becomes boxed", tc.name)
			}
		})
	}

	// 3. Negative soundness tests for CanDropStructFields.
	t.Run("struct_direct_box", func(t *testing.T) {
		a, d, hk, ik, _ := buildBoxAndAssertFixture(t, boxFixtureCfg{boxHiddenDirect: true})
		facts := ipa.Analyze([]*goir.RawSummary{a, d}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		if facts.CanDropStructFields(hk) {
			t.Fatal("directly boxed Hidden must NOT drop fields")
		}
		if !facts.CanDropStructFields(ik) {
			t.Fatal("unrelated Inner should still allow dropping fields")
		}
		if facts.SliceHash("example.com/dep") == pf.SliceHash("example.com/dep") {
			t.Fatal("dep SliceHash MUST change when Hidden becomes reflect-visible")
		}
	})

	t.Run("struct_embedded_transitive", func(t *testing.T) {
		a, d, _, ik, _ := buildBoxAndAssertFixture(t, boxFixtureCfg{boxOuterEmbed: true})
		facts := ipa.Analyze([]*goir.RawSummary{a, d}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		if facts.CanDropStructFields(ik) {
			t.Fatal("Inner embedded inside boxed Outer must NOT drop fields")
		}
	})

	t.Run("struct_slice_elem_transitive", func(t *testing.T) {
		a, d, _, ik, _ := buildBoxAndAssertFixture(t, boxFixtureCfg{boxSliceOfInner: true})
		facts := ipa.Analyze([]*goir.RawSummary{a, d}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		if facts.CanDropStructFields(ik) {
			t.Fatal("Inner element of boxed []Inner must NOT drop fields")
		}
	})

	t.Run("struct_iface_method_param_transitive", func(t *testing.T) {
		a, d, _, ik, _ := buildBoxAndAssertFixture(t, boxFixtureCfg{boxIfaceParam: true})
		facts := ipa.Analyze([]*goir.RawSummary{a, d}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		if facts.CanDropStructFields(ik) {
			t.Fatal("Inner in method sig of boxed *Consumer interface must NOT drop fields")
		}
	})

	t.Run("struct_concrete_method_result_when_observable", func(t *testing.T) {
		a, d, _, ik, _ := buildBoxAndAssertFixture(t, boxFixtureCfg{boxMethodOwner: true, observeMethod: true})
		facts := ipa.Analyze([]*goir.RawSummary{a, d}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		if facts.CanDropStructFields(ik) {
			t.Fatal("Inner returned by observable method of boxed MethodOwner must NOT drop fields")
		}
	})

	t.Run("struct_of_keeps_unnamed_drops_unseen_named_and_enables_typelinks", func(t *testing.T) {
		a, d, hk, _, ak := buildBoxAndAssertFixture(t, boxFixtureCfg{callStructOf: true})
		facts := ipa.Analyze([]*goir.RawSummary{a, d}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		if !facts.ProgramCaps().NeedsTypeLinks || !facts.ProgramCaps().UsesStructOf {
			t.Fatalf("expected NeedsTypeLinks=true and UsesStructOf=true, got %+v", facts.ProgramCaps())
		}
		if facts.CanDropStructFields(ak) {
			t.Fatal("unnamed struct must NOT drop fields when reflect.StructOf is reachable")
		}
		if !facts.CanDropStructFields(hk) {
			t.Fatal("unobserved named struct Hidden can still drop fields under reflect.StructOf")
		}
		if !facts.CanRejectInterfaceType("float64") {
			t.Fatal("unboxed basic float64 should remain rejectable under StructOf")
		}
		if facts.CanRejectInterfaceType("[]uint8") {
			t.Fatal("unnamed composite []uint8 must NOT be rejected when reflect type synth is reachable")
		}
		if facts.SliceHash("example.com/dep") == pf.SliceHash("example.com/dep") {
			t.Fatal("dep SliceHash MUST change when reflect.StructOf becomes reachable")
		}
	})

	t.Run("direct_external_typelinks_disables_all_pruning", func(t *testing.T) {
		a, d, hk, _, ak := buildBoxAndAssertFixture(t, boxFixtureCfg{callDirectTL: true})
		facts := ipa.Analyze([]*goir.RawSummary{a, d}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		if !facts.ProgramCaps().NeedsTypeLinks || !facts.ProgramCaps().UsesDirectTypeLinks {
			t.Fatalf("expected direct typelinks caps, got %+v", facts.ProgramCaps())
		}
		if facts.CanDropStructFields(hk) || facts.CanDropStructFields(ak) {
			t.Fatal("direct external reflect.typelinks must disable all struct field pruning")
		}
		if facts.CanRejectInterfaceType("float64") {
			t.Fatal("direct external reflect.typelinks must disable interface type rejection")
		}
	})

	t.Run("open_world_and_shared_std_conservative_and_reusable", func(t *testing.T) {
		pfOpen := ipa.Analyze([]*goir.RawSummary{appSum, depSum}, ipa.PlanOptions{
			EntryID:             "main",
			PluginHostOpenWorld: true,
			BuildConfigSalt:     salt,
		})
		if pfOpen.CanRejectInterfaceType("float64") || pfOpen.CanDropStructFields(hiddenKey) || !pfOpen.ProgramCaps().NeedsTypeLinks {
			t.Fatal("PluginHostOpenWorld must disable interface rejection, struct field pruning, and typelink pruning")
		}

		pfSharedA := ipa.Analyze([]*goir.RawSummary{appSum, depSum}, ipa.PlanOptions{
			EntryID:         "main",
			KeepAllSafeStd:  []string{"example.com/dep"},
			BuildConfigSalt: salt,
		})
		if pfSharedA.CanRejectInterfaceTypeForPkg("example.com/dep", "float64") {
			t.Fatal("KeepAllSafeStd package must NOT reject interface types")
		}
		if pfSharedA.CanDropStructFieldsForPkg("example.com/dep", hiddenKey) {
			t.Fatal("KeepAllSafeStd package must NOT drop struct fields")
		}
		if !pfSharedA.NeedsTypeLinksForPkg("example.com/dep") {
			t.Fatal("KeepAllSafeStd package must conservatively emit typelinks")
		}

		// Entry B boxes float64 AND calls reflect.StructOf: shared stdlib dep SliceHash must stay reusable.
		appB, depB, _, _, _ := buildBoxAndAssertFixture(t, boxFixtureCfg{boxFloatDirect: true, callStructOf: true})
		pfSharedB := ipa.Analyze([]*goir.RawSummary{appB, depB}, ipa.PlanOptions{
			EntryID:         "main",
			KeepAllSafeStd:  []string{"example.com/dep"},
			BuildConfigSalt: salt,
		})
		if pfSharedA.SliceHash("example.com/dep") != pfSharedB.SliceHash("example.com/dep") {
			t.Fatal("KeepAllSafeStd package SliceHash must stay reusable across entry boxing/StructOf differences")
		}
	})

	// 4. Plan codec round-trip must preserve all new closed-world facts.
	t.Run("plan_codec_roundtrip", func(t *testing.T) {
		raw, err := pf.MarshalBinary()
		if err != nil {
			t.Fatalf("MarshalBinary: %v", err)
		}
		dec, err := ipa.UnmarshalProgramFacts(raw)
		if err != nil {
			t.Fatalf("UnmarshalProgramFacts: %v", err)
		}
		if dec.CanRejectInterfaceType("float64") != pf.CanRejectInterfaceType("float64") ||
			dec.CanRejectInterfaceType("int") != pf.CanRejectInterfaceType("int") ||
			dec.CanDropStructFields(hiddenKey) != pf.CanDropStructFields(hiddenKey) ||
			dec.IsReflectVisibleType("int") != pf.IsReflectVisibleType("int") ||
			dec.IsReflectVisibleType(hiddenKey) != pf.IsReflectVisibleType(hiddenKey) ||
			dec.ProgramCaps() != pf.ProgramCaps() {
			t.Fatalf("codec round-trip mismatch: got caps=%+v want caps=%+v", dec.ProgramCaps(), pf.ProgramCaps())
		}
	})

	// 5. Runtime SeedAllFuncsInReach linkname defs for reflect.compiledTypelinks /
	//    reflect.typelinks must NOT falsely enable NeedsTypeLinks when uncalled.
	t.Run("runtime_seeded_typelinks_defs_do_not_enable_typelinks", func(t *testing.T) {
		rt := goir.NewPackage("runtime", 8, 8)
		voidSig := rt.AddFuncType(nil, nil, directive.CallConvGo, false)
		for _, sym := range []string{"reflect.compiledTypelinks", "reflect.typelinks"} {
			fb := rt.NewFuncBuilder(sym, voidSig)
			b0 := fb.NewBlock()
			b0.Set(goir.Ret())
			rt.AddFunc(fb)
		}
		rt.Freeze()
		rtSum := goir.ComputeSummary(rt)

		factsNoCall := ipa.Analyze([]*goir.RawSummary{appSum, depSum, rtSum}, ipa.PlanOptions{
			EntryID:         "main",
			BuildConfigSalt: salt,
		})
		if factsNoCall.ProgramCaps().NeedsTypeLinks {
			t.Fatalf("uncalled runtime-seeded reflect.compiledTypelinks/typelinks falsely set NeedsTypeLinks=true")
		}
		if !factsNoCall.CanRejectInterfaceType("float64") || !factsNoCall.CanDropStructFields(hiddenKey) {
			t.Fatalf("runtime-seeded typelinks defs must not disable closed-world pruning")
		}

		appPtrTo, depPtrTo, _, _, _ := buildBoxAndAssertFixture(t, boxFixtureCfg{callPointerTo: true})
		factsWithCall := ipa.Analyze([]*goir.RawSummary{appPtrTo, depPtrTo, rtSum}, ipa.PlanOptions{
			EntryID:         "main",
			BuildConfigSalt: salt,
		})
		if !factsWithCall.ProgramCaps().NeedsTypeLinks {
			t.Fatalf("expected NeedsTypeLinks=true when reflect.PointerTo is called")
		}
		// Pointer synthesis must NOT spuriously mark *int as visible when *int
		// has zero pointer-receiver methods and was never boxed.
		if factsWithCall.IsReflectVisibleType("*int") {
			t.Fatalf("unexpectedly marked unboxed methodless *int as reflect-visible")
		}
	})

	// 6. Pointer synthesis on a visible value type WITH a pointer-receiver method
	//    must still propagate that pointer-receiver method's signature types.
	t.Run("ptr_synth_propagates_ptr_receiver_method_types_only", func(t *testing.T) {
		lib := goir.NewPackage("example.com/ptrmeth", 8, 8)
		intT := lib.AddBasicType(goir.TypeInt)
		resT := lib.DeclareNamedType("example.com/ptrmeth.MethodResult")
		lib.CompleteStructType(resT, []goir.FieldDesc{{Name: "V", TypeID: intT, Offset: 0}})
		valT := lib.DeclareNamedType("example.com/ptrmeth.BoxedVal")
		lib.CompleteStructType(valT, []goir.FieldDesc{{Name: "X", TypeID: intT, Offset: 0}})
		ptrValT := lib.AddPointerType(valT)
		plainT := lib.DeclareNamedType("example.com/ptrmeth.PlainVal")
		lib.CompleteStructType(plainT, []goir.FieldDesc{{Name: "Y", TypeID: intT, Offset: 0}})
		ptrPlainT := lib.AddPointerType(plainT)
		_ = ptrPlainT

		mSig := lib.AddFuncType([]goir.TypeID{ptrValT}, []goir.TypeID{resT}, directive.CallConvGo, false)
		mfb := lib.NewFuncBuilder("(*example.com/ptrmeth.BoxedVal).Build", mSig)
		mb0 := mfb.NewBlock()
		mz := mb0.AddOp(goir.OpConstZero, resT, ssa.NoValue, 0, 0, 0)
		mb0.Set(goir.Ret(mz.ID()))
		lib.AddFunc(mfb)
		lib.Freeze()
		libSum := goir.ComputeSummary(lib)

		entry := goir.NewPackage("main", 8, 8)
		eInt := entry.AddBasicType(goir.TypeInt)
		eAny := entry.AddInterfaceType("", nil)
		eVal := entry.DeclareNamedType("example.com/ptrmeth.BoxedVal")
		entry.CompleteStructType(eVal, []goir.FieldDesc{{Name: "X", TypeID: eInt, Offset: 0}})
		ePlain := entry.DeclareNamedType("example.com/ptrmeth.PlainVal")
		entry.CompleteStructType(ePlain, []goir.FieldDesc{{Name: "Y", TypeID: eInt, Offset: 0}})
		voidSig := entry.AddFuncType(nil, nil, directive.CallConvGo, false)
		fb := entry.NewFuncBuilder("main.main", voidSig)
		b0 := fb.NewBlock()
		mem := fb.InitMem()
		z1 := b0.AddOp(goir.OpConstZero, eVal, ssa.NoValue, 0, 0, 0)
		_, m1 := b0.AddMemOp(goir.OpMakeIface, mem, 0, 0, eVal, []goir.TypeID{eAny}, z1.ID())
		z2 := b0.AddOp(goir.OpConstZero, ePlain, ssa.NoValue, 0, 0, 0)
		_, m2 := b0.AddMemOp(goir.OpMakeIface, m1.ID(), 0, 0, ePlain, []goir.TypeID{eAny}, z2.ID())
		_, m3 := b0.AddCall(m2.ID(), entry.InternSymbol("reflect.PointerTo"), nil)
		_, _ = b0.AddCall(m3.ID(), entry.InternSymbol("(*reflect.rtype).NumMethod"), nil)
		b0.Set(goir.Ret())
		entry.AddFunc(fb)
		entry.SetSummary(&goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{Imports: []string{"example.com/ptrmeth"}, InitPure: true}})
		entry.Freeze()

		facts := ipa.Analyze([]*goir.RawSummary{goir.ComputeSummary(entry), libSum}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
		resKey := goir.CanonicalTypeKey(lib.Type(resT))
		ptrValKey := goir.CanonicalTypeKey(lib.Type(ptrValT))
		ptrPlainKey := goir.CanonicalTypeKey(lib.Type(ptrPlainT))
		if !facts.IsReflectVisibleType(ptrValKey) || !facts.IsReflectVisibleType(resKey) {
			t.Fatalf("expected *BoxedVal and MethodResult to be reflect-visible (ptrVal=%v res=%v)",
				facts.IsReflectVisibleType(ptrValKey), facts.IsReflectVisibleType(resKey))
		}
		if facts.IsReflectVisibleType(ptrPlainKey) {
			t.Fatalf("methodless *PlainVal must NOT be spuriously marked reflect-visible")
		}
	})
}

func TestComputeSliceHashSectionBoundaryAndReflectSynthStability(t *testing.T) {
	salt := sha256.Sum256([]byte("slice-hash-boundary"))
	const keyA = `N("example.com/p.A")`
	const keyB = `N("example.com/p.B")`

	// 1. Section-boundary self-delimiting test:
	//    typeAssert={A:true, B:true}, structTypes={} MUST NOT collide with
	//    typeAssert={A:true}, structTypes={B:true}.
	mainSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{Imports: []string{"example.com/p"}, InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true, DirectCalls: []string{"example.com/p.F"}}},
	}
	pBothAsserts := &goir.RawSummary{
		PkgPath: "example.com/p",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "example.com/p.F", TypeAssertTypes: []string{keyA, keyB}}},
	}
	pSplit := &goir.RawSummary{
		PkgPath:     "example.com/p",
		Reach:       &goir.ReachSummary{InitPure: true},
		Funcs:       []goir.FuncSummary{{Sym: "example.com/p.F", TypeAssertTypes: []string{keyA}}},
		StructTypes: []string{keyB},
	}
	pf := ipa.Analyze([]*goir.RawSummary{mainSum, pBothAsserts}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if !pf.CanRejectInterfaceType(keyA) || !pf.CanRejectInterfaceType(keyB) || !pf.CanDropStructFields(keyB) {
		t.Fatal("expected A and B to be rejectable/droppable in closed world")
	}
	hBoth := pf.ComputeSliceHash(pBothAsserts, salt)
	hSplit := pf.ComputeSliceHash(pSplit, salt)
	if hBoth == hSplit {
		t.Fatal("SliceHash boundary collision between typeAssertSet and StructTypes")
	}

	// Also verify indirectSigSet vs typeAssertSet boundary cannot collide.
	pIndirect := &goir.RawSummary{
		PkgPath: "example.com/p",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "example.com/p.F", IndirectCallSigs: []string{"func()->()"}}},
	}
	pAssertOnly := &goir.RawSummary{
		PkgPath: "example.com/p",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "example.com/p.F", TypeAssertTypes: []string{"func()->()"}}},
	}
	if pf.ComputeSliceHash(pIndirect, salt) == pf.ComputeSliceHash(pAssertOnly, salt) {
		t.Fatal("SliceHash boundary collision between indirectSigSet and typeAssertSet")
	}

	// 2. Unrelated package SliceHash stability when another package adds reflect.New / Zero / StructOf.
	//    (a) Unrelated package with no type asserts, structs, or typelinks stays stable even when main adds reflect.New.
	makeApp := func(extraCalls ...string) *goir.RawSummary {
		calls := append([]string{"example.com/util.Do"}, extraCalls...)
		return &goir.RawSummary{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{Imports: []string{"example.com/util"}, InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "main.main", IsRoot: true, DirectCalls: calls}},
		}
	}
	utilEmpty := &goir.RawSummary{
		PkgPath: "example.com/util",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "example.com/util.Do"}},
	}
	pfBase := ipa.Analyze([]*goir.RawSummary{makeApp(), utilEmpty}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	pfReflectNew := ipa.Analyze([]*goir.RawSummary{makeApp("reflect.New"), utilEmpty}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	pfReflectZero := ipa.Analyze([]*goir.RawSummary{makeApp("reflect.Zero"), utilEmpty}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	pfStructOf := ipa.Analyze([]*goir.RawSummary{makeApp("reflect.StructOf"), utilEmpty}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})

	hUtilBase := pfBase.SliceHash("example.com/util")
	if pfReflectNew.SliceHash("example.com/util") != hUtilBase {
		t.Fatal("unrelated package without typelinks/structs/asserts must keep SliceHash stable when another package adds reflect.New")
	}
	if pfReflectZero.SliceHash("example.com/util") != hUtilBase {
		t.Fatal("unrelated package must keep SliceHash stable when another package adds reflect.Zero")
	}
	if pfStructOf.SliceHash("example.com/util") != hUtilBase {
		t.Fatal("unrelated package must keep SliceHash stable when another package adds reflect.StructOf")
	}

	//    (b) Unrelated package WITH HasTypelinks=true (e.g. func Add(int,int) int) stays stable
	//        across reflect.Zero (no typelinks change) and across reflect.New / reflect.StructOf
	//        when NeedsTypeLinks is already enabled.
	utilWithTL := &goir.RawSummary{
		PkgPath:      "example.com/util",
		Reach:        &goir.ReachSummary{InitPure: true},
		HasTypelinks: true,
		Funcs:        []goir.FuncSummary{{Sym: "example.com/util.Do"}},
	}
	pfTLBase := ipa.Analyze([]*goir.RawSummary{makeApp(), utilWithTL}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	pfTLZero := ipa.Analyze([]*goir.RawSummary{makeApp("reflect.Zero"), utilWithTL}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pfTLBase.SliceHash("example.com/util") != pfTLZero.SliceHash("example.com/util") {
		t.Fatal("unrelated package with HasTypelinks must stay stable when another package adds reflect.Zero")
	}
	pfTLPtr := ipa.Analyze([]*goir.RawSummary{makeApp("reflect.PointerTo"), utilWithTL}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	pfTLPtrNew := ipa.Analyze([]*goir.RawSummary{makeApp("reflect.PointerTo", "reflect.New"), utilWithTL}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	pfTLPtrStructOf := ipa.Analyze([]*goir.RawSummary{makeApp("reflect.PointerTo", "reflect.StructOf"), utilWithTL}, ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pfTLPtr.SliceHash("example.com/util") != pfTLPtrNew.SliceHash("example.com/util") ||
		pfTLPtr.SliceHash("example.com/util") != pfTLPtrStructOf.SliceHash("example.com/util") {
		t.Fatal("unrelated typelink-bearing package with no structs/asserts must stay stable across reflect.New/StructOf when NeedsTypeLinks is unchanged")
	}
}
