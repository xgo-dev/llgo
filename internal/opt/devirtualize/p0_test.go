package devirtualize_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/opt/devirtualize"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestDevirtualizeValueReceiverUnboxingAndMixedBimorphic(t *testing.T) {
	p := goir.NewPackage("example.com/valrecv", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	pairT := p.AddStructType("example.com/valrecv.Pair", []goir.FieldDesc{
		{Name: "a", TypeID: i64},
		{Name: "b", TypeID: i64},
	})
	ptrPairT := p.AddPointerType(pairT)
	monoIface := p.AddInterfaceType("example.com/valrecv.Summer", nil)
	biIface := p.AddInterfaceType("example.com/valrecv.Worker", nil)

	// Monomorphic value-receiver method: (Pair).Sum(Pair, int64) int64
	valSig := p.AddFuncType([]goir.TypeID{pairT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	vfb := p.NewFuncBuilder("(example.com/valrecv.Pair).Sum", valSig)
	vb0 := vfb.NewBlock()
	vb0.Set(goir.Ret(vfb.Param(1)))
	_ = p.AddFunc(vfb)

	// Bimorphic mixed methods: (*Pair).Work(*Pair, int64) int64 AND (Pair).Work(Pair, int64) int64
	ptrSig := p.AddFuncType([]goir.TypeID{ptrPairT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("(*example.com/valrecv.Pair).Work", ptrSig)
	p.NewFunc("(example.com/valrecv.Pair).Work", valSig)

	symSum := p.AddSymbol("Summer.Sum")
	symWork := p.AddSymbol("Worker.Work")

	// Caller 1: monomorphic value-receiver call on unguarded interface param.
	monoCallerSig := p.AddFuncType([]goir.TypeID{monoIface, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	mfb := p.NewFuncBuilder("example.com/valrecv.CallMonoVal", monoCallerSig)
	mb0 := mfb.NewBlock()
	mRes, _ := mb0.AddMemOp(goir.OpIfaceCall, mfb.InitMem(), 0, symSum, 0, []goir.TypeID{i64}, mfb.Param(0), mfb.Param(1))
	mb0.Set(goir.Ret(mRes[0].ID()))
	_ = p.AddFunc(mfb)

	// Caller 2: bimorphic mixed pointer + value receiver call.
	biCallerSig := p.AddFuncType([]goir.TypeID{biIface, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	bfb := p.NewFuncBuilder("example.com/valrecv.CallBiMixed", biCallerSig)
	bb0 := bfb.NewBlock()
	bRes, _ := bb0.AddMemOp(goir.OpIfaceCall, bfb.InitMem(), 0, symWork, 0, []goir.TypeID{i64}, bfb.Param(0), bfb.Param(1))
	bb0.Set(goir.Ret(bRes[0].ID()))
	_ = p.AddFunc(bfb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/valrecv",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/valrecv.CallMonoVal", IsRoot: true, IfaceCallSlots: []string{"Summer.Sum"}},
			{Sym: "example.com/valrecv.CallBiMixed", IsRoot: true, IfaceCallSlots: []string{"Worker.Work"}},
			{Sym: "(example.com/valrecv.Pair).Sum"},
			{Sym: "(*example.com/valrecv.Pair).Work"},
			{Sym: "(example.com/valrecv.Pair).Work"},
		},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "Summer.Sum", ConcreteMethod: "(example.com/valrecv.Pair).Sum"},
			{SlotKey: "Worker.Work", ConcreteMethod: "(*example.com/valrecv.Pair).Work"},
			{SlotKey: "Worker.Work", ConcreteMethod: "(example.com/valrecv.Pair).Work"},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/valrecv"})

	work := p.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	// Mono value receiver MUST emit: IfaceType + NilCheck + IfaceData <*Pair> + Load <(Pair,mem)> + Call [(Pair).Sum].
	monoDump := work.Func("example.com/valrecv.CallMonoVal").String()
	for _, want := range []string{
		"IfaceType <unsafe.Pointer>",
		"NilCheck <mem>",
		"IfaceData <*example.com/valrecv.Pair>",
		"Load <(example.com/valrecv.Pair,mem)>",
		"Call <(int64,mem)> [(example.com/valrecv.Pair).Sum]",
	} {
		if !strings.Contains(monoDump, want) {
			t.Fatalf("CallMonoVal missing %q:\n%s", want, monoDump)
		}
	}
	if strings.Contains(monoDump, "IfaceData <example.com/valrecv.Pair>") {
		t.Fatalf("value receiver must NOT emit direct IfaceData <Pair> without pointer+Load:\n%s", monoDump)
	}

	// Bimorphic mixed: pointer branch has no Load, value branch has IfaceData <*Pair> + Load <(Pair,mem)>.
	biDump := work.Func("example.com/valrecv.CallBiMixed").String()
	if strings.Count(biDump, "Load <(example.com/valrecv.Pair,mem)>") != 1 {
		t.Fatalf("expected exactly 1 value-receiver unboxing Load in CallBiMixed:\n%s", biDump)
	}
	if strings.Contains(biDump, "IfaceData <example.com/valrecv.Pair>") {
		t.Fatalf("CallBiMixed must not emit direct IfaceData <Pair>:\n%s", biDump)
	}
}

func TestDevirtualizeProvenNonNilMakeIfaceSkipsNilCheck(t *testing.T) {
	p := goir.NewPackage("example.com/nonnil", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	ifaceT := p.AddInterfaceType("example.com/nonnil.R", nil)

	mSig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("(*example.com/nonnil.A).Get", mSig)
	symSlot := p.AddSymbol("R.Get")

	// Proven non-nil: OpMakeIface boxing concrete *int64 -> no OpNilCheck needed!
	cSig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/nonnil.FromMakeIface", cSig)
	b0 := fb.NewBlock()
	ifc, m1 := b0.AddMemOp(goir.OpMakeIface, fb.InitMem(), 0, 0, ptrI64, []goir.TypeID{ifaceT}, fb.Param(0))
	res, _ := b0.AddMemOp(goir.OpIfaceCall, m1.ID(), 0, symSlot, 0, []goir.TypeID{i64}, ifc[0].ID())
	b0.Set(goir.Ret(res[0].ID()))
	_ = p.AddFunc(fb)

	// Interface-to-interface conversion OpMakeIface(srcIface) -> NOT proven non-nil, MUST keep OpNilCheck!
	i2iSig := p.AddFuncType([]goir.TypeID{ifaceT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/nonnil.FromI2I", i2iSig)
	b2 := fb2.NewBlock()
	ifc2, m2 := b2.AddMemOp(goir.OpMakeIface, fb2.InitMem(), 0, 0, ifaceT, []goir.TypeID{ifaceT}, fb2.Param(0))
	res2, _ := b2.AddMemOp(goir.OpIfaceCall, m2.ID(), 0, symSlot, 0, []goir.TypeID{i64}, ifc2[0].ID())
	b2.Set(goir.Ret(res2[0].ID()))
	_ = p.AddFunc(fb2)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/nonnil",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/nonnil.FromMakeIface", IsRoot: true, IfaceCallSlots: []string{"R.Get"}},
			{Sym: "example.com/nonnil.FromI2I", IsRoot: true, IfaceCallSlots: []string{"R.Get"}},
			{Sym: "(*example.com/nonnil.A).Get"},
		},
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "R.Get", ConcreteMethod: "(*example.com/nonnil.A).Get"},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/nonnil"})

	work := p.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	d1 := work.Func("example.com/nonnil.FromMakeIface").String()
	if strings.Contains(d1, "NilCheck") || strings.Contains(d1, "IfaceCall") {
		t.Fatalf("proven non-nil concrete OpMakeIface should skip NilCheck:\n%s", d1)
	}
	d2 := work.Func("example.com/nonnil.FromI2I").String()
	if !strings.Contains(d2, "NilCheck") || !strings.Contains(d2, "IfaceType") {
		t.Fatalf("interface-to-interface OpMakeIface is not proven non-nil and MUST emit NilCheck:\n%s", d2)
	}
}

func TestDevirtualizeMaySuspendWithStaticParamsNewOpsAndSharedStd(t *testing.T) {
	// Verify OpDeferRun, OpGoSpawn, OpForeignCall, OpPyCall, and shared-stdlib OpIfaceCall
	// all conservatively return true in MaySuspendWithStaticParams.
	buildOpFunc := func(pkgPath, name string, emit func(p *goir.Package, b goir.Block, m ssa.ValueID, cb, x ssa.ValueID)) (*goir.Package, goir.Func) {
		p := goir.NewPackage(pkgPath, 8, 8)
		i64 := p.AddBasicType(goir.TypeInt64)
		cbT := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		sig := p.AddFuncType([]goir.TypeID{i64, cbT}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder(pkgPath+"."+name, sig)
		b0 := fb.NewBlock()
		emit(p, b0, fb.InitMem(), fb.Param(1), fb.Param(0))
		b0.Set(goir.Ret(fb.Param(0)))
		fn := p.AddFunc(fb)
		p.Freeze()
		return p, fn
	}

	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/app",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/app.Root", IsRoot: true, DirectCalls: []string{"std/shared.WithIface", "example.com/app.Pure"}, IfaceCallSlots: []string{"I.M"}},
				{Sym: "example.com/app.Pure"},
				{Sym: "(*example.com/app.Impl).M"},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "I.M", ConcreteMethod: "(*example.com/app.Impl).M"},
			},
		},
		{
			PkgPath: "std/shared",
			Funcs:   []goir.FuncSummary{{Sym: "std/shared.WithIface", IfaceCallSlots: []string{"I.M"}}},
		},
	}, ipa.PlanOptions{EntryID: "example.com/app", KeepAllSafeStd: []string{"std/shared"}})

	static := map[int]string{1: "example.com/app.Pure"}

	for _, tc := range []struct {
		name string
		emit func(p *goir.Package, b goir.Block, m ssa.ValueID, cb, x ssa.ValueID)
	}{
		{"DeferRun", func(p *goir.Package, b goir.Block, m ssa.ValueID, _, _ ssa.ValueID) {
			_, _ = b.AddMemOp(goir.OpDeferRun, m, 0, 0, 0, nil)
		}},
		{"GoSpawn", func(p *goir.Package, b goir.Block, m ssa.ValueID, _, _ ssa.ValueID) {
			sym := p.AddSymbol("example.com/app.Pure")
			_, _ = b.AddMemOp(goir.OpGoSpawn, m, 0, sym, 0, nil)
		}},
		{"ForeignCall", func(p *goir.Package, b goir.Block, m ssa.ValueID, _, _ ssa.ValueID) {
			sym := p.AddSymbol("C.sleep")
			_, _ = b.AddMemOp(goir.OpForeignCall, m, 0, sym, 0, nil)
		}},
		{"PyCall", func(p *goir.Package, b goir.Block, m ssa.ValueID, _, _ ssa.ValueID) {
			sym := p.AddSymbol("py.eval")
			_, _ = b.AddMemOp(goir.OpPyCall, m, 0, sym, 0, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fn := buildOpFunc("example.com/app", tc.name, tc.emit)
			if !devirtualize.MaySuspendWithStaticParams(fn, static, facts) {
				t.Fatalf("MaySuspendWithStaticParams must return true for %s", tc.name)
			}
		})
	}

	// Shared stdlib package with OpIfaceCall must use IfaceSlotForPkg -> conservatively true!
	// Non-shared app package with same monomorphic non-suspending slot -> false!
	buildIfaceFn := func(pkgPath string) goir.Func {
		p := goir.NewPackage(pkgPath, 8, 8)
		ifaceT := p.AddInterfaceType(pkgPath+".I", nil)
		symSlot := p.AddSymbol("I.M")
		sig := p.AddFuncType([]goir.TypeID{ifaceT}, nil, directive.CallConvGo, false)
		fb := p.NewFuncBuilder(pkgPath+".WithIface", sig)
		b0 := fb.NewBlock()
		_, _ = b0.AddMemOp(goir.OpIfaceCall, fb.InitMem(), 0, symSlot, 0, nil, fb.Param(0))
		b0.Set(goir.Ret())
		fn := p.AddFunc(fb)
		p.Freeze()
		return fn
	}
	if !devirtualize.MaySuspendWithStaticParams(buildIfaceFn("std/shared"), nil, facts) {
		t.Fatal("shared stdlib OpIfaceCall must use IfaceSlotForPkg and conservatively return true")
	}
	if devirtualize.MaySuspendWithStaticParams(buildIfaceFn("example.com/app"), nil, facts) {
		t.Fatal("app closed-world monomorphic non-suspending OpIfaceCall should return false")
	}
}

func TestDevirtualizeVariadicSpecializationNoPanic(t *testing.T) {
	p := goir.NewPackage("example.com/varsp", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	sliceI64 := p.AddSliceType(i64)
	cbT := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Pure callback
	pfb := p.NewFuncBuilder("example.com/varsp.Pure", cbT)
	pb0 := pfb.NewBlock()
	pb0.Set(goir.Ret(pfb.Param(0)))
	_ = p.AddFunc(pfb)

	// 1. Go variadic func ApplyVar(cb func(int64) int64, xs ...int64) int64
	//    Specializing param 0 (NOT the variadic slice) must succeed without panic!
	varSig := p.AddFuncType([]goir.TypeID{cbT, sliceI64}, []goir.TypeID{i64}, directive.CallConvGo, true)
	vfb := p.NewFuncBuilder("example.com/varsp.ApplyVar", varSig)
	vb0 := vfb.NewBlock()
	n := vb0.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, vfb.Param(1))
	res, _ := vb0.AddMemOp(goir.OpCallIndirect, vfb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, vfb.Param(0), n.ID())
	vb0.Set(goir.Ret(res[0].ID()))
	_ = p.AddFunc(vfb)

	// 2. Native variadic func NativeVar(cb func(int64) int64, ...) int64 where last param IS cb:
	//    Must safely refuse dropping trailing variadic param instead of panicking!
	natSig := p.AddFuncType([]goir.TypeID{cbT}, []goir.TypeID{i64}, directive.CallConvCdecl, true)
	nfb := p.NewFuncBuilder("example.com/varsp.NativeVar", natSig)
	nb0 := nfb.NewBlock()
	c1 := nb0.AddConstInt(i64, 1)
	nRes, _ := nb0.AddMemOp(goir.OpCallIndirect, nfb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, nfb.Param(0), c1.ID())
	nb0.Set(goir.Ret(nRes[0].ID()))
	_ = p.AddFunc(nfb)

	symPure := p.AddSymbol("example.com/varsp.Pure")
	symApplyVar := p.AddSymbol("example.com/varsp.ApplyVar")
	symNativeVar := p.AddSymbol("example.com/varsp.NativeVar")

	callerSig := p.AddFuncType([]goir.TypeID{sliceI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	cfb := p.NewFuncBuilder("example.com/varsp.Caller", callerSig)
	cb0 := cfb.NewBlock()
	pureRef := cb0.AddOp(goir.OpFuncAddr, cbT, 0, 0, symPure, 0)
	r1, m1 := cb0.AddCall(cfb.InitMem(), symApplyVar, []goir.TypeID{i64}, pureRef.ID(), cfb.Param(0))
	r2, _ := cb0.AddCall(m1.ID(), symNativeVar, []goir.TypeID{i64}, pureRef.ID())
	sum := cb0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, r1[0].ID(), r2[0].ID())
	cb0.Set(goir.Ret(sum.ID()))
	_ = p.AddFunc(cfb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/varsp",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/varsp.Caller", IsRoot: true, DirectCalls: []string{"example.com/varsp.ApplyVar", "example.com/varsp.NativeVar"}, DataRefs: []string{"example.com/varsp.Pure"}},
			{Sym: "example.com/varsp.ApplyVar", HasIndirectCall: true},
			{Sym: "example.com/varsp.NativeVar", HasIndirectCall: true},
			{Sym: "example.com/varsp.Pure"},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/varsp"})

	work := p.Derive()
	if err := devirtualize.Run(work, facts, devirtualize.Options{GuardedWPD: true}); err != nil {
		t.Fatalf("devirtualize.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}
	dump := work.Func("example.com/varsp.Caller").String()
	if !strings.Contains(dump, "example.com/varsp.$spec.example.com/varsp.ApplyVar$p0=example.com/varsp.Pure") {
		t.Fatalf("expected Go variadic ApplyVar specialization (keeping trailing ...int64):\n%s", dump)
	}
	if !strings.Contains(dump, "[example.com/varsp.NativeVar]") {
		t.Fatalf("expected NativeVar with trailing bound variadic param to be skipped cleanly:\n%s", dump)
	}
}

// TestDevirtualizeSpecFactsPropagationToEscapeAndCoro verifies that when
// Stage 4.1 devirtualize synthesizes a non-suspending $spec.* clone, its
// computed MaySuspend=false facts propagate into BOTH Stage 4.3 escape (so
// local allocs live across the $spec call still promote to stack OpAlloc) AND
// Stage 5 coro (so neither $spec nor Caller is split into $resume!).
func TestDevirtualizeSpecFactsPropagationToEscapeAndCoro(t *testing.T) {
	p := goir.NewPackage("example.com/specflow", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	cbT := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// PureCallback(x int64) int64
	pfb := p.NewFuncBuilder("example.com/specflow.PureCB", cbT)
	pb0 := pfb.NewBlock()
	c1 := pb0.AddConstInt(i64, 1)
	pSum := pb0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, pfb.Param(0), c1.ID())
	pb0.Set(goir.Ret(pSum.ID()))
	_ = p.AddFunc(pfb)

	// ApplyLarge(x int64, cb func(int64) int64) int64:
	// Large enough (> DefaultMaxCost=80) so Stage 4.2 inline does NOT inline
	// the $spec clone, forcing Stage 4.3 escape and Stage 5 coro to rely directly
	// on propagated $spec.* facts!
	applySig := p.AddFuncType([]goir.TypeID{i64, cbT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	afb := p.NewFuncBuilder("example.com/specflow.ApplyLarge", applySig)
	ab0 := afb.NewBlock()
	cur := afb.Param(0)
	ac1 := ab0.AddConstInt(i64, 1)
	for range 90 {
		cur = ab0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, cur, ac1.ID()).ID()
	}
	aRes, _ := ab0.AddMemOp(goir.OpCallIndirect, afb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, afb.Param(1), cur)
	ab0.Set(goir.Ret(aRes[0].ID()))
	_ = p.AddFunc(afb)

	symApply := p.AddSymbol("example.com/specflow.ApplyLarge")
	symPure := p.AddSymbol("example.com/specflow.PureCB")

	// Caller(x int64) int64:
	//   loc := new(int64); *loc = x
	//   r := ApplyLarge(x, PureCB)  // loc is LIVE across this call!
	//   return *loc + r
	cfb := p.NewFuncBuilder("example.com/specflow.Caller", cbT)
	cb0 := cfb.NewBlock()
	loc, m1 := cb0.AddMemOp(goir.OpHeapAlloc, cfb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	locAllocID := loc[0].Arg(0).ID()
	_, m2 := cb0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, loc[0].ID(), cfb.Param(0))
	cbRef := cb0.AddOp(goir.OpFuncAddr, cbT, 0, 0, symPure, 0)
	rRes, m3 := cb0.AddCall(m2.ID(), symApply, []goir.TypeID{i64}, cfb.Param(0), cbRef.ID())
	ld, _ := cb0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, loc[0].ID())
	outV := cb0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, ld[0].ID(), rRes[0].ID())
	cb0.Set(goir.Ret(outV.ID()))
	_ = p.AddFunc(cfb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/specflow",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/specflow.Caller", IsRoot: true, DirectCalls: []string{"example.com/specflow.ApplyLarge"}, DataRefs: []string{"example.com/specflow.PureCB"}},
			{Sym: "example.com/specflow.ApplyLarge", HasIndirectCall: true},
			{Sym: "example.com/specflow.PureCB"},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/specflow"})

	// Precondition: IPA conservatively believes Caller and ApplyLarge may suspend.
	if !facts.Func("example.com/specflow.Caller").MaySuspend() {
		t.Fatal("expected IPA Caller.MaySuspend() == true prior to Stage 4 specialization")
	}

	specFacts := make(map[string]ipa.FuncFacts)
	optPkg, err := opt.Run(p, facts, opt.Options{
		CheckIR:   true,
		Cache:     &ssa.Cache{},
		SpecFacts: specFacts,
	})
	if err != nil {
		t.Fatalf("opt.Run failed: %v", err)
	}

	specSym := "example.com/specflow.$spec.example.com/specflow.ApplyLarge$p1=example.com/specflow.PureCB"
	if ff, ok := specFacts[specSym]; !ok || ff.MaySuspend() {
		t.Fatalf("expected non-suspending SpecFacts for %s, got ok=%v ff=%+v", specSym, ok, ff)
	}
	if df, ok := optPkg.DerivedFuncFacts(specSym); !ok || df.MaySuspend {
		t.Fatalf("expected DerivedFuncFacts(MaySuspend=false) on optPkg for %s, got ok=%v df=%+v", specSym, ok, df)
	}

	// Stage 4.3 escape MUST promote loc to stack OpAlloc because $spec does NOT suspend!
	callerOpt := optPkg.Func("example.com/specflow.Caller")
	if !strings.Contains(callerOpt.String(), "["+specSym+"]") {
		t.Fatalf("expected Caller to call non-inlined %s:\n%s", specSym, callerOpt.String())
	}
	if got := callerOpt.Value(locAllocID); got.Op() != goir.OpAlloc {
		t.Fatalf("loc live across non-suspending $spec call MUST promote to OpAlloc, got %s:\n%s",
			got.Op(), callerOpt.String())
	}

	// Stage 5 coro MUST NOT split Caller OR $spec into $resume!
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower failed: %v", err)
	}
	if coroPkg.Func("example.com/specflow.Caller$resume").Valid() {
		t.Fatalf("Caller calling only non-suspending $spec must NOT emit $resume:\n%s",
			coroPkg.Func("example.com/specflow.Caller$resume").String())
	}
	if coroPkg.Func(specSym + coro.ResumeSymSuffix).Valid() {
		t.Fatalf("non-suspending $spec clone must NOT emit $resume:\n%s",
			coroPkg.Func(specSym+coro.ResumeSymSuffix).String())
	}
}

// TestDevirtualizeSpecDerivedSafepointAllCanonicalOps verifies that
// analyzeSpecSafepoints shares goir.IsLocalSafepointValue so specialized $spec.*
// clones containing allocating OpConvert ([]byte(s)), OpChanClose, OpRecover,
// or safepoint OpIntrinsic (print/println/llgo.syscall) publish MaySafepoint=true
// and IsPureLeaf=false in both pkg.DerivedFuncFacts and opts.SpecFacts, while
// pure non-allocating OpConvert remains MaySafepoint=false.
func TestDevirtualizeSpecDerivedSafepointAllCanonicalOps(t *testing.T) {
	type tc struct {
		name          string
		wantSafepoint bool
		emitBody      func(p *goir.Package, b goir.Block, m0, cb, strV, chV, xV ssa.ValueID, i64, byteSliceT, anyT, u64T goir.TypeID)
	}
	cases := []tc{
		{
			name:          "AllocatingConvertStringToBytes",
			wantSafepoint: true,
			emitBody: func(_ *goir.Package, b goir.Block, m0, cb, strV, _, xV ssa.ValueID, i64, byteSliceT, _, _ goir.TypeID) {
				_, m1 := b.AddMemOp(goir.OpCallIndirect, m0, 0, 0, 0, []goir.TypeID{i64}, cb, xV)
				_, _ = b.AddMemOp(goir.OpConvert, m1.ID(), 0, 0, byteSliceT, []goir.TypeID{byteSliceT}, strV)
			},
		},
		{
			name:          "ChanClose",
			wantSafepoint: true,
			emitBody: func(_ *goir.Package, b goir.Block, m0, cb, _, chV, xV ssa.ValueID, i64, _, _, _ goir.TypeID) {
				_, m1 := b.AddMemOp(goir.OpCallIndirect, m0, 0, 0, 0, []goir.TypeID{i64}, cb, xV)
				_, _ = b.AddMemOp(goir.OpChanClose, m1.ID(), 0, 0, 0, nil, chV)
			},
		},
		{
			name:          "Recover",
			wantSafepoint: true,
			emitBody: func(_ *goir.Package, b goir.Block, m0, cb, _, _, xV ssa.ValueID, i64, _, anyT, _ goir.TypeID) {
				_, m1 := b.AddMemOp(goir.OpCallIndirect, m0, 0, 0, 0, []goir.TypeID{i64}, cb, xV)
				_, _ = b.AddMemOp(goir.OpRecover, m1.ID(), 0, 0, 0, []goir.TypeID{anyT})
			},
		},
		{
			name:          "IntrinsicPrint",
			wantSafepoint: true,
			emitBody: func(p *goir.Package, b goir.Block, m0, cb, _, _, xV ssa.ValueID, i64, _, _, _ goir.TypeID) {
				_, m1 := b.AddMemOp(goir.OpCallIndirect, m0, 0, 0, 0, []goir.TypeID{i64}, cb, xV)
				symPrint := p.InternSymbol("print")
				_, _ = b.AddMemOp(goir.OpIntrinsic, m1.ID(), 0, symPrint, 0, nil, xV)
			},
		},
		{
			name:          "PureNonAllocConvert",
			wantSafepoint: false,
			emitBody: func(_ *goir.Package, b goir.Block, m0, cb, _, _, xV ssa.ValueID, i64, _, _, u64T goir.TypeID) {
				res, _ := b.AddMemOp(goir.OpCallIndirect, m0, 0, 0, 0, []goir.TypeID{i64}, cb, xV)
				_ = b.AddOp(goir.OpConvert, u64T, ssa.NoValue, 0, 0, u64T, res[0].ID())
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pkgPath := "example.com/specsp_" + strings.ToLower(c.name)
			p := goir.NewPackage(pkgPath, 8, 8)
			i64 := p.AddBasicType(goir.TypeInt64)
			u64 := p.AddBasicType(goir.TypeUint64)
			u8 := p.AddBasicType(goir.TypeUint8)
			strT := p.AddBasicType(goir.TypeString)
			byteSliceT := p.AddSliceType(u8)
			chT := p.AddChanType(i64, 3)
			anyT := p.AddInterfaceType("", nil)
			cbT := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

			// Pure leaf callback: func(int64) int64
			pfb := p.NewFuncBuilder(pkgPath+".Pure", cbT)
			pb0 := pfb.NewBlock()
			pb0.Set(goir.Ret(pfb.Param(0)))
			_ = p.AddFunc(pfb)

			// Helper: func(x int64, s string, ch chan int64, cb func(int64) int64) int64
			hSig := p.AddFuncType([]goir.TypeID{i64, strT, chT, cbT}, []goir.TypeID{i64}, directive.CallConvGo, false)
			hfb := p.NewFuncBuilder(pkgPath+".Helper", hSig)
			hb0 := hfb.NewBlock()
			c.emitBody(p, hb0, hfb.InitMem(), hfb.Param(3), hfb.Param(1), hfb.Param(2), hfb.Param(0), i64, byteSliceT, anyT, u64)
			hb0.Set(goir.Ret(hfb.Param(0)))
			_ = p.AddFunc(hfb)

			symHelper := p.AddSymbol(pkgPath + ".Helper")
			symPure := p.AddSymbol(pkgPath + ".Pure")

			cSig := p.AddFuncType([]goir.TypeID{i64, strT, chT}, []goir.TypeID{i64}, directive.CallConvGo, false)
			cfb := p.NewFuncBuilder(pkgPath+".Caller", cSig)
			cb0 := cfb.NewBlock()
			cbRef := cb0.AddOp(goir.OpFuncAddr, cbT, ssa.NoValue, 0, symPure, 0)
			res, _ := cb0.AddCall(cfb.InitMem(), symHelper, []goir.TypeID{i64}, cfb.Param(0), cfb.Param(1), cfb.Param(2), cbRef.ID())
			cb0.Set(goir.Ret(res[0].ID()))
			_ = p.AddFunc(cfb)
			p.Freeze()

			facts := ipa.Analyze([]*goir.RawSummary{{
				PkgPath: pkgPath,
				Funcs: []goir.FuncSummary{
					{Sym: pkgPath + ".Caller", IsRoot: true, DirectCalls: []string{pkgPath + ".Helper"}, DataRefs: []string{pkgPath + ".Pure"}},
					{Sym: pkgPath + ".Helper", HasIndirectCall: true},
					{Sym: pkgPath + ".Pure"},
				},
			}}, ipa.PlanOptions{EntryID: pkgPath})

			work := p.Derive()
			specFacts := make(map[string]ipa.FuncFacts)
			if err := devirtualize.Run(work, facts, devirtualize.Options{SpecFacts: specFacts}); err != nil {
				t.Fatalf("devirtualize.Run failed: %v", err)
			}
			if err := work.Verify(); err != nil {
				t.Fatalf("work.Verify failed: %v", err)
			}

			specSym := pkgPath + ".$spec." + pkgPath + ".Helper$p3=" + pkgPath + ".Pure"
			df, ok := work.DerivedFuncFacts(specSym)
			if !ok {
				t.Fatalf("missing DerivedFuncFacts for %s", specSym)
			}
			if df.MaySuspend {
				t.Fatalf("%s: expected MaySuspend=false, got true", specSym)
			}
			if df.MaySafepoint != c.wantSafepoint {
				t.Fatalf("%s: DerivedFuncFacts.MaySafepoint = %v, want %v", specSym, df.MaySafepoint, c.wantSafepoint)
			}
			if c.wantSafepoint && df.IsPureLeaf {
				t.Fatalf("%s: expected IsPureLeaf=false when MaySafepoint=true", specSym)
			}
			ff, ok := specFacts[specSym]
			if !ok || ff.MaySafepoint() != c.wantSafepoint {
				t.Fatalf("%s: SpecFacts.MaySafepoint() = %v (ok=%v), want %v", specSym, ff.MaySafepoint(), ok, c.wantSafepoint)
			}
		})
	}
}
