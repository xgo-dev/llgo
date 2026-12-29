package inline_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestColdPanicBlockExcludedFromInlineCostAndInlines verifies that cold panic
// and multi-block panic-setup regions do not inflate ComputeCost or disqualify
// RawSummary.InlineCandidate, allowing small hot functions with defensive
// panic guards to inline both intra-package and cross-package.
func TestColdPanicBlockExcludedFromInlineCostAndInlines(t *testing.T) {
	lib := goir.NewPackage("example.com/checked", 8, 8)
	i64 := lib.AddBasicType(goir.TypeInt64)
	boolT := lib.AddBasicType(goir.TypeBool)
	anyT := lib.AddInterfaceType("", nil)

	fmtSig := lib.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{anyT}, directive.CallConvGo, false)
	lib.NewFunc("example.com/checked.formatErr", fmtSig)
	symFmt := lib.AddSymbol("example.com/checked.formatErr")

	fnSig := lib.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// CheckedAdd has a 2-block cold panic path with 50+ cold ops + formatting
	// call + OpPanic + BlockExit, and a tiny 2-op hot fast path.
	fb := lib.NewFuncBuilder("example.com/checked.CheckedAdd", fnSig)
	bEntry := fb.NewBlock()
	bColdA := fb.NewBlock()
	bColdB := fb.NewBlock()
	bFast := fb.NewBlock()
	m0 := fb.InitMem()
	argX := fb.Param(0)

	c0 := bEntry.AddConstInt(i64, 0)
	c1 := bEntry.AddConstInt(i64, 1)
	lt := bEntry.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, argX, c0.ID())
	bEntry.Set(goir.If(lt.ID(), bColdA.BlockID(), bFast.BlockID()))

	// Cold setup block A: dozens of arithmetic ops that would blow DefaultMaxCost
	// if charged to the hot path.
	coldAcc := argX
	for range 50 {
		coldAcc = bColdA.AddOp(goir.OpXor, i64, 0, 0, 0, 0, coldAcc, c1.ID()).ID()
	}
	bColdA.Set(goir.Plain(bColdB.BlockID()))

	// Cold terminal block B: format error + OpPanic + BlockExit.
	fmtRes, m1 := bColdB.AddCall(m0, symFmt, []goir.TypeID{anyT}, coldAcc)
	_, _ = bColdB.AddMemOp(goir.OpPanic, m1.ID(), 0, 0, 0, nil, fmtRes[0].ID())
	bColdB.Set(goir.Exit(fmtRes[0].ID()))

	// Fast path: return x + 1.
	sum := bFast.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, argX, c1.ID())
	bFast.Set(goir.Ret(sum.ID()))
	checkedAdd := lib.AddFunc(fb)

	// Intra-package caller.
	symChecked := lib.AddSymbol("example.com/checked.CheckedAdd")
	callerFB := lib.NewFuncBuilder("example.com/checked.LocalCaller", fnSig)
	cb := callerFB.NewBlock()
	res, _ := cb.AddCall(callerFB.InitMem(), symChecked, []goir.TypeID{i64}, callerFB.Param(0))
	cb.Set(goir.Ret(res[0].ID()))
	_ = lib.AddFunc(callerFB)
	lib.Freeze()

	cost := inline.ComputeCost(checkedAdd)
	if cost <= 0 || cost > 15 {
		t.Fatalf("ComputeCost(CheckedAdd) = %d, want in (0, 15] (cold panic blocks excluded)", cost)
	}

	rawSum := goir.ComputeSummary(lib)
	var checkedSum *goir.FuncSummary
	for i := range rawSum.Funcs {
		if rawSum.Funcs[i].Sym == "example.com/checked.CheckedAdd" {
			checkedSum = &rawSum.Funcs[i]
			break
		}
	}
	if checkedSum == nil || !checkedSum.InlineCandidate {
		t.Fatalf("expected CheckedAdd to be RawSummary.InlineCandidate, got %+v", checkedSum)
	}

	// Verify intra-package inlining.
	workLocal := lib.Derive()
	if err := inline.Run(workLocal, nil, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("intra-pkg inline.Run failed: %v", err)
	}
	if err := workLocal.Verify(); err != nil {
		t.Fatalf("intra-pkg work.Verify failed: %v", err)
	}
	if strings.Contains(workLocal.Func("example.com/checked.LocalCaller").String(), "example.com/checked.CheckedAdd") {
		t.Fatalf("expected CheckedAdd inlined into LocalCaller:\n%s", workLocal.Func("example.com/checked.LocalCaller").String())
	}

	// Verify cross-package inlining via IPA InlineCandidate.
	app := goir.NewPackage("example.com/app", 8, 8)
	appI64 := app.AddBasicType(goir.TypeInt64)
	appSig := app.AddFuncType([]goir.TypeID{appI64}, []goir.TypeID{appI64}, directive.CallConvGo, false)
	appSym := app.AddSymbol("example.com/checked.CheckedAdd")
	afb := app.NewFuncBuilder("example.com/app.CrossCaller", appSig)
	ab := afb.NewBlock()
	ares, _ := ab.AddCall(afb.InitMem(), appSym, []goir.TypeID{appI64}, afb.Param(0))
	ab.Set(goir.Ret(ares[0].ID()))
	_ = app.AddFunc(afb)
	app.Freeze()

	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{rawSum, goir.ComputeSummary(app)}, [32]byte{7})
	readLib := func(sym string) (goir.Func, bool) {
		f := lib.Func(sym)
		return f, f.Valid()
	}
	workApp := app.Derive()
	if err := inline.Run(workApp, facts, inline.Options{
		MaxCost:  inline.DefaultMaxCost,
		ReadBody: readLib,
	}); err != nil {
		t.Fatalf("cross-pkg inline.Run failed: %v", err)
	}
	if err := workApp.Verify(); err != nil {
		t.Fatalf("cross-pkg work.Verify failed: %v", err)
	}
	appDump := workApp.Func("example.com/app.CrossCaller").String()
	if strings.Contains(appDump, "example.com/checked.CheckedAdd") {
		t.Fatalf("expected CheckedAdd cross-pkg inlined into CrossCaller:\n%s", appDump)
	}
	if !strings.Contains(appDump, "Panic") {
		t.Fatalf("expected inlined CheckedAdd to preserve cold OpPanic path:\n%s", appDump)
	}
}

// TestColdPanicNegativeGates ensures cold-block exclusion never bypasses the
// inline budget for large hot functions, never inlines always-panicking
// functions or functions with disqualifiers inside cold blocks, and never
// treats infinite loops as cold panic blocks.
func TestColdPanicNegativeGates(t *testing.T) {
	p := goir.NewPackage("example.com/neg", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	anyT := p.AddInterfaceType("", nil)
	fnSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// 1. Huge hot body (120 hot ops) + tiny cold panic block MUST exceed budget.
	fbHuge := p.NewFuncBuilder("example.com/neg.HugeWithColdPanic", fnSig)
	hb0 := fbHuge.NewBlock()
	hbCold := fbHuge.NewBlock()
	hbHot := fbHuge.NewBlock()
	hx := fbHuge.Param(0)
	hc0 := hb0.AddConstInt(i64, 0)
	hc1 := hb0.AddConstInt(i64, 1)
	hlt := hb0.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, hx, hc0.ID())
	hb0.Set(goir.If(hlt.ID(), hbCold.BlockID(), hbHot.BlockID()))

	hZeroAny := hbCold.AddConstNil(anyT)
	_, _ = hbCold.AddMemOp(goir.OpPanic, fbHuge.InitMem(), 0, 0, 0, nil, hZeroAny.ID())
	hbCold.Set(goir.Exit(hZeroAny.ID()))

	hAcc := hx
	for range 120 {
		hAcc = hbHot.AddOp(goir.OpXor, i64, 0, 0, 0, 0, hAcc, hc1.ID()).ID()
	}
	hbHot.Set(goir.Ret(hAcc))
	fnHuge := p.AddFunc(fbHuge)

	// 2. Always-panicking function (entry block itself is a cold panic block)
	// MUST return negative cost and NOT be inlined.
	fbAlways := p.NewFuncBuilder("example.com/neg.AlwaysPanic", fnSig)
	ab0 := fbAlways.NewBlock()
	aZeroAny := ab0.AddConstNil(anyT)
	_, _ = ab0.AddMemOp(goir.OpPanic, fbAlways.InitMem(), 0, 0, 0, nil, aZeroAny.ID())
	ab0.Set(goir.Exit(aZeroAny.ID()))
	fnAlways := p.AddFunc(fbAlways)

	// 3. Cold panic block containing OpRecover MUST still disqualify inlining.
	fbRec := p.NewFuncBuilder("example.com/neg.ColdWithRecover", fnSig)
	rb0 := fbRec.NewBlock()
	rbCold := fbRec.NewBlock()
	rbFast := fbRec.NewBlock()
	rx := fbRec.Param(0)
	rc0 := rb0.AddConstInt(i64, 0)
	rlt := rb0.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, rx, rc0.ID())
	rb0.Set(goir.If(rlt.ID(), rbCold.BlockID(), rbFast.BlockID()))
	recRes, rm1 := rbCold.AddMemOp(goir.OpRecover, fbRec.InitMem(), 0, 0, 0, []goir.TypeID{anyT})
	_, _ = rbCold.AddMemOp(goir.OpPanic, rm1.ID(), 0, 0, 0, nil, recRes[0].ID())
	rbCold.Set(goir.Exit(recRes[0].ID()))
	rbFast.Set(goir.Ret(rx))
	fnRec := p.AddFunc(fbRec)

	// 4. Infinite loop block MUST NOT be misclassified as a cold panic block.
	fbInf := p.NewFuncBuilder("example.com/neg.InfiniteSpin", fnSig)
	ib0 := fbInf.NewBlock()
	ibSpin := fbInf.NewBlock()
	ibFast := fbInf.NewBlock()
	ix := fbInf.Param(0)
	ic0 := ib0.AddConstInt(i64, 0)
	ic1 := ib0.AddConstInt(i64, 1)
	ilt := ib0.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, ix, ic0.ID())
	ib0.Set(goir.If(ilt.ID(), ibSpin.BlockID(), ibFast.BlockID()))
	spinAcc := ix
	for range 100 {
		spinAcc = ibSpin.AddOp(goir.OpXor, i64, 0, 0, 0, 0, spinAcc, ic1.ID()).ID()
	}
	ibSpin.Set(goir.Plain(ibSpin.BlockID()))
	ibFast.Set(goir.Ret(ix))
	fnInf := p.AddFunc(fbInf)

	// 5. Loop-bearing slow-path helper (~68 hot ops + loop + cold fatal) MUST
	// incur the loop inline-cost penalty (> DefaultMaxCost) and stay out-of-line
	// so fast-path wrappers (like Mutex.Unlock) keep zero fast-path GC shadow pushes.
	fatalSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	p.NewFunc("internal/sync.fatal", fatalSig)
	symFatal := p.AddSymbol("internal/sync.fatal")
	fbSlowLoop := p.NewFuncBuilder("example.com/neg.SlowLoopWithColdFatal", fnSig)
	slb0 := fbSlowLoop.NewBlock()
	slbFatal := fbSlowLoop.NewBlock()
	slbLoop := fbSlowLoop.NewBlock()
	slbRet := fbSlowLoop.NewBlock()
	slx := fbSlowLoop.Param(0)
	slc0 := slb0.AddConstInt(i64, 0)
	slc1 := slb0.AddConstInt(i64, 1)
	slBad := slb0.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, slx, slc0.ID())
	slb0.Set(goir.If(slBad.ID(), slbFatal.BlockID(), slbLoop.BlockID()))
	_, _ = slbFatal.AddCall(fbSlowLoop.InitMem(), symFatal, nil)
	slbFatal.Set(goir.Unreachable())
	slPhi := slbLoop.AddPhi(i64, slx)
	slAcc := slPhi.ID()
	for range 64 {
		slAcc = slbLoop.AddOp(goir.OpXor, i64, 0, 0, 0, 0, slAcc, slc1.ID()).ID()
	}
	slCont := slbLoop.AddOp(goir.OpCmpNE, boolT, 0, 0, 0, 0, slAcc, slc0.ID())
	slbLoop.Set(goir.If(slCont.ID(), slbLoop.BlockID(), slbRet.BlockID()).WithEdgePhis(0, goir.PhiIncoming{Phi: slPhi.ID(), Value: slAcc}))
	slbRet.Set(goir.Ret(slAcc))
	fnSlowLoop := p.AddFunc(fbSlowLoop)

	// Callers (multiple calls so thin-wrapper budget does not apply).
	symHuge := p.AddSymbol("example.com/neg.HugeWithColdPanic")
	symAlways := p.AddSymbol("example.com/neg.AlwaysPanic")
	symRec := p.AddSymbol("example.com/neg.ColdWithRecover")
	symInf := p.AddSymbol("example.com/neg.InfiniteSpin")
	symSlowLoop := p.AddSymbol("example.com/neg.SlowLoopWithColdFatal")

	callerFB := p.NewFuncBuilder("example.com/neg.Caller", fnSig)
	cb := callerFB.NewBlock()
	cx := callerFB.Param(0)
	m := callerFB.InitMem()
	r1, m1 := cb.AddCall(m, symHuge, []goir.TypeID{i64}, cx)
	r2, m2 := cb.AddCall(m1.ID(), symAlways, []goir.TypeID{i64}, r1[0].ID())
	r3, m3 := cb.AddCall(m2.ID(), symRec, []goir.TypeID{i64}, r2[0].ID())
	r4, m4 := cb.AddCall(m3.ID(), symInf, []goir.TypeID{i64}, r3[0].ID())
	r5, _ := cb.AddCall(m4.ID(), symSlowLoop, []goir.TypeID{i64}, r4[0].ID())
	cb.Set(goir.Ret(r5[0].ID()))
	_ = p.AddFunc(callerFB)
	p.Freeze()

	if c := inline.ComputeCost(fnHuge); c <= inline.DefaultMaxCost {
		t.Fatalf("HugeWithColdPanic cost = %d, want > %d", c, inline.DefaultMaxCost)
	}
	if c := inline.ComputeCost(fnAlways); c >= 0 {
		t.Fatalf("AlwaysPanic cost = %d, want < 0", c)
	}
	if c := inline.ComputeCost(fnRec); c >= 0 {
		t.Fatalf("ColdWithRecover cost = %d, want < 0", c)
	}
	if c := inline.ComputeCost(fnInf); c <= inline.DefaultMaxCost {
		t.Fatalf("InfiniteSpin cost = %d, want > %d (infinite loop must not be marked cold)", c, inline.DefaultMaxCost)
	}
	if c := inline.ComputeCost(fnSlowLoop); c <= inline.DefaultMaxCost {
		t.Fatalf("SlowLoopWithColdFatal cost = %d, want > %d (loop penalty must prevent inlining slow loops)", c, inline.DefaultMaxCost)
	}

	work := p.Derive()
	if err := inline.Run(work, nil, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}
	dump := work.Func("example.com/neg.Caller").String()
	for _, sym := range []string{
		"example.com/neg.HugeWithColdPanic",
		"example.com/neg.AlwaysPanic",
		"example.com/neg.ColdWithRecover",
		"example.com/neg.InfiniteSpin",
		"example.com/neg.SlowLoopWithColdFatal",
	} {
		if !strings.Contains(dump, sym) {
			t.Fatalf("negative gate failed: %s must NOT be inlined:\n%s", sym, dump)
		}
	}
}

// TestSelectiveRuntimeHelperInliningAndGuards verifies selective cross-package
// inlining of audited runtime helpers:
//  1. Bodyless //go:linkname declarations (sync.runtime_procPin -> runtime.rtSyncProcPin)
//     inline cleanly after small intra-package wrappers (sync.PoolPin) inline into callers.
//  2. Unexported runtime struct/array pointers (tlsState, mState, pState, [4]slotState)
//     are erased to unsafe.Pointer + byte-offset OpPtrAdd with zero leaked runtime types.
//  3. Unlisted runtime helpers, //go:noinline helpers, and MaySuspend helpers are NEVER inlined.
func TestSelectiveRuntimeHelperInliningAndGuards(t *testing.T) {
	rt := goir.NewPackage("runtime", 8, 8)
	rtI64 := rt.AddBasicType(goir.TypeInt64)
	rtUptr := rt.AddBasicType(goir.TypeUintptr)
	rtBool := rt.AddBasicType(goir.TypeBool)
	rtVoidSig := rt.AddFuncType(nil, nil, directive.CallConvGo, false)
	rtIntSig := rt.AddFuncType(nil, []goir.TypeID{rtI64}, directive.CallConvGo, false)

	// Unexported runtime structs with non-zero field offsets + fixed array.
	slotT := rt.AddStructType("runtime.slotState", []goir.FieldDesc{
		{Name: "pad", TypeID: rtI64, Offset: 0},
		{Name: "id", TypeID: rtI64, Offset: 8},
	})
	slotsArrT := rt.AddArrayType(slotT, 4)
	ptrSlotsArrT := rt.AddPointerType(slotsArrT)
	ptrSlotT := rt.AddPointerType(slotT)
	ptrI64 := rt.AddPointerType(rtI64)

	mStateT := rt.AddStructType("runtime.mState", []goir.FieldDesc{
		{Name: "pad", TypeID: rtI64, Offset: 0},
		{Name: "slots", TypeID: ptrSlotsArrT, Offset: 8},
	})
	ptrMStateT := rt.AddPointerType(mStateT)

	tlsStateT := rt.AddStructType("runtime.tlsState", []goir.FieldDesc{
		{Name: "pad", TypeID: rtI64, Offset: 0},
		{Name: "m", TypeID: ptrMStateT, Offset: 8},
	})
	ptrTLSStateT := rt.AddPointerType(tlsStateT)

	rt.AddGlobal(goir.Global{Sym: "runtime.gTLS", TypeID: tlsStateT, Align: 8})
	symGTLS := rt.AddSymbol("runtime.gTLS")

	// Slow path: //go:noinline + MaySuspend -> MUST stay out-of-line.
	slowFB := rt.NewFuncBuilder("runtime.rtSyncProcPinSlow", rtIntSig)
	slowFB.AddPolicy(goir.PolicyNoInline)
	sb := slowFB.NewBlock()
	s99 := sb.AddConstInt(rtI64, 99)
	sb.Set(goir.Ret(s99.ID()))
	_ = rt.AddFunc(slowFB)
	symSlow := rt.AddSymbol("runtime.rtSyncProcPinSlow")

	// Audited runtime.rtSyncProcPin: exercises Load+SelectN on tlsState,
	// FieldAddr on mState, IndexAddr on [4]slotState, FieldAddr on slotState,
	// and cold slow-path fallback.
	pinImplFB := rt.NewFuncBuilder("runtime.rtSyncProcPin", rtIntSig)
	pb0 := pinImplFB.NewBlock()
	pbFast := pinImplFB.NewBlock()
	pbSlow := pinImplFB.NewBlock()
	pm0 := pinImplFB.InitMem()
	tlsAddr := pb0.AddOp(goir.OpGlobalAddr, ptrTLSStateT, ssa.NoValue, 0, symGTLS, 0)
	tlsVal := pb0.AddOp(goir.OpLoad, tlsStateT, pm0, 0, 0, 0, tlsAddr.ID())
	mp := pb0.AddOp(goir.OpSelectN, ptrMStateT, ssa.NoValue, 1, 0, 0, tlsVal.ID())
	nilM := pb0.AddConstNil(ptrMStateT)
	isNonNil := pb0.AddOp(goir.OpCmpNE, rtBool, ssa.NoValue, 0, 0, 0, mp.ID(), nilM.ID())
	pb0.Set(goir.If(isNonNil.ID(), pbFast.BlockID(), pbSlow.BlockID()))

	slotsFld := pbFast.AddOp(goir.OpFieldAddr, rt.AddPointerType(ptrSlotsArrT), ssa.NoValue, 1, 0, 0, mp.ID())
	slotsPtr := pbFast.AddOp(goir.OpLoad, ptrSlotsArrT, pm0, 0, 0, 0, slotsFld.ID())
	idx1 := pbFast.AddConstInt(rtUptr, 1)
	slotElem := pbFast.AddOp(goir.OpIndexAddr, ptrSlotT, ssa.NoValue, 0, 0, 0, slotsPtr.ID(), idx1.ID())
	idFld := pbFast.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 1, 0, 0, slotElem.ID())
	idVal := pbFast.AddOp(goir.OpLoad, rtI64, pm0, 0, 0, 0, idFld.ID())
	pbFast.Set(goir.Ret(idVal.ID()))

	slowRes, _ := pbSlow.AddCall(pm0, symSlow, []goir.TypeID{rtI64})
	pbSlow.Set(goir.Ret(slowRes[0].ID()))
	_ = rt.AddFunc(pinImplFB)
	symPinImpl := rt.AddSymbol("runtime.rtSyncProcPin")

	// Audited linkname wrapper: sync.runtime_procPin -> runtime.rtSyncProcPin.
	wrapFB := rt.NewFuncBuilder("sync.runtime_procPin", rtIntSig)
	wb := wrapFB.NewBlock()
	wres, _ := wb.AddCall(wrapFB.InitMem(), symPinImpl, []goir.TypeID{rtI64})
	wb.Set(goir.Ret(wres[0].ID()))
	_ = rt.AddFunc(wrapFB)

	// Audited symbol marked //go:noinline -> MUST NOT be inlined.
	noInlFB := rt.NewFuncBuilder("sync.runtime_procUnpin", rtVoidSig)
	noInlFB.AddPolicy(goir.PolicyNoInline)
	nb := noInlFB.NewBlock()
	nb.Set(goir.Ret())
	_ = rt.AddFunc(noInlFB)

	// Audited symbol whose IPA summary marks MaySuspend -> MUST NOT be inlined.
	suspFB := rt.NewFuncBuilder("runtime.rtSyncProcUnpin", rtVoidSig)
	sub := suspFB.NewBlock()
	sub.Set(goir.Ret())
	_ = rt.AddFunc(suspFB)

	// Unlisted tiny runtime helper -> MUST NOT be inlined.
	unlistedFB := rt.NewFuncBuilder("runtime.unlistedHelper", rtIntSig)
	ub := unlistedFB.NewBlock()
	u7 := ub.AddConstInt(rtI64, 7)
	ub.Set(goir.Ret(u7.ID()))
	_ = rt.AddFunc(unlistedFB)
	rt.Freeze()

	// Build caller package "sync" with bodyless //go:linkname declarations.
	syncPkg := goir.NewPackage("sync", 8, 8)
	sI64 := syncPkg.AddBasicType(goir.TypeInt64)
	sVoidSig := syncPkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	sIntSig := syncPkg.AddFuncType(nil, []goir.TypeID{sI64}, directive.CallConvGo, false)
	syncPkg.NewFunc("sync.runtime_procPin", sIntSig)
	syncPkg.NewFunc("sync.runtime_procUnpin", sVoidSig)
	syncPkg.NewFunc("runtime.rtSyncProcUnpin", sVoidSig)
	syncPkg.NewFunc("runtime.unlistedHelper", sIntSig)

	symProcPin := syncPkg.AddSymbol("sync.runtime_procPin")
	symProcUnpin := syncPkg.AddSymbol("sync.runtime_procUnpin")
	symRtUnpin := syncPkg.AddSymbol("runtime.rtSyncProcUnpin")
	symUnlisted := syncPkg.AddSymbol("runtime.unlistedHelper")

	// Small intra-package helper sync.PoolPin calling bodyless sync.runtime_procPin.
	pinHelperFB := syncPkg.NewFuncBuilder("sync.PoolPin", sIntSig)
	phb := pinHelperFB.NewBlock()
	phRes, _ := phb.AddCall(pinHelperFB.InitMem(), symProcPin, []goir.TypeID{sI64})
	phb.Set(goir.Ret(phRes[0].ID()))
	_ = syncPkg.AddFunc(pinHelperFB)
	symPoolPin := syncPkg.AddSymbol("sync.PoolPin")

	// Caller sync.PoolGet calls PoolPin + guarded noinline/MaySuspend/unlisted helpers.
	getFB := syncPkg.NewFuncBuilder("sync.PoolGet", sIntSig)
	gb := getFB.NewBlock()
	gm0 := getFB.InitMem()
	g1, gm1 := gb.AddCall(gm0, symPoolPin, []goir.TypeID{sI64})
	_, gm2 := gb.AddCall(gm1.ID(), symProcUnpin, nil)
	_, gm3 := gb.AddCall(gm2.ID(), symRtUnpin, nil)
	g2, _ := gb.AddCall(gm3.ID(), symUnlisted, []goir.TypeID{sI64})
	gSum := gb.AddOp(goir.OpAdd, sI64, ssa.NoValue, 0, 0, 0, g1[0].ID(), g2[0].ID())
	gb.Set(goir.Ret(gSum.ID()))
	_ = syncPkg.AddFunc(getFB)
	syncPkg.Freeze()

	rtSum := goir.ComputeSummary(rt)
	for i := range rtSum.Funcs {
		if rtSum.Funcs[i].Sym == "runtime.rtSyncProcUnpin" {
			rtSum.Funcs[i].LocalSuspend = true
		}
	}
	facts := ipa.Analyze([]*goir.RawSummary{
		goir.ComputeSummary(syncPkg),
		rtSum,
	}, ipa.PlanOptions{BuildConfigSalt: [32]byte{9}})

	readRuntime := func(sym string) (goir.Func, bool) {
		f := rt.Func(sym)
		return f, f.Valid() && f.IsDefined()
	}

	work := syncPkg.Derive()
	if err := inline.Run(work, facts, inline.Options{
		MaxCost:         inline.DefaultMaxCost,
		ReadRuntimeBody: readRuntime,
	}); err != nil {
		t.Fatalf("inline.Run with ReadRuntimeBody failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed after runtime helper inlining: %v", err)
	}

	dump := work.Func("sync.PoolGet").String()
	for _, mustInline := range []string{
		"sync.PoolPin",
		"sync.runtime_procPin",
		"runtime.rtSyncProcPin]",
	} {
		if strings.Contains(dump, mustInline) {
			t.Fatalf("expected %s inlined into sync.PoolGet:\n%s", mustInline, dump)
		}
	}
	for _, mustKeep := range []string{
		"runtime.gTLS",
		"runtime.rtSyncProcPinSlow",
		"sync.runtime_procUnpin",
		"runtime.rtSyncProcUnpin",
		"runtime.unlistedHelper",
	} {
		if !strings.Contains(dump, mustKeep) {
			t.Fatalf("expected %s preserved in sync.PoolGet:\n%s", mustKeep, dump)
		}
	}
	// Verify zero unexported runtime structs leaked into sync's type table.
	for tid := goir.TypeID(1); int(tid) < work.NumTypes(); tid++ {
		name := work.Type(tid).Name()
		if strings.HasPrefix(name, "runtime.") {
			t.Fatalf("unexported runtime type %q leaked into caller package type table", name)
		}
	}
}

func TestSmallLoopFreeHelperInlinesPastCallerCap(t *testing.T) {
	p := goir.NewPackage("example.com/bigswitch", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Tiny loop-free helper (cost <= 45).
	fbH := p.NewFuncBuilder("example.com/bigswitch.inc", sig)
	hb := fbH.NewBlock()
	c1 := hb.AddConstInt(i64, 1)
	hb.Set(goir.Ret(hb.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fbH.Param(0), c1.ID()).ID()))
	p.AddFunc(fbH)
	symH := p.AddSymbol("example.com/bigswitch.inc")

	// Caller with 72 calls (> maxInlinesPerCaller=64) to inc.
	fbC := p.NewFuncBuilder("example.com/bigswitch.Dispatch", sig)
	cb := fbC.NewBlock()
	m := fbC.InitMem()
	acc := fbC.Param(0)
	for range 72 {
		res, mNext := cb.AddCall(m, symH, []goir.TypeID{i64}, acc)
		acc = res[0].ID()
		m = mNext.ID()
	}
	cb.Set(goir.Ret(acc))
	p.AddFunc(fbC)
	p.Freeze()

	work := p.Derive()
	if err := inline.Run(work, nil, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}
	if strings.Contains(work.Func("example.com/bigswitch.Dispatch").String(), "example.com/bigswitch.inc") {
		t.Fatalf("expected all 72 calls to small loop-free helper inc to inline past caller cap")
	}
}

func TestRepeatedPanicHelperCallsNotMultipliedInCaller(t *testing.T) {
	p := goir.NewPackage("example.com/panicdup", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	anyT := p.AddInterfaceType("", nil)
	sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Helper with a cold OpPanic/BlockExit path.
	fbErr := p.NewFuncBuilder("example.com/panicdup.setErr", sig)
	eb0 := fbErr.NewBlock()
	ebPanic := fbErr.NewBlock()
	ebOk := fbErr.NewBlock()
	ec0 := eb0.AddConstInt(i64, 0)
	lt := eb0.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, fbErr.Param(0), ec0.ID())
	eb0.Set(goir.If(lt.ID(), ebPanic.BlockID(), ebOk.BlockID()))
	zAny := ebPanic.AddConstNil(anyT)
	_, _ = ebPanic.AddMemOp(goir.OpPanic, fbErr.InitMem(), 0, 0, 0, nil, zAny.ID())
	ebPanic.Set(goir.Exit(zAny.ID()))
	ebOk.Set(goir.Ret(fbErr.Param(0)))
	p.AddFunc(fbErr)
	symErr := p.AddSymbol("example.com/panicdup.setErr")

	// Validator with 4 non-loop calls to setErr: must NOT inline/multiply setErr.
	fbVal := p.NewFuncBuilder("example.com/panicdup.Validate", sig)
	vb := fbVal.NewBlock()
	m := fbVal.InitMem()
	x := fbVal.Param(0)
	for range 4 {
		res, mNext := vb.AddCall(m, symErr, []goir.TypeID{i64}, x)
		x = res[0].ID()
		m = mNext.ID()
	}
	vb.Set(goir.Ret(x))
	p.AddFunc(fbVal)
	p.Freeze()

	work := p.Derive()
	if err := inline.Run(work, nil, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}
	dump := work.Func("example.com/panicdup.Validate").String()
	if !strings.Contains(dump, "example.com/panicdup.setErr") {
		t.Fatalf("expected >=3 non-loop calls to panic-bearing setErr to stay out-of-line:\n%s", dump)
	}
}
