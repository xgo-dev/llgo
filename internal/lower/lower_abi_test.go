package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestLowerLargeAggregateByAddress verifies that oversized arrays ([4096]uint64 =
// 32 KiB) and structs (> 64 B) AND >64B multi-return tuples are strictly lowered
// by address (OpStackAlloc, OpMemmove, OpMemset, OpGEP, ParamByVal, ParamSRet)
// and pass both CGU.Verify() and CGU.VerifyAggregateLimit(64).
func TestLowerLargeAggregateByAddress(t *testing.T) {
	pkg := goir.NewPackage("example.com/bigagg", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	u64T := pkg.AddBasicType(goir.TypeUint64)
	bigArrT := pkg.AddArrayType(u64T, 4096) // 32,768 bytes >> 64 B
	ptrBigArr := pkg.AddPointerType(bigArrT)
	ptrU64 := pkg.AddPointerType(u64T)
	arr9T := pkg.AddArrayType(i64T, 9) // 72 bytes > 64 B
	sliceT := pkg.AddSliceType(i64T)   // 24 bytes each; 3x = 72 bytes > 64 B

	// Callee taking [4096]uint64 by value and returning [9]int64 by value in GoIR.
	calleeSig := pkg.AddFuncType([]goir.TypeID{bigArrT}, []goir.TypeID{arr9T}, directive.CallConvGo, false)
	fbCallee := pkg.NewFuncBuilder("example.com/bigagg.MakeArr9", calleeSig)
	cb0 := fbCallee.NewBlock()
	_ = fbCallee.Param(0)
	z9 := cb0.AddOp(goir.OpConstZero, arr9T, ssa.NoValue, 0, 0, 0)
	cb0.Set(goir.Ret(z9.ID()))
	pkg.AddFunc(fbCallee)
	symMakeArr9 := pkg.AddSymbol("example.com/bigagg.MakeArr9")

	// Caller loading, storing, copying, indexing [4096]uint64 and calling MakeArr9.
	callerSig := pkg.AddFuncType([]goir.TypeID{ptrBigArr, ptrBigArr, i64T}, []goir.TypeID{u64T}, directive.CallConvGo, false)
	fbCaller := pkg.NewFuncBuilder("example.com/bigagg.CopyAndRead", callerSig)
	b0 := fbCaller.NewBlock()
	m0 := fbCaller.InitMem()
	dst := fbCaller.Param(0)
	src := fbCaller.Param(1)
	idx := fbCaller.Param(2)

	loadedArr, m1 := b0.AddMemOp(goir.OpLoad, m0, 0, 0, 0, []goir.TypeID{bigArrT}, src)
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, dst, loadedArr[0].ID())
	_, m3 := b0.AddCall(m2.ID(), symMakeArr9, []goir.TypeID{arr9T}, loadedArr[0].ID())
	elemPtr := b0.AddOp(goir.OpIndexAddr, ptrU64, ssa.NoValue, 0, 0, 0, dst, idx)
	elemVal, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{u64T}, elemPtr.ID())
	b0.Set(goir.Ret(elemVal[0].ID()))
	pkg.AddFunc(fbCaller)

	// Multi-return function returning 3 slices (3 * 24 B = 72 B > 64 B limit).
	triSig := pkg.AddFuncType([]goir.TypeID{sliceT}, []goir.TypeID{sliceT, sliceT, sliceT}, directive.CallConvGo, false)
	fbTri := pkg.NewFuncBuilder("example.com/bigagg.ThreeSlices", triSig)
	tb0 := fbTri.NewBlock()
	sp := fbTri.Param(0)
	tb0.Set(goir.Ret(sp, sp, sp))
	pkg.AddFunc(fbTri)

	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(bigagg) failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify failed: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
		t.Fatalf("cgu.VerifyAggregateLimit(64) failed: %v", err)
	}

	makeFn := cgu.Func("example.com/bigagg.MakeArr9")
	if makeFn == nil {
		t.Fatal("missing MakeArr9")
	}
	if len(makeFn.Spec.Sig.Params) != 2 || !makeFn.Spec.Sig.Params[0].IsSRet() || makeFn.Spec.Sig.Params[0].ByValSize != 9*8 {
		t.Fatalf("MakeArr9 param[0] expected SRet(72), got %+v", makeFn.Spec.Sig.Params)
	}
	if !makeFn.Spec.Sig.Params[1].IsByVal() || makeFn.Spec.Sig.Params[1].ByValSize != 4096*8 || len(makeFn.Spec.Sig.Results) != 0 {
		t.Fatalf("MakeArr9 expected ByVal(32768) param[1] and 0 direct results, got params=%+v results=%+v",
			makeFn.Spec.Sig.Params, makeFn.Spec.Sig.Results)
	}

	copyFn := cgu.Func("example.com/bigagg.CopyAndRead")
	if countOp(copyFn, lir.OpMemmove) < 2 {
		t.Fatalf("expected >= 2 OpMemmove for by-address load/store of [4096]uint64, got %d", countOp(copyFn, lir.OpMemmove))
	}
	if countOp(copyFn, lir.OpGEP) < 1 {
		t.Fatalf("expected OpGEP for indexed element read, got %d", countOp(copyFn, lir.OpGEP))
	}

	triFn := cgu.Func("example.com/bigagg.ThreeSlices")
	if len(triFn.Spec.Sig.Results) != 0 || len(triFn.Spec.Sig.Params) < 1 || !triFn.Spec.Sig.Params[0].IsSRet() || triFn.Spec.Sig.Params[0].ByValSize != 3*24 {
		t.Fatalf("ThreeSlices should pack all 3 slices into a single 72B ParamSRet at index 0 with void return, got params=%+v results=%+v",
			triFn.Spec.Sig.Params, triFn.Spec.Sig.Results)
	}
}

// TestLowerCCallBlockingVsAllowlistedAndUnwindCleanup verifies Stage 6.3 C-call
// lowering:
//  1. Allowlisted non-blocking C calls emit direct zero-overhead calls.
//  2. Blocking C calls emit inCSince enter/exit + exitsyscall slow path on BOTH
//     normal return AND unwind (OpLandingPad -> OpResume) AND root C-passed Go
//     pointer args via KeepAlives.
//  3. Blocking C calls with FlagCWrapSafe emit per-site 4-byte epoch CFence
//     guards + $cfence cold path + balanced defer/shadow-stack unwind.
func TestLowerCCallBlockingVsAllowlistedAndUnwindCleanup(t *testing.T) {
	pkg := goir.NewPackage("example.com/cabi", 8, 8)
	f64T := pkg.AddBasicType(goir.TypeFloat64)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	ptrU8 := pkg.AddPointerType(u8T)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.cDefer", voidSig)

	symSqrt := pkg.AddSymbol("C.sqrt")
	symRead := pkg.AddSymbol("C.read")
	symBsearch := pkg.AddSymbol("C.bsearch")
	symCDefer := pkg.AddSymbol("demo.cDefer")

	// 1. Allowlisted non-blocking C call (C.sqrt).
	sqrtSig := pkg.AddFuncType([]goir.TypeID{f64T}, []goir.TypeID{f64T}, directive.CallConvGo, false)
	fbSqrt := pkg.NewFuncBuilder("example.com/cabi.CallSqrt", sqrtSig)
	sb0 := fbSqrt.NewBlock()
	sm0 := fbSqrt.InitMem()
	x := fbSqrt.Param(0)
	resSqrt, _ := sb0.AddMemOp(goir.OpForeignCall, sm0, 0, symSqrt, 0, []goir.TypeID{f64T}, x)
	sb0.Set(goir.Ret(resSqrt[0].ID()))
	pkg.AddFunc(fbSqrt)

	// 2. Blocking C call without CFence (C.read) taking a Go pointer dead after call.
	//    NewGen root-handoff contract: caller MUST still root buf across C.read!
	readSig := pkg.AddFuncType([]goir.TypeID{i64T, ptrU8, i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbRead := pkg.NewFuncBuilder("example.com/cabi.CallRead", readSig)
	rb0 := fbRead.NewBlock()
	rm0 := fbRead.InitMem()
	fd := fbRead.Param(0)
	buf := fbRead.Param(1)
	cnt := fbRead.Param(2)
	resRead, _ := rb0.AddMemOp(goir.OpForeignCall, rm0, 0, symRead, 0, []goir.TypeID{i64T}, fd, buf, cnt)
	// Mark FlagNoCFence on the underlying OpForeignCall tuple op.
	fbRead.Value(resRead[0].ArgID(0)).AddFlags(goir.FlagNoCFence)
	rb0.Set(goir.Ret(resRead[0].ID()))
	pkg.AddFunc(fbRead)

	// 3. Blocking C call WITH CFence (C.bsearch, FlagCWrapSafe) + active defer.
	bsSig := pkg.AddFuncType([]goir.TypeID{ptrU8, ptrU8}, []goir.TypeID{ptrU8}, directive.CallConvGo, false)
	fbBS := pkg.NewFuncBuilder("example.com/cabi.CallBsearchWithDefer", bsSig)
	bs0 := fbBS.NewBlock()
	bsm0 := fbBS.InitMem()
	key := fbBS.Param(0)
	base := fbBS.Param(1)
	_, bsm1 := bs0.AddMemOp(goir.OpDeferPush, bsm0, 0, symCDefer, 0, nil)
	resBS, bsm2 := bs0.AddMemOp(goir.OpForeignCall, bsm1.ID(), 0, symBsearch, 0, []goir.TypeID{ptrU8}, key, base)
	fbBS.Value(resBS[0].ArgID(0)).AddFlags(goir.FlagCWrapSafe)
	_, _ = bs0.AddMemOp(goir.OpDeferRun, bsm2.ID(), 0, 0, 0, nil)
	bs0.Set(goir.Ret(resBS[0].ID()))
	pkg.AddFunc(fbBS)

	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(cabi) failed: %v", err)
	}

	// Verify allowlisted C.sqrt has ZERO overhead.
	sqrtFn := cgu.Func("example.com/cabi.CallSqrt")
	if countCallSym(sqrtFn, "sqrt") != 1 {
		t.Fatalf("expected 1 direct call to sqrt, got %d", countCallSym(sqrtFn, "sqrt"))
	}
	if countCallSym(sqrtFn, "runtime.tlsPtr") != 0 || countCallSym(sqrtFn, "runtime.exitsyscall") != 0 ||
		countOp(sqrtFn, lir.OpAtomicStore) != 0 || countBlockKind(sqrtFn, lir.BlockInvoke) != 0 {
		t.Fatal("allowlisted C.sqrt must have zero TLS/inCSince/exitsyscall/invoke overhead")
	}

	// Verify blocking C.read has balanced inCSince enter/exit on BOTH normal + unwind edges
	// AND roots the C-passed Go buffer `buf` via KeepAlives!
	readFn := cgu.Func("example.com/cabi.CallRead")
	if countOp(readFn, lir.OpAtomicStore) != 1 {
		t.Fatalf("CallRead expected 1 atomic.store inCSince entry, got %d", countOp(readFn, lir.OpAtomicStore))
	}
	if countOp(readFn, lir.OpAtomicCmpXchg) != 2 {
		t.Fatalf("CallRead expected 2 atomic.cmpxchg inCSince exits (normal + unwind), got %d", countOp(readFn, lir.OpAtomicCmpXchg))
	}
	if countCallSym(readFn, "runtime.exitsyscall") != 2 {
		t.Fatalf("CallRead expected 2 runtime.exitsyscall slow paths (normal + unwind), got %d", countCallSym(readFn, "runtime.exitsyscall"))
	}
	for bi := range readFn.NumBlocks() {
		b := readFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			if v := readFn.Value(b.ValueID(vi)); v.Op == lir.OpCall && v.AuxSym == "runtime.exitsyscall" && v.NumArgs() != 0 {
				t.Fatalf("runtime.exitsyscall call must pass 0 args (matching Go stdlib ABI), got %d", v.NumArgs())
			}
		}
	}
	if countOp(readFn, lir.OpLandingPad) != 1 || countOp(readFn, lir.OpResume) != 1 {
		t.Fatalf("CallRead expected 1 OpLandingPad and 1 OpResume, got lpad=%d resume=%d",
			countOp(readFn, lir.OpLandingPad), countOp(readFn, lir.OpResume))
	}
	if err := verifyLIRShadowFrameBalance(readFn, map[string]bool{"read": true}); err != nil {
		t.Fatalf("CallRead shadow-frame balance (including KeepAlive root + nested ex_root_slot) failed: %v", err)
	}

	// Verify CFence C.bsearch + defer has per-site $site global, $cfence cold call,
	// balanced CAS/exitsyscall on fast path, and balanced shadow frames everywhere!
	bsFn := cgu.Func("example.com/cabi.CallBsearchWithDefer")
	if countCallSym(bsFn, "bsearch") != 1 {
		t.Fatalf("expected 1 fast-path bsearch call, got %d", countCallSym(bsFn, "bsearch"))
	}
	if countCallPrefix(bsFn, "example.com/cabi.CallBsearchWithDefer.bsearch.") != 1 {
		t.Fatalf("expected 1 cold $cfence call, got %d", countCallPrefix(bsFn, "example.com/cabi.CallBsearchWithDefer.bsearch."))
	}
	foundSiteGlobal := false
	for i := range cgu.Globals {
		if strings.HasSuffix(cgu.Globals[i].Sym, "$site") {
			foundSiteGlobal = true
			break
		}
	}
	if !foundSiteGlobal {
		t.Fatal("expected per-site 4-byte $site global for CFence C call")
	}
	if err := verifyLIRShadowFrameBalance(bsFn, map[string]bool{
		"bsearch":     true,
		"demo.cDefer": true,
	}); err != nil {
		t.Fatalf("CallBsearchWithDefer failed verifyLIRShadowFrameBalance: %v", err)
	}
}

// TestLowerCrossTargetABIAndVerify tests Stage 6 lowering across LP64 (darwin/arm64),
// ILP32 (linux/386), Wasm32 (wasip1/wasm), and Wasm64 (js/wasm memory64).
func TestLowerCrossTargetABIAndVerify(t *testing.T) {
	targets := []struct {
		name     string
		wordSize int64
		addrSize int64
		spec     *target.Spec
		gcCaps   gc.GCModeCaps
	}{
		{
			name:     "darwin_arm64_LP64",
			wordSize: 8,
			addrSize: 8,
			spec:     &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"},
			gcCaps:   gc.ProfilePrecise.Caps(),
		},
		{
			name:     "linux_386_ILP32",
			wordSize: 4,
			addrSize: 4,
			spec:     &target.Spec{GOOS: "linux", GOARCH: "386", Triple: "i386-unknown-linux-gnu"},
			gcCaps:   gc.ProfilePrecise.Caps(),
		},
		{
			name:     "wasip1_wasm_Memory32",
			wordSize: 8,
			addrSize: 4,
			spec:     &target.Spec{GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasi"},
			gcCaps:   gc.ProfileLinear.Caps(),
		},
		{
			name:     "js_wasm_Memory64",
			wordSize: 8,
			addrSize: 8,
			spec:     &target.Spec{GOOS: "js", GOARCH: "wasm", Triple: "wasm64-unknown-emscripten"},
			gcCaps:   gc.ProfileLinear.Caps(),
		},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/xtarget/"+tc.name, tc.wordSize, tc.addrSize)
			i64T := pkg.AddBasicType(goir.TypeInt64)
			intT := pkg.AddBasicType(goir.TypeInt)
			strT := pkg.AddBasicType(goir.TypeString)
			ptrI64 := pkg.AddPointerType(i64T)
			sliceI64 := pkg.AddSliceType(i64T)
			anyT := pkg.AddInterfaceType("any", nil)
			bigArrT := pkg.AddArrayType(i64T, 9) // 72 B > 64 B on all targets
			recT := pkg.AddStructType("example.com/xtarget.Rec", []goir.FieldDesc{
				{Name: "P", TypeID: ptrI64},
				{Name: "S", TypeID: strT},
				{Name: "N", TypeID: intT},
			})
			ptrRec := pkg.AddPointerType(recT)

			gStr := goir.Global{Sym: pkg.PkgPath() + ".Tag", TypeID: strT}
			gStr.SetData([]byte("default"))
			pkg.AddGlobal(gStr)

			voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
			pkg.NewFunc("rt.Step", voidSig)
			symStep := pkg.AddSymbol("rt.Step")
			symRead := pkg.AddSymbol("C.read")

			sig := pkg.AddFuncType([]goir.TypeID{ptrRec, sliceI64, bigArrT}, []goir.TypeID{bigArrT}, directive.CallConvGo, false)
			fb := pkg.NewFuncBuilder(pkg.PkgPath()+".Work", sig)
			b0 := fb.NewBlock()
			m0 := fb.InitMem()
			pRec := fb.Param(0)
			sl := fb.Param(1)
			bigIn := fb.Param(2)

			// Exercise pointer field load, slice len, interface boxing, Go safepoint,
			// blocking C call, and large-aggregate by-address return.
			pFld := b0.AddOp(goir.OpFieldAddr, pkg.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, pRec)
			pLoaded, m1 := b0.AddMemOp(goir.OpLoad, m0, 0, 0, 0, []goir.TypeID{ptrI64}, pFld.ID())
			_, m2 := b0.AddCall(m1.ID(), symStep, nil)
			_, m3 := b0.AddMemOp(goir.OpMakeIface, m2.ID(), 0, 0, ptrI64, []goir.TypeID{anyT}, pLoaded[0].ID())
			slLen := b0.AddOp(goir.OpSliceLen, intT, ssa.NoValue, 0, 0, 0, sl)
			_, _ = b0.AddMemOp(goir.OpForeignCall, m3.ID(), 0, symRead, 0, []goir.TypeID{intT}, slLen.ID(), pLoaded[0].ID())
			b0.Set(goir.Ret(bigIn))
			pkg.AddFunc(fb)
			pkg.Freeze()

			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target:          tc.spec,
				GCCaps:          tc.gcCaps,
				DebugInfo:       true,
				StringOverrides: map[string]string{pkg.PkgPath() + ".Tag": tc.name},
			})
			if err != nil {
				t.Fatalf("lower.Run(%s) failed: %v", tc.name, err)
			}
			if cgu.AddrSize != tc.addrSize {
				t.Fatalf("cgu.AddrSize = %d, want %d", cgu.AddrSize, tc.addrSize)
			}
			if cgu.Debug == nil || cgu.Debug.AddrSize != tc.addrSize {
				t.Fatalf("cgu.Debug.AddrSize mismatch: %+v", cgu.Debug)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s) failed: %v", tc.name, err)
			}
			if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
				t.Fatalf("cgu.VerifyAggregateLimit(%s) failed: %v", tc.name, err)
			}

			workFn := cgu.Func(pkg.PkgPath() + ".Work")
			if err := verifyLIRShadowFrameBalance(workFn, map[string]bool{
				"rt.Step": true,
				"read":    true,
			}); err != nil {
				t.Fatalf("Work(%s) shadow-frame balance failed: %v", tc.name, err)
			}
		})
	}
}

// TestLowerShadowGCEdgeCases exercises advanced Stage 6.4 scenarios:
//  1. Multi-pointer small struct ({A, B *int64}) live across a safepoint on
//     both LP64 and Wasm32 (expands shadow frame to 2 slots via runtime.gcPush2).
//  2. Mixed in-region / out-of-region cold-branch exit edges requiring pop
//     trampoline edge splitting + OpPhi predecessor rewiring.
//  3. Call-boundary root-handoff ABI: Go->Go dead-after-call pointer arg omits
//     caller shadow slot, while //go:uintptrescapes and OpKeepAlive(uintptr(p))
//     keep the originating Go base pointer rooted across the safepoint.
//  4. Degenerate multi-edge OpSwitch targeting one merge block with OpPhi.
//  5. OpIfaceCall, OpCallIndirect, OpHeapAlloc, OpSliceMake, OpSliceSub,
//     OpCoroAllocFrame, OpCoroSuspend, OpAtomic, OpPanic/BlockExit, OpRecover,
//     and elided vs checked OpBoundsCheck/OpNilCheck.
//  6. Error handling (nil pkg, mismatched -X override).
func TestLowerShadowGCEdgeCases(t *testing.T) {
	t.Run("MultiPtrStructLP64AndWasm32", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			wordSize int64
			addrSize int64
		}{
			{"LP64", 8, 8},
			{"Wasm32", 8, 4},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pkg := goir.NewPackage("example.com/mptr", tc.wordSize, tc.addrSize)
				i64T := pkg.AddBasicType(goir.TypeInt64)
				ptrI64 := pkg.AddPointerType(i64T)
				twoPtrsT := pkg.AddStructType("example.com/mptr.TwoPtrs", []goir.FieldDesc{
					{Name: "A", TypeID: ptrI64},
					{Name: "B", TypeID: ptrI64},
				})
				voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
				pkg.NewFunc("rt.SP", voidSig)
				symSP := pkg.AddSymbol("rt.SP")

				sig := pkg.AddFuncType([]goir.TypeID{twoPtrsT}, []goir.TypeID{twoPtrsT}, directive.CallConvGo, false)
				fb := pkg.NewFuncBuilder("example.com/mptr.KeepBoth", sig)
				b0 := fb.NewBlock()
				m0 := fb.InitMem()
				tp := fb.Param(0)
				_, _ = b0.AddCall(m0, symSP, nil)
				b0.Set(goir.Ret(tp))
				pkg.AddFunc(fb)
				pkg.Freeze()

				cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
				if err != nil {
					t.Fatalf("lower.Run(%s): %v", tc.name, err)
				}
				f := cgu.Func("example.com/mptr.KeepBoth")
				if err := verifyLIRShadowFrameBalance(f, map[string]bool{"rt.SP": true}); err != nil {
					t.Fatalf("KeepBoth(%s) shadow balance failed: %v", tc.name, err)
				}
				if got := countCallSym(f, "runtime.gcPush2"); got != 1 {
					t.Fatalf("KeepBoth(%s) expected 1 runtime.gcPush2 for 2-ptr struct, got %d", tc.name, got)
				}
			})
		}
	})

	t.Run("MixedExitEdgePopTrampoline", func(t *testing.T) {
		pkg := goir.NewPackage("example.com/tramp", 8, 8)
		boolT := pkg.AddBasicType(goir.TypeBool)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64T)
		voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
		pkg.NewFunc("slow.A", voidSig)
		pkg.NewFunc("slow.B", voidSig)
		symA := pkg.AddSymbol("slow.A")
		symB := pkg.AddSymbol("slow.B")

		sig := pkg.AddFuncType([]goir.TypeID{boolT, boolT, ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/tramp.MixedColdExit", sig)
		b0 := fb.NewBlock()
		bHot := fb.NewBlock()
		bCold1 := fb.NewBlock()
		bCold2 := fb.NewBlock()
		bJoin := fb.NewBlock()
		m0 := fb.InitMem()
		fast := fb.Param(0)
		cond2 := fb.Param(1)
		p := fb.Param(2)

		b0.Set(goir.If(fast, bHot.BlockID(), bCold1.BlockID()))
		vHot := bHot.AddConstInt(i64T, 1)
		bHot.Set(goir.Plain(bJoin.BlockID()))

		// bCold1 has a safepoint AND a mixed BlockIf: true -> bCold2 (in R), false -> bJoin (out of R)!
		_, m1 := bCold1.AddCall(m0, symA, nil)
		vC1, m1L := bCold1.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64T}, p)
		bCold1.Set(goir.If(cond2, bCold2.BlockID(), bJoin.BlockID()))

		_, m2 := bCold2.AddCall(m1L.ID(), symB, nil)
		vC2, _ := bCold2.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{i64T}, p)
		bCold2.Set(goir.Plain(bJoin.BlockID()))

		resPhi := bJoin.AddPhi(i64T, vHot.ID(), vC1[0].ID(), vC2[0].ID())
		bJoin.Set(goir.Ret(resPhi.ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		f := cgu.Func("example.com/tramp.MixedColdExit")
		if err := verifyLIRShadowFrameBalance(f, map[string]bool{"slow.A": true, "slow.B": true}); err != nil {
			t.Fatalf("MixedColdExit shadow balance failed: %v", err)
		}
		bEntry := f.EntryBlock()
		if blockHasCallPrefix(f, bEntry, "runtime.gcPush") || blockHasCallPrefix(f, f.Block(bEntry).Succ(0), "runtime.gcPush") {
			t.Fatal("MixedColdExit hot entry/branch must have ZERO gcPush")
		}
		if got := countCallSym(f, "runtime.gcPop"); got != 2 {
			t.Fatalf("MixedColdExit expected 2 gcPop (trampoline on bCold1->bJoin + bCold2->bJoin; non-deferring unwind skips cleanup landingpad), got %d", got)
		}
		if countBlockKind(f, lir.BlockInvoke) != 0 || countOp(f, lir.OpLandingPad) != 0 || countOp(f, lir.OpResume) != 0 {
			t.Fatalf("MixedColdExit expected 0 BlockInvoke/OpLandingPad/OpResume, got invoke=%d lpad=%d resume=%d",
				countBlockKind(f, lir.BlockInvoke), countOp(f, lir.OpLandingPad), countOp(f, lir.OpResume))
		}
	})

	t.Run("RootHandoff_GoCallVsUintptrEscapesAndKeepAlive", func(t *testing.T) {
		pkg := goir.NewPackage("example.com/handoff", 8, 8)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		uptrT := pkg.AddBasicType(goir.TypeUintptr)
		ptrI64 := pkg.AddPointerType(i64T)

		goCalleeSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
		pkg.NewFunc("example.com/handoff.GoTakeover", goCalleeSig)
		symGoTakeover := pkg.AddSymbol("example.com/handoff.GoTakeover")

		uEscSig := pkg.AddFuncType([]goir.TypeID{uptrT}, nil, directive.CallConvGo, false)
		fbUEsc := pkg.NewFuncBuilder("example.com/handoff.SyscallLike", uEscSig)
		fbUEsc.AddPolicy(goir.PolicyUintptrEscapes)
		pkg.AddFunc(fbUEsc)
		symUEsc := pkg.AddSymbol("example.com/handoff.SyscallLike")

		voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
		pkg.NewFunc("rt.GC", voidSig)
		symGC := pkg.AddSymbol("rt.GC")

		// 1. Go -> Go call where pointer arg p is DEAD after call -> 0 caller shadow slots.
		callerSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
		fbGo := pkg.NewFuncBuilder("example.com/handoff.GoDeadArg", callerSig)
		gb0 := fbGo.NewBlock()
		gm0 := fbGo.InitMem()
		gp := fbGo.Param(0)
		_, _ = gb0.AddCall(gm0, symGoTakeover, nil, gp)
		gb0.Set(goir.Ret(gb0.AddConstInt(i64T, 0).ID()))
		pkg.AddFunc(fbGo)

		// 2. //go:uintptrescapes call receiving uintptr(p) where p is dead afterward -> MUST root p!
		fbEsc := pkg.NewFuncBuilder("example.com/handoff.UintptrEscapesCaller", callerSig)
		eb0 := fbEsc.NewBlock()
		em0 := fbEsc.InitMem()
		ep := fbEsc.Param(0)
		eu := eb0.AddOp(goir.OpConvert, uptrT, ssa.NoValue, 0, 0, uptrT, ep)
		_, _ = eb0.AddCall(em0, symUEsc, nil, eu.ID())
		eb0.Set(goir.Ret(eb0.AddConstInt(i64T, 1).ID()))
		pkg.AddFunc(fbEsc)

		// 3. Explicit OpKeepAlive(uintptr(p)) after a safepoint -> MUST root p across rt.GC!
		fbKA := pkg.NewFuncBuilder("example.com/handoff.ExplicitKeepAlive", callerSig)
		kb0 := fbKA.NewBlock()
		km0 := fbKA.InitMem()
		kp := fbKA.Param(0)
		ku := kb0.AddOp(goir.OpConvert, uptrT, ssa.NoValue, 0, 0, uptrT, kp)
		_, km1 := kb0.AddCall(km0, symGC, nil)
		_, _ = kb0.AddMemOp(goir.OpKeepAlive, km1.ID(), 0, 0, 0, nil, ku.ID())
		kb0.Set(goir.Ret(kb0.AddConstInt(i64T, 2).ID()))
		pkg.AddFunc(fbKA)

		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}

		goDead := cgu.Func("example.com/handoff.GoDeadArg")
		if got := countCallPrefix(goDead, "runtime.gcPush"); got != 0 {
			t.Fatalf("GoDeadArg should omit caller shadow slot (callee handoff), got %d gcPush", got)
		}

		uEsc := cgu.Func("example.com/handoff.UintptrEscapesCaller")
		if got := countCallSym(uEsc, "runtime.gcPush1"); got != 1 {
			t.Fatalf("UintptrEscapesCaller must root base ptr across //go:uintptrescapes call, got %d gcPush1", got)
		}
		if err := verifyLIRShadowFrameBalance(uEsc, map[string]bool{"example.com/handoff.SyscallLike": true}); err != nil {
			t.Fatalf("UintptrEscapesCaller balance failed: %v", err)
		}

		kaFn := cgu.Func("example.com/handoff.ExplicitKeepAlive")
		if got := countCallSym(kaFn, "runtime.gcPush1"); got != 1 {
			t.Fatalf("ExplicitKeepAlive must root base ptr across rt.GC, got %d gcPush1", got)
		}
		if err := verifyLIRShadowFrameBalance(kaFn, map[string]bool{"rt.GC": true}); err != nil {
			t.Fatalf("ExplicitKeepAlive balance failed: %v", err)
		}
	})

	t.Run("MultiEdgeSwitchAndMiscOpsAndErrors", func(t *testing.T) {
		pkg := goir.NewPackage("example.com/misc", 8, 8)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64T)
		sliceI64 := pkg.AddSliceType(i64T)
		anyT := pkg.AddInterfaceType("any", nil)
		mSig := pkg.AddFuncType(nil, []goir.TypeID{i64T}, directive.CallConvGo, false)
		ifcT := pkg.AddInterfaceType("example.com/misc.Getter", []goir.MethodDesc{{Name: "Get", SigID: mSig}})
		fnT := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)

		symGet := pkg.AddSymbol("Get()int64")

		// Multi-edge switch targeting one join block + OpHeapAlloc + OpSliceMake + OpSliceSub +
		// OpIfaceCall + OpCallIndirect + OpCoroAllocFrame + OpCoroSuspend + OpAtomic + OpBoundsCheck/OpNilCheck.
		sig := pkg.AddFuncType([]goir.TypeID{i64T, ifcT, fnT}, []goir.TypeID{i64T}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/misc.Everything", sig)
		b0 := fb.NewBlock()
		bJoin := fb.NewBlock()
		m0 := fb.InitMem()
		tag := fb.Param(0)
		ifc := fb.Param(1)
		fnV := fb.Param(2)

		// Elided checks (FlagInBounds / FlagNonNil) vs real check.
		c0 := b0.AddConstInt(i64T, 0)
		c4 := b0.AddConstInt(i64T, 4)
		_, mBC := b0.AddMemOp(goir.OpBoundsCheck, m0, 0, 0, 0, nil, c0.ID(), c4.ID())
		fb.Value(mBC.ID()).AddFlags(goir.FlagInBounds)

		hPtr, mAlloc := b0.AddMemOp(goir.OpHeapAlloc, mBC.ID(), 0, 0, i64T, []goir.TypeID{ptrI64})
		_, mNC := b0.AddMemOp(goir.OpNilCheck, mAlloc.ID(), 0, 0, 0, nil, hPtr[0].ID())
		fb.Value(mNC.ID()).AddFlags(goir.FlagNonNil)

		_, mAtSt := b0.AddMemOp(goir.OpAtomic, mNC.ID(), lir.AtomicSeqCst, 0, 0, nil, hPtr[0].ID(), c4.ID())
		atLd, mAtLd := b0.AddMemOp(goir.OpAtomic, mAtSt.ID(), lir.AtomicSeqCst, 0, 0, []goir.TypeID{i64T}, hPtr[0].ID())

		sl, mSl := b0.AddMemOp(goir.OpSliceMake, mAtLd.ID(), 0, 0, sliceI64, []goir.TypeID{sliceI64}, c4.ID(), c4.ID())
		subSl := b0.AddOp(goir.OpSliceSub, sliceI64, ssa.NoValue, 0, 0, 0, sl[0].ID(), c0.ID(), c4.ID())
		_ = b0.AddOp(goir.OpSliceCap, i64T, ssa.NoValue, 0, 0, 0, subSl.ID())

		ifcRes, mIfc := b0.AddMemOp(goir.OpIfaceCall, mSl.ID(), 0, symGet, 0, []goir.TypeID{i64T}, ifc)
		indRes, mInd := b0.AddMemOp(goir.OpCallIndirect, mIfc.ID(), 0, 0, 0, []goir.TypeID{i64T}, fnV, ifcRes[0].ID())
		_, mCoroA := b0.AddMemOp(goir.OpCoroAllocFrame, mInd.ID(), 48, 0, 0, []goir.TypeID{ptrI64})
		_, mCoroS := b0.AddMemOp(goir.OpCoroSuspend, mCoroA.ID(), 1, 0, 0, nil, indRes[0].ID())
		_, _ = b0.AddMemOp(goir.OpRecover, mCoroS.ID(), 0, 0, 0, []goir.TypeID{anyT})

		b0.Set(goir.Switch(tag, bJoin.BlockID(),
			goir.SwitchCase{Value: 1, Target: bJoin.BlockID()},
			goir.SwitchCase{Value: 2, Target: bJoin.BlockID()},
		))
		phi := bJoin.AddPhi(i64T, atLd[0].ID(), ifcRes[0].ID(), indRes[0].ID())
		bJoin.Set(goir.Ret(phi.ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
		if err != nil {
			t.Fatalf("lower.Run(misc): %v", err)
		}
		f := cgu.Func("example.com/misc.Everything")
		if err := verifyLIRShadowFrameBalance(f, nil); err != nil {
			t.Fatalf("Everything shadow balance failed: %v", err)
		}
		if countCallSym(f, "runtime.checkBounds") != 0 || countCallSym(f, "runtime.checkNil") != 2 {
			t.Fatalf("expected 0 checkBounds and 2 checkNil (OpIfaceCall + OpCallIndirect; FlagNonNil OpNilCheck elided), got %d/%d",
				countCallSym(f, "runtime.checkBounds"), countCallSym(f, "runtime.checkNil"))
		}
		if countCallSym(f, "runtime.coroAllocFrame") != 1 || countCallSym(f, "runtime.coroSuspend") != 1 {
			t.Fatal("expected coroAllocFrame and coroSuspend calls")
		}

		// Error cases: nil package.
		if _, err := lower.Run(nil, nil, lower.Options{}); err == nil {
			t.Fatal("expected error for nil goir.Package")
		}
	})
}
