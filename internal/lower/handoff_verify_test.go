package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

// TestPreHandoffSafepointGateMutants verifies the LIR CFG + transitive
// call-graph pre-handoff safepoint verifier (LLGO0180) end-to-end through
// lower.Run with all negative and positive control mutants:
//   - Mutant 1: multi-layer non-alloc safepoint (helperA -> helperB -> gcSTWPark)
//     before the handoff barrier MUST FAIL and report the exact call chain.
//   - Mutant 2: multi-layer alloc safepoint (helperA -> helperB -> gcAllocNoScan)
//     before the handoff barrier MUST FAIL and report the exact call chain.
//   - Mutant 3: valid rtAllocZeroed / gcAllocObjectNoTrigger before the handoff
//     barrier MUST PASS.
//   - Mutant 4: safepoint (gcAlloc) strictly AFTER the handoff barrier in the
//     outer dispatch entrypoint MUST PASS (no false positive).
//   - Mutant 5: multi-layer non-alloc safepoint inside a pure pre-handoff /
//     nosplit boundary helper (osFutexWait -> helperA -> helperB -> gcSTWPark)
//     MUST FAIL with the exact call chain.
//   - Mutant 6: detached-M syscall window (rtProfWaitWake) hitting a safepoint
//     between entersyscallblock and exitsyscall MUST FAIL with exact chain.
//   - Mutant 7: safepoint inside gcAllocSmallRefillNoTrigger transitively
//     reached from rtAllocZeroed MUST FAIL with the exact call chain.
//   - Mutant 8: safepoint on a non-barrier early-return path before the
//     handoff barrier MUST FAIL with the exact call chain.
//   - Mutant 9: pre-handoff call to runtime.coroSuspend rewritten by
//     AttachRuntimeInlineHooksWithOptions into __llgo.inline.coroSuspend MUST
//     FAIL with LLGO0180.
//   - Unconditional enforcement: enforced for package runtime even when
//     lir.VerifyEnabled() is false (-1), as well as under lir.PushVerify().
func TestPreHandoffSafepointGateMutants(t *testing.T) {
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	opts := lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	}

	const commonDecls = `package runtime

import "unsafe"

func gcSTWPark()
func gcAllocNoScan(size uintptr) unsafe.Pointer
func gcAlloc(size uintptr, rtti unsafe.Pointer) unsafe.Pointer
func gcAllocObjectNoTrigger(size uintptr, noscan bool) unsafe.Pointer
func entersyscallblock()
func exitsyscall()

//go:noinline
//go:nosplit
func rtAllocZeroed(size uintptr) unsafe.Pointer {
	return gcAllocObjectNoTrigger(size, false)
}

//go:noinline
func rtWasmInvokeReflectCallback(cb, ctx, frame unsafe.Pointer, retValid *bool, regs unsafe.Pointer) {
	if cb == nil {
		return
	}
	f := *(*func(unsafe.Pointer, unsafe.Pointer, *bool, unsafe.Pointer))(cb)
	f(ctx, frame, retValid, regs)
}
`

	t.Run("mutant1_multilayer_nonalloc_safepoint_before_barrier_fails", func(t *testing.T) {
		src := commonDecls + `
//go:noinline
//go:nosplit
func helperB() { gcSTWPark() }

//go:noinline
//go:nosplit
func helperA() { helperB() }

func rtWasmMakeFuncCall(ctx unsafe.Pointer, rawArgs *uint64, nRawArgs int32, rawRet *uint64, isMethod bool) {
	_, _, _ = rawArgs, nRawArgs, isMethod
	frame := rtAllocZeroed(64)
	helperA()
	rtWasmInvokeReflectCallback(ctx, ctx, frame, nil, unsafe.Pointer(rawRet))
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatal("expected LLGO0180 error for multi-layer non-alloc safepoint before barrier")
		}
		msg := err.Error()
		wantChain := "runtime.rtWasmMakeFuncCall -> runtime.helperA -> runtime.helperB -> runtime.gcSTWPark"
		if !strings.Contains(msg, "LLGO0180") || !strings.Contains(msg, wantChain) {
			t.Fatalf("expected LLGO0180 with exact chain %q, got:\n%s", wantChain, msg)
		}
	})

	t.Run("mutant2_multilayer_alloc_safepoint_before_barrier_fails", func(t *testing.T) {
		src := commonDecls + `
//go:noinline
//go:nosplit
func helperB() unsafe.Pointer { return gcAllocNoScan(32) }

//go:noinline
//go:nosplit
func helperA() unsafe.Pointer { return helperB() }

func rtWasmMakeFuncCall(ctx unsafe.Pointer, rawArgs *uint64, nRawArgs int32, rawRet *uint64, isMethod bool) {
	_, _, _ = rawArgs, nRawArgs, isMethod
	frame := helperA()
	rtWasmInvokeReflectCallback(ctx, ctx, frame, nil, unsafe.Pointer(rawRet))
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatal("expected LLGO0180 error for multi-layer alloc safepoint before barrier")
		}
		msg := err.Error()
		wantChain := "runtime.rtWasmMakeFuncCall -> runtime.helperA -> runtime.helperB -> runtime.gcAllocNoScan"
		if !strings.Contains(msg, "LLGO0180") || !strings.Contains(msg, wantChain) {
			t.Fatalf("expected LLGO0180 with exact chain %q, got:\n%s", wantChain, msg)
		}
	})

	t.Run("mutant3_valid_notrigger_alloc_before_barrier_passes", func(t *testing.T) {
		src := commonDecls + `
//go:noinline
//go:nosplit
func rtWasmPrepareMakeFuncFrame(ctx unsafe.Pointer) unsafe.Pointer {
	_ = gcAllocObjectNoTrigger(16, false)
	return rtAllocZeroed(64)
}

func rtWasmMakeFuncCall(ctx unsafe.Pointer, rawArgs *uint64, nRawArgs int32, rawRet *uint64, isMethod bool) {
	_, _, _ = rawArgs, nRawArgs, isMethod
	frame := rtWasmPrepareMakeFuncFrame(ctx)
	rtWasmInvokeReflectCallback(ctx, ctx, frame, nil, unsafe.Pointer(rawRet))
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		if _, err := lower.Run(pkg, nil, opts); err != nil {
			t.Fatalf("valid rtAllocZeroed / gcAllocObjectNoTrigger before handoff barrier must pass, got: %v", err)
		}
	})

	t.Run("mutant4_safepoint_after_handoff_barrier_passes", func(t *testing.T) {
		src := commonDecls + `
func rtWasmMakeFuncCall(ctx unsafe.Pointer, rawArgs *uint64, nRawArgs int32, rawRet *uint64, isMethod bool) {
	_, _, _ = rawArgs, nRawArgs, isMethod
	frame := rtAllocZeroed(64)
	rtWasmInvokeReflectCallback(ctx, ctx, frame, nil, unsafe.Pointer(rawRet))
	_ = gcAlloc(32, nil)
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		if _, err := lower.Run(pkg, nil, opts); err != nil {
			t.Fatalf("gcAlloc strictly after handoff barrier must pass without false positive, got: %v", err)
		}
	})

	t.Run("mutant5_pure_boundary_helper_multilayer_safepoint_fails", func(t *testing.T) {
		src := commonDecls + `
//go:noinline
//go:nosplit
func helperB() { gcSTWPark() }

//go:noinline
//go:nosplit
func helperA() { helperB() }

//go:noinline
//go:nosplit
func osFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	_, _, _ = addr, val, timeoutNs
	helperA()
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatal("expected LLGO0180 error for osFutexWait transitively reaching gcSTWPark")
		}
		msg := err.Error()
		wantChain := "runtime.osFutexWait -> runtime.helperA -> runtime.helperB -> runtime.gcSTWPark"
		if !strings.Contains(msg, "LLGO0180") || !strings.Contains(msg, wantChain) {
			t.Fatalf("expected LLGO0180 with exact chain %q, got:\n%s", wantChain, msg)
		}
	})

	t.Run("mutant6_detached_window_safepoint_fails", func(t *testing.T) {
		src := commonDecls + `
//go:noinline
//go:nosplit
func helperAlloc() unsafe.Pointer { return gcAllocNoScan(16) }

//go:noinline
//go:nosplit
func rtProfWaitWake(seq uint32) {
	_ = seq
	entersyscallblock()
	_ = helperAlloc()
	exitsyscall()
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatal("expected LLGO0180 error for safepoint inside rtProfWaitWake detached-M window")
		}
		msg := err.Error()
		wantChain := "runtime.rtProfWaitWake -> runtime.helperAlloc -> runtime.gcAllocNoScan"
		if !strings.Contains(msg, "LLGO0180") || !strings.Contains(msg, wantChain) {
			t.Fatalf("expected LLGO0180 with exact chain %q, got:\n%s", wantChain, msg)
		}
	})

	t.Run("mutant7_notrigger_refill_core_safepoint_fails", func(t *testing.T) {
		src := `package runtime

import "unsafe"

func gcSTWPark()

//go:noinline
//go:nosplit
func refillHelper() { gcSTWPark() }

//go:noinline
//go:nosplit
func gcAllocSmallRefillNoTrigger(cls int, ns uint8, needZero, singleSlot bool) (unsafe.Pointer, bool) {
	_, _, _, _ = cls, ns, needZero, singleSlot
	refillHelper()
	return nil, false
}

//go:noinline
//go:nosplit
func gcAllocSmall(cls int, ns uint8) unsafe.Pointer {
	p, _ := gcAllocSmallRefillNoTrigger(cls, ns, true, true)
	return p
}

//go:noinline
//go:nosplit
func gcAllocObjectNoTrigger(size uintptr, noscan bool) unsafe.Pointer {
	_, _ = size, noscan
	return gcAllocSmall(1, 0)
}

//go:noinline
//go:nosplit
func rtAllocZeroed(size uintptr) unsafe.Pointer {
	return gcAllocObjectNoTrigger(size, false)
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatal("expected LLGO0180 error when gcAllocSmallRefillNoTrigger reaches gcSTWPark")
		}
		msg := err.Error()
		wantChain := "runtime.rtAllocZeroed -> runtime.gcAllocObjectNoTrigger -> runtime.gcAllocSmall -> runtime.gcAllocSmallRefillNoTrigger -> runtime.refillHelper -> runtime.gcSTWPark"
		if !strings.Contains(msg, "LLGO0180") || !strings.Contains(msg, wantChain) {
			t.Fatalf("expected LLGO0180 with exact chain %q, got:\n%s", wantChain, msg)
		}
	})

	t.Run("mutant8_nonbarrier_early_return_safepoint_fails", func(t *testing.T) {
		src := commonDecls + `
//go:noinline
//go:nosplit
func helperB() { gcSTWPark() }

//go:noinline
//go:nosplit
func helperA() { helperB() }

func rtWasmMakeFuncCall(ctx unsafe.Pointer, rawArgs *uint64, nRawArgs int32, rawRet *uint64, isMethod bool) {
	_, _, _ = rawArgs, nRawArgs, isMethod
	if ctx == nil {
		helperA()
		return
	}
	frame := rtAllocZeroed(64)
	rtWasmInvokeReflectCallback(ctx, ctx, frame, nil, unsafe.Pointer(rawRet))
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatal("expected LLGO0180 error for safepoint on non-barrier early-return path")
		}
		msg := err.Error()
		wantChain := "runtime.rtWasmMakeFuncCall -> runtime.helperA -> runtime.helperB -> runtime.gcSTWPark"
		if !strings.Contains(msg, "LLGO0180") || !strings.Contains(msg, wantChain) {
			t.Fatalf("expected LLGO0180 with exact chain %q, got:\n%s", wantChain, msg)
		}
	})

	t.Run("mutant9_inlined_coro_suspend_before_barrier_fails", func(t *testing.T) {
		src := commonDecls + `
//go:noinline
//go:nosplit
func coroSuspend(reason int32, payload unsafe.Pointer) {
	_, _ = reason, payload
}

//go:noinline
//go:nosplit
func helperSuspend() {
	coroSuspend(0, nil)
}

func rtWasmMakeFuncCall(ctx unsafe.Pointer, rawArgs *uint64, nRawArgs int32, rawRet *uint64, isMethod bool) {
	_, _, _ = rawArgs, nRawArgs, isMethod
	frame := rtAllocZeroed(64)
	helperSuspend()
	rtWasmInvokeReflectCallback(ctx, ctx, frame, nil, unsafe.Pointer(rawRet))
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatal("expected LLGO0180 error for pre-handoff __llgo.inline.coroSuspend call")
		}
		msg := err.Error()
		wantChain := "runtime.rtWasmMakeFuncCall -> runtime.helperSuspend -> __llgo.inline.coroSuspend"
		if !strings.Contains(msg, "LLGO0180") || !strings.Contains(msg, wantChain) {
			t.Fatalf("expected LLGO0180 with exact chain %q, got:\n%s", wantChain, msg)
		}
	})

	t.Run("enforced_unconditionally_without_verify_mode", func(t *testing.T) {
		if !goir.VerifyEnabled() {
			t.Fatal("downstream internal/lower test expected goir.VerifyEnabled() == true by default under go test")
		}
		if !lir.VerifyEnabled() {
			t.Fatal("downstream internal/lower test expected lir.VerifyEnabled() == true by default under go test")
		}
		src := commonDecls + `
//go:noinline
//go:nosplit
func osSleepNs(ns int64) {
	_ = ns
	gcSTWPark()
}
`
		pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
		lir.SetVerifyModeForTest(-1)
		defer lir.SetVerifyModeForTest(0)

		if _, err := lower.Run(pkg, nil, opts); err == nil || !strings.Contains(err.Error(), "LLGO0180") {
			t.Fatalf("package runtime must enforce LLGO0180 unconditionally even when VerifyEnabled() is false, got: %v", err)
		}

		lir.PushVerify()
		defer lir.PopVerify()
		if _, err := lower.Run(pkg, nil, opts); err == nil || !strings.Contains(err.Error(), "LLGO0180") {
			t.Fatalf("PushVerify (-verify) must also enforce LLGO0180, got: %v", err)
		}
	})
}

func TestRuntimeUnwindTableEntrypointsDisableTailCalls(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package runtime

//go:noinline
func ehRaisePanicVal(x int) int { return x + 1 }

//go:noinline
func gopanic(x int) { _ = ehRaisePanicVal(x) }

//go:noinline
func Goexit() { _ = ehRaisePanicVal(0) }

//go:noinline
func Callers(skip int) int { return ehRaisePanicVal(skip) }

//go:noinline
func Caller(skip int) int { return ehRaisePanicVal(skip) }

//go:noinline
func Stack(all bool) int {
	if all {
		return ehRaisePanicVal(1)
	}
	return 0
}
`
	pkg := buildGoIRFromSource(t, "runtime", src, spec, directive.ScopeRuntime)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	for _, sym := range []string{
		"runtime.gopanic",
		"runtime.Goexit",
		"runtime.ehRaisePanicVal",
		"runtime.Callers",
		"runtime.Caller",
		"runtime.Stack",
	} {
		fn := cgu.Func(sym)
		if fn == nil || fn.NumBlocks() == 0 {
			t.Fatalf("missing defined function %s", sym)
		}
		if !fn.Spec.HasAttr(lir.AttrNoTailCalls) {
			t.Errorf("%s missing lir.AttrNoTailCalls (attrs=%#x)", sym, fn.Spec.Attr)
		}
	}
}
