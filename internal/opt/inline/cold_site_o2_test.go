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

func TestO2MergedErrorPhiColdSiteAndAlwaysNonNilError(t *testing.T) {
	pkg := goir.NewPackage("example.com/coldo2", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	strT := pkg.AddBasicType(goir.TypeString)
	errMethodSig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
	errT := pkg.AddInterfaceType("error", []goir.MethodDesc{{Name: "Error", SigID: errMethodSig}})
	errStructT := pkg.AddStructType("myErr", []goir.FieldDesc{{Name: "code", TypeID: i64}})
	errPtrT := pkg.AddPointerType(errStructT)
	errCtorSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{errT}, directive.CallConvGo, false)
	callerSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64, errT}, directive.CallConvGo, false)
	helperSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// External sink so error builder has a real call.
	symSink := pkg.AddSymbol("example.com/coldo2.errSink")
	fbSink := pkg.NewFuncBuilder("example.com/coldo2.errSink", helperSig)
	fbSink.SetPolicy(goir.PolicyNoInline)
	fbSink.NewBlock().Set(goir.Ret(fbSink.Param(0)))
	pkg.AddFunc(fbSink)

	// Always-non-nil error constructor (multi-use, calls errSink + heap allocs errStructT).
	fbErrCtor := pkg.NewFuncBuilder("example.com/coldo2.newErr", errCtorSig)
	be := fbErrCtor.NewBlock()
	sr, m1 := be.AddCall(fbErrCtor.InitMem(), symSink, []goir.TypeID{i64}, fbErrCtor.Param(0))
	ptr, m2 := be.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, errStructT, []goir.TypeID{errPtrT})
	_, _ = be.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, ptr[0].ID(), sr[0].ID())
	iface := be.AddOp(goir.OpMakeIface, errT, ssa.NoValue, 0, 0, errPtrT, ptr[0].ID())
	be.Set(goir.Ret(iface.ID()))
	pkg.AddFunc(fbErrCtor)

	// Medium allocating helper (~24 ops + heap alloc): allowed on hot non-cold path,
	// blocked on merged-Phi non-nil error cold path.
	fbColdHelper := pkg.NewFuncBuilder("example.com/coldo2.formatDetail", helperSig)
	bh := fbColdHelper.NewBlock()
	p, hm1 := bh.AddMemOp(goir.OpHeapAlloc, fbColdHelper.InitMem(), 0, 0, errStructT, []goir.TypeID{errPtrT})
	acc := fbColdHelper.Param(0)
	c1 := bh.AddConstInt(i64, 1).ID()
	for range 16 {
		acc = bh.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, acc, c1).ID()
	}
	_, _ = bh.AddMemOp(goir.OpStore, hm1.ID(), 0, 0, 0, nil, p[0].ID(), acc)
	bh.Set(goir.Ret(acc))
	pkg.AddFunc(fbColdHelper)

	symErrCtor := pkg.AddSymbol("example.com/coldo2.newErr")
	symFormat := pkg.AddSymbol("example.com/coldo2.formatDetail")

	// Two exported callers with merged BlockRet Phi:
	//   b0: if x < 0 -> bErr else bOk
	//   bErr: calls formatDetail + newErr -> bExit
	//   bOk:  calls formatDetail (hot normal path) -> bExit with nil error
	//   bExit: phi(val), phi(err) -> ret
	for _, cname := range []string{"example.com/coldo2.CheckA", "example.com/coldo2.CheckB"} {
		fc := pkg.NewFuncBuilder(cname, callerSig)
		b0 := fc.NewBlock()
		bErr := fc.NewBlock()
		bOk := fc.NewBlock()
		bExit := fc.NewBlock()
		cond := b0.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, fc.Param(0), b0.AddConstInt(i64, 0).ID())
		b0.Set(goir.If(cond.ID(), bErr.BlockID(), bOk.BlockID()))

		rErr, em1 := bErr.AddCall(fc.InitMem(), symFormat, []goir.TypeID{i64}, fc.Param(0))
		ev, _ := bErr.AddCall(em1.ID(), symErrCtor, []goir.TypeID{errT}, rErr[0].ID())
		bErr.Set(goir.Plain(bExit.BlockID()))

		rOk, _ := bOk.AddCall(fc.InitMem(), symFormat, []goir.TypeID{i64}, fc.Param(0))
		nilErr := bOk.AddConstNil(errT)
		bOk.Set(goir.Plain(bExit.BlockID()))

		valPhi := bExit.AddPhi(i64, rErr[0].ID(), rOk[0].ID())
		errPhi := bExit.AddPhi(errT, ev[0].ID(), nilErr.ID())
		bExit.Set(goir.Ret(valPhi.ID(), errPhi.ID()))
		pkg.AddFunc(fc)
	}

	pkg.Freeze()
	sum := goir.ComputeSummary(pkg)
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{11})
	work := pkg.Derive()
	if err := inline.Run(work, facts, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run(-O2): %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}
	irA := work.Func("example.com/coldo2.CheckA").String()
	// newErr must NOT be inlined (always-non-nil error constructor + cold error site).
	if !strings.Contains(irA, "example.com/coldo2.newErr") {
		t.Fatalf("expected always-non-nil error constructor newErr to stay out-of-line:\n%s", irA)
	}
	// formatDetail should be called once (only from cold bErr; hot bOk should have inlined it).
	if cnt := strings.Count(irA, "example.com/coldo2.formatDetail"); cnt != 1 {
		t.Fatalf("expected formatDetail to inline on hot bOk and stay out-of-line on merged-Phi cold bErr (call count=%d, want 1):\n%s", cnt, irA)
	}
}

func TestO2NonLoopLoopCalleeAndThinWrapperTailGuard(t *testing.T) {
	pkg := goir.NewPackage("example.com/loopo2", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	suspSig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Multi-use loop-bearing callee with fullCost > 52 (body ~36 + loop penalty 20 = ~56).
	fbLoop := pkg.NewFuncBuilder("example.com/loopo2.sumLoop", fnSig)
	bl0 := fbLoop.NewBlock()
	blHdr := fbLoop.NewBlock()
	blBody := fbLoop.NewBlock()
	blExit := fbLoop.NewBlock()
	c0 := bl0.AddConstInt(i64, 0).ID()
	c1 := bl0.AddConstInt(i64, 1).ID()
	bl0.Set(goir.Plain(blHdr.BlockID()))
	iPhi := blHdr.AddPhi(i64, c0)
	sPhi := blHdr.AddPhi(i64, c0)
	lt := blHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), fbLoop.Param(0))
	blHdr.Set(goir.If(lt.ID(), blBody.BlockID(), blExit.BlockID()))
	sNext := blBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sPhi.ID(), iPhi.ID()).ID()
	for range 12 {
		sNext = blBody.AddOp(goir.OpXor, i64, ssa.NoValue, 0, 0, 0, sNext, c1).ID()
		sNext = blBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sNext, c1).ID()
	}
	iNext := blBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1).ID()
	blBody.Set(goir.Plain(blHdr.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext},
		goir.PhiIncoming{Phi: sPhi.ID(), Value: sNext},
	))
	blExit.Set(goir.Ret(sPhi.ID()))
	pkg.AddFunc(fbLoop)

	// Suspending callee with fullCost > 24 (should stay out-of-line in thin tail wrapper).
	fbSusp := pkg.NewFuncBuilder("example.com/loopo2.bigSusp", suspSig)
	bs := fbSusp.NewBlock()
	rv, _ := bs.AddMemOp(goir.OpChanRecv, fbSusp.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fbSusp.Param(0))
	acc := rv[0].ID()
	sc1 := bs.AddConstInt(i64, 1).ID()
	for range 26 {
		acc = bs.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, acc, sc1).ID()
	}
	bs.Set(goir.Ret(acc))
	pkg.AddFunc(fbSusp)

	symLoop := pkg.AddSymbol("example.com/loopo2.sumLoop")
	symSusp := pkg.AddSymbol("example.com/loopo2.bigSusp")

	// Non-loop callers (2 callers so sumLoop is multi-use; add ops so not a thin wrapper).
	for _, cname := range []string{"example.com/loopo2.StraightA", "example.com/loopo2.StraightB"} {
		fc := pkg.NewFuncBuilder(cname, fnSig)
		b := fc.NewBlock()
		r, _ := b.AddCall(fc.InitMem(), symLoop, []goir.TypeID{i64}, fc.Param(0))
		v := r[0].ID()
		k1 := b.AddConstInt(i64, 7).ID()
		for range 12 {
			v = b.AddOp(goir.OpXor, i64, ssa.NoValue, 0, 0, 0, v, k1).ID()
		}
		b.Set(goir.Ret(v))
		pkg.AddFunc(fc)
	}

	// Hot loop caller: sumLoop MUST still inline when called inside a loop!
	fcHot := pkg.NewFuncBuilder("example.com/loopo2.HotLoopCaller", fnSig)
	fh0 := fcHot.NewBlock()
	fhHdr := fcHot.NewBlock()
	fhBody := fcHot.NewBlock()
	fhExit := fcHot.NewBlock()
	hc0 := fh0.AddConstInt(i64, 0).ID()
	hc1 := fh0.AddConstInt(i64, 1).ID()
	fh0.Set(goir.Plain(fhHdr.BlockID()))
	hiPhi := fhHdr.AddPhi(i64, hc0)
	hsPhi := fhHdr.AddPhi(i64, hc0)
	hmPhi := fhHdr.AddPhi(pkg.MemType(), fcHot.InitMem())
	hlt := fhHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, hiPhi.ID(), fcHot.Param(0))
	fhHdr.Set(goir.If(hlt.ID(), fhBody.BlockID(), fhExit.BlockID()))
	hr, hm1 := fhBody.AddCall(hmPhi.ID(), symLoop, []goir.TypeID{i64}, hiPhi.ID())
	hsNext := fhBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, hsPhi.ID(), hr[0].ID()).ID()
	hiNext := fhBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, hiPhi.ID(), hc1).ID()
	fhBody.Set(goir.Plain(fhHdr.BlockID(),
		goir.PhiIncoming{Phi: hiPhi.ID(), Value: hiNext},
		goir.PhiIncoming{Phi: hsPhi.ID(), Value: hsNext},
		goir.PhiIncoming{Phi: hmPhi.ID(), Value: hm1.ID()},
	))
	fhExit.Set(goir.Ret(hsPhi.ID()))
	pkg.AddFunc(fcHot)

	// Two thin tail-return wrappers calling bigSusp: must keep tail call out-of-line.
	for _, wname := range []string{"example.com/loopo2.WrapA", "example.com/loopo2.WrapB"} {
		fw := pkg.NewFuncBuilder(wname, suspSig)
		wb := fw.NewBlock()
		r, _ := wb.AddCall(fw.InitMem(), symSusp, []goir.TypeID{i64}, fw.Param(0), fw.Param(1))
		wb.Set(goir.Ret(r[0].ID()))
		pkg.AddFunc(fw)
	}

	pkg.Freeze()
	sum := goir.ComputeSummary(pkg)
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{12})
	work := pkg.Derive()
	if err := inline.Run(work, facts, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run(-O2): %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}
	if irS := work.Func("example.com/loopo2.StraightA").String(); !strings.Contains(irS, "example.com/loopo2.sumLoop") {
		t.Fatalf("expected multi-use loop callee sumLoop to stay out-of-line in StraightA:\n%s", irS)
	}
	if irH := work.Func("example.com/loopo2.HotLoopCaller").String(); strings.Contains(irH, "example.com/loopo2.sumLoop") {
		t.Fatalf("expected loop callee sumLoop to remain eligible inside HotLoopCaller:\n%s", irH)
	}
	if irW := work.Func("example.com/loopo2.WrapA").String(); !strings.Contains(irW, "example.com/loopo2.bigSusp") {
		t.Fatalf("expected suspending tail call bigSusp to stay out-of-line in thin wrapper WrapA:\n%s", irW)
	}
}

func TestO2ErrorHelperForwardingValidateAndEarlierBlockPhi(t *testing.T) {
	pkg := goir.NewPackage("example.com/errphi", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	strT := pkg.AddBasicType(goir.TypeString)
	errMethodSig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
	errT := pkg.AddInterfaceType("error", []goir.MethodDesc{{Name: "Error", SigID: errMethodSig}})
	errStructT := pkg.AddStructType("myErr", []goir.FieldDesc{{Name: "code", TypeID: i64}})
	errPtrT := pkg.AddPointerType(errStructT)
	errSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{errT}, directive.CallConvGo, false)
	helperSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	callerSig := pkg.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64, errT}, directive.CallConvGo, false)

	// External validator that may return nil or non-nil error.
	symValidate := pkg.AddSymbol("example.com/errphi.validate")
	fbVal := pkg.NewFuncBuilder("example.com/errphi.validate", errSig)
	fbVal.SetPolicy(goir.PolicyNoInline)
	vb := fbVal.NewBlock()
	vb.Set(goir.Ret(vb.AddConstNil(errT).ID()))
	pkg.AddFunc(fbVal)

	// Helper returning validate(x+1): NOT proven always-non-nil; must remain
	// inlineable at non-cold sites!
	fbCheck := pkg.NewFuncBuilder("example.com/errphi.checkWrap", errSig)
	cb := fbCheck.NewBlock()
	xp := cb.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, fbCheck.Param(0), cb.AddConstInt(i64, 1).ID())
	ev, _ := cb.AddCall(fbCheck.InitMem(), symValidate, []goir.TypeID{errT}, xp.ID())
	cb.Set(goir.Ret(ev[0].ID()))
	pkg.AddFunc(fbCheck)

	// Medium allocating helper (~22 ops + heap alloc): allowed on normal paths,
	// blocked only if a block is classified as cold.
	fbAlloc := pkg.NewFuncBuilder("example.com/errphi.allocWork", helperSig)
	ba := fbAlloc.NewBlock()
	p, am1 := ba.AddMemOp(goir.OpHeapAlloc, fbAlloc.InitMem(), 0, 0, errStructT, []goir.TypeID{errPtrT})
	acc := fbAlloc.Param(0)
	c1 := ba.AddConstInt(i64, 1).ID()
	for range 16 {
		acc = ba.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, acc, c1).ID()
	}
	_, _ = ba.AddMemOp(goir.OpStore, am1.ID(), 0, 0, 0, nil, p[0].ID(), acc)
	ba.Set(goir.Ret(acc))
	pkg.AddFunc(fbAlloc)

	symCheck := pkg.AddSymbol("example.com/errphi.checkWrap")
	symAlloc := pkg.AddSymbol("example.com/errphi.allocWork")

	// Two callers so both checkWrap and allocWork are multi-use:
	//   b0: if x < 0 -> bMakeErr else bNilErr
	//   bMakeErr: constructs non-nil error -> bMerge
	//   bNilErr:  const nil error -> bMerge
	//   bMerge:   errPhi = Phi(nonNil, nil)  <-- defined in bMerge, NOT bExit!
	//             if y < 0 -> bLeft else bRight
	//   bLeft:    calls allocWork + checkWrap -> bExit
	//   bRight:   calls allocWork -> bExit
	//   bExit:    valPhi = Phi(rL, rR); Ret(valPhi, errPhi)
	// Because errPhi is defined in bMerge (NOT bExit), bExit's preds (bLeft,
	// bRight) must NOT be paired with errPhi's operands, so bLeft stays hot.
	for _, cname := range []string{"example.com/errphi.DriverA", "example.com/errphi.DriverB"} {
		fc := pkg.NewFuncBuilder(cname, callerSig)
		b0 := fc.NewBlock()
		bMakeErr := fc.NewBlock()
		bNilErr := fc.NewBlock()
		bMerge := fc.NewBlock()
		bLeft := fc.NewBlock()
		bRight := fc.NewBlock()
		bExit := fc.NewBlock()

		c0 := b0.AddConstInt(i64, 0).ID()
		cond1 := b0.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, fc.Param(0), c0)
		b0.Set(goir.If(cond1.ID(), bMakeErr.BlockID(), bNilErr.BlockID()))

		ep, em1 := bMakeErr.AddMemOp(goir.OpHeapAlloc, fc.InitMem(), 0, 0, errStructT, []goir.TypeID{errPtrT})
		nonNilErr := bMakeErr.AddOp(goir.OpMakeIface, errT, ssa.NoValue, 0, 0, errPtrT, ep[0].ID())
		bMakeErr.Set(goir.Plain(bMerge.BlockID()))

		nilErr := bNilErr.AddConstNil(errT)
		bNilErr.Set(goir.Plain(bMerge.BlockID()))

		errPhi := bMerge.AddPhi(errT, nonNilErr.ID(), nilErr.ID())
		memPhi := bMerge.AddPhi(pkg.MemType(), em1.ID(), fc.InitMem())
		cond2 := bMerge.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, fc.Param(1), c0)
		bMerge.Set(goir.If(cond2.ID(), bLeft.BlockID(), bRight.BlockID()))

		rL, lm1 := bLeft.AddCall(memPhi.ID(), symAlloc, []goir.TypeID{i64}, fc.Param(0))
		_, _ = bLeft.AddCall(lm1.ID(), symCheck, []goir.TypeID{errT}, rL[0].ID())
		bLeft.Set(goir.Plain(bExit.BlockID()))

		rR, _ := bRight.AddCall(memPhi.ID(), symAlloc, []goir.TypeID{i64}, fc.Param(1))
		bRight.Set(goir.Plain(bExit.BlockID()))

		valPhi := bExit.AddPhi(i64, rL[0].ID(), rR[0].ID())
		bExit.Set(goir.Ret(valPhi.ID(), errPhi.ID()))
		pkg.AddFunc(fc)
	}

	pkg.Freeze()
	sum := goir.ComputeSummary(pkg)
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{13})
	work := pkg.Derive()
	if err := inline.Run(work, facts, inline.Options{MaxCost: inline.DefaultMaxCost}); err != nil {
		t.Fatalf("inline.Run(-O2): %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}
	irA := work.Func("example.com/errphi.DriverA").String()
	// checkWrap returns validate(...) (not proven non-nil) -> MUST inline!
	if strings.Contains(irA, "example.com/errphi.checkWrap") {
		t.Fatalf("expected checkWrap returning validate(arg) to inline (not falsely classified as non-nil error ctor):\n%s", irA)
	}
	// allocWork in bLeft and bRight MUST both inline because errPhi belongs to bMerge, not bExit!
	if strings.Contains(irA, "example.com/errphi.allocWork") {
		t.Fatalf("expected allocWork in bLeft/bRight to inline (earlier-block errPhi must not mark bLeft cold):\n%s", irA)
	}
}
