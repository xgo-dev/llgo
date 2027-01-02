package overlay_test

import (
	"bytes"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
)

// TestUnixSigillFaultHandlerInvariants verifies that Linux (amd64, 386, arm64)
// and Darwin (amd64, arm64) runtime overlays compile the async-signal-safe
// SIGILL instruction-bytes dumper with zero heap allocations, zero coroutine
// suspension, and exact per-arch ucontext PC extraction.
func TestUnixSigillFaultHandlerInvariants(t *testing.T) {
	t.Parallel()

	cases := []struct {
		goos      string
		goarch    string
		handler   string
		pcHelper  string
		wantPCOff string
	}{
		{"linux", "amd64", "runtime.rtLinuxFaultSigHandler", "runtime.rtLinuxFaultPC", "i64 168"},
		{"linux", "arm64", "runtime.rtLinuxFaultSigHandler", "runtime.rtLinuxFaultPC", "i64 440"},
		{"linux", "386", "runtime.rtLinuxFaultSigHandler", "runtime.rtLinuxFaultPC", "i32 76"},
		{"darwin", "amd64", "runtime.rtDarwinFaultSigHandler", "runtime.rtDarwinFaultPC", "i64 144"},
		{"darwin", "arm64", "runtime.rtDarwinFaultSigHandler", "runtime.rtDarwinFaultPC", "i64 272"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			out := compileFullRuntimePipeline(t, spec, backend.OptO2)

			syms := []string{
				tc.handler,
				tc.pcHelper,
				"runtime.rtFaultInstall",
				"runtime.rtFaultDumpSigill",
				"runtime.rtFaultWriteHexUintptr",
				"runtime.rtFaultWriteHexByte",
				"runtime.rtFaultHexDigit",
			}
			for _, sym := range syms {
				fn := out.cgu.Func(sym)
				if fn == nil {
					t.Fatalf("%s/%s: missing %s in runtime CGU", tc.goos, tc.goarch, sym)
				}
				if ff := out.facts.Func(sym); ff.Reachable() && ff.MaySuspend() {
					t.Errorf("%s/%s: %s must have MaySuspend==false", tc.goos, tc.goarch, sym)
				}
				if out.cgu.Func(sym+"$resume") != nil || out.cgu.Func(sym+"$sb$resume") != nil {
					t.Errorf("%s/%s: %s must not generate $resume/$sb$resume", tc.goos, tc.goarch, sym)
				}
				for _, callee := range collectLIRCalls(fn) {
					if strings.HasPrefix(callee, "runtime.gcAlloc") || callee == "runtime.rtAllocZeroed" {
						t.Errorf("%s/%s: %s must not allocate via %s", tc.goos, tc.goarch, sym, callee)
					}
				}
			}

			handlerFn := out.cgu.Func(tc.handler)
			if !slices.Contains(collectLIRCalls(handlerFn), "runtime.rtFaultDumpSigill") {
				t.Errorf("%s/%s: %s missing call to runtime.rtFaultDumpSigill", tc.goos, tc.goarch, tc.handler)
			}

			art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
			pcBody := extractIRFuncBody(t, art.ir, tc.pcHelper)
			if !strings.Contains(pcBody, tc.wantPCOff) {
				t.Errorf("%s/%s: %s missing expected ucontext PC offset %s:\n%s",
					tc.goos, tc.goarch, tc.pcHelper, tc.wantPCOff, pcBody)
			}
			dumpBody := extractIRFuncBody(t, art.ir, "runtime.rtFaultDumpSigill")
			for _, badIntr := range []string{"@llvm.memset", "@llvm.memcpy", "@llvm.memmove"} {
				if strings.Contains(dumpBody, badIntr) {
					t.Errorf("%s/%s: runtime.rtFaultDumpSigill emitted %s:\n%s", tc.goos, tc.goarch, badIntr, dumpBody)
				}
			}
			for _, sym := range []string{
				"runtime.rtFaultWriteHexUintptr",
				"runtime.rtFaultWriteHexByte",
			} {
				body := extractIRFuncBody(t, art.ir, sym)
				for _, badIntr := range []string{"@llvm.memset", "@llvm.memcpy", "@llvm.memmove"} {
					if strings.Contains(body, badIntr) {
						t.Errorf("%s/%s: %s emitted %s:\n%s", tc.goos, tc.goarch, sym, badIntr, body)
					}
				}
			}
		})
	}
}

// TestWindowsOtherFPBacktraceRoutingAndCodegen verifies that windows/arm64 and
// windows/386 route to eh_backtrace_windows_other.go (enabling symbolized
// MemProfile / runtime.Callers backtraces via frame-pointer chains validated
// with GetCurrentThreadStackLimits), while keeping eh_bridge_other.go for
// Return-Flag EH and leaving non-Windows fallback targets on eh_backtrace_other.go.
func TestWindowsOtherFPBacktraceRoutingAndCodegen(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		goos          string
		goarch        string
		freestanding  bool
		wantWinOther  bool
		wantStubOther bool
		wantWinAMD64  bool
	}{
		{"windows", "arm64", false, true, false, false},
		{"windows", "arm64", true, true, false, false},
		{"windows", "386", false, true, false, false},
		{"windows", "386", true, true, false, false},
		{"windows", "amd64", false, false, false, true},
		{"wasip1", "wasm", true, false, true, false},
	} {
		spec := resolveSpec(t, tc.goos, tc.goarch)
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:       spec,
			GoMinor:      27,
			Freestanding: tc.freestanding,
		})
		if err != nil {
			t.Fatalf("Resolve(%s/%s fs=%v): %v", tc.goos, tc.goarch, tc.freestanding, err)
		}
		var names []string
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
		}
		if got := slices.Contains(names, "eh_backtrace_windows_other.go"); got != tc.wantWinOther {
			t.Fatalf("%s/%s fs=%v: eh_backtrace_windows_other.go=%v, want %v", tc.goos, tc.goarch, tc.freestanding, got, tc.wantWinOther)
		}
		if got := slices.Contains(names, "eh_backtrace_other.go"); got != tc.wantStubOther {
			t.Fatalf("%s/%s fs=%v: eh_backtrace_other.go=%v, want %v", tc.goos, tc.goarch, tc.freestanding, got, tc.wantStubOther)
		}
		if got := slices.Contains(names, "eh_backtrace_windows_amd64.go"); got != tc.wantWinAMD64 {
			t.Fatalf("%s/%s fs=%v: eh_backtrace_windows_amd64.go=%v, want %v", tc.goos, tc.goarch, tc.freestanding, got, tc.wantWinAMD64)
		}
	}

	be, beErr := llvm.New(llvm.Config{})
	if beErr == nil {
		defer be.Close()
	}

	for _, tc := range []struct {
		goarch      string
		triple      string
		wantFPLoad  string
		wantCall1   string
		wantCall2   string
		wantFPSetup string
	}{
		{
			goarch:      "arm64",
			triple:      "aarch64-pc-windows-msvc",
			wantFPLoad:  `call ptr @"llvm.frameaddress.p0"(i32 0)`,
			wantCall1:   "bl\truntime.ehBacktraceWithFP",
			wantCall2:   "bl\truntime.ehWalkFPBacktrace",
			wantFPSetup: "x29, x30",
		},
		{
			goarch:      "386",
			triple:      "i386-pc-windows-msvc",
			wantFPLoad:  `call ptr @"llvm.frameaddress.p0"(i32 0)`,
			wantCall1:   "calll\t_runtime.ehBacktraceWithFP",
			wantCall2:   "calll\t_runtime.ehWalkFPBacktrace",
			wantFPSetup: "pushl\t%ebp",
		},
	} {
		tc := tc
		t.Run("windows_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, "windows", tc.goarch)
			art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)

			for _, sym := range []string{
				"runtime.ehBacktrace",
				"runtime.ehBacktraceWithFP",
				"runtime.ehBacktraceUnwindWithFP",
			} {
				fn := art.pipe.cgu.Func(sym)
				if fn == nil {
					t.Fatalf("windows/%s: missing %s", tc.goarch, sym)
				}
				if !fn.Spec.HasAttr(lir.AttrNoTailCalls) {
					t.Errorf("windows/%s: %s missing AttrNoTailCalls (skip frame count depends on non-tail call)", tc.goarch, sym)
				}
				if !fn.Spec.HasAttr(lir.AttrPreserveFP) {
					t.Errorf("windows/%s: %s missing AttrPreserveFP", tc.goarch, sym)
				}
				if ff := art.pipe.facts.Func(sym); ff.Reachable() && ff.MaySuspend() {
					t.Errorf("windows/%s: %s must have MaySuspend==false", tc.goarch, sym)
				}
			}

			walkFn := art.pipe.cgu.Func("runtime.ehWalkFPBacktrace")
			if walkFn == nil {
				t.Fatalf("windows/%s: missing runtime.ehWalkFPBacktrace", tc.goarch)
			}
			if !walkFn.Spec.HasAttr(lir.AttrPreserveFP) {
				t.Errorf("windows/%s: runtime.ehWalkFPBacktrace missing AttrPreserveFP", tc.goarch)
			}
			if ff := art.pipe.facts.Func("runtime.ehWalkFPBacktrace"); ff.Reachable() && ff.MaySuspend() {
				t.Errorf("windows/%s: runtime.ehWalkFPBacktrace must have MaySuspend==false", tc.goarch)
			}
			for _, callee := range collectLIRCalls(walkFn) {
				if strings.HasPrefix(callee, "runtime.gcAlloc") || callee == "runtime.rtAllocZeroed" {
					t.Errorf("windows/%s: runtime.ehWalkFPBacktrace must not allocate via %s", tc.goarch, callee)
				}
			}

			supBody := extractIRFuncBody(t, art.ir, "runtime.ehBacktraceSupported")
			if !strings.Contains(supBody, "ret i1 true") {
				t.Errorf("windows/%s: ehBacktraceSupported must return true:\n%s", tc.goarch, supBody)
			}
			walkBody := extractIRFuncBody(t, art.ir, "runtime.ehWalkFPBacktrace")
			if !strings.Contains(walkBody, tc.wantFPLoad) {
				t.Errorf("windows/%s: ehWalkFPBacktrace missing %s:\n%s", tc.goarch, tc.wantFPLoad, walkBody)
			}
			if !strings.Contains(walkBody, `@"runtime.osThreadStackBounds"`) &&
				!strings.Contains(walkBody, "@GetCurrentThreadStackLimits") &&
				!strings.Contains(walkBody, `@"GetCurrentThreadStackLimits"`) {
				t.Errorf("windows/%s: ehWalkFPBacktrace missing osThreadStackBounds / GetCurrentThreadStackLimits call:\n%s", tc.goarch, walkBody)
			}

			if beErr != nil || !be.SupportsIR21Clang() || be.ClangPath() == "" {
				return
			}
			cmd := exec.Command(be.ClangPath(), "--target="+tc.triple, "-x", "ir", "-O2", "-S", "-Wno-override-module", "-", "-o", "-")
			cmd.Stdin = strings.NewReader(art.ir)
			var asmBuf, stderr bytes.Buffer
			cmd.Stdout = &asmBuf
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				if strings.Contains(stderr.String(), "unable to create target") || strings.Contains(stderr.String(), "unknown target") {
					return
				}
				t.Fatalf("windows/%s clang -O2 -S failed: %v\n%s", tc.goarch, err, stderr.String())
			}
			asm := asmBuf.String()
			extractAsm := func(sym string) string {
				for _, pat := range []string{`"` + sym + `":`, sym + ":", "_" + sym + ":"} {
					if idx := strings.Index(asm, pat); idx >= 0 {
						rest := asm[idx:]
						if end := strings.Index(rest, "-- End function"); end > 0 {
							return rest[:end]
						}
						return rest
					}
				}
				t.Fatalf("windows/%s ASM missing %s", tc.goarch, sym)
				return ""
			}
			btAsm := extractAsm("runtime.ehBacktrace")
			if !strings.Contains(btAsm, tc.wantCall1) {
				t.Errorf("windows/%s runtime.ehBacktrace missing non-tail call %q:\n%s", tc.goarch, tc.wantCall1, btAsm)
			}
			btFPAsm := extractAsm("runtime.ehBacktraceWithFP")
			if !strings.Contains(btFPAsm, tc.wantCall2) {
				t.Errorf("windows/%s runtime.ehBacktraceWithFP missing non-tail call %q:\n%s", tc.goarch, tc.wantCall2, btFPAsm)
			}
			walkAsm := extractAsm("runtime.ehWalkFPBacktrace")
			if !strings.Contains(walkAsm, tc.wantFPSetup) {
				t.Errorf("windows/%s runtime.ehWalkFPBacktrace missing frame-pointer setup %q:\n%s", tc.goarch, tc.wantFPSetup, walkAsm)
			}
			for _, callerSym := range []string{"runtime.gcMProfSample", "runtime.gcAllocObjectSlow"} {
				cAsm := extractAsm(callerSym)
				if !strings.Contains(cAsm, tc.wantFPSetup) {
					t.Errorf("windows/%s %s missing frame-pointer setup %q:\n%s", tc.goarch, callerSym, tc.wantFPSetup, cAsm)
				}
			}
		})
	}
}
