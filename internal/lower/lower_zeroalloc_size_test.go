package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func countLIRCalls(fn *lir.Func, sym string) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == sym {
				n++
			}
		}
	}
	return n
}

func countLIROp(fn *lir.Func, op lir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			if b.Value(vi).Op == op {
				n++
			}
		}
	}
	return n
}

func TestLowerFusedAppendMakeAndStackBufConvert(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/sliceopt", spec.WordSize(), spec.PtrSize())
	u8 := pkg.AddBasicType(goir.TypeUint8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	ptrI64 := pkg.AddPointerType(i64)
	strT := pkg.AddBasicType(goir.TypeString)
	bytesT := pkg.AddSliceType(u8)
	ptrsT := pkg.AddSliceType(ptrI64)
	emptyStructT := pkg.AddStructType("", nil)
	emptiesT := pkg.AddSliceType(emptyStructT)

	// 1. Fused append(s, make([]byte, len, cap)...) -> single growsliceNoScan + memset + bounds guard.
	sigB := pkg.AddFuncType([]goir.TypeID{bytesT, i64, i64}, []goir.TypeID{bytesT}, directive.CallConvGo, false)
	fbB := pkg.NewFuncBuilder("example.com/sliceopt.GrowBytes", sigB)
	b0 := fbB.NewBlock()
	mkB, m1 := b0.AddMemOp(goir.OpSliceMake, fbB.InitMem(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbB.Param(1), fbB.Param(2))
	appB, _ := b0.AddMemOp(goir.OpSliceAppend, m1.ID(), 1, 0, 0, []goir.TypeID{bytesT}, fbB.Param(0), mkB[0].ID())
	b0.Set(goir.Ret(appB[0].ID()))
	pkg.AddFunc(fbB)

	// 2. Fused append(ptrs, make([]*int64, n)...) -> growslice + gcWriteBarrierRange on in-place zeroing.
	sigP := pkg.AddFuncType([]goir.TypeID{ptrsT, i64}, []goir.TypeID{ptrsT}, directive.CallConvGo, false)
	fbP := pkg.NewFuncBuilder("example.com/sliceopt.GrowPtrs", sigP)
	pb0 := fbP.NewBlock()
	mkP, pm1 := pb0.AddMemOp(goir.OpSliceMake, fbP.InitMem(), 0, 0, ptrsT, []goir.TypeID{ptrsT}, fbP.Param(1))
	appP, _ := pb0.AddMemOp(goir.OpSliceAppend, pm1.ID(), 1, 0, 0, []goir.TypeID{ptrsT}, fbP.Param(0), mkP[0].ID())
	pb0.Set(goir.Ret(appP[0].ID()))
	pkg.AddFunc(fbP)

	// 3. Fused append(empties, make([]struct{}, n)...) -> zero-sized elemSz==0 path.
	sigE := pkg.AddFuncType([]goir.TypeID{emptiesT, i64}, []goir.TypeID{emptiesT}, directive.CallConvGo, false)
	fbE := pkg.NewFuncBuilder("example.com/sliceopt.GrowEmpty", sigE)
	eb0 := fbE.NewBlock()
	mkE, em1 := eb0.AddMemOp(goir.OpSliceMake, fbE.InitMem(), 0, 0, emptiesT, []goir.TypeID{emptiesT}, fbE.Param(1))
	appE, _ := eb0.AddMemOp(goir.OpSliceAppend, em1.ID(), 1, 0, 0, []goir.TypeID{emptiesT}, fbE.Param(0), mkE[0].ID())
	eb0.Set(goir.Ret(appE[0].ID()))
	pkg.AddFunc(fbE)

	// 4. FlagStackBuf []byte("const"), []byte(""), dynamic []byte(s), dynamic string(b),
	//    dynamic-len stack make([]byte, n, 32), and internal/abi.NoEscape identity.
	pkg.NewFunc("internal/abi.NoEscape", pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{uptr}, directive.CallConvGo, false))
	symNoEsc := pkg.InternSymbol("internal/abi.NoEscape")

	sigC := pkg.AddFuncType([]goir.TypeID{strT, bytesT, i64, uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbC := pkg.NewFuncBuilder("example.com/sliceopt.StackConverts", sigC)
	cb0 := fbC.NewBlock()
	cm := fbC.InitMem()
	lit := cb0.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("hello world"), 0)
	bconv, cm1 := cb0.AddMemOp(goir.OpConvert, cm, 0, 0, bytesT, []goir.TypeID{bytesT}, lit.ID())
	bconv[0].Arg(0).AddFlags(goir.FlagStackBuf)
	emptyLit := cb0.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol(""), 0)
	econv, cm2 := cb0.AddMemOp(goir.OpConvert, cm1.ID(), 0, 0, bytesT, []goir.TypeID{bytesT}, emptyLit.ID())
	econv[0].Arg(0).AddFlags(goir.FlagStackBuf)
	dconv, cm3 := cb0.AddMemOp(goir.OpConvert, cm2.ID(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbC.Param(0))
	dconv[0].Arg(0).AddFlags(goir.FlagStackBuf)
	sconv, cm4 := cb0.AddMemOp(goir.OpConvert, cm3.ID(), 0, 0, strT, []goir.TypeID{strT}, fbC.Param(1))
	sconv[0].Arg(0).AddFlags(goir.FlagStackBuf)
	mkDyn, cm5 := cb0.AddMemOp(goir.OpSliceMake, cm4.ID(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbC.Param(2), cb0.AddConstInt(i64, 32).ID())
	mkDyn[0].Arg(0).AddFlags(goir.FlagDStack)
	_, _ = cb0.AddCall(cm5.ID(), symNoEsc, []goir.TypeID{uptr}, fbC.Param(3))
	l1 := cb0.AddOp(goir.OpSliceLen, i64, ssa.NoValue, 0, 0, 0, bconv[0].ID())
	l2 := cb0.AddOp(goir.OpSliceLen, i64, ssa.NoValue, 0, 0, 0, econv[0].ID())
	l3 := cb0.AddOp(goir.OpSliceLen, i64, ssa.NoValue, 0, 0, 0, dconv[0].ID())
	l4 := cb0.AddOp(goir.OpStringLen, i64, ssa.NoValue, 0, 0, 0, sconv[0].ID())
	l5 := cb0.AddOp(goir.OpSliceLen, i64, ssa.NoValue, 0, 0, 0, mkDyn[0].ID())
	s1 := cb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, l1.ID(), l2.ID())
	s2 := cb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, l3.ID(), l4.ID())
	s3 := cb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), s2.ID())
	cb0.Set(goir.Ret(cb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s3.ID(), l5.ID()).ID()))
	pkg.AddFunc(fbC)

	pkg.Freeze()
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	fnB := cgu.Func("example.com/sliceopt.GrowBytes")
	if got := countLIRCalls(fnB, "runtime.growsliceNoScan"); got != 1 {
		t.Fatalf("GrowBytes growsliceNoScan count = %d, want 1", got)
	}
	if got := countLIROp(fnB, lir.OpMemset); got == 0 {
		t.Fatal("GrowBytes expected OpMemset for in-place tail zeroing")
	}

	fnP := cgu.Func("example.com/sliceopt.GrowPtrs")
	if got := countLIRCalls(fnP, "runtime.growslice"); got != 1 {
		t.Fatalf("GrowPtrs growslice count = %d, want 1", got)
	}
	if got := countLIRCalls(fnP, "runtime.gcWriteBarrierRange"); got != 1 {
		t.Fatalf("GrowPtrs expected 1 runtime.gcWriteBarrierRange for pointer tail zeroing, got %d", got)
	}

	fnE := cgu.Func("example.com/sliceopt.GrowEmpty")
	if got := countLIRCalls(fnE, "runtime.growsliceNoScan"); got != 1 {
		t.Fatalf("GrowEmpty growsliceNoScan count = %d, want 1", got)
	}

	fnC := cgu.Func("example.com/sliceopt.StackConverts")
	if got := countLIRCalls(fnC, "internal/abi.NoEscape"); got != 0 {
		t.Fatalf("internal/abi.NoEscape should lower to identity (0 calls), got %d", got)
	}
	if got := countLIRCalls(fnC, "runtime.stringtoslicebyte"); got != 1 {
		t.Fatalf("StackConverts expected 1 fallback stringtoslicebyte (for dynamic >64B path only), got %d", got)
	}
	if got := countLIRCalls(fnC, "runtime.slicebytetostring"); got != 1 {
		t.Fatalf("StackConverts expected 1 fallback slicebytetostring (for dynamic >64B path only), got %d", got)
	}
	if got := countLIRCalls(fnC, "runtime.makeslice"); got != 1 {
		t.Fatalf("StackConverts expected 1 trap-path makeslice guard for dynamic-len stack slice, got %d", got)
	}
}

// TestLowerShadowConstStringNoOverflowAndCmpStringUnpack verifies two soundness
// invariants exposed by cross-package inlining + zero-copy string->[]byte:
//  1. A live OpConstString ({ptr,i64}) kept across a safepoint via registerBaseOf
//     must extract only its pointer field (PhysPtr) into the shadow frame slot,
//     never storing a 16-byte struct into an 8-byte shadow slot.
//  2. An inlined 2-arg OpCall "runtime.cmpstring"(string, string) must unpack
//     to the canonical 4-arg (ptr, word, ptr, word) ABI so Darwin arm64 never
//     widens the external declaration to variadic `(...)`.
func TestLowerShadowConstStringNoOverflowAndCmpStringUnpack(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("example.com/shadowstr", 8, 8)
	strT := pkg.AddBasicType(goir.TypeString)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	bsT := pkg.AddSliceType(u8)

	sigUse := pkg.AddFuncType([]goir.TypeID{bsT}, nil, directive.CallConvGo, false)
	pkg.NewFunc("example.com/shadowstr.Consume", sigUse)
	symUse := pkg.InternSymbol("example.com/shadowstr.Consume")

	sigPing := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("example.com/shadowstr.Ping", sigPing)
	symPing := pkg.InternSymbol("example.com/shadowstr.Ping")

	sigCmp := pkg.AddFuncType([]goir.TypeID{strT, strT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("runtime.cmpstring", sigCmp)
	symCmp := pkg.InternSymbol("runtime.cmpstring")

	sigF := pkg.AddFuncType([]goir.TypeID{strT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/shadowstr.Check", sigF)
	b0 := fb.NewBlock()
	cs := b0.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("Hello "), 0)
	bs, m1 := b0.AddMemOp(goir.OpConvert, fb.InitMem(), 0, 0, bsT, []goir.TypeID{bsT}, cs.ID())
	bs[0].Arg(0).AddFlags(goir.FlagDStack)
	_, m2 := b0.AddCall(m1.ID(), symPing, nil)
	_, m3 := b0.AddCall(m2.ID(), symUse, nil, bs[0].ID())
	cmpRes, _ := b0.AddCall(m3.ID(), symCmp, []goir.TypeID{i64}, cs.ID(), fb.Param(0))
	b0.Set(goir.Ret(cmpRes[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/shadowstr.Check")
	if fn == nil {
		t.Fatal("missing lowered function Check")
	}
	var shadowFrame ssa.ValueID
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpStackAlloc && v.AuxSym == "gc_shadow_frame" {
				shadowFrame = v.ID
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.cmpstring" {
				wantCmpArgs := 4
				if lower.TargetSupportsSwiftSelfTLS(spec) {
					wantCmpArgs = 5
				}
				if v.NumArgs() != wantCmpArgs {
					t.Fatalf("expected unpacked %d-arg runtime.cmpstring call, got %d args", wantCmpArgs, v.NumArgs())
				}
			}
		}
	}
	if shadowFrame != ssa.NoValue {
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpStore && v.NumArgs() == 2 {
					dst := fn.Value(v.ArgID(0))
					if dst.Op == lir.OpFieldPtr && dst.NumArgs() == 1 && dst.ArgID(0) == shadowFrame && dst.AuxInt >= 16 && dst.AuxSym == "" {
						valT := cgu.Type(fn.Value(v.ArgID(1)).TypeID)
						if valT.Kind() != lir.PhysPtr {
							t.Fatalf("shadow slot store wrote non-PhysPtr type %s (%v) at offset %d", valT.Kind(), valT, dst.AuxInt)
						}
					}
				}
			}
		}
	}
}

// TestLowerFusedAppendSkipsMemoryTypedExtraUseAndInvokesUnderDefer guards two
// soundness invariants in scanFusedAppendMakes / lowerFusedAppendMake:
//  1. A make([]byte, n) consumed by BOTH append(s, x...) AND a void call sink(x)
//     (which is IsMemory()==true in GoIR) has 2 data uses and MUST NOT fuse.
//  2. A fused append(s, make([]byte, n)...) inside a defer-bearing function
//     MUST lower growsliceNoScan via BlockInvoke so panics unwind defers.
func TestLowerFusedAppendSkipsMemoryTypedExtraUseAndInvokesUnderDefer(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/fusesound", spec.WordSize(), spec.PtrSize())
	u8 := pkg.AddBasicType(goir.TypeUint8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	bytesT := pkg.AddSliceType(u8)

	sigSink := pkg.AddFuncType([]goir.TypeID{bytesT}, nil, directive.CallConvGo, false)
	pkg.NewFunc("example.com/fusesound.sink", sigSink)
	symSink := pkg.InternSymbol("example.com/fusesound.sink")

	sigCleanup := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("example.com/fusesound.cleanup", sigCleanup)
	symCleanup := pkg.InternSymbol("example.com/fusesound.cleanup")

	// 1. x := make([]byte, n); s = append(s, x...); sink(x) -> MUST NOT fuse.
	sigB := pkg.AddFuncType([]goir.TypeID{bytesT, i64}, []goir.TypeID{bytesT}, directive.CallConvGo, false)
	fbVoid := pkg.NewFuncBuilder("example.com/fusesound.UsedByVoidCall", sigB)
	vb0 := fbVoid.NewBlock()
	mkV, vm1 := vb0.AddMemOp(goir.OpSliceMake, fbVoid.InitMem(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbVoid.Param(1))
	appV, vm2 := vb0.AddMemOp(goir.OpSliceAppend, vm1.ID(), 1, 0, 0, []goir.TypeID{bytesT}, fbVoid.Param(0), mkV[0].ID())
	_, _ = vb0.AddCall(vm2.ID(), symSink, nil, mkV[0].ID())
	vb0.Set(goir.Ret(appV[0].ID()))
	pkg.AddFunc(fbVoid)

	// 2. defer cleanup(); return append(s, make([]byte, n)...) -> fused growsliceNoScan MUST use BlockInvoke.
	fbDef := pkg.NewFuncBuilder("example.com/fusesound.FusedWithDefer", sigB)
	db0 := fbDef.NewBlock()
	_, dm1 := db0.AddMemOp(goir.OpDeferPush, fbDef.InitMem(), 0, symCleanup, 0, nil)
	mkD, dm2 := db0.AddMemOp(goir.OpSliceMake, dm1.ID(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbDef.Param(1))
	appD, dm3 := db0.AddMemOp(goir.OpSliceAppend, dm2.ID(), 1, 0, 0, []goir.TypeID{bytesT}, fbDef.Param(0), mkD[0].ID())
	_, _ = db0.AddMemOp(goir.OpDeferRun, dm3.ID(), 0, 0, 0, nil)
	db0.Set(goir.Ret(appD[0].ID()))
	pkg.AddFunc(fbDef)

	pkg.Freeze()
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	fnVoid := cgu.Func("example.com/fusesound.UsedByVoidCall")
	if got := countLIRCalls(fnVoid, "runtime.makeslice"); got == 0 {
		t.Fatal("UsedByVoidCall fused make([]byte, n) despite live void-call consumer sink(x)")
	}

	fnDef := cgu.Func("example.com/fusesound.FusedWithDefer")
	checkedGrow := false
	for bi := range fnDef.NumBlocks() {
		b := fnDef.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.growsliceNoScan" && !v.HasFlag(lir.FlagNoUnwind) && blockEndsWithRetFlagUnwind(fnDef, b) {
				checkedGrow = true
			}
		}
	}
	if !checkedGrow {
		t.Fatal("FusedWithDefer must guard runtime.growsliceNoScan with Return-Flag unwind branch")
	}
}

// TestLowerTransientResumeRetSlotThroughPhi verifies that collectTransientResumeRetSlots
// recognizes b0 pointer retSlots merged through bDrive's OpPhi before a hoisted
// FlagDirectCall OpCallIndirect, keeping them out of ShadowFrame.Ranges.
func TestLowerTransientResumeRetSlotThroughPhi(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/resphi", spec.WordSize(), spec.PtrSize())
	i32 := pkg.AddBasicType(goir.TypeInt32)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	ptrI64 := pkg.AddPointerType(i64)
	ptrPtrI64 := pkg.AddPointerType(ptrI64)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrStr := pkg.AddPointerType(strT)
	resSig := pkg.AddFuncType([]goir.TypeID{uptr, uptr, uptr}, []goir.TypeID{i32}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("example.com/resphi.F$resume", resSig)
	fb.SetPolicy(goir.PolicyCoroResume)
	b0 := fb.NewBlock()
	bPick1 := fb.NewBlock()
	bPick2 := fb.NewBlock()
	bDrive := fb.NewBlock()
	bDone := fb.NewBlock()

	s1, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	s2, m2 := b0.AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, strT, []goir.TypeID{ptrStr})
	c1 := b0.AddConstInt(i32, 1)
	b0.Set(goir.Switch(c1.ID(), bPick2.BlockID(), goir.SwitchCase{Value: 1, Target: bPick1.BlockID()}))

	p1 := bPick1.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, s1[0].ID())
	bPick1.Set(goir.Plain(bDrive.BlockID()))
	p2 := bPick2.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, s2[0].ID())
	bPick2.Set(goir.Plain(bDrive.BlockID()))

	retArg := bDrive.AddPhi(uptr, p1.ID(), p2.ID())
	fnPtr := bDrive.AddOp(goir.OpConvert, resSig, ssa.NoValue, 0, 0, resSig, fb.Param(1))
	stRes, m3 := bDrive.AddMemOp(goir.OpCallIndirect, m2.ID(), 0, 0, 0, []goir.TypeID{i32}, fnPtr.ID(), fb.Param(0), fb.Param(1), retArg.ID())
	stRes[0].Arg(0).AddFlags(goir.FlagDirectCall)
	bDrive.Set(goir.Plain(bDone.BlockID()))

	_, _ = bDone.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, s1[0].ID())
	bDone.Set(goir.Ret(stRes[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/resphi.F$resume")
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpFieldPtr && v.AuxSym == "shadow.range.base" {
				t.Fatal("transient $resume retSlots merged via OpPhi must NOT register ShadowFrame.Ranges")
			}
		}
	}
}

// TestLowerTransientResumeRetSlotDisqualifiedGuards verifies that $resume b0
// OpAlloc slots used across a safepoint, stored into, passed to a non-direct
// OpCallIndirect, or returned as a control are properly disqualified and still
// registered in ShadowFrame.Ranges.
func TestLowerTransientResumeRetSlotDisqualifiedGuards(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/resdisq", spec.WordSize(), spec.PtrSize())
	i32 := pkg.AddBasicType(goir.TypeInt32)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	ptrI64 := pkg.AddPointerType(i64)
	ptrPtrI64 := pkg.AddPointerType(ptrI64)
	resSig := pkg.AddFuncType([]goir.TypeID{uptr, uptr, uptr}, []goir.TypeID{i32}, directive.CallConvGo, false)
	pkg.NewFunc("example.com/resdisq.Ping", pkg.AddFuncType(nil, nil, directive.CallConvGo, false))
	symPing := pkg.InternSymbol("example.com/resdisq.Ping")

	fb := pkg.NewFuncBuilder("example.com/resdisq.G$resume", resSig)
	fb.SetPolicy(goir.PolicyCoroResume)
	b0 := fb.NewBlock()
	bA := fb.NewBlock()
	bB := fb.NewBlock()
	bJoin := fb.NewBlock()

	// sLoadAfterSP: loaded after a safepoint -> disqualified.
	// sStored: stored into directly -> disqualified.
	// sNonDirect: passed to non-FlagDirectCall OpCallIndirect -> disqualified.
	sLoadAfterSP, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	sStored, m2 := b0.AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	sNonDirect, m3 := b0.AddMemOp(goir.OpAlloc, m2.ID(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	c1 := b0.AddConstInt(i32, 1)
	b0.Set(goir.Switch(c1.ID(), bB.BlockID(), goir.SwitchCase{Value: 1, Target: bA.BlockID()}))

	pa := bA.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, sNonDirect[0].ID())
	bA.Set(goir.Plain(bJoin.BlockID()))
	pb := bB.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, sNonDirect[0].ID())
	bB.Set(goir.Plain(bJoin.BlockID()))

	// Duplicate owner merged in OpPhi + passed to non-FlagDirectCall OpCallIndirect.
	dupPhi := bJoin.AddPhi(uptr, pa.ID(), pb.ID())
	_, m4 := bJoin.AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, sStored[0].ID(), bJoin.AddConstNil(ptrI64).ID())
	fnPtr := bJoin.AddOp(goir.OpConvert, resSig, ssa.NoValue, 0, 0, resSig, fb.Param(1))
	_, m5 := bJoin.AddMemOp(goir.OpCallIndirect, m4.ID(), 0, 0, 0, []goir.TypeID{i32}, fnPtr.ID(), fb.Param(0), fb.Param(1), dupPhi.ID())
	_, m6 := bJoin.AddCall(m5.ID(), symPing, nil)
	_, _ = bJoin.AddMemOp(goir.OpLoad, m6.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, sLoadAfterSP[0].ID())
	bJoin.Set(goir.Ret(bJoin.AddConstInt(i32, 0).ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fn := cgu.Func("example.com/resdisq.G$resume")
	ranges := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpFieldPtr && v.AuxSym == "shadow.range.base" {
				ranges++
			}
		}
	}
	if ranges < 3 {
		t.Fatalf("expected all 3 disqualified $resume retSlots in ShadowFrame.Ranges, got %d", ranges)
	}
}

func TestNoUnwindOmitsUWTableAndBacktracePreservesIt(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Proven non-panicking leaf gets nounwind without uwtable; panicking func keeps uwtable.
	pkg := goir.NewPackage("example.com/nounwind", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	fbLeaf := pkg.NewFuncBuilder("example.com/nounwind.PureAdd", pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false))
	b0 := fbLeaf.NewBlock()
	b0.Set(goir.Ret(b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, fbLeaf.Param(0), b0.AddConstInt(i64T, 1).ID()).ID()))
	pkg.AddFunc(fbLeaf)

	ptrI64 := pkg.AddPointerType(i64T)
	fbPan := pkg.NewFuncBuilder("example.com/nounwind.MayTrap", pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false))
	pb0 := fbPan.NewBlock()
	chk := pb0.AddOp(goir.OpNilCheck, pkg.MemType(), fbPan.InitMem(), 0, 0, 0, fbPan.Param(0))
	pb0.Set(goir.Ret(pb0.AddOp(goir.OpLoad, i64T, chk.ID(), 0, 0, 0, fbPan.Param(0)).ID()))
	pkg.AddFunc(fbPan)

	anyT := pkg.AddInterfaceType("any", nil)
	fbExp := pkg.NewFuncBuilder("example.com/nounwind.MayPanic", pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false))
	eb0 := fbExp.NewBlock()
	zero64 := eb0.AddConstInt(i64T, 0)
	cond := eb0.AddOp(goir.OpCmpLT, pkg.AddBasicType(goir.TypeBool), ssa.NoValue, 0, 0, 0, fbExp.Param(0), zero64.ID())
	ebTrap := fbExp.NewBlock()
	ebOK := fbExp.NewBlock()
	eb0.Set(goir.If(cond.ID(), ebTrap.BlockID(), ebOK.BlockID()))
	nilAny := ebTrap.AddOp(goir.OpConstZero, anyT, ssa.NoValue, 0, 0, 0)
	_, _ = ebTrap.AddMemOp(goir.OpPanic, fbExp.InitMem(), 0, 0, 0, nil, nilAny.ID())
	ebTrap.Set(goir.Unreachable())
	ebOK.Set(goir.Ret(fbExp.Param(0)))
	pkg.AddFunc(fbExp)
	pkg.SetSummary(goir.ComputeSummary(pkg))
	pkg.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/nounwind"})
	cgu, err := lower.Run(pkg, facts, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if !cgu.Func("example.com/nounwind.PureAdd").Spec.HasAttr(lir.AttrNoUnwind) ||
		!cgu.Func("example.com/nounwind.MayTrap").Spec.HasAttr(lir.AttrNoUnwind) ||
		!cgu.Func("example.com/nounwind.MayPanic").Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatal("PureAdd, MayTrap, and MayPanic must all carry AttrNoUnwind")
	}
	if countCallSym(cgu.Func("example.com/nounwind.MayTrap"), "runtime.checkNil") != 0 ||
		countCallSym(cgu.Func("example.com/nounwind.MayTrap"), "runtime.panicNil") != 0 {
		t.Fatal("MayTrap (*p) must elide explicit nil checks via implicit HW nil check")
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	attrGroups, fnGroup := map[string]string{}, map[string]string{}
	for _, line := range strings.Split(ir, "\n") {
		if strings.HasPrefix(line, "attributes #") {
			if eq := strings.Index(line, " = "); eq > 0 {
				attrGroups[line[len("attributes "):eq]] = line[eq+3:]
			}
		}
		if strings.HasPrefix(line, "define ") {
			for _, sym := range []string{"example.com/nounwind.PureAdd", "example.com/nounwind.MayTrap", "example.com/nounwind.MayPanic"} {
				if strings.Contains(line, `"`+sym+`"`) {
					if idx := strings.LastIndex(line, " #"); idx >= 0 {
						rest := line[idx+1:]
						if sp := strings.IndexByte(rest, ' '); sp > 0 {
							fnGroup[sym] = rest[:sp]
						}
					}
				}
			}
		}
	}
	if a := attrGroups[fnGroup["example.com/nounwind.PureAdd"]]; !strings.Contains(a, "nounwind") || strings.Contains(a, "uwtable") {
		t.Fatalf("PureAdd attrs = %q, want nounwind without uwtable", a)
	}
	if a := attrGroups[fnGroup["example.com/nounwind.MayPanic"]]; !strings.Contains(a, "nounwind") || strings.Contains(a, "uwtable") {
		t.Fatalf("MayPanic attrs = %q, want nounwind without uwtable under Tier-2 Return-Flag", a)
	}
	if a := attrGroups[fnGroup["example.com/nounwind.MayTrap"]]; !strings.Contains(a, "nounwind") || !strings.Contains(a, "uwtable(async)") {
		t.Fatalf("MayTrap (implicit HW nil check) attrs = %q, want nounwind uwtable(async)", a)
	}

	// 2. _Unwind_Backtrace caller keeps MayPanic=true and omits AttrNoUnwind.
	rtPkg := goir.NewPackage("runtime", 8, 8)
	ptrT, i32T := rtPkg.AddBasicType(goir.TypeUnsafePtr), rtPkg.AddBasicType(goir.TypeInt32)
	btSig := rtPkg.AddFuncType([]goir.TypeID{ptrT, ptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	fb := rtPkg.NewFuncBuilder("runtime.ehBacktrace", btSig)
	res, _ := fb.NewBlock().AddMemOp(goir.OpForeignCall, fb.InitMem(), 0, rtPkg.InternSymbol("_Unwind_Backtrace"), 0, []goir.TypeID{i32T}, fb.Param(0), fb.Param(1))
	res[0].Arg(0).AddFlags(goir.FlagNonBlock)
	fb.Block(0).Set(goir.Ret(res[0].ID()))
	rtPkg.AddFunc(fb)
	cfb := rtPkg.NewFuncBuilder("runtime.Callers", btSig)
	cres, _ := cfb.NewBlock().AddCall(cfb.InitMem(), rtPkg.InternSymbol("runtime.ehBacktrace"), []goir.TypeID{i32T}, cfb.Param(0), cfb.Param(1))
	cfb.Block(0).Set(goir.Ret(cres[0].ID()))
	rtPkg.AddFunc(cfb)
	rtPkg.SetSummary(goir.ComputeSummary(rtPkg))
	rtPkg.Freeze()

	rtFacts := ipa.Analyze([]*goir.RawSummary{rtPkg.Summary()}, ipa.PlanOptions{})
	if !rtFacts.Func("runtime.ehBacktrace").MayPanic() || !rtFacts.Func("runtime.Callers").MayPanic() {
		t.Fatal("ehBacktrace and Callers must remain MayPanic=true")
	}
	rtCGU, err := lower.Run(rtPkg, rtFacts, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run runtime: %v", err)
	}
	for _, sym := range []string{"runtime.ehBacktrace", "runtime.Callers"} {
		if fn := rtCGU.Func(sym); fn == nil || fn.Spec.HasAttr(lir.AttrNoUnwind) {
			t.Fatalf("%s must not carry AttrNoUnwind", sym)
		}
	}
}

func TestFuncAttrsNoMinSizeOnHotStdlibAndResume(t *testing.T) {
	pkg := goir.NewPackage("text/template", 8, 8)
	i64T, i32T := pkg.AddBasicType(goir.TypeInt64), pkg.AddBasicType(goir.TypeInt32)
	strT, uptrT := pkg.AddBasicType(goir.TypeString), pkg.AddBasicType(goir.TypeUnsafePtr)
	helperSig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	pkg.NewFunc("text/template.step", helperSig)
	symStep := pkg.AddSymbol("text/template.step")

	// Hot stdlib loop: no AttrMinSize/AttrOptSize/AttrCold.
	fbHot := pkg.NewFuncBuilder("(*text/template.state).walk", helperSig)
	hb0, hbLoop, hbExit := fbHot.NewBlock(), fbHot.NewBlock(), fbHot.NewBlock()
	hb0.Set(goir.Plain(hbLoop.BlockID()))
	mPhi := hbLoop.AddPhi(pkg.MemType(), fbHot.InitMem())
	r1, m1 := hbLoop.AddCall(mPhi.ID(), symStep, []goir.TypeID{i64T}, fbHot.Param(0))
	r2, m2 := hbLoop.AddCall(m1.ID(), symStep, []goir.TypeID{i64T}, r1[0].ID())
	cond := hbLoop.AddOp(goir.OpCmpGT, pkg.AddBasicType(goir.TypeBool), ssa.NoValue, 0, 0, 0, r2[0].ID(), hbLoop.AddConstInt(i64T, 0).ID())
	hbLoop.Set(goir.If(cond.ID(), hbLoop.BlockID(), hbExit.BlockID()).WithEdgePhis(0, goir.PhiIncoming{Phi: mPhi.ID(), Value: m2.ID()}))
	hbExit.Set(goir.Ret(r2[0].ID()))
	pkg.AddFunc(fbHot)

	// Cold Error(), init, $deferUnwind.
	fbErr := pkg.NewFuncBuilder("(text/template.ExecError).Error", pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false))
	eb := fbErr.NewBlock()
	eb.Set(goir.Ret(eb.AddOp(goir.OpConstZero, strT, ssa.NoValue, 0, 0, 0).ID()))
	pkg.AddFunc(fbErr)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	for _, sym := range []string{"text/template.init", "text/template.foo$deferUnwind"} {
		fb := pkg.NewFuncBuilder(sym, voidSig)
		if strings.HasSuffix(sym, "$deferUnwind") {
			fb.SetPolicy(goir.PolicyWrapper)
		}
		fb.NewBlock().Set(goir.Ret())
		pkg.AddFunc(fb)
	}

	// Acyclic multi-site $resume vs NoInline $resume vs hot loop $resume.
	resSig := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	fbBig := pkg.NewFuncBuilder("text/template.big$resume", resSig)
	fbBig.SetPolicy(goir.PolicyCoroResume)
	prev := fbBig.NewBlock()
	for range 10 {
		next := fbBig.NewBlock()
		prev.Set(goir.Plain(next.BlockID()))
		prev = next
	}
	prev.Set(goir.Ret(prev.AddConstInt(i32T, 0).ID()))
	pkg.AddFunc(fbBig)
	pkg.SetCoroFrameMeta("text/template.big", goir.CoroFrameMeta{Size: 64, NumSites: 4})

	fbNI := pkg.NewFuncBuilder("text/template.ni$resume", resSig)
	fbNI.SetPolicy(goir.PolicyNoInline | goir.PolicyCoroResume)
	nb := fbNI.NewBlock()
	nb.Set(goir.Ret(nb.AddConstInt(i32T, 0).ID()))
	pkg.AddFunc(fbNI)

	fbLoop := pkg.NewFuncBuilder("text/template.hotloop$resume", resSig)
	fbLoop.SetPolicy(goir.PolicyCoroResume)
	lb := fbLoop.NewBlock()
	lb.Set(goir.Ret(lb.AddConstInt(i32T, 0).ID()))
	pkg.AddFunc(fbLoop)
	pkg.SetCoroFrameMeta("text/template.hotloop", goir.CoroFrameMeta{Size: 32, NumSites: 1, HasLoopSuspend: true})
	pkg.Freeze()

	spec, _ := target.Resolve("darwin", "arm64", "")
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if cgu.Func("(*text/template.state).walk").Spec.Attr&(lir.AttrMinSize|lir.AttrOptSize|lir.AttrCold) != 0 {
		t.Fatal("hot stdlib walk got unexpected cold/size attrs")
	}
	wantCold := lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize
	if cgu.Func("(text/template.ExecError).Error").Spec.Attr&wantCold != wantCold {
		t.Fatal("Error() missing cold/size attrs")
	}
	for _, sym := range []string{"text/template.init", "text/template.foo$deferUnwind"} {
		if cgu.Func(sym).Spec.Attr&(wantCold|lir.AttrNoInline) != wantCold|lir.AttrNoInline {
			t.Fatalf("%s missing cold/size/noinline attrs", sym)
		}
	}
	wantRes := lir.AttrCold | lir.AttrOptSize | lir.AttrNoInline
	for _, sym := range []string{"text/template.big$resume", "text/template.ni$resume"} {
		a := cgu.Func(sym).Spec.Attr
		if a&wantRes != wantRes || a&lir.AttrMinSize != 0 {
			t.Fatalf("%s unexpected -O2 resume attrs: %v", sym, a)
		}
	}
	if cgu.Func("text/template.hotloop$resume").Spec.Attr&(lir.AttrMinSize|lir.AttrOptSize|lir.AttrCold|lir.AttrNoInline) != 0 {
		t.Fatal("hotloop$resume got unexpected cold/size/noinline attrs")
	}

	cguOs, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps(), OptimizeSize: true})
	if err != nil {
		t.Fatalf("lower.Run(-Os): %v", err)
	}
	wantResOs := wantRes | lir.AttrMinSize
	for _, sym := range []string{"text/template.big$resume", "text/template.ni$resume"} {
		a := cguOs.Func(sym).Spec.Attr
		if a&wantResOs != wantResOs {
			t.Fatalf("%s unexpected -Os resume attrs: %v", sym, a)
		}
	}
}

func TestLowerInlineItabTypeAndTypeAssertExpect(t *testing.T) {
	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"wasip1", "wasm"},
	} {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatal(err)
		}
		pkg := goir.NewPackage("example.com/ifaceopt", spec.WordSize(), spec.PtrSize())
		i64T := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		emptyT := pkg.AddStructType("example.com/ifaceopt.Empty", nil)
		anyT := pkg.AddInterfaceType("any", nil)
		neT := pkg.AddInterfaceType("example.com/ifaceopt.Getter", []goir.MethodDesc{
			{Name: "Get", SigID: pkg.AddFuncType(nil, []goir.TypeID{i64T}, directive.CallConvGo, false)},
		})
		fb := pkg.NewFuncBuilder("example.com/ifaceopt.Check", pkg.AddFuncType([]goir.TypeID{neT, anyT}, []goir.TypeID{boolT}, directive.CallConvGo, false))
		b0 := fb.NewBlock()
		ne, ef := fb.Param(0), fb.Param(1)
		_ = b0.AddOp(goir.OpMakeIface, anyT, ssa.NoValue, 0, 0, neT, ne)
		_ = b0.AddOp(goir.OpIfaceType, pkg.AddBasicType(goir.TypeUnsafePtr), ssa.NoValue, 0, 0, 0, ne)
		taAny, m1 := b0.AddMemOp(goir.OpTypeAssert, fb.InitMem(), 0, 0, anyT, []goir.TypeID{anyT, boolT}, ne)
		taEf, m2 := b0.AddMemOp(goir.OpTypeAssert, m1.ID(), 0, 0, emptyT, []goir.TypeID{emptyT, boolT}, ef)
		taNe, _ := b0.AddMemOp(goir.OpTypeAssert, m2.ID(), 0, 0, emptyT, []goir.TypeID{emptyT, boolT}, ne)
		b0.Set(goir.Ret(b0.AddOp(goir.OpAnd, boolT, ssa.NoValue, 0, 0, 0,
			b0.AddOp(goir.OpAnd, boolT, ssa.NoValue, 0, 0, 0, taAny[1].ID(), taEf[1].ID()).ID(), taNe[1].ID()).ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
		if err != nil {
			t.Fatalf("%s/%s lower.Run: %v", tc.goos, tc.goarch, err)
		}
		fn := cgu.Func("example.com/ifaceopt.Check")
		if countCallSym(fn, "runtime.itabType") != 0 {
			t.Fatalf("%s/%s emitted out-of-line runtime.itabType", tc.goos, tc.goarch)
		}
		expects, itabLoads := 0, 0
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpLLVMIntrinsic && v.AuxSym == "llvm.expect.i1" {
					expects++
				}
				if v.Op == lir.OpFieldPtr && v.AuxSym == "itab.typ" && v.AuxInt == spec.WordSize() {
					itabLoads++
				}
			}
		}
		if expects != 2 || itabLoads < 4 {
			t.Fatalf("%s/%s expects=%d itabLoads=%d, want 2 and >=4", tc.goos, tc.goarch, expects, itabLoads)
		}
	}
}
