package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

// TestPreHandoffSoleRootRuleIntegrity verifies DefaultRuntimePreHandoffRules
// has no duplicate or malformed rule entries and covers all three critical
// sole-root boundary families (coro resume, C callback/foreign-M, panic/defer EH).
func TestPreHandoffSoleRootRuleIntegrity(t *testing.T) {
	rules := lower.DefaultRuntimePreHandoffRules()
	seen := make(map[string]bool, len(rules))
	for _, r := range rules {
		if r.Sym == "" {
			t.Fatal("DefaultRuntimePreHandoffRules contains empty Sym")
		}
		if seen[r.Sym] {
			t.Fatalf("DefaultRuntimePreHandoffRules contains duplicate rule for %q", r.Sym)
		}
		seen[r.Sym] = true
		switch r.Mode {
		case lower.PreHandoffWholeFunc:
		case lower.PreHandoffBeforeBarrier:
			if !r.BarrierIndirect && len(r.BarrierCallees) == 0 {
				t.Fatalf("PreHandoffBeforeBarrier rule %q has neither BarrierIndirect nor BarrierCallees", r.Sym)
			}
		case lower.PreHandoffBetweenWindow:
			if r.WindowStartCallee == "" {
				t.Fatalf("PreHandoffBetweenWindow rule %q missing WindowStartCallee", r.Sym)
			}
		default:
			t.Fatalf("unknown PreHandoffMode %d for %q", r.Mode, r.Sym)
		}
	}

	required := []string{
		// Coroutine cross-M resume / launch / completion-latch boundaries.
		"runtime.rtStepGRunInitial",
		"runtime.rtCallFuncVal0",
		"runtime.rtCallRawFn0",
		"runtime.rtCallRawFn1",
		"runtime.rtStepGResume",
		"runtime.rtCallResume",
		"runtime.rtCoroRunInitial",
		"runtime.rtCoroRunResume",
		"runtime.rtCompletedChildResume",
		"runtime.rtStepGResumePopParent",
		"runtime.rtRethrowChildResume",
		"runtime.rtCommitParkedG",
		"runtime.rtAdvanceCursor",
		"runtime.rtStepGHandleDoneSusp",
		"runtime.rtStepGHandleUnwind",
		"runtime.coroAllocFrame",
		"runtime.coroAllocFrameDesc",
		"runtime.coroFreeFrame",
		"runtime.coroPoolAlloc",
		// C callback / foreign-thread entry-exit boundaries.
		"runtime.cgocallbackExit",
		"runtime.cgocallbackUnwind",
		"runtime.rtExtCallbackCleanupBeforeIdle",
		"runtime.rtAttachForeignM",
		"runtime.rtExtThreadDestructor",
		"runtime.rtExtPublishTLS",
		"runtime.rtExtClearTLS",
		"runtime.rtExtCallbackBegin",
		"runtime.rtExtCallbackEnd",
		"runtime.rtRegisterExtThreadExitHook",
		// Panic / defer / recover EH boundaries.
		"runtime.ehRaisePanicVal",
		"runtime.ehRaiseGoexit",
		"runtime.ehTakeUnwind",
		"runtime.ehSetUnwind",
		"runtime.ehRethrow",
		"__llgo_eh_enter_lpad",
		"__llgo_eh_end_catch",
		"runtime.ehRecoverDirect",
		"runtime.ehSaveAndClear",
		"runtime.ehRestore",
		"runtime.ehBridgeCatchNative",
		"runtime.ehBridgePrepareNative",
		"__llgo_eh_personality",
		"runtime.ehDrivePanicDeferChild",
		"runtime.ehWrapSuspendedPanicDefer",
		"runtime.ehWrapSuspendedGoexitDefer",
		"runtime.rtWrapRecoveredSuspend",
		"runtime.rtWrapAddNamedResult",
	}
	for _, sym := range required {
		if !seen[sym] {
			t.Errorf("DefaultRuntimePreHandoffRules missing required boundary symbol %q", sym)
		}
	}
}

// TestPreHandoffSoleRootBoundaryMutants proves via LIR mutation tests that
// injecting a GC safepoint inside any prohibited no-safepoint window across
// all three critical sole-root boundary families is deterministically rejected
// with diagnostic LLGO0180 and the exact witness call chain, while valid
// non-triggering allocators and post-barrier safepoints pass without false positives.
func TestPreHandoffSoleRootBoundaryMutants(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	opts := lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	}

	const decls = `package runtime

import "unsafe"

func gcSTWPark()
func gcSTWCheck()
func gcAllocNoScan(size uintptr) unsafe.Pointer
func gcAlloc(size uintptr, rtti unsafe.Pointer) unsafe.Pointer
func gcAllocObjectNoTrigger(size uintptr, noscan bool) unsafe.Pointer
func rtExitIdleM(mp unsafe.Pointer)
func rtFinishGOnM(mp, gp unsafe.Pointer)

//go:noinline
//go:nosplit
func rtAllocZeroed(size uintptr) unsafe.Pointer {
	return gcAllocObjectNoTrigger(size, false)
}

//go:noinline
//go:nosplit
func badLeafSTW() { gcSTWPark() }

//go:noinline
//go:nosplit
func badHopSTW() { badLeafSTW() }

//go:noinline
//go:nosplit
func badLeafAlloc() unsafe.Pointer { return gcAllocNoScan(32) }

//go:noinline
//go:nosplit
func badHopAlloc() unsafe.Pointer { return badLeafAlloc() }
`

	assertReject := func(t *testing.T, src, wantChain string) {
		t.Helper()
		pkg := buildGoIRFromSource(t, "runtime", decls+src, spec, directive.ScopeRuntime)
		_, err := lower.Run(pkg, nil, opts)
		if err == nil {
			t.Fatalf("expected LLGO0180 rejection containing %q, got nil", wantChain)
		}
		msg := err.Error()
		if !strings.Contains(msg, "LLGO0180") || !strings.Contains(msg, wantChain) {
			t.Fatalf("expected LLGO0180 with witness %q, got:\n%s", wantChain, msg)
		}
	}

	assertAccept := func(t *testing.T, src string) {
		t.Helper()
		pkg := buildGoIRFromSource(t, "runtime", decls+src, spec, directive.ScopeRuntime)
		if _, err := lower.Run(pkg, nil, opts); err != nil {
			t.Fatalf("expected valid sole-root boundary control to pass, got: %v", err)
		}
	}

	// --- Family 1: Coroutine cross-M resume / launch / completion-latch ---

	t.Run("coro_rtStepGResume_safepoint_before_barrier_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func rtCallResume(pc uintptr, tls, frame, retOut unsafe.Pointer) int32 {
	if pc == 0 {
		return 0
	}
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&pc))
	return f(tls, frame, retOut)
}

//go:noinline
//go:nosplit
func rtStepGResume(mp, tls, gp unsafe.Pointer) {
	badHopSTW()
	_ = rtCallResume(1, tls, gp, mp)
}
`, "runtime.rtStepGResume -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")
	})

	t.Run("coro_rtStepGResume_safepoint_after_barrier_passes", func(t *testing.T) {
		assertAccept(t, `
//go:noinline
//go:nosplit
func rtCallResume(pc uintptr, tls, frame, retOut unsafe.Pointer) int32 {
	if pc == 0 {
		return 0
	}
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&pc))
	return f(tls, frame, retOut)
}

//go:noinline
//go:nosplit
func rtStepGResume(mp, tls, gp unsafe.Pointer) {
	_ = rtCallResume(1, tls, gp, mp)
	_ = gcAlloc(32, nil)
}
`)
	})

	t.Run("coro_rtCallResume_safepoint_before_indirect_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func rtCallResume(pc uintptr, tls, frame, retOut unsafe.Pointer) int32 {
	_ = badHopAlloc()
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&pc))
	return f(tls, frame, retOut)
}
`, "runtime.rtCallResume -> runtime.badHopAlloc -> runtime.badLeafAlloc -> runtime.gcAllocNoScan")
	})

	t.Run("coro_rtStepGRunInitial_safepoint_before_trampoline_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func rtCallRawFn1(fn, arg unsafe.Pointer) {
	if fn == nil {
		return
	}
	f := *(*func(unsafe.Pointer))(fn)
	f(arg)
}

//go:noinline
//go:nosplit
func rtStepGRunInitial(fn, arg unsafe.Pointer) {
	badHopSTW()
	rtCallRawFn1(fn, arg)
}
`, "runtime.rtStepGRunInitial -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")
	})

	t.Run("coro_rtCompletedChildResume_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func rtCompletedChildResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	_ = badHopAlloc()
	return 0
}
`, "runtime.rtCompletedChildResume -> runtime.badHopAlloc -> runtime.badLeafAlloc -> runtime.gcAllocNoScan")
	})

	t.Run("coro_rtCommitParkedG_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func rtCommitParkedG(mp, gp unsafe.Pointer) {
	_, _ = mp, gp
	badHopSTW()
}
`, "runtime.rtCommitParkedG -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")
	})

	t.Run("coro_rtStepGHandleUnwind_parent_resume_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func rtStepGHandleUnwind(mp, gp, af unsafe.Pointer) bool {
	if af == nil {
		rtFinishGOnM(mp, gp)
		return true
	}
	_ = badHopAlloc()
	return false
}
`, "runtime.rtStepGHandleUnwind -> runtime.badHopAlloc -> runtime.badLeafAlloc -> runtime.gcAllocNoScan")
	})

	t.Run("coro_rtRethrowChildResume_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func rtRethrowChildResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	badHopSTW()
	return 2
}
`, "runtime.rtRethrowChildResume -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")
	})

	t.Run("coro_alloc_frame_desc_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func coroAllocFrameDesc(size uintptr, desc unsafe.Pointer) unsafe.Pointer {
	_, _ = size, desc
	return badHopAlloc()
}
`, "runtime.coroAllocFrameDesc -> runtime.badHopAlloc -> runtime.badLeafAlloc -> runtime.gcAllocNoScan")
	})

	// --- Family 2: C callback return / foreign-thread entry-exit ---

	t.Run("cgo_cgocallbackExit_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func cgocallbackExit(saved int32) {
	_ = saved
	badHopSTW()
}
`, "runtime.cgocallbackExit -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")
	})

	t.Run("cgo_cgocallbackUnwind_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func cgocallbackUnwind(saved int32, ex unsafe.Pointer) {
	_, _ = saved, ex
	_ = badHopAlloc()
}
`, "runtime.cgocallbackUnwind -> runtime.badHopAlloc -> runtime.badLeafAlloc -> runtime.gcAllocNoScan")
	})

	t.Run("cgo_rtAttachForeignM_safepoint_after_exitIdle_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func rtAttachForeignM(mp unsafe.Pointer) unsafe.Pointer {
	rtExitIdleM(mp)
	_ = badHopAlloc()
	return mp
}
`, "runtime.rtAttachForeignM -> runtime.badHopAlloc -> runtime.badLeafAlloc -> runtime.gcAllocNoScan")
	})

	t.Run("cgo_rtAttachForeignM_notrigger_after_exitIdle_passes", func(t *testing.T) {
		assertAccept(t, `
//go:noinline
//go:nosplit
func rtExtPublishTLS(mp unsafe.Pointer) { _ = mp }

//go:noinline
//go:nosplit
func rtAttachForeignM(mp unsafe.Pointer) unsafe.Pointer {
	gcSTWCheck()
	rtExitIdleM(mp)
	_ = rtAllocZeroed(32)
	rtExtPublishTLS(mp)
	return mp
}
`)
	})

	t.Run("cgo_rtExtThreadDestructor_safepoint_after_cbExit_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func cgocallbackExit(saved int32) { _ = saved }

//go:noinline
//go:nosplit
func rtExtThreadDestructor(raw unsafe.Pointer) {
	_ = raw
	cgocallbackExit(3)
	badHopSTW()
}
`, "runtime.rtExtThreadDestructor -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")
	})

	t.Run("cgo_rtExtClearTLS_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func rtExtClearTLS(mp unsafe.Pointer) {
	_ = mp
	badHopSTW()
}
`, "runtime.rtExtClearTLS -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")
	})

	// --- Family 3: Panic / defer / recover Return-Flag EH ---

	t.Run("eh_ehRaisePanicVal_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func ehRaisePanicVal(typ, data unsafe.Pointer) {
	_, _ = typ, data
	_ = badHopAlloc()
}
`, "runtime.ehRaisePanicVal -> runtime.badHopAlloc -> runtime.badLeafAlloc -> runtime.gcAllocNoScan")
	})

	t.Run("eh_ehRaisePanicVal_notrigger_alloc_passes", func(t *testing.T) {
		assertAccept(t, `
//go:noinline
//go:nosplit
func ehSetUnwind(ex unsafe.Pointer) { _ = ex }

//go:noinline
//go:nosplit
func ehRaisePanicVal(typ, data unsafe.Pointer) {
	_, _ = typ, data
	ex := rtAllocZeroed(64)
	ehSetUnwind(ex)
}
`)
	})

	t.Run("eh_enter_lpad_linkname_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:linkname ehEnterLpad __llgo_eh_enter_lpad
//go:noinline
//go:nosplit
func ehEnterLpad(slot, ex unsafe.Pointer) {
	_, _ = slot, ex
	badHopSTW()
}
`, "__llgo_eh_enter_lpad -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")
	})

	t.Run("eh_end_catch_linkname_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:linkname ehEndCatch __llgo_eh_end_catch
//go:noinline
//go:nosplit
func ehEndCatch(slot unsafe.Pointer) bool {
	_ = slot
	_ = badHopAlloc()
	return false
}
`, "__llgo_eh_end_catch -> runtime.badHopAlloc -> runtime.badLeafAlloc -> runtime.gcAllocNoScan")
	})

	t.Run("eh_ehRecoverDirect_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func ehRecoverDirect(fromDefer bool) unsafe.Pointer {
	_ = fromDefer
	badHopSTW()
	return nil
}
`, "runtime.ehRecoverDirect -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")
	})

	t.Run("eh_ehTakeUnwind_and_ehBridgePrepareNative_safepoint_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func ehTakeUnwind() unsafe.Pointer {
	badHopSTW()
	return nil
}
`, "runtime.ehTakeUnwind -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")

		assertReject(t, `
//go:noinline
//go:nosplit
func ehBridgePrepareNative(ex unsafe.Pointer) unsafe.Pointer {
	_ = ex
	return badHopAlloc()
}
`, "runtime.ehBridgePrepareNative -> runtime.badHopAlloc -> runtime.badLeafAlloc -> runtime.gcAllocNoScan")
	})

	t.Run("eh_ehDrivePanicDeferChild_safepoint_before_indirect_fails", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func ehDrivePanicDeferChild(w, tls unsafe.Pointer) {
	badHopSTW()
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(w)
	_ = f(tls, w, nil)
}
`, "runtime.ehDrivePanicDeferChild -> runtime.badHopSTW -> runtime.badLeafSTW -> runtime.gcSTWPark")
	})

	t.Run("eh_rtWrapAddNamedResult_notrigger_passes_and_alloc_fails", func(t *testing.T) {
		assertAccept(t, `
//go:noinline
//go:nosplit
func rtWrapAddNamedResult(wrap unsafe.Pointer, off uintptr, src unsafe.Pointer, sz uintptr, copyNow int32) {
	_, _, _, _, _ = wrap, off, src, sz, copyNow
	_ = rtAllocZeroed(sz)
}
`)
		assertReject(t, `
//go:noinline
//go:nosplit
func rtWrapAddNamedResult(wrap unsafe.Pointer, off uintptr, src unsafe.Pointer, sz uintptr, copyNow int32) {
	_, _, _, _, _ = wrap, off, src, sz, copyNow
	_ = badHopAlloc()
}
`, "runtime.rtWrapAddNamedResult -> runtime.badHopAlloc -> runtime.badLeafAlloc -> runtime.gcAllocNoScan")
	})

	t.Run("missing_handoff_barrier_and_window_start_fail_closed", func(t *testing.T) {
		assertReject(t, `
//go:noinline
//go:nosplit
func rtStepGResume(mp, tls, gp unsafe.Pointer) {
	_, _, _ = mp, tls, gp
}
`, "runtime.rtStepGResume missing expected handoff barrier")

		assertReject(t, `
//go:noinline
//go:nosplit
func rtAttachForeignM(mp unsafe.Pointer) unsafe.Pointer {
	return mp
}
`, "runtime.rtAttachForeignM missing expected window start runtime.rtExitIdleM")
	})
}
