package debug_test

import (
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

var (
	llgoOnce sync.Once
	llgoDir  string
	llgoBin  string
	llgoErr  string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if llgoDir != "" {
		_ = os.RemoveAll(llgoDir)
	}
	os.Exit(code)
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "targets", "wasi.json")); err == nil {
			if _, cerr := os.Stat(filepath.Join(dir, "cmd", "llgo")); cerr == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("repository root containing targets/wasi.json and cmd/llgo not found")
		}
		dir = parent
	}
}

func resolveLLGO(t *testing.T) string {
	t.Helper()
	root := repoRoot(t)
	t.Setenv("LLGO_ROOT", root)
	for _, env := range []string{"LLGO", "LLGO_TEST_LLGO", "LLGO_TEST_COMPILER"} {
		if p := strings.TrimSpace(os.Getenv(env)); p != "" {
			abs, err := filepath.Abs(p)
			if err != nil {
				t.Fatalf("resolve %s=%q: %v", env, p, err)
			}
			return abs
		}
	}
	llgoOnce.Do(func() {
		dir, err := os.MkdirTemp("", "llgo-debug-smoke-")
		if err != nil {
			llgoErr = err.Error()
			return
		}
		llgoDir = dir
		name := "llgo"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		llgoBin = filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-o", llgoBin, "./cmd/llgo")
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			llgoErr = fmt.Sprintf("%v\n%s", err, string(out))
		}
	})
	if llgoErr != "" {
		t.Fatalf("build llgo: %s", llgoErr)
	}
	return llgoBin
}

func llgoCacheArgs() []string {
	if c := strings.TrimSpace(os.Getenv("LLGO_CACHE")); c != "" {
		return []string{"-cache-dir=" + c}
	}
	return nil
}

func runCmd(t *testing.T, dir string, env []string, name string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	} else {
		cmd.Env = os.Environ()
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func findPython(t *testing.T) string {
	t.Helper()
	for _, cand := range []string{"python3", "python"} {
		p, err := exec.LookPath(cand)
		if err != nil {
			continue
		}
		if out, err := exec.Command(p, "-c", "import sys; print(sys.version_info[0])").CombinedOutput(); err == nil && strings.TrimSpace(string(out)) == "3" {
			return p
		}
	}
	return ""
}

func findHostCCompiler() string {
	for _, cand := range []string{"clang", "cc", "gcc"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	return ""
}

func findWorkingLLDB(t *testing.T, llgo string) string {
	t.Helper()
	var cands []string
	if env := strings.TrimSpace(os.Getenv("LLGO_LLDB")); env != "" {
		cands = append(cands, env)
	}
	cands = append(cands, "/opt/homebrew/bin/lldb", "/usr/local/bin/lldb", "/usr/bin/lldb", "lldb")
	for _, cand := range cands {
		p, err := exec.LookPath(cand)
		if err != nil {
			continue
		}
		out, err := runCmd(t, repoRoot(t), nil, llgo, "lldb", "-lldb", p, "--", "--version")
		if err != nil {
			continue
		}
		if strings.Contains(out, "lldb") || strings.Contains(out, "LLDB") {
			return p
		}
	}
	return ""
}

func findWorkingGDB(t *testing.T, llgo string) string {
	t.Helper()
	if runtime.GOOS == "darwin" {
		// Apple Silicon has no native GDB process target; Darwin uses LLDB.
		return ""
	}
	var cands []string
	if env := strings.TrimSpace(os.Getenv("LLGO_GDB")); env != "" {
		cands = append(cands, env)
	}
	cands = append(cands, "gdb")
	for _, cand := range cands {
		p, err := exec.LookPath(cand)
		if err != nil {
			continue
		}
		out, err := runCmd(t, repoRoot(t), nil, llgo, "gdb", "-gdb", p, "--", "-q", "-nx", "-batch", "-ex", "llgo status")
		if err == nil && strings.Contains(out, "Not an LLGo target") {
			return p
		}
	}
	return ""
}

// TestDebugHardwareRefusesWithoutOptIn verifies test/debug/hardware refuses
// physical-probe execution (exit code 2) without LLGO_HARDWARE_CONFIRM=flash.
func TestDebugHardwareRefusesWithoutOptIn(t *testing.T) {
	root := repoRoot(t)
	hwDir := filepath.Join(root, "test", "debug", "hardware")
	cleanEnv := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "LLGO_HARDWARE_CONFIRM=") {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}

	if py := findPython(t); py != "" {
		out, err := runCmd(t, hwDir, cleanEnv, py, filepath.Join(hwDir, "runtest.py"))
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
			t.Fatalf("hardware runtest.py without opt-in: err=%v (want exit 2)\n%s", err, out)
		}
		if !strings.Contains(out, "LLGO_HARDWARE_CONFIRM=flash") {
			t.Fatalf("hardware runtest.py missing opt-in message:\n%s", out)
		}
	}

	if runtime.GOOS != "windows" {
		out, err := runCmd(t, hwDir, cleanEnv, "bash", filepath.Join(hwDir, "runtest.sh"))
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
			t.Fatalf("hardware runtest.sh without opt-in: err=%v (want exit 2)\n%s", err, out)
		}
		if !strings.Contains(out, "LLGO_HARDWARE_CONFIRM=flash") {
			t.Fatalf("hardware runtest.sh missing opt-in message:\n%s", out)
		}
	}
}

// TestDebugEmbeddedCortexM3DWARFBuild verifies the test/debug/embedded fixture
// builds cleanly for cortex-m3 with DWARF debug sections emitted in the ELF.
func TestDebugEmbeddedCortexM3DWARFBuild(t *testing.T) {
	llgo := resolveLLGO(t)
	embDir := filepath.Join(repoRoot(t), "test", "debug", "embedded")
	outELF := filepath.Join(t.TempDir(), "embedded-debug.elf")
	args := append([]string{"build", "-g", "-target=cortex-m3"}, llgoCacheArgs()...)
	args = append(args, "-o", outELF, ".")
	out, err := runCmd(t, embDir, nil, llgo, args...)
	if err != nil {
		t.Fatalf("llgo build -g -target=cortex-m3 test/debug/embedded failed: %v\n%s", err, out)
	}
	f, err := elf.Open(outELF)
	if err != nil {
		t.Fatalf("open embedded ELF %s: %v", outELF, err)
	}
	defer f.Close()
	if f.Machine != elf.EM_ARM {
		t.Fatalf("embedded ELF machine = %v, want EM_ARM", f.Machine)
	}
	for _, sec := range []string{".debug_info", ".debug_line"} {
		if s := f.Section(sec); s == nil || s.Size == 0 {
			t.Fatalf("embedded ELF missing non-empty %s section", sec)
		}
	}
}

// TestDebugSubcommandValidation checks llgo debug/lldb/gdb CLI argument and
// backend validation paths cross-platform.
func TestDebugSubcommandValidation(t *testing.T) {
	llgo := resolveLLGO(t)
	root := repoRoot(t)

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"gdb_missing_exe", []string{"gdb"}, "no executable specified"},
		{"lldb_missing_exe", []string{"lldb"}, "no executable specified"},
		{"debug_bad_backend", []string{"debug", "-backend=unknown", "."}, "unsupported -backend"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runCmd(t, root, nil, llgo, tc.args...)
			if err == nil {
				t.Fatalf("llgo %v unexpectedly succeeded:\n%s", tc.args, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("llgo %v output missing %q:\n%s", tc.args, tc.want, out)
			}
		})
	}
}

// TestDebugNativeLiveSession exercises llgo debug end-to-end against real host
// LLDB and/or GNU GDB: compiles a Go program with DWARF, sets a source-line
// breakpoint, stops inside main.compute, verifies the frame/backtrace and
// llgo status plugin command, and continues to exit 0.
func TestDebugNativeLiveSession(t *testing.T) {
	llgo := resolveLLGO(t)
	lldbPath := findWorkingLLDB(t, llgo)
	gdbPath := findWorkingGDB(t, llgo)
	if lldbPath == "" && gdbPath == "" {
		t.Skip("neither supported LLDB (18+/Apple) nor Python-enabled GDB (12+) found on host")
	}

	projDir := t.TempDir()
	const mainSrc = `package main

//go:noinline
func compute(a, b int) int {
	sum := a + b
	return sum * 2 // DEBUG_BREAK_LINE
}

func main() {
	res := compute(13, 8)
	println("DBG_SMOKE_RES=", res)
}
`
	if err := os.WriteFile(filepath.Join(projDir, "go.mod"), []byte("module example.com/dbgsmoke\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	breakLine := 0
	for i, line := range strings.Split(mainSrc, "\n") {
		if strings.Contains(line, "DEBUG_BREAK_LINE") {
			breakLine = i + 1
			break
		}
	}
	if breakLine == 0 {
		t.Fatal("DEBUG_BREAK_LINE marker not found")
	}
	breakLoc := "main.go:" + strconv.Itoa(breakLine)

	if lldbPath != "" {
		t.Run("lldb", func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "app-lldb")
			if runtime.GOOS == "windows" {
				bin += ".exe"
			}
			args := append([]string{"debug", "-backend=lldb", "-lldb", lldbPath, "-O0"}, llgoCacheArgs()...)
			args = append(args, "-o", bin, ".", "--",
				"--batch",
				"-o", "b "+breakLoc,
				"-o", "run",
				"-o", "bt",
				"-o", "llgo status",
				"-o", "continue",
			)
			out, err := runCmd(t, projDir, nil, llgo, args...)
			if err != nil {
				t.Fatalf("llgo debug -backend=lldb failed: %v\n%s", err, out)
			}
			for _, want := range []string{"main.compute", breakLoc, "main.main", "DBG_SMOKE_RES= 42"} {
				if !strings.Contains(out, want) {
					t.Fatalf("LLDB live session output missing %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "Traceback (most recent call last)") {
				t.Fatalf("LLDB plugin raised Python traceback:\n%s", out)
			}
		})
	}

	if gdbPath != "" {
		t.Run("gdb", func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "app-gdb")
			if runtime.GOOS == "windows" {
				bin += ".exe"
			}
			args := append([]string{"debug", "-backend=gdb", "-gdb", gdbPath, "-O0"}, llgoCacheArgs()...)
			args = append(args, "-o", bin, ".", "--",
				"-q", "-nx", "-batch",
				"-ex", "set pagination off",
				"-ex", "b "+breakLoc,
				"-ex", "run",
				"-ex", "bt",
				"-ex", "llgo status",
				"-ex", "continue",
			)
			out, err := runCmd(t, projDir, nil, llgo, args...)
			if err != nil {
				t.Fatalf("llgo debug -backend=gdb failed: %v\n%s", err, out)
			}
			for _, want := range []string{"main.compute", breakLoc, "main.main", "DBG_SMOKE_RES= 42"} {
				if !strings.Contains(out, want) {
					t.Fatalf("GDB live session output missing %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "Traceback (most recent call last)") {
				t.Fatalf("GDB plugin raised Python traceback:\n%s", out)
			}
		})
	}
}

// TestDebugPluginMarkerAndABIGuards verifies the embedded LLDB/GDB plugins
// recognize valid schema v1 / runtime layout v4 ABI records and safely disable
// LLGo presentation on plain C targets, unknown/ambiguous markers, and
// malformed ABI records while preserving raw debugger commands.
func TestDebugPluginMarkerAndABIGuards(t *testing.T) {
	llgo := resolveLLGO(t)
	cc := findHostCCompiler()
	if cc == "" {
		t.Skip("no host C compiler found for debugger marker guard fixtures")
	}
	lldbPath := findWorkingLLDB(t, llgo)
	gdbPath := findWorkingGDB(t, llgo)
	if lldbPath == "" && gdbPath == "" {
		t.Skip("neither supported LLDB nor Python-enabled GDB found on host")
	}

	attr := "__attribute__((used))"
	debugFlags := []string{"-g"}
	exeExt := ""
	if runtime.GOOS == "windows" {
		attr = "__declspec(dllexport)"
		debugFlags = []string{"-gdwarf"}
		exeExt = ".exe"
	}

	tmpDir := t.TempDir()
	buildC := func(t *testing.T, name, src string) string {
		t.Helper()
		cPath := filepath.Join(tmpDir, name+".c")
		outPath := filepath.Join(tmpDir, name+exeExt)
		if err := os.WriteFile(cPath, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		args := append(append([]string{}, debugFlags...), "-o", outPath, cPath)
		if out, err := runCmd(t, tmpDir, nil, cc, args...); err != nil {
			t.Fatalf("compile %s with %s: %v\n%s", name, cc, err, out)
		}
		return outPath
	}

	cases := []struct {
		name       string
		src        string
		wantStatus string
	}{
		{
			name:       "plain_c",
			src:        "int main(void) { return 0; }\n",
			wantStatus: "Not an LLGo target",
		},
		{
			name:       "valid_v4_abi",
			src:        fmt.Sprintf("%s unsigned char __llgo_debugger_abi_v1[16] = {76,76,71,79,68,66,71,0,1,1,4,1,0,sizeof(void*),1,0}; int main(void) { return 0; }\n", attr),
			wantStatus: "LLGo debugger schema v1 (runtime layout v4)",
		},
		{
			name:       "bad_layout_v3_abi",
			src:        fmt.Sprintf("%s int __llgo_debugger_marker_v1 = 1; %s unsigned char __llgo_debugger_abi_v1[16] = {76,76,71,79,68,66,71,0,1,1,3,1,0,sizeof(void*),1,0}; int main(void) { return 0; }\n", attr, attr),
			wantStatus: "Unsupported LLGo debugger ABI",
		},
		{
			name:       "unsupported_marker_v2",
			src:        fmt.Sprintf("%s int __llgo_debugger_marker_v2 = 2; int main(void) { return 0; }\n", attr),
			wantStatus: "Unsupported LLGo debugger marker version(s): v2",
		},
		{
			name:       "ambiguous_markers_v1_v2",
			src:        fmt.Sprintf("%s int __llgo_debugger_marker_v1 = 1; %s int __llgo_debugger_marker_v2 = 2; int main(void) { return 0; }\n", attr, attr),
			wantStatus: "Unsupported LLGo debugger marker version(s): v1, v2",
		},
		{
			name:       "bad_layout_v2_abi",
			src:        fmt.Sprintf("%s int __llgo_debugger_marker_v1 = 1; %s unsigned char __llgo_debugger_abi_v1[16] = {76,76,71,79,68,66,71,0,1,1,2,1,0,sizeof(void*),1,0}; int main(void) { return 0; }\n", attr, attr),
			wantStatus: "Unsupported LLGo debugger ABI",
		},
	}

	for _, tc := range cases {
		bin := buildC(t, tc.name, tc.src)
		if lldbPath != "" {
			t.Run("lldb/"+tc.name, func(t *testing.T) {
				out, err := runCmd(t, tmpDir, nil, llgo, "lldb", "-lldb", lldbPath, "--",
					"--batch", bin,
					"-o", "llgo status",
					"-o", "p 1+1",
				)
				if err != nil {
					t.Fatalf("llgo lldb %s failed: %v\n%s", tc.name, err, out)
				}
				if !strings.Contains(out, tc.wantStatus) {
					t.Fatalf("llgo lldb %s missing %q:\n%s", tc.name, tc.wantStatus, out)
				}
				if !strings.Contains(out, "= 2") && !strings.Contains(out, "(int) 2") {
					t.Fatalf("llgo lldb %s raw expression p 1+1 failed:\n%s", tc.name, out)
				}
				if strings.Contains(out, "Traceback (most recent call last)") {
					t.Fatalf("llgo lldb %s raised Python traceback:\n%s", tc.name, out)
				}
			})
		}
		if gdbPath != "" {
			t.Run("gdb/"+tc.name, func(t *testing.T) {
				out, err := runCmd(t, tmpDir, nil, llgo, "gdb", "-gdb", gdbPath, "--",
					"-q", "-nx", "-batch", bin,
					"-ex", "llgo status",
					"-ex", "p 1+1",
				)
				if err != nil {
					t.Fatalf("llgo gdb %s failed: %v\n%s", tc.name, err, out)
				}
				if !strings.Contains(out, tc.wantStatus) {
					t.Fatalf("llgo gdb %s missing %q:\n%s", tc.name, tc.wantStatus, out)
				}
				if !strings.Contains(out, "= 2") {
					t.Fatalf("llgo gdb %s raw expression p 1+1 failed:\n%s", tc.name, out)
				}
				if strings.Contains(out, "Traceback (most recent call last)") {
					t.Fatalf("llgo gdb %s raised Python traceback:\n%s", tc.name, out)
				}
			})
		}
	}
}
