package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestEscapeNonBlockSelectAndSendPayloadSoundness(t *testing.T) {
	p := goir.NewPackage("example.com/nbselect", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	uptr := p.AddBasicType(goir.TypeUnsafePtr)
	bufT := p.AddStructType("example.com/nbselect.selBuf", []goir.FieldDesc{
		{Name: "cas", TypeID: uptr, Offset: 0},
		{Name: "val", TypeID: ptrI64, Offset: 8},
	})
	ptrBuf := p.AddPointerType(bufT)

	fb := p.NewFuncBuilder("example.com/nbselect.Poll", p.AddFuncType(nil, nil, directive.CallConvGo, false))
	b0 := fb.NewBlock()
	c1 := b0.AddConstInt(i64, 1)

	// Non-blocking select: cas0 descriptor stays on stack, while external pointer
	// stored into cas0 as a send payload must still escape to heap.
	buf, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, bufT, []goir.TypeID{ptrBuf})
	bufID := buf[0].Arg(0).ID()
	payload, m2 := b0.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	payloadID := payload[0].Arg(0).ID()
	valField := b0.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrI64), ssa.NoValue, 1, 0, 0, buf[0].ID())
	_, m3 := b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, valField.ID(), payload[0].ID())
	casField := b0.AddOp(goir.OpFieldAddr, p.AddPointerType(uptr), ssa.NoValue, 0, 0, 0, buf[0].ID())
	casUptr := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, casField.ID())
	_, m4 := b0.AddMemOp(goir.OpChanSelect, m3.ID(), 0, 0, 0, nil, casUptr.ID(), c1.ID())
	fb.Value(m4.ID()).SetFlags(goir.FlagNonBlock)

	// Blocking select (no FlagNonBlock): cas0 descriptor stays OpHeapAlloc
	// tagged FlagCrossSuspend (eligible for Per-G LIFO dstack), while external
	// send payload stored into it still truly escapes (no FlagCrossSuspend).
	blockBuf, m5 := b0.AddMemOp(goir.OpHeapAlloc, m4.ID(), 0, 0, bufT, []goir.TypeID{ptrBuf})
	blockBufID := blockBuf[0].Arg(0).ID()
	blockPayload, m6 := b0.AddMemOp(goir.OpHeapAlloc, m5.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	blockPayloadID := blockPayload[0].Arg(0).ID()
	bValField := b0.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrI64), ssa.NoValue, 1, 0, 0, blockBuf[0].ID())
	_, m7 := b0.AddMemOp(goir.OpStore, m6.ID(), 0, 0, 0, nil, bValField.ID(), blockPayload[0].ID())
	_, _ = b0.AddMemOp(goir.OpChanSelect, m7.ID(), 0, 0, 0, nil, blockBuf[0].ID(), c1.ID())
	b0.Set(goir.Ret())
	_ = p.AddFunc(fb)
	p.Freeze()

	work := p.Derive()
	if err := escape.Run(work, nil, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	fn := work.Func("example.com/nbselect.Poll")
	if got := fn.Value(bufID).Op(); got != goir.OpAlloc {
		t.Fatalf("non-blocking select descriptor = %s, want OpAlloc", got)
	}
	if got := fn.Value(payloadID).Op(); got != goir.OpHeapAlloc {
		t.Fatalf("external send payload stored in non-blocking select = %s, want OpHeapAlloc", got)
	}
	if v := fn.Value(blockBufID); v.Op() != goir.OpHeapAlloc || !v.HasFlag(goir.FlagCrossSuspend) {
		t.Fatalf("blocking select descriptor = %s flags=%#x, want OpHeapAlloc|FlagCrossSuspend", v.Op(), v.Flags())
	}
	if v := fn.Value(blockPayloadID); v.Op() != goir.OpHeapAlloc || v.HasFlag(goir.FlagCrossSuspend) {
		t.Fatalf("external send payload stored in blocking select = %s flags=%#x, want escaping OpHeapAlloc without FlagCrossSuspend", v.Op(), v.Flags())
	}
}

func TestEscapeCallIndirectCalleeAndClosureEnvSoundness(t *testing.T) {
	p := goir.NewPackage("example.com/cb", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	cbSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)

	p.NewFunc("example.com/cb.forward", p.AddFuncType([]goir.TypeID{cbSig}, nil, directive.CallConvGo, false))
	p.NewFunc("example.com/cb.goodBody", cbSig)
	p.NewFunc("example.com/cb.leakBody", cbSig)
	symForward := p.AddSymbol("example.com/cb.forward")
	symGood := p.AddSymbol("example.com/cb.goodBody")
	symLeak := p.AddSymbol("example.com/cb.leakBody")

	fb := p.NewFuncBuilder("example.com/cb.Caller", p.AddFuncType(nil, nil, directive.CallConvGo, false))
	b0 := fb.NewBlock()

	// Good closure: env field 0 does not escape; forwarded to non-escaping callback runner.
	goodCell, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	goodCellID := goodCell[0].Arg(0).ID()
	goodClo, m2 := b0.AddMemOp(goir.OpMakeClosure, m1.ID(), 0, symGood, 0, []goir.TypeID{cbSig}, goodCell[0].ID())
	goodCloID := goodClo[0].Arg(0).ID()
	_, m3 := b0.AddCall(m2.ID(), symForward, nil, goodClo[0].ID())

	// Leaking closure: env field 0 escapes inside leakBody even though forward does not escape the funcval.
	leakCell, m4 := b0.AddMemOp(goir.OpHeapAlloc, m3.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	leakCellID := leakCell[0].Arg(0).ID()
	leakClo, m5 := b0.AddMemOp(goir.OpMakeClosure, m4.ID(), 0, symLeak, 0, []goir.TypeID{cbSig}, leakCell[0].ID())
	_, _ = b0.AddCall(m5.ID(), symForward, nil, leakClo[0].ID())
	b0.Set(goir.Ret())
	_ = p.AddFunc(fb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/cb",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/cb.Caller", IsRoot: true, DirectCalls: []string{"example.com/cb.forward", "example.com/cb.goodBody", "example.com/cb.leakBody"}},
			{Sym: "example.com/cb.forward", Escape: goir.LocalEscape{NoEscapeParamMask: 1}},
			{Sym: "example.com/cb.goodBody", Escape: goir.LocalEscape{EnvFieldNoEscapeMask: 1}},
			{Sym: "example.com/cb.leakBody", Escape: goir.LocalEscape{EnvFieldNoEscapeMask: 0}},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/cb"})

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	fn := work.Func("example.com/cb.Caller")
	if got := fn.Value(goodCellID).Op(); got != goir.OpAlloc {
		t.Fatalf("non-escaping forwarded closure capture = %s, want OpAlloc", got)
	}
	if !fn.Value(goodCloID).HasFlag(goir.FlagDStack) {
		t.Fatalf("non-escaping forwarded closure funcval missing FlagDStack")
	}
	if got := fn.Value(leakCellID).Op(); got != goir.OpHeapAlloc {
		t.Fatalf("capture escaping inside closure body = %s, want OpHeapAlloc", got)
	}
}

func TestEscapeStaticDeferVsLoopAndSuspendSoundness(t *testing.T) {
	p := goir.NewPackage("example.com/defesc", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)
	cbSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)

	p.NewFunc("example.com/defesc.clean", cbSig)
	p.NewFunc("example.com/defesc.susp", cbSig)
	symClean := p.AddSymbol("example.com/defesc.clean")
	symSusp := p.AddSymbol("example.com/defesc.susp")

	// 1. Non-loop, non-suspending OpDeferPush promotes capture + closure to stack.
	fb1 := p.NewFuncBuilder("example.com/defesc.StaticDefer", p.AddFuncType(nil, nil, directive.CallConvGo, false))
	b1 := fb1.NewBlock()
	c1, m1 := b1.AddMemOp(goir.OpHeapAlloc, fb1.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	c1ID := c1[0].Arg(0).ID()
	clo1, m2 := b1.AddMemOp(goir.OpMakeClosure, m1.ID(), 0, symClean, 0, []goir.TypeID{cbSig}, c1[0].ID())
	clo1ID := clo1[0].Arg(0).ID()
	_, m3 := b1.AddMemOp(goir.OpDeferPush, m2.ID(), 0, symClean, 0, nil, clo1[0].ID())
	_, _ = b1.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil)
	b1.Set(goir.Ret())
	_ = p.AddFunc(fb1)

	// 2. Loop-resident OpDeferPush must keep capture + closure on heap.
	fb2 := p.NewFuncBuilder("example.com/defesc.LoopDefer", p.AddFuncType([]goir.TypeID{boolT}, nil, directive.CallConvGo, false))
	l0, lHead, lBody, lExit := fb2.NewBlock(), fb2.NewBlock(), fb2.NewBlock(), fb2.NewBlock()
	l0.Set(goir.Plain(lHead.BlockID()))
	mPhi := lHead.AddPhi(p.MemType(), fb2.InitMem())
	lHead.Set(goir.If(fb2.Param(0), lBody.BlockID(), lExit.BlockID()))
	c2, lm1 := lBody.AddMemOp(goir.OpHeapAlloc, mPhi.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	c2ID := c2[0].Arg(0).ID()
	clo2, lm2 := lBody.AddMemOp(goir.OpMakeClosure, lm1.ID(), 0, symClean, 0, []goir.TypeID{cbSig}, c2[0].ID())
	_, lm3 := lBody.AddMemOp(goir.OpDeferPush, lm2.ID(), 0, symClean, 0, nil, clo2[0].ID())
	lBody.Set(goir.Plain(lHead.BlockID(), goir.PhiIncoming{Phi: mPhi.ID(), Value: lm3.ID()}))
	_, _ = lExit.AddMemOp(goir.OpDeferRun, mPhi.ID(), 0, 0, 0, nil)
	lExit.Set(goir.Ret())
	_ = p.AddFunc(fb2)

	// 3. Suspending caller must keep OpDeferPush capture on heap.
	fb3 := p.NewFuncBuilder("example.com/defesc.SuspCaller", p.AddFuncType(nil, nil, directive.CallConvGo, false))
	s0 := fb3.NewBlock()
	c3, sm1 := s0.AddMemOp(goir.OpHeapAlloc, fb3.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	c3ID := c3[0].Arg(0).ID()
	clo3, sm2 := s0.AddMemOp(goir.OpMakeClosure, sm1.ID(), 0, symClean, 0, []goir.TypeID{cbSig}, c3[0].ID())
	_, sm3 := s0.AddMemOp(goir.OpDeferPush, sm2.ID(), 0, symClean, 0, nil, clo3[0].ID())
	_, sm4 := s0.AddCall(sm3.ID(), symSusp, nil)
	_, _ = s0.AddMemOp(goir.OpDeferRun, sm4.ID(), 0, 0, 0, nil)
	s0.Set(goir.Ret())
	_ = p.AddFunc(fb3)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/defesc",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/defesc.StaticDefer", IsRoot: true, DirectCalls: []string{"example.com/defesc.clean"}},
			{Sym: "example.com/defesc.LoopDefer", IsRoot: true, DirectCalls: []string{"example.com/defesc.clean"}},
			{Sym: "example.com/defesc.SuspCaller", IsRoot: true, DirectCalls: []string{"example.com/defesc.clean", "example.com/defesc.susp"}},
			{Sym: "example.com/defesc.clean", Escape: goir.LocalEscape{EnvFieldNoEscapeMask: 1}},
			{Sym: "example.com/defesc.susp", LocalSuspend: true},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/defesc"})

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if got := work.Func("example.com/defesc.StaticDefer").Value(c1ID).Op(); got != goir.OpAlloc {
		t.Fatalf("StaticDefer capture = %s, want OpAlloc", got)
	}
	if !work.Func("example.com/defesc.StaticDefer").Value(clo1ID).HasFlag(goir.FlagDStack) {
		t.Fatalf("StaticDefer closure missing FlagDStack")
	}
	if got := work.Func("example.com/defesc.LoopDefer").Value(c2ID).Op(); got != goir.OpHeapAlloc {
		t.Fatalf("LoopDefer capture = %s, want OpHeapAlloc", got)
	}
	if got := work.Func("example.com/defesc.SuspCaller").Value(c3ID).Op(); got != goir.OpHeapAlloc {
		t.Fatalf("SuspCaller capture = %s, want OpHeapAlloc", got)
	}
}

func TestEscapeUnsafeSliceAliasLoadSoundness(t *testing.T) {
	p := goir.NewPackage("example.com/uslice", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	arrT := p.AddArrayType(ptrI64, 2)
	ptrArr := p.AddPointerType(arrT)
	ptrPtrI64 := p.AddPointerType(ptrI64)
	slicePtrI64 := p.AddSliceType(ptrI64)

	fb := p.NewFuncBuilder("example.com/uslice.LoadThroughView", p.AddFuncType(nil, []goir.TypeID{ptrI64}, directive.CallConvGo, false))
	b0 := fb.NewBlock()
	c0 := b0.AddConstInt(i64, 0)
	c2 := b0.AddConstInt(i64, 2)

	arr, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, arrT, []goir.TypeID{ptrArr})
	inner, m2 := b0.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	innerID := inner[0].Arg(0).ID()
	elem0 := b0.AddOp(goir.OpIndexAddr, ptrPtrI64, ssa.NoValue, 0, 0, 0, arr[0].ID(), c0.ID())
	_, m3 := b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, elem0.ID(), inner[0].ID())

	view, m4 := b0.AddMemOp(goir.OpIntrinsic, m3.ID(), 0, p.AddSymbol("unsafe.Slice"), 0, []goir.TypeID{slicePtrI64}, elem0.ID(), c2.ID())
	viewElem := b0.AddOp(goir.OpIndexAddr, ptrPtrI64, ssa.NoValue, 0, 0, 0, view[0].ID(), c0.ID())
	loaded, _ := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, viewElem.ID())
	b0.Set(goir.Ret(loaded[0].ID()))
	_ = p.AddFunc(fb)
	p.Freeze()

	work := p.Derive()
	if err := escape.Run(work, nil, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if got := work.Func("example.com/uslice.LoadThroughView").Value(innerID).Op(); got != goir.OpHeapAlloc {
		t.Fatalf("inner pointer returned via unsafe.Slice view = %s, want OpHeapAlloc", got)
	}
}

func TestEscapeContentEscapeAndPointerArithSoundness(t *testing.T) {
	p := goir.NewPackage("example.com/ce", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	uptr := p.AddBasicType(goir.TypeUnsafePtr)
	uptrInt := p.AddBasicType(goir.TypeUintptr)
	ptrI64 := p.AddPointerType(i64)
	boxT := p.AddStructType("example.com/ce.Box", []goir.FieldDesc{
		{Name: "P", TypeID: ptrI64, Offset: 0},
	})
	ptrBox := p.AddPointerType(boxT)
	ptrPtrI64 := p.AddPointerType(ptrI64)

	p.NewFunc("example.com/ce.LeakElem", p.AddFuncType([]goir.TypeID{ptrBox}, nil, directive.CallConvGo, false))
	p.NewFunc("example.com/ce.ReadElem", p.AddFuncType([]goir.TypeID{ptrBox}, nil, directive.CallConvGo, false))
	p.NewFunc("example.com/ce.SinkPtr", p.AddFuncType([]goir.TypeID{uptr}, nil, directive.CallConvGo, false))
	symLeak := p.AddSymbol("example.com/ce.LeakElem")
	symRead := p.AddSymbol("example.com/ce.ReadElem")
	symSink := p.AddSymbol("example.com/ce.SinkPtr")

	fb := p.NewFuncBuilder("example.com/ce.Caller", p.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false))
	b0 := fb.NewBlock()
	c8 := b0.AddConstInt(uptrInt, 8)

	// (1) ContentEscapeParamMask=1: outer Box stays on stack (OpAlloc), while
	// inner pointer stored into Box.P MUST escape to heap (OpHeapAlloc).
	boxLeak, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, boxT, []goir.TypeID{ptrBox})
	boxLeakID := boxLeak[0].Arg(0).ID()
	innerLeak, m2 := b0.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	innerLeakID := innerLeak[0].Arg(0).ID()
	fldLeak := b0.AddOp(goir.OpFieldAddr, ptrPtrI64, ssa.NoValue, 0, 0, 0, boxLeak[0].ID())
	_, m3 := b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, fldLeak.ID(), innerLeak[0].ID())
	_, m4 := b0.AddCall(m3.ID(), symLeak, nil, boxLeak[0].ID())

	// (2) ContentEscapeParamMask=0: both outer Box and inner pointer stay on stack.
	boxRead, m5 := b0.AddMemOp(goir.OpHeapAlloc, m4.ID(), 0, 0, boxT, []goir.TypeID{ptrBox})
	boxReadID := boxRead[0].Arg(0).ID()
	innerRead, m6 := b0.AddMemOp(goir.OpHeapAlloc, m5.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	innerReadID := innerRead[0].Arg(0).ID()
	fldRead := b0.AddOp(goir.OpFieldAddr, ptrPtrI64, ssa.NoValue, 0, 0, 0, boxRead[0].ID())
	_, m7 := b0.AddMemOp(goir.OpStore, m6.ID(), 0, 0, 0, nil, fldRead.ID(), innerRead[0].ID())
	_, m8 := b0.AddCall(m7.ID(), symRead, nil, boxRead[0].ID())

	// (3) Safe pointer arithmetic: unsafe.Pointer(uintptr(unsafe.Pointer(x)) + 8)
	// dereferenced locally keeps x on stack.
	safeObj, m9 := b0.AddMemOp(goir.OpHeapAlloc, m8.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	safeObjID := safeObj[0].Arg(0).ID()
	safeU := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, safeObj[0].ID())
	safeI := b0.AddOp(goir.OpConvert, uptrInt, ssa.NoValue, 0, 0, uptrInt, safeU.ID())
	safeAdd := b0.AddOp(goir.OpAdd, uptrInt, ssa.NoValue, 0, 0, 0, safeI.ID(), c8.ID())
	safeBack := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, safeAdd.ID())
	safeTyped := b0.AddOp(goir.OpConvert, ptrI64, ssa.NoValue, 0, 0, ptrI64, safeBack.ID())
	ldVal, m10 := b0.AddMemOp(goir.OpLoad, m9.ID(), 0, 0, 0, []goir.TypeID{i64}, safeTyped.ID())

	// (4) Leaking pointer arithmetic: passing reconstructed pointer to escaping
	// sink MUST keep obj on heap.
	leakObj, m11 := b0.AddMemOp(goir.OpHeapAlloc, m10.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	leakObjID := leakObj[0].Arg(0).ID()
	leakU := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, leakObj[0].ID())
	leakI := b0.AddOp(goir.OpConvert, uptrInt, ssa.NoValue, 0, 0, uptrInt, leakU.ID())
	leakAdd := b0.AddOp(goir.OpAdd, uptrInt, ssa.NoValue, 0, 0, 0, leakI.ID(), c8.ID())
	leakBack := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, leakAdd.ID())
	_, _ = b0.AddCall(m11.ID(), symSink, nil, leakBack.ID())

	b0.Set(goir.Ret(ldVal[0].ID()))
	_ = p.AddFunc(fb)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/ce",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/ce.Caller", IsRoot: true, DirectCalls: []string{"example.com/ce.LeakElem", "example.com/ce.ReadElem", "example.com/ce.SinkPtr"}},
			{Sym: "example.com/ce.LeakElem", Escape: goir.LocalEscape{NoEscapeParamMask: 1, ContentEscapeParamMask: 1}},
			{Sym: "example.com/ce.ReadElem", Escape: goir.LocalEscape{NoEscapeParamMask: 1}},
			{Sym: "example.com/ce.SinkPtr", Escape: goir.LocalEscape{}},
		},
	}}, ipa.PlanOptions{EntryID: "example.com/ce"})

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	fn := work.Func("example.com/ce.Caller")
	if got := fn.Value(boxLeakID).Op(); got != goir.OpAlloc {
		t.Fatalf("boxLeak (NoEscape=1, ContentEscape=1) = %s, want OpAlloc", got)
	}
	if got := fn.Value(innerLeakID).Op(); got != goir.OpHeapAlloc {
		t.Fatalf("innerLeak stored in ContentEscape=1 container = %s, want OpHeapAlloc", got)
	}
	if got := fn.Value(boxReadID).Op(); got != goir.OpAlloc {
		t.Fatalf("boxRead (NoEscape=1, ContentEscape=0) = %s, want OpAlloc", got)
	}
	if got := fn.Value(innerReadID).Op(); got != goir.OpAlloc {
		t.Fatalf("innerRead stored in ContentEscape=0 container = %s, want OpAlloc", got)
	}
	if got := fn.Value(safeObjID).Op(); got != goir.OpAlloc {
		t.Fatalf("safeObj with local pointer arithmetic = %s, want OpAlloc", got)
	}
	if got := fn.Value(leakObjID).Op(); got != goir.OpHeapAlloc {
		t.Fatalf("leakObj leaked via pointer arithmetic = %s, want OpHeapAlloc", got)
	}
}
