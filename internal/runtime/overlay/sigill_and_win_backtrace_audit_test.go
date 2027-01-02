package overlay_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
)

func extractAsmFuncSection(t *testing.T, asm, sym, targetDesc string) string {
	t.Helper()
	for _, pat := range []string{`"` + sym + `":`, `"_` + sym + `":`, sym + ":", "_" + sym + ":"} {
		idx := strings.Index(asm, pat)
		if idx < 0 {
			continue
		}
		if idx > 0 && asm[idx-1] != '\n' {
			continue
		}
		rest := asm[idx:]
		for _, endMark := range []string{"-- End function", ".Lfunc_end", ".cfi_endproc"} {
			if end := strings.Index(rest, endMark); end > 0 {
				return rest[:end]
			}
		}
		return rest
	}
	t.Fatalf("%s ASM missing %s", targetDesc, sym)
	return ""
}

// TestUnixSigillFaultHandlerInvariants verifies that Linux (amd64, 386, arm64)
// and Darwin (amd64, arm64) runtime overlays compile the dedicated,
// async-signal-safe SIGILL handlers (rtLinuxIllSigHandler, rtDarwinIllSigHandler)
// with zero heap allocations, zero coroutine suspension, fault-safe kernel-pipe
// reads, independent installation, zero Darwin TLS resolution (_tlv_get_addr),
// and zero TSan/memset calls under Linux -race.
func TestUnixSigillFaultHandlerInvariants(t *testing.T) {
	t.Parallel()

	be, beErr := llvm.New(llvm.Config{})
	if beErr == nil {
		defer be.Close()
	}

	cases := []struct {
		goos      string
		goarch    string
		triple    string
		handler   string
		pcHelper  string
		wantPCOff string
	}{
		{"linux", "amd64", "x86_64-unknown-linux-gnu", "runtime.rtLinuxIllSigHandler", "runtime.rtLinuxFaultPC", "i64 168"},
		{"linux", "arm64", "aarch64-unknown-linux-gnu", "runtime.rtLinuxIllSigHandler", "runtime.rtLinuxFaultPC", "i64 440"},
		{"linux", "386", "i386-unknown-linux-gnu", "runtime.rtLinuxIllSigHandler", "runtime.rtLinuxFaultPC", "i32 76"},
		{"darwin", "amd64", "x86_64-apple-darwin", "runtime.rtDarwinIllSigHandler", "runtime.rtDarwinFaultPC", "i64 144"},
		{"darwin", "arm64", "arm64-apple-darwin", "runtime.rtDarwinIllSigHandler", "runtime.rtDarwinFaultPC", "i64 272"},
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
				"runtime.rtSigillInstall",
				"runtime.rtFaultDumpSigill",
				"runtime.rtFaultSafeRead",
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
			dumpFn := out.cgu.Func("runtime.rtFaultDumpSigill")
			if !slices.Contains(collectLIRCalls(dumpFn), "runtime.rtFaultSafeRead") {
				t.Errorf("%s/%s: runtime.rtFaultDumpSigill missing fault-safe call to runtime.rtFaultSafeRead", tc.goos, tc.goarch)
			}
			installFn := out.cgu.Func("runtime.rtFaultInstall")
			if !slices.Contains(collectLIRCalls(installFn), "runtime.rtSigillInstall") {
				t.Errorf("%s/%s: runtime.rtFaultInstall missing independent call to runtime.rtSigillInstall", tc.goos, tc.goarch)
			}

			art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
			pcBody := extractIRFuncBody(t, art.ir, tc.pcHelper)
			if !strings.Contains(pcBody, tc.wantPCOff) {
				t.Errorf("%s/%s: %s missing expected ucontext PC offset %s:\n%s",
					tc.goos, tc.goarch, tc.pcHelper, tc.wantPCOff, pcBody)
			}
			if tc.goos == "darwin" {
				if ff := out.facts.Func("runtime.rtFaultDumpSigill"); ff.Reachable() && ff.MayPanic() {
					t.Errorf("%s/%s: runtime.rtFaultDumpSigill must be provably MayPanic==false", tc.goos, tc.goarch)
				}
			}
			for _, sym := range []string{
				"runtime.rtFaultDumpSigill",
				"runtime.rtFaultSafeRead",
				"runtime.rtFaultWriteHexUintptr",
				"runtime.rtFaultWriteHexByte",
			} {
				body := extractIRFuncBody(t, art.ir, sym)
				for _, badIntr := range []string{"@llvm.memset", "@llvm.memcpy", "@llvm.memmove"} {
					if strings.Contains(body, badIntr) {
						t.Errorf("%s/%s: %s emitted %s:\n%s", tc.goos, tc.goarch, sym, badIntr, body)
					}
				}
				if strings.Contains(body, "runtime.gTLS") || strings.Contains(body, "llvm.threadlocal.address") {
					t.Errorf("%s/%s: %s must not touch runtime.gTLS:\n%s", tc.goos, tc.goarch, sym, body)
				}
			}

			// Verify dedicated SIGILL handler never references runtime.gTLS.
			handlerBody := extractIRFuncBody(t, art.ir, tc.handler)
			if strings.Contains(handlerBody, "runtime.gTLS") || strings.Contains(handlerBody, "llvm.threadlocal.address") {
				t.Errorf("%s/%s: %s must not touch runtime.gTLS:\n%s", tc.goos, tc.goarch, tc.handler, handlerBody)
			}

			if beErr != nil || !be.SupportsIR21Clang() || be.ClangPath() == "" {
				return
			}

			// On Darwin, verify compiled assembly for rtDarwinIllSigHandler never
			// invokes dyld _tlv_get_addr / ___tlv_bootstrap / TLVPPAGE.
			if tc.goos == "darwin" {
				cmd := exec.Command(be.ClangPath(), "--target="+tc.triple, "-x", "ir", "-O2", "-S", "-Wno-override-module", "-", "-o", "-")
				cmd.Stdin = strings.NewReader(art.ir)
				var asmBuf, stderr bytes.Buffer
				cmd.Stdout = &asmBuf
				cmd.Stderr = &stderr
				if err := cmd.Run(); err != nil {
					if strings.Contains(stderr.String(), "unable to create target") || strings.Contains(stderr.String(), "unknown target") {
						return
					}
					t.Fatalf("%s/%s clang -O2 -S failed: %v\n%s", tc.goos, tc.goarch, err, stderr.String())
				}
				illAsm := extractAsmFuncSection(t, asmBuf.String(), tc.handler, tc.goos+"/"+tc.goarch)
				for _, forbid := range []string{"_tlv_get_addr", "tlv_bootstrap", "TLVPPAGE", "runtime.gTLS"} {
					if strings.Contains(illAsm, forbid) {
						t.Errorf("%s/%s: %s must not reference Darwin TLS %q:\n%s", tc.goos, tc.goarch, tc.handler, forbid, illAsm)
					}
				}
			}

			// On Linux 64-bit, verify -fsanitize=thread -O2/-Os leaves
			// rtLinuxIllSigHandler, rtFaultDumpSigill, and rtFaultSafeRead
			// free of sanitize_thread, __tsan_*, and libc memset/memcpy/memmove/bzero calls.
			if tc.goos == "linux" && (tc.goarch == "amd64" || tc.goarch == "arm64") {
				raceIR, rerr := llvm.EmitIR(out.cgu, backend.Options{
					Target:   spec,
					OptLevel: backend.OptO2,
					Race:     true,
				})
				if rerr != nil {
					t.Fatalf("%s/%s EmitIR(Race=true): %v", tc.goos, tc.goarch, rerr)
				}
				for _, optFlag := range []string{"-O2", "-Os"} {
					cmd := exec.Command(be.ClangPath(), "--target="+tc.triple, "-x", "ir", optFlag, "-fsanitize=thread", "-S", "-Wno-override-module", "-", "-o", "-")
					cmd.Stdin = strings.NewReader(raceIR)
					var asmBuf, stderr bytes.Buffer
					cmd.Stdout = &asmBuf
					cmd.Stderr = &stderr
					if err := cmd.Run(); err != nil {
						if strings.Contains(stderr.String(), "unable to create target") || strings.Contains(stderr.String(), "unknown target") {
							return
						}
						t.Fatalf("%s/%s clang %s -fsanitize=thread -S failed: %v\n%s", tc.goos, tc.goarch, optFlag, err, stderr.String())
					}
					asm := asmBuf.String()
					for _, sym := range []string{tc.handler, "runtime.rtFaultDumpSigill", "runtime.rtFaultSafeRead"} {
						sec := extractAsmFuncSection(t, asm, sym, tc.goos+"/"+tc.goarch+"-race-"+optFlag)
						for _, forbid := range []string{"__tsan_", "\tmemset", "\tmemcpy", "\tmemmove", "\tbzero", " memset", " memcpy", " memmove", " bzero"} {
							if strings.Contains(sec, forbid) {
								t.Errorf("%s/%s %s -race: %s emitted forbidden %q:\n%s", tc.goos, tc.goarch, optFlag, sym, forbid, sec)
							}
						}
					}
				}
			}
		})
	}
}

// TestWindowsOtherFPBacktraceRoutingAndCodegen verifies that windows/arm64 and
// windows/386 route to eh_backtrace_windows_other.go (enabling symbolized
// MemProfile / runtime.Callers backtraces via frame-pointer chains validated
// with GetCurrentThreadStackLimits), with exact 64-bit and 32-bit frame link
// offsets, skip+1 increments, and non-tail calls in compiled assembly.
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
		goarch         string
		triple         string
		wantFPLoad     string
		wantSkipInc    string
		wantRetPCOff   string
		wantAlignMask  string
		wantPairBounds string
		wantCall1      string
		wantCall2      string
		wantFPSetup    string
	}{
		{
			goarch:         "arm64",
			triple:         "aarch64-pc-windows-msvc",
			wantFPLoad:     `call ptr @"llvm.frameaddress.p0"(i32 0)`,
			wantSkipInc:    "add i64 %p0, 1",
			wantRetPCOff:   ", 8",
			wantAlignMask:  ", 7",
			wantPairBounds: ", 16",
			wantCall1:      "bl\truntime.ehBacktraceWithFP",
			wantCall2:      "bl\truntime.ehWalkFPBacktrace",
			wantFPSetup:    "x29, x30",
		},
		{
			goarch:         "386",
			triple:         "i386-pc-windows-msvc",
			wantFPLoad:     `call ptr @"llvm.frameaddress.p0"(i32 0)`,
			wantSkipInc:    "add i32 %p0, 1",
			wantRetPCOff:   ", 4",
			wantAlignMask:  ", 3",
			wantPairBounds: ", 8",
			wantCall1:      "calll\t_runtime.ehBacktraceWithFP",
			wantCall2:      "calll\t_runtime.ehWalkFPBacktrace",
			wantFPSetup:    "pushl\t%ebp",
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

			for _, sym := range []string{"runtime.ehWalkFPBacktrace", "runtime.ehWalkFPChain"} {
				fn := art.pipe.cgu.Func(sym)
				if fn == nil {
					t.Fatalf("windows/%s: missing %s", tc.goarch, sym)
				}
				if !fn.Spec.HasAttr(lir.AttrPreserveFP) {
					t.Errorf("windows/%s: %s missing AttrPreserveFP", tc.goarch, sym)
				}
				if ff := art.pipe.facts.Func(sym); ff.Reachable() && ff.MaySuspend() {
					t.Errorf("windows/%s: %s must have MaySuspend==false", tc.goarch, sym)
				}
				for _, callee := range collectLIRCalls(fn) {
					if strings.HasPrefix(callee, "runtime.gcAlloc") || callee == "runtime.rtAllocZeroed" {
						t.Errorf("windows/%s: %s must not allocate via %s", tc.goarch, sym, callee)
					}
				}
			}

			supBody := extractIRFuncBody(t, art.ir, "runtime.ehBacktraceSupported")
			if !strings.Contains(supBody, "ret i1 true") {
				t.Errorf("windows/%s: ehBacktraceSupported must return true:\n%s", tc.goarch, supBody)
			}
			btBody := extractIRFuncBody(t, art.ir, "runtime.ehBacktrace")
			if !strings.Contains(btBody, tc.wantSkipInc) {
				t.Errorf("windows/%s: ehBacktrace missing %q:\n%s", tc.goarch, tc.wantSkipInc, btBody)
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
			chainBody := extractIRFuncBody(t, art.ir, "runtime.ehWalkFPChain")
			for _, want := range []string{tc.wantRetPCOff, tc.wantAlignMask, tc.wantPairBounds} {
				if !strings.Contains(chainBody, want) {
					t.Errorf("windows/%s: ehWalkFPChain missing %q:\n%s", tc.goarch, want, chainBody)
				}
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
			btAsm := extractAsmFuncSection(t, asm, "runtime.ehBacktrace", "windows/"+tc.goarch)
			if !strings.Contains(btAsm, tc.wantCall1) {
				t.Errorf("windows/%s runtime.ehBacktrace missing non-tail call %q:\n%s", tc.goarch, tc.wantCall1, btAsm)
			}
			btFPAsm := extractAsmFuncSection(t, asm, "runtime.ehBacktraceWithFP", "windows/"+tc.goarch)
			if !strings.Contains(btFPAsm, tc.wantCall2) {
				t.Errorf("windows/%s runtime.ehBacktraceWithFP missing non-tail call %q:\n%s", tc.goarch, tc.wantCall2, btFPAsm)
			}
			walkAsm := extractAsmFuncSection(t, asm, "runtime.ehWalkFPBacktrace", "windows/"+tc.goarch)
			if !strings.Contains(walkAsm, tc.wantFPSetup) {
				t.Errorf("windows/%s runtime.ehWalkFPBacktrace missing frame-pointer setup %q:\n%s", tc.goarch, tc.wantFPSetup, walkAsm)
			}
			for _, callerSym := range []string{"runtime.gcMProfSample", "runtime.gcAllocObjectSlow"} {
				cAsm := extractAsmFuncSection(t, asm, callerSym, "windows/"+tc.goarch)
				if !strings.Contains(cAsm, tc.wantFPSetup) {
					t.Errorf("windows/%s %s missing frame-pointer setup %q:\n%s", tc.goarch, callerSym, tc.wantFPSetup, cAsm)
				}
			}
		})
	}
}

func rewriteWindowsFPWalkerForTest(src string) string {
	norm := strings.ReplaceAll(src, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")
	rewritten := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//go:build ") ||
			strings.HasPrefix(trimmed, "//go:nowritebarrierrec") ||
			strings.HasPrefix(trimmed, "//go:nosplit") {
			continue
		}
		if trimmed == "package runtime" {
			line = "package fpwalktest"
		}
		rewritten = append(rewritten, line)
	}
	return strings.Join(rewritten, "\n")
}

// TestWindowsOtherFPWalkerExecution runs the verbatim eh_backtrace_windows_other.go
// walker implementation against synthetic linked frame-pointer chains to verify
// exact skip counts, FP/entry capture, bounds/alignment/monotonicity guards,
// and mState stack-bounds caching.
func TestWindowsOtherFPWalkerExecution(t *testing.T) {
	t.Parallel()

	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  resolveSpec(t, "windows", "arm64"),
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("Resolve(windows/arm64): %v", err)
	}
	var walkerSrc string
	for _, sf := range ps.Sources {
		if sf.Name == "eh_backtrace_windows_other.go" {
			walkerSrc = string(sf.Src)
			break
		}
	}
	if walkerSrc == "" {
		t.Fatal("missing eh_backtrace_windows_other.go in windows/arm64 overlay")
	}
	// Strip the llgo/windows build tag and rename package so stock go test compiles
	// the exact runtime walker verbatim (including on Windows CRLF checkouts).
	rewritten := rewriteWindowsFPWalkerForTest(walkerSrc)
	crlfSrc := strings.ReplaceAll(strings.ReplaceAll(walkerSrc, "\r\n", "\n"), "\n", "\r\n")
	if got := rewriteWindowsFPWalkerForTest(crlfSrc); got != rewritten {
		t.Fatalf("CRLF rewrite mismatch:\n%s", got)
	}
	if !strings.Contains(rewritten, "\npackage fpwalktest\n") && !strings.HasPrefix(rewritten, "package fpwalktest\n") {
		t.Fatalf("rewritten walker missing package fpwalktest:\n%s", rewritten)
	}
	if strings.Contains(rewritten, "package runtime") || strings.Contains(rewritten, "\r") {
		t.Fatalf("rewritten walker retained runtime package or CR:\n%s", rewritten)
	}

	dir := t.TempDir()
	writeFile := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	writeFile("go.mod", "module example.com/fpwalktest\n\ngo 1.24\n")
	writeFile("walker.go", rewritten)
	writeFile("walker_test.go", `package fpwalktest

import (
	"testing"
	"unsafe"
)

type mState struct {
	stackLo uintptr
	stackHi uintptr
}

var (
	gTLS        struct{ m *mState }
	stubFP      uintptr
	stubLo      uintptr
	stubHi      uintptr
	boundsCalls int
)

func rtFrameAddress() uintptr { return stubFP }

func osThreadStackBounds(curFP uintptr) (uintptr, uintptr) {
	boundsCalls++
	if curFP < stubLo || curFP >= stubHi {
		return 0, 0
	}
	return stubLo, stubHi
}

func makeFrameChain(buf []uintptr, pcs []uintptr) (fp, lo, hi uintptr, fps []uintptr) {
	const wordSz = unsafe.Sizeof(uintptr(0))
	base := uintptr(unsafe.Pointer(&buf[0]))
	lo = base
	hi = base + uintptr(len(buf))*wordSz
	fps = make([]uintptr, len(pcs))
	for i := range pcs {
		idx := i * 4
		var next uintptr
		if i+1 < len(pcs) {
			next = base + uintptr((i+1)*4)*wordSz
		}
		buf[idx] = next
		buf[idx+1] = pcs[i]
		fps[i] = next
	}
	return base, lo, hi, fps
}

func TestWalkerSkipBoundsAndGuards(t *testing.T) {
	if !ehBacktraceSupported() {
		t.Fatal("ehBacktraceSupported() = false, want true")
	}

	// Simulate the MemProfile call chain:
	// [0] ehBacktraceWithFP, [1] ehBacktrace, [2] gcMProfSample,
	// [3] gcAllocObjectSlow, [4] main.allocSmall, [5] main.testBlock, [6] main.main.
	chainPCs := []uintptr{0x10010, 0x10020, 0x10030, 0x10040, 0x20010, 0x20020, 0x20030}
	buf := make([]uintptr, 64)
	fp, lo, hi, chainFPs := makeFrameChain(buf, chainPCs)
	m := &mState{}
	gTLS.m = m
	stubFP, stubLo, stubHi = fp, lo, hi
	boundsCalls = 0

	// ehBacktrace(3, ...) skips 3+1=4 frames and lands on main.allocSmall..main.main.
	var pcs [8]uintptr
	var ents [8]uintptr
	for i := range ents {
		ents[i] = 0xdead
	}
	n := ehBacktrace(3, &pcs[0], &ents[0], len(pcs), 2)
	if n != 3 {
		t.Fatalf("ehBacktrace(3) n = %d, want 3 (pcs=%x)", n, pcs[:n])
	}
	wantMemProf := []uintptr{0x20010, 0x20020, 0x20030}
	for i, w := range wantMemProf {
		if pcs[i] != w {
			t.Fatalf("ehBacktrace(3) pcs[%d] = %#x, want %#x", i, pcs[i], w)
		}
	}
	if boundsCalls != 1 || m.stackLo != lo || m.stackHi != hi {
		t.Fatalf("expected 1 cached stack bounds query, got calls=%d lo=%#x hi=%#x", boundsCalls, m.stackLo, m.stackHi)
	}

	// ehBacktraceWithFP(1, ...) skips [0] and returns [1..6] with cached bounds,
	// zeroed entries up to maxEntries, and exact caller FPs.
	var fps [8]uintptr
	n = ehBacktraceWithFP(1, &pcs[0], &ents[0], &fps[0], 4, 2)
	if n != 4 {
		t.Fatalf("ehBacktraceWithFP(1, max=4) n = %d, want 4", n)
	}
	if boundsCalls != 1 {
		t.Fatalf("expected cached stack bounds on second call, got calls=%d", boundsCalls)
	}
	for i := 0; i < 4; i++ {
		if pcs[i] != chainPCs[i+1] || fps[i] != chainFPs[i+1] {
			t.Fatalf("frame %d: got pc=%#x fp=%#x, want pc=%#x fp=%#x", i, pcs[i], fps[i], chainPCs[i+1], chainFPs[i+1])
		}
	}
	if ents[0] != 0 || ents[1] != 0 || ents[2] != 0xdead {
		t.Fatalf("entries zeroing mismatch: %#x", ents[:3])
	}

	// Unaligned FP and out-of-bounds FP return 0 cleanly.
	if got := ehWalkFPChain(fp+1, lo, hi, 0, &pcs[0], nil, nil, 4, 0); got != 0 {
		t.Fatalf("unaligned fp returned %d, want 0", got)
	}
	if got := ehWalkFPChain(hi-unsafe.Sizeof(uintptr(0)), lo, hi, 0, &pcs[0], nil, nil, 4, 0); got != 0 {
		t.Fatalf("truncated top frame returned %d, want 0", got)
	}

	// Non-monotonic nextFP (backwards link) stops after recording the valid frame.
	buf[4] = fp // frame 1 points backwards to frame 0
	if got := ehWalkFPChain(fp, lo, hi, 0, &pcs[0], nil, nil, 8, 0); got != 2 {
		t.Fatalf("backwards nextFP returned %d, want 2", got)
	}

	// Low/null return PC (< 4096) stops immediately before recording it.
	buf[4] = fp + 8*unsafe.Sizeof(uintptr(0))
	buf[5] = 0x100
	if got := ehWalkFPChain(fp, lo, hi, 0, &pcs[0], nil, nil, 8, 0); got != 1 {
		t.Fatalf("low retPC returned %d, want 1", got)
	}

	// Excessive stride (> ehWinFPMaxDelta) stops cleanly after current frame.
	wordSz := unsafe.Sizeof(uintptr(0))
	buf[5] = 0x10020
	buf[4] = fp + 4*wordSz + ehWinFPMaxDelta + wordSz
	if got := ehWalkFPChain(fp, lo, buf[4]+16*wordSz, 0, &pcs[0], nil, nil, 8, 0); got != 2 {
		t.Fatalf("excessive FP stride returned %d, want 2", got)
	}
}
`)

	cmd := exec.Command("go", "test", "-count=1", "-v", ".")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test verbatim eh_backtrace_windows_other.go failed: %v\n%s", err, string(out))
	}
}
