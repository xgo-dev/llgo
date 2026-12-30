package irgate_test

import (
	"bytes"
	"context"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
)

var (
	reAttrGroupLine = regexp.MustCompile(`^attributes (#\d+)\s*=\s*\{([^}]*)\}`)
	reDefineSym     = regexp.MustCompile(`^define\b.*@(?:"([^"]+)"|([A-Za-z0-9_.$]+))\(`)
	reTrailingAttr  = regexp.MustCompile(`(#\d+)(?:\s+!dbg\s+!\d+)?\s*\{$`)
	reDirectCallSym = regexp.MustCompile(`\b(?:call|invoke)\b[^@\n]*@(?:"([^"]+)"|([A-Za-z0-9_.$]+))\(`)
)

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
	drv, be := sharedTestDriverWithBackend(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/linuxamd64norace\n\ngo 1.24\n")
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

	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}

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

	optCases := []struct {
		name string
		opt  build.OptLevel
	}{
		{"O2", build.OptO2},
		{"O0", build.OptO0},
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
				t.Fatalf("InspectPackages(linux/amd64 %s -race): %v", oc.name, err)
			}

			rtArt := arts["runtime"]
			sysArt := arts["syscall"]
			mainArt := arts["example.com/linuxamd64norace"]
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

			// 4. On -O2, run Clang's actual -fsanitize=thread pass over runtime and
			// syscall IR and verify ZERO @__tsan_ calls appear inside any //go:norace func.
			if oc.opt == build.OptO2 {
				clangPath := resolveTSanIRClang(t, be)
				for _, pkgName := range []string{"runtime", "syscall"} {
					srcIR := rtArt.IR
					if pkgName == "syscall" {
						srcIR = sysArt.IR
					}
					cmd := exec.Command(clangPath,
						"-x", "ir", "-O2",
						"-target", "x86_64-unknown-linux-gnu",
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
						t.Fatalf("clang -fsanitize=thread on linux/amd64 %s IR failed: %v\nstderr:\n%s", pkgName, err, stderr.String())
					}
					tsanMod := parseLLVMTSanModuleFuncs(stdout.String())
					for _, tc := range mustOmitSanitizeThread {
						if tc.pkg != pkgName {
							continue
						}
						body, ok := tsanMod.bodies[tc.sym]
						if !ok {
							continue
						}
						if strings.Contains(body, "@__tsan_") {
							t.Errorf("Clang -fsanitize=thread unexpectedly instrumented //go:norace %s:\n%s", tc.sym, body)
						}
					}
					if pkgName == "runtime" {
						if body, ok := tsanMod.bodies["runtime.gcAllocObject"]; ok && !strings.Contains(body, "@__tsan_") {
							t.Errorf("Clang -fsanitize=thread failed to instrument normal runtime.gcAllocObject:\n%s", body)
						}
					}
				}
			}
		})
	}
}
