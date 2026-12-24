package main

import (
	"bytes"
	"context"
	"encoding/json"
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

	// `llgo help` and `llgo help ir` must not leak internal compiler stage names.
	for _, helpArgs := range [][]string{{"help"}, {"help", "ir"}} {
		out.Reset()
		errBuf.Reset()
		if code := runCLI(helpArgs, nil, &out, &errBuf); code != 0 {
			t.Fatalf("%v exited %d: %s", helpArgs, code, errBuf.String())
		}
		if strings.Contains(out.String(), "Stage ") {
			t.Fatalf("%v leaked internal stage wording:\n%s", helpArgs, out.String())
		}
		if !strings.Contains(out.String(), "LLVM textual IR") {
			t.Fatalf("%v missing LLVM textual IR description:\n%s", helpArgs, out.String())
		}
	}

	// Unknown subcommand.
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"unknown-cmd"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("unknown subcommand exited %d, want 2", code)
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
