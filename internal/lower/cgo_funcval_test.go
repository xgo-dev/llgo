package lower_test

import (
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

func TestInternNativeGoFuncValWrapper(t *testing.T) {
	src := `package cwrap

import "unsafe"

type Big72 struct {
	V [9]int64
}

//llgo:link cBlocking C.c_blocking_fn
func cBlocking(p unsafe.Pointer) int32 { return 0 }

//llgo:nonblocking
//llgo:link cNonBlocking C.c_fast_fn
func cNonBlocking(x int32) int32 { return 0 }

//llgo:link cBigRet C.c_big_ret
func cBigRet(x int32) Big72 { return Big72{} }

//llgo:link cMultiRet C.c_multi_ret
func cMultiRet(x int32) (int32, int32) { return 0, 0 }

func UseDeferAndFuncVal(p unsafe.Pointer) (func(unsafe.Pointer) int32, func(int32) int32, func(int32) Big72, func(int32) (int32, int32)) {
	defer cBlocking(p)
	// Reuse cBlocking to exercise the seenFuncs wrapper cache.
	f1 := cBlocking
	f2 := cNonBlocking
	f3 := cBigRet
	f4 := cMultiRet
	return f1, f2, f3, f4
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := buildGoIRFromSource(t, "example.com/cwrap", src, spec, directive.ScopeUser)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// 1. Blocking C wrapper: must emit inCSince + BlockInvoke + exitsyscall + landingpad.
	wBlock := cgu.Func("c_blocking_fn$gowrap")
	if wBlock == nil {
		t.Fatal("missing c_blocking_fn$gowrap")
	}
	if wBlock.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatal("blocking C wrapper must not be AttrNoUnwind")
	}
	if countCallSym(wBlock, "c_blocking_fn") != 1 {
		t.Fatalf("expected 1 call to c_blocking_fn, got %d", countCallSym(wBlock, "c_blocking_fn"))
	}
	if countCallSym(wBlock, "runtime.exitsyscall") != 2 {
		t.Fatalf("expected 2 exitsyscall calls (normal + unwind), got %d", countCallSym(wBlock, "runtime.exitsyscall"))
	}
	if countCallSym(wBlock, "runtime.gcPush1") != 1 || countCallSym(wBlock, "runtime.gcPop") != 2 {
		t.Fatalf("blocking $gowrap with pointer param must root param across C call (want gcPush1=1, gcPop=2, got %d/%d)",
			countCallSym(wBlock, "runtime.gcPush1"), countCallSym(wBlock, "runtime.gcPop"))
	}
	if err := verifyLIRShadowFrameBalance(wBlock, map[string]bool{"c_blocking_fn": true}); err != nil {
		t.Fatalf("c_blocking_fn$gowrap shadow-frame balance failed: %v", err)
	}

	// 2. Non-blocking C wrapper: direct OpCall with AttrNoUnwind, no exitsyscall, no shadow frame.
	wFast := cgu.Func("c_fast_fn$gowrap")
	if wFast == nil {
		t.Fatal("missing c_fast_fn$gowrap")
	}
	if !wFast.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatal("non-blocking C wrapper must be AttrNoUnwind")
	}
	if countCallSym(wFast, "c_fast_fn") != 1 {
		t.Fatalf("expected 1 call to c_fast_fn, got %d", countCallSym(wFast, "c_fast_fn"))
	}
	if countCallSym(wFast, "runtime.exitsyscall") != 0 {
		t.Fatalf("non-blocking C wrapper must not call exitsyscall, got %d", countCallSym(wFast, "runtime.exitsyscall"))
	}
	if countCallPrefix(wFast, "runtime.gcPush") != 0 {
		t.Fatalf("non-blocking scalar $gowrap must omit shadow frame, got %d gcPush", countCallPrefix(wFast, "runtime.gcPush"))
	}

	// 3. Large >64B SRet wrapper forwards ParamSRet at index 0.
	wBig := cgu.Func("c_big_ret$gowrap")
	if wBig == nil {
		t.Fatal("missing c_big_ret$gowrap")
	}
	if len(wBig.Spec.Sig.Params) == 0 || !wBig.Spec.Sig.Params[0].IsSRet() {
		t.Fatalf("c_big_ret$gowrap expected ParamSRet at index 0, got %+v", wBig.Spec.Sig.Params)
	}

	// 4. Multi-ret wrapper extracts return tuple via OpSelectN.
	wMulti := cgu.Func("c_multi_ret$gowrap")
	if wMulti == nil {
		t.Fatal("missing c_multi_ret$gowrap")
	}
	if countOp(wMulti, lir.OpSelectN) != 2 {
		t.Fatalf("c_multi_ret$gowrap expected 2 OpSelectN, got %d", countOp(wMulti, lir.OpSelectN))
	}

	// 5. Funcval globals must point to the synthesized wrappers, not raw C code.
	globals := make(map[string]bool, len(cgu.Globals))
	for _, g := range cgu.Globals {
		globals[g.Sym] = true
	}
	for _, want := range []string{
		"c_blocking_fn$gowrap$fval",
		"c_fast_fn$gowrap$fval",
		"c_big_ret$gowrap$fval",
		"c_multi_ret$gowrap$fval",
	} {
		if !globals[want] {
			t.Errorf("missing funcval global %s", want)
		}
	}
}

func TestInternNativeGoFuncValElidedUnwindAndLargeAggregate(t *testing.T) {
	src := `package main

import "unsafe"

type BigPtr80 struct {
	Head unsafe.Pointer
	Pad  [8]int64
	Tail *int
}

//llgo:link cElidedPtr C.c_elided_ptr
func cElidedPtr(p unsafe.Pointer) int32 { return 0 }

//llgo:link cElidedScalar C.c_elided_scalar
func cElidedScalar(x int32) int32 { return 0 }

//llgo:link cBigPtrArg C.c_big_ptr_arg
func cBigPtrArg(arg BigPtr80) int32 { return 0 }

var sinkPtr func(unsafe.Pointer) int32
var sinkScalar func(int32) int32
var sinkBig func(BigPtr80) int32

func main() {
	sinkPtr = cElidedPtr
	sinkScalar = cElidedScalar
	sinkBig = cBigPtrArg
}
`
	// (a) Single-M elided C-call state on native target (darwin/arm64).
	nativeSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := buildGoIRFromSource(t, "main", src, nativeSpec, directive.ScopeUser)
	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
		EntryID: "main",
	})
	if (facts.ProgramCaps().RuntimeInitFlags & goir.UsesGoSpawn) != 0 {
		t.Fatal("unexpected UsesGoSpawn in single-goroutine program")
	}
	cgu, err := lower.Run(pkg, facts, lower.Options{
		Target: nativeSpec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(native): %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify(native): %v", err)
	}

	// Pointer-bearing elided wrapper (!HasCCallback): zero cState/exitsyscall,
	// 0 BlockInvoke/OpLandingPad/OpResume, balanced gcPush1 + gcPop.
	wPtr := cgu.Func("c_elided_ptr$gowrap")
	if wPtr == nil {
		t.Fatal("missing c_elided_ptr$gowrap")
	}
	if countCallSym(wPtr, "runtime.exitsyscall") != 0 || countOp(wPtr, lir.OpAtomicStore) != 0 {
		t.Fatalf("elided c_elided_ptr$gowrap must omit cState/exitsyscall, got exitsyscall=%d atomicStore=%d",
			countCallSym(wPtr, "runtime.exitsyscall"), countOp(wPtr, lir.OpAtomicStore))
	}
	if countBlockKind(wPtr, lir.BlockInvoke) != 0 || countOp(wPtr, lir.OpLandingPad) != 0 || countOp(wPtr, lir.OpResume) != 0 {
		t.Fatalf("elided c_elided_ptr$gowrap (!HasCCallback) must emit 0 invoke/lpad/resume, got %d/%d/%d",
			countBlockKind(wPtr, lir.BlockInvoke), countOp(wPtr, lir.OpLandingPad), countOp(wPtr, lir.OpResume))
	}
	if countCallSym(wPtr, "runtime.gcPush1") != 1 || countCallSym(wPtr, "runtime.gcPop") != 1 {
		t.Fatalf("elided c_elided_ptr$gowrap expected gcPush1=1 gcPop=1, got %d/%d",
			countCallSym(wPtr, "runtime.gcPush1"), countCallSym(wPtr, "runtime.gcPop"))
	}
	if err := verifyLIRShadowFrameBalance(wPtr, map[string]bool{"c_elided_ptr": true}); err != nil {
		t.Fatalf("c_elided_ptr$gowrap shadow balance failed: %v", err)
	}

	// Scalar-only elided wrapper stays a plain OpCall with zero shadow frame / EH overhead.
	wScalar := cgu.Func("c_elided_scalar$gowrap")
	if wScalar == nil {
		t.Fatal("missing c_elided_scalar$gowrap")
	}
	if countBlockKind(wScalar, lir.BlockInvoke) != 0 || countOp(wScalar, lir.OpLandingPad) != 0 || countCallPrefix(wScalar, "runtime.gcPush") != 0 {
		t.Fatalf("scalar elided $gowrap must omit BlockInvoke/gcPush, got invoke=%d lpad=%d gcPush=%d",
			countBlockKind(wScalar, lir.BlockInvoke), countOp(wScalar, lir.OpLandingPad), countCallPrefix(wScalar, "runtime.gcPush"))
	}

	// (b) Large-aggregate pointer-bearing param (!HasCCallback) emits ShadowRange + runtime.gcPushN + runtime.gcPop (0 invoke/lpad/resume).
	wBig := cgu.Func("c_big_ptr_arg$gowrap")
	if wBig == nil {
		t.Fatal("missing c_big_ptr_arg$gowrap")
	}
	if countCallSym(wBig, "runtime.gcPushN") != 1 || countCallSym(wBig, "runtime.gcPop") != 1 {
		t.Fatalf("c_big_ptr_arg$gowrap expected gcPushN=1 gcPop=1, got %d/%d",
			countCallSym(wBig, "runtime.gcPushN"), countCallSym(wBig, "runtime.gcPop"))
	}
	if countBlockKind(wBig, lir.BlockInvoke) != 0 || countOp(wBig, lir.OpLandingPad) != 0 || countOp(wBig, lir.OpResume) != 0 {
		t.Fatalf("c_big_ptr_arg$gowrap (!HasCCallback) expected 0 invoke/lpad/resume, got %d/%d/%d",
			countBlockKind(wBig, lir.BlockInvoke), countOp(wBig, lir.OpLandingPad), countOp(wBig, lir.OpResume))
	}
	globals := make(map[string]bool, len(cgu.Globals))
	for _, g := range cgu.Globals {
		globals[g.Sym] = true
	}
	var rangeBases, rangeRTTIs int
	var foundRTTISym string
	for bi := range wBig.NumBlocks() {
		blk := wBig.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := wBig.Value(blk.ValueID(vi))
			if v.Op == lir.OpFieldPtr && v.AuxSym == "shadow.range.base" {
				rangeBases++
			}
			if v.Op == lir.OpFieldPtr && v.AuxSym == "shadow.range.rtti" {
				rangeRTTIs++
			}
			if v.Op == lir.OpSymAddr && strings.HasPrefix(v.AuxSym, "rtti.") {
				foundRTTISym = v.AuxSym
			}
		}
	}
	if rangeBases != 1 || rangeRTTIs != 1 || foundRTTISym == "" || !globals[foundRTTISym] {
		t.Fatalf("c_big_ptr_arg$gowrap expected 1 ShadowRange with emitted RTTI global, got bases=%d rttis=%d sym=%q present=%v",
			rangeBases, rangeRTTIs, foundRTTISym, globals[foundRTTISym])
	}
	if err := verifyLIRShadowFrameBalance(wBig, map[string]bool{"c_big_ptr_arg": true}); err != nil {
		t.Fatalf("c_big_ptr_arg$gowrap shadow balance failed: %v", err)
	}

	// (c) Verify return-flag EH lowering on Wasm (wasip1/wasm) rewrites the
	//     elided BlockInvoke cleanly with balanced gcPush/gcPop and zero DWARF EH.
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	wPkg := buildGoIRFromSource(t, "main", src, wasmSpec, directive.ScopeUser)
	wFacts := ipa.Analyze([]*goir.RawSummary{wPkg.Summary()}, ipa.PlanOptions{
		EntryID: "main",
	})
	wCGU, err := lower.Run(wPkg, wFacts, lower.Options{
		Target: wasmSpec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(wasm): %v", err)
	}
	if err := wCGU.Verify(); err != nil {
		t.Fatalf("cgu.Verify(wasm): %v", err)
	}
	for _, tc := range []struct {
		sym     string
		pushSym string
	}{
		{"c_elided_ptr$gowrap", "runtime.gcPush1"},
		{"c_big_ptr_arg$gowrap", "runtime.gcPushN"},
	} {
		wf := wCGU.Func(tc.sym)
		if wf == nil {
			t.Fatalf("wasm missing %s", tc.sym)
		}
		if countBlockKind(wf, lir.BlockInvoke) != 0 || countOp(wf, lir.OpLandingPad) != 0 || countOp(wf, lir.OpResume) != 0 {
			t.Fatalf("wasm %s must lower away DWARF EH ops, got invoke=%d lpad=%d resume=%d",
				tc.sym, countBlockKind(wf, lir.BlockInvoke), countOp(wf, lir.OpLandingPad), countOp(wf, lir.OpResume))
		}
		if countCallSym(wf, tc.pushSym) != 1 || countCallSym(wf, "runtime.gcPop") != 1 {
			t.Fatalf("wasm %s expected %s=1 gcPop=1, got %d/%d",
				tc.sym, tc.pushSym, countCallSym(wf, tc.pushSym), countCallSym(wf, "runtime.gcPop"))
		}
	}
}

func TestTryLowerRuntimeCEnvCall(t *testing.T) {
	src := `package runtime

import "unsafe"

//go:noinline
//go:nosplit
func rtCallCSetenv(fn, name, val unsafe.Pointer, overwrite int32) int32 {
	_, _, _, _ = fn, name, val, overwrite
	return 0
}

//go:noinline
//go:nosplit
func rtCallCUnsetenv(fn, name unsafe.Pointer) int32 {
	_, _ = fn, name
	return 0
}

//go:nosplit
func callHooks(setFn, unsetFn, k, v unsafe.Pointer) int32 {
	r1 := rtCallCSetenv(setFn, k, v, 1)
	r2 := rtCallCUnsetenv(unsetFn, k)
	return r1 + r2
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	fn := cgu.Func("runtime.callHooks")
	if fn == nil {
		t.Fatal("missing runtime.callHooks")
	}
	var indirectCalls int
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && (strings.Contains(v.AuxSym, "rtCallCSetenv") || strings.Contains(v.AuxSym, "rtCallCUnsetenv")) {
				t.Fatalf("callHooks must lower %s to OpCallIndirect, not OpCall", v.AuxSym)
			}
			if v.Op == lir.OpCallIndirect {
				indirectCalls++
				if lir.CallConv(v.AuxInt) != lir.CCC {
					t.Fatalf("expected lir.CCC indirect call, got %v", lir.CallConv(v.AuxInt))
				}
				if !v.HasFlag(lir.FlagNoUnwind) {
					t.Fatalf("expected FlagNoUnwind on runtime C env indirect call")
				}
			}
		}
	}
	if indirectCalls != 2 {
		t.Fatalf("expected 2 direct CCC OpCallIndirect instructions, got %d", indirectCalls)
	}
}

func TestInternNativeGoFuncValReturnRooting(t *testing.T) {
	src := `package cwrapret

import "unsafe"

type PtrPair struct {
	A *int32
	N int64
	B unsafe.Pointer
}

type BigPtr80 struct {
	Head unsafe.Pointer
	Pad  [8]int64
	Tail *int32
}

//llgo:link cRetPtr C.c_ret_ptr
func cRetPtr(x int32) *int32 { return nil }

//llgo:link cRetMultiPair C.c_ret_multi_pair
func cRetMultiPair(p *int32) (*int32, PtrPair) { return nil, PtrPair{} }

//llgo:link cRetBigSRet C.c_ret_big_sret
func cRetBigSRet(x int32) BigPtr80 { return BigPtr80{} }

func UseRetWrappers() (func(int32) *int32, func(*int32) (*int32, PtrPair), func(int32) BigPtr80) {
	return cRetPtr, cRetMultiPair, cRetBigSRet
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := buildGoIRFromSource(t, "example.com/cwrapret", src, spec, directive.ScopeUser)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	findFrameAndInvoke := func(t *testing.T, fn *lir.Func, cSym string) (frameID, callID ssa.ValueID, bNorm ssa.BlockID) {
		t.Helper()
		b0 := fn.Block(fn.EntryBlock())
		for vi := range b0.NumValues() {
			v := fn.Value(b0.ValueID(vi))
			if v.Op == lir.OpStackAlloc && v.AuxSym == "gowrap_gc_frame" {
				frameID = v.ID
				break
			}
		}
		if frameID == ssa.NoValue {
			t.Fatalf("%s missing gowrap_gc_frame OpStackAlloc", fn.Spec.Sym)
		}
		for bi := range fn.NumBlocks() {
			blk := fn.Block(ssa.BlockID(bi))
			if blk.Kind() == lir.BlockInvoke && blk.NumControls() == 1 && blk.NumSuccs() == 2 {
				cv := fn.Value(blk.Control(0))
				if cv.Op == lir.OpCall && cv.AuxSym == cSym {
					return frameID, cv.ID, blk.Succ(0)
				}
			}
		}
		t.Fatalf("%s missing BlockInvoke calling %s", fn.Spec.Sym, cSym)
		return ssa.NoValue, ssa.NoValue, 0
	}

	// 1. Single pointer return with zero pointer params: must zero-init slot 0
	//    BEFORE gcPush1, store C return value into slot 0 in bNorm BEFORE
	//    emitCCallExit (OpAtomicCmpXchg / runtime.exitsyscall), and pop after.
	wRet := cgu.Func("c_ret_ptr$gowrap")
	if wRet == nil {
		t.Fatal("missing c_ret_ptr$gowrap")
	}
	if countCallSym(wRet, "runtime.gcPush1") != 1 || countCallSym(wRet, "runtime.gcPop") != 2 {
		t.Fatalf("c_ret_ptr$gowrap expected gcPush1=1 gcPop=2, got %d/%d",
			countCallSym(wRet, "runtime.gcPush1"), countCallSym(wRet, "runtime.gcPop"))
	}
	frameID, cid, bNorm := findFrameAndInvoke(t, wRet, "c_ret_ptr")
	b0 := wRet.Block(wRet.EntryBlock())
	var zeroStoreIdx, pushIdx int = -1, -1
	for vi := range b0.NumValues() {
		v := wRet.Value(b0.ValueID(vi))
		if v.Op == lir.OpStore && v.NumArgs() == 2 {
			dst := wRet.Value(v.ArgID(0))
			val := wRet.Value(v.ArgID(1))
			if dst.Op == lir.OpFieldPtr && dst.ArgID(0) == frameID && val.Op == lir.OpConstNull {
				zeroStoreIdx = vi
			}
		}
		if v.Op == lir.OpCall && v.AuxSym == "runtime.gcPush1" {
			pushIdx = vi
		}
	}
	if zeroStoreIdx < 0 || pushIdx < 0 || zeroStoreIdx >= pushIdx {
		t.Fatalf("c_ret_ptr$gowrap must zero-init result slot before gcPush1 (zeroStoreIdx=%d pushIdx=%d)", zeroStoreIdx, pushIdx)
	}
	normBlk := wRet.Block(bNorm)
	var retStoreIdx, exitIdx int = -1, -1
	for vi := range normBlk.NumValues() {
		v := wRet.Value(normBlk.ValueID(vi))
		if v.Op == lir.OpStore && v.NumArgs() == 2 {
			dst := wRet.Value(v.ArgID(0))
			if dst.Op == lir.OpFieldPtr && dst.ArgID(0) == frameID && v.ArgID(1) == cid {
				retStoreIdx = vi
			}
		}
		if v.Op == lir.OpAtomicCmpXchg && v.AuxSym == "inCSince" && exitIdx < 0 {
			exitIdx = vi
		}
	}
	if retStoreIdx < 0 || exitIdx < 0 || retStoreIdx >= exitIdx {
		t.Fatalf("c_ret_ptr$gowrap must store C return ptr into shadow slot before emitCCallExit (retStoreIdx=%d exitIdx=%d)", retStoreIdx, exitIdx)
	}
	if err := verifyLIRShadowFrameBalance(wRet, map[string]bool{"c_ret_ptr": true, "runtime.exitsyscall": true}); err != nil {
		t.Fatalf("c_ret_ptr$gowrap shadow balance failed: %v", err)
	}

	// 2. Multi-return with pointer-bearing struct (1 param ptr, 3 return ptrs):
	//    must zero-init slots 1..2 before gcPush3 and store all 3 return ptrs
	//    in bNorm before emitCCallExit.
	wMulti := cgu.Func("c_ret_multi_pair$gowrap")
	if wMulti == nil {
		t.Fatal("missing c_ret_multi_pair$gowrap")
	}
	if countCallSym(wMulti, "runtime.gcPush3") != 1 || countCallSym(wMulti, "runtime.gcPop") != 2 {
		t.Fatalf("c_ret_multi_pair$gowrap expected gcPush3=1 gcPop=2, got %d/%d",
			countCallSym(wMulti, "runtime.gcPush3"), countCallSym(wMulti, "runtime.gcPop"))
	}
	mFrame, _, mNorm := findFrameAndInvoke(t, wMulti, "c_ret_multi_pair")
	mb0 := wMulti.Block(wMulti.EntryBlock())
	var mNullStores, mPushIdx int = 0, -1
	for vi := range mb0.NumValues() {
		v := wMulti.Value(mb0.ValueID(vi))
		if v.Op == lir.OpCall && v.AuxSym == "runtime.gcPush3" {
			mPushIdx = vi
			break
		}
		if v.Op == lir.OpStore && v.NumArgs() == 2 {
			dst := wMulti.Value(v.ArgID(0))
			val := wMulti.Value(v.ArgID(1))
			if dst.Op == lir.OpFieldPtr && dst.ArgID(0) == mFrame && val.Op == lir.OpConstNull {
				mNullStores++
			}
		}
	}
	if mPushIdx < 0 || mNullStores != 2 {
		t.Fatalf("c_ret_multi_pair$gowrap expected 2 zero-init result slots before gcPush3, got nullStores=%d pushIdx=%d", mNullStores, mPushIdx)
	}
	mNormBlk := wMulti.Block(mNorm)
	var mRetStores int
	var mExitIdx = -1
	for vi := range mNormBlk.NumValues() {
		v := wMulti.Value(mNormBlk.ValueID(vi))
		if v.Op == lir.OpAtomicCmpXchg && v.AuxSym == "inCSince" {
			mExitIdx = vi
			break
		}
		if v.Op == lir.OpStore && v.NumArgs() == 2 {
			dst := wMulti.Value(v.ArgID(0))
			if dst.Op == lir.OpFieldPtr && dst.ArgID(0) == mFrame {
				mRetStores++
			}
		}
	}
	if mExitIdx < 0 || mRetStores != 3 {
		t.Fatalf("c_ret_multi_pair$gowrap expected 3 return ptr stores before emitCCallExit, got stores=%d exitIdx=%d", mRetStores, mExitIdx)
	}
	if err := verifyLIRShadowFrameBalance(wMulti, map[string]bool{"c_ret_multi_pair": true, "runtime.exitsyscall": true}); err != nil {
		t.Fatalf("c_ret_multi_pair$gowrap shadow balance failed: %v", err)
	}

	// 3. Large >64B pointer-bearing sret return: must zero-init ShadowRange
	//    before gcPushN and populate (sret Param, RTTI) in bNorm before emitCCallExit.
	wBig := cgu.Func("c_ret_big_sret$gowrap")
	if wBig == nil {
		t.Fatal("missing c_ret_big_sret$gowrap")
	}
	if countCallSym(wBig, "runtime.gcPushN") != 1 || countCallSym(wBig, "runtime.gcPop") != 2 {
		t.Fatalf("c_ret_big_sret$gowrap expected gcPushN=1 gcPop=2, got %d/%d",
			countCallSym(wBig, "runtime.gcPushN"), countCallSym(wBig, "runtime.gcPop"))
	}
	bFrame, _, bBigNorm := findFrameAndInvoke(t, wBig, "c_ret_big_sret")
	bb0 := wBig.Block(wBig.EntryBlock())
	var zeroBaseBeforePush, zeroRTTIBeforePush bool
	for vi := range bb0.NumValues() {
		v := wBig.Value(bb0.ValueID(vi))
		if v.Op == lir.OpCall && v.AuxSym == "runtime.gcPushN" {
			break
		}
		if v.Op == lir.OpStore && v.NumArgs() == 2 {
			dst := wBig.Value(v.ArgID(0))
			val := wBig.Value(v.ArgID(1))
			if dst.Op == lir.OpFieldPtr && dst.ArgID(0) == bFrame && val.Op == lir.OpConstNull {
				if dst.AuxSym == "shadow.range.base" {
					zeroBaseBeforePush = true
				}
				if dst.AuxSym == "shadow.range.rtti" {
					zeroRTTIBeforePush = true
				}
			}
		}
	}
	if !zeroBaseBeforePush || !zeroRTTIBeforePush {
		t.Fatalf("c_ret_big_sret$gowrap must zero-init sret ShadowRange before gcPushN (base=%v rtti=%v)", zeroBaseBeforePush, zeroRTTIBeforePush)
	}
	bigNormBlk := wBig.Block(bBigNorm)
	var setBaseBeforeExit, setRTTIBeforeExit bool
	for vi := range bigNormBlk.NumValues() {
		v := wBig.Value(bigNormBlk.ValueID(vi))
		if v.Op == lir.OpAtomicCmpXchg && v.AuxSym == "inCSince" {
			break
		}
		if v.Op == lir.OpStore && v.NumArgs() == 2 {
			dst := wBig.Value(v.ArgID(0))
			val := wBig.Value(v.ArgID(1))
			if dst.Op == lir.OpFieldPtr && dst.ArgID(0) == bFrame {
				if dst.AuxSym == "shadow.range.base" && val.Op == lir.OpParam && val.AuxInt == 0 {
					setBaseBeforeExit = true
				}
				if dst.AuxSym == "shadow.range.rtti" && val.Op == lir.OpSymAddr && strings.HasPrefix(val.AuxSym, "rtti.") {
					setRTTIBeforeExit = true
				}
			}
		}
	}
	if !setBaseBeforeExit || !setRTTIBeforeExit {
		t.Fatalf("c_ret_big_sret$gowrap must populate sret ShadowRange before emitCCallExit (base=%v rtti=%v)", setBaseBeforeExit, setRTTIBeforeExit)
	}
	if err := verifyLIRShadowFrameBalance(wBig, map[string]bool{"c_ret_big_sret": true, "runtime.exitsyscall": true}); err != nil {
		t.Fatalf("c_ret_big_sret$gowrap shadow balance failed: %v", err)
	}

	// 4. Single-M elided C-call state: no emitCCallExit safepoint after cid, so
	//    a return-only pointer C wrapper omits unnecessary shadow frame setup.
	elideSrc := `package main

//llgo:link cElidedRetPtr C.c_elided_ret_ptr
func cElidedRetPtr(x int32) *int32 { return nil }

var sink func(int32) *int32

func main() { sink = cElidedRetPtr }
`
	elidePkg := buildGoIRFromSource(t, "main", elideSrc, spec, directive.ScopeUser)
	elideFacts := ipa.Analyze([]*goir.RawSummary{elidePkg.Summary()}, ipa.PlanOptions{EntryID: "main"})
	elideCGU, err := lower.Run(elidePkg, elideFacts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(elided): %v", err)
	}
	wElide := elideCGU.Func("c_elided_ret_ptr$gowrap")
	if wElide == nil {
		t.Fatal("missing c_elided_ret_ptr$gowrap")
	}
	if countCallPrefix(wElide, "runtime.gcPush") != 0 || countCallSym(wElide, "runtime.exitsyscall") != 0 {
		t.Fatalf("elided return-only $gowrap must omit gcPush/exitsyscall, got gcPush=%d exitsyscall=%d",
			countCallPrefix(wElide, "runtime.gcPush"), countCallSym(wElide, "runtime.exitsyscall"))
	}
}
