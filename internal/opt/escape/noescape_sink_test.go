package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildReflectValueStruct(p *goir.Package) (valT, ptrValT, uptr, ptrUptr, i64 goir.TypeID) {
	uptr = p.AddBasicType(goir.TypeUnsafePtr)
	i64 = p.AddBasicType(goir.TypeInt64)
	valT = p.AddStructType("reflect.Value", []goir.FieldDesc{
		{Name: "typ", TypeID: uptr, Offset: 0},
		{Name: "ptr", TypeID: uptr, Offset: 8},
		{Name: "flag", TypeID: i64, Offset: 16},
	})
	ptrValT = p.AddPointerType(valT)
	ptrUptr = p.AddPointerType(uptr)
	return
}

func countAllocOpsInBlock(fn goir.Func, bid ssa.BlockID) (stackCount, heapCount int) {
	b := fn.Block(bid)
	for vi := range b.NumValues() {
		switch b.Value(vi).Op() {
		case goir.OpAlloc:
			stackCount++
		case goir.OpHeapAlloc:
			heapCount++
		}
	}
	return stackCount, heapCount
}

func countAllAllocOps(fn goir.Func) (stackCount, heapCount int) {
	for bi := range fn.NumBlocks() {
		s, h := countAllocOpsInBlock(fn, ssa.BlockID(bi))
		stackCount += s
		heapCount += h
	}
	return stackCount, heapCount
}

func TestNoEscapeCallFieldAddrPositiveAndNegative(t *testing.T) {
	p := goir.NewPackage("example.com/noescfield", 8, 8)
	valT, ptrValT, uptr, ptrUptr, i64 := buildReflectValueStruct(p)
	u8 := p.AddBasicType(goir.TypeUint8)
	strT := p.AddBasicType(goir.TypeString)
	bytesT := p.AddSliceType(u8)
	anyT := p.AddInterfaceType("any", nil)
	ptrAnyT := p.AddPointerType(anyT)
	ptrUptrGlobal := p.AddPointerType(uptr)
	ptrI64 := p.AddPointerType(i64)
	chT := p.AddChanType(uptr, 3)

	// Declarations:
	// 1. PolicyNoEscape decl (even when IPA facts conservatively say escaping).
	sigNoEsc := p.AddFuncType([]goir.TypeID{uptr}, nil, directive.CallConvGo, false)
	fbNoEsc := p.NewFuncBuilder("example.com/noescfield.noEscDecl", sigNoEsc)
	fbNoEsc.SetPolicy(goir.PolicyNoEscape)
	_ = p.AddFunc(fbNoEsc)
	symNoEsc := p.AddSymbol("example.com/noescfield.noEscDecl")

	// 2. PolicyNoEscape bytes decl (mutating vs read-only).
	sigBytes := p.AddFuncType([]goir.TypeID{bytesT}, nil, directive.CallConvGo, false)
	fbBytesMut := p.NewFuncBuilder("example.com/noescfield.noEscBytesMut", sigBytes)
	fbBytesMut.SetPolicy(goir.PolicyNoEscape)
	_ = p.AddFunc(fbBytesMut)
	symBytesMut := p.AddSymbol("example.com/noescfield.noEscBytesMut")

	fbBytesRO := p.NewFuncBuilder("example.com/noescfield.noEscBytesRO", sigBytes)
	fbBytesRO.SetPolicy(goir.PolicyNoEscape)
	_ = p.AddFunc(fbBytesRO)
	symBytesRO := p.AddSymbol("example.com/noescfield.noEscBytesRO")

	// 3. Regular escaping callee, FlagNoEscape callee, and PolicyUintptrEscapes callee.
	p.NewFunc("example.com/noescfield.escCallee", sigNoEsc)
	symEsc := p.AddSymbol("example.com/noescfield.escCallee")

	p.NewFunc("example.com/noescfield.flagNoEscCallee", sigNoEsc)
	symFlagNoEsc := p.AddSymbol("example.com/noescfield.flagNoEscCallee")

	fbUE := p.NewFuncBuilder("example.com/noescfield.uintptrEscDecl", sigNoEsc)
	fbUE.SetPolicy(goir.PolicyUintptrEscapes | goir.PolicyNoEscape)
	_ = p.AddFunc(fbUE)
	symUE := p.AddSymbol("example.com/noescfield.uintptrEscDecl")

	symGlobalPtr := p.AddSymbol("example.com/noescfield.globalPtr")
	symGlobalAny := p.AddSymbol("example.com/noescfield.globalAny")
	p.AddGlobal(goir.Global{Sym: "example.com/noescfield.globalPtr", TypeID: uptr})
	p.AddGlobal(goir.Global{Sym: "example.com/noescfield.globalAny", TypeID: anyT})

	sigVal := p.AddFuncType([]goir.TypeID{valT}, nil, directive.CallConvGo, false)

	// Positive 1: &param.ptr passed ONLY to PolicyNoEscape call -> stays OpAlloc.
	fbPosPolicy := p.NewFuncBuilder("example.com/noescfield.PosPolicyNoEscape", sigVal)
	b := fbPosPolicy.NewBlock()
	al, m1 := b.AddMemOp(goir.OpAlloc, fbPosPolicy.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	posPolicyID := al[0].Arg(0).ID()
	_, m2 := b.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, al[0].ID(), fbPosPolicy.Param(0))
	fPtr := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, al[0].ID())
	cPtr := b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, fPtr.ID())
	_, _ = b.AddCall(m2.ID(), symNoEsc, nil, cPtr.ID())
	b.Set(goir.Ret())
	_ = p.AddFunc(fbPosPolicy)

	// Positive 2: &param.ptr passed ONLY to FlagNoEscape call -> stays OpAlloc.
	fbPosFlag := p.NewFuncBuilder("example.com/noescfield.PosFlagNoEscape", sigVal)
	b = fbPosFlag.NewBlock()
	al, m1 = b.AddMemOp(goir.OpAlloc, fbPosFlag.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	posFlagID := al[0].Arg(0).ID()
	_, m2 = b.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, al[0].ID(), fbPosFlag.Param(0))
	fPtr = b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, al[0].ID())
	cPtr = b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, fPtr.ID())
	_, callM := b.AddCall(m2.ID(), symFlagNoEsc, nil, cPtr.ID())
	callM.SetFlags(goir.FlagNoEscape)
	b.Set(goir.Ret())
	_ = p.AddFunc(fbPosFlag)

	// Positive 3 (contentEscapes soundness): inner := new(int) stored in param.ptr,
	// loaded via *(*any)(unsafe.Pointer(&param.ptr)) and stored to globalAny.
	// inner MUST escape (OpHeapAlloc), while param stays on stack (OpAlloc).
	fbContent := p.NewFuncBuilder("example.com/noescfield.PosContentEscapes", p.AddFuncType(nil, nil, directive.CallConvGo, false))
	b = fbContent.NewBlock()
	inner, m1 := b.AddMemOp(goir.OpAlloc, fbContent.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	innerID := inner[0].Arg(0).ID()
	innerU := b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, inner[0].ID())
	box, m2 := b.AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, valT, []goir.TypeID{ptrValT})
	boxID := box[0].Arg(0).ID()
	boxF := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, box[0].ID())
	_, m3 := b.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, boxF.ID(), innerU.ID())
	boxU := b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, boxF.ID())
	boxAnyPtr := b.AddOp(goir.OpConvert, ptrAnyT, ssa.NoValue, 0, 0, ptrAnyT, boxU.ID())
	loaded := b.AddOp(goir.OpLoad, anyT, m3.ID(), 0, 0, 0, boxAnyPtr.ID())
	gAny := b.AddOp(goir.OpGlobalAddr, ptrAnyT, ssa.NoValue, 0, symGlobalAny, 0)
	_, m4 := b.AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, gAny.ID(), loaded.ID())
	_, _ = b.AddCall(m4.ID(), symNoEsc, nil, boxU.ID())
	b.Set(goir.Ret())
	_ = p.AddFunc(fbContent)

	// Positive 4: PolicyNoEscape string->[]byte read-only vs mutating.
	fbBytes := p.NewFuncBuilder("example.com/noescfield.NoEscBytesMutVsRO", p.AddFuncType([]goir.TypeID{strT}, nil, directive.CallConvGo, false))
	b = fbBytes.NewBlock()
	cMut, m1 := b.AddMemOp(goir.OpConvert, fbBytes.InitMem(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbBytes.Param(0))
	convMutID := cMut[0].Arg(0).ID()
	_, m2 = b.AddCall(m1.ID(), symBytesMut, nil, cMut[0].ID())
	cRO, m3 := b.AddMemOp(goir.OpConvert, m2.ID(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbBytes.Param(0))
	convROID := cRO[0].Arg(0).ID()
	_, _ = b.AddCall(m3.ID(), symBytesRO, nil, cRO[0].ID())
	b.Set(goir.Ret())
	_ = p.AddFunc(fbBytes)

	// Negative 1: &param.ptr passed to PolicyNoEscape AND stored to global -> OpHeapAlloc.
	fbNegGlobal := p.NewFuncBuilder("example.com/noescfield.NegGlobalStore", sigVal)
	b = fbNegGlobal.NewBlock()
	al, m1 = b.AddMemOp(goir.OpAlloc, fbNegGlobal.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	negGlobalID := al[0].Arg(0).ID()
	_, m2 = b.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, al[0].ID(), fbNegGlobal.Param(0))
	fPtr = b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, al[0].ID())
	cPtr = b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, fPtr.ID())
	_, m3 = b.AddCall(m2.ID(), symNoEsc, nil, cPtr.ID())
	gPtr := b.AddOp(goir.OpGlobalAddr, ptrUptrGlobal, ssa.NoValue, 0, symGlobalPtr, 0)
	_, _ = b.AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, gPtr.ID(), cPtr.ID())
	b.Set(goir.Ret())
	_ = p.AddFunc(fbNegGlobal)

	// Negative 2: &param.ptr returned -> OpHeapAlloc.
	fbNegRet := p.NewFuncBuilder("example.com/noescfield.NegReturn", p.AddFuncType([]goir.TypeID{valT}, []goir.TypeID{uptr}, directive.CallConvGo, false))
	b = fbNegRet.NewBlock()
	al, m1 = b.AddMemOp(goir.OpAlloc, fbNegRet.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	negRetID := al[0].Arg(0).ID()
	_, m2 = b.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, al[0].ID(), fbNegRet.Param(0))
	fPtr = b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, al[0].ID())
	cPtr = b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, fPtr.ID())
	_, _ = b.AddCall(m2.ID(), symNoEsc, nil, cPtr.ID())
	b.Set(goir.Ret(cPtr.ID()))
	_ = p.AddFunc(fbNegRet)

	// Negative 3: &param.ptr passed to escaping callee, chan send, and uintptrEscDecl -> OpHeapAlloc.
	fbNegEsc := p.NewFuncBuilder("example.com/noescfield.NegEscSinks", p.AddFuncType([]goir.TypeID{valT, chT}, nil, directive.CallConvGo, false))
	b = fbNegEsc.NewBlock()
	a1, m1 := b.AddMemOp(goir.OpAlloc, fbNegEsc.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	negCalleeID := a1[0].Arg(0).ID()
	f1 := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, a1[0].ID())
	c1 := b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, f1.ID())
	_, m2 = b.AddCall(m1.ID(), symEsc, nil, c1.ID())

	a2, m3 := b.AddMemOp(goir.OpAlloc, m2.ID(), 0, 0, valT, []goir.TypeID{ptrValT})
	negChanID := a2[0].Arg(0).ID()
	f2 := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, a2[0].ID())
	c2 := b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, f2.ID())
	_, m4 = b.AddMemOp(goir.OpChanSend, m3.ID(), 0, 0, 0, nil, fbNegEsc.Param(1), c2.ID())

	a3, m5 := b.AddMemOp(goir.OpAlloc, m4.ID(), 0, 0, valT, []goir.TypeID{ptrValT})
	negUEID := a3[0].Arg(0).ID()
	f3 := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, a3[0].ID())
	c3 := b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, f3.ID())
	_, _ = b.AddCall(m5.ID(), symUE, nil, c3.ID())
	b.Set(goir.Ret())
	_ = p.AddFunc(fbNegEsc)

	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	// Simulate IPA facts where runtime linkname body overwrote PolicyNoEscape decl
	// with NoEscapeParamMask=0, while noEscBytesRO is known ReadOnly.
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/noescfield",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/noescfield.noEscDecl", Escape: goir.LocalEscape{NoEscapeParamMask: 0, ReadOnlyParamMask: 0}},
			{Sym: "example.com/noescfield.flagNoEscCallee", Escape: goir.LocalEscape{NoEscapeParamMask: 0, ReadOnlyParamMask: 0}},
			{Sym: "example.com/noescfield.noEscBytesMut", Escape: goir.LocalEscape{NoEscapeParamMask: 0, ReadOnlyParamMask: 0}},
			{Sym: "example.com/noescfield.noEscBytesRO", Escape: goir.LocalEscape{NoEscapeParamMask: 0, ReadOnlyParamMask: 1}},
			{Sym: "example.com/noescfield.escCallee", Escape: goir.LocalEscape{NoEscapeParamMask: 0, ReadOnlyParamMask: 0}},
			{Sym: "example.com/noescfield.PosPolicyNoEscape", DirectCalls: []string{"example.com/noescfield.noEscDecl"}},
			{Sym: "example.com/noescfield.PosFlagNoEscape", DirectCalls: []string{"example.com/noescfield.flagNoEscCallee"}},
			{Sym: "example.com/noescfield.PosContentEscapes", DirectCalls: []string{"example.com/noescfield.noEscDecl"}},
			{Sym: "example.com/noescfield.NoEscBytesMutVsRO", DirectCalls: []string{"example.com/noescfield.noEscBytesMut", "example.com/noescfield.noEscBytesRO"}},
		},
	}}, [32]byte{1})

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}

	if got := work.Func("example.com/noescfield.PosPolicyNoEscape").Value(posPolicyID); got.Op() != goir.OpAlloc {
		t.Fatalf("PosPolicyNoEscape: want OpAlloc, got %s", got.Op())
	}
	if got := work.Func("example.com/noescfield.PosFlagNoEscape").Value(posFlagID); got.Op() != goir.OpAlloc {
		t.Fatalf("PosFlagNoEscape: want OpAlloc, got %s", got.Op())
	}
	fnContent := work.Func("example.com/noescfield.PosContentEscapes")
	if got := fnContent.Value(innerID); got.Op() != goir.OpHeapAlloc {
		t.Fatalf("PosContentEscapes inner pointee MUST escape to OpHeapAlloc, got %s", got.Op())
	}
	if got := fnContent.Value(boxID); got.Op() != goir.OpAlloc {
		t.Fatalf("PosContentEscapes outer box should stay OpAlloc, got %s", got.Op())
	}
	fnBytes := work.Func("example.com/noescfield.NoEscBytesMutVsRO")
	if fnBytes.Value(convMutID).UsesDStack() {
		t.Fatal("mutating PolicyNoEscape []byte(s) must NOT get zero-copy FlagDStack")
	}
	if !fnBytes.Value(convROID).UsesDStack() {
		t.Fatal("read-only PolicyNoEscape []byte(s) should get zero-copy FlagDStack")
	}
	if got := work.Func("example.com/noescfield.NegGlobalStore").Value(negGlobalID); got.Op() != goir.OpHeapAlloc {
		t.Fatalf("NegGlobalStore must escape to OpHeapAlloc, got %s", got.Op())
	}
	if got := work.Func("example.com/noescfield.NegReturn").Value(negRetID); got.Op() != goir.OpHeapAlloc {
		t.Fatalf("NegReturn must escape to OpHeapAlloc, got %s", got.Op())
	}
	fnNegEsc := work.Func("example.com/noescfield.NegEscSinks")
	for _, tc := range []struct {
		name string
		id   ssa.ValueID
	}{
		{"escaping callee", negCalleeID},
		{"chan send", negChanID},
		{"uintptrescapes", negUEID},
	} {
		if got := fnNegEsc.Value(tc.id); got.Op() != goir.OpHeapAlloc {
			t.Fatalf("NegEscSinks %s must escape to OpHeapAlloc, got %s", tc.name, got.Op())
		}
	}
}

func TestColdEntryAllocSplitReflectMapIndexAndSetMapIndex(t *testing.T) {
	p := goir.NewPackage("example.com/reflectsplit", 8, 8)
	valT, ptrValT, uptr, ptrUptr, i64 := buildReflectValueStruct(p)
	boolT := p.AddBasicType(goir.TypeBool)

	sigAssign := p.AddFuncType([]goir.TypeID{valT}, []goir.TypeID{valT}, directive.CallConvGo, false)
	p.NewFunc("example.com/reflectsplit.assignTo", sigAssign)
	symAssign := p.AddSymbol("example.com/reflectsplit.assignTo")

	sigMapAccess := p.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{uptr}, directive.CallConvGo, false)
	fbMapAccess := p.NewFuncBuilder("example.com/reflectsplit.mapaccess", sigMapAccess)
	fbMapAccess.SetPolicy(goir.PolicyNoEscape)
	_ = p.AddFunc(fbMapAccess)
	symMapAccess := p.AddSymbol("example.com/reflectsplit.mapaccess")

	sigMapAssign := p.AddFuncType([]goir.TypeID{uptr, uptr}, nil, directive.CallConvGo, false)
	fbMapAssign := p.NewFuncBuilder("example.com/reflectsplit.mapassign0", sigMapAssign)
	fbMapAssign.SetPolicy(goir.PolicyNoEscape)
	_ = p.AddFunc(fbMapAssign)
	symMapAssign := p.AddSymbol("example.com/reflectsplit.mapassign0")

	// 1. MapIndex pattern (Subcase 5b): key allocated in b0, fast path only loads
	//    key, slow path suspends in assignTo -> overwrites key -> takes &key.ptr ->
	//    passes to PolicyNoEscape mapaccess -> merges at bJoin which loads key.flag.
	sigMI := p.AddFuncType([]goir.TypeID{boolT, valT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbMI := p.NewFuncBuilder("example.com/reflectsplit.MapIndexLike", sigMI)
	b0 := fbMI.NewBlock()
	bFast := fbMI.NewBlock()
	bSlow := fbMI.NewBlock()
	bAddr := fbMI.NewBlock()
	bIndir := fbMI.NewBlock()
	bCall := fbMI.NewBlock()
	bJoin := fbMI.NewBlock()

	kAlloc, m1 := b0.AddMemOp(goir.OpAlloc, fbMI.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, kAlloc[0].ID(), fbMI.Param(1))
	b0.Set(goir.If(fbMI.Param(0), bFast.BlockID(), bSlow.BlockID()))

	fastLd := bFast.AddOp(goir.OpLoad, valT, m2.ID(), 0, 0, 0, kAlloc[0].ID())
	fastPtr := bFast.AddOp(goir.OpSelectN, uptr, ssa.NoValue, 1, 0, 0, fastLd.ID())
	_, mFast := bFast.AddCall(m2.ID(), symMapAccess, []goir.TypeID{uptr}, fastPtr.ID())
	bFast.Set(goir.Plain(bJoin.BlockID()))

	slowLd := bSlow.AddOp(goir.OpLoad, valT, m2.ID(), 0, 0, 0, kAlloc[0].ID())
	assigned, mA := bSlow.AddCall(m2.ID(), symAssign, []goir.TypeID{valT}, slowLd.ID())
	_, mStore := bSlow.AddMemOp(goir.OpStore, mA.ID(), 0, 0, 0, nil, kAlloc[0].ID(), assigned[0].ID())
	c0 := bSlow.AddConstInt(i64, 0)
	fl := bSlow.AddOp(goir.OpSelectN, i64, ssa.NoValue, 2, 0, 0, assigned[0].ID())
	isIndir := bSlow.AddOp(goir.OpCmpNE, boolT, ssa.NoValue, 0, 0, 0, fl.ID(), c0.ID())
	bSlow.Set(goir.If(isIndir.ID(), bIndir.BlockID(), bAddr.BlockID()))

	fAddr := bAddr.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, kAlloc[0].ID())
	kAddrU := bAddr.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, fAddr.ID())
	bAddr.Set(goir.Plain(bCall.BlockID()))

	indLd := bIndir.AddOp(goir.OpLoad, valT, mStore.ID(), 0, 0, 0, kAlloc[0].ID())
	kIndU := bIndir.AddOp(goir.OpSelectN, uptr, ssa.NoValue, 1, 0, 0, indLd.ID())
	bIndir.Set(goir.Plain(bCall.BlockID()))

	kPhi := bCall.AddPhi(uptr, kAddrU.ID(), kIndU.ID())
	_, mSlow := bCall.AddCall(mStore.ID(), symMapAccess, []goir.TypeID{uptr}, kPhi.ID())
	bCall.Set(goir.Plain(bJoin.BlockID()))

	mJoin := bJoin.AddPhi(p.MemType(), mFast.ID(), mSlow.ID())
	joinLd := bJoin.AddOp(goir.OpLoad, valT, mJoin.ID(), 0, 0, 0, kAlloc[0].ID())
	joinFl := bJoin.AddOp(goir.OpSelectN, i64, ssa.NoValue, 2, 0, 0, joinLd.ID())
	bJoin.Set(goir.Ret(joinFl.ID()))
	_ = p.AddFunc(fbMI)

	// 2. SetMapIndex pattern (Subcase 5a, 2 simultaneous entry allocs):
	//    key & elem allocated in b0; fast path suspends only before elem store;
	//    slow path takes &key.ptr across elem's suspending assignTo!
	sigSMI := p.AddFuncType([]goir.TypeID{boolT, valT, valT}, nil, directive.CallConvGo, false)
	fbSMI := p.NewFuncBuilder("example.com/reflectsplit.SetMapIndexLike", sigSMI)
	sb0 := fbSMI.NewBlock()
	sbFast := fbSMI.NewBlock()
	sbSlow := fbSMI.NewBlock()

	skAl, sm1 := sb0.AddMemOp(goir.OpAlloc, fbSMI.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, sm2 := sb0.AddMemOp(goir.OpStore, sm1.ID(), 0, 0, 0, nil, skAl[0].ID(), fbSMI.Param(1))
	seAl, sm3 := sb0.AddMemOp(goir.OpAlloc, sm2.ID(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, sm4 := sb0.AddMemOp(goir.OpStore, sm3.ID(), 0, 0, 0, nil, seAl[0].ID(), fbSMI.Param(2))
	sb0.Set(goir.If(fbSMI.Param(0), sbFast.BlockID(), sbSlow.BlockID()))

	// Fast path: key is only loaded; elem suspends in assignTo, then overwrites + &elem.ptr -> mapassign0.
	fkLd := sbFast.AddOp(goir.OpLoad, valT, sm4.ID(), 0, 0, 0, skAl[0].ID())
	fkPtr := sbFast.AddOp(goir.OpSelectN, uptr, ssa.NoValue, 1, 0, 0, fkLd.ID())
	feLd := sbFast.AddOp(goir.OpLoad, valT, sm4.ID(), 0, 0, 0, seAl[0].ID())
	feAs, smf1 := sbFast.AddCall(sm4.ID(), symAssign, []goir.TypeID{valT}, feLd.ID())
	_, smf2 := sbFast.AddMemOp(goir.OpStore, smf1.ID(), 0, 0, 0, nil, seAl[0].ID(), feAs[0].ID())
	feAddr := sbFast.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, seAl[0].ID())
	feU := sbFast.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, feAddr.ID())
	_, _ = sbFast.AddCall(smf2.ID(), symMapAssign, nil, fkPtr.ID(), feU.ID())
	sbFast.Set(goir.Ret())

	// Slow path: key suspends -> store -> &key.ptr -> elem suspends (key.ptr crosses!) -> store -> &elem.ptr -> mapassign0.
	skLd := sbSlow.AddOp(goir.OpLoad, valT, sm4.ID(), 0, 0, 0, skAl[0].ID())
	skAs, sms1 := sbSlow.AddCall(sm4.ID(), symAssign, []goir.TypeID{valT}, skLd.ID())
	_, sms2 := sbSlow.AddMemOp(goir.OpStore, sms1.ID(), 0, 0, 0, nil, skAl[0].ID(), skAs[0].ID())
	skAddr := sbSlow.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, skAl[0].ID())
	skU := sbSlow.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, skAddr.ID())
	seLd := sbSlow.AddOp(goir.OpLoad, valT, sms2.ID(), 0, 0, 0, seAl[0].ID())
	seAs, sms3 := sbSlow.AddCall(sms2.ID(), symAssign, []goir.TypeID{valT}, seLd.ID())
	_, sms4 := sbSlow.AddMemOp(goir.OpStore, sms3.ID(), 0, 0, 0, nil, seAl[0].ID(), seAs[0].ID())
	seAddr := sbSlow.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, seAl[0].ID())
	seU := sbSlow.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, seAddr.ID())
	_, _ = sbSlow.AddCall(sms4.ID(), symMapAssign, nil, skU.ID(), seU.ID())
	sbSlow.Set(goir.Ret())
	_ = p.AddFunc(fbSMI)

	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/reflectsplit",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/reflectsplit.assignTo", LocalSuspend: true},
			{Sym: "example.com/reflectsplit.MapIndexLike", DirectCalls: []string{"example.com/reflectsplit.assignTo"}},
			{Sym: "example.com/reflectsplit.SetMapIndexLike", DirectCalls: []string{"example.com/reflectsplit.assignTo"}},
			{Sym: "example.com/reflectsplit.mapaccess", Escape: goir.LocalEscape{NoEscapeParamMask: 0}},
			{Sym: "example.com/reflectsplit.mapassign0", Escape: goir.LocalEscape{NoEscapeParamMask: 0}},
		},
	}}, [32]byte{2})

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}

	// Verify MapIndexLike: 0 allocs in b0, 1 stack OpAlloc in slow path, 0 OpHeapAlloc anywhere.
	fnMI := work.Func("example.com/reflectsplit.MapIndexLike")
	if b0S, b0H := countAllocOpsInBlock(fnMI, 0); b0S != 0 || b0H != 0 {
		t.Fatalf("MapIndexLike b0 should have 0 allocs, got stack=%d heap=%d:\n%s", b0S, b0H, fnMI.String())
	}
	if allS, allH := countAllAllocOps(fnMI); allS != 1 || allH != 0 {
		t.Fatalf("MapIndexLike should have 1 post-suspend stack OpAlloc and 0 heap allocs, got stack=%d heap=%d:\n%s", allS, allH, fnMI.String())
	}

	// Verify SetMapIndexLike: 0 allocs in b0, 2 stack OpAllocs (fast elem + slow elem),
	// and exactly 1 cold OpHeapAlloc (slow key whose &key.ptr crosses elem.assignTo).
	fnSMI := work.Func("example.com/reflectsplit.SetMapIndexLike")
	if b0S, b0H := countAllocOpsInBlock(fnSMI, 0); b0S != 0 || b0H != 0 {
		t.Fatalf("SetMapIndexLike b0 should have 0 allocs, got stack=%d heap=%d:\n%s", b0S, b0H, fnSMI.String())
	}
	if allS, allH := countAllAllocOps(fnSMI); allS != 2 || allH != 1 {
		t.Fatalf("SetMapIndexLike want stack=2 heap=1, got stack=%d heap=%d:\n%s", allS, allH, fnSMI.String())
	}
}

func TestColdEntryAllocSplitMode2LoopInitZeroAndSoundnessRejects(t *testing.T) {
	p := goir.NewPackage("example.com/splitsound", 8, 8)
	valT, ptrValT, uptr, ptrUptr, i64 := buildReflectValueStruct(p)
	boolT := p.AddBasicType(goir.TypeBool)
	strT := p.AddBasicType(goir.TypeString)
	ptrUptrGlobal := p.AddPointerType(uptr)
	ptrPtrValT := p.AddPointerType(ptrValT)

	sigSusp := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/splitsound.suspendLeaf", sigSusp)
	symSusp := p.AddSymbol("example.com/splitsound.suspendLeaf")

	sigNoEsc := p.AddFuncType([]goir.TypeID{uptr}, nil, directive.CallConvGo, false)
	fbNoEsc := p.NewFuncBuilder("example.com/splitsound.noEsc", sigNoEsc)
	fbNoEsc.SetPolicy(goir.PolicyNoEscape)
	_ = p.AddFunc(fbNoEsc)
	symNoEsc := p.AddSymbol("example.com/splitsound.noEsc")

	p.NewFunc("example.com/splitsound.escCall", sigNoEsc)
	symEsc := p.AddSymbol("example.com/splitsound.escCall")

	sigAbiNE := p.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{uptr}, directive.CallConvGo, false)
	p.NewFunc("internal/abi.NoEscape", sigAbiNE)
	symAbiNE := p.AddSymbol("internal/abi.NoEscape")

	symGlobalUptr := p.AddSymbol("example.com/splitsound.gUptr")
	p.AddGlobal(goir.Global{Sym: "example.com/splitsound.gUptr", TypeID: uptr})

	// 1. Mode-2 (!isWrite) with needInitZero, SSA loop Phi + back-edge, and BlockSwitch.
	sigMode2 := p.AddFuncType([]goir.TypeID{i64, valT, strT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbM2 := p.NewFuncBuilder("example.com/splitsound.Mode2LoopAndSwitch", sigMode2)
	b0 := fbM2.NewBlock()
	bHead := fbM2.NewBlock()
	bLoop := fbM2.NewBlock()
	bSw := fbM2.NewBlock()
	bCase0 := fbM2.NewBlock()
	bCase1 := fbM2.NewBlock()
	bCase2 := fbM2.NewBlock()
	bJoin := fbM2.NewBlock()

	// Allocate in b0 without initial store -> needInitZero=true; also exercise ConstNil/ConstString/Undef.
	al, m1 := b0.AddMemOp(goir.OpAlloc, fbM2.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)
	_ = b0.AddConstNil(uptr)
	_ = b0.AddConstString(strT, "tag")
	_ = b0.AddUndef(i64)
	b0.Set(goir.Plain(bHead.BlockID()))

	iPhi := bHead.AddPhi(i64, c0.ID())
	mPhi := bHead.AddPhi(p.MemType(), m1.ID())
	cond := bHead.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), fbM2.Param(0))
	bHead.Set(goir.If(cond.ID(), bLoop.BlockID(), bSw.BlockID()))

	_, ml1 := bLoop.AddMemOp(goir.OpMemZero, mPhi.ID(), 0, 0, 0, nil, al[0].ID())
	iNext := bLoop.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
	bLoop.Set(goir.Plain(bHead.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: mPhi.ID(), Value: ml1.ID()},
	))

	bSw.Set(goir.Switch(fbM2.Param(0), bCase1.BlockID(),
		goir.SwitchCase{Value: 1, Target: bCase0.BlockID()},
		goir.SwitchCase{Value: 2, Target: bCase2.BlockID()},
	))

	// Case 0: Mode-2 post-suspend noEsc call + exit back to bJoin (Subcase 5b).
	_, ms1 := bCase0.AddCall(mPhi.ID(), symSusp, nil)
	fAddr := bCase0.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, al[0].ID())
	cPtr := bCase0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, fAddr.ID())
	_, ms2 := bCase0.AddCall(ms1.ID(), symNoEsc, nil, cPtr.ID())
	bCase0.Set(goir.Plain(bJoin.BlockID()))

	// Case 2: pure SSA path joining bJoin alongside Case 0.
	bCase2.Set(goir.Plain(bJoin.BlockID()))

	// Case 1: Mode-2 terminal block (Subcase 5a, escaping call, Ret).
	fAddr1 := bCase1.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, al[0].ID())
	cPtr1 := bCase1.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, fAddr1.ID())
	_, _ = bCase1.AddCall(mPhi.ID(), symEsc, nil, cPtr1.ID())
	bCase1.Set(goir.Ret(c0.ID()))

	mJoin := bJoin.AddPhi(p.MemType(), ms2.ID(), mPhi.ID())
	jLd := bJoin.AddOp(goir.OpLoad, valT, mJoin.ID(), 0, 0, 0, al[0].ID())
	jFl := bJoin.AddOp(goir.OpSelectN, i64, ssa.NoValue, 2, 0, 0, jLd.ID())
	bJoin.Set(goir.Ret(jFl.ID()))
	_ = p.AddFunc(fbM2)

	// 2. Negative soundness: Subcase 5b region escapes &x.ptr to global AND exits to bJoin reading x.
	//    MUST REJECT splitting so x stays OpHeapAlloc in b0!
	sigRej := p.AddFuncType([]goir.TypeID{boolT, valT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbRejEsc := p.NewFuncBuilder("example.com/splitsound.RejectSubcase5bGlobalEscape", sigRej)
	rb0 := fbRejEsc.NewBlock()
	rbCold := fbRejEsc.NewBlock()
	rbJoin := fbRejEsc.NewBlock()
	ral, rm1 := rb0.AddMemOp(goir.OpAlloc, fbRejEsc.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, rm2 := rb0.AddMemOp(goir.OpStore, rm1.ID(), 0, 0, 0, nil, ral[0].ID(), fbRejEsc.Param(1))
	rb0.Set(goir.If(fbRejEsc.Param(0), rbCold.BlockID(), rbJoin.BlockID()))
	_, rm3 := rbCold.AddMemOp(goir.OpStore, rm2.ID(), 0, 0, 0, nil, ral[0].ID(), fbRejEsc.Param(1))
	rf := rbCold.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, ral[0].ID())
	rc := rbCold.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, rf.ID())
	rg := rbCold.AddOp(goir.OpGlobalAddr, ptrUptrGlobal, ssa.NoValue, 0, symGlobalUptr, 0)
	_, rm4 := rbCold.AddMemOp(goir.OpStore, rm3.ID(), 0, 0, 0, nil, rg.ID(), rc.ID())
	rbCold.Set(goir.Plain(rbJoin.BlockID()))
	rmJoin := rbJoin.AddPhi(p.MemType(), rm2.ID(), rm4.ID())
	rLd := rbJoin.AddOp(goir.OpLoad, valT, rmJoin.ID(), 0, 0, 0, ral[0].ID())
	rFl := rbJoin.AddOp(goir.OpSelectN, i64, ssa.NoValue, 2, 0, 0, rLd.ID())
	rbJoin.Set(goir.Ret(rFl.ID()))
	_ = p.AddFunc(fbRejEsc)

	// 3. Negative soundness: Subcase 5b passes &x.ptr to internal/abi.NoEscape (aliases return!).
	fbRejAbi := p.NewFuncBuilder("example.com/splitsound.RejectSubcase5bAbiNoEscape", sigRej)
	ab0 := fbRejAbi.NewBlock()
	abCold := fbRejAbi.NewBlock()
	abJoin := fbRejAbi.NewBlock()
	aal, am1 := ab0.AddMemOp(goir.OpAlloc, fbRejAbi.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, am2 := ab0.AddMemOp(goir.OpStore, am1.ID(), 0, 0, 0, nil, aal[0].ID(), fbRejAbi.Param(1))
	ab0.Set(goir.If(fbRejAbi.Param(0), abCold.BlockID(), abJoin.BlockID()))
	_, am3 := abCold.AddCall(am2.ID(), symSusp, nil)
	_, am4 := abCold.AddMemOp(goir.OpStore, am3.ID(), 0, 0, 0, nil, aal[0].ID(), fbRejAbi.Param(1))
	af := abCold.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, aal[0].ID())
	ac := abCold.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, af.ID())
	_, am5 := abCold.AddCall(am4.ID(), symAbiNE, []goir.TypeID{uptr}, ac.ID())
	abCold.Set(goir.Plain(abJoin.BlockID()))
	amJoin := abJoin.AddPhi(p.MemType(), am2.ID(), am5.ID())
	aLd := abJoin.AddOp(goir.OpLoad, valT, amJoin.ID(), 0, 0, 0, aal[0].ID())
	aFl := abJoin.AddOp(goir.OpSelectN, i64, ssa.NoValue, 2, 0, 0, aLd.ID())
	abJoin.Set(goir.Ret(aFl.ID()))
	_ = p.AddFunc(fbRejAbi)

	// 4. Negative soundness: Named ResultSlot MUST stay in b0 (never split).
	sigRes := p.AddFuncType([]goir.TypeID{boolT, valT}, []goir.TypeID{valT}, directive.CallConvGo, false)
	fbRes := p.NewFuncBuilder("example.com/splitsound.RejectNamedResultSlot", sigRes)
	nb0 := fbRes.NewBlock()
	nbCold := fbRes.NewBlock()
	nbFast := fbRes.NewBlock()
	nal, nm1 := nb0.AddMemOp(goir.OpAlloc, fbRes.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	fbRes.SetResultSlots([]ssa.ValueID{nal[0].ID()})
	_, nm2 := nb0.AddMemOp(goir.OpStore, nm1.ID(), 0, 0, 0, nil, nal[0].ID(), fbRes.Param(1))
	nb0.Set(goir.If(fbRes.Param(0), nbCold.BlockID(), nbFast.BlockID()))
	_, nm3 := nbCold.AddMemOp(goir.OpStore, nm2.ID(), 0, 0, 0, nil, nal[0].ID(), fbRes.Param(1))
	nf := nbCold.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, nal[0].ID())
	nc := nbCold.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, nf.ID())
	_, nm4 := nbCold.AddCall(nm3.ID(), symEsc, nil, nc.ID())
	nLdC := nbCold.AddOp(goir.OpLoad, valT, nm4.ID(), 0, 0, 0, nal[0].ID())
	nbCold.Set(goir.Ret(nLdC.ID()))
	nLdF := nbFast.AddOp(goir.OpLoad, valT, nm2.ID(), 0, 0, 0, nal[0].ID())
	nbFast.Set(goir.Ret(nLdF.ID()))
	_ = p.AddFunc(fbRes)

	// 5. Negative soundness: Cross-plan store of another split pointer & OpPhi inside region.
	fbCross := p.NewFuncBuilder("example.com/splitsound.CrossPlanAndPhiInRegion", p.AddFuncType([]goir.TypeID{boolT, valT, ptrValT}, nil, directive.CallConvGo, false))
	cb0 := fbCross.NewBlock()
	cbCold := fbCross.NewBlock()
	cbSubA := fbCross.NewBlock()
	cbSubB := fbCross.NewBlock()
	cbMerge := fbCross.NewBlock()
	cbFast := fbCross.NewBlock()

	ca1, cm1 := cb0.AddMemOp(goir.OpAlloc, fbCross.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, cm2 := cb0.AddMemOp(goir.OpStore, cm1.ID(), 0, 0, 0, nil, ca1[0].ID(), fbCross.Param(1))
	ca2, cm3 := cb0.AddMemOp(goir.OpAlloc, cm2.ID(), 0, 0, ptrValT, []goir.TypeID{ptrPtrValT})
	_, cm4 := cb0.AddMemOp(goir.OpStore, cm3.ID(), 0, 0, 0, nil, ca2[0].ID(), fbCross.Param(2))
	cb0.Set(goir.If(fbCross.Param(0), cbCold.BlockID(), cbFast.BlockID()))

	_, cm5 := cbCold.AddMemOp(goir.OpStore, cm4.ID(), 0, 0, 0, nil, ca1[0].ID(), fbCross.Param(1))
	_, cm6 := cbCold.AddMemOp(goir.OpStore, cm5.ID(), 0, 0, 0, nil, ca2[0].ID(), ca1[0].ID())
	cbCold.Set(goir.If(fbCross.Param(0), cbSubA.BlockID(), cbSubB.BlockID()))
	cbSubA.Set(goir.Plain(cbMerge.BlockID()))
	cbSubB.Set(goir.Plain(cbMerge.BlockID()))
	pPhi := cbMerge.AddPhi(ptrValT, ca1[0].ID(), fbCross.Param(2))
	pPhiU := cbMerge.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, pPhi.ID())
	_, cm7 := cbMerge.AddCall(cm6.ID(), symEsc, nil, pPhiU.ID())
	ca2U := cbMerge.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, ca2[0].ID())
	_, _ = cbMerge.AddCall(cm7.ID(), symEsc, nil, ca2U.ID())
	cbMerge.Set(goir.Ret())
	cbFast.Set(goir.Ret())
	_ = p.AddFunc(fbCross)

	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/splitsound",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/splitsound.suspendLeaf", LocalSuspend: true},
			{Sym: "example.com/splitsound.noEsc", Escape: goir.LocalEscape{NoEscapeParamMask: 0}},
			{Sym: "example.com/splitsound.escCall", Escape: goir.LocalEscape{NoEscapeParamMask: 0}},
			{Sym: "example.com/splitsound.Mode2LoopAndSwitch", DirectCalls: []string{"example.com/splitsound.suspendLeaf", "example.com/splitsound.noEsc", "example.com/splitsound.escCall"}},
			{Sym: "example.com/splitsound.RejectSubcase5bAbiNoEscape", DirectCalls: []string{"example.com/splitsound.suspendLeaf"}},
		},
	}}, [32]byte{3})

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}

	// Mode2LoopAndSwitch: b0 has 0 allocs; Case0 has stack OpAlloc; Case1 has heap OpHeapAlloc.
	fnM2 := work.Func("example.com/splitsound.Mode2LoopAndSwitch")
	if b0S, b0H := countAllocOpsInBlock(fnM2, 0); b0S != 0 || b0H != 0 {
		t.Fatalf("Mode2LoopAndSwitch b0 want 0 allocs, got stack=%d heap=%d:\n%s", b0S, b0H, fnM2.String())
	}
	if allS, allH := countAllAllocOps(fnM2); allS != 1 || allH != 1 {
		t.Fatalf("Mode2LoopAndSwitch want stack=1 heap=1, got stack=%d heap=%d:\n%s", allS, allH, fnM2.String())
	}

	// Negative 2 & 3 & 4: MUST stay in b0 as OpHeapAlloc.
	for _, sym := range []string{
		"example.com/splitsound.RejectSubcase5bGlobalEscape",
		"example.com/splitsound.RejectSubcase5bAbiNoEscape",
		"example.com/splitsound.RejectNamedResultSlot",
	} {
		fn := work.Func(sym)
		if b0S, b0H := countAllocOpsInBlock(fn, 0); b0S != 0 || b0H != 1 {
			t.Fatalf("%s must keep 1 OpHeapAlloc in b0, got stack=%d heap=%d:\n%s", sym, b0S, b0H, fn.String())
		}
	}

	// CrossPlanAndPhiInRegion: first alloc splits cleanly off b0 (resolving pPhi inside region),
	// while conflicting second alloc stays safely in b0 without breaking SSA.
	fnCross := work.Func("example.com/splitsound.CrossPlanAndPhiInRegion")
	if b0S, b0H := countAllocOpsInBlock(fnCross, 0); b0S != 0 || b0H != 1 {
		t.Fatalf("CrossPlanAndPhiInRegion want 1 remaining OpHeapAlloc in b0, got stack=%d heap=%d:\n%s", b0S, b0H, fnCross.String())
	}
}
