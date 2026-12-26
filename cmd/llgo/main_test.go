package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestCLIVersionEnvCleanAndFlagValidation(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"version"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("version exited %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "llgo version "+llgoVersion) {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	// `llgo env`
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"env"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("env exited %d: %s", code, errBuf.String())
	}
	for _, want := range []string{"GOOS=", "GOARCH=", "GOROOT=", "LLGO_CACHE="} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("llgo env missing %q:\n%s", want, out.String())
		}
	}

	// `llgo env GOOS`
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"env", "GOOS"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("env GOOS exited %d: %s", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) == "" {
		t.Fatalf("expected non-empty GOOS from llgo env GOOS")
	}

	// `llgo clean -cache` on a real LLGo cache directory succeeds.
	cacheDir := filepath.Join(t.TempDir(), "cache-to-clean")
	if _, err := dag.OpenDiskCache(cacheDir, dag.DiskCacheOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "dummy"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"clean", "-cache", "-cache-dir=" + cacheDir}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("clean -cache exited %d: %s", code, errBuf.String())
	}
	if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
		t.Fatalf("expected cacheDir %q to be removed, stat err = %v", cacheDir, err)
	}

	// `llgo clean -cache` must refuse relative, root, and unmarked directories.
	unmarkedDir := filepath.Join(t.TempDir(), "not-a-cache")
	if err := os.MkdirAll(unmarkedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keepFile := filepath.Join(unmarkedDir, "keep.txt")
	if err := os.WriteFile(keepFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	volRoot := filepath.VolumeName(unmarkedDir) + string(filepath.Separator)
	for _, badDir := range []string{".", "/tmp/..", string(filepath.Separator), volRoot, "//", unmarkedDir} {
		out.Reset()
		errBuf.Reset()
		if code := runCLI([]string{"clean", "-cache", "-cache-dir=" + badDir}, nil, &out, &errBuf); code == 0 {
			t.Fatalf("clean -cache -cache-dir=%q unexpectedly succeeded", badDir)
		}
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("unmarked directory file was unexpectedly touched: %v", err)
	}

	// `llgo run` must reject `-o` rather than silently overwriting it.
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"run", "-o", filepath.Join(t.TempDir(), "out"), "."}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("expected llgo run -o rejection with code 2, got %d stderr=%q", code, errBuf.String())
	}

	// Unsupported flags (-cover, -pgo) must fail explicitly, never be silently ignored.
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"build", "-cover", "."}, nil, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "-cover") {
		t.Fatalf("expected -cover rejection, code=%d stderr=%q", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"build", "-pgo=cpu.pprof", "."}, nil, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "-pgo") {
		t.Fatalf("expected -pgo rejection, code=%d stderr=%q", code, errBuf.String())
	}

	// Unknown subcommand.
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"unknown-cmd"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("unknown subcommand exited %d, want 2", code)
	}
}

func TestCLIHelpTopicsAndEdgeCases(t *testing.T) {
	okCases := []struct {
		args      []string
		wantOut   []string
		forbidOut []string
	}{
		{[]string{"help"}, []string{"usage: llgo <command>", "help     show help for a command", `Use "llgo help <command>" for more information.`}, []string{"Stage "}},
		{[]string{"help", "-h"}, []string{"usage: llgo <command>", `Use "llgo help <command>" for more information.`}, nil},
		{[]string{"help", "-help"}, []string{"usage: llgo <command>"}, nil},
		{[]string{"help", "--help"}, []string{"usage: llgo <command>"}, nil},
		{[]string{"help", "build"}, []string{"usage: llgo build [flags] [packages]", "Compile and link Go packages", "  -o string", "  -O2"}, []string{"Stage "}},
		{[]string{"help", "run"}, []string{"usage: llgo run [flags] [package] [arguments...]", "Compile and execute a Go program.", "  -O2"}, []string{"Stage ", "  -o string"}},
		{[]string{"help", "ir"}, []string{"usage: llgo ir [flags] [packages]", "Emit LLVM textual IR for Go packages.", "  -o string"}, []string{"Stage "}},
		{[]string{"help", "clean"}, []string{"usage: llgo clean -cache [-cache-dir dir]", "-cache", "-cache-dir", "without -cache"}, nil},
		{[]string{"help", "help"}, []string{"usage: llgo help [command]", "Show usage information"}, nil},
	}
	for _, tc := range okCases {
		var out, errBuf bytes.Buffer
		if code := runCLI(tc.args, nil, &out, &errBuf); code != 0 || errBuf.Len() != 0 {
			t.Fatalf("%v exited %d stderr=%q, want 0 and empty stderr", tc.args, code, errBuf.String())
		}
		for _, want := range tc.wantOut {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("%v stdout missing %q:\n%s", tc.args, want, out.String())
			}
		}
		for _, forbid := range tc.forbidOut {
			if strings.Contains(out.String(), forbid) {
				t.Fatalf("%v stdout unexpectedly contained %q:\n%s", tc.args, forbid, out.String())
			}
		}
	}

	// Every command registered in cliCommands must have a non-nil runner and
	// working `llgo help <name>` output containing its usage line.
	for _, c := range cliCommands {
		if c.run == nil {
			t.Fatalf("cliCommands[%q] has nil run handler", c.name)
		}
		var out, errBuf bytes.Buffer
		if code := runCLI([]string{"help", c.name}, nil, &out, &errBuf); code != 0 || errBuf.Len() != 0 {
			t.Fatalf("llgo help %s exited %d stderr=%q, want 0 and empty stderr", c.name, code, errBuf.String())
		}
		wantUsage := "usage: " + c.usage
		if !strings.Contains(out.String(), wantUsage) {
			t.Fatalf("llgo help %s stdout missing %q:\n%s", c.name, wantUsage, out.String())
		}
	}

	errCases := []struct {
		args    []string
		wantErr string
	}{
		{[]string{"help", "build", "extra"}, "too many arguments"},
		{[]string{"help", "bogus"}, `unknown help topic "bogus"`},
	}
	for _, tc := range errCases {
		var out, errBuf bytes.Buffer
		if code := runCLI(tc.args, nil, &out, &errBuf); code != 2 || out.Len() != 0 {
			t.Fatalf("%v exited %d stdout=%q, want 2 and empty stdout", tc.args, code, out.String())
		}
		if !strings.Contains(errBuf.String(), tc.wantErr) || !strings.Contains(errBuf.String(), "usage: llgo <command>") {
			t.Fatalf("%v stderr = %q, want %q and usage", tc.args, errBuf.String(), tc.wantErr)
		}
	}
}

func TestCLIBuildRunIRAndTrace(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("native execution skipped under wasm")
	}

	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/clitest\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	src := `package main

var greeting = "hello-cli"

func add(a, b int) int { return a + b }

func main() {
	println(greeting, add(19, 23))
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(modDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// 1. `llgo ir` (runs on all native hosts including Windows without requiring clang)
	var irOut, irErr bytes.Buffer
	if code := runCLI([]string{"ir", "-O2", "-cache-dir=" + cacheDir, "."}, nil, &irOut, &irErr); code != 0 {
		t.Fatalf("llgo ir exited %d: %s", code, irErr.String())
	}
	if !strings.Contains(irOut.String(), `@"main.main"`) {
		t.Fatalf("expected main.main in LLVM IR:\n%s", irOut.String())
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows native PE runtime linking is not yet enabled; llgo ir verified")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not available on PATH")
	}

	// 2. `llgo build -v -debug-trace`
	binPath := filepath.Join(t.TempDir(), "clitest")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	tracePath := filepath.Join(t.TempDir(), "trace.json")
	var buildOut, buildErr bytes.Buffer
	if code := runCLI([]string{
		"build", "-O2", "-v",
		"-cache-dir=" + cacheDir,
		"-debug-trace=" + tracePath,
		"-ldflags=-X main.greeting=override-cli",
		"-o", binPath, ".",
	}, nil, &buildOut, &buildErr); code != 0 {
		t.Fatalf("llgo build exited %d: %s", code, buildErr.String())
	}
	if !strings.Contains(buildErr.String(), "plan_cache_hit=") ||
		!strings.Contains(buildErr.String(), "spec_rewrites=") ||
		!strings.Contains(buildErr.String(), "spec_pruned=") {
		t.Fatalf("expected structured telemetry with -v, got: %q", buildErr.String())
	}

	rawTrace, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var traceDoc struct {
		TraceEvents []map[string]any `json:"traceEvents"`
	}
	if err := json.Unmarshal(rawTrace, &traceDoc); err != nil {
		t.Fatalf("invalid trace JSON: %v\n%s", err, rawTrace)
	}
	if len(traceDoc.TraceEvents) < 4 {
		t.Fatalf("expected >=4 trace events, got %d", len(traceDoc.TraceEvents))
	}

	runOut, err := exec.Command(binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("exec built binary failed: %v\n%s", err, runOut)
	}
	if got := strings.TrimSpace(string(runOut)); got != "override-cli 42" {
		t.Fatalf("built binary output = %q, want %q", got, "override-cli 42")
	}

	// 3. `llgo run`
	var execOut, execErr bytes.Buffer
	if code := runCLI([]string{"run", "-O2", "-cache-dir=" + cacheDir, "."}, nil, &execOut, &execErr); code != 0 {
		t.Fatalf("llgo run exited %d: %s", code, execErr.String())
	}
	if execOut.Len() != 0 {
		t.Fatalf("llgo run stdout = %q, want empty (builtin println writes to stderr)", execOut.String())
	}
	if got := strings.TrimSpace(execErr.String()); got != "hello-cli 42" {
		t.Fatalf("llgo run stderr = %q, want %q", got, "hello-cli 42")
	}
}

func TestCLICrossProcessWarmBuildPersistence(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("native execution skipped under wasm")
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows native PE runtime linking is not yet enabled")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not available on PATH")
	}

	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/warmcli\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(modDir, "dep1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(modDir, "dep2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "dep1", "dep1.go"), []byte("package dep1\n\nfunc Mul(a, b int) int { return a*b + 7 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "dep2", "dep2.go"), []byte("package dep2\n\nimport \"example.com/warmcli/dep1\"\n\nfunc Compute(x int) int { return dep1.Mul(x, 3) + 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeMain := func(rev string) {
		src := "package main\n\nimport \"example.com/warmcli/dep2\"\n\nfunc main() {\n\tprintln(dep2.Compute(" + rev + "))\n}\n"
		if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeMain("1")

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(modDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	binPath := filepath.Join(t.TempDir(), "warmcli")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	runBuildCmd := func() string {
		var out, errBuf bytes.Buffer
		if code := runCLI([]string{"build", "-O2", "-v", "-cache-dir=" + cacheDir, "-o", binPath, "."}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("llgo build exited %d: %s", code, errBuf.String())
		}
		return errBuf.String()
	}

	// 1. Cold build populates on-disk caches.
	coldLog := runBuildCmd()
	if !strings.Contains(coldLog, "plan_cache_hit=false") || !strings.Contains(coldLog, "cgus_rebuilt=3") {
		t.Fatalf("unexpected cold build telemetry: %s", coldLog)
	}

	// 2. Fresh driver instance with no edits: zero Stage 2 / CGU / link work.
	noEditLog := runBuildCmd()
	for _, want := range []string{
		"plan_cache_hit=true",
		"dep_summaries_decoded=0",
		"pkgs_stage2=0",
		"cgus_rebuilt=0",
		"cgus_cache_hit=3",
		"relinked=false",
	} {
		if !strings.Contains(noEditLog, want) {
			t.Fatalf("warm no-edit telemetry missing %q:\n%s", want, noEditLog)
		}
	}

	// 3. Fresh driver instance after entry literal edit (1 -> 10):
	//    PlanCache hit, only entry compiled in Stage 2 & Stage 7, relinks and prints 38.
	writeMain("10")
	editLog := runBuildCmd()
	for _, want := range []string{
		"plan_cache_hit=true",
		"dep_summaries_decoded=0",
		"pkgs_stage2=1",
		"cgus_rebuilt=1",
		"cgus_cache_hit=2",
		"relinked=true",
	} {
		if !strings.Contains(editLog, want) {
			t.Fatalf("warm entry-edit telemetry missing %q:\n%s", want, editLog)
		}
	}
	outBytes, err := exec.Command(binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("exec warm-edited binary failed: %v\n%s", err, outBytes)
	}
	if got := strings.TrimSpace(string(outBytes)); got != "38" {
		t.Fatalf("warm-edited binary output = %q, want %q", got, "38")
	}
}

func TestE2E_CmdLLGO_And_ExecDriver(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("native CLI E2E test requires unix host, got %s", runtime.GOOS)
	}
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	tools, err := toolchain.ResolveNative(toolchain.NativeOptions{Target: spec})
	if err != nil || tools == nil || tools.Clang == "" {
		if _, lookErr := exec.LookPath("clang"); lookErr != nil {
			t.Skipf("native clang toolchain unavailable: %v", err)
		}
	}

	llgoBin := filepath.Join(t.TempDir(), "llgo")
	if runtime.GOOS == "windows" {
		llgoBin += ".exe"
	}
	buildCLI := exec.Command("go", "build", "-o", llgoBin, ".")
	if out, err := buildCLI.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/llgo failed: %v\n%s", err, out)
	}

	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	writeFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(modDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("go.mod", "module example.com/execdemo\n\ngo 1.24\n")
	writeFile("msg/msg.go", "package msg\n\nvar Banner = \"default-banner\"\n")
	writeFile("main.go", `package main

import "example.com/execdemo/msg"

func main() {
	println("execdriver:", msg.Banner)
}
`)

	outBin := filepath.Join(t.TempDir(), "execdemo")
	tracePath := filepath.Join(t.TempDir(), "build-trace.json")

	sess, err := build.NewSession(build.Config{
		Dir:        modDir,
		OutputPath: outBin,
		Target:     spec,
		Driver:     build.ExecDriver(llgoBin),
		OptLevel:   build.OptO2,
		LDFlags:    []string{"-X", "example.com/execdemo/msg.Banner=from-execdriver"},
		CacheDir:   cacheDir,
		DebugTrace: tracePath,
	})
	if err != nil {
		t.Fatalf("build.NewSession: %v", err)
	}
	defer sess.Close()

	res, err := sess.Build(context.Background(), ".")
	if err != nil {
		t.Fatalf("ExecDriver.Build failed: %v", err)
	}
	outBytes, err := exec.Command(res.OutputPath).CombinedOutput()
	if err != nil {
		t.Fatalf("exec ExecDriver binary failed: %v\n%s", err, outBytes)
	}
	if got := strings.TrimSpace(string(outBytes)); got != "execdriver: from-execdriver" {
		t.Fatalf("ExecDriver binary output = %q, want %q", got, "execdriver: from-execdriver")
	}

	rawTrace, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read debug trace: %v", err)
	}
	var traceDoc struct {
		TraceEvents []struct {
			Name string `json:"name"`
		} `json:"traceEvents"`
	}
	if err := json.Unmarshal(rawTrace, &traceDoc); err != nil {
		t.Fatalf("parse debug trace JSON: %v\n%s", err, rawTrace)
	}
	seenStages := make(map[string]bool)
	for _, ev := range traceDoc.TraceEvents {
		seenStages[ev.Name] = true
	}
	for _, req := range []string{"load", "ipa", "link", "build"} {
		if !seenStages[req] {
			t.Fatalf("debug trace missing required span %q (saw %v)", req, seenStages)
		}
	}

	runCmd := exec.Command(llgoBin, "run", "-O2", "-v", "-cache-dir="+cacheDir, ".")
	runCmd.Dir = modDir
	var runStdout, runStderr bytes.Buffer
	runCmd.Stdout = &runStdout
	runCmd.Stderr = &runStderr
	if err := runCmd.Run(); err != nil {
		t.Fatalf("llgo run failed: %v\nstdout:\n%s\nstderr:\n%s", err, runStdout.String(), runStderr.String())
	}
	if gotRun := strings.TrimSpace(runStdout.String()); gotRun != "" {
		t.Fatalf("llgo run stdout = %q, want empty", gotRun)
	}
	if !strings.Contains(runStderr.String(), "execdriver: default-banner") {
		t.Fatalf("llgo run stderr missing program output: %q", runStderr.String())
	}
	if !strings.Contains(runStderr.String(), "plan_cache_hit=") {
		t.Fatalf("llgo run -v stderr missing telemetry: %q", runStderr.String())
	}
}

func TestCLIVersionFormatting(t *testing.T) {
	origVer, origCommit, origBuilt := llgoVersion, llgoCommit, llgoBuildTime
	t.Cleanup(func() {
		llgoVersion, llgoCommit, llgoBuildTime = origVer, origCommit, origBuilt
	})

	plat := runtime.GOOS + "/" + runtime.GOARCH

	// Default dev build keeps the exact format without commit/built fields.
	llgoVersion, llgoCommit, llgoBuildTime = "dev", "", ""
	if got, want := formatVersion("20.1.0"), "llgo version dev ("+plat+", clang=20.1.0)"; got != want {
		t.Fatalf("dev formatVersion = %q, want %q", got, want)
	}

	// Empty version falls back to dev.
	llgoVersion, llgoCommit, llgoBuildTime = "   ", "", ""
	if got, want := formatVersion("none"), "llgo version dev ("+plat+", clang=none)"; got != want {
		t.Fatalf("empty formatVersion = %q, want %q", got, want)
	}

	// Release build with commit and build time.
	llgoVersion, llgoCommit, llgoBuildTime = "v0.1.0", "abc1234", "2026-12-25T00:00:00Z"
	wantFull := "llgo version v0.1.0 (" + plat + ", commit=abc1234, built=2026-12-25T00:00:00Z, clang=20.1.0)"
	if got := formatVersion("20.1.0"); got != wantFull {
		t.Fatalf("release formatVersion = %q, want %q", got, wantFull)
	}

	// Optional fields are omitted cleanly when empty.
	llgoCommit, llgoBuildTime = "abc1234", ""
	if got, want := formatVersion("none"), "llgo version v0.1.0 ("+plat+", commit=abc1234, clang=none)"; got != want {
		t.Fatalf("commit-only formatVersion = %q, want %q", got, want)
	}
	llgoCommit, llgoBuildTime = "", "2026-12-25T00:00:00Z"
	if got, want := formatVersion("none"), "llgo version v0.1.0 ("+plat+", built=2026-12-25T00:00:00Z, clang=none)"; got != want {
		t.Fatalf("built-only formatVersion = %q, want %q", got, want)
	}

	// Exercise `runCLI(["version"])` with release ldflags metadata set.
	llgoVersion, llgoCommit, llgoBuildTime = "v0.2.0", "deadbeef", "2026-12-25T01:02:03Z"
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"version"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("version exited %d: %s", code, errBuf.String())
	}
	for _, want := range []string{"llgo version v0.2.0 (", "commit=deadbeef", "built=2026-12-25T01:02:03Z", "clang="} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("version output %q missing %q", out.String(), want)
		}
	}
}

func TestCLIEnvLLGORootDiscovery(t *testing.T) {
	origExe := executablePath
	t.Cleanup(func() {
		executablePath = origExe
	})

	writeTargetsMarker := func(root string) {
		t.Helper()
		dir := filepath.Join(root, "targets")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "wasi.json"), []byte(`{"goos":"wasip1","goarch":"wasm"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runEnvRoot := func() string {
		t.Helper()
		var out, errBuf bytes.Buffer
		if code := runCLI([]string{"env", "LLGO_ROOT"}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("llgo env LLGO_ROOT exited %d: %s", code, errBuf.String())
		}
		return strings.TrimSpace(out.String())
	}

	// 1. Valid explicit LLGO_ROOT env var wins over executable and cwd.
	t.Run("env_override", func(t *testing.T) {
		customRoot := filepath.Join(t.TempDir(), "custom-llgo-root")
		writeTargetsMarker(customRoot)
		t.Setenv("LLGO_ROOT", customRoot)
		executablePath = func() (string, error) { return "/nonexistent/bin/llgo", nil }
		if got := runEnvRoot(); got != customRoot {
			t.Fatalf("LLGO_ROOT = %q, want %q", got, customRoot)
		}
		var out, errBuf bytes.Buffer
		if code := runCLI([]string{"env"}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("llgo env exited %d: %s", code, errBuf.String())
		}
		wantLine := "LLGO_ROOT=" + `"` + strings.ReplaceAll(customRoot, `\`, `\\`) + `"`
		if !strings.Contains(out.String(), wantLine) {
			t.Fatalf("llgo env output missing %s:\n%s", wantLine, out.String())
		}
	})

	// 1b. Invalid LLGO_ROOT env var (empty dir or targets/wasi.json directory) is ignored
	//     consistently by both `llgo env LLGO_ROOT` and `target.ResolveLLGORootWith`.
	t.Run("invalid_env_ignored", func(t *testing.T) {
		t.Chdir(t.TempDir())
		installRoot := filepath.Join(t.TempDir(), "llgo-fallback")
		writeTargetsMarker(installRoot)
		binPath := filepath.Join(installRoot, "bin", "llgo")
		if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binPath, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		executablePath = func() (string, error) { return binPath, nil }

		badDirMarker := t.TempDir()
		if err := os.MkdirAll(filepath.Join(badDirMarker, "targets", "wasi.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{t.TempDir(), badDirMarker} {
			t.Setenv("LLGO_ROOT", bad)
			if got := runEnvRoot(); got != installRoot {
				t.Fatalf("llgo env LLGO_ROOT with invalid %q = %q, want %q", bad, got, installRoot)
			}
			if got := target.ResolveLLGORootWith(executablePath); got != installRoot {
				t.Fatalf("target.ResolveLLGORootWith with invalid %q = %q, want %q", bad, got, installRoot)
			}
		}
	})

	// 2. Direct install layout (<root>/bin/llgo + <root>/targets/wasi.json) from unrelated cwd.
	t.Run("executable_parent", func(t *testing.T) {
		t.Setenv("LLGO_ROOT", "")
		t.Chdir(t.TempDir())
		installRoot := filepath.Join(t.TempDir(), "llgo-install")
		writeTargetsMarker(installRoot)
		binPath := filepath.Join(installRoot, "bin", "llgo")
		if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binPath, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		executablePath = func() (string, error) { return binPath, nil }
		if got := runEnvRoot(); got != installRoot {
			t.Fatalf("LLGO_ROOT = %q, want %q", got, installRoot)
		}
	})

	// 3. Adjacent layout (<root>/llgo + <root>/targets/wasi.json).
	t.Run("executable_same_dir", func(t *testing.T) {
		t.Setenv("LLGO_ROOT", "")
		t.Chdir(t.TempDir())
		installRoot := filepath.Join(t.TempDir(), "llgo-flat")
		writeTargetsMarker(installRoot)
		binPath := filepath.Join(installRoot, "llgo")
		if err := os.WriteFile(binPath, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		executablePath = func() (string, error) { return binPath, nil }
		if got := runEnvRoot(); got != installRoot {
			t.Fatalf("LLGO_ROOT = %q, want %q", got, installRoot)
		}
	})

	// 4. Symlinked install.sh and DEB/RPM layouts.
	t.Run("symlinked_executable", func(t *testing.T) {
		t.Setenv("LLGO_ROOT", "")
		t.Chdir(t.TempDir())
		base := t.TempDir()
		verRoot := filepath.Join(base, "versions", "0.1.0", "darwin-arm64")
		writeTargetsMarker(verRoot)
		realBin := filepath.Join(verRoot, "bin", "llgo")
		if err := os.MkdirAll(filepath.Dir(realBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(realBin, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("versions", "0.1.0", "darwin-arm64"), filepath.Join(base, "current")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink creation unavailable on Windows: %v", err)
			}
			t.Fatal(err)
		}
		linkBin := filepath.Join(base, "bin", "llgo")
		if err := os.MkdirAll(filepath.Dir(linkBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..", "current", "bin", "llgo"), linkBin); err != nil {
			t.Fatal(err)
		}
		wantRoot, err := filepath.EvalSymlinks(verRoot)
		if err != nil {
			t.Fatal(err)
		}
		executablePath = func() (string, error) { return linkBin, nil }
		if got := runEnvRoot(); got != wantRoot {
			t.Fatalf("symlinked LLGO_ROOT = %q, want %q", got, wantRoot)
		}
	})

	// 5. CWD upward walk fallback (repo checkout).
	t.Run("cwd_fallback", func(t *testing.T) {
		t.Setenv("LLGO_ROOT", "")
		repoRoot := filepath.Join(t.TempDir(), "repo")
		writeTargetsMarker(repoRoot)
		nested := filepath.Join(repoRoot, "a", "b", "c")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Chdir(nested)
		executablePath = func() (string, error) { return filepath.Join(t.TempDir(), "llgo"), nil }
		wantRoot, err := filepath.EvalSymlinks(repoRoot)
		if err != nil {
			wantRoot = repoRoot
		}
		got := runEnvRoot()
		gotResolved, err := filepath.EvalSymlinks(got)
		if err != nil {
			gotResolved = got
		}
		if gotResolved != wantRoot {
			t.Fatalf("cwd fallback LLGO_ROOT = %q (resolved %q), want %q", got, gotResolved, wantRoot)
		}
	})

	// 6. No root anywhere returns empty string.
	t.Run("not_found", func(t *testing.T) {
		t.Setenv("LLGO_ROOT", "")
		t.Chdir(t.TempDir())
		executablePath = func() (string, error) { return "", os.ErrNotExist }
		if got := runEnvRoot(); got != "" {
			t.Fatalf("not-found LLGO_ROOT = %q, want empty", got)
		}
	})
}

func TestCLITrimPathFlagWiring(t *testing.T) {
	var fl cliFlags
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fl.bind(fs)
	if err := fs.Parse([]string{"-trimpath", "-O2"}); err != nil {
		t.Fatalf("parse -trimpath: %v", err)
	}
	cfg, err := fl.toBuildConfig(t.TempDir())
	if err != nil {
		t.Fatalf("toBuildConfig: %v", err)
	}
	if !cfg.TrimPath || cfg.OptLevel != build.OptO2 {
		t.Fatalf("unexpected build config: TrimPath=%v OptLevel=%v", cfg.TrimPath, cfg.OptLevel)
	}
}
