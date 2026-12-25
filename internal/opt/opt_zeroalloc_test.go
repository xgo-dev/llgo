package opt_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt"
)

// TestOptPostInlineDevirtualizeThroughConstDeadPhi verifies the full Stage 4
// pipeline (devirtualize -> inline -> devirtualize-post-inline -> escape)
// matching the crypto/sha256.New / Sum256 pattern:
//   - Factory returns OpPhi(OpMakeIface(*Digest) [live], Fallback() [dead `if false`]);
//   - Caller inlines factory wrapper, post-inline devirtualize resolves the
//     concrete *Digest ignoring the dead `if false` branch, rewrites OpIfaceCall
//     to direct OpCall, and escape promotes *Digest from OpHeapAlloc to OpAlloc.
func TestOptPostInlineDevirtualizeThroughConstDeadPhi(t *testing.T) {
	pkg := goir.NewPackage("example.com/sha", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	digestT := pkg.AddStructType("example.com/sha.Digest", []goir.FieldDesc{
		{Name: "State", TypeID: i64},
	})
	ptrDigest := pkg.AddPointerType(digestT)
	hashIface := pkg.AddInterfaceType("example.com/sha.Hasher", []goir.MethodDesc{
		{Name: "Sum", SigID: pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)},
	})

	// External fallback in dead branch.
	fbSig := pkg.AddFuncType(nil, []goir.TypeID{hashIface}, directive.CallConvGo, false)
	pkg.NewFunc("example.com/sha.BoringNew", fbSig)
	symBoring := pkg.InternSymbol("example.com/sha.BoringNew")

	// Method (*Digest).Sum() int64: non-escaping pure read.
	sumSig := pkg.AddFuncType([]goir.TypeID{ptrDigest}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbSum := pkg.NewFuncBuilder("(*example.com/sha.Digest).Sum", sumSig)
	fbSum.SetPolicy(goir.PolicyNoInline)
	sb0 := fbSum.NewBlock()
	fPtr := sb0.AddOp(goir.OpFieldAddr, pkg.AddPointerType(i64), 0, 0, 0, 0, fbSum.Param(0))
	ld, _ := sb0.AddMemOp(goir.OpLoad, fbSum.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fPtr.ID())
	sb0.Set(goir.Ret(ld[0].ID()))
	pkg.AddFunc(fbSum)

	// Leaf factory: NewDigest() *Digest (allocates Digest).
	leafSig := pkg.AddFuncType(nil, []goir.TypeID{ptrDigest}, directive.CallConvGo, false)
	fbLeaf := pkg.NewFuncBuilder("example.com/sha.NewDigest", leafSig)
	lb0 := fbLeaf.NewBlock()
	dRes, _ := lb0.AddMemOp(goir.OpHeapAlloc, fbLeaf.InitMem(), 0, 0, digestT, []goir.TypeID{ptrDigest})
	lb0.Set(goir.Ret(dRes[0].ID()))
	pkg.AddFunc(fbLeaf)
	symLeaf := pkg.InternSymbol("example.com/sha.NewDigest")

	// Wrapper factory: New() Hasher { if false { return BoringNew() }; return NewDigest() }
	fbNew := pkg.NewFuncBuilder("example.com/sha.New", fbSig)
	nb0 := fbNew.NewBlock()
	nbDead := fbNew.NewBlock()
	nbLive := fbNew.NewBlock()
	nbJoin := fbNew.NewBlock()
	cFalse := nb0.AddConstInt(boolT, 0)
	nb0.Set(goir.If(cFalse.ID(), nbDead.BlockID(), nbLive.BlockID()))

	bRes, bm1 := nbDead.AddCall(fbNew.InitMem(), symBoring, []goir.TypeID{hashIface})
	nbDead.Set(goir.Plain(nbJoin.BlockID()))

	lRes, lm1 := nbLive.AddCall(fbNew.InitMem(), symLeaf, []goir.TypeID{ptrDigest})
	ifaceRes, lm2 := nbLive.AddMemOp(goir.OpMakeIface, lm1.ID(), 0, 0, ptrDigest, []goir.TypeID{hashIface}, lRes[0].ID())
	nbLive.Set(goir.Plain(nbJoin.BlockID()))

	_ = nbJoin.AddPhi(pkg.MemType(), bm1.ID(), lm2.ID())
	hPhi := nbJoin.AddPhi(hashIface, bRes[0].ID(), ifaceRes[0].ID())
	nbJoin.Set(goir.Ret(hPhi.ID()))
	pkg.AddFunc(fbNew)
	symNew := pkg.InternSymbol("example.com/sha.New")

	// Helper: Compute() int64 { h := New(); return h.Sum() }
	compSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbComp := pkg.NewFuncBuilder("example.com/sha.Compute", compSig)
	cb0 := fbComp.NewBlock()
	hRes, cm1 := cb0.AddCall(fbComp.InitMem(), symNew, []goir.TypeID{hashIface})
	sumSlot := pkg.InternSymbol("Sum()int64")
	sRes, _ := cb0.AddMemOp(goir.OpIfaceCall, cm1.ID(), 0, sumSlot, 0, []goir.TypeID{i64}, hRes[0].ID())
	cb0.Set(goir.Ret(sRes[0].ID()))
	pkg.AddFunc(fbComp)

	pkg.Freeze()
	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/sha",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/sha.Compute", IsRoot: true, DirectCalls: []string{"example.com/sha.New"}, IfaceCallSlots: []string{"Sum()int64"}},
				{Sym: "example.com/sha.New", DirectCalls: []string{"example.com/sha.NewDigest"}},
				{Sym: "example.com/sha.NewDigest"},
				{
					Sym: "(*example.com/sha.Digest).Sum",
					Escape: goir.LocalEscape{
						NoEscapeParamMask: 1,
						ReadOnlyParamMask: 1,
					},
				},
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "Sum()int64", ConcreteMethod: "(*example.com/sha.Digest).Sum"},
			},
		},
	}, ipa.PlanOptions{EntryID: "example.com/sha"})

	out, err := opt.Run(pkg, facts, opt.Options{CheckIR: true})
	if err != nil {
		t.Fatalf("opt.Run: %v", err)
	}

	comp := out.Func("example.com/sha.Compute")
	hasDirectSum := false
	hasIfaceCall := false
	hasStackDigest := false
	hasHeapDigest := false
	for bi := range comp.NumBlocks() {
		b := comp.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpIfaceCall:
				hasIfaceCall = true
			case goir.OpCall:
				if v.SymName() == "(*example.com/sha.Digest).Sum" {
					hasDirectSum = true
				}
			case goir.OpAlloc:
				hasStackDigest = true
			case goir.OpHeapAlloc:
				hasHeapDigest = true
			}
		}
	}
	if hasIfaceCall || !hasDirectSum {
		t.Fatalf("expected Compute to devirtualize Sum() directly (hasIface=%v hasDirect=%v):\n%s",
			hasIfaceCall, hasDirectSum, comp.String())
	}
	if !hasStackDigest || hasHeapDigest {
		t.Fatalf("expected Digest in Compute to be stack OpAlloc (stack=%v heap=%v):\n%s",
			hasStackDigest, hasHeapDigest, comp.String())
	}
}

// TestOptCrossPkgThinWrapperRoundsAndValueReceiverLocalDevirt exercises:
//   - Multi-round bounded thin cross-package wrapper inlining (Wrapper -> Leaf);
//   - Local concrete value-receiver OpMakeIface devirtualization;
//   - ComputeSliceHash inclusion of pkgBoxedBySlot with #hash multi-method slot keys.
func TestOptCrossPkgThinWrapperRoundsAndValueReceiverLocalDevirt(t *testing.T) {
	// Foreign package with exported struct Val + Leaf + ThinWrapper.
	lib := goir.NewPackage("example.com/lib", 8, 8)
	i64 := lib.AddBasicType(goir.TypeInt64)
	valT := lib.AddStructType("example.com/lib.Val", []goir.FieldDesc{{Name: "N", TypeID: i64}})
	sigLeaf := lib.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbLeaf := lib.NewFuncBuilder("example.com/lib.Leaf", sigLeaf)
	lb0 := fbLeaf.NewBlock()
	c1 := lb0.AddConstInt(i64, 1)
	lb0.Set(goir.Ret(lb0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fbLeaf.Param(0), c1.ID()).ID()))
	lib.AddFunc(fbLeaf)

	symLeaf := lib.InternSymbol("example.com/lib.Leaf")
	fbWrap := lib.NewFuncBuilder("example.com/lib.Wrap", sigLeaf)
	wb0 := fbWrap.NewBlock()
	wRes, _ := wb0.AddCall(fbWrap.InitMem(), symLeaf, []goir.TypeID{i64}, fbWrap.Param(0))
	wb0.Set(goir.Ret(wRes[0].ID()))
	lib.AddFunc(fbWrap)

	sigValM := lib.AddFuncType([]goir.TypeID{valT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbValM := lib.NewFuncBuilder("(example.com/lib.Val).Get", sigValM)
	fbValM.SetPolicy(goir.PolicyNoInline)
	vb0 := fbValM.NewBlock()
	vb0.Set(goir.Ret(vb0.AddConstInt(i64, 7).ID()))
	lib.AddFunc(fbValM)
	lib.Freeze()
	libSum := goir.ComputeSummary(lib)

	// Caller package invokes lib.Wrap (inlined in round 0, revealing lib.Leaf in round 1)
	// and boxes lib.Val by value into a multi-method interface to invoke Get().
	app := goir.NewPackage("example.com/app", 8, 8)
	ai64 := app.AddBasicType(goir.TypeInt64)
	aValT := app.AddStructType("example.com/lib.Val", []goir.FieldDesc{{Name: "N", TypeID: ai64}})
	aIface := app.AddInterfaceType("example.com/app.Getter", []goir.MethodDesc{
		{Name: "Get", SigID: app.AddFuncType(nil, []goir.TypeID{ai64}, directive.CallConvGo, false)},
		{Name: "Other", SigID: app.AddFuncType(nil, []goir.TypeID{ai64}, directive.CallConvGo, false)},
	})
	symWrap := app.InternSymbol("example.com/lib.Wrap")

	fbMain := app.NewFuncBuilder("example.com/app.Run", app.AddFuncType([]goir.TypeID{ai64, aValT}, []goir.TypeID{ai64}, directive.CallConvGo, false))
	mb0 := fbMain.NewBlock()
	r1, mm1 := mb0.AddCall(fbMain.InitMem(), symWrap, []goir.TypeID{ai64}, fbMain.Param(0))
	ifc, mm2 := mb0.AddMemOp(goir.OpMakeIface, mm1.ID(), 0, 0, aValT, []goir.TypeID{aIface}, fbMain.Param(1))
	getSlot := app.InternSymbol("Get()(int64)")
	r2, _ := mb0.AddMemOp(goir.OpIfaceCall, mm2.ID(), 0, getSlot, 0, []goir.TypeID{ai64}, ifc[0].ID())
	mb0.Set(goir.Ret(mb0.AddOp(goir.OpAdd, ai64, 0, 0, 0, 0, r1[0].ID(), r2[0].ID()).ID()))
	app.AddFunc(fbMain)
	app.Freeze()

	appSum := goir.ComputeSummary(app)
	for i := range appSum.Funcs {
		if appSum.Funcs[i].Sym == "example.com/app.Run" {
			appSum.Funcs[i].IsRoot = true
		}
	}
	appSum.BoxedImpls = []goir.IfaceImpl{
		{SlotKey: "Get()(int64)", ConcreteMethod: "(example.com/lib.Val).Get"},
	}
	facts := ipa.Analyze([]*goir.RawSummary{appSum, libSum}, ipa.PlanOptions{EntryID: "example.com/app"})
	_ = facts.ComputeSliceHash(appSum, [32]byte{1})

	out, err := opt.Run(app, facts, opt.Options{
		CheckIR: true,
		ReadBody: func(sym string) (goir.Func, bool) {
			if f := lib.Func(sym); f.Valid() {
				return f, true
			}
			return goir.Func{}, false
		},
	})
	if err != nil {
		t.Fatalf("opt.Run: %v", err)
	}
	runFn := out.Func("example.com/app.Run")
	sawWrap, sawLeaf, sawDirectGet, sawIface := false, false, false, false
	for bi := range runFn.NumBlocks() {
		b := runFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall {
				switch v.SymName() {
				case "example.com/lib.Wrap":
					sawWrap = true
				case "example.com/lib.Leaf":
					sawLeaf = true
				case "(example.com/lib.Val).Get":
					sawDirectGet = true
				}
			} else if v.Op() == goir.OpIfaceCall {
				sawIface = true
			}
		}
	}
	if sawWrap || sawLeaf {
		t.Fatalf("expected multi-round inlining to inline both Wrap and Leaf:\n%s", runFn.String())
	}
	if sawIface || !sawDirectGet {
		t.Fatalf("expected value-receiver local devirt to (example.com/lib.Val).Get:\n%s", runFn.String())
	}
}
