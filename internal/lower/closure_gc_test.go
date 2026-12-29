package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestClosureEnvRegisteredAsGCRoot verifies that a closure obtaining its
// environment via 0-arg OpClosureEnv (runtime.getClosureCtx) registers the
// returned *funcval as a GC root so liveness spills it to the shadow frame
// across safepoint calls (preventing premature GC reclamation of captured env).
func TestClosureEnvRegisteredAsGCRoot(t *testing.T) {
	pkg := goir.NewPackage("demo/clo", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	envStruct := pkg.AddStructType("demo/clo.env", []goir.FieldDesc{
		{Name: "p", TypeID: ptrI64},
	})
	ptrEnv := pkg.AddPointerType(envStruct)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	cloSig := pkg.AddFuncType(nil, []goir.TypeID{ptrI64}, directive.CallConvGo, false)

	pkg.NewFunc("demo/clo.safepoint", voidSig)
	symSP := pkg.AddSymbol("demo/clo.safepoint")

	fb := pkg.NewFuncBuilder("demo/clo.fn$1", cloSig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	env := b0.AddOp(goir.OpClosureEnv, ptrEnv, ssa.NoValue, 0, 0, 0)
	_, m1 := b0.AddCall(m0, symSP, nil)
	fp := b0.AddOp(goir.OpFieldAddr, pkg.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, env.ID())
	valRes, _ := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, fp.ID())
	b0.Set(goir.Ret(valRes[0].ID()))
	pkg.AddFunc(fb)

	pkg.Freeze()
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	lf := cgu.Func("demo/clo.fn$1")
	if lf == nil {
		t.Fatal("missing lowered closure func")
	}
	if countCallPrefix(lf, "runtime.gcPush") != 1 {
		t.Fatalf("expected shadow frame push rooting closure env across safepoint, got %d gcPush calls", countCallPrefix(lf, "runtime.gcPush"))
	}
	if countCallSym(lf, "runtime.getClosureCtx") != 0 {
		t.Fatalf("expected 0 runtime.getClosureCtx calls on swiftself target (inlined off %%tls), got %d", countCallSym(lf, "runtime.getClosureCtx"))
	}
	sawClosureLoad := false
	for bi := range lf.NumBlocks() {
		blk := lf.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpFieldPtr && v.AuxSym == "tls.closureCtx" {
				sawClosureLoad = true
			}
		}
	}
	if !sawClosureLoad {
		t.Fatal("expected inline tls.closureCtx field load off swiftself tls")
	}
}

// TestCoroResumeReusesParam0TLS verifies that $resume functions reuse Param(0)
// (the tls argument) for shadow frames and write barriers without emitting any
// redundant runtime.tlsPtr() calls.
func TestCoroResumeReusesParam0TLS(t *testing.T) {
	pkg := goir.NewPackage("demo/res", 8, 8)
	ptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	ptrSlot := pkg.AddPointerType(ptrT)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	resSig := pkg.AddFuncType([]goir.TypeID{ptrT, ptrSlot, ptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)

	pkg.NewFunc("demo/res.safepoint", voidSig)
	symSP := pkg.AddSymbol("demo/res.safepoint")

	fb := pkg.NewFuncBuilder("demo/res.F$resume", resSig)
	fb.SetPolicy(goir.PolicyCoroResume)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	frame := fb.Param(1)
	// Allocate a genuine Go GC-heap pointer live across symSP so $resume needs
	// a shadow frame and must reuse Param(0) (tls) without calling runtime.tlsPtr.
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	heapRes, m1 := b0.AddMemOp(goir.OpHeapAlloc, m0, 0, 0, i64T, []goir.TypeID{ptrI64})
	_, m2 := b0.AddCall(m1.ID(), symSP, nil)
	rawHeap := b0.AddOp(goir.OpConvert, ptrT, ssa.NoValue, 0, 0, ptrT, heapRes[0].ID())
	_, _ = b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, frame, rawHeap.ID())
	zero := b0.AddConstInt(i32T, 0)
	b0.Set(goir.Ret(zero.ID()))
	pkg.AddFunc(fb)

	pkg.Freeze()
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	lf := cgu.Func("demo/res.F$resume")
	if lf == nil {
		t.Fatal("missing lowered $resume func")
	}
	if got := countCallSym(lf, "runtime.tlsPtr"); got != 0 {
		t.Fatalf("expected 0 runtime.tlsPtr calls in $resume (reusing Param 0), got %d", got)
	}
	if countCallPrefix(lf, "runtime.gcPush") != 1 {
		t.Fatalf("expected 1 gcPush using Param(0), got %d", countCallPrefix(lf, "runtime.gcPush"))
	}
	for bi := range lf.NumBlocks() {
		blk := lf.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && (v.AuxSym == "runtime.gcPush1" || v.AuxSym == "runtime.gcPush2") {
				arg0 := lf.Value(v.ArgID(0))
				if arg0.Op != lir.OpParam || arg0.AuxInt != 0 {
					t.Fatalf("expected %s arg0 to be Param(0), got %v (aux=%d)", v.AuxSym, arg0.Op, arg0.AuxInt)
				}
			}
		}
	}
}

// TestStackAllocPointerRangeRooted verifies that a pointer-bearing non-escaping
// stack OpAlloc (such as a local interface/struct variable live across a
// safepoint) is zero-initialized at b0 and registered in ShadowFrame.Ranges via
// runtime.gcPushN so GC traces pointers stored inside the stack slot.
func TestStackAllocPointerRangeRooted(t *testing.T) {
	pkg := goir.NewPackage("demo/srange", 8, 8)
	anyT := pkg.AddInterfaceType("any", nil)
	ptrAny := pkg.AddPointerType(anyT)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	fnSig := pkg.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{anyT}, directive.CallConvGo, false)

	pkg.NewFunc("demo/srange.alloc", voidSig)
	symAlloc := pkg.AddSymbol("demo/srange.alloc")

	fb := pkg.NewFuncBuilder("demo/srange.KeepLocal", fnSig)
	b0 := fb.NewBlock()
	b1 := fb.NewBlock()
	m0 := fb.InitMem()
	p0 := fb.Param(0)
	locRes, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, anyT, []goir.TypeID{ptrAny})
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, locRes[0].ID(), p0)
	_, m3 := b0.AddCall(m2.ID(), symAlloc, nil)
	b0.Set(goir.Plain(b1.BlockID()))

	valRes, _ := b1.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{anyT}, locRes[0].ID())
	b1.Set(goir.Ret(valRes[0].ID()))
	pkg.AddFunc(fb)

	pkg.Freeze()
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	lf := cgu.Func("demo/srange.KeepLocal")
	if lf == nil {
		t.Fatal("missing lowered KeepLocal")
	}
	if countCallSym(lf, "runtime.gcPushN") != 1 {
		t.Fatalf("expected 1 runtime.gcPushN registering stack range, got %d", countCallSym(lf, "runtime.gcPushN"))
	}
	foundRangeBase := false
	foundRangeRTTI := false
	for bi := range lf.NumBlocks() {
		blk := lf.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpFieldPtr && v.AuxSym == "shadow.range.base" {
				foundRangeBase = true
			}
			if v.Op == lir.OpFieldPtr && v.AuxSym == "shadow.range.rtti" {
				foundRangeRTTI = true
			}
		}
	}
	if !foundRangeBase || !foundRangeRTTI {
		t.Fatalf("expected shadow.range.base (%v) and shadow.range.rtti (%v) in lowered KeepLocal", foundRangeBase, foundRangeRTTI)
	}
}

func TestLowerSliceCopyBarrierNoScanAppendAndSafepointContract(t *testing.T) {
	pkg := goir.NewPackage("demo/gcwb", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	byteT := pkg.AddBasicType(goir.TypeUint8)
	ptrIntT := pkg.AddPointerType(intT)
	ptrSliceT := pkg.AddSliceType(ptrIntT)
	byteSliceT := pkg.AddSliceType(byteT)
	strT := pkg.AddBasicType(goir.TypeString)
	mapT := pkg.AddMapType(strT, intT)

	// 1. copy([]*int, []*int) must emit pre + post runtime.gcWriteBarrierRange;
	//    copy([]byte, []byte) must emit 0 write barriers.
	sigCopyPtr := pkg.AddFuncType([]goir.TypeID{ptrSliceT, ptrSliceT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fbPtr := pkg.NewFuncBuilder("demo/gcwb.CopyPtrs", sigCopyPtr)
	bp := fbPtr.NewBlock()
	nPtr, _ := bp.AddMemOp(goir.OpSliceCopy, fbPtr.InitMem(), 0, 0, 0, []goir.TypeID{intT}, fbPtr.Param(0), fbPtr.Param(1))
	bp.Set(goir.Ret(nPtr[0].ID()))
	pkg.AddFunc(fbPtr)

	sigCopyBytes := pkg.AddFuncType([]goir.TypeID{byteSliceT, byteSliceT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fbBytes := pkg.NewFuncBuilder("demo/gcwb.CopyBytes", sigCopyBytes)
	bb := fbBytes.NewBlock()
	nBytes, _ := bb.AddMemOp(goir.OpSliceCopy, fbBytes.InitMem(), 0, 0, 0, []goir.TypeID{intT}, fbBytes.Param(0), fbBytes.Param(1))
	bb.Set(goir.Ret(nBytes[0].ID()))
	pkg.AddFunc(fbBytes)

	// 2. append([]byte, byte) must call runtime.growsliceNoScan; append([]*int, *int) calls runtime.growslice.
	sigAppBytes := pkg.AddFuncType([]goir.TypeID{byteSliceT, byteT}, []goir.TypeID{byteSliceT}, directive.CallConvGo, false)
	fbAppB := pkg.NewFuncBuilder("demo/gcwb.AppendByte", sigAppBytes)
	ab := fbAppB.NewBlock()
	rAppB, _ := ab.AddMemOp(goir.OpSliceAppend, fbAppB.InitMem(), 0, 0, 0, []goir.TypeID{byteSliceT}, fbAppB.Param(0), fbAppB.Param(1))
	ab.Set(goir.Ret(rAppB[0].ID()))
	pkg.AddFunc(fbAppB)

	// 3. Map delete with live pointer across it must root the pointer (canonical IsLocalSafepointValue).
	sigDel := pkg.AddFuncType([]goir.TypeID{mapT, strT, ptrIntT}, []goir.TypeID{ptrIntT}, directive.CallConvGo, false)
	fbDel := pkg.NewFuncBuilder("demo/gcwb.DeleteRootsLivePtr", sigDel)
	bd := fbDel.NewBlock()
	_, _ = bd.AddMemOp(goir.OpMapDelete, fbDel.InitMem(), 0, 0, 0, nil, fbDel.Param(0), fbDel.Param(1))
	bd.Set(goir.Ret(fbDel.Param(2)))
	pkg.AddFunc(fbDel)

	pkg.Freeze()
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	if got := countCallSym(cgu.Func("demo/gcwb.CopyPtrs"), "runtime.gcWriteBarrierRange"); got != 2 {
		t.Fatalf("CopyPtrs expected 2 runtime.gcWriteBarrierRange (pre+post), got %d", got)
	}
	if got := countCallSym(cgu.Func("demo/gcwb.CopyBytes"), "runtime.gcWriteBarrierRange"); got != 0 {
		t.Fatalf("CopyBytes expected 0 runtime.gcWriteBarrierRange, got %d", got)
	}
	if got := countCallSym(cgu.Func("demo/gcwb.AppendByte"), "runtime.growsliceNoScan"); got != 1 {
		t.Fatalf("AppendByte expected 1 runtime.growsliceNoScan, got %d", got)
	}
	if got := countCallPrefix(cgu.Func("demo/gcwb.DeleteRootsLivePtr"), "runtime.gcPush"); got != 1 {
		t.Fatalf("DeleteRootsLivePtr expected 1 runtime.gcPush* across OpMapDelete safepoint, got %d", got)
	}
}

// TestRuntimeCallArgsKeptAliveInShadowStack verifies that heap pointers passed
// ONLY as arguments to //go:nosplit runtime.* calls (dead in the caller after
// the call, e.g. cas0 in runtime.selectgo, old slice in runtime.growsliceNoScan,
// or strings in runtime.concatstrings) are kept rooted in the caller's shadow
// stack across the runtime call so GC triggered inside the runtime helper
// cannot sweep them prematurely.
func TestRuntimeCallArgsKeptAliveInShadowStack(t *testing.T) {
	pkg := goir.NewPackage("demo/rtka", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	boolT := pkg.AddBasicType(goir.TypeBool)
	byteT := pkg.AddBasicType(goir.TypeUint8)
	uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	strT := pkg.AddBasicType(goir.TypeString)
	byteSliceT := pkg.AddSliceType(byteT)

	// 1. Dead-after-call cas0 passed to OpChanSelect (runtime.selectgo).
	sigSel := pkg.AddFuncType([]goir.TypeID{uptrT, intT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fbSel := pkg.NewFuncBuilder("demo/rtka.SelectDeadArg", sigSel)
	bs := fbSel.NewBlock()
	selRes, _ := bs.AddMemOp(goir.OpChanSelect, fbSel.InitMem(), 0, 0, 0, []goir.TypeID{intT, boolT}, fbSel.Param(0), fbSel.Param(1))
	bs.Set(goir.Ret(selRes[0].ID()))
	pkg.AddFunc(fbSel)

	// 2. Dead-after-call strings passed to OpStringConcat (runtime.concatstrings).
	sigCat := pkg.AddFuncType([]goir.TypeID{strT, strT}, []goir.TypeID{strT}, directive.CallConvGo, false)
	fbCat := pkg.NewFuncBuilder("demo/rtka.ConcatDeadArgs", sigCat)
	bc := fbCat.NewBlock()
	catRes, _ := bc.AddMemOp(goir.OpStringConcat, fbCat.InitMem(), 0, 0, 0, []goir.TypeID{strT}, fbCat.Param(0), fbCat.Param(1))
	bc.Set(goir.Ret(catRes[0].ID()))
	pkg.AddFunc(fbCat)

	// 3. Dead-after-call []byte passed to string([]byte) (runtime.slicebytetostring).
	sigB2S := pkg.AddFuncType([]goir.TypeID{byteSliceT}, []goir.TypeID{strT}, directive.CallConvGo, false)
	fbB2S := pkg.NewFuncBuilder("demo/rtka.BytesToStrDeadArg", sigB2S)
	bb := fbB2S.NewBlock()
	b2sRes, _ := bb.AddMemOp(goir.OpConvert, fbB2S.InitMem(), 0, 0, strT, []goir.TypeID{strT}, fbB2S.Param(0))
	bb.Set(goir.Ret(b2sRes[0].ID()))
	pkg.AddFunc(fbB2S)

	pkg.Freeze()
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	for _, name := range []string{"demo/rtka.SelectDeadArg", "demo/rtka.ConcatDeadArgs", "demo/rtka.BytesToStrDeadArg"} {
		lf := cgu.Func(name)
		if lf == nil {
			t.Fatalf("missing lowered func %s", name)
		}
		if got := countCallPrefix(lf, "runtime.gcPush"); got != 1 {
			t.Fatalf("%s: expected 1 runtime.gcPush* keeping dead-after-call runtime arg rooted, got %d", name, got)
		}
	}
}
