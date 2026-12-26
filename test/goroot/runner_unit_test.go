package goroot

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPrepareCaseWorkspaceUsesRepositoryModulePath(t *testing.T) {
	guardTestTimeout(t)
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/owner/project\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := prepareCaseWorkspace(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ws.cleanup)

	linkPath := filepath.Join(ws.gopath, "src", "example.com", "owner", "project")
	linkInfo, err := os.Stat(linkPath)
	if err != nil {
		t.Fatalf("stat module workspace link: %v", err)
	}
	repoInfo, err := os.Stat(repo)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(linkInfo, repoInfo) {
		t.Fatalf("workspace path %q does not link to repository %q", linkPath, repo)
	}
}

func TestParseDirective(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "case.go")
	if err := os.WriteFile(file, []byte("// run\n\npackage main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	directive, args, ok := parseDirective(file)
	if !ok {
		t.Fatal("expected directive to be found")
	}
	if directive != "run" {
		t.Fatalf("directive=%q, want run", directive)
	}
	if len(args) != 0 {
		t.Fatalf("args=%v, want none", args)
	}
}

func TestParseDirectiveWithArgs(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "case.go")
	if err := os.WriteFile(file, []byte("// errorcheckandrundir -1\n\npackage ignored\n"), 0644); err != nil {
		t.Fatal(err)
	}
	directive, args, ok := parseDirective(file)
	if !ok {
		t.Fatal("expected directive to be found")
	}
	if directive != "errorcheckandrundir" {
		t.Fatalf("directive=%q, want errorcheckandrundir", directive)
	}
	if !reflect.DeepEqual(args, []string{"-1"}) {
		t.Fatalf("args=%v, want [-1]", args)
	}
}

func TestParseDirectiveQuotedArgs(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "case.go")
	src := `// runindir -gomodversion "1.23" -gcflags='all=-N -l'

package ignored
`
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	directive, args, ok := parseDirective(file)
	if !ok {
		t.Fatal("expected directive to be found")
	}
	if directive != "runindir" {
		t.Fatalf("directive=%q, want runindir", directive)
	}
	want := []string{"-gomodversion", "1.23", "-gcflags=all=-N -l"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args=%v, want %v", args, want)
	}
}

func TestReleaseTagsFor(t *testing.T) {
	guardTestTimeout(t)
	got := releaseTagsFor("go1.24.11")
	want := []string{
		"go1.1", "go1.2", "go1.3", "go1.4", "go1.5", "go1.6", "go1.7", "go1.8",
		"go1.9", "go1.10", "go1.11", "go1.12", "go1.13", "go1.14", "go1.15", "go1.16",
		"go1.17", "go1.18", "go1.19", "go1.20", "go1.21", "go1.22", "go1.23", "go1.24",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("releaseTagsFor()=%v, want %v", got, want)
	}
}

func TestWriteStdlibImportCfgIgnoresRepositoryModule(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake go tool uses a shell script")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "pwd.log")
	goTool := filepath.Join(dir, "go")
	envPath := filepath.Join(dir, "env.log")
	script := fmt.Sprintf("#!/bin/sh\npwd > %q\nprintf '%%s' \"$CGO_ENABLED\" > %q\nprintf 'diagnostic from go list\\n' >&2\nprintf 'packagefile runtime=/tmp/runtime.a\\n'\n", logPath, envPath)
	if err := os.WriteFile(goTool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	configPath := writeStdlibImportCfg(t, goTool)
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(config), "packagefile runtime=/tmp/runtime.a\n"; got != want {
		t.Fatalf("import config=%q, want %q", got, want)
	}
	commandDir, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(commandDir)) == wd {
		t.Fatalf("go list std ran inside repository package directory %q", wd)
	}
	configDirInfo, err := os.Stat(filepath.Dir(configPath))
	if err != nil {
		t.Fatal(err)
	}
	commandDirInfo, err := os.Stat(strings.TrimSpace(string(commandDir)))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(configDirInfo, commandDirInfo) {
		t.Fatalf("import config directory %q differs from command directory %q", filepath.Dir(configPath), strings.TrimSpace(string(commandDir)))
	}
	cgoEnabled, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(cgoEnabled); got != "0" {
		t.Fatalf("stdlib export CGO_ENABLED=%q, want 0", got)
	}
}

func TestBaselineEnvironmentsForceLocalToolchain(t *testing.T) {
	t.Setenv("GOTOOLCHAIN", "auto")
	for name, env := range map[string][]string{
		"direct": baselineGoEnv(),
		"runner": runnerEnv("/repo", "/goroot", "/gopath", nil),
	} {
		values := make(map[string]string)
		for _, item := range env {
			key, value, ok := strings.Cut(item, "=")
			if ok {
				values[key] = value
			}
		}
		if got := values["GOTOOLCHAIN"]; got != "local" {
			t.Errorf("%s environment GOTOOLCHAIN=%q, want local", name, got)
		}
	}
}

func TestSplitSourceFiles(t *testing.T) {
	guardTestTimeout(t)
	files, args := splitSourceFiles("index0.go", []string{"./index.go", "arg1", "arg2"})
	if !reflect.DeepEqual(files, []string{"index0.go", "index.go"}) {
		t.Fatalf("files=%v, want [index0.go index.go]", files)
	}
	if !reflect.DeepEqual(args, []string{"arg1", "arg2"}) {
		t.Fatalf("args=%v, want [arg1 arg2]", args)
	}
}

func TestToolchainGoCommand(t *testing.T) {
	guardTestTimeout(t)
	goroot := filepath.Join("toolchains", "go1.26.5")
	for _, tc := range []struct {
		goos string
		name string
	}{
		{goos: "linux", name: "go"},
		{goos: "darwin", name: "go"},
		{goos: "windows", name: "go.exe"},
	} {
		got := toolchainGoCommand(goroot, tc.goos)
		want := filepath.Join(goroot, "bin", tc.name)
		if got != want {
			t.Errorf("toolchainGoCommand(%q, %q) = %q, want %q", goroot, tc.goos, got, want)
		}
	}
}

func TestNeedsExternalCgoBaseline(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	cgoFile := filepath.Join(dir, "cgo.go")
	if err := os.WriteFile(cgoFile, []byte("package main\nimport _ \"runtime/cgo\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	plainFile := filepath.Join(dir, "plain.go")
	if err := os.WriteFile(plainFile, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	invalidFile := filepath.Join(dir, "invalid.go")
	if err := os.WriteFile(invalidFile, []byte("package main\nimport (\"fmt\", \"os\")\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		goos   string
		goarch string
		file   string
		want   bool
	}{
		{name: "windows arm64 cgo", goos: "windows", goarch: "arm64", file: "cgo.go", want: true},
		{name: "windows amd64 cgo", goos: "windows", goarch: "amd64", file: "cgo.go"},
		{name: "linux arm64 cgo", goos: "linux", goarch: "arm64", file: "cgo.go"},
		{name: "windows arm64 plain", goos: "windows", goarch: "arm64", file: "plain.go"},
		{name: "windows arm64 invalid syntax", goos: "windows", goarch: "arm64", file: "invalid.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := needsExternalCgoBaseline(tc.goos, tc.goarch, testCase{
				RelPath:  tc.file,
				Dir:      dir,
				FileName: tc.file,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("needsExternalCgoBaseline() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunSingleFileCaseExcludesUnlistedSiblings(t *testing.T) {
	guardTestTimeout(t)
	disableSystemMemoryLimits(t)
	repoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoRoot, "go.mod"), []byte("module example.com/llgo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "case.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "generator.c"), []byte("this is not valid C\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	llgoTool := fakeToolPath(t.TempDir(), "fake-llgo")
	writeSiblingScanningFakeTool(t, llgoTool)
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if runtime.GOOS == "windows" {
		goTool += ".exe"
	}
	// buildrun exercises the same named-file staging without depending on a
	// GOROOT/test directory, which downloaded toolchain modules may omit.
	tc := testCase{RelPath: "case.go", Dir: srcDir, FileName: "case.go", Directive: "buildrun"}
	opts := directiveOptions{Timeout: 30 * time.Second}
	if err := runSingleFileCase(t, repoRoot, runtime.GOROOT(), goTool, llgoTool, tc, opts, 30*time.Second); err != nil {
		t.Fatal(err)
	}
}

func writeSiblingScanningFakeTool(t *testing.T, path string) {
	t.Helper()
	sourcePath := path + ".go"
	source := `package main

import "os"

func main() {
	if len(os.Args) == 1 {
		return
	}
	if _, err := os.Stat("generator.c"); err == nil {
		os.Exit(21)
	}
	out := ""
	for i := 1; i+1 < len(os.Args); i++ {
		if os.Args[i] == "-o" {
			out = os.Args[i+1]
			break
		}
	}
	if out == "" {
		os.Exit(22)
	}
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(out, data, 0755); err != nil {
		panic(err)
	}
}
`
	if err := os.WriteFile(sourcePath, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", path, sourcePath)
	// The helper is a standalone file. Build it outside the repository module
	// so older target toolchains do not parse the compiler's newer go.mod.
	cmd.Dir = filepath.Dir(sourcePath)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build sibling-scanning fake tool: %v\n%s", err, output)
	}
}

func TestEnsureModuleWorkspace(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	if err := ensureModuleWorkspace(dir, "llgo-goroot-runoutput", "1.14"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	want := "module llgo-goroot-runoutput\ngo 1.14\n"
	if string(data) != want {
		t.Fatalf("go.mod=%q, want %q", data, want)
	}
}

func TestRunOutputCaseGeneratesWithBaselineGoOnly(t *testing.T) {
	guardTestTimeout(t)
	disableSystemMemoryLimits(t)
	dir := t.TempDir()
	repoRoot := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repoRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "go.mod"), []byte("module example.com/llgo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	goroot := filepath.Join(dir, "goroot")
	if err := os.MkdirAll(goroot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goroot, "VERSION"), []byte("go1.24.11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcDir := filepath.Join(dir, "test", "fixedbugs")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "case.go"), []byte("// runoutput\n\npackage main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(dir, "tools.log")
	goTool := fakeToolPath(dir, "fake-go")
	llgoTool := fakeToolPath(dir, "fake-llgo")
	writeRunOutputFakeTool(t, goTool, logPath, true)
	writeRunOutputFakeTool(t, llgoTool, logPath, false)

	tc := testCase{
		RelPath:   "fixedbugs/case.go",
		Dir:       srcDir,
		FileName:  "case.go",
		Directive: "runoutput",
	}
	opts := directiveOptions{Timeout: 30 * time.Second}
	if err := runOutputCase(t, repoRoot, goroot, goTool, llgoTool, tc, opts, 30*time.Second); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(logData)
	if !strings.Contains(log, goTool+" run case.go") {
		t.Fatalf("fake go generator was not run; log:\n%s", log)
	}
	if strings.Contains(log, llgoTool+" run") {
		t.Fatalf("fake llgo should not run the runoutput generator; log:\n%s", log)
	}
	if !strings.Contains(log, goTool+" build -o") || !strings.Contains(log, llgoTool+" build -o") {
		t.Fatalf("generated source was not built by both tools; log:\n%s", log)
	}
}

func fakeToolPath(dir, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name)
}

func disableSystemMemoryLimits(t *testing.T) {
	t.Helper()
	oldMemory := *flagMinMemPct
	oldSwap := *flagMinSwapMiB
	*flagMinMemPct = 0
	*flagMinSwapMiB = 0
	t.Cleanup(func() {
		*flagMinMemPct = oldMemory
		*flagMinSwapMiB = oldSwap
	})
}

func TestToolchainGoModVersion(t *testing.T) {
	guardTestTimeout(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte("go1.24.11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := toolchainGoModVersion(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != "1.24" {
		t.Fatalf("toolchainGoModVersion()=%q, want 1.24", got)
	}
}

func TestStageRundirLayoutRewritesRelativeImports(t *testing.T) {
	guardTestTimeout(t)
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "a.go"), []byte("package a\nconst X = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "b.go"), []byte("package b\nimport \"./a\"\nconst Y = a.X\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main\nimport \"./b\"\nfunc main(){_ = b.Y}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "helper_test.go"), []byte("package main\nfunc helper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "external.go"), []byte("package external\nfunc Missing()\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dstDir := t.TempDir()
	if err := stageRundirLayout(dstDir, srcDir, false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "b", "b.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "\"test/a\"") {
		t.Fatalf("rewritten file=%q, want import test/a", got)
	}
	got, err = os.ReadFile(filepath.Join(dstDir, "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "\"test/b\"") {
		t.Fatalf("rewritten file=%q, want import test/b", got)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "helper_testdir.go")); err != nil {
		t.Fatalf("stage _test.go as ordinary source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "testdir_empty.s")); err != nil {
		t.Fatalf("stage empty assembly source for missing function body: %v", err)
	}
}
