package inline_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestInlineLocalAcyclicDeferForwardedCallback(t *testing.T) {
	p := goir.NewPackage("example.com/defcb", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	cbSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	namedCbSig := cbSig
	envT := p.AddStructType("example.com/defcb.env", []goir.FieldDesc{
		{Name: "out", TypeID: ptrI64, Offset: 0},
	})
	ptrEnv := p.AddPointerType(envT)
	ptrPtrI64 := p.AddPointerType(ptrI64)

	// expire(x int64) -- intra-package non-recovering defer target.
	fbExp := p.NewFuncBuilder("example.com/defcb.expire", p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false))
	eb0 := fbExp.NewBlock()
	eb0.Set(goir.Ret())
	p.AddFunc(fbExp)
	symExpire := p.AddSymbol("example.com/defcb.expire")

	// invoke(x int64, fn Step) int64 { defer expire(x); return fn(x) }
	fbInv := p.NewFuncBuilder("example.com/defcb.invoke", p.AddFuncType([]goir.TypeID{i64, namedCbSig}, []goir.TypeID{i64}, directive.CallConvGo, false))
	ib0 := fbInv.NewBlock()
	_, im1 := ib0.AddMemOp(goir.OpDeferPush, fbInv.InitMem(), 0, symExpire, 0, nil, fbInv.Param(0))
	ires, im2 := ib0.AddMemOp(goir.OpCallIndirect, im1.ID(), 0, 0, 0, []goir.TypeID{i64}, fbInv.Param(1), fbInv.Param(0))
	_, _ = ib0.AddMemOp(goir.OpDeferRun, im2.ID(), 0, 0, 0, nil)
	ib0.Set(goir.Ret(ires[0].ID()))
	p.AddFunc(fbInv)
	symInvoke := p.AddSymbol("example.com/defcb.invoke")

	// wrapped(x int64, fn Step) int64 { return invoke(x, fn) }
	fbWrap := p.NewFuncBuilder("example.com/defcb.wrapped", p.AddFuncType([]goir.TypeID{i64, namedCbSig}, []goir.TypeID{i64}, directive.CallConvGo, false))
	wb0 := fbWrap.NewBlock()
	wres, _ := wb0.AddCall(fbWrap.InitMem(), symInvoke, []goir.TypeID{i64}, fbWrap.Param(0), fbWrap.Param(1))
	wb0.Set(goir.Ret(wres[0].ID()))
	p.AddFunc(fbWrap)
	symWrapped := p.AddSymbol("example.com/defcb.wrapped")

	// closure body: *out = v + 1; return v
	fbClo := p.NewFuncBuilder("example.com/defcb.Caller$func1", cbSig)
	cb0 := fbClo.NewBlock()
	env := cb0.AddOp(goir.OpClosureEnv, ptrEnv, ssa.NoValue, 0, 0, 0)
	fa := cb0.AddOp(goir.OpFieldAddr, ptrPtrI64, ssa.NoValue, 0, 0, 0, env.ID())
	outPtr := cb0.AddOp(goir.OpLoad, ptrI64, fbClo.InitMem(), 0, 0, 0, fa.ID())
	c1 := cb0.AddConstInt(i64, 1)
	sum := cb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, fbClo.Param(0), c1.ID())
	_, _ = cb0.AddMemOp(goir.OpStore, fbClo.InitMem(), 0, 0, 0, nil, outPtr.ID(), sum.ID())
	cb0.Set(goir.Ret(fbClo.Param(0)))
	p.AddFunc(fbClo)
	symClo := p.AddSymbol("example.com/defcb.Caller$func1")

	// Caller(x int64) int64 { var out int64; wrapped(x, Step(closure(&out))); return out }
	fbCaller := p.NewFuncBuilder("example.com/defcb.Caller", p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false))
	b0 := fbCaller.NewBlock()
	outCell, m1 := b0.AddMemOp(goir.OpHeapAlloc, fbCaller.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	clo, m2 := b0.AddMemOp(goir.OpMakeClosure, m1.ID(), 0, symClo, 0, []goir.TypeID{cbSig}, outCell[0].ID())
	namedClo := b0.AddOp(goir.OpConvert, namedCbSig, ssa.NoValue, 0, 0, namedCbSig, clo[0].ID())
	_, m3 := b0.AddCall(m2.ID(), symWrapped, []goir.TypeID{i64}, fbCaller.Param(0), namedClo.ID())
	loaded := b0.AddOp(goir.OpLoad, i64, m3.ID(), 0, 0, 0, outCell[0].ID())
	b0.Set(goir.Ret(loaded.ID()))
	p.AddFunc(fbCaller)
	p.Freeze()

	work := p.Derive()
	if err := inline.Run(work, nil, inline.Options{}); err != nil {
		t.Fatalf("inline.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify after inline: %v", err)
	}
	if err := escape.Run(work, nil, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify after escape: %v", err)
	}

	caller := work.Func("example.com/defcb.Caller")
	dump := caller.String()
	if strings.Contains(dump, "CallIndirect") || strings.Contains(dump, "MakeClosure") || strings.Contains(dump, "HeapAlloc") {
		t.Fatalf("expected Caller to inline wrapped->invoke->closure and eliminate closure/heap alloc:\n%s", dump)
	}
	if !strings.Contains(dump, "DeferPush") || !strings.Contains(dump, "DeferRun") {
		t.Fatalf("expected Caller to retain inlined DeferPush/DeferRun:\n%s", dump)
	}
}

func TestInlineLocalDeferSoundnessRejections(t *testing.T) {
	p := goir.NewPackage("example.com/defrej", 8, 8)
	boolT := p.AddBasicType(goir.TypeBool)
	anyT := p.AddInterfaceType("", nil)
	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)

	// Safe non-recovering defer target.
	fbSafe := p.NewFuncBuilder("example.com/defrej.safeDefer", voidSig)
	fbSafe.NewBlock().Set(goir.Ret())
	p.AddFunc(fbSafe)
	symSafe := p.AddSymbol("example.com/defrej.safeDefer")

	// Recovering defer target.
	fbRec := p.NewFuncBuilder("example.com/defrej.recDefer", voidSig)
	rb0 := fbRec.NewBlock()
	_, _ = rb0.AddMemOp(goir.OpRecover, fbRec.InitMem(), 0, 0, 0, []goir.TypeID{anyT})
	rb0.Set(goir.Ret())
	p.AddFunc(fbRec)
	symRec := p.AddSymbol("example.com/defrej.recDefer")

	// External (bodyless) defer target.
	p.NewFunc("example.com/defrej.extDefer", voidSig)
	symExt := p.AddSymbol("example.com/defrej.extDefer")

	// 1. Callee with recovering defer -> MUST NOT inline.
	fbCalleeRec := p.NewFuncBuilder("example.com/defrej.calleeRec", voidSig)
	cr0 := fbCalleeRec.NewBlock()
	_, crm1 := cr0.AddMemOp(goir.OpDeferPush, fbCalleeRec.InitMem(), 0, symRec, 0, nil)
	_, _ = cr0.AddMemOp(goir.OpDeferRun, crm1.ID(), 0, 0, 0, nil)
	cr0.Set(goir.Ret())
	p.AddFunc(fbCalleeRec)
	symCalleeRec := p.AddSymbol("example.com/defrej.calleeRec")

	// 2. Callee with loop-resident (cyclic) defer -> MUST NOT inline.
	fbCalleeLoop := p.NewFuncBuilder("example.com/defrej.calleeLoop", p.AddFuncType([]goir.TypeID{boolT}, nil, directive.CallConvGo, false))
	cl0, clH, clB, clE := fbCalleeLoop.NewBlock(), fbCalleeLoop.NewBlock(), fbCalleeLoop.NewBlock(), fbCalleeLoop.NewBlock()
	cl0.Set(goir.Plain(clH.BlockID()))
	clM := clH.AddPhi(p.MemType(), fbCalleeLoop.InitMem())
	clH.Set(goir.If(fbCalleeLoop.Param(0), clB.BlockID(), clE.BlockID()))
	_, clPush := clB.AddMemOp(goir.OpDeferPush, clM.ID(), 0, symSafe, 0, nil)
	clB.Set(goir.Plain(clH.BlockID(), goir.PhiIncoming{Phi: clM.ID(), Value: clPush.ID()}))
	_, _ = clE.AddMemOp(goir.OpDeferRun, clM.ID(), 0, 0, 0, nil)
	clE.Set(goir.Ret())
	p.AddFunc(fbCalleeLoop)
	symCalleeLoop := p.AddSymbol("example.com/defrej.calleeLoop")

	// 3. Callee with undrained defer reaching BlockRet -> MUST NOT inline.
	fbCalleeUndrained := p.NewFuncBuilder("example.com/defrej.calleeUndrained", voidSig)
	cu0 := fbCalleeUndrained.NewBlock()
	_, _ = cu0.AddMemOp(goir.OpDeferPush, fbCalleeUndrained.InitMem(), 0, symSafe, 0, nil)
	cu0.Set(goir.Ret())
	p.AddFunc(fbCalleeUndrained)
	symCalleeUndrained := p.AddSymbol("example.com/defrej.calleeUndrained")

	// 4. Callee with external defer target -> MUST NOT inline.
	fbCalleeExt := p.NewFuncBuilder("example.com/defrej.calleeExt", voidSig)
	ce0 := fbCalleeExt.NewBlock()
	_, cem1 := ce0.AddMemOp(goir.OpDeferPush, fbCalleeExt.InitMem(), 0, symExt, 0, nil)
	_, _ = ce0.AddMemOp(goir.OpDeferRun, cem1.ID(), 0, 0, 0, nil)
	ce0.Set(goir.Ret())
	p.AddFunc(fbCalleeExt)
	symCalleeExt := p.AddSymbol("example.com/defrej.calleeExt")

	// 5. Valid safe defer callee.
	fbCalleeSafe := p.NewFuncBuilder("example.com/defrej.calleeSafe", voidSig)
	cs0 := fbCalleeSafe.NewBlock()
	_, csm1 := cs0.AddMemOp(goir.OpDeferPush, fbCalleeSafe.InitMem(), 0, symSafe, 0, nil)
	_, _ = cs0.AddMemOp(goir.OpDeferRun, csm1.ID(), 0, 0, 0, nil)
	cs0.Set(goir.Ret())
	p.AddFunc(fbCalleeSafe)
	symCalleeSafe := p.AddSymbol("example.com/defrej.calleeSafe")

	// Caller A: calls all 4 invalid callees; none may be inlined.
	fbCallerBad := p.NewFuncBuilder("example.com/defrej.CallerBad", p.AddFuncType([]goir.TypeID{boolT}, nil, directive.CallConvGo, false))
	ab0 := fbCallerBad.NewBlock()
	_, am1 := ab0.AddCall(fbCallerBad.InitMem(), symCalleeRec, nil)
	_, am2 := ab0.AddCall(am1.ID(), symCalleeLoop, nil, fbCallerBad.Param(0))
	_, am3 := ab0.AddCall(am2.ID(), symCalleeUndrained, nil)
	_, _ = ab0.AddCall(am3.ID(), symCalleeExt, nil)
	ab0.Set(goir.Ret())
	p.AddFunc(fbCallerBad)

	// Caller B: already has its own defer -> MUST NOT inline calleeSafe.
	fbCallerOwnDefer := p.NewFuncBuilder("example.com/defrej.CallerOwnDefer", voidSig)
	bb0 := fbCallerOwnDefer.NewBlock()
	_, bm1 := bb0.AddMemOp(goir.OpDeferPush, fbCallerOwnDefer.InitMem(), 0, symSafe, 0, nil)
	_, bm2 := bb0.AddCall(bm1.ID(), symCalleeSafe, nil)
	_, _ = bb0.AddMemOp(goir.OpDeferRun, bm2.ID(), 0, 0, 0, nil)
	bb0.Set(goir.Ret())
	p.AddFunc(fbCallerOwnDefer)

	// Caller C: calls calleeSafe inside a loop -> MUST NOT inline calleeSafe.
	fbCallerInLoop := p.NewFuncBuilder("example.com/defrej.CallerInLoop", p.AddFuncType([]goir.TypeID{boolT}, nil, directive.CallConvGo, false))
	lb0, lbH, lbB, lbE := fbCallerInLoop.NewBlock(), fbCallerInLoop.NewBlock(), fbCallerInLoop.NewBlock(), fbCallerInLoop.NewBlock()
	lb0.Set(goir.Plain(lbH.BlockID()))
	lbM := lbH.AddPhi(p.MemType(), fbCallerInLoop.InitMem())
	lbH.Set(goir.If(fbCallerInLoop.Param(0), lbB.BlockID(), lbE.BlockID()))
	_, lbCall := lbB.AddCall(lbM.ID(), symCalleeSafe, nil)
	lbB.Set(goir.Plain(lbH.BlockID(), goir.PhiIncoming{Phi: lbM.ID(), Value: lbCall.ID()}))
	lbE.Set(goir.Ret())
	p.AddFunc(fbCallerInLoop)

	p.Freeze()

	work := p.Derive()
	if err := inline.Run(work, nil, inline.Options{}); err != nil {
		t.Fatalf("inline.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	badDump := work.Func("example.com/defrej.CallerBad").String()
	for _, wantSym := range []string{"calleeRec", "calleeLoop", "calleeUndrained", "calleeExt"} {
		if !strings.Contains(badDump, wantSym) {
			t.Fatalf("CallerBad must NOT inline %s:\n%s", wantSym, badDump)
		}
	}
	if ownDump := work.Func("example.com/defrej.CallerOwnDefer").String(); !strings.Contains(ownDump, "calleeSafe") {
		t.Fatalf("CallerOwnDefer must NOT inline defer-bearing calleeSafe:\n%s", ownDump)
	}
	if loopDump := work.Func("example.com/defrej.CallerInLoop").String(); !strings.Contains(loopDump, "calleeSafe") {
		t.Fatalf("CallerInLoop must NOT inline defer-bearing calleeSafe inside loop:\n%s", loopDump)
	}
}
