package lower_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func findGlobal(cgu *lir.CGU, sym string) *lir.Global {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return &cgu.Globals[i]
		}
	}
	return nil
}

func countCallSym(f *lir.Func, sym string) int {
	n := 0
	for bi := range f.NumBlocks() {
		b := f.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if (v.Op == lir.OpCall || v.Op == lir.OpCallIndirect) && v.AuxSym == sym {
				n++
			}
		}
	}
	return n
}

func countCallPrefix(f *lir.Func, prefix string) int {
	n := 0
	for bi := range f.NumBlocks() {
		b := f.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if (v.Op == lir.OpCall || v.Op == lir.OpCallIndirect) && strings.HasPrefix(v.AuxSym, prefix) {
				n++
			}
		}
	}
	return n
}

func blockHasCallPrefix(f *lir.Func, bid ssa.BlockID, prefix string) bool {
	b := f.Block(bid)
	for vi := range b.NumValues() {
		v := b.Value(vi)
		if (v.Op == lir.OpCall || v.Op == lir.OpCallIndirect) && strings.HasPrefix(v.AuxSym, prefix) {
			return true
		}
	}
	return false
}

func countOp(f *lir.Func, op lir.Op) int {
	n := 0
	for bi := range f.NumBlocks() {
		b := f.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op == op {
				n++
			}
		}
	}
	return n
}

func countBlockKind(f *lir.Func, kind lir.BlockKind) int {
	n := 0
	for bi := range f.NumBlocks() {
		if f.BlockAt(bi).Kind() == kind {
			n++
		}
	}
	return n
}

// TestLowerBasicFunctionsAndFeatures exercises end-to-end Stage 6 lowering over
// arithmetic, loops with Phis, switches, structs, slices, strings, interfaces,
// closures, multi-return calls, write barriers, and DWARF emission.
func TestLowerBasicFunctionsAndFeatures(t *testing.T) {
	pkg := goir.NewPackage("example.com/basic", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	u64T := pkg.AddBasicType(goir.TypeUint64)
	f64T := pkg.AddBasicType(goir.TypeFloat64)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrI64 := pkg.AddPointerType(i64T)
	sliceI64 := pkg.AddSliceType(i64T)
	pairT := pkg.AddStructType("example.com/basic.Pair", []goir.FieldDesc{
		{Name: "Ptr", TypeID: ptrI64},
		{Name: "Val", TypeID: i64T},
	})
	ptrPair := pkg.AddPointerType(pairT)
	anyT := pkg.AddInterfaceType("any", nil)
	fnValT := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)

	// 1. Loop + arithmetic + phi + switch + conversions.
	loopSig := pkg.AddFuncType([]goir.TypeID{i64T, f64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbLoop := pkg.NewFuncBuilder("example.com/basic.SumLoop", loopSig)
	b0 := fbLoop.NewBlock()
	bHdr := fbLoop.NewBlock()
	bBody := fbLoop.NewBlock()
	bExit := fbLoop.NewBlock()
	nParam := fbLoop.Param(0)
	fParam := fbLoop.Param(1)
	c0 := b0.AddConstInt(i64T, 0)
	c1 := b0.AddConstInt(i64T, 1)
	fConst := b0.AddOp(goir.OpConstFloat, f64T, ssa.NoValue, int64(math.Float64bits(2.5)), 0, 0)
	fMul := b0.AddOp(goir.OpMul, f64T, ssa.NoValue, 0, 0, 0, fParam, fConst.ID())
	fToI := b0.AddOp(goir.OpConvert, i64T, ssa.NoValue, 0, 0, i64T, fMul.ID())
	b0.Set(goir.Plain(bHdr.BlockID()))

	// Create loop header Phis (wired after back-edge is added).
	iPhi := bHdr.AddPhi(i64T, c0.ID())
	accPhi := bHdr.AddPhi(i64T, fToI.ID())
	cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), nParam)
	bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

	nextAcc := bBody.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, accPhi.ID(), iPhi.ID())
	nextI := bBody.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
	bBody.Set(goir.Plain(bHdr.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: nextI.ID()},
		goir.PhiIncoming{Phi: accPhi.ID(), Value: nextAcc.ID()},
	))

	// Unsigned shift & bitwise ops before return.
	asU := bExit.AddOp(goir.OpConvert, u64T, ssa.NoValue, 0, 0, u64T, accPhi.ID())
	sh := bExit.AddOp(goir.OpShr, u64T, ssa.NoValue, 0, 0, 0, asU.ID(), bExit.AddConstInt(u64T, 1).ID())
	res := bExit.AddOp(goir.OpConvert, i64T, ssa.NoValue, 0, 0, i64T, sh.ID())
	bExit.Set(goir.Ret(res.ID()))
	pkg.AddFunc(fbLoop)

	// 2. Structs, write barrier, strings, slices, interfaces, closures, multi-return call.
	multiSig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T, i32T}, directive.CallConvGo, false)
	pkg.NewFunc("example.com/basic.MultiCallee", multiSig)
	symMulti := pkg.AddSymbol("example.com/basic.MultiCallee")
	symClosureFn := pkg.AddSymbol("example.com/basic.closureTarget")

	featSig := pkg.AddFuncType([]goir.TypeID{ptrPair, ptrI64, sliceI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbFeat := pkg.NewFuncBuilder("example.com/basic.Features", featSig)
	fb0 := fbFeat.NewBlock()
	m := fbFeat.InitMem()
	pPair := fbFeat.Param(0)
	pVal := fbFeat.Param(1)
	sl := fbFeat.Param(2)

	// Store pointer into heap struct field -> triggers write barrier under ProfilePrecise.
	ptrFld := fb0.AddOp(goir.OpFieldAddr, pkg.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, pPair)
	_, mStore := fb0.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, ptrFld.ID(), pVal)

	// String literal + length + slice length + interface boxing + closure + multi-return call.
	sLit := fb0.AddConstString(strT, "hello-newgen")
	sLen := fb0.AddOp(goir.OpStringLen, i64T, ssa.NoValue, 0, 0, 0, sLit.ID())
	slLen := fb0.AddOp(goir.OpSliceLen, i64T, ssa.NoValue, 0, 0, 0, sl)
	ifcRes, mIfc := fb0.AddMemOp(goir.OpMakeIface, mStore.ID(), 0, 0, ptrI64, []goir.TypeID{anyT}, pVal)
	_ = fb0.AddOp(goir.OpIfaceData, ptrI64, ssa.NoValue, 0, 0, 0, ifcRes[0].ID())
	cloRes, mClo := fb0.AddMemOp(goir.OpMakeClosure, mIfc.ID(), 0, symClosureFn, 0, []goir.TypeID{fnValT}, pVal)
	_ = fb0.AddOp(goir.OpClosureEnv, ptrI64, ssa.NoValue, 0, 0, 0, cloRes[0].ID())

	callRes, _ := fb0.AddCall(mClo.ID(), symMulti, []goir.TypeID{i64T, i32T}, sLen.ID())
	sum1 := fb0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, callRes[0].ID(), slLen.ID())
	r32to64 := fb0.AddOp(goir.OpConvert, i64T, ssa.NoValue, 0, 0, i64T, callRes[1].ID())
	sum2 := fb0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sum1.ID(), r32to64.ID())
	fb0.Set(goir.Ret(sum2.ID()))
	pkg.AddFunc(fbFeat)

	pkg.Freeze()

	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target:    spec,
		GCCaps:    gc.ProfilePrecise.Caps(),
		DebugInfo: true,
		Cache:     &ssa.Cache{},
	})
	if err != nil {
		t.Fatalf("lower.Run failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify failed: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
		t.Fatalf("cgu.VerifyAggregateLimit failed: %v", err)
	}
	if cgu.Debug == nil || len(cgu.Debug.Subprograms) == 0 {
		t.Fatalf("expected DWARF debug info attached when DebugInfo=true, got %+v", cgu.Debug)
	}

	featFn := cgu.Func("example.com/basic.Features")
	if featFn == nil {
		t.Fatal("missing lowered Features func")
	}
	if got := countCallSym(featFn, "runtime.gcWriteBarrier"); got != 2 {
		t.Fatalf("expected 2 runtime.gcWriteBarrier (heap pointer store + heap closure capture), got %d", got)
	}
	if got := countCallSym(featFn, "runtime.tlsPtr"); got != 0 {
		t.Fatalf("expected 0 runtime.tlsPtr calls on swiftself target, got %d", got)
	}
	if n := len(featFn.Spec.Sig.Params); n == 0 || !featFn.Spec.Sig.Params[n-1].IsSwiftSelf() || !featFn.Spec.Sig.Params[n-1].IsNonNull() || featFn.Spec.Sig.Params[n-1].DerefBytes != 64 {
		t.Fatalf("Features missing trailing swiftself nonnull dereferenceable(64) param: %+v", featFn.Spec.Sig.Params)
	}
	if err := verifyLIRShadowFrameBalance(featFn, nil); err != nil {
		t.Fatalf("Features shadow-frame balance failed: %v", err)
	}

	// Verify SumLoop has zero shadow frames (pure leaf, no safepoints).
	loopFn := cgu.Func("example.com/basic.SumLoop")
	if loopFn == nil {
		t.Fatal("missing lowered SumLoop func")
	}
	if got := countCallPrefix(loopFn, "runtime.gcPush"); got != 0 {
		t.Fatalf("pure leaf SumLoop emitted %d gcPush calls, want 0", got)
	}
}

// TestLowerLdflagsXStringOverridesShareFrozenPackage verifies that consecutive
// lower.Run invocations with distinct `-ldflags -X` StringOverrides ("v1.0" vs
// "v2.0-beta") share the exact same frozen Stage 2/5 goir.Package untouched
// while producing distinct static string globals and CGU hashes.
func TestLowerLdflagsXStringOverridesShareFrozenPackage(t *testing.T) {
	pkg := goir.NewPackage("example.com/ver", 8, 8)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrStr := pkg.AddPointerType(strT)
	g := goir.Global{Sym: "example.com/ver.Version", TypeID: strT}
	g.SetData([]byte("dev"))
	pkg.AddGlobal(g)

	symVer := pkg.AddSymbol("example.com/ver.Version")
	sig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/ver.GetVersion", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	addr := b0.AddOp(goir.OpGlobalAddr, ptrStr, ssa.NoValue, 0, symVer, 0)
	loaded, _ := b0.AddMemOp(goir.OpLoad, m0, 0, 0, 0, []goir.TypeID{strT}, addr.ID())
	b0.Set(goir.Ret(loaded[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cguA, err := lower.Run(pkg, nil, lower.Options{
		StringOverrides: map[string]string{"example.com/ver.Version": "v1.0"},
	})
	if err != nil {
		t.Fatalf("lower.Run(A) failed: %v", err)
	}
	cguB, err := lower.Run(pkg, nil, lower.Options{
		StringOverrides: map[string]string{"example.com/ver.Version": "v2.0-beta"},
	})
	if err != nil {
		t.Fatalf("lower.Run(B) failed: %v", err)
	}

	// Frozen Stage 2/5 package MUST remain untouched.
	if got := string(pkg.Global(0).DataCopy()); got != "dev" {
		t.Fatalf("frozen goir.Package mutated: got %q, want %q", got, "dev")
	}

	checkOverride := func(cgu *lir.CGU, want string) {
		t.Helper()
		hdr := findGlobal(cgu, "example.com/ver.Version")
		if hdr == nil || len(hdr.Relocs) != 1 {
			t.Fatalf("unexpected string header global: %+v", hdr)
		}
		gotLen := binary.LittleEndian.Uint64(hdr.Data[8:16])
		if gotLen != uint64(len(want)) {
			t.Fatalf("string header len = %d, want %d", gotLen, len(want))
		}
		backing := findGlobal(cgu, hdr.Relocs[0].Sym)
		if backing == nil || string(backing.Data) != want {
			t.Fatalf("backing data = %+v, want %q", backing, want)
		}
	}
	checkOverride(cguA, "v1.0")
	checkOverride(cguB, "v2.0-beta")

	if cguA.Hash == cguB.Hash {
		t.Fatal("distinct -ldflags -X builds produced identical CGU hashes")
	}
	if bytes.Equal(findGlobal(cguA, "example.com/ver.Version").Data, findGlobal(cguB, "example.com/ver.Version").Data) {
		t.Fatal("distinct -ldflags -X builds produced identical string header bytes")
	}
}

// TestLowerPreciseShadowGC_NormalAndUnwindBalance verifies real Stage 6.4
// precise-shadow GC lowering on a function with open-coded defer, BlockInvoke,
// OpLandingPad, OpResume, and interior-pointer base deduplication directly via
// verifyLIRShadowFrameBalance.
func TestLowerPreciseShadowGC_NormalAndUnwindBalance(t *testing.T) {
	pkg := goir.NewPackage("example.com/gcdefer", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	boxT := pkg.AddStructType("example.com/gcdefer.Box", []goir.FieldDesc{
		{Name: "X", TypeID: i64T},
		{Name: "Y", TypeID: i64T},
	})
	ptrBox := pkg.AddPointerType(boxT)
	ptrI64 := pkg.AddPointerType(i64T)

	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("callee.MayPanic", voidSig)
	pkg.NewFunc("demo.defer0", voidSig)
	symPanic := pkg.AddSymbol("callee.MayPanic")
	symDefer := pkg.AddSymbol("demo.defer0")

	sig := pkg.AddFuncType([]goir.TypeID{ptrBox}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/gcdefer.WithDefer", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	pBox := fb.Param(0)

	// Interior pointer into pBox -> must deduplicate with pBox into 1 shadow slot.
	yPtr := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 1, 0, 0, pBox)
	_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, symDefer, 0, nil)
	_, m2 := b0.AddCall(m1.ID(), symPanic, nil)
	_, m3 := b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
	yVal, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64T}, yPtr.ID())
	b0.Set(goir.Ret(yVal[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run failed: %v", err)
	}
	f := cgu.Func("example.com/gcdefer.WithDefer")
	if f == nil {
		t.Fatal("missing lowered WithDefer")
	}

	if err := verifyLIRShadowFrameBalance(f, map[string]bool{
		"callee.MayPanic": true,
		"demo.defer0":     true,
	}); err != nil {
		t.Fatalf("WithDefer failed verifyLIRShadowFrameBalance: %v", err)
	}
	if got := countCallSym(f, "runtime.gcPush1"); got != 1 {
		t.Fatalf("expected 1 deduplicated runtime.gcPush1, got %d", got)
	}
	if got := countCallSym(f, "runtime.gcPop"); got < 3 {
		t.Fatalf("expected >= 3 runtime.gcPop (normal ret, recovered ret, OpResume), got %d", got)
	}
	if got := countCallSym(f, "runtime.tlsPtr"); got != 1 {
		t.Fatalf("expected single hoisted runtime.tlsPtr, got %d", got)
	}
	if countBlockKind(f, lir.BlockInvoke) == 0 || countOp(f, lir.OpLandingPad) == 0 || countOp(f, lir.OpResume) == 0 {
		t.Fatalf("expected BlockInvoke/OpLandingPad/OpResume for defer EH, got invoke=%d lpad=%d resume=%d",
			countBlockKind(f, lir.BlockInvoke), countOp(f, lir.OpLandingPad), countOp(f, lir.OpResume))
	}
}

// TestLowerPreciseShadowGC_ColdBranchShrinkWrap verifies positive and negative
// cold-branch shrink-wrapping, cold-loop hoisting, 5+ root gcPushN, IPA pure-leaf
// elision, and nogc zero-shadow-op emission.
func TestLowerPreciseShadowGC_ColdBranchShrinkWrap(t *testing.T) {
	// Helper to build:
	//   if fast { return 0 } else { slow.Alloc(); return *p }
	buildColdBranchPkg := func() *goir.Package {
		pkg := goir.NewPackage("example.com/shrink", 8, 8)
		boolT := pkg.AddBasicType(goir.TypeBool)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64T)
		voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
		pkg.NewFunc("slow.Alloc", voidSig)
		symSlow := pkg.AddSymbol("slow.Alloc")

		// Case 1: Safepoint ONLY in cold branch.
		sig := pkg.AddFuncType([]goir.TypeID{boolT, ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
		fbColdOnly := pkg.NewFuncBuilder("example.com/shrink.ColdOnly", sig)
		b0 := fbColdOnly.NewBlock()
		bHot := fbColdOnly.NewBlock()
		bCold := fbColdOnly.NewBlock()
		bJoin := fbColdOnly.NewBlock()
		m0 := fbColdOnly.InitMem()
		fast := fbColdOnly.Param(0)
		p := fbColdOnly.Param(1)
		b0.Set(goir.If(fast, bHot.BlockID(), bCold.BlockID()))

		zHot := bHot.AddConstInt(i64T, 0)
		bHot.Set(goir.Plain(bJoin.BlockID()))

		_, mCold1 := bCold.AddCall(m0, symSlow, nil)
		valCold, _ := bCold.AddMemOp(goir.OpLoad, mCold1.ID(), 0, 0, 0, []goir.TypeID{i64T}, p)
		bCold.Set(goir.Plain(bJoin.BlockID()))

		resPhi := bJoin.AddPhi(i64T, zHot.ID(), valCold[0].ID())
		bJoin.Set(goir.Ret(resPhi.ID()))
		pkg.AddFunc(fbColdOnly)

		// Case 2: Safepoint in BOTH branches -> eager entry push in b0.
		fbBoth := pkg.NewFuncBuilder("example.com/shrink.BothBranches", sig)
		bb0 := fbBoth.NewBlock()
		bbL := fbBoth.NewBlock()
		bbR := fbBoth.NewBlock()
		bbJoin := fbBoth.NewBlock()
		bm0 := fbBoth.InitMem()
		bfast := fbBoth.Param(0)
		bp := fbBoth.Param(1)
		bb0.Set(goir.If(bfast, bbL.BlockID(), bbR.BlockID()))

		_, mL := bbL.AddCall(bm0, symSlow, nil)
		vL, _ := bbL.AddMemOp(goir.OpLoad, mL.ID(), 0, 0, 0, []goir.TypeID{i64T}, bp)
		bbL.Set(goir.Plain(bbJoin.BlockID()))

		_, mR := bbR.AddCall(bm0, symSlow, nil)
		vR, _ := bbR.AddMemOp(goir.OpLoad, mR.ID(), 0, 0, 0, []goir.TypeID{i64T}, bp)
		bbR.Set(goir.Plain(bbJoin.BlockID()))

		bPhi := bbJoin.AddPhi(i64T, vL[0].ID(), vR[0].ID())
		bbJoin.Set(goir.Ret(bPhi.ID()))
		pkg.AddFunc(fbBoth)

		// Case 3: Safepoint inside a loop under a cold branch -> hoisted to cold preheader (still off hot path!).
		fbColdLoop := pkg.NewFuncBuilder("example.com/shrink.ColdLoop", sig)
		cl0 := fbColdLoop.NewBlock()
		clHot := fbColdLoop.NewBlock()
		clPre := fbColdLoop.NewBlock()
		clLoop := fbColdLoop.NewBlock()
		clJoin := fbColdLoop.NewBlock()
		clM0 := fbColdLoop.InitMem()
		clFast := fbColdLoop.Param(0)
		clP := fbColdLoop.Param(1)
		cl0.Set(goir.If(clFast, clHot.BlockID(), clPre.BlockID()))

		clHotZ := clHot.AddConstInt(i64T, 7)
		clHot.Set(goir.Plain(clJoin.BlockID()))

		clPre.Set(goir.Plain(clLoop.BlockID()))
		mLoopPhi := clLoop.AddPhi(pkg.MemType(), clM0)
		_, mAfter := clLoop.AddCall(mLoopPhi.ID(), symSlow, nil)
		vLoop, mAfterLoad := clLoop.AddMemOp(goir.OpLoad, mAfter.ID(), 0, 0, 0, []goir.TypeID{i64T}, clP)
		isZero := clLoop.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, vLoop[0].ID(), clLoop.AddConstInt(i64T, 0).ID())
		clLoop.Set(goir.If(isZero.ID(), clLoop.BlockID(), clJoin.BlockID()).WithEdgePhis(0, goir.PhiIncoming{Phi: mLoopPhi.ID(), Value: mAfterLoad.ID()}))

		clRes := clJoin.AddPhi(i64T, clHotZ.ID(), vLoop[0].ID())
		clJoin.Set(goir.Ret(clRes.ID()))
		pkg.AddFunc(fbColdLoop)

		// Case 4: 5 simultaneously live GC roots -> emits 2-operand runtime.gcPushN(tls, frame).
		sig5 := pkg.AddFuncType([]goir.TypeID{ptrI64, ptrI64, ptrI64, ptrI64, ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
		fb5 := pkg.NewFuncBuilder("example.com/shrink.FiveRoots", sig5)
		f5b0 := fb5.NewBlock()
		f5m := fb5.InitMem()
		ps := []ssa.ValueID{fb5.Param(0), fb5.Param(1), fb5.Param(2), fb5.Param(3), fb5.Param(4)}
		_, f5mCall := f5b0.AddCall(f5m, symSlow, nil)
		curMem := f5mCall.ID()
		var acc ssa.ValueID
		for i, pid := range ps {
			ld, nm := f5b0.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{i64T}, pid)
			curMem = nm.ID()
			if i == 0 {
				acc = ld[0].ID()
			} else {
				acc = f5b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, acc, ld[0].ID()).ID()
			}
		}
		f5b0.Set(goir.Ret(acc))
		pkg.AddFunc(fb5)

		pkg.Freeze()
		return pkg
	}

	pkg := buildColdBranchPkg()

	t.Run("PreciseShadow", func(t *testing.T) {
		cgu, err := lower.Run(pkg, nil, lower.Options{
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run(Precise): %v", err)
		}

		// Positive case 1: ColdOnly MUST keep b0 and bHot completely free of tlsPtr/gcPush/gcPop!
		coldOnly := cgu.Func("example.com/shrink.ColdOnly")
		if err := verifyLIRShadowFrameBalance(coldOnly, map[string]bool{"slow.Alloc": true}); err != nil {
			t.Fatalf("ColdOnly shadow balance failed: %v", err)
		}
		b0 := coldOnly.EntryBlock()
		bHot := coldOnly.Block(b0).Succ(0)
		bCold := coldOnly.Block(b0).Succ(1)
		if blockHasCallPrefix(coldOnly, b0, "runtime.gcPush") || blockHasCallPrefix(coldOnly, b0, "runtime.tlsPtr") {
			t.Fatal("ColdOnly hot entry b0 must have ZERO gcPush and ZERO tlsPtr")
		}
		if blockHasCallPrefix(coldOnly, bHot, "runtime.gcPush") || blockHasCallPrefix(coldOnly, bHot, "runtime.tlsPtr") || blockHasCallPrefix(coldOnly, bHot, "runtime.gcPop") {
			t.Fatal("ColdOnly hot branch bHot must have ZERO shadow-stack/TLS ops")
		}
		if !blockHasCallPrefix(coldOnly, bCold, "runtime.gcPush1") || !blockHasCallPrefix(coldOnly, bCold, "runtime.tlsPtr") {
			t.Fatal("ColdOnly cold branch bCold must hold shrink-wrapped tlsPtr + gcPush1")
		}
		if coldOnly.Block(bCold).Kind() != lir.BlockPlain {
			t.Fatalf("ColdOnly cold branch unwinding call in !HasDefer func must stay plain OpCall (BlockPlain), got %v", coldOnly.Block(bCold).Kind())
		}
		if countBlockKind(coldOnly, lir.BlockInvoke) != 0 || countOp(coldOnly, lir.OpLandingPad) != 0 || countOp(coldOnly, lir.OpResume) != 0 {
			t.Fatalf("ColdOnly !HasDefer func must emit 0 BlockInvoke/OpLandingPad/OpResume, got invoke=%d lpad=%d resume=%d",
				countBlockKind(coldOnly, lir.BlockInvoke), countOp(coldOnly, lir.OpLandingPad), countOp(coldOnly, lir.OpResume))
		}
		if !blockHasCallPrefix(coldOnly, bCold, "runtime.gcPop") {
			t.Fatal("ColdOnly cold branch must pop shadow frame before exiting to bJoin")
		}

		// Negative case: BothBranches MUST push in entry b0 (1 push total, 1 tlsPtr total).
		both := cgu.Func("example.com/shrink.BothBranches")
		if err := verifyLIRShadowFrameBalance(both, map[string]bool{"slow.Alloc": true}); err != nil {
			t.Fatalf("BothBranches shadow balance failed: %v", err)
		}
		if !blockHasCallPrefix(both, both.EntryBlock(), "runtime.gcPush1") || !blockHasCallPrefix(both, both.EntryBlock(), "runtime.tlsPtr") {
			t.Fatal("BothBranches must hoist tlsPtr + gcPush1 into entry block b0")
		}
		if countCallPrefix(both, "runtime.gcPush") != 1 || countCallSym(both, "runtime.tlsPtr") != 1 {
			t.Fatalf("BothBranches expected 1 gcPush and 1 tlsPtr, got push=%d tls=%d",
				countCallPrefix(both, "runtime.gcPush"), countCallSym(both, "runtime.tlsPtr"))
		}

		// Positive case 2: ColdLoop hoists push out of loop to cold preheader while keeping b0/bHot zero-overhead!
		coldLoop := cgu.Func("example.com/shrink.ColdLoop")
		if err := verifyLIRShadowFrameBalance(coldLoop, map[string]bool{"slow.Alloc": true}); err != nil {
			t.Fatalf("ColdLoop shadow balance failed: %v", err)
		}
		clB0 := coldLoop.EntryBlock()
		clHot := coldLoop.Block(clB0).Succ(0)
		clPre := coldLoop.Block(clB0).Succ(1)
		if blockHasCallPrefix(coldLoop, clB0, "runtime.gcPush") || blockHasCallPrefix(coldLoop, clHot, "runtime.gcPush") {
			t.Fatal("ColdLoop hot entry/branch must have ZERO gcPush")
		}
		if !blockHasCallPrefix(coldLoop, clPre, "runtime.gcPush1") {
			t.Fatal("ColdLoop must hoist gcPush1 to cold preheader (outside loop)")
		}

		// Case 4: FiveRoots emits 2-operand runtime.gcPushN(tls, frame).
		five := cgu.Func("example.com/shrink.FiveRoots")
		if err := verifyLIRShadowFrameBalance(five, map[string]bool{"slow.Alloc": true}); err != nil {
			t.Fatalf("FiveRoots shadow balance failed: %v", err)
		}
		if got := countCallSym(five, "runtime.gcPushN"); got != 1 {
			t.Fatalf("FiveRoots expected 1 runtime.gcPushN, got %d", got)
		}
	})

	t.Run("NoGC_ZeroShadowOps", func(t *testing.T) {
		for _, prof := range []gc.Profile{gc.ProfileNoGC, gc.ProfileBDWGC} {
			cgu, err := lower.Run(pkg, nil, lower.Options{
				GCCaps: prof.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run(%v): %v", prof, err)
			}
			for _, f := range cgu.Funcs {
				if countCallPrefix(f, "runtime.gcPush") != 0 || countCallSym(f, "runtime.gcPop") != 0 {
					t.Fatalf("profile %v emitted shadow-stack ops in %s", prof, f.Spec.Sym)
				}
			}
		}
	})

	t.Run("PureLeafIPA_OmitsShadowFrame", func(t *testing.T) {
		// Construct IPA facts proving slow.Alloc is a pure leaf (no safepoints).
		sum := &goir.RawSummary{
			PkgPath: "example.com/shrink",
			Funcs: []goir.FuncSummary{
				{Sym: "slow.Alloc", IsRoot: true},
				{Sym: "example.com/shrink.ColdOnly", DirectCalls: []string{"slow.Alloc"}, IsRoot: true},
			},
		}
		facts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: "example.com/shrink"})
		cgu, err := lower.Run(pkg, facts, lower.Options{
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run(PureLeafIPA): %v", err)
		}
		coldOnly := cgu.Func("example.com/shrink.ColdOnly")
		if countCallPrefix(coldOnly, "runtime.gcPush") != 0 {
			t.Fatal("expected ZERO gcPush when IPA proves callee is safepoint-free pure leaf")
		}
	})
}

// TestLowerUnreachableBlocksEmitNoDeadEntrySlots verifies that the single-pass
// RPO scanAndAllocEntrySlots skips unreachable blocks so dead OpAlloc and
// OpDeferPush instructions never emit dead OpStackAlloc slots or defer EH
// overhead in entry block b0.
func TestLowerUnreachableBlocksEmitNoDeadEntrySlots(t *testing.T) {
	pkg := goir.NewPackage("example.com/unreach", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("dead.deferFn", voidSig)
	symDeadDefer := pkg.AddSymbol("dead.deferFn")

	sig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/unreach.DeadBlock", sig)
	b0 := fb.NewBlock()
	bDead := fb.NewBlock()
	m0 := fb.InitMem()
	x := fb.Param(0)
	b0.Set(goir.Ret(x))

	// Unreachable block containing OpAlloc and OpDeferPush.
	_, m1 := bDead.AddMemOp(goir.OpAlloc, m0, 0, 0, i64T, []goir.TypeID{ptrI64})
	_, _ = bDead.AddMemOp(goir.OpDeferPush, m1.ID(), 0, symDeadDefer, 0, nil)
	bDead.Set(goir.Ret(x))

	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run failed: %v", err)
	}
	f := cgu.Func("example.com/unreach.DeadBlock")
	if f == nil {
		t.Fatal("missing lowered DeadBlock")
	}
	if got := countOp(f, lir.OpStackAlloc); got != 0 {
		t.Fatalf("expected 0 OpStackAlloc for unreachable OpAlloc/OpDeferPush, got %d", got)
	}
	if got := countBlockKind(f, lir.BlockUnreachable); got != 1 {
		t.Fatalf("expected unreachable block lowered to BlockUnreachable, got %d", got)
	}
}
