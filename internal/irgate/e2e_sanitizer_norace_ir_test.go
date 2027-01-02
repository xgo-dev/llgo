package irgate_test

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

var (
	reAttrGroupLine = regexp.MustCompile(`^attributes (#\d+)\s*=\s*\{([^}]*)\}`)
	reDefineSym     = regexp.MustCompile(`^define\b.*@(?:"([^"]+)"|([A-Za-z0-9_.$]+))\(`)
	reTrailingAttr  = regexp.MustCompile(`(#\d+)(?:\s+!dbg\s+!\d+)?\s*\{$`)
	reDirectCallSym = regexp.MustCompile(`\b(?:call|invoke)\b[^@\n]*@(?:"([^"]+)"|([A-Za-z0-9_.$]+))\(`)
	reAsmCallTarget = regexp.MustCompile(`^\s+(?:bl|b|callq|call|jmp)\s+([^\s.%][^\s/#@]*)`)
	reTLSAddrDef    = regexp.MustCompile(`^\s*(%[A-Za-z0-9_.$]+)\s*=\s*(?:tail\s+|musttail\s+|notail\s+)?call\b[^\n]*@"?llvm\.threadlocal\.address\.p0"?\(ptr\s+@"?runtime\.gTLS"?\)`)
)

// hasTLSEHPendingCheck reports whether fnIR loads gTLS.ehPending (at
// ehPendingOff bytes from the runtime.gTLS / swiftself TLS base pointer).
func hasTLSEHPendingCheck(fnIR string, ehPendingOff int64) bool {
	var tlsRegs []string
	for _, line := range strings.Split(fnIR, "\n") {
		if m := reTLSAddrDef.FindStringSubmatch(line); m != nil {
			tlsRegs = append(tlsRegs, m[1])
		}
	}
	if first, _, ok := strings.Cut(fnIR, "\n"); ok {
		if m := regexp.MustCompile(`swiftself[^%]*?(%[A-Za-z0-9_.$]+)`).FindStringSubmatch(first); m != nil {
			tlsRegs = append(tlsRegs, m[1])
		}
	}
	if len(tlsRegs) == 0 {
		return false
	}
	escaped := make([]string, len(tlsRegs))
	for i, r := range tlsRegs {
		escaped[i] = regexp.QuoteMeta(r)
	}
	reGEP := regexp.MustCompile(fmt.Sprintf(
		`^\s*(%%[A-Za-z0-9_.$]+)\s*=\s*getelementptr\s+(?:inbounds\s+)?(?:nuw\s+)?i8,\s+ptr\s+(?:%s),\s+i64\s+%d\b`,
		strings.Join(escaped, "|"), ehPendingOff,
	))
	var gepRegs []string
	for _, line := range strings.Split(fnIR, "\n") {
		if m := reGEP.FindStringSubmatch(line); m != nil {
			gepRegs = append(gepRegs, m[1])
		}
	}
	if len(gepRegs) == 0 {
		return false
	}
	gepEsc := make([]string, len(gepRegs))
	for i, r := range gepRegs {
		gepEsc[i] = regexp.QuoteMeta(r)
	}
	reLoad := regexp.MustCompile(fmt.Sprintf(`\bload\s+i32,\s+ptr\s+(?:%s)\b`, strings.Join(gepEsc, "|")))
	return reLoad.MatchString(fnIR)
}

func isAsmFuncLabel(line, sym string) bool {
	for _, prefix := range []string{sym + ":", `"` + sym + `":`} {
		if strings.HasPrefix(line, prefix) {
			rest := line[len(prefix):]
			if rest == "" || rest[0] == ' ' || rest[0] == '\t' {
				return true
			}
		}
	}
	return false
}

func extractELFAsmFuncCalls(asm, sym string) ([]string, bool) {
	lines := strings.Split(asm, "\n")
	inFunc := false
	var calls []string
	for _, line := range lines {
		if !inFunc {
			if isAsmFuncLabel(line, sym) {
				inFunc = true
			}
			continue
		}
		if strings.HasPrefix(line, ".Lfunc_end") {
			break
		}
		if m := reAsmCallTarget.FindStringSubmatch(line); m != nil {
			target := strings.TrimSpace(m[1])
			if !strings.HasPrefix(target, ".L") && !slices.Contains(calls, target) {
				calls = append(calls, target)
			}
		}
	}
	return calls, inFunc
}

type parsedTSanIRModule struct {
	hasSanitizeThread map[string]bool
	bodies            map[string]string
}

func parseLLVMTSanModuleFuncs(ir string) parsedTSanIRModule {
	attrGroups := make(map[string]string)
	lines := strings.Split(ir, "\n")
	for _, line := range lines {
		if m := reAttrGroupLine.FindStringSubmatch(line); m != nil {
			attrGroups[m[1]] = m[2]
		}
	}

	out := parsedTSanIRModule{
		hasSanitizeThread: make(map[string]bool),
		bodies:            make(map[string]string),
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if !strings.HasPrefix(line, "define ") {
			continue
		}
		sm := reDefineSym.FindStringSubmatch(line)
		if sm == nil {
			continue
		}
		sym := sm[1]
		if sym == "" {
			sym = sm[2]
		}
		var hasTSan bool
		if am := reTrailingAttr.FindStringSubmatch(strings.TrimSpace(line)); am != nil {
			hasTSan = strings.Contains(attrGroups[am[1]], "sanitize_thread")
		}
		var sb strings.Builder
		sb.WriteString(line)
		sb.WriteByte('\n')
		for j := i + 1; j < len(lines); j++ {
			sb.WriteString(lines[j])
			sb.WriteByte('\n')
			if lines[j] == "}" {
				i = j
				break
			}
		}
		out.hasSanitizeThread[sym] = hasTSan
		out.bodies[sym] = sb.String()
	}
	return out
}

func extractDirectCalleeSyms(body string) []string {
	var callees []string
	for idx, line := range strings.Split(body, "\n") {
		if idx == 0 {
			continue
		}
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, ";") {
			continue
		}
		if strings.Contains(trim, " asm ") {
			continue
		}
		if m := reDirectCallSym.FindStringSubmatch(trim); m != nil {
			sym := m[1]
			if sym == "" {
				sym = m[2]
			}
			if !slices.Contains(callees, sym) {
				callees = append(callees, sym)
			}
		}
	}
	return callees
}

func TestE2E_Sanitizer_LinuxAMD64_NoRaceForkAndSignalIR(t *testing.T) {
	t.Parallel()
	runLinuxNoRaceForkAndSignalIRTest(t, &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"})
}

func TestE2E_Sanitizer_LinuxARM64_NoRaceForkAndSignalIR(t *testing.T) {
	t.Parallel()
	runLinuxNoRaceForkAndSignalIRTest(t, &target.Spec{GOOS: "linux", GOARCH: "arm64", Triple: "aarch64-unknown-linux-gnu"})
}

func runLinuxNoRaceForkAndSignalIRTest(t *testing.T, spec *target.Spec) {
	t.Helper()
	drv, be := sharedTestDriverWithBackend(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/linuxnorace\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"bytes"
	"os"
	"os/exec"
	"os/signal"
	"runtime/pprof"
	"syscall"
)

var sink int

//go:noinline
func work(n int) int {
	sink += n
	return sink
}

func main() {
	_ = work(1)
	if os.Getenv("RUN_FORK_SIGNAL") != "" {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGUSR1)
		var buf bytes.Buffer
		_ = pprof.StartCPUProfile(&buf)
		_ = exec.Command("/bin/true").Run()
		pprof.StopCPUProfile()
		signal.Stop(ch)
	}
}
`)

	// Functions that MUST omit sanitize_thread and set disable_sanitizer_instrumentation.
	mustOmitSanitizeThread := []struct {
		pkg string
		sym string
	}{
		{"runtime", "runtime.gcAfterCOWForkInChild"},
		{"runtime", "runtime.gcConcResetAfterCOWFork"},
		{"runtime", "runtime.gcAfterForkInChild"},
		{"runtime", "syscall.runtime_AfterForkInChild"},
		{"runtime", "runtime.keepAlive"},
		{"runtime", "runtime.rtProfSigHandler"},
		{"runtime", "runtime.rtProfRecordSample"},
		{"runtime", "runtime.rtSigHandler"},
		{"runtime", "runtime.rtLinuxFaultSigHandler"},
		{"runtime", "runtime.rtFaultShouldRecover"},
		{"runtime", "runtime.rtFaultIsGoPC"},
		{"runtime", "runtime.ehPCLNFindEntryNoAlloc"},
		{"runtime", "runtime.rtPCLNBSearch"},
		{"runtime", "runtime.rtPCLNStart"},
		{"runtime", "runtime.rtPCLNEnd"},
		{"syscall", "syscall.forkAndExecInChild"},
		{"syscall", "syscall.forkAndExecInChild1"},
		{"syscall", "syscall.doCheckClonePidfd"},
		{"syscall", "syscall.RawSyscall"},
		{"syscall", "syscall.RawSyscall6"},
	}

	// Post-clone and async-signal functions whose ENTIRE emitted bodies MUST
	// make zero direct calls to any defined function carrying sanitize_thread.
	zeroTSanCalleeFuncs := []struct {
		pkg string
		sym string
	}{
		{"runtime", "runtime.gcAfterCOWForkInChild"},
		{"runtime", "runtime.gcConcResetAfterCOWFork"},
		{"runtime", "runtime.gcAfterForkInChild"},
		{"runtime", "syscall.runtime_AfterForkInChild"},
		{"runtime", "runtime.keepAlive"},
		{"runtime", "runtime.rtProfSigHandler"},
		{"runtime", "runtime.rtProfRecordSample"},
		{"runtime", "runtime.rtSigHandler"},
		{"runtime", "runtime.rtLinuxFaultSigHandler"},
		{"runtime", "runtime.rtFaultShouldRecover"},
		{"runtime", "runtime.rtFaultIsGoPC"},
		{"runtime", "runtime.ehPCLNFindEntryNoAlloc"},
		{"runtime", "runtime.rtPCLNBSearch"},
		{"runtime", "runtime.rtPCLNStart"},
		{"runtime", "runtime.rtPCLNEnd"},
		{"syscall", "syscall.doCheckClonePidfd"},
		{"syscall", "syscall.RawSyscall"},
		{"syscall", "syscall.RawSyscall6"},
	}

	// Post-clone callees invoked inside syscall.forkAndExecInChild1 (after
	// rawVforkSyscall) must also omit sanitize_thread if present in the module.
	forkChild1PostCloneSyms := []string{
		"syscall.RawSyscall",
		"syscall.RawSyscall6",
		"syscall.capToIndex",
		"syscall.capToMask",
		"syscall.runtime_AfterForkInChild",
		"runtime.keepAlive",
	}

	// Runtime async-signal handlers and post-clone helpers that MUST emit zero
	// libc memory-intrinsic calls (memset/memcpy/memmove/bzero) and zero
	// __tsan_* calls even after Clang optimization and target codegen (-Os/-O2).
	asmCheckedRuntimeSyms := []string{
		"runtime.rtProfSigHandler",
		"runtime.rtProfRecordSample",
		"runtime.rtSigHandler",
		"runtime.rtLinuxFaultSigHandler",
		"runtime.rtFaultShouldRecover",
		"runtime.rtFaultIsGoPC",
		"runtime.ehPCLNFindEntryNoAlloc",
		"runtime.rtPCLNBSearch",
		"runtime.rtPCLNStart",
		"runtime.rtPCLNEnd",
		"runtime.gcAfterCOWForkInChild",
		"runtime.gcConcResetAfterCOWFork",
		"runtime.gcAfterForkInChild",
	}

	optCases := []struct {
		name      string
		opt       build.OptLevel
		clangFlag string
	}{
		{"Os", build.OptOs, "-Os"},
		{"O2", build.OptO2, "-O2"},
		{"O0", build.OptO0, ""},
	}

	for _, oc := range optCases {
		t.Run(oc.name, func(t *testing.T) {
			arts, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir:       modDir,
				Target:    spec,
				OptLevel:  oc.opt,
				GCProfile: "precise",
				CoroMode:  "stackless",
				Race:      true,
			}, false, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s/%s %s -race): %v", spec.GOOS, spec.GOARCH, oc.name, err)
			}

			rtArt := arts["runtime"]
			sysArt := arts["syscall"]
			mainArt := arts["example.com/linuxnorace"]
			if mainArt == nil {
				mainArt = arts["main"]
			}
			if rtArt == nil || sysArt == nil || mainArt == nil {
				t.Fatalf("missing inspected packages (runtime=%v syscall=%v main=%v)", rtArt != nil, sysArt != nil, mainArt != nil)
			}

			parsedByPkg := map[string]parsedTSanIRModule{
				"runtime": parseLLVMTSanModuleFuncs(rtArt.IR),
				"syscall": parseLLVMTSanModuleFuncs(sysArt.IR),
				"main":    parseLLVMTSanModuleFuncs(mainArt.IR),
			}

			// Build combined map of all defined functions across runtime and syscall
			// that carry sanitize_thread.
			allDefinedTSan := make(map[string]bool)
			for _, p := range []string{"runtime", "syscall"} {
				for sym, has := range parsedByPkg[p].hasSanitizeThread {
					if has {
						allDefinedTSan[sym] = true
					}
				}
			}

			// 1. All required //go:norace functions MUST omit sanitize_thread.
			for _, tc := range mustOmitSanitizeThread {
				m := parsedByPkg[tc.pkg]
				hasTSan, exists := m.hasSanitizeThread[tc.sym]
				if !exists {
					t.Errorf("%s: missing %s in %s IR", oc.name, tc.sym, tc.pkg)
					continue
				}
				if hasTSan {
					t.Errorf("%s: %s MUST omit sanitize_thread:\n%s", oc.name, tc.sym, m.bodies[tc.sym])
				}
			}

			// 2. Post-clone and async-signal bodies must make ZERO direct calls to
			// any defined function carrying sanitize_thread.
			for _, tc := range zeroTSanCalleeFuncs {
				body := parsedByPkg[tc.pkg].bodies[tc.sym]
				if body == "" {
					continue
				}
				for _, callee := range extractDirectCalleeSyms(body) {
					if allDefinedTSan[callee] {
						t.Errorf("%s: //go:norace %s directly calls sanitize_thread callee %s:\n%s",
							oc.name, tc.sym, callee, body)
					}
				}
			}

			// 2a. runtime.rtProfSigHandler must NOT emit a return-flag gTLS.ehPending
			// check after runtime.rtProfRecordSample (which would skip decrementing
			// rtProfInHandler and deadlock STW if SIGPROF interrupts a panic unwind).
			ehPendingOff := gc.TLSLayoutForTarget(8, 8).EHPendingOffset
			profSigBody, hasProfSig := parsedByPkg["runtime"].bodies["runtime.rtProfSigHandler"]
			if !hasProfSig {
				t.Errorf("%s: missing runtime.rtProfSigHandler in runtime IR", oc.name)
			} else if hasTLSEHPendingCheck(profSigBody, ehPendingOff) {
				t.Errorf("%s: runtime.rtProfSigHandler must not check gTLS.ehPending (offset %d) after rtProfRecordSample:\n%s",
					oc.name, ehPendingOff, profSigBody)
			}
			// Positive sanity check: rtProfWaitWake invokes entersyscallblock and does
			// emit a gTLS.ehPending check, confirming hasTLSEHPendingCheck stays active.
			if waitWakeBody, ok := parsedByPkg["runtime"].bodies["runtime.rtProfWaitWake"]; !ok {
				t.Errorf("%s: missing runtime.rtProfWaitWake in runtime IR", oc.name)
			} else if !hasTLSEHPendingCheck(waitWakeBody, ehPendingOff) {
				t.Errorf("%s: expected hasTLSEHPendingCheck to detect gTLS.ehPending (offset %d) in runtime.rtProfWaitWake:\n%s",
					oc.name, ehPendingOff, waitWakeBody)
			}

			// 2b. Verify every post-clone callee of syscall.forkAndExecInChild1 omits sanitize_thread,
			// and neither forkAndExecInChild1 nor doCheckClonePidfd emits loop preemption polls.
			for _, sym := range forkChild1PostCloneSyms {
				if allDefinedTSan[sym] {
					t.Errorf("%s: forkAndExecInChild1 post-clone callee %s MUST omit sanitize_thread", oc.name, sym)
				}
			}
			for _, sym := range []string{"syscall.forkAndExecInChild1", "syscall.doCheckClonePidfd"} {
				body := parsedByPkg["syscall"].bodies[sym]
				for _, callee := range extractDirectCalleeSyms(body) {
					if strings.Contains(callee, "preempt") || strings.Contains(callee, "coroAllocFrame") {
						t.Errorf("%s: %s MUST NOT emit preemption/coro call %s:\n%s", oc.name, sym, callee, body)
					}
				}
			}

			// 2c. Verify detached pprof wake helper and osFutexWait emit ZERO Go-heap
			// allocation calls (guarding against inlining //go:nosplit OpAlloc into a
			// suspending runtime caller), and verify sanitizer-mode Linux page hooks
			// route through libc mmap/munmap/madvise interceptors.
			for _, sym := range []string{"runtime.rtProfWaitWake", "runtime.osFutexWait"} {
				body, exists := parsedByPkg["runtime"].bodies[sym]
				if !exists {
					t.Errorf("%s: missing %s in runtime IR", oc.name, sym)
					continue
				}
				for _, callee := range extractDirectCalleeSyms(body) {
					if strings.HasPrefix(callee, "runtime.gcAlloc") || strings.HasPrefix(callee, "runtime.rtAlloc") {
						t.Errorf("%s: %s MUST NOT emit heap allocation call %s:\n%s", oc.name, sym, callee, body)
					}
				}
			}
			for _, tc := range []struct {
				fnSym   string
				libcSym string
				require bool
			}{
				{"runtime.osAllocPages", "mmap", true},
				{"runtime.osFreePages", "munmap", true},
				{"runtime.osScavengePages", "madvise", false},
			} {
				body, exists := parsedByPkg["runtime"].bodies[tc.fnSym]
				if !exists {
					if tc.require {
						t.Errorf("%s: missing %s in runtime IR", oc.name, tc.fnSym)
					}
					continue
				}
				if !slices.Contains(extractDirectCalleeSyms(body), tc.libcSym) {
					t.Errorf("%s: Linux -race %s must call libc @%s interceptor:\n%s", oc.name, tc.fnSym, tc.libcSym, body)
				}
			}

			// 3. Normal functions MUST retain sanitize_thread.
			for _, tc := range []struct{ pkg, sym string }{
				{"runtime", "runtime.gcAllocObject"},
				{"main", "main.work"},
			} {
				m := parsedByPkg[tc.pkg]
				hasTSan, exists := m.hasSanitizeThread[tc.sym]
				if !exists {
					t.Errorf("%s: missing normal func %s in %s IR", oc.name, tc.sym, tc.pkg)
					continue
				}
				if !hasTSan {
					t.Errorf("%s: normal func %s MUST retain sanitize_thread:\n%s", oc.name, tc.sym, m.bodies[tc.sym])
				}
			}

			// 4. On -Os and -O2, run Clang's actual -fsanitize=thread pass over
			// runtime and syscall IR (emitting both post-opt IR and target assembly)
			// and verify ZERO @__tsan_ calls, ZERO non-inline @llvm.memset/memcpy/
			// memmove intrinsics (which MemCpyOpt can synthesize from non-volatile
			// .inline intrinsics), and ZERO libc memset/memcpy/memmove/bzero or
			// __tsan_* calls in target assembly for async-signal/post-clone funcs.
			if oc.clangFlag != "" {
				clangPath := resolveTSanIRClang(t, be)
				for _, pkgName := range []string{"runtime", "syscall"} {
					srcIR := rtArt.IR
					if pkgName == "syscall" {
						srcIR = sysArt.IR
					}
					cmd := exec.Command(clangPath,
						"-x", "ir", oc.clangFlag,
						"-target", spec.Triple,
						"-fsanitize=thread",
						"-Wno-override-module",
						"-S", "-emit-llvm",
						"-o", "-", "-",
					)
					cmd.Stdin = strings.NewReader(srcIR)
					var stdout, stderr bytes.Buffer
					cmd.Stdout = &stdout
					cmd.Stderr = &stderr
					if err := cmd.Run(); err != nil {
						t.Fatalf("clang %s -fsanitize=thread on %s/%s %s IR failed: %v\nstderr:\n%s",
							oc.clangFlag, spec.GOOS, spec.GOARCH, pkgName, err, stderr.String())
					}
					tsanMod := parseLLVMTSanModuleFuncs(stdout.String())
					for _, tc := range mustOmitSanitizeThread {
						if tc.pkg != pkgName {
							continue
						}
						body, ok := tsanMod.bodies[tc.sym]
						if !ok {
							t.Errorf("%s %s: missing expected //go:norace %s in post-Clang %s IR",
								spec.GOARCH, oc.name, tc.sym, pkgName)
							continue
						}
						if strings.Contains(body, "@__tsan_") {
							t.Errorf("%s %s: Clang -fsanitize=thread unexpectedly instrumented //go:norace %s:\n%s",
								spec.GOARCH, oc.name, tc.sym, body)
						}
						for _, badIntr := range []string{"@llvm.memset.p0.", "@llvm.memcpy.p0.", "@llvm.memmove.p0."} {
							if strings.Contains(body, badIntr) {
								t.Errorf("%s %s: Clang %s downgraded //go:norace %s to non-inline %s (lowers to libtsan interceptor):\n%s",
									spec.GOARCH, oc.name, oc.clangFlag, tc.sym, badIntr, body)
							}
						}
					}
					if pkgName == "runtime" {
						if body, ok := tsanMod.bodies["runtime.gcAllocObject"]; ok && !strings.Contains(body, "@__tsan_") {
							t.Errorf("%s %s: Clang -fsanitize=thread failed to instrument normal runtime.gcAllocObject:\n%s",
								spec.GOARCH, oc.name, body)
						}

						asmCmd := exec.Command(clangPath,
							"-x", "ir", oc.clangFlag,
							"-target", spec.Triple,
							"-fsanitize=thread",
							"-Wno-override-module",
							"-S",
							"-o", "-", "-",
						)
						asmCmd.Stdin = strings.NewReader(srcIR)
						var asmOut, asmErr bytes.Buffer
						asmCmd.Stdout = &asmOut
						asmCmd.Stderr = &asmErr
						if err := asmCmd.Run(); err != nil {
							t.Fatalf("clang %s -fsanitize=thread -S on %s/%s runtime failed: %v\nstderr:\n%s",
								oc.clangFlag, spec.GOOS, spec.GOARCH, err, asmErr.String())
						}
						asmText := asmOut.String()
						for _, sym := range asmCheckedRuntimeSyms {
							calls, found := extractELFAsmFuncCalls(asmText, sym)
							if !found {
								t.Errorf("%s %s: missing expected //go:norace symbol %s in compiled %s assembly",
									spec.GOARCH, oc.name, sym, oc.clangFlag)
								continue
							}
							for _, c := range calls {
								if c == "memset" || c == "memcpy" || c == "memmove" || c == "bzero" || strings.HasPrefix(c, "__tsan_") {
									t.Errorf("%s %s: //go:norace %s emitted forbidden asm call %q (all calls=%v)",
										spec.GOARCH, oc.name, sym, c, calls)
								}
							}
						}
					}
				}
			}
		})
	}
}
