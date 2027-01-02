package overlay_test

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

// TestRuntimePreHandoffSafepointAudit enforces the callee-handoff GC root
// contract across all 6 primary compilation targets (darwin/arm64, linux/amd64,
// linux/arm64, windows/amd64, wasip1/wasm, js/wasm) over the real post-O2
// compiled runtime LIR CGU:
//  1. Every native MakeFunc / reflect pre-handoff entrypoint and helper, every
//     Wasm MakeFunc / dynamic-iface / reflectcall pre-handoff entrypoint and
//     helper, every non-triggering allocator helper, and every non-GC
//     //go:nosplit runtime boundary helper (osFutexWait, osSleepNs,
//     rtProfWaitWake detached window, COW-fork, signal/fault, idle-M / C-exit)
//     MUST have ZERO CFG paths before its handoff barrier (or anywhere in a
//     pure helper) that transitively reach ANY GC safepoint (allocs, STW,
//     collection, mutator assist, syscall/preempt/suspend).
//  2. Conversely, rtAllocZeroed / gcAllocObjectNoTrigger IS explicitly allowed
//     on pre-handoff paths and verified present on the real MakeFunc dispatch
//     paths so the audit is proven non-vacuous.
func TestRuntimePreHandoffSafepointAudit(t *testing.T) {
	t.Parallel()

	nativeRequired := []string{
		"runtime.rtReflectMakeFuncCall",
		"runtime.rtCallRawFn2",
		"runtime.rtCallRawFn4",
		"runtime.rtUnpackCCGoArgsToGoABI",
		"runtime.rtPlanCCGoReturn",
		"runtime.rtMakeFuncGoFrameLayout",
		"runtime.rtResolveMethodFuncType",
		"runtime.rtPackGoABIResultsToCCGo",
		"runtime.rtStructCCGoPadding",
		"runtime.rtAllocZeroed",
		"runtime.gcAllocObjectNoTrigger",
		"runtime.gcAllocSmallRefillNoTrigger",
		"runtime.osFutexWait",
		"runtime.osSleepNs",
		"runtime.rtProfWaitWake",
		"runtime.gcAfterFork",
		"runtime.gcAfterForkInChild",
		"runtime.gcAfterCOWForkInChild",
		"runtime.cgocallbackExit",
		"runtime.cgocallbackUnwind",
		"runtime.rtExtCallbackCleanupBeforeIdle",
		"runtime.rtSaveSTWFrame",
		"runtime.rtClearSTWFrame",
		"runtime.rtSigHandler",
	}

	wasmRequired := []string{
		"runtime.rtWasmMakeFuncCall",
		"runtime.rtWasmPrepareMakeFuncFrame",
		"runtime.rtWasmFinishMakeFuncReturn",
		"runtime.rtWasmPrepareCompiledDynIfaceCall",
		"runtime.rtWasmPlanFuncABI",
		"runtime.rtWasmPlanFuncABIWithRecv",
		"runtime.rtWasmFlattenType",
		"runtime.rtWasmUnpackToGo",
		"runtime.rtWasmPackFromGo",
		"runtime.rtWasmCopyResultGoToSRet",
		"runtime.rtWasmCopyResultSRetToGo",
		"runtime.rtWasmCopyResultGoToRetOut",
		"runtime.rtWasmMultiResultSize",
		"runtime.rtWasmPatchMakeFunc",
		"runtime.rtWasmPatchMethodValue",
		"runtime.rtWasmWrapDynIfaceMethodLocked",
		"runtime.rtWasmPlanAndLookupReflectCall",
		"runtime.rtWasmPackReflectCallArgs",
		"runtime.rtWasmFinishReflectCallReturn",
		"runtime.rtWasmReflectCallInvoke",
		"runtime.rtWasmInvokeReflectCallback",
		"runtime.rtWasmCallInvoker4",
		"runtime.reflectcall",
		"runtime.rtAllocZeroed",
		"runtime.gcAllocObjectNoTrigger",
		"runtime.gcAllocSmallRefillNoTrigger",
		"runtime.osFutexWait",
		"runtime.osSleepNs",
	}

	targets := []struct {
		goos, goarch string
		isWasm       bool
	}{
		{"darwin", "arm64", false},
		{"linux", "amd64", false},
		{"linux", "arm64", false},
		{"windows", "amd64", false},
		{"wasip1", "wasm", true},
		{"js", "wasm", true},
	}

	allRules := lower.DefaultRuntimePreHandoffRules()
	var seenMu sync.Mutex
	seenAudited := make(map[string]bool, len(allRules))
	var ranTargets atomic.Int32

	t.Run("targets", func(t *testing.T) {
		for _, tc := range targets {
			t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
				t.Parallel()
				ranTargets.Add(1)
				spec := resolveSpec(t, tc.goos, tc.goarch)
				art := getSharedRuntimePipeline(t, spec, fullOpenWorldConfig(backend.OptO2))
				cgu := art.cgu

				// 1. Run the unified CFG + transitive call-graph pre-handoff verifier.
				if err := lower.VerifyPreHandoffSafepoints(cgu); err != nil {
					t.Fatalf("%s/%s: %v", tc.goos, tc.goarch, err)
				}

				seenMu.Lock()
				for _, rule := range allRules {
					if rule.OnlyWhenSymDefined != "" {
						guard := cgu.Func(rule.OnlyWhenSymDefined)
						if guard == nil || guard.NumBlocks() == 0 {
							continue
						}
					}
					if fn := cgu.Func(rule.Sym); fn != nil && fn.NumBlocks() > 0 {
						seenAudited[rule.Sym] = true
					}
				}
				seenMu.Unlock()

				// 2. Non-vacuity: verify all target-required audited entrypoints exist
				//    as defined LIR functions in the compiled runtime CGU.
				required := nativeRequired
				if tc.isWasm {
					required = wasmRequired
				}
				for _, sym := range required {
					fn := cgu.Func(sym)
					if fn == nil || fn.NumBlocks() == 0 {
						t.Errorf("%s/%s: missing defined audited runtime function %s", tc.goos, tc.goarch, sym)
					}
				}

				// 3. Verify non-triggering allocator (rtAllocZeroed / gcAllocObjectNoTrigger)
				//    is actively used on the real pre-handoff path without false failure.
				noTriggerOwner := "runtime.rtReflectMakeFuncCall"
				if tc.isWasm {
					noTriggerOwner = "runtime.rtWasmPrepareMakeFuncFrame"
				}
				if !lirFuncCallsAnyTransitively(cgu, noTriggerOwner, map[string]bool{
					"runtime.rtAllocZeroed":               true,
					"runtime.gcAllocObjectNoTrigger":      true,
					"runtime.gcAllocSmall":                true,
					"runtime.gcAllocSmallRefillNoTrigger": true,
					"runtime.gcAllocLarge":                true,
				}) {
					t.Errorf("%s/%s: %s expected to use non-triggering allocator path (rtAllocZeroed/gcAllocObjectNoTrigger)",
						tc.goos, tc.goarch, noTriggerOwner)
				}

				// 4. Verify platform-specific signal/fault handlers are present and covered.
				switch tc.goos {
				case "linux":
					for _, sym := range []string{"runtime.rtProfSigHandler", "runtime.rtLinuxFaultSigHandler"} {
						if fn := cgu.Func(sym); fn == nil || fn.NumBlocks() == 0 {
							t.Errorf("%s/%s: missing defined handler %s", tc.goos, tc.goarch, sym)
						}
					}
				case "darwin":
					for _, sym := range []string{"runtime.rtProfSigHandler", "runtime.rtDarwinFaultSigHandler"} {
						if fn := cgu.Func(sym); fn == nil || fn.NumBlocks() == 0 {
							t.Errorf("%s/%s: missing defined handler %s", tc.goos, tc.goarch, sym)
						}
					}
				case "windows":
					if fn := cgu.Func("runtime.rtWinVEHHandler"); fn == nil || fn.NumBlocks() == 0 {
						t.Errorf("%s/%s: missing defined handler runtime.rtWinVEHHandler", tc.goos, tc.goarch)
					}
				}

				// 5. Verify AttrNeedsUnwindTable runtime stack-walk / panic boundary
				//    entrypoints always disable tail calls so LLVM never erases frames
				//    like runtime.gopanic from runtime.Callers / runtime.Caller.
				for _, sym := range []string{
					"runtime.gopanic",
					"runtime.Goexit",
					"runtime.ehRaisePanicVal",
					"runtime.ehRaiseGoexit",
					"runtime.ehBacktrace",
					"runtime.ehBacktraceWithFP",
					"runtime.Callers",
					"runtime.Caller",
					"runtime.Stack",
				} {
					if fn := cgu.Func(sym); fn != nil && fn.NumBlocks() > 0 && !fn.Spec.HasAttr(lir.AttrNoTailCalls) {
						t.Errorf("%s/%s: %s missing lir.AttrNoTailCalls", tc.goos, tc.goarch, sym)
					}
				}

				// 6. On Wasm, also confirm reflectcall itself makes zero direct calls to
				//    GC-triggering allocators (cold signature lookup stays in helpers).
				if tc.isWasm {
					if rc := cgu.Func("runtime.reflectcall"); rc != nil {
						for _, callee := range collectLIRCalls(rc) {
							if strings.HasPrefix(callee, "runtime.gcAlloc") && callee != "runtime.gcAllocObjectNoTrigger" &&
								callee != "runtime.gcAllocSmall" && callee != "runtime.gcAllocSmallRefillNoTrigger" && callee != "runtime.gcAllocLarge" {
								t.Errorf("%s/%s: runtime.reflectcall directly calls GC-triggering allocator %s", tc.goos, tc.goarch, callee)
							}
						}
					}
				}

				t.Logf("%s/%s pre-handoff safepoint LIR audit PASSED (%d required entrypoints verified)", tc.goos, tc.goarch, len(required))
			})
		}
	})

	// 7. Guard against stale or renamed symbols silently dropping rules from
	//    DefaultRuntimePreHandoffRules: every rule must be compiled and audited
	//    on at least one of the 6 primary targets.
	if int(ranTargets.Load()) == len(targets) {
		for _, rule := range allRules {
			if !seenAudited[rule.Sym] {
				t.Errorf("DefaultRuntimePreHandoffRules entry %q was never compiled and audited on any of the %d primary targets", rule.Sym, len(targets))
			}
		}
	}
}

// TestRuntimePreHandoffSafepointControlMutants exercises all 5 mandatory
// negative/positive control mutants directly against lower.VerifyPreHandoffSafepoints
// over compiled runtime LIR CGUs to prove end-to-end sensitivity and precision.
func TestRuntimePreHandoffSafepointControlMutants(t *testing.T) {
	t.Parallel()

	spec := resolveSpec(t, "linux", "amd64")
	goVer := "go1.27"

	buildMutantCGU := func(t *testing.T, src string) *lir.CGU {
		t.Helper()
		_, gp := buildEffGoIRPkg(t, spec, goVer, nil, "runtime", directive.ScopeRuntime, []effSrcFile{
			{name: "mutant.go", src: []byte(src)},
		})
		// Use ProfileNoGC solely to materialize the unverified mutant LIR CGU
		// without mutating process-global VerifyMode under t.Parallel().
		cgu, err := lower.Run(gp, nil, lower.Options{
			Target:             spec,
			GCCaps:             gc.ProfileNoGC.Caps(),
			InlineRuntimeHooks: true,
		})
		if err != nil {
			t.Fatalf("lower.Run mutant: %v", err)
		}
		return cgu
	}

	const baseDecls = `package runtime

import "unsafe"

func gcSTWPark()
func gcAllocNoScan(size uintptr) unsafe.Pointer
func gcAlloc(size uintptr, rtti unsafe.Pointer) unsafe.Pointer
func gcAllocObjectNoTrigger(size uintptr, noscan bool) unsafe.Pointer

//go:noinline
//go:nosplit
func rtAllocZeroed(size uintptr) unsafe.Pointer {
	return gcAllocObjectNoTrigger(size, false)
}

//go:noinline
//go:nosplit
func rtCallRawFn4(fnAddr, a0, a1, a2, a3 unsafe.Pointer) {
	if fnAddr == nil {
		return
	}
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer, unsafe.Pointer))(fnAddr)
	f(a0, a1, a2, a3)
}
`

	t.Run("mutant1_multilayer_nonalloc_safepoint_fails", func(t *testing.T) {
		cgu := buildMutantCGU(t, baseDecls+`
//go:noinline
//go:nosplit
func helperB() { gcSTWPark() }
//go:noinline
//go:nosplit
func helperA() { helperB() }
//go:noinline
//go:nosplit
func rtReflectMakeFuncCall(rawArgs, rawRets, callFn, moveFn unsafe.Pointer, isMethod bool) {
	_, _, _ = rawArgs, moveFn, isMethod
	state := rtAllocZeroed(64)
	helperA()
	rtCallRawFn4(callFn, state, rawRets, nil, nil)
}
`)
		err := lower.VerifyPreHandoffSafepoints(cgu)
		if err == nil {
			t.Fatal("Mutant 1 (helperA -> helperB -> gcSTWPark before barrier) MUST FAIL")
		}
		want := "runtime.rtReflectMakeFuncCall -> runtime.helperA -> runtime.helperB -> runtime.gcSTWPark"
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Mutant 1 error missing exact call chain %q:\n%v", want, err)
		}
	})

	t.Run("mutant2_multilayer_alloc_safepoint_fails", func(t *testing.T) {
		cgu := buildMutantCGU(t, baseDecls+`
//go:noinline
//go:nosplit
func helperB() unsafe.Pointer { return gcAllocNoScan(24) }
//go:noinline
//go:nosplit
func helperA() unsafe.Pointer { return helperB() }
//go:noinline
//go:nosplit
func rtReflectMakeFuncCall(rawArgs, rawRets, callFn, moveFn unsafe.Pointer, isMethod bool) {
	_, _, _ = rawArgs, moveFn, isMethod
	state := helperA()
	rtCallRawFn4(callFn, state, rawRets, nil, nil)
}
`)
		err := lower.VerifyPreHandoffSafepoints(cgu)
		if err == nil {
			t.Fatal("Mutant 2 (helperA -> helperB -> gcAllocNoScan before barrier) MUST FAIL")
		}
		want := "runtime.rtReflectMakeFuncCall -> runtime.helperA -> runtime.helperB -> runtime.gcAllocNoScan"
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Mutant 2 error missing exact call chain %q:\n%v", want, err)
		}
	})

	t.Run("mutant3_notrigger_alloc_before_barrier_passes", func(t *testing.T) {
		cgu := buildMutantCGU(t, baseDecls+`
//go:noinline
//go:nosplit
func rtReflectMakeFuncCall(rawArgs, rawRets, callFn, moveFn unsafe.Pointer, isMethod bool) {
	_, _, _ = rawArgs, moveFn, isMethod
	_ = gcAllocObjectNoTrigger(16, false)
	state := rtAllocZeroed(64)
	rtCallRawFn4(callFn, state, rawRets, nil, nil)
}
`)
		if err := lower.VerifyPreHandoffSafepoints(cgu); err != nil {
			t.Fatalf("Mutant 3 (valid rtAllocZeroed / gcAllocObjectNoTrigger before barrier) MUST PASS, got: %v", err)
		}
	})

	t.Run("mutant4_safepoint_after_barrier_passes", func(t *testing.T) {
		cgu := buildMutantCGU(t, baseDecls+`
//go:noinline
//go:nosplit
func rtReflectMakeFuncCall(rawArgs, rawRets, callFn, moveFn unsafe.Pointer, isMethod bool) {
	_, _, _ = rawArgs, moveFn, isMethod
	state := rtAllocZeroed(64)
	rtCallRawFn4(callFn, state, rawRets, nil, nil)
	_ = gcAlloc(32, nil)
}
`)
		if err := lower.VerifyPreHandoffSafepoints(cgu); err != nil {
			t.Fatalf("Mutant 4 (gcAlloc strictly after handoff barrier) MUST PASS, got: %v", err)
		}
	})

	t.Run("mutant5_notrigger_refill_safepoint_fails", func(t *testing.T) {
		cgu := buildMutantCGU(t, `package runtime

import "unsafe"

func gcSTWPark()

//go:noinline
//go:nosplit
func gcAllocSmallRefillNoTrigger(cls int, ns uint8, needZero, singleSlot bool) (unsafe.Pointer, bool) {
	_, _, _, _ = cls, ns, needZero, singleSlot
	gcSTWPark()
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
`)
		err := lower.VerifyPreHandoffSafepoints(cgu)
		if err == nil {
			t.Fatal("Mutant 5 (safepoint inside gcAllocSmallRefillNoTrigger) MUST FAIL")
		}
		want := "runtime.rtAllocZeroed -> runtime.gcAllocObjectNoTrigger -> runtime.gcAllocSmall -> runtime.gcAllocSmallRefillNoTrigger -> runtime.gcSTWPark"
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Mutant 5 error missing exact call chain %q:\n%v", want, err)
		}
	})
}

func lirFuncCallsAnyTransitively(cgu *lir.CGU, root string, targets map[string]bool) bool {
	if cgu == nil || cgu.Func(root) == nil {
		return false
	}
	visited := map[string]bool{root: true}
	queue := []string{root}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		fn := cgu.Func(cur)
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		for _, callee := range collectLIRCalls(fn) {
			if targets[callee] {
				return true
			}
			if !visited[callee] {
				visited[callee] = true
				queue = append(queue, callee)
			}
		}
	}
	return false
}
