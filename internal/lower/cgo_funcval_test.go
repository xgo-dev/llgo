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

	// Pointer-bearing elided wrapper: zero cState/exitsyscall, balanced BlockInvoke + OpLandingPad + gcPop + OpResume.
	wPtr := cgu.Func("c_elided_ptr$gowrap")
	if wPtr == nil {
		t.Fatal("missing c_elided_ptr$gowrap")
	}
	if countCallSym(wPtr, "runtime.exitsyscall") != 0 || countOp(wPtr, lir.OpAtomicStore) != 0 {
		t.Fatalf("elided c_elided_ptr$gowrap must omit cState/exitsyscall, got exitsyscall=%d atomicStore=%d",
			countCallSym(wPtr, "runtime.exitsyscall"), countOp(wPtr, lir.OpAtomicStore))
	}
	if countBlockKind(wPtr, lir.BlockInvoke) != 1 || countOp(wPtr, lir.OpLandingPad) != 1 || countOp(wPtr, lir.OpResume) != 1 {
		t.Fatalf("elided c_elided_ptr$gowrap with shadow frame must use BlockInvoke+OpLandingPad+OpResume, got invoke=%d lpad=%d resume=%d",
			countBlockKind(wPtr, lir.BlockInvoke), countOp(wPtr, lir.OpLandingPad), countOp(wPtr, lir.OpResume))
	}
	if countCallSym(wPtr, "runtime.gcPush1") != 1 || countCallSym(wPtr, "runtime.gcPop") != 2 {
		t.Fatalf("elided c_elided_ptr$gowrap expected gcPush1=1 gcPop=2, got %d/%d",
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

	// (b) Large-aggregate pointer-bearing param emits ShadowRange + runtime.gcPushN + runtime.gcPop.
	wBig := cgu.Func("c_big_ptr_arg$gowrap")
	if wBig == nil {
		t.Fatal("missing c_big_ptr_arg$gowrap")
	}
	if countCallSym(wBig, "runtime.gcPushN") != 1 || countCallSym(wBig, "runtime.gcPop") != 2 {
		t.Fatalf("c_big_ptr_arg$gowrap expected gcPushN=1 gcPop=2, got %d/%d",
			countCallSym(wBig, "runtime.gcPushN"), countCallSym(wBig, "runtime.gcPop"))
	}
	if countBlockKind(wBig, lir.BlockInvoke) != 1 || countOp(wBig, lir.OpLandingPad) != 1 || countOp(wBig, lir.OpResume) != 1 {
		t.Fatalf("c_big_ptr_arg$gowrap expected BlockInvoke+OpLandingPad+OpResume, got invoke=%d lpad=%d resume=%d",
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
		if countCallSym(wf, tc.pushSym) != 1 || countCallSym(wf, "runtime.gcPop") != 2 {
			t.Fatalf("wasm %s expected %s=1 gcPop=2, got %d/%d",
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
