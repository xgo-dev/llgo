package dag

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func makeMiniTestingOverlay(t *testing.T, goTC *toolchain.GoToolchain) map[string][]byte {
	t.Helper()
	ov := make(map[string][]byte)
	clearDir := func(rel string) string {
		dir := filepath.Join(goTC.GOROOT, "src", filepath.FromSlash(rel))
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir %s: %v", dir, err)
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
				ov[filepath.Join(dir, e.Name())] = nil
			}
		}
		return dir
	}

	testDepsDir := clearDir("testing/internal/testdeps")
	ov[filepath.Join(testDepsDir, "mini_deps.go")] = []byte(`package testdeps

var ImportPath string
var ModulePath string

type TestDeps struct{}
`)

	testingDir := clearDir("testing")
	ov[filepath.Join(testingDir, "mini_testing.go")] = []byte(`package testing

import "os"

type T struct {
	name   string
	failed bool
}

func (t *T) Fail()          { t.failed = true }
func (t *T) Failed() bool   { return t.failed }
func (t *T) Error(msg string) { println("ERROR", t.name, msg); t.failed = true }
func (t *T) Fatal(msg string) { println("FATAL", t.name, msg); t.failed = true }

type B struct{ N int }
type F struct{}

type InternalTest struct {
	Name string
	F    func(*T)
}

type InternalBenchmark struct {
	Name string
	F    func(*B)
}

type InternalFuzzTarget struct {
	Name string
	Fn   func(*F)
}

type InternalExample struct {
	Name      string
	F         func()
	Output    string
	Unordered bool
}

type testDeps interface{}

type M struct {
	tests    []InternalTest
	examples []InternalExample
	exitCode int
}

var isShort bool

func Short() bool { return isShort }

func MainStart(deps testDeps, tests []InternalTest, benchmarks []InternalBenchmark, fuzzTargets []InternalFuzzTarget, examples []InternalExample) *M {
	return &M{tests: tests, examples: examples}
}

func (m *M) Run() int {
	verbose := false
	runFilter := ""
	count := 1
	for _, a := range os.Args[1:] {
		if a == "-test.v" {
			verbose = true
		} else if a == "-test.short" {
			isShort = true
		} else if len(a) > 10 && a[:10] == "-test.run=" {
			runFilter = a[10:]
		} else if a == "-test.count=2" {
			count = 2
		}
	}
	failed := false
	for iter := 0; iter < count; iter++ {
		for _, tc := range m.tests {
			if runFilter != "" && tc.Name != runFilter {
				continue
			}
			if verbose {
				println("=== RUN", tc.Name)
			}
			tt := &T{name: tc.Name}
			tc.F(tt)
			if tt.failed {
				failed = true
				println("--- FAIL:", tc.Name)
			} else if verbose {
				println("--- PASS:", tc.Name)
			}
		}
	}
	if failed {
		m.exitCode = 1
		println("FAIL")
		return 1
	}
	println("PASS")
	return 0
}
`)
	return ov
}

func TestDriverTestEndToEndWithMiniTestingOverlay(t *testing.T) {
	if runtime.GOARCH == "wasm" || runtime.GOOS == "windows" {
		t.Skip("native unix execution required")
	}
	spec, err := target.Resolve("", "", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	if be.ClangPath() == "" {
		_ = be.Close()
		t.Skip("clang not found on PATH")
	}
	t.Cleanup(func() { _ = be.Close() })

	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	miniOverlay := makeMiniTestingOverlay(t, goTC)

	drv, err := NewDriver(DriverConfig{
		Backend:     be,
		CacheDir:    filepath.Join(t.TempDir(), "cache"),
		GoToolchain: goTC,
		ClangPath:   be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	t.Cleanup(func() { _ = drv.Close() })

	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/e2etest\n\ngo 1.24\n")
	writeUnitFile(t, modDir, "notests/lib.go", "package notests\nfunc N() int { return 1 }\n")
	writeUnitFile(t, modDir, "calc/calc.go", "package calc\n\nfunc secretAdd(a, b int) int { return a + b }\nfunc Add(a, b int) int { return secretAdd(a, b) }\n")
	writeUnitFile(t, modDir, "calc/testdata/msg.txt", "hello-testdata")
	writeUnitFile(t, modDir, "calc/export_test.go", "package calc\n\nvar ExportedSecretAdd = secretAdd\n")
	writeUnitFile(t, modDir, "calc/calc_internal_test.go", `package calc

import (
	"os"
	"testing"
)

func TestInternalAndCwd(t *testing.T) {
	if secretAdd(20, 22) != 42 {
		t.Fatal("math failed")
	}
	data, err := os.ReadFile("testdata/msg.txt")
	if err != nil || string(data) != "hello-testdata" {
		t.Fatal("testdata read failed")
	}
	if testing.Short() {
		println("SHORT_ENABLED")
	}
	for _, a := range os.Args[1:] {
		if a == "extra-arg-token" {
			println("GOT_EXTRA_ARG")
		}
	}
}

func TestAlwaysFails(t *testing.T) {
	t.Error("intentional failure")
}
`)
	writeUnitFile(t, modDir, "calc/calc_external_test.go", `package calc_test

import (
	"testing"

	"example.com/e2etest/calc"
)

func TestExternalExport(t *testing.T) {
	if calc.ExportedSecretAdd(10, 5) != 15 {
		t.Fatal("export_test symbol failed")
	}
}
`)

	// 1. Run passing tests filtered by -run, with -v, -short, -count=2, -args, plus no-test package via ./...
	var stdout, stderr bytes.Buffer
	results, err := drv.Test(context.Background(), build.Config{
		Dir:       modDir,
		Target:    spec,
		Toolchain: &toolchain.Set{Go: goTC},
		Overlay:   miniOverlay,
		Test: build.TestOptions{
			Verbose:  true,
			Run:      "TestInternalAndCwd",
			Short:    true,
			Count:    2,
			HasCount: true,
			Args:     []string{"extra-arg-token"},
			Stdout:   &stdout,
			Stderr:   &stderr,
		},
	}, "./...")
	if err != nil {
		t.Fatalf("Driver.Test(./...) failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 TestResults (calc + notests), got %d: %+v", len(results), results)
	}
	if !strings.Contains(stdout.String(), "ok  \texample.com/e2etest/calc\t") {
		t.Fatalf("expected ok line for calc, got:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "?   \texample.com/e2etest/notests\t[no test files]") {
		t.Fatalf("expected [no test files] line for notests, got:\n%s", stdout.String())
	}
	calcOut := string(results[0].Output)
	if strings.Count(calcOut, "=== RUN TestInternalAndCwd") != 2 {
		t.Fatalf("expected -test.count=2 to run TestInternalAndCwd twice, got:\n%s", calcOut)
	}
	if !strings.Contains(calcOut, "SHORT_ENABLED") || !strings.Contains(calcOut, "GOT_EXTRA_ARG") {
		t.Fatalf("expected -test.short and -args forwarding, got:\n%s", calcOut)
	}

	// 2. Run external test verifying export_test.go visibility across package boundary.
	stdout.Reset()
	stderr.Reset()
	extRes, err := drv.Test(context.Background(), build.Config{
		Dir:       modDir,
		Target:    spec,
		Toolchain: &toolchain.Set{Go: goTC},
		Overlay:   miniOverlay,
		Test: build.TestOptions{
			Verbose: true,
			Run:     "TestExternalExport",
			Stdout:  &stdout,
			Stderr:  &stderr,
		},
	}, "./calc")
	if err != nil || len(extRes) != 1 || !extRes[0].Passed {
		t.Fatalf("external test failed: res=%+v err=%v\nstdout:\n%s\nstderr:\n%s", extRes, err, stdout.String(), stderr.String())
	}
	if !strings.Contains(string(extRes[0].Output), "--- PASS: TestExternalExport") {
		t.Fatalf("expected TestExternalExport to pass, got:\n%s", extRes[0].Output)
	}

	// 3. Failing test returns Passed=false and prints failure output + FAIL line in non-verbose mode.
	stdout.Reset()
	stderr.Reset()
	failRes, err := drv.Test(context.Background(), build.Config{
		Dir:       modDir,
		Target:    spec,
		Toolchain: &toolchain.Set{Go: goTC},
		Overlay:   miniOverlay,
		Test: build.TestOptions{
			Run:    "TestAlwaysFails",
			Stdout: &stdout,
			Stderr: &stderr,
		},
	}, "./calc")
	if err != nil {
		t.Fatalf("Driver.Test unexpected error on test failure: %v", err)
	}
	if len(failRes) != 1 || failRes[0].Passed {
		t.Fatalf("expected Passed=false, got %+v", failRes)
	}
	if !strings.Contains(stdout.String(), "intentional failure") || !strings.Contains(stdout.String(), "FAIL\texample.com/e2etest/calc\t") {
		t.Fatalf("expected captured failure output + FAIL line, got:\n%s", stdout.String())
	}

	// 4. -c -o compiles test binary without executing it.
	outBin := filepath.Join(t.TempDir(), "calc.test")
	stdout.Reset()
	compRes, err := drv.Test(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: outBin,
		Target:     spec,
		Toolchain:  &toolchain.Set{Go: goTC},
		Overlay:    miniOverlay,
		Test: build.TestOptions{
			CompileOnly: true,
			Stdout:      &stdout,
		},
	}, "./calc")
	if err != nil || len(compRes) != 1 || !compRes[0].Passed || compRes[0].Compiled != outBin {
		t.Fatalf("-c -o failed: res=%+v err=%v", compRes, err)
	}
	if _, err := os.Stat(outBin); err != nil {
		t.Fatalf("expected compiled test binary at %s: %v", outBin, err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout for -c compile-only run, got %q", stdout.String())
	}
}

func TestDriverTestRealGOROOTTestingBoundary(t *testing.T) {
	if runtime.GOARCH == "wasm" || runtime.GOOS == "windows" {
		t.Skip("native unix host required")
	}
	spec, err := target.Resolve("", "", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	drv, err := NewDriver(DriverConfig{
		Backend:     &stubUnitBackend{},
		CacheDir:    filepath.Join(t.TempDir(), "cache"),
		GoToolchain: goTC,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	t.Cleanup(func() { _ = drv.Close() })

	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/realtest\n\ngo 1.24\n")
	writeUnitFile(t, modDir, "add.go", "package realtest\nfunc Add(a, b int) int { return a + b }\n")
	writeUnitFile(t, modDir, "add_test.go", "package realtest\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n")

	_, err = drv.Test(context.Background(), build.Config{
		Dir:       modDir,
		Target:    spec,
		Toolchain: &toolchain.Set{Go: goTC},
		Test:      build.TestOptions{CompileOnly: true},
	}, ".")
	if err != nil {
		// On upstream/dev before runtime/trace overlay lands, compilation must progress
		// past testmain synthesis, packages.Load, and internal/ visibility checks and
		// fail strictly inside GOROOT stdlib (e.g. runtime/trace).
		msg := err.Error()
		if strings.Contains(msg, "load test") || strings.Contains(msg, "inspect tests") ||
			strings.Contains(msg, "generate testmain") || strings.Contains(msg, "assemble test graph") ||
			strings.Contains(msg, "internal package") {
			t.Fatalf("unexpected test runner failure before stdlib typecheck: %v", err)
		}
		if !strings.Contains(msg, "runtime/trace") {
			t.Fatalf("expected either success or GOROOT runtime/trace error on upstream/dev, got: %v", err)
		}
	}
}
