package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestEscapeStackMapCapsSuspendLoopAndZeroIfaceBox(t *testing.T) {
	p := goir.NewPackage("example.com/smapesc", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	u8 := p.AddBasicType(goir.TypeUint8)
	boolT := p.AddBasicType(goir.TypeBool)
	strT := p.AddBasicType(goir.TypeString)
	uptr := p.AddBasicType(goir.TypeUnsafePtr)
	ptrI64 := p.AddPointerType(i64)
	anyT := p.AddInterfaceType("", nil)
	emptyT := p.AddStructType("", nil)

	mapIntInt := p.AddMapType(i64, i64)
	mapStrPtr := p.AddMapType(strT, ptrI64)
	mapSet := p.AddMapType(i64, emptyT)
	mapZeroZero := p.AddMapType(emptyT, emptyT)
	arr128 := p.AddArrayType(u8, 128)
	arr256 := p.AddArrayType(u8, 256)
	mapOver2K := p.AddMapType(arr128, arr128) // 48 + 8 + 8*256 = 2104B > 2048B cap
	mapIndirect := p.AddMapType(i64, arr256)  // elem > 128B (indirect) -> heap

	// 1. Placement & cap matrix (non-escaping small, 0-arg small, ptr-bearing small,
	//    escaped return, hint>8, oversized >2048B group, indirect >128B elem, zero-sized iface box).
	sig1 := p.AddFuncType([]goir.TypeID{i64, ptrI64}, []goir.TypeID{mapIntInt}, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/smapesc.MapCaps", sig1)
	b0 := fb1.NewBlock()
	m := fb1.InitMem()
	c8 := b0.AddConstInt(i64, 8)
	c9 := b0.AddConstInt(i64, 9)

	// 0-arg make(map[int64]int64) -> FlagStackMap | FlagNoScan
	mZeroArg, m1 := b0.AddMemOp(goir.OpMapMake, m, 0, 0, mapIntInt, []goir.TypeID{mapIntInt})
	mZeroArgID := mZeroArg[0].ArgID(0)
	// hint==8 make(map[string]*int64, 8) -> FlagStackMap (no FlagNoScan)
	mPtrSmall, m2 := b0.AddMemOp(goir.OpMapMake, m1.ID(), 0, 0, mapStrPtr, []goir.TypeID{mapStrPtr}, c8.ID())
	mPtrSmallID := mPtrSmall[0].ArgID(0)
	// hint==9 -> NO FlagStackMap
	mHint9, m3 := b0.AddMemOp(goir.OpMapMake, m2.ID(), 0, 0, mapIntInt, []goir.TypeID{mapIntInt}, c9.ID())
	mHint9ID := mHint9[0].ArgID(0)
	// Dynamic hint -> NO FlagStackMap
	mDynHint, m4 := b0.AddMemOp(goir.OpMapMake, m3.ID(), 0, 0, mapIntInt, []goir.TypeID{mapIntInt}, fb1.Param(0))
	mDynHintID := mDynHint[0].ArgID(0)
	// Oversized group >2048B -> NO FlagStackMap
	mOver2K, m5 := b0.AddMemOp(goir.OpMapMake, m4.ID(), 0, 0, mapOver2K, []goir.TypeID{mapOver2K})
	mOver2KID := mOver2K[0].ArgID(0)
	// Indirect elem (>128B) -> NO FlagStackMap
	mIndirect, m6 := b0.AddMemOp(goir.OpMapMake, m5.ID(), 0, 0, mapIndirect, []goir.TypeID{mapIndirect})
	mIndirectID := mIndirect[0].ArgID(0)
	// Escaping returned map -> NO FlagStackMap
	mEscaped, m7 := b0.AddMemOp(goir.OpMapMake, m6.ID(), 0, 0, mapIntInt, []goir.TypeID{mapIntInt})
	mEscapedID := mEscaped[0].ArgID(0)
	// Zero-sized value set map[int64]struct{} and zero-sized key+val map[struct{}]struct{} -> FlagStackMap | FlagNoScan
	mSet, m7a := b0.AddMemOp(goir.OpMapMake, m7.ID(), 0, 0, mapSet, []goir.TypeID{mapSet})
	mSetID := mSet[0].ArgID(0)
	mZZ, m7b := b0.AddMemOp(goir.OpMapMake, m7a.ID(), 0, 0, mapZeroZero, []goir.TypeID{mapZeroZero})
	mZZID := mZZ[0].ArgID(0)
	// Zero-sized OpMakeIface (non-escaping) -> FlagNoScan, NO FlagDStack (uses static gcZeroBase)
	zVal := b0.AddOp(goir.OpConstZero, emptyT, ssa.NoValue, 0, 0, 0)
	zBox, _ := b0.AddMemOp(goir.OpMakeIface, m7b.ID(), 0, 0, emptyT, []goir.TypeID{anyT}, zVal.ID())
	zBoxID := zBox[0].ArgID(0)
	b0.Set(goir.Ret(mEscaped[0].ID()))
	p.AddFunc(fb1)

	// 2. Map live across coroutine suspend via 1-arg OpMapIterInit -> MUST NOT get FlagStackMap!
	sigSusp := p.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbSusp := p.NewFuncBuilder("example.com/smapesc.MapIterCrossSuspend", sigSusp)
	sb0 := fbSusp.NewBlock()
	smMap, sm1 := sb0.AddMemOp(goir.OpMapMake, fbSusp.InitMem(), 0, 0, mapIntInt, []goir.TypeID{mapIntInt})
	smMapID := smMap[0].ArgID(0)
	itRes, sm2 := sb0.AddMemOp(goir.OpMapIterInit, sm1.ID(), 0, 0, mapIntInt, []goir.TypeID{uptr}, smMap[0].ID())
	recvRes, sm3 := sb0.AddMemOp(goir.OpChanRecv, sm2.ID(), 0, 0, 0, []goir.TypeID{i64}, fbSusp.Param(0))
	_, _ = sb0.AddMemOp(goir.OpMapIterNext, sm3.ID(), 0, 0, 0, []goir.TypeID{boolT, i64, i64}, itRes[0].ID())
	sb0.Set(goir.Ret(recvRes[0].ID()))
	p.AddFunc(fbSusp)

	// 3. Loop-local map (reused cleanly per iteration) -> FlagStackMap,
	//    while loop-carried map (flowing into header Phi) -> NO FlagStackMap.
	sigLoop := p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
	fbLoop := p.NewFuncBuilder("example.com/smapesc.MapLoop", sigLoop)
	lb0 := fbLoop.NewBlock()
	lbHead := fbLoop.NewBlock()
	lbBody := fbLoop.NewBlock()
	lbExit := fbLoop.NewBlock()
	lc0 := lb0.AddConstInt(i64, 0)
	lc1 := lb0.AddConstInt(i64, 1)
	nilMap := lb0.AddConstNil(mapIntInt)
	lb0.Set(goir.Plain(lbHead.BlockID()))

	iPhi := lbHead.AddPhi(i64, lc0.ID())
	mPhi := lbHead.AddPhi(mapIntInt, nilMap.ID())
	memPhi := lbHead.AddPhi(p.MemType(), fbLoop.InitMem())
	lCond := lbHead.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), fbLoop.Param(0))
	lbHead.Set(goir.If(lCond.ID(), lbBody.BlockID(), lbExit.BlockID()))

	mLocal, lm1 := lbBody.AddMemOp(goir.OpMapMake, memPhi.ID(), 0, 0, mapIntInt, []goir.TypeID{mapIntInt})
	mLocalID := mLocal[0].ArgID(0)
	mCarried, lm2 := lbBody.AddMemOp(goir.OpMapMake, lm1.ID(), 0, 0, mapIntInt, []goir.TypeID{mapIntInt})
	mCarriedID := mCarried[0].ArgID(0)
	iNext := lbBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), lc1.ID())
	lbBody.Set(goir.Plain(lbHead.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: mPhi.ID(), Value: mCarried[0].ID()},
		goir.PhiIncoming{Phi: memPhi.ID(), Value: lm2.ID()},
	))
	lbExit.Set(goir.Ret())
	p.AddFunc(fbLoop)

	p.Freeze()
	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: p.PkgPath(),
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/smapesc.MapCaps", IsRoot: true},
			{Sym: "example.com/smapesc.MapIterCrossSuspend", IsRoot: true, LocalSuspend: true},
			{Sym: "example.com/smapesc.MapLoop", IsRoot: true},
		},
	}}, ipa.PlanOptions{EntryID: p.PkgPath()})

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	fnCaps := work.Func("example.com/smapesc.MapCaps")
	if !fnCaps.Value(mZeroArgID).HasFlag(goir.FlagStackMap) || !fnCaps.Value(mZeroArgID).IsNoScan() {
		t.Fatalf("0-arg small map want FlagStackMap|FlagNoScan, got %#x", fnCaps.Value(mZeroArgID).Flags())
	}
	if !fnCaps.Value(mPtrSmallID).HasFlag(goir.FlagStackMap) || fnCaps.Value(mPtrSmallID).IsNoScan() {
		t.Fatalf("hint=8 ptr-bearing small map want FlagStackMap (without FlagNoScan), got %#x", fnCaps.Value(mPtrSmallID).Flags())
	}
	for _, tc := range []struct {
		name string
		id   ssa.ValueID
	}{
		{"hint=9", mHint9ID},
		{"dynamic hint", mDynHintID},
		{"oversized >2048B group", mOver2KID},
		{"indirect >128B elem", mIndirectID},
		{"escaped return", mEscapedID},
	} {
		if fnCaps.Value(tc.id).HasFlag(goir.FlagStackMap) {
			t.Fatalf("%s must NOT set FlagStackMap, got %#x", tc.name, fnCaps.Value(tc.id).Flags())
		}
	}
	if !fnCaps.Value(mSetID).HasFlag(goir.FlagStackMap) || !fnCaps.Value(mSetID).IsNoScan() {
		t.Fatalf("map[int64]struct{} want FlagStackMap|FlagNoScan, got %#x", fnCaps.Value(mSetID).Flags())
	}
	if !fnCaps.Value(mZZID).HasFlag(goir.FlagStackMap) || !fnCaps.Value(mZZID).IsNoScan() {
		t.Fatalf("map[struct{}]struct{} want FlagStackMap|FlagNoScan, got %#x", fnCaps.Value(mZZID).Flags())
	}
	if !fnCaps.Value(zBoxID).IsNoScan() || fnCaps.Value(zBoxID).UsesDStack() {
		t.Fatalf("zero-sized OpMakeIface want FlagNoScan without FlagDStack, got %#x", fnCaps.Value(zBoxID).Flags())
	}

	fnSusp := work.Func("example.com/smapesc.MapIterCrossSuspend")
	if fnSusp.Value(smMapID).HasFlag(goir.FlagStackMap) {
		t.Fatalf("map iterated across suspend site must NOT get FlagStackMap:\n%s", fnSusp.String())
	}

	fnLoop := work.Func("example.com/smapesc.MapLoop")
	if !fnLoop.Value(mLocalID).HasFlag(goir.FlagStackMap) {
		t.Fatalf("loop-local non-escaping map should get FlagStackMap, got %#x", fnLoop.Value(mLocalID).Flags())
	}
	if fnLoop.Value(mCarriedID).HasFlag(goir.FlagStackMap) {
		t.Fatalf("loop-carried map flowing into header Phi must NOT get FlagStackMap, got %#x", fnLoop.Value(mCarriedID).Flags())
	}
}
