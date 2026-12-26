package goroot

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestEffectiveBuildTimeout(t *testing.T) {
	guardTestTimeout(t)
	if got := effectiveBuildTimeout(3*time.Minute, 20*time.Second); got != 3*time.Minute {
		t.Fatalf("effectiveBuildTimeout()=%s, want 3m", got)
	}
	if got := effectiveBuildTimeout(3*time.Minute, 4*time.Minute); got != 4*time.Minute {
		t.Fatalf("effectiveBuildTimeout()=%s, want 4m", got)
	}
}

func TestRunProgramTimeout(t *testing.T) {
	guardTestTimeout(t)
	if os.Getenv("LLGO_GOROOT_HELPER") == "sleep" {
		// Leave ample margin for a loaded CI worker to service the 50ms timer.
		time.Sleep(5 * time.Second)
		return
	}
	disableSystemMemoryLimits(t)

	stdout, stderr, exitCode, elapsed, err := runProgram(
		t.TempDir(),
		os.Args[0],
		append(os.Environ(), "LLGO_GOROOT_HELPER=sleep"),
		50*time.Millisecond,
		"-test.run=TestRunProgramTimeout",
	)
	if err == nil {
		t.Fatal("expected timeout")
	}
	if exitCode == 0 {
		t.Fatalf("exitCode=%d, want non-zero on timeout", exitCode)
	}
	if len(stdout) != 0 {
		t.Fatalf("stdout=%q, want empty", stdout)
	}
	if len(stderr) != 0 {
		t.Fatalf("stderr=%q, want empty", stderr)
	}
	if !strings.Contains(err.Error(), "timed out after") {
		t.Fatalf("err=%v, want timeout", err)
	}
	if elapsed < 50*time.Millisecond {
		t.Fatalf("elapsed=%s, want >= 50ms", elapsed)
	}
}

func TestRunProgramRSSLimit(t *testing.T) {
	guardTestTimeout(t)
	if !resourceMonitoringSupported() {
		t.Skip("process-group RSS monitoring is unavailable")
	}
	if os.Getenv("LLGO_GOROOT_HELPER") == "allocate" {
		memory := make([]byte, 64<<20)
		for i := 0; i < len(memory); i += 4096 {
			memory[i] = 1
		}
		time.Sleep(5 * time.Second)
		runtime.KeepAlive(memory)
		return
	}
	if os.Getenv("LLGO_GOROOT_HELPER") == "allocate-descendant" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRunProgramRSSLimit$")
		cmd.Env = upsertEnv(os.Environ(), "LLGO_GOROOT_HELPER=allocate")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		return
	}
	disableSystemMemoryLimits(t)

	oldLimit := *flagMaxRSSMiB
	oldPoll := *flagRSSPoll
	*flagMaxRSSMiB = 24
	*flagRSSPoll = 10 * time.Millisecond
	defer func() {
		*flagMaxRSSMiB = oldLimit
		*flagRSSPoll = oldPoll
	}()

	for _, helper := range []string{"allocate", "allocate-descendant"} {
		t.Run(helper, func(t *testing.T) {
			_, _, _, elapsed, err := runProgram(
				t.TempDir(),
				os.Args[0],
				upsertEnv(os.Environ(), "LLGO_GOROOT_HELPER="+helper),
				5*time.Second,
				"-test.run=^TestRunProgramRSSLimit$",
			)
			if err == nil || !strings.Contains(err.Error(), "RSS") {
				t.Fatalf("err=%v, want RSS limit error", err)
			}
			if elapsed >= 5*time.Second {
				t.Fatalf("elapsed=%s, memory limit did not terminate before timeout", elapsed)
			}
		})
	}
}

func TestValidateSystemMemoryState(t *testing.T) {
	guardTestTimeout(t)
	oldMemory := *flagMinMemPct
	oldSwap := *flagMinSwapMiB
	*flagMinMemPct = 15
	*flagMinSwapMiB = 512
	defer func() {
		*flagMinMemPct = oldMemory
		*flagMinSwapMiB = oldSwap
	}()

	if err := validateSystemMemoryState(systemMemoryState{freePercent: 20, swapFree: 1 << 30, swapPresent: true}); err != nil {
		t.Fatalf("healthy state rejected: %v", err)
	}
	if err := validateSystemMemoryState(systemMemoryState{freePercent: 10, swapFree: 1 << 30, swapPresent: true}); err == nil || !strings.Contains(err.Error(), "free memory") {
		t.Fatalf("low-memory err=%v", err)
	}
	if err := validateSystemMemoryState(systemMemoryState{freePercent: 20, swapFree: 128 << 20, swapPresent: true}); err == nil || !strings.Contains(err.Error(), "free swap") {
		t.Fatalf("low-swap err=%v", err)
	}
	if err := validateSystemMemoryState(systemMemoryState{freePercent: 20, swapPresent: false}); err != nil {
		t.Fatalf("swapless state rejected: %v", err)
	}
}

func TestRunGeneratedProgramUsesProvidedTimeout(t *testing.T) {
	guardTestTimeout(t)
	disableSystemMemoryLimits(t)
	dir := t.TempDir()
	tool := fakeToolPath(dir, "fake-timeout-tool")
	writeTimeoutFakeTool(t, tool)
	if err := os.WriteFile(filepath.Join(dir, "generated.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws := caseWorkspace{rootDir: dir, workDir: dir}
	// The build helper is intentionally trivial, but process startup can be
	// heavily delayed on a loaded CI host. Keep that setup budget independent
	// from the 50ms generated-program timeout this test actually verifies.
	_, _, exitCode, _, elapsed, err := runGeneratedProgram(ws, tool, os.Environ(), "generated.go", "fake", 30*time.Second, 50*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout")
	}
	if !strings.Contains(err.Error(), "timed out after 50ms") {
		t.Fatalf("err=%v, exitCode=%d, want timeout mentioning 50ms", err, exitCode)
	}
	if elapsed < 50*time.Millisecond {
		t.Fatalf("elapsed=%s, want >= 50ms", elapsed)
	}
}

func TestNormalizeOutputStripsLogTimestamp(t *testing.T) {
	guardTestTimeout(t)
	in := []byte("2026/03/13 00:56:11 listing stdlib export files: open : no such file or directory\n")
	got := string(normalizeOutput(in))
	want := "listing stdlib export files: open : no such file or directory\n"
	if got != want {
		t.Fatalf("normalizeOutput()=%q, want %q", got, want)
	}
}

func TestShardCases(t *testing.T) {
	guardTestTimeout(t)
	cases := []testCase{
		{RelPath: "a.go"},
		{RelPath: "b.go"},
		{RelPath: "c.go"},
		{RelPath: "d.go"},
		{RelPath: "e.go"},
	}
	got := shardCases(t, cases, 1, 3)
	want := []testCase{
		{RelPath: "b.go"},
		{RelPath: "e.go"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("shardCases()=%v, want %v", got, want)
	}
}

func TestDiscoverCasesSkipsMissingDir(t *testing.T) {
	guardTestTimeout(t)
	testRoot := t.TempDir()
	existingDir := filepath.Join(testRoot, "fixedbugs")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(existingDir, "case.go")
	if err := os.WriteFile(file, []byte("// run\n\npackage main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := discoverCases(t, testRoot, toolchainEnv{
		GOOS:       runtime.GOOS,
		GOARCH:     runtime.GOARCH,
		CGOEnabled: "1",
	}, []string{"fixedbugs", "internal/runtime/sys"}, nil, 0, loadDirectiveMode(t, "legacy"))
	want := []testCase{{
		RelPath:      "fixedbugs/case.go",
		Dir:          existingDir,
		FileName:     "case.go",
		Directive:    "run",
		DirectiveArg: []string{},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discoverCases()=%v, want %v", got, want)
	}
}

func TestDiscoverCasesRunLikeModeIncludesDirectiveArgs(t *testing.T) {
	guardTestTimeout(t)
	testRoot := t.TempDir()
	dir := filepath.Join(testRoot, "fixedbugs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"run.go":       "// run -gcflags=-d=checkptr\n\npackage main\n",
		"runoutput.go": "// runoutput ./rotate.go\n\npackage main\n",
		"rundir.go":    "// rundir\n\npackage ignored\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got := discoverCases(t, testRoot, toolchainEnv{
		GOOS:       runtime.GOOS,
		GOARCH:     runtime.GOARCH,
		CGOEnabled: "1",
	}, []string{"fixedbugs"}, nil, 0, loadDirectiveMode(t, "runlike"))
	if len(got) != 3 {
		t.Fatalf("len(discoverCases())=%d, want 3", len(got))
	}
	if got[0].Directive != "rundir" && got[1].Directive != "rundir" && got[2].Directive != "rundir" {
		t.Fatalf("discoverCases()=%v, want rundir to be included", got)
	}
}

func TestDiscoverCasesCIModeExcludesBuildrundir(t *testing.T) {
	guardTestTimeout(t)
	testRoot := t.TempDir()
	dir := filepath.Join(testRoot, "fixedbugs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"run.go":        "// run arg1\n\npackage main\n",
		"race.go":       "// run -race\n\npackage main\n",
		"runoutput.go":  "// runoutput\n\npackage main\n",
		"rundir.go":     "// rundir\n\npackage ignored\n",
		"runindir.go":   "// runindir\n\npackage ignored\n",
		"buildrun.go":   "// buildrun\n\npackage main\n",
		"builddir.go":   "// buildrundir\n\npackage ignored\n",
		"errorcheck.go": "// errorcheckandrundir -1\n\npackage ignored\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got := discoverCases(t, testRoot, toolchainEnv{
		GOOS:       runtime.GOOS,
		GOARCH:     runtime.GOARCH,
		CGOEnabled: "1",
	}, []string{"fixedbugs"}, nil, 0, loadDirectiveMode(t, "ci"))

	if len(got) != 3 {
		t.Fatalf("len(discoverCases())=%d, want 3", len(got))
	}
	for _, tc := range got {
		switch tc.Directive {
		case "run", "runoutput", "buildrun":
		default:
			t.Fatalf("unexpected directive in ci mode: %q", tc.Directive)
		}
		if tc.FileName == "race.go" {
			t.Fatalf("ci mode unexpectedly included -race case: %+v", tc)
		}
	}
}

func TestParseDirectiveOptions(t *testing.T) {
	guardTestTimeout(t)
	opts, err := parseDirectiveOptions("runindir", []string{"-gomodversion", "1.23", "-goexperiment", "fieldtrack", "-ldflags", "-strictdups=2", "-w=0", "arg1"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if opts.GoModVersion != "1.23" {
		t.Fatalf("GoModVersion=%q, want 1.23", opts.GoModVersion)
	}
	if !reflect.DeepEqual(opts.ProgramArgs, []string{"arg1"}) {
		t.Fatalf("ProgramArgs=%v, want [arg1]", opts.ProgramArgs)
	}
	if !reflect.DeepEqual(opts.BuildFlags, []string{"-ldflags", "-strictdups=2 -w=0"}) {
		t.Fatalf("BuildFlags=%v", opts.BuildFlags)
	}
	if !reflect.DeepEqual(opts.ExtraEnv, []string{"GOEXPERIMENT=fieldtrack"}) {
		t.Fatalf("ExtraEnv=%v", opts.ExtraEnv)
	}
}

func TestParseCompilerDirectiveOptions(t *testing.T) {
	guardTestTimeout(t)
	opts, err := parseDirectiveOptions("errorcheck", []string{
		"-0", "-lang=go1.17", "-N", "-goexperiment", "fieldtrack",
	}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if opts.WantError {
		t.Fatal("WantError=true, want false after -0")
	}
	if !reflect.DeepEqual(opts.CompilerFlags, []string{"-lang=go1.17", "-N"}) {
		t.Fatalf("CompilerFlags=%v", opts.CompilerFlags)
	}
	if len(opts.BuildFlags) != 0 {
		t.Fatalf("BuildFlags=%v, want none", opts.BuildFlags)
	}
	if !reflect.DeepEqual(opts.ExtraEnv, []string{"GOEXPERIMENT=fieldtrack"}) {
		t.Fatalf("ExtraEnv=%v", opts.ExtraEnv)
	}
}

func TestParseRundirCompilerAndLinkerFlags(t *testing.T) {
	guardTestTimeout(t)
	opts, err := parseDirectiveOptions("rundir", []string{"-N", "-ldflags", "-w", "-strictdups=2"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(opts.CompilerFlags, []string{"-N"}) {
		t.Fatalf("CompilerFlags=%v", opts.CompilerFlags)
	}
	if !reflect.DeepEqual(opts.LinkerFlags, []string{"-w", "-strictdups=2"}) {
		t.Fatalf("LinkerFlags=%v", opts.LinkerFlags)
	}
}

func TestDirectoryBuildFlagsMatchGoFlagShape(t *testing.T) {
	guardTestTimeout(t)
	goFlags, llgoFlags := directoryBuildFlags(directiveOptions{
		CompilerFlags: []string{"-N", "-l=4"},
		LinkerFlags:   []string{"-strictdups=2", "-w=0"},
	})
	want := []string{"-gcflags=-N -l=4", "-ldflags=-strictdups=2 -w=0"}
	if !reflect.DeepEqual(goFlags, want) {
		t.Fatalf("goFlags=%v, want %v", goFlags, want)
	}
	if !reflect.DeepEqual(llgoFlags, want) {
		t.Fatalf("llgoFlags=%v, want %v", llgoFlags, want)
	}
}
