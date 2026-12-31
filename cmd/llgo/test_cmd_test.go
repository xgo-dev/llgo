package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func TestCLITestHelpAndUsage(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"help"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("llgo help exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "test     compile and run Go package tests") {
		t.Fatalf("llgo help missing test subcommand:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"help", "test"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("llgo help test exited %d: %s", code, errBuf.String())
	}
	helpText := out.String()
	if strings.Contains(helpText, "Stage ") {
		t.Fatalf("llgo help test leaked internal stage wording:\n%s", helpText)
	}
	for _, want := range []string{
		"usage: llgo test",
		"-v",
		"-run",
		"-skip",
		"-bench",
		"-benchtime",
		"-benchmem",
		"-count",
		"-cpu",
		"-short",
		"-timeout",
		"-parallel",
		"-failfast",
		"-list",
		"-c",
		"-o",
		"-tags",
		"-O2",
		"-target",
		"-gc",
		"-coro",
		"-metrics",
		"-debug-trace",
		"-json",
		"-exec",
		"-fullpath",
		"-shuffle",
		"-outputdir",
		"-cpuprofile",
		"-memprofile",
		"-memprofilerate",
		"-blockprofile",
		"-mutexprofile",
		"-trace",
		"-cover",
		"-covermode",
		"-coverpkg",
		"-coverprofile",
		"-pgo",
		"-args",
	} {
		if !strings.Contains(helpText, want) {
			t.Fatalf("llgo help test missing %q:\n%s", want, helpText)
		}
	}
	if strings.Contains(helpText, "alias for -cpu") {
		t.Fatalf("llgo help test must not describe -mcpu as alias for -cpu:\n%s", helpText)
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"help", "build"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("llgo help build exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "override target CPU (alias for -cpu)") {
		t.Fatalf("llgo help build missing -mcpu alias help:\n%s", out.String())
	}
}

func TestParseTestCLIArgs(t *testing.T) {
	wd := t.TempDir()

	t.Run("all_flags_and_trailing_args", func(t *testing.T) {
		var errBuf bytes.Buffer
		targetFile := filepath.Join(t.TempDir(), "custom-linux.json")
		if err := os.WriteFile(targetFile, []byte(`{"llvm-target":"x86_64-unknown-linux-gnu","goos":"linux","goarch":"amd64"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		debugTraceFile := filepath.Join(t.TempDir(), "trace.json")
		args := []string{
			"-v",
			"-run", "TestAdd",
			"-skip=TestSlow",
			"-bench", "Bench.*",
			"-benchtime", "500ms",
			"-benchmem",
			"-count", "2",
			"-cpu", "1,4",
			"-short",
			"-timeout", "45s",
			"-parallel", "4",
			"-failfast",
			"-list", "Test",
			"-c",
			"-o", "out.test",
			"-tags", "alpha,beta",
			"-O2",
			"-target", targetFile,
			"-gc", "nogc",
			"-coro", "stackful",
			"-debug-trace", debugTraceFile,
			"-json",
			"-exec", "env FOO=1",
			"-fullpath",
			"-shuffle", "42",
			"-outputdir", "/tmp/out",
			"-cpuprofile", "cpu.prof",
			"-memprofile", "mem.prof",
			"-memprofilerate", "1024",
			"-blockprofile", "block.prof",
			"-mutexprofile", "mutex.prof",
			"-trace", "/tmp/exec.trace",
			"-metrics",
			"-x",
			"./pkg1", "unicode/utf8",
			"-args", "-myflag=1", "-v", "posarg",
		}
		cfg, patterns, extras, err := parseTestCLIArgs(args, wd, &errBuf)
		if err != nil {
			t.Fatalf("parseTestCLIArgs failed: %v (stderr=%q)", err, errBuf.String())
		}
		if !slices.Equal(patterns, []string{"./pkg1", "unicode/utf8"}) {
			t.Fatalf("patterns = %v, want [./pkg1 unicode/utf8]", patterns)
		}
		if !cfg.Test.Verbose || cfg.Test.Run != "TestAdd" || cfg.Test.Skip != "TestSlow" {
			t.Fatalf("unexpected run/skip/v flags: %+v", cfg.Test)
		}
		if cfg.Test.Bench != "Bench.*" || cfg.Test.BenchTime != "500ms" || !cfg.Test.BenchMem {
			t.Fatalf("unexpected bench flags: %+v", cfg.Test)
		}
		if !cfg.Test.HasCount || cfg.Test.Count != 2 || cfg.Test.CPU != "1,4" || !cfg.Test.Short || cfg.Test.Timeout != "45s" {
			t.Fatalf("unexpected count/cpu/short/timeout flags: %+v", cfg.Test)
		}
		if cfg.Target.CPU != "" {
			t.Fatalf("expected -cpu=1,4 not to override Target.CPU, got %q", cfg.Target.CPU)
		}
		if cfg.Test.Parallel != 4 || !cfg.Test.FailFast || cfg.Test.List != "Test" || !cfg.Test.CompileOnly {
			t.Fatalf("unexpected parallel/failfast/list/c flags: %+v", cfg.Test)
		}
		if !slices.Equal(cfg.Test.Args, []string{"-myflag=1", "-v", "posarg"}) {
			t.Fatalf("Test.Args = %v, want [-myflag=1 -v posarg]", cfg.Test.Args)
		}
		if cfg.OutputPath != "out.test" || cfg.OptLevel != build.OptO2 {
			t.Fatalf("OutputPath=%q OptLevel=%v", cfg.OutputPath, cfg.OptLevel)
		}
		if !slices.Equal(cfg.BuildTags, []string{"alpha", "beta"}) {
			t.Fatalf("BuildTags = %v, want [alpha beta]", cfg.BuildTags)
		}
		if cfg.Target == nil || cfg.Target.GOOS != "linux" || cfg.Target.GOARCH != "amd64" {
			t.Fatalf("unexpected target: %+v", cfg.Target)
		}
		if cfg.GCProfile != "nogc" || cfg.CoroMode != "stackful" {
			t.Fatalf("GCProfile=%q CoroMode=%q", cfg.GCProfile, cfg.CoroMode)
		}
		if cfg.DebugTrace != debugTraceFile || !extras.metrics || !extras.printCmds {
			t.Fatalf("DebugTrace=%q (want %q) extras=%+v", cfg.DebugTrace, debugTraceFile, extras)
		}
		if !cfg.Test.JSON || cfg.Test.Exec != "env FOO=1" || !cfg.Test.FullPath || cfg.Test.Shuffle != "42" {
			t.Fatalf("unexpected json/exec/fullpath/shuffle flags: %+v", cfg.Test)
		}
		if cfg.Test.OutputDir != "/tmp/out" || cfg.Test.CPUProfile != "cpu.prof" || cfg.Test.MemProfile != "mem.prof" ||
			!cfg.Test.HasMemProfileRate || cfg.Test.MemProfileRate != 1024 ||
			cfg.Test.BlockProfile != "block.prof" || cfg.Test.MutexProfile != "mutex.prof" ||
			cfg.Test.Trace != "/tmp/exec.trace" {
			t.Fatalf("unexpected profile/trace flags: %+v", cfg.Test)
		}
	})

	t.Run("flags_after_packages_and_test_prefix", func(t *testing.T) {
		var errBuf bytes.Buffer
		cfg, patterns, extras, err := parseTestCLIArgs([]string{
			"./subpkg", "-v", "-test.run=^TestFoo$", "-test.cpu=1,2,4", "-count=0", "-O3",
		}, wd, &errBuf)
		if err != nil {
			t.Fatalf("parseTestCLIArgs failed: %v", err)
		}
		if !slices.Equal(patterns, []string{"./subpkg"}) {
			t.Fatalf("patterns = %v, want [./subpkg]", patterns)
		}
		if !cfg.Test.Verbose || cfg.Test.Run != "^TestFoo$" || cfg.Test.CPU != "1,2,4" || !cfg.Test.HasCount || cfg.Test.Count != 0 {
			t.Fatalf("unexpected Test options: %+v", cfg.Test)
		}
		if cfg.OptLevel != build.OptO3 || extras.metrics {
			t.Fatalf("OptLevel=%v extras=%+v (expected -v NOT to enable build metrics)", cfg.OptLevel, extras)
		}
	})

	t.Run("default_pattern_is_dot", func(t *testing.T) {
		var errBuf bytes.Buffer
		cfg, patterns, _, err := parseTestCLIArgs([]string{"-short"}, wd, &errBuf)
		if err != nil {
			t.Fatalf("parseTestCLIArgs failed: %v", err)
		}
		if !slices.Equal(patterns, []string{"."}) || !cfg.Test.Short {
			t.Fatalf("patterns=%v short=%v", patterns, cfg.Test.Short)
		}
	})

	t.Run("flag_value_equal_to_minus_args_not_split", func(t *testing.T) {
		var errBuf bytes.Buffer
		cfg, patterns, _, err := parseTestCLIArgs([]string{"-run", "-args", "./pkg"}, wd, &errBuf)
		if err != nil {
			t.Fatalf("parseTestCLIArgs failed: %v", err)
		}
		if cfg.Test.Run != "-args" || !slices.Equal(patterns, []string{"./pkg"}) || len(cfg.Test.Args) != 0 {
			t.Fatalf("run=%q patterns=%v args=%v", cfg.Test.Run, patterns, cfg.Test.Args)
		}
	})

	t.Run("cover_and_pgo_flags", func(t *testing.T) {
		var errBuf bytes.Buffer
		cfg, patterns, _, err := parseTestCLIArgs([]string{
			"-covermode=count",
			"-coverpkg=./a,./b",
			"-coverprofile=cov.out",
			"-pgo=auto",
			"./a",
		}, wd, &errBuf)
		if err != nil {
			t.Fatalf("parseTestCLIArgs(cover/pgo): %v", err)
		}
		if !cfg.Cover || cfg.CoverMode != "count" || !slices.Equal(cfg.CoverPkg, []string{"./a", "./b"}) || cfg.Test.CoverProfile != "cov.out" {
			t.Fatalf("unexpected cover config: cover=%v mode=%q pkg=%v profile=%q", cfg.Cover, cfg.CoverMode, cfg.CoverPkg, cfg.Test.CoverProfile)
		}
		if cfg.PGOProfile != "auto" || !slices.Equal(patterns, []string{"./a"}) {
			t.Fatalf("unexpected pgo/patterns: pgo=%q patterns=%v", cfg.PGOProfile, patterns)
		}

		// -coverprofile alone implies -cover with default set mode (atomic with -race).
		cfgRace, _, _, err := parseTestCLIArgs([]string{"-race", "-coverprofile=race.out", "."}, wd, &errBuf)
		if err != nil {
			t.Fatalf("parseTestCLIArgs(race+coverprofile): %v", err)
		}
		if !cfgRace.Cover || cfgRace.CoverMode != "atomic" || cfgRace.Test.CoverProfile != "race.out" {
			t.Fatalf("unexpected race cover config: cover=%v mode=%q profile=%q", cfgRace.Cover, cfgRace.CoverMode, cfgRace.Test.CoverProfile)
		}
	})

	t.Run("goflags_cpu_and_mcpu_disambiguation", func(t *testing.T) {
		t.Setenv("LLGOENV", "off")
		t.Setenv("GOFLAGS", "-cpu=1,4 -mcpu=cortex-m4")
		var errBuf bytes.Buffer
		cfg, _, _, err := parseTestCLIArgsWithEnv([]string{"."}, wd, map[string]string{}, &errBuf)
		if err != nil {
			t.Fatalf("parseTestCLIArgsWithEnv(GOFLAGS=-cpu=1,4 -mcpu=cortex-m4): %v", err)
		}
		if cfg.Test.CPU != "1,4" || cfg.Target.CPU != "cortex-m4" {
			t.Fatalf("got Test.CPU=%q Target.CPU=%q, want 1,4 / cortex-m4", cfg.Test.CPU, cfg.Target.CPU)
		}

		// -test.cpu in GOFLAGS routes to llgo test -cpu.
		t.Setenv("GOFLAGS", "-test.cpu=2,8")
		cfg, _, _, err = parseTestCLIArgsWithEnv([]string{"."}, wd, map[string]string{}, &errBuf)
		if err != nil {
			t.Fatalf("parseTestCLIArgsWithEnv(GOFLAGS=-test.cpu=2,8): %v", err)
		}
		if cfg.Test.CPU != "2,8" || cfg.Target.CPU != "" {
			t.Fatalf("got Test.CPU=%q Target.CPU=%q, want 2,8 / empty", cfg.Test.CPU, cfg.Target.CPU)
		}

		// Target-CPU name in GOFLAGS=-cpu=... fails closed in llgo test with -mcpu hint.
		t.Setenv("GOFLAGS", "-cpu=cortex-m4")
		if _, _, _, err := parseTestCLIArgsWithEnv([]string{"."}, wd, map[string]string{}, &errBuf); err == nil || !strings.Contains(err.Error(), "-mcpu") {
			t.Fatalf("expected -mcpu hint error for GOFLAGS=-cpu=cortex-m4 in llgo test, got %v", err)
		}
	})

	t.Run("validation_errors", func(t *testing.T) {
		badCases := [][]string{
			{"-count=-1", "."},
			{"-cpu=0", "."},
			{"-cpu=1,foo", "."},
			{"-parallel=0", "."},
			{"-timeout=notaduration", "."},
			{"-covermode=invalid", "."},
			{"-race", "-covermode=count", "."},
			{"-unknown-test-flag", "."},
		}
		for _, tc := range badCases {
			var errBuf bytes.Buffer
			if _, _, _, err := parseTestCLIArgs(tc, wd, &errBuf); err == nil {
				t.Errorf("parseTestCLIArgs(%v) unexpectedly succeeded", tc)
			}
		}
	})
}

func TestCLITestNoTestFilesPackage(t *testing.T) {
	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/notestcli\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "lib.go"), []byte("package notestcli\n\nfunc Answer() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(modDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	var out, errBuf bytes.Buffer
	code := runCLI([]string{"test", "-v", "-cache-dir=" + cacheDir, "."}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo test exited %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "example.com/notestcli") || !strings.Contains(out.String(), "[no test files]") {
		t.Fatalf("expected Go-style [no test files] output, got:\n%s", out.String())
	}
	if strings.Contains(errBuf.String(), "plan_cache_hit=") {
		t.Fatalf("llgo test -v must NOT print build metrics to stderr, got:\n%s", errBuf.String())
	}
}
