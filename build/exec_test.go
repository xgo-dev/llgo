package build

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestBuildExecArgsFormatting(t *testing.T) {
	args := buildExecArgs("build", Config{
		OutputPath: "/tmp/app",
		OptLevel:   OptO2,
		Mode:       ModeCShared,
		LTO:        "thin",
		CoroMode:   "stackless",
		GCProfile:  "precise",
		BuildTags:  []string{"alpha", "beta"},
		LDFlags:    []string{"-X", "example.com/dep.Version=1.2"},
		PCLNMode:   PCLNExternal,
		PCLNLoad:   PCLNLoadRequired,
		CacheDir:   "/tmp/cache",
		DebugTrace: "/tmp/trace.json",
		TrimPath:   true,
		DebugInfo:  true,
		Jobs:       4,
	}, []string{"./cmd/demo"})

	want := []string{
		"build",
		"-o", "/tmp/app",
		"-O2",
		"-buildmode=c-shared",
		"-lto=thin",
		"-coro=stackless",
		"-gc=precise",
		"-tags=alpha,beta",
		"-ldflags=-X example.com/dep.Version=1.2",
		"-pclntab=external",
		"-pclntab-load=required",
		"-cache-dir=/tmp/cache",
		"-debug-trace=/tmp/trace.json",
		"-trimpath",
		"-g",
		"-j=4",
		"./cmd/demo",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("buildExecArgs mismatch:\ngot:  %q\nwant: %q", args, want)
	}
}

func TestBuildExecArgsTestFlags(t *testing.T) {
	args := buildExecArgs("test", Config{
		OutputPath: "/tmp/demo.test",
		OptLevel:   OptO1,
		BuildTags:  []string{"fast"},
		Test: TestOptions{
			CompileOnly: true,
			Verbose:     true,
			Run:         "TestAdd",
			Skip:        "TestSlow",
			Bench:       "BenchmarkAdd",
			BenchTime:   "2s",
			BenchMem:    true,
			Count:       3,
			HasCount:    true,
			Short:       true,
			Timeout:     "30s",
			Parallel:    2,
			FailFast:    true,
			List:        "Test.*",
			Args:        []string{"-custom=1", "pos"},
		},
	}, []string{"./pkg"})

	want := []string{
		"test",
		"-o", "/tmp/demo.test",
		"-O1",
		"-tags=fast",
		"-c",
		"-v",
		"-run=TestAdd",
		"-skip=TestSlow",
		"-bench=BenchmarkAdd",
		"-benchtime=2s",
		"-benchmem",
		"-count=3",
		"-short",
		"-timeout=30s",
		"-parallel=2",
		"-failfast",
		"-list=Test.*",
		"./pkg",
		"-args", "-custom=1", "pos",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("buildExecArgs(test) mismatch:\ngot:  %q\nwant: %q", args, want)
	}

	covArgs := buildExecArgs("test", Config{
		Cover:      true,
		CoverMode:  "atomic",
		CoverPkg:   []string{"./a", "./b"},
		PGOProfile: "auto",
		Test: TestOptions{
			CoverProfile: "cov.out",
		},
	}, []string{"./..."})
	for _, flag := range []string{"-cover", "-covermode=atomic", "-coverpkg=./a,./b", "-pgo=auto", "-coverprofile=cov.out"} {
		if !slices.Contains(covArgs, flag) {
			t.Fatalf("buildExecArgs(test cover/pgo) missing %q in %q", flag, covArgs)
		}
	}

	buildCovArgs := buildExecArgs("build", Config{
		Cover:      true,
		CoverMode:  "count",
		PGOProfile: "cpu.pprof",
	}, []string{"."})
	for _, flag := range []string{"-cover", "-covermode=count", "-pgo=cpu.pprof"} {
		if !slices.Contains(buildCovArgs, flag) {
			t.Fatalf("buildExecArgs(build cover/pgo) missing %q in %q", flag, buildCovArgs)
		}
	}
}

func TestBuildExecArgsForwardsFullTargetConfig(t *testing.T) {
	spec := &target.Spec{
		Name:        "wasi-custom",
		GOOS:        "wasip1",
		GOARCH:      "wasm",
		Triple:      "wasm64-unknown-wasip1",
		CPU:         "generic",
		Features:    "+bulk-memory,+simd128",
		GC:          "linear",
		Scheduler:   "stackless",
		WasmProfile: "j64",
	}
	args := buildExecArgs("build", Config{
		OutputPath: "/tmp/app.wasm",
		Target:     spec,
		OptLevel:   OptOz,
	}, []string{"."})

	for _, flag := range []string{
		"-target=wasi-custom",
		"-triple=wasm64-unknown-wasip1",
		"-cpu=generic",
		"-features=+bulk-memory,+simd128",
		"-wasm-profile=j64",
		"-gc=linear",
		"-coro=stackless",
	} {
		if !slices.Contains(args, flag) {
			t.Fatalf("buildExecArgs missing %q in %q", flag, args)
		}
	}

	// Explicit Config.GCProfile / Config.CoroMode override Target defaults without duplicates.
	overrideArgs := buildExecArgs("build", Config{
		Target:    spec,
		GCProfile: "nogc",
		CoroMode:  "stackful",
	}, []string{"."})
	if !slices.Contains(overrideArgs, "-gc=nogc") || slices.Contains(overrideArgs, "-gc=linear") {
		t.Fatalf("expected explicit GCProfile override without duplicate, got %q", overrideArgs)
	}
	if !slices.Contains(overrideArgs, "-coro=stackful") || slices.Contains(overrideArgs, "-coro=stackless") {
		t.Fatalf("expected explicit CoroMode override without duplicate, got %q", overrideArgs)
	}

	// For `llgo test`, Target.CPU uses -mcpu= so -cpu= stays Go's -test.cpu list.
	testArgs := buildExecArgs("test", Config{
		Target: spec,
		Test:   TestOptions{CPU: "1,4"},
	}, []string{"."})
	if !slices.Contains(testArgs, "-mcpu=generic") || !slices.Contains(testArgs, "-cpu=1,4") {
		t.Fatalf("expected -mcpu=generic and -cpu=1,4 for test subcmd, got %q", testArgs)
	}

	env := buildExecEnv(Config{Target: spec})
	if !slices.Contains(env, "GOOS=wasip1") || !slices.Contains(env, "GOARCH=wasm") {
		t.Fatalf("expected GOOS/GOARCH in env, got %v", env)
	}
}

// TestExecDriverHelperProcess acts as a deterministic fake `llgo` binary when
// invoked by TestExecDriverBuildAndTest with LLGO_BUILD_EXEC_HELPER=1.
func TestExecDriverHelperProcess(t *testing.T) {
	if os.Getenv("LLGO_BUILD_EXEC_HELPER") != "1" {
		return
	}
	// Strip Go test binary args up to "--".
	sep := slices.Index(os.Args, "--")
	if sep < 0 || sep+1 >= len(os.Args) {
		os.Exit(2)
	}
	args := os.Args[sep+1:]
	if recFile := os.Getenv("LLGO_EXEC_RECORD"); recFile != "" {
		payload, _ := json.Marshal(struct {
			Args   []string `json:"args"`
			GOOS   string   `json:"goos"`
			GOARCH string   `json:"goarch"`
		}{
			Args:   args,
			GOOS:   os.Getenv("GOOS"),
			GOARCH: os.Getenv("GOARCH"),
		})
		_ = os.WriteFile(recFile, payload, 0o644)
	}
	if os.Getenv("LLGO_EXEC_FAIL") == "1" {
		_, _ = os.Stderr.WriteString("simulated compile failure\n")
		os.Exit(1)
	}
	for i := 0; i < len(args); i++ {
		if args[i] == "-o" && i+1 < len(args) {
			_ = os.WriteFile(args[i+1], []byte("fake-elf-payload"), 0o755)
		}
		if trace, ok := strings.CutPrefix(args[i], "-debug-trace="); ok {
			_ = os.WriteFile(trace, []byte(`{"traceEvents":[]}`), 0o644)
		}
	}
	_, _ = os.Stdout.WriteString("PASS\n")
	os.Exit(0)
}

func writeExecWrapperScript(t *testing.T, testBin string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX wrapper script test skipped on windows")
	}
	wrapper := filepath.Join(t.TempDir(), "fake-llgo")
	script := "#!/bin/sh\nexec \"" + testBin + "\" -test.run=^TestExecDriverHelperProcess$ -- \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	return wrapper
}

func TestExecDriverBuildAndTest(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("subprocess execution unavailable under wasm")
	}
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	fakeLLGO := writeExecWrapperScript(t, testBin)
	workDir := t.TempDir()
	recFile := filepath.Join(workDir, "record.json")
	outFile := filepath.Join(workDir, "hello")
	traceFile := filepath.Join(workDir, "trace.json")

	t.Setenv("LLGO_BUILD_EXEC_HELPER", "1")
	t.Setenv("LLGO_EXEC_RECORD", recFile)

	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	sess, err := NewSession(Config{
		Dir:        workDir,
		OutputPath: outFile,
		Target:     spec,
		Driver:     ExecDriver(fakeLLGO),
		OptLevel:   OptO2,
		BuildTags:  []string{"custom"},
		LDFlags:    []string{"-X", "example.com/app/dep.Version=A"},
		DebugTrace: traceFile,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	res, err := sess.Build(context.Background(), ".")
	if err != nil {
		t.Fatalf("Session.Build failed: %v", err)
	}
	if res.OutputPath != outFile {
		t.Fatalf("OutputPath = %q, want %q", res.OutputPath, outFile)
	}
	if res.Size == nil || res.Size.Total == 0 {
		t.Fatalf("expected populated SizeReport, got %+v", res.Size)
	}

	rawRec, err := os.ReadFile(recFile)
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	var got struct {
		Args   []string `json:"args"`
		GOOS   string   `json:"goos"`
		GOARCH string   `json:"goarch"`
	}
	if err := json.Unmarshal(rawRec, &got); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if got.GOOS != "linux" || got.GOARCH != "amd64" {
		t.Fatalf("env target = %s/%s, want linux/amd64", got.GOOS, got.GOARCH)
	}
	if !slices.Contains(got.Args, "-O2") || !slices.Contains(got.Args, "-tags=custom") ||
		!slices.Contains(got.Args, "-ldflags=-X example.com/app/dep.Version=A") {
		t.Fatalf("missing expected flags in %q", got.Args)
	}

	// Test subcommand invocation.
	tRes, err := sess.Test(context.Background(), "./pkg1", "./pkg2")
	if err != nil {
		t.Fatalf("Session.Test failed: %v", err)
	}
	if len(tRes) != 2 || !tRes[0].Passed || !tRes[1].Passed {
		t.Fatalf("unexpected TestResults: %+v", tRes)
	}

	// Failure propagation & context cancellation.
	t.Setenv("LLGO_EXEC_FAIL", "1")
	if _, err := sess.Build(context.Background(), "."); err == nil || !strings.Contains(err.Error(), "simulated compile failure") {
		t.Fatalf("expected propagated compile error, got %v", err)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sess.Build(cancelCtx, "."); err == nil {
		t.Fatal("expected error for canceled context")
	}
}

func TestResolveBinForOSAndWindowsExe(t *testing.T) {
	dir := t.TempDir()
	winExe := filepath.Join(dir, "llgo.exe")
	if err := os.WriteFile(winExe, []byte("mz"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := resolveBinForOS("windows", filepath.Join(dir, "llgo"))
	if err != nil || got != winExe {
		t.Fatalf("resolveBinForOS(windows, no-ext) = (%q, %v), want (%q, nil)", got, err, winExe)
	}
	if _, err := resolveBinForOS("linux", filepath.Join(dir, "llgo")); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resolveBinForOS(linux) must wrap os.ErrNotExist and not fall back to .exe, got: %v", err)
	}
	if _, err := resolveBinForOS("windows", dir); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("resolveBinForOS must reject directories with a clear error, got: %v", err)
	}
}

func TestSetEnvVarCaseInsensitiveOnWindows(t *testing.T) {
	winEnv := setEnvVarForOS("windows", []string{"Path=C:\\bin", "goos=darwin", "OTHER=1"}, "PATH", "D:\\bin")
	winEnv = setEnvVarForOS("windows", winEnv, "GOOS", "windows")
	if len(winEnv) != 3 {
		t.Fatalf("windows setEnvVarForOS left duplicate entries: %v", winEnv)
	}
	if winEnv[0] != "PATH=D:\\bin" || winEnv[1] != "GOOS=windows" || winEnv[2] != "OTHER=1" {
		t.Fatalf("unexpected windows env: %v", winEnv)
	}

	unixEnv := setEnvVarForOS("linux", []string{"Path=/a", "PATH=/b"}, "PATH", "/c")
	if len(unixEnv) != 2 || unixEnv[0] != "Path=/a" || unixEnv[1] != "PATH=/c" {
		t.Fatalf("unexpected unix env: %v", unixEnv)
	}
}
