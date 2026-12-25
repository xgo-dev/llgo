package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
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

	// 2. Non-blocking C wrapper: direct OpCall with AttrNoUnwind, no exitsyscall.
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
