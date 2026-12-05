package goroot

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"
	"golang.org/x/mod/modfile"
)

var (
	flagGOROOT        = flag.String("goroot", os.Getenv("LLGO_GOROOT"), "Go toolchain root whose GOROOT/test sources should be used")
	flagGoCmd         = flag.String("go", os.Getenv("LLGO_GO"), "go binary used as baseline (default: <goroot>/bin/go)")
	flagLLGO          = flag.String("llgo", os.Getenv("LLGO_TEST_LLGO"), "llgo binary used for comparisons (default: build from current checkout)")
	flagWasmProfile   = flag.String("wasm-profile", "", "target profile for host-driven wasm execution: J32-GoJS, J32-Emscripten, J64-Emscripten, or W32-WASI")
	flagDirs          = flag.String("dirs", strings.Join(defaultGoRootTestDirs, ","), "comma-separated GOROOT/test subdirectories to scan")
	flagCase          = flag.String("case", os.Getenv("LLGO_GOROOT_CASE"), "regexp selecting cases by relative path")
	flagLimit         = flag.Int("limit", 0, "maximum number of matching cases to run")
	flagShardI        = flag.Int("shard-index", 0, "0-based shard index used to partition matching cases")
	flagShardN        = flag.Int("shard-total", 1, "number of shards used to partition matching cases")
	flagKeep          = flag.Bool("keepwork", false, "keep temporary work directories for debugging")
	flagDirMode       = flag.String("directive-mode", "legacy", "case discovery mode: legacy, ci, runlike, or coverage")
	flagDirective     = flag.String("directives", "", "comma-separated directive filter within the selected mode")
	flagXFail         = flag.String("xfail", filepath.Join("test", "goroot", "xfail.yaml"), "xfail configuration path relative to repo root")
	flagNotApplicable = flag.String("not-applicable", filepath.Join("test", "goroot", "notapplicable.yaml"), "not-applicable configuration path relative to repo root")
	flagBuildTO       = flag.Duration("build-timeout", 3*time.Minute, "timeout for each go/llgo build step; 0 disables the timeout")
	flagRunTO         = flag.Duration("run-timeout", time.Minute, "timeout for the compiled program run step; 0 disables the timeout")
	flagSlowBld       = flag.Duration("slow-build", 10*time.Second, "log build steps that exceed this duration; 0 disables slow-build logging")
	flagSlowRun       = flag.Duration("slow-run", 5*time.Second, "log run steps that exceed this duration; 0 disables slow-run logging")
	flagProgress      = flag.Duration("progress", 0, "log current GOROOT case progress at this interval; 0 disables progress logging")
	flagListCases     = flag.Bool("list-cases", false, "list selected case counts without building or running llgo")
	flagListPaths     = flag.Bool("list-case-paths", false, "list selected directive and case paths without building or running llgo")
	flagMaxRSSMiB     = flag.Int64("max-rss-mib", 4096, "maximum RSS in MiB for each spawned process group; 0 disables the limit")
	flagRSSWarnMiB    = flag.Int64("rss-warn-mib", 1024, "log commands whose observed peak process-group RSS reaches this value; 0 disables warnings")
	flagRSSPoll       = flag.Duration("rss-poll", 100*time.Millisecond, "process-group RSS sampling interval")
	flagMinMemPct     = flag.Int("min-memory-free-percent", 15, "minimum system-wide free memory percentage required to start and continue a command; 0 disables the check")
	flagMinSwapMiB    = flag.Int64("min-swap-free-mib", 512, "minimum free swap in MiB required to start and continue a command; 0 disables the check")
	flagMemPoll       = flag.Duration("memory-pressure-poll", time.Second, "system memory pressure sampling interval")
)

var defaultGoRootTestDirs = []string{
	".",
	"ken",
	"chan",
	"interface",
	"internal/runtime/sys",
	"syntax",
	"dwarf",
	"fixedbugs",
	"codegen",
	"abi",
	"typeparam",
	"typeparam/mdempsky",
	"arenas",
}

type toolchainEnv struct {
	GOOS        string
	GOARCH      string
	GOVERSION   string
	CGOEnabled  string `json:"CGO_ENABLED"`
	ReleaseTags []string
}

type testCase struct {
	RelPath      string
	Dir          string
	FileName     string
	Directive    string
	DirectiveArg []string
}

type caseResult string

const (
	caseResultPass              caseResult = "pass"
	caseResultExpectedFail      caseResult = "expected-fail"
	caseResultUnexpectedFail    caseResult = "unexpected-fail"
	caseResultUnexpectedPass    caseResult = "unexpected-pass"
	caseResultFlakyPass         caseResult = "flaky-pass"
	caseResultFlakyFail         caseResult = "flaky-fail"
	caseResultNotApplicable     caseResult = "not-applicable"
	caseResultHostSkip          caseResult = "host-skip"
	caseResultResourceFail      caseResult = "resource-fail"
	caseResultConfigurationFail caseResult = "configuration-fail"
)

const caseResultPrefix = "GOROOT_CASE_RESULT"

type xfailConfig struct {
	Entries   []xfailEntry   `yaml:"xfails"`
	Flakes    []xfailEntry   `yaml:"flakes"`
	HostSkips []xfailEntry   `yaml:"host_skips"`
	Timeouts  []timeoutEntry `yaml:"timeouts"`
}

type notApplicableConfig struct {
	Entries []xfailEntry `yaml:"not_applicable"`
}

type xfailEntry struct {
	Version   string `yaml:"version"`
	Platform  string `yaml:"platform"`
	Directive string `yaml:"directive"`
	Case      string `yaml:"case"`
	Reason    string `yaml:"reason"`
}

type timeoutEntry struct {
	Version   string `yaml:"version"`
	Platform  string `yaml:"platform"`
	Directive string `yaml:"directive"`
	Case      string `yaml:"case"`
	Timeout   string `yaml:"timeout"`
	Reason    string `yaml:"reason"`
}

type directiveMode struct {
	Name         string
	Directives   map[string]bool
	AllowRunArgs bool
	Recursive    bool
}

func (m directiveMode) allows(directive string, args []string) bool {
	if !m.Directives[directive] {
		return false
	}
	if directive == "run" && len(args) != 0 && !m.AllowRunArgs {
		return false
	}
	if m.Name == "ci" {
		for _, arg := range args {
			if arg == "-race" {
				return false
			}
		}
	}
	return true
}

type directiveOptions struct {
	BuildFlags     []string
	CompilerFlags  []string
	LinkerFlags    []string
	ProgramArgs    []string
	ExtraEnv       []string
	GoModVersion   string
	SingleFilePkgs bool
	WantError      bool
	Timeout        time.Duration
}

type caseMetrics struct {
	goBuild   time.Duration
	llgoBuild time.Duration
	goRun     time.Duration
	llgoRun   time.Duration
}

type caseWorkspace struct {
	rootDir string
	workDir string
	gopath  string
	cleanup func()
}

type gorootProgress struct {
	mu         sync.Mutex
	total      int
	current    int
	casePath   string
	caseStart  time.Time
	suiteStart time.Time
	done       bool
}

func startGorootProgress(total int, interval time.Duration) (*gorootProgress, func()) {
	progress := &gorootProgress{
		total:      total,
		suiteStart: time.Now(),
	}
	if interval <= 0 {
		return progress, func() {}
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				progress.Log()
			case <-stopCh:
				return
			}
		}
	}()
	return progress, func() {
		close(stopCh)
		<-doneCh
	}
}

func (p *gorootProgress) StartCase(index int, casePath string) {
	p.mu.Lock()
	p.current = index
	p.casePath = casePath
	p.caseStart = time.Now()
	p.done = false
	p.mu.Unlock()
	fmt.Fprintf(os.Stderr, "goroot case START %d/%d: %s\n", index, p.total, casePath)
}

func (p *gorootProgress) FinishCase(casePath string) {
	p.mu.Lock()
	if p.casePath != casePath {
		p.mu.Unlock()
		return
	}
	elapsed := time.Since(p.caseStart)
	current := p.current
	total := p.total
	p.casePath = ""
	p.caseStart = time.Time{}
	p.done = current >= total
	p.mu.Unlock()

	fmt.Fprintf(os.Stderr, "goroot case END %d/%d: %s (%s)\n", current, total, casePath, elapsed.Round(time.Millisecond))
}

func (p *gorootProgress) Log() {
	p.mu.Lock()
	current := p.current
	total := p.total
	casePath := p.casePath
	caseElapsed := time.Since(p.caseStart)
	totalElapsed := time.Since(p.suiteStart)
	done := p.done
	p.mu.Unlock()

	if done {
		return
	}
	if casePath == "" {
		fmt.Fprintf(os.Stderr, "goroot runner progress: waiting for next case after %s\n", totalElapsed.Round(time.Second))
		return
	}
	fmt.Fprintf(os.Stderr, "goroot runner progress: case %d/%d running for %s, total %s: %s\n", current, total, caseElapsed.Round(time.Second), totalElapsed.Round(time.Second), casePath)
}

func TestGoRootRunCases(t *testing.T) {
	if *flagGOROOT == "" {
		t.Skip("set -goroot or LLGO_GOROOT to run external GOROOT/test cases")
	}

	repoRoot := repoRoot(t)
	goroot, err := filepath.Abs(*flagGOROOT)
	if err != nil {
		t.Fatalf("resolve goroot: %v", err)
	}
	goCmd := *flagGoCmd
	if goCmd == "" {
		goCmd = toolchainGoCommand(goroot, runtime.GOOS)
	}
	if _, err := os.Stat(goCmd); err != nil {
		t.Fatalf("stat go command %q: %v", goCmd, err)
	}

	envInfo := loadToolchainEnv(t, goCmd)
	wasmProfile, wasmTarget, err := selectGOROOTWasmProfile(*flagWasmProfile)
	if err != nil {
		t.Fatal(err)
	}
	if wasmTarget {
		envInfo.GOOS = wasmProfile.goos
		envInfo.GOARCH = "wasm"
		envInfo.CGOEnabled = "0"
	}
	targetPlatform := expectationPlatform(envInfo.GOOS, envInfo.GOARCH, os.Getenv("LLGO_WINDOWS_ABI"))
	if wasmTarget {
		targetPlatform = *flagWasmProfile
	}
	hostPlatform := expectationPlatform(runtime.GOOS, runtime.GOARCH, os.Getenv("LLGO_WINDOWS_ABI"))
	testRoot := filepath.Join(goroot, "test")
	info, err := os.Stat(testRoot)
	if err != nil {
		t.Fatalf("stat GOROOT/test root %q: %v", testRoot, err)
	}
	if !info.IsDir() {
		t.Fatalf("GOROOT/test root %q is not a directory", testRoot)
	}

	xfails := loadXFailConfig(t, repoRoot, *flagXFail)
	notApplicable := loadNotApplicableConfig(t, repoRoot, *flagNotApplicable)
	caseFilter := compileCaseFilter(t, *flagCase)
	mode := loadDirectiveMode(t, *flagDirMode)
	mode = filterDirectiveMode(t, mode, *flagDirective)
	cases := discoverCases(t, testRoot, envInfo, parseDirs(*flagDirs), caseFilter, *flagLimit, mode)
	if len(cases) == 0 {
		t.Fatalf("no matching cases found under %s for directive mode %q", testRoot, mode.Name)
	}
	cases = shardCases(t, cases, *flagShardI, *flagShardN)
	if len(cases) == 0 {
		t.Skipf("no matching cases selected for shard %d/%d", *flagShardI, *flagShardN)
	}
	if *flagListCases || *flagListPaths {
		counts := make(map[string]int)
		for _, tc := range cases {
			counts[tc.Directive]++
		}
		directives := make([]string, 0, len(counts))
		for directive := range counts {
			directives = append(directives, directive)
		}
		sort.Strings(directives)
		fmt.Printf("total=%d\n", len(cases))
		for _, directive := range directives {
			fmt.Printf("%s=%d\n", directive, counts[directive])
		}
		if *flagListPaths {
			for _, tc := range cases {
				fmt.Printf("%s\t%s\n", tc.Directive, tc.RelPath)
			}
		}
		return
	}
	t.Setenv("STDLIB_IMPORTCFG", writeStdlibImportCfg(t, goCmd))

	llgoBin := *flagLLGO
	if llgoBin == "" {
		llgoBin = buildLLGOBinary(t, repoRoot, goCmd)
	}

	fmt.Fprintf(os.Stderr, "goroot=%s goversion=%s platform=%s wasm_profile=%s shard=%d/%d cases=%d directive_mode=%s\n", goroot, envInfo.GOVERSION, targetPlatform, *flagWasmProfile, *flagShardI, *flagShardN, len(cases), mode.Name)
	progress, stopProgress := startGorootProgress(len(cases), *flagProgress)
	defer stopProgress()
	for i, tc := range cases {
		tc := tc
		t.Run(tc.RelPath, func(t *testing.T) {
			progress.StartCase(i+1, tc.RelPath)
			defer progress.FinishCase(tc.RelPath)
			match, reason := xfails.Match(envInfo.GOVERSION, targetPlatform, tc)
			flaky, flakyReason := xfails.MatchFlaky(envInfo.GOVERSION, targetPlatform, tc)
			notApply, notApplyReason := notApplicable.Match(envInfo.GOVERSION, targetPlatform, tc)
			if match && notApply {
				writeCaseResult(os.Stdout, tc, caseResultConfigurationFail)
				t.Fatalf("case matches both xfail and not-applicable expectations: xfail=%s; not applicable=%s", reason, notApplyReason)
			}
			if notApply {
				writeCaseResult(os.Stdout, tc, caseResultNotApplicable)
				t.Skipf("skipping not-applicable case: %s", notApplyReason)
			}
			if reason := targetLayoutSkip(targetPlatform, tc); reason != "" {
				writeCaseResult(os.Stdout, tc, caseResultHostSkip)
				t.Skipf("skipping target-layout-limited case: %s", reason)
			}
			if match, reason := xfails.MatchHostSkip(envInfo.GOVERSION, hostPlatform, tc); match {
				writeCaseResult(os.Stdout, tc, caseResultHostSkip)
				t.Skipf("skipping host-unsafe case: %s", reason)
			}
			if reason := hostedThreadResourceSkip(hostPlatform, targetPlatform, os.Getenv("RUNNER_ENVIRONMENT"), tc); reason != "" {
				writeCaseResult(os.Stdout, tc, caseResultHostSkip)
				t.Skipf("skipping host-resource-limited case: %s", reason)
			}
			runTimeout := *flagRunTO
			if timeout, reason, ok := xfails.MatchTimeout(envInfo.GOVERSION, targetPlatform, tc); ok {
				runTimeout = timeout
				t.Logf("using timeout override %s: %s", timeout, reason)
			}
			buildTimeout := effectiveBuildTimeout(*flagBuildTO, runTimeout)
			err := runCase(t, repoRoot, goroot, goCmd, llgoBin, tc, buildTimeout, runTimeout)
			var resourceErr *resourceLimitError
			if errors.As(err, &resourceErr) {
				writeCaseResult(os.Stdout, tc, caseResultResourceFail)
				t.Fatalf("resource guard stopped case: %v", err)
			}
			writeCaseResult(os.Stdout, tc, classifyCaseResult(err, match, flaky))
			switch {
			case err == nil && match:
				t.Logf("xfail case passed: %s", reason)
			case err == nil && flaky:
				t.Logf("flaky case passed: %s", flakyReason)
			case err != nil && match:
				// Keep the underlying diagnostic visible: an xfail can become a
				// different failure when a toolchain or host environment changes.
				t.Logf("expected failure: %s\n%.4096s", reason, err)
			case err != nil && flaky:
				t.Logf("known flaky failure: %s\n%.4096s", flakyReason, err)
			case err != nil:
				t.Fatal(err)
			}
		})
	}
}

func targetLayoutSkip(targetPlatform string, tc testCase) string {
	if targetPlatform == "darwin/amd64" && tc.Directive == "run" && tc.RelPath == "nilptr.go" {
		return "nilptr.go requires dummy below 256 MiB, but LLD's 64-bit Mach-O image starts at 4 GiB; TestNilArrayPointerSlicesPanic and TestNilGlobalPointerLoadsPanic cover the nil semantics without that layout precondition"
	}
	return ""
}

func hostedThreadResourceSkip(hostPlatform, targetPlatform, runnerEnvironment string, tc testCase) string {
	// xfail.yaml host_skips cannot express the runner environment or host/target pairing.
	if runnerEnvironment != "github-hosted" || tc.Directive != "run" || tc.RelPath != "gcgort.go" {
		return ""
	}
	if targetPlatform == "W32-WASI" && (hostPlatform == "linux/amd64" || hostPlatform == "linux/arm64") {
		return "gcgort.go can exhaust hosted Linux/Wasmer threads with LLGo's 1:1 WASI backend; bounded coverage: TestGCConcurrentTypedMutation"
	}
	if targetPlatform != hostPlatform || (hostPlatform != "darwin/arm64" && hostPlatform != "darwin/amd64") {
		return ""
	}
	// The original source stays unchanged. Its nested goroutines can exceed
	// hosted macOS's 2048-thread process limit with the native 1:1 backend.
	// TestGCConcurrentTypedMutation retains GC coverage with fixed workers.
	return "gcgort.go can exceed the hosted macOS process thread limit with LLGo's 1:1 backend; bounded coverage: TestGCConcurrentTypedMutation"
}

func classifyCaseResult(err error, xfail, flaky bool) caseResult {
	switch {
	case err == nil && xfail:
		return caseResultUnexpectedPass
	case err == nil && flaky:
		return caseResultFlakyPass
	case err == nil:
		return caseResultPass
	case xfail:
		return caseResultExpectedFail
	case flaky:
		return caseResultFlakyFail
	default:
		return caseResultUnexpectedFail
	}
}

func writeCaseResult(w io.Writer, tc testCase, result caseResult) {
	fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", caseResultPrefix, tc.RelPath, tc.Directive, result)
}

func toolchainGoCommand(goroot, goos string) string {
	name := "go"
	if goos == "windows" {
		name += ".exe"
	}
	return filepath.Join(goroot, "bin", name)
}

func writeStdlibImportCfg(t *testing.T, goCmd string) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(goCmd, "list", "-export", "-f", "{{if .Export}}packagefile {{.ImportPath}}={{.Export}}{{end}}", "std")
	cmd.Dir = dir
	cmd.Env = upsertEnv(baselineGoEnv(), "CGO_ENABLED=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("list stdlib exports with %s: %v\n%s", goCmd, err, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Logf("list stdlib exports with %s wrote to stderr:\n%s", goCmd, stderr.String())
	}
	filePath := filepath.Join(dir, "stdlib-importcfg")
	if err := os.WriteFile(filePath, stdout.Bytes(), 0o644); err != nil {
		t.Fatalf("write stdlib importcfg: %v", err)
	}
	return filePath
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root, err := filepath.Abs(filepath.Join(wd, "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

func loadToolchainEnv(t *testing.T, goCmd string) toolchainEnv {
	t.Helper()
	cmd := exec.Command(goCmd, "env", "-json", "GOOS", "GOARCH", "GOVERSION", "CGO_ENABLED")
	cmd.Env = baselineGoEnv()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s env failed: %v\nstdout:\n%s\nstderr:\n%s", goCmd, err, stdout.Bytes(), stderr.Bytes())
	}
	var info toolchainEnv
	if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
		t.Fatalf("decode %s env output: %v\nstdout:\n%s\nstderr:\n%s", goCmd, err, stdout.Bytes(), stderr.Bytes())
	}
	info.ReleaseTags = releaseTagsFor(info.GOVERSION)
	return info
}

func buildLLGOBinary(t *testing.T, repoRoot, goCmd string) string {
	t.Helper()
	start := time.Now()
	outDir := t.TempDir()
	outPath := filepath.Join(outDir, "llgo")
	if runtime.GOOS == "windows" {
		outPath += ".exe"
	}
	fmt.Fprintf(os.Stderr, "building llgo test binary: %s build -tags=dev -o %s ./cmd/llgo\n", goCmd, outPath)
	cmd := exec.Command(goCmd, "build", "-tags=dev", "-o", outPath, "./cmd/llgo")
	cmd.Dir = repoRoot
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("build llgo failed: %v\n%s", err, out.Bytes())
	}
	fmt.Fprintf(os.Stderr, "built llgo test binary in %s: %s\n", time.Since(start).Round(time.Millisecond), outPath)
	return outPath
}

func loadXFailConfig(t *testing.T, repoRoot, relPath string) xfailConfig {
	t.Helper()
	var cfg xfailConfig
	loadExpectationConfig(t, repoRoot, relPath, &cfg)
	return cfg
}

func loadNotApplicableConfig(t *testing.T, repoRoot, relPath string) notApplicableConfig {
	t.Helper()
	var cfg notApplicableConfig
	loadExpectationConfig(t, repoRoot, relPath, &cfg)
	return cfg
}

func loadExpectationConfig(t *testing.T, repoRoot, relPath string, cfg any) {
	t.Helper()
	path := relPath
	if !filepath.IsAbs(path) {
		path = filepath.Join(repoRoot, relPath)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatalf("read expectation file %q: %v", path, err)
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		t.Fatalf("parse expectation file %q: %v", path, err)
	}
}

func compileCaseFilter(t *testing.T, expr string) *regexp.Regexp {
	t.Helper()
	if expr == "" {
		return nil
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		t.Fatalf("compile case regexp %q: %v", expr, err)
	}
	return re
}

func parseDirs(csv string) []string {
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

func loadDirectiveMode(t *testing.T, name string) directiveMode {
	t.Helper()
	switch name {
	case "legacy":
		return directiveMode{
			Name: "legacy",
			Directives: map[string]bool{
				"run": true,
			},
			AllowRunArgs: false,
		}
	case "ci":
		return directiveMode{
			Name: "ci",
			Directives: map[string]bool{
				"run":       true,
				"runoutput": true,
				"buildrun":  true,
			},
			AllowRunArgs: true,
		}
	case "runlike":
		return directiveMode{
			Name: "runlike",
			Directives: map[string]bool{
				"run":         true,
				"runoutput":   true,
				"rundir":      true,
				"runindir":    true,
				"buildrun":    true,
				"buildrundir": true,
			},
			AllowRunArgs: true,
		}
	case "coverage":
		return directiveMode{
			Name: "coverage",
			Directives: map[string]bool{
				"compile":             true,
				"errorcheck":          true,
				"errorcheckandrundir": true,
				"run":                 true,
				"runoutput":           true,
				"rundir":              true,
				"runindir":            true,
				"buildrun":            true,
				"buildrundir":         true,
			},
			AllowRunArgs: true,
			Recursive:    true,
		}
	default:
		t.Fatalf("unknown -directive-mode=%q", name)
		return directiveMode{}
	}
}

func filterDirectiveMode(t *testing.T, mode directiveMode, csv string) directiveMode {
	t.Helper()
	if strings.TrimSpace(csv) == "" {
		return mode
	}
	selected := make(map[string]bool)
	for _, directive := range parseDirs(csv) {
		if !mode.Directives[directive] {
			t.Fatalf("directive %q is not enabled by -directive-mode=%s", directive, mode.Name)
		}
		selected[directive] = true
	}
	mode.Directives = selected
	return mode
}

func discoverCases(t *testing.T, testRoot string, envInfo toolchainEnv, dirs []string, filter *regexp.Regexp, limit int, mode directiveMode) []testCase {
	t.Helper()
	ctx := build.Default
	ctx.GOOS = envInfo.GOOS
	ctx.GOARCH = envInfo.GOARCH
	ctx.CgoEnabled = envInfo.CGOEnabled == "1"
	ctx.GOROOT = filepath.Dir(testRoot)
	ctx.ReleaseTags = envInfo.ReleaseTags

	if mode.Recursive {
		dirs = recursiveTestDirs(t, testRoot)
	}
	var cases []testCase
	for _, relDir := range dirs {
		absDir := filepath.Join(testRoot, filepath.FromSlash(relDir))
		entries, err := os.ReadDir(absDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				t.Logf("skipping missing GOROOT/test dir %s", absDir)
				continue
			}
			t.Fatalf("read %s: %v", absDir, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".go") {
				continue
			}
			match, err := ctx.MatchFile(absDir, name)
			if err != nil || !match {
				continue
			}
			pathInTest := name
			if relDir != "." {
				pathInTest = path.Join(relDir, name)
			}
			if filter != nil && !filter.MatchString(pathInTest) {
				continue
			}
			directive, args, ok := parseDirective(filepath.Join(absDir, name))
			if !ok || !mode.allows(directive, args) {
				continue
			}
			cases = append(cases, testCase{
				RelPath:      pathInTest,
				Dir:          absDir,
				FileName:     name,
				Directive:    directive,
				DirectiveArg: args,
			})
			if limit > 0 && len(cases) >= limit {
				return cases
			}
		}
	}
	return cases
}

func recursiveTestDirs(t *testing.T, testRoot string) []string {
	t.Helper()
	dirs := []string{"."}
	err := filepath.WalkDir(testRoot, func(current string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if current == testRoot || !entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == "testdata" {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(testRoot, current)
		if err != nil {
			return err
		}
		dirs = append(dirs, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk GOROOT/test directories: %v", err)
	}
	sort.Strings(dirs)
	return dirs
}

func shardCases(t *testing.T, cases []testCase, shardIndex, shardTotal int) []testCase {
	t.Helper()
	if shardTotal < 1 {
		t.Fatalf("invalid -shard-total=%d; want >= 1", shardTotal)
	}
	if shardIndex < 0 || shardIndex >= shardTotal {
		t.Fatalf("invalid -shard-index=%d for -shard-total=%d", shardIndex, shardTotal)
	}
	if shardTotal == 1 {
		return cases
	}
	selected := make([]testCase, 0, len(cases)/shardTotal+1)
	for i, tc := range cases {
		if i%shardTotal == shardIndex {
			selected = append(selected, tc)
		}
	}
	return selected
}

func parseDirective(filePath string) (string, []string, bool) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", nil, false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "package ") {
			break
		}
		if !strings.HasPrefix(line, "//") {
			continue
		}
		text := strings.TrimSpace(strings.TrimPrefix(line, "//"))
		fields, err := splitQuoted(text)
		if err != nil {
			return "", nil, false
		}
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "run", "runoutput", "compile", "errorcheck", "errorcheckandrundir", "rundir", "runindir", "buildrun", "buildrundir":
			return fields[0], fields[1:], true
		}
	}
	return "", nil, false
}

func runCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, buildTimeout, runTimeout time.Duration) error {
	t.Helper()
	opts, err := parseDirectiveOptions(tc.Directive, tc.DirectiveArg, runTimeout)
	if err != nil {
		return err
	}
	externalBaseline, err := needsExternalCgoBaseline(runtime.GOOS, runtime.GOARCH, tc)
	if err != nil {
		return err
	}
	if externalBaseline {
		// Go's internal Windows/ARM64 linker does not resolve CRT references
		// from runtime/cgo when the supported C compiler is LLVM-MinGW. Use
		// the Go tool's standard external-link selection for those baselines.
		opts.ExtraEnv = upsertEnv(opts.ExtraEnv, "GO_EXTLINK_ENABLED=1")
	}
	opts.ExtraEnv = boundedCaseEnv(runtime.GOOS, runtime.GOARCH, tc, opts.ExtraEnv)
	switch tc.Directive {
	case "compile":
		return runCompileCase(t, repoRoot, goroot, llgoBin, tc, opts, buildTimeout)
	case "errorcheck":
		return runErrorCheckCase(t, repoRoot, goroot, llgoBin, tc, opts, buildTimeout)
	case "errorcheckandrundir":
		return runErrorCheckAndRunCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, buildTimeout)
	case "run", "buildrun":
		return runSingleFileCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, buildTimeout)
	case "runoutput":
		return runOutputCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, buildTimeout)
	case "rundir":
		return runDirCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, false, buildTimeout)
	case "runindir":
		return runInDirCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, buildTimeout)
	case "buildrundir":
		return runDirCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, true, buildTimeout)
	default:
		return fmt.Errorf("unsupported directive %q", tc.Directive)
	}
}

func boundedCaseEnv(goos, goarch string, tc testCase, extra []string) []string {
	if (goos == "linux" && (goarch == "amd64" || goarch == "arm64") || goos == "windows" && goarch == "arm64" || goos == "darwin" && goarch == "arm64") &&
		tc.Directive == "runoutput" && tc.RelPath == "rangegen.go" {
		// The generated compiler torture test exceeded the 4 GiB hosted
		// runner guard. Bound Go and LLGo's heaps for this case only.
		limit := "3GiB"
		if goarch == "arm64" {
			// Keep room for native LLVM and loader memory below the 4 GiB RSS guard.
			limit = "2GiB"
		}
		if goos == "windows" || goos == "linux" && goarch == "arm64" {
			// Leave room for native LLVM allocations, which are outside Go's
			// soft memory limit.
			limit = "1GiB"
		}
		return upsertEnv(extra, "GOMEMLIMIT="+limit)
	}
	return extra
}

func needsExternalCgoBaseline(goos, goarch string, tc testCase) (bool, error) {
	if goos != "windows" || goarch != "arm64" {
		return false, nil
	}
	filename := filepath.Join(tc.Dir, tc.FileName)
	src, err := os.ReadFile(filename)
	if err != nil {
		return false, fmt.Errorf("read imports from %s: %w", tc.RelPath, err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), filename, src, parser.ImportsOnly)
	if err != nil {
		// Errorcheck inputs deliberately contain malformed syntax. This probe
		// only selects the official Go link mode for otherwise buildable cgo
		// baselines; leave source diagnostics to the directive runner.
		return false, nil
	}
	for _, spec := range f.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return false, fmt.Errorf("parse import path in %s: %w", tc.RelPath, err)
		}
		if path == "runtime/cgo" {
			return true, nil
		}
	}
	return false, nil
}

func effectiveBuildTimeout(defaultBuildTimeout, caseTimeout time.Duration) time.Duration {
	if caseTimeout > defaultBuildTimeout {
		return caseTimeout
	}
	return defaultBuildTimeout
}

func prepareCaseWorkspace(repoRoot string) (caseWorkspace, error) {
	root, err := os.MkdirTemp("", "llgo-goroot-*")
	if err != nil {
		return caseWorkspace{}, err
	}
	gopath := filepath.Join(root, "gopath")
	goMod, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		_ = os.RemoveAll(root)
		return caseWorkspace{}, fmt.Errorf("read repository module path: %w", err)
	}
	modulePath := modfile.ModulePath(goMod)
	if modulePath == "" {
		_ = os.RemoveAll(root)
		return caseWorkspace{}, fmt.Errorf("read repository module path: go.mod has no module directive")
	}
	linkPath := filepath.Join(gopath, "src", filepath.FromSlash(modulePath))
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		_ = os.RemoveAll(root)
		return caseWorkspace{}, err
	}
	if err := os.Symlink(repoRoot, linkPath); err != nil && !errors.Is(err, os.ErrExist) {
		_ = os.RemoveAll(root)
		return caseWorkspace{}, fmt.Errorf("symlink %q -> %q: %w", linkPath, repoRoot, err)
	}
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		_ = os.RemoveAll(root)
		return caseWorkspace{}, err
	}
	return caseWorkspace{
		rootDir: root,
		workDir: workDir,
		gopath:  gopath,
		cleanup: func() { _ = os.RemoveAll(root) },
	}, nil
}

func runnerEnv(repoRoot, goroot, gopath string, extra []string) []string {
	env := append([]string{}, os.Environ()...)
	pathFound := false
	for i, item := range env {
		key, value, _ := strings.Cut(item, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		switch key {
		case "GOROOT":
			env[i] = "GOROOT=" + goroot
		case "GOENV":
			env[i] = "GOENV=off"
		case "GOFLAGS":
			env[i] = "GOFLAGS="
		case "GOTOOLCHAIN":
			env[i] = "GOTOOLCHAIN=local"
		case "LLGO_ROOT":
			env[i] = "LLGO_ROOT=" + repoRoot
		case "GOPATH":
			env[i] = "GOPATH=" + gopath
		case "GO111MODULE":
			env[i] = "GO111MODULE=off"
		case "PATH":
			pathFound = true
			env[i] = "PATH=" + filepath.Join(goroot, "bin") + string(os.PathListSeparator) + value
		}
	}
	if !pathFound {
		env = append(env, "PATH="+filepath.Join(goroot, "bin"))
	}
	env = appendIfMissing(env, "GOROOT="+goroot)
	env = appendIfMissing(env, "GOENV=off")
	env = appendIfMissing(env, "GOFLAGS=")
	env = appendIfMissing(env, "GOTOOLCHAIN=local")
	env = appendIfMissing(env, "LLGO_ROOT="+repoRoot)
	env = appendIfMissing(env, "GOPATH="+gopath)
	env = appendIfMissing(env, "GO111MODULE=off")
	for _, kv := range extra {
		env = upsertEnv(env, kv)
	}
	return env
}

func baselineGoEnv() []string {
	env := append([]string{}, os.Environ()...)
	env = upsertEnv(env, "GOENV=off")
	env = upsertEnv(env, "GOFLAGS=")
	return baselineCgoEnv(upsertEnv(env, "GOTOOLCHAIN=local"))
}

func appendIfMissing(env []string, kv string) []string {
	key := strings.SplitN(kv, "=", 2)[0] + "="
	for _, item := range env {
		if strings.HasPrefix(item, key) {
			return env
		}
	}
	return append(env, kv)
}

func upsertEnv(env []string, kv string) []string {
	key := strings.SplitN(kv, "=", 2)[0] + "="
	for i, item := range env {
		if strings.HasPrefix(item, key) {
			env[i] = kv
			return env
		}
	}
	return append(env, kv)
}

func restoreProcessEnv(env []string, key string) []string {
	prefix := key + "="
	out := env[:0]
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			out = append(out, item)
		}
	}
	if value, ok := os.LookupEnv(key); ok {
		out = append(out, prefix+value)
	}
	return out
}

var runProgramWaitDelay = 5 * time.Second

func runProgram(dir, app string, env []string, timeout time.Duration, args ...string) ([]byte, []byte, int, time.Duration, error) {
	start := time.Now()
	if err := checkSystemMemoryPressure(); err != nil {
		return nil, nil, 0, time.Since(start), err
	}
	cmd := exec.Command(app, args...)
	// A descendant may keep stdout/stderr open after the direct child exits.
	// Do not let the pipe-copy goroutines make Wait unbounded in that case.
	cmd.WaitDelay = runProgramWaitDelay
	configureProcessGroup(cmd)
	cmd.Dir = dir
	cmd.Env = upsertEnv(append([]string{}, env...), "PWD="+dir)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, 0, time.Since(start), err
	}
	tree, treeErr := newProcessTree(cmd)
	if treeErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, nil, 0, time.Since(start), fmt.Errorf("track process tree: %w", treeErr)
	}
	defer tree.close()

	waitCh := make(chan error, 1)
	var waitFinished time.Time
	go func() {
		err := cmd.Wait()
		waitFinished = time.Now()
		waitCh <- err
	}()

	var err error
	var terminationErr error
	var timeoutTimer *time.Timer
	var timeoutCh <-chan time.Time
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
		timeoutTimer = time.NewTimer(timeout)
		timeoutCh = timeoutTimer.C
		defer timeoutTimer.Stop()
	}
	var rssTicker *time.Ticker
	var rssCh <-chan time.Time
	if (*flagMaxRSSMiB > 0 || *flagRSSWarnMiB > 0) && resourceMonitoringSupported() {
		poll := *flagRSSPoll
		if poll <= 0 {
			poll = 100 * time.Millisecond
		}
		rssTicker = time.NewTicker(poll)
		rssCh = rssTicker.C
		defer rssTicker.Stop()
	}
	var memoryTicker *time.Ticker
	var memoryCh <-chan time.Time
	if systemMemoryMonitoringSupported() && (*flagMinMemPct > 0 || *flagMinSwapMiB > 0) {
		poll := *flagMemPoll
		if poll <= 0 {
			poll = time.Second
		}
		memoryTicker = time.NewTicker(poll)
		memoryCh = memoryTicker.C
		defer memoryTicker.Stop()
	}
	var peakRSS uint64
	for {
		// Completion takes priority over a queued sampling tick or timeout,
		// especially when a slow resource query outlives the direct child.
		select {
		case err = <-waitCh:
			goto waited
		default:
		}
		select {
		case <-timeoutCh:
			goto timedOut
		default:
		}
		select {
		case err = <-waitCh:
			goto waited
		case <-timeoutCh:
			goto timedOut
		case <-rssCh:
			rssBytes, rssErr := tree.rss()
			if rssErr != nil {
				continue
			}
			if rssBytes > peakRSS {
				peakRSS = rssBytes
			}
			limitBytes := uint64(*flagMaxRSSMiB) << 20
			if *flagMaxRSSMiB > 0 && rssBytes > limitBytes {
				terminationErr = &resourceLimitError{message: fmt.Sprintf("process-group RSS %s exceeded limit %s", formatBytes(rssBytes), formatBytes(limitBytes))}
				tree.kill()
				err = waitTerminatedProgram(cmd, waitCh, 10*time.Second)
				goto finished
			}
		case <-memoryCh:
			if memoryErr := checkSystemMemoryPressure(); memoryErr != nil {
				terminationErr = memoryErr
				tree.kill()
				err = waitTerminatedProgram(cmd, waitCh, 10*time.Second)
				goto finished
			}
		}
	}

timedOut:
	select {
	case err = <-waitCh:
		goto waited
	default:
	}
	terminationErr = fmt.Errorf("timed out after %s", timeout)
	tree.kill()
	err = waitTerminatedProgram(cmd, waitCh, 10*time.Second)
	goto finished
waited:
	// Receiving waitCh also publishes waitFinished. Preserve the deadline
	// for children that finish late, even if completion and timeout were both
	// queued while a resource query was running.
	if !deadline.IsZero() && waitFinished.After(deadline) {
		terminationErr = fmt.Errorf("timed out after %s", timeout)
	}
	// ErrWaitDelay identifies a pipe-copy timeout after a successful direct
	// child, but an ExitError masks it after a non-zero exit. Either error
	// can therefore leave descendants alive.
	if err != nil || terminationErr != nil {
		tree.kill()
	}
finished:
	if *flagRSSWarnMiB > 0 && peakRSS >= uint64(*flagRSSWarnMiB)<<20 {
		fmt.Fprintf(os.Stderr, "goroot resource warning: %s peak process-group RSS %s\n", filepath.Base(app), formatBytes(peakRSS))
	}
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		switch {
		case errors.As(err, &exitErr):
			exitCode = exitErr.ExitCode()
		default:
			return nil, nil, 0, time.Since(start), err
		}
	}
	elapsed := time.Since(start)
	if terminationErr != nil {
		if exitCode == 0 {
			exitCode = -1
		}
		return stdout.Bytes(), stderr.Bytes(), exitCode, elapsed, terminationErr
	}
	return stdout.Bytes(), stderr.Bytes(), exitCode, elapsed, nil
}

func waitTerminatedProgram(cmd *exec.Cmd, waitCh <-chan error, grace time.Duration) error {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case err := <-waitCh:
		return err
	case <-timer.C:
		// Returning captured buffers here would race with a still-running pipe
		// copier. Fail the runner instead of abandoning a live Wait goroutine.
		panic(fmt.Sprintf("goroot command %q (pid %d) did not finish within %s after termination", cmd.Args, cmd.Process.Pid, grace))
	}
}

func formatBytes(bytes uint64) string {
	const mib = uint64(1 << 20)
	return fmt.Sprintf("%.1f MiB", float64(bytes)/float64(mib))
}

type resourceLimitError struct {
	message string
}

func (err *resourceLimitError) Error() string { return err.message }

type systemMemoryState struct {
	freePercent int
	swapFree    uint64
	swapPresent bool
}

func checkSystemMemoryPressure() error {
	if !systemMemoryMonitoringSupported() || (*flagMinMemPct <= 0 && *flagMinSwapMiB <= 0) {
		return nil
	}
	state, err := readSystemMemoryState()
	if err != nil {
		return &resourceLimitError{message: fmt.Sprintf("read system memory pressure: %v", err)}
	}
	return validateSystemMemoryState(state)
}

func validateSystemMemoryState(state systemMemoryState) error {
	if *flagMinMemPct > 0 && state.freePercent < *flagMinMemPct {
		return &resourceLimitError{message: fmt.Sprintf("system free memory %d%% is below minimum %d%%", state.freePercent, *flagMinMemPct)}
	}
	if *flagMinSwapMiB > 0 && state.swapPresent {
		minimum := uint64(*flagMinSwapMiB) << 20
		if state.swapFree < minimum {
			return &resourceLimitError{message: fmt.Sprintf("free swap %s is below minimum %s", formatBytes(state.swapFree), formatBytes(minimum))}
		}
	}
	return nil
}

func requireSuccessfulExit(err error, exitCode int) error {
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return fmt.Errorf("process exited with code %d", exitCode)
	}
	return nil
}

func commandFailure(prefix string, elapsed time.Duration, err error, stdout, stderr []byte, exitCode int) error {
	var msg strings.Builder
	fmt.Fprintf(&msg, "%s failed: %v", prefix, err)
	fmt.Fprintf(&msg, "\nduration: %s", elapsed.Round(time.Millisecond))
	if exitCode != 0 {
		fmt.Fprintf(&msg, "\nexit code: %d", exitCode)
	}
	if len(stdout) != 0 {
		fmt.Fprintf(&msg, "\nstdout:\n%s", normalizeOutput(stdout))
	}
	if len(stderr) != 0 {
		fmt.Fprintf(&msg, "\nstderr:\n%s", normalizeOutput(stderr))
	}
	return &commandFailureError{message: msg.String(), cause: err}
}

type commandFailureError struct {
	message string
	cause   error
}

func (err *commandFailureError) Error() string { return err.message }
func (err *commandFailureError) Unwrap() error { return err.cause }

func logSlowCase(t *testing.T, casePath string, goBuildDur, llgoBuildDur, goRunDur, llgoRunDur time.Duration) {
	t.Helper()
	slowBuild := *flagSlowBld > 0 && (goBuildDur >= *flagSlowBld || llgoBuildDur >= *flagSlowBld)
	slowRun := *flagSlowRun > 0 && (goRunDur >= *flagSlowRun || llgoRunDur >= *flagSlowRun)
	if !slowBuild && !slowRun {
		return
	}
	// setup-go's problem matcher treats "file.go: message" as a compiler
	// error, even when the message only reports timing for a passing case.
	fmt.Fprintf(
		os.Stderr,
		"slow goroot case %s (go build=%s, llgo build=%s, go run=%s, llgo run=%s)\n",
		casePath,
		goBuildDur.Round(time.Millisecond),
		llgoBuildDur.Round(time.Millisecond),
		goRunDur.Round(time.Millisecond),
		llgoRunDur.Round(time.Millisecond),
	)
}

func normalizeOutput(in []byte) []byte {
	in = bytes.ReplaceAll(in, []byte("\r\n"), []byte("\n"))
	in = bytes.ReplaceAll(in, []byte("\r"), []byte("\n"))
	lines := bytes.SplitAfter(in, []byte{'\n'})
	if len(lines) == 0 {
		return in
	}
	var out bytes.Buffer
	for _, line := range lines {
		out.WriteString(trimLogTimestampPrefix(string(line)))
	}
	return out.Bytes()
}

func filterNoise(in []byte) []byte {
	lines := bytes.SplitAfter(in, []byte{'\n'})
	if len(lines) == 0 {
		return in
	}
	var out bytes.Buffer
	for _, line := range lines {
		trimmed := strings.TrimSpace(string(line))
		switch {
		case strings.HasPrefix(trimmed, "WARNING: Using LLGO root for devel:"):
			continue
		case strings.HasPrefix(trimmed, "WARNING: LLGO_ROOT is not a valid LLGO root:"):
			continue
		case strings.HasPrefix(trimmed, "ld64.lld: warning:"):
			continue
		case strings.HasPrefix(trimmed, "ld.lld: warning:"):
			continue
		case strings.HasPrefix(trimmed, "ld: warning:"):
			continue
		case strings.Contains(trimmed, "could not import ") && strings.Contains(trimmed, "(no metadata for "):
			continue
		}
		out.Write(line)
	}
	return out.Bytes()
}

type wantedError struct {
	regexp  *regexp.Regexp
	pattern string
	prefix  string
	file    string
	line    int
	auto    bool
	source  string
}

type compilerDiagnostic struct {
	file    string
	line    int
	message string
}

func (diagnostic compilerDiagnostic) locationKey() string {
	return path.Base(diagnostic.file) + ":" + strconv.Itoa(diagnostic.line)
}

type matchedDiagnostic struct {
	compilerDiagnostic
	expected wantedError
}

type diagnosticSource struct {
	full  string
	short string
}

var (
	errorCommentRx = regexp.MustCompile(`// (?:GC_)?ERROR (.*)`)
	errorAutoRx    = regexp.MustCompile(`// (?:GC_)?ERRORAUTO (.*)`)
	errorQuotesRx  = regexp.MustCompile(`"([^"]*)"`)
	errorLineRx    = regexp.MustCompile(`LINE(([+-])(\d+))?`)
	diagnosticRx   = regexp.MustCompile(`^(.*?):([0-9]+)(?:\[[^]]*\])?(?::[0-9]+)?: (.*)$`)
	gotoOverDeclRx = regexp.MustCompile(`^goto \S+ jumps over variable declaration at line [0-9]+$`)
)

func checkExpectedErrors(output, fullPath, shortPath string) error {
	return checkExpectedErrorsForFiles(output, []diagnosticSource{{full: fullPath, short: shortPath}})
}

func checkExpectedErrorsForFiles(output string, sources []diagnosticSource) error {
	lines := splitCompilerOutput(output, false)
	for _, source := range sources {
		for i := range lines {
			lines[i] = replaceDiagnosticPrefix(lines[i], source.full, source.short)
		}
	}
	lines = preferSpecificDiagnostics(lines)
	var wanted []wantedError
	sourceLines := make(map[string][]string, len(sources))
	for _, source := range sources {
		expected, err := wantedErrors(source.full, source.short)
		if err != nil {
			return err
		}
		wanted = append(wanted, expected...)
		data, err := os.ReadFile(source.full)
		if err != nil {
			return err
		}
		sourceLines[normalizeDiagnosticPath(source.short)] = strings.Split(string(data), "\n")
	}
	pathResolver := newDiagnosticPathResolver(sources)
	lexicalLocations := make(map[string]bool)
	var parserRecoveryPairs []parserRecoveryPair
	var errs []error
	var matchedDiagnostics []matchedDiagnostic
	for _, expected := range wanted {
		var candidates []string
		if expected.auto {
			candidates, lines = partitionCompilerOutput("<autogenerated>", lines)
		} else {
			candidates, lines = partitionCompilerOutput(expected.prefix, lines)
		}
		if len(candidates) == 0 {
			errs = append(errs, fmt.Errorf("%s:%d: missing error %q", expected.file, expected.line, expected.pattern))
			continue
		}
		matched := false
		for _, candidate := range candidates {
			diagnostic, ok := parseCompilerDiagnostic(candidate)
			sourceDiagnostic, sourceOK := parseSourceDiagnostic(candidate, pathResolver)
			message := candidate
			if ok {
				message = diagnostic.message
			} else if _, suffix, found := strings.Cut(message, " "); found {
				message = suffix
			}
			parserAlias := sourceOK && matchesParserDiagnosticAlias(expected.regexp, sourceDiagnostic)
			if matchesExpectedDiagnostic(expected.regexp, message) || parserAlias {
				matched = true
				if ok && isScopedLexicalDiagnostic(message) {
					lexicalLocations[diagnostic.locationKey()] = true
				}
				if sourceOK {
					if secondaries := parserRecoverySecondaries(message); len(secondaries) != 0 {
						parserRecoveryPairs = append(parserRecoveryPairs, parserRecoveryPair{
							file: sourceDiagnostic.file, line: sourceDiagnostic.line, secondaries: secondaries,
						})
					}
				}
				if !ok {
					diagnostic = compilerDiagnostic{
						file:    normalizeDiagnosticPath(expected.file),
						line:    expected.line,
						message: message,
					}
				}
				matchedDiagnostics = append(matchedDiagnostics, matchedDiagnostic{
					compilerDiagnostic: diagnostic,
					expected:           expected,
				})
			} else {
				lines = append(lines, candidate)
			}
		}
		if !matched {
			errs = append(errs, fmt.Errorf("%s:%d: no match for %q", expected.file, expected.line, expected.pattern))
		}
	}
	lines = discardLexicalRecoveryDiagnostics(lines, lexicalLocations)
	lines = discardPairedParserDiagnostics(lines, pathResolver, parserRecoveryPairs)
	lines = filterSecondaryDiagnostics(lines, matchedDiagnostics, sourceLines)

	local := lines[:0]
	for _, line := range lines {
		if strings.Contains(line, ": \t") {
			continue
		}
		for _, source := range sources {
			if hasDiagnosticPrefix(line, source.full) || hasDiagnosticPrefix(line, source.short) {
				local = append(local, line)
				break
			}
		}
	}
	if len(local) != 0 {
		errs = append(errs, fmt.Errorf("unmatched errors:\n%s", strings.Join(local, "\n")))
	}
	return errors.Join(errs...)
}

func normalizeCompilerDiagnosticMessage(message string) string {
	message = normalizeGoTypesDiagnosticMessage(message)
	switch message {
	case "continue not in for statement":
		return "continue is not in a loop"
	case "break not in for, switch, or select statement":
		return "break is not in a loop, switch, or select"
	case "expected at most 2 expressions":
		return "range clause permits at most two iteration variables"
	case "invalid syntax tree: incorrect form of type switch guard":
		return "invalid variable name in type switch guard"
	}
	if gotoOverDeclRx.MatchString(message) {
		return "goto jumps over declaration"
	}
	if strings.HasPrefix(message, "label ") {
		switch {
		case strings.HasSuffix(message, " declared and not used"):
			return strings.TrimSuffix(message, " declared and not used") + " defined and not used"
		case strings.HasSuffix(message, " already declared"):
			return strings.TrimSuffix(message, " already declared") + " already defined"
		case strings.HasSuffix(message, " not declared"):
			return strings.TrimSuffix(message, " not declared") + " not defined"
		}
	}
	const modernIntAssignment = ") as int value in variable declaration"
	if strings.Contains(message, modernIntAssignment) {
		return strings.Replace(message, modernIntAssignment, ") as type int in variable declaration", 1)
	}
	return message
}

// normalizeGoTypesDiagnosticMessage maps wording differences in llgo's
// go/types frontend to the equivalent cmd/compile diagnostics expected by
// GOROOT errorcheck cases. It intentionally affects only the test harness.
func normalizeGoTypesDiagnosticMessage(message string) string {
	const importPrefix = `non-canonical import path "`
	if rest, ok := strings.CutPrefix(message, importPrefix); ok {
		if bad, good, ok := strings.Cut(rest, `": should be "`); ok && strings.HasSuffix(good, `"`) {
			if _, badErr := strconv.Unquote(`"` + bad + `"`); badErr == nil {
				if _, goodErr := strconv.Unquote(`"` + good); goodErr == nil {
					return importPrefix + bad + `" (should be "` + good + `)`
				}
			}
		}
	}

	for _, prefix := range []string{"cannot refer to unexported field ", "unknown field "} {
		rest, ok := strings.CutPrefix(message, prefix)
		if !ok {
			continue
		}
		name, suffix, ok := strings.Cut(rest, " in struct literal of type ")
		if !ok || !token.IsIdentifier(name) {
			continue
		}
		message = prefix + "'" + name + "' in struct literal of type " + suffix
		if before, suggestion, ok := strings.Cut(message, ", but does have "); ok {
			return before + " (but does have " + suggestion + ")"
		}
		return message
	}

	selector, detail, ok := strings.Cut(message, " undefined (")
	if !ok || selector == "" || !strings.HasSuffix(detail, ")") {
		return message
	}
	detail = strings.TrimSuffix(detail, ")")
	for _, kind := range []string{"field", "method"} {
		prefix := "cannot refer to unexported " + kind + " "
		if name, ok := strings.CutPrefix(detail, prefix); ok && token.IsIdentifier(name) {
			return selector + " undefined (cannot refer to unexported field or method " + name + ")"
		}
	}
	for _, kind := range []string{"field", "method"} {
		marker := ", but does have " + kind + " "
		if before, name, ok := strings.Cut(detail, marker); ok && token.IsIdentifier(name) {
			return selector + " undefined (" + before + ", but does have " + name + ")"
		}
	}
	return message
}

func normalizeDiagnosticPath(value string) string {
	return filepath.ToSlash(filepath.Clean(value))
}

func diagnosticPathsEqual(left, right string) bool {
	left = normalizeDiagnosticPath(left)
	right = normalizeDiagnosticPath(right)
	if left == right {
		return true
	}
	return !strings.Contains(left, "/") && path.Base(right) == left ||
		!strings.Contains(right, "/") && path.Base(left) == right
}

// filterSecondaryDiagnostics removes a go/types follow-on only when its gc-style
// primary diagnostic was already matched. This keeps every ERROR mandatory and
// leaves unrelated local diagnostics visible to the unmatched-error check.
func filterSecondaryDiagnostics(lines []string, matched []matchedDiagnostic, sources map[string][]string) []string {
	out := lines[:0]
	for _, line := range lines {
		diagnostic, ok := parseCompilerDiagnostic(line)
		if ok && isSecondaryDiagnostic(diagnostic, matched, sources[diagnostic.file]) {
			continue
		}
		out = append(out, line)
	}
	return out
}

func isSecondaryDiagnostic(diagnostic compilerDiagnostic, matched []matchedDiagnostic, source []string) bool {
	// Classify equivalent secondary spellings without changing the diagnostic
	// text used for ERROR matching or unmatched-error reports.
	diagnostic.message = normalizeCompilerDiagnosticMessage(diagnostic.message)
	if strings.HasPrefix(diagnostic.message, "initialization cycle for ") &&
		hasMatchedDiagnostic(matched, diagnostic.file, diagnostic.line, func(item matchedDiagnostic) bool {
			return strings.Contains(item.expected.pattern, "initialization loop")
		}) {
		return true
	}

	if strings.HasPrefix(diagnostic.message, "invalid recursive type ") &&
		hasMatchedDiagnostic(matched, diagnostic.file, diagnostic.line, func(item matchedDiagnostic) bool {
			return strings.Contains(item.expected.pattern, "invalid recursive type")
		}) {
		return true
	}

	if label, ok := unusedLabel(diagnostic.message); ok &&
		hasMatchedDiagnostic(matched, diagnostic.file, 0, func(item matchedDiagnostic) bool {
			invalidLabel := item.message == "invalid break label "+label || item.message == "invalid continue label "+label
			return invalidLabel && sameFunctionScope(source, diagnostic.line, item.line)
		}) {
		return true
	}

	if strings.HasSuffix(diagnostic.message, " (type) is not an expression") &&
		hasMatchedDiagnostic(matched, diagnostic.file, diagnostic.line, func(item matchedDiagnostic) bool {
			return strings.HasPrefix(item.message, "undefined: ")
		}) {
		return true
	}

	if diagnostic.message == "invalid use of [...] array (outside a composite literal)" &&
		hasMatchedDiagnostic(matched, diagnostic.file, diagnostic.line, func(item matchedDiagnostic) bool {
			return item.message == "cannot parenthesize type in composite literal"
		}) {
		return true
	}

	if diagnostic.message == "range clause permits at most two iteration variables" &&
		hasMatchedDiagnostic(matched, diagnostic.file, diagnostic.line, func(item matchedDiagnostic) bool {
			return strings.HasPrefix(item.message, "range over ") && strings.HasSuffix(item.message, " permits only one iteration variable")
		}) {
		return true
	}

	if hasMatchedDiagnostic(matched, diagnostic.file, 0, func(item matchedDiagnostic) bool {
		return item.message == "too many errors" && diagnostic.line > item.line
	}) {
		return true
	}

	if name, local, ok := unusedName(diagnostic.message); ok &&
		hasMatchedDiagnostic(matched, diagnostic.file, 0, func(item matchedDiagnostic) bool {
			code, _, _ := strings.Cut(item.expected.source, "//")
			if !strings.Contains(item.message, "must be function call") || !containsIdentifier(code, name) {
				return false
			}
			return !local || sameFunctionScope(source, diagnostic.line, item.line)
		}) {
		return true
	}

	return isSpuriousContextualShift(diagnostic, source)
}

func hasMatchedDiagnostic(matched []matchedDiagnostic, file string, line int, predicate func(matchedDiagnostic) bool) bool {
	for _, item := range matched {
		if item.file != file || line != 0 && item.line != line {
			continue
		}
		if predicate(item) {
			return true
		}
	}
	return false
}

func unusedLabel(message string) (string, bool) {
	const prefix = "label "
	const suffix = " defined and not used"
	if !strings.HasPrefix(message, prefix) || !strings.HasSuffix(message, suffix) {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimPrefix(message, prefix), suffix), true
}

func unusedName(message string) (name string, local, ok bool) {
	const declaredPrefix = "declared and not used: "
	if strings.HasPrefix(message, declaredPrefix) {
		return strings.TrimPrefix(message, declaredPrefix), true, true
	}
	const importedSuffix = " imported and not used"
	if !strings.HasSuffix(message, importedSuffix) {
		return "", false, false
	}
	importPath, err := strconv.Unquote(strings.TrimSuffix(message, importedSuffix))
	if err != nil {
		return "", false, false
	}
	return path.Base(importPath), false, true
}

func containsIdentifier(source, name string) bool {
	for index := 0; index < len(source); {
		for index < len(source) && !isIdentifierByte(source[index]) {
			index++
		}
		start := index
		for index < len(source) && isIdentifierByte(source[index]) {
			index++
		}
		if source[start:index] == name {
			return true
		}
	}
	return false
}

func isIdentifierByte(value byte) bool {
	return value == '_' || value >= '0' && value <= '9' || value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}

type functionScope struct {
	start int
	end   int
}

func sameFunctionScope(source []string, first, second int) bool {
	firstScope, firstOK := enclosingFunctionScope(source, first)
	secondScope, secondOK := enclosingFunctionScope(source, second)
	return firstOK && secondOK && firstScope == secondScope
}

func enclosingFunctionScope(source []string, line int) (functionScope, bool) {
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, "errorcheck.go", strings.Join(source, "\n"), 0)
	if file == nil {
		return functionScope{}, false
	}
	var best functionScope
	found := false
	consider := func(body *ast.BlockStmt) {
		if body == nil {
			return
		}
		scope := functionScope{
			start: fset.Position(body.Pos()).Line,
			end:   fset.Position(body.End()).Line,
		}
		if line < scope.start || line > scope.end {
			return
		}
		if !found || scope.end-scope.start < best.end-best.start {
			best = scope
			found = true
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncDecl:
			consider(node.Body)
		case *ast.FuncLit:
			consider(node.Body)
		}
		return true
	})
	return best, found
}

func isSpuriousContextualShift(diagnostic compilerDiagnostic, source []string) bool {
	const suffix = " (untyped float value) must be integer"
	if !strings.HasPrefix(diagnostic.message, "invalid operation: shifted operand (") ||
		!strings.HasSuffix(diagnostic.message, suffix) || diagnostic.line < 1 || diagnostic.line > len(source) {
		return false
	}
	if strings.Contains(source[diagnostic.line-1], "// ERROR") {
		return false
	}
	fset := token.NewFileSet()
	file, _ := parser.ParseFile(fset, "errorcheck.go", strings.Join(source, "\n"), 0)
	if file == nil {
		return false
	}
	spurious := false
	ast.Inspect(file, func(node ast.Node) bool {
		assignment, ok := node.(*ast.AssignStmt)
		if !ok || assignment.Tok != token.ASSIGN || len(assignment.Lhs) != 1 || len(assignment.Rhs) != 1 {
			return true
		}
		if start, end := fset.Position(assignment.Pos()).Line, fset.Position(assignment.End()).Line; diagnostic.line < start || diagnostic.line > end {
			return true
		}
		name, ok := assignment.Lhs[0].(*ast.Ident)
		if !ok || !isExplicitIntObject(name.Obj) || !isIntegralFloatNestedShift(assignment.Rhs[0]) {
			return true
		}
		spurious = true
		return false
	})
	return spurious
}

func isExplicitIntObject(object *ast.Object) bool {
	if object == nil || object.Kind != ast.Var {
		return false
	}
	var expression ast.Expr
	switch declaration := object.Decl.(type) {
	case *ast.ValueSpec:
		expression = declaration.Type
	case *ast.Field:
		expression = declaration.Type
	default:
		return false
	}
	name, ok := expression.(*ast.Ident)
	return ok && name.Name == "int"
}

func isIntegralFloatNestedShift(expression ast.Expr) bool {
	outer, ok := expression.(*ast.BinaryExpr)
	if !ok || outer.Op != token.SHL {
		return false
	}
	innerExpression := outer.X
	if paren, ok := innerExpression.(*ast.ParenExpr); ok {
		innerExpression = paren.X
	}
	inner, ok := innerExpression.(*ast.BinaryExpr)
	if !ok || inner.Op != token.SHL {
		return false
	}
	literal, ok := inner.X.(*ast.BasicLit)
	if !ok || literal.Kind != token.FLOAT {
		return false
	}
	value := constant.MakeFromLiteral(literal.Value, token.FLOAT, 0)
	if value.Kind() == constant.Unknown {
		return false
	}
	_, exact := constant.Int64Val(constant.ToInt(value))
	return exact
}

type sourceDiagnostic struct {
	file    string
	line    int
	message string
}

type parserRecoveryPair struct {
	file        string
	line        int
	secondaries []string
	consumed    bool
}

type diagnosticPathResolver map[string]string

func newDiagnosticPathResolver(sources []diagnosticSource) diagnosticPathResolver {
	resolver := make(diagnosticPathResolver)
	for _, source := range sources {
		full := canonicalDiagnosticPath(source.full)
		for _, alias := range []string{source.full, source.short} {
			alias = filepath.Clean(alias)
			if old, ok := resolver[alias]; ok && old != full {
				resolver[alias] = ""
			} else {
				resolver[alias] = full
			}
		}
	}
	return resolver
}

func canonicalDiagnosticPath(file string) string {
	if full, err := filepath.Abs(file); err == nil {
		file = full
	}
	if resolved, err := filepath.EvalSymlinks(file); err == nil {
		file = resolved
	}
	return filepath.Clean(file)
}

func (resolver diagnosticPathResolver) resolve(file string) (string, bool) {
	if full, ok := resolver[filepath.Clean(file)]; ok {
		return full, full != ""
	}
	if filepath.IsAbs(file) {
		return canonicalDiagnosticPath(file), true
	}
	return "", false
}

func parseSourceDiagnostic(line string, resolver diagnosticPathResolver) (sourceDiagnostic, bool) {
	match := diagnosticRx.FindStringSubmatch(line)
	if match == nil {
		return sourceDiagnostic{}, false
	}
	file, ok := resolver.resolve(match[1])
	lineNumber, err := strconv.Atoi(match[2])
	if !ok || err != nil {
		return sourceDiagnostic{}, false
	}
	return sourceDiagnostic{file: file, line: lineNumber, message: match[3]}, true
}

// parserRecoverySecondaries is deliberately limited to exact diagnostic pairs
// emitted by GOROOT cases enabled with this compatibility shim.
func parserRecoverySecondaries(primary string) []string {
	switch primary {
	case "syntax error: cannot use a := 10 as value":
		return []string{"expected boolean expression, found assignment (missing parentheses around composite literal?)"}
	case "syntax error: cannot use b := 10 as value":
		return []string{"expected boolean or range expression, found assignment (missing parentheses around composite literal?)"}
	case "syntax error: cannot use c := 10 as value":
		return []string{"expected switch expression, found assignment (missing parentheses around composite literal?)"}
	case "syntax error: missing channel element type":
		return []string{"expected type, found '}'", "expected type, found ')'", "expected type, found ','"}
	case "syntax error: else must be followed by if or statement block":
		return []string{"expected if statement or block, found ';'"}
	case "syntax error: unexpected newline in type declaration", "syntax error: unexpected EOF in type declaration":
		return []string{"expected type, found newline"}
	case "syntax error: unexpected newline in composite literal; possibly missing comma or }":
		return []string{"missing ',' before newline in composite literal"}
	case "syntax error: unexpected newline in parameter list; possibly missing comma or )":
		return []string{"missing ',' before newline in parameter list"}
	}
	return nil
}

func discardPairedParserDiagnostics(lines []string, resolver diagnosticPathResolver, pairs []parserRecoveryPair) []string {
	out := lines[:0]
nextLine:
	for _, line := range lines {
		diagnostic, ok := parseSourceDiagnostic(line, resolver)
		if ok {
			for i := range pairs {
				pair := &pairs[i]
				if pair.consumed || diagnostic.file != pair.file || diagnostic.line != pair.line {
					continue
				}
				for _, secondary := range pair.secondaries {
					if diagnostic.message == secondary {
						pair.consumed = true
						continue nextLine
					}
				}
			}
		}
		out = append(out, line)
	}
	return out
}

func matchesParserDiagnosticAlias(expected *regexp.Regexp, diagnostic sourceDiagnostic) bool {
	return diagnostic.message == "expected ';', found ','" &&
		expected.MatchString("unexpected comma") &&
		isParenthesizedImportLine(diagnostic.file, diagnostic.line)
}

func isParenthesizedImportLine(file string, line int) bool {
	fset := token.NewFileSet()
	syntax, _ := parser.ParseFile(fset, file, nil, parser.AllErrors)
	if syntax == nil {
		return false
	}
	for _, declaration := range syntax.Decls {
		group, ok := declaration.(*ast.GenDecl)
		if ok && group.Tok == token.IMPORT && group.Lparen.IsValid() &&
			line >= fset.Position(group.Pos()).Line && line <= fset.Position(group.End()).Line {
			return true
		}
	}
	return false
}

func parseCompilerDiagnostic(line string) (compilerDiagnostic, bool) {
	match := diagnosticRx.FindStringSubmatch(line)
	if match == nil {
		return compilerDiagnostic{}, false
	}
	lineNumber, err := strconv.Atoi(match[2])
	if err != nil {
		return compilerDiagnostic{}, false
	}
	return compilerDiagnostic{
		file:    normalizeDiagnosticPath(match[1]),
		line:    lineNumber,
		message: match[3],
	}, true
}

// matchesExpectedDiagnostic accepts equivalent frontend wording. GOROOT's
// errorcheck patterns describe diagnostics from several cmd/compile versions,
// while llgo's source frontend is go/parser, go/scanner, and go/types.
func matchesExpectedDiagnostic(expected *regexp.Regexp, message string) bool {
	if expected.MatchString(message) {
		return true
	}
	var aliases []string
	switch message {
	case "string literal not terminated":
		aliases = []string{"newline in string", "string not terminated"}
	case "rune literal not terminated":
		aliases = []string{"newline in rune literal"}
	case "raw string literal not terminated":
		aliases = []string{"string not terminated"}
	}
	aliases = append(aliases, goTypesDiagnosticAliases(message)...)
	// Preserve diagnostics that already match upstream ERROR expressions. The
	// alternate spelling is only a fallback, including aliases of that spelling.
	if normalized := normalizeCompilerDiagnosticMessage(message); normalized != message {
		aliases = append(aliases, normalized)
		aliases = append(aliases, goTypesDiagnosticAliases(normalized)...)
	}
	for _, alias := range aliases {
		if expected.MatchString(alias) {
			return true
		}
	}
	return false
}

func goTypesDiagnosticAliases(message string) []string {
	var aliases []string
	for _, prefix := range []string{"cannot refer to unexported field '", "unknown field '"} {
		rest, ok := strings.CutPrefix(message, prefix)
		if !ok {
			continue
		}
		name, suffix, ok := strings.Cut(rest, "' in struct literal of type ")
		if ok && token.IsIdentifier(name) {
			aliases = append(aliases, strings.TrimSuffix(prefix, "'")+name+" in struct literal of type "+suffix)
		}
		break
	}

	const suggestion = ", but does have "
	before, name, ok := strings.Cut(message, suggestion)
	if !ok || !strings.HasSuffix(name, ")") {
		return aliases
	}
	name = strings.TrimSuffix(name, ")")
	if !token.IsIdentifier(name) {
		return aliases
	}
	for _, kind := range []string{"field", "method"} {
		aliases = append(aliases, before+suggestion+kind+" "+name+")")
	}
	return aliases
}

// isScopedLexicalDiagnostic identifies primary scanner diagnostics whose
// follow-up parser and go/types errors are deterministic. A bare invalid
// character diagnostic is deliberately excluded: without identifier or escape
// context, a same-line parser error may describe a distinct syntax problem.
func isScopedLexicalDiagnostic(message string) bool {
	switch {
	case strings.HasPrefix(message, "identifier cannot begin with digit"):
		return true
	case strings.HasPrefix(message, "invalid character ") &&
		(strings.Contains(message, " in identifier") || strings.Contains(message, " in octal escape") || strings.Contains(message, " in hexadecimal escape")):
		return true
	case strings.HasPrefix(message, "illegal character ") && strings.Contains(message, " in escape sequence"):
		return true
	case strings.HasPrefix(message, "unknown escape"):
		return true
	case strings.HasPrefix(message, "escape is invalid Unicode code point"),
		strings.HasPrefix(message, "escape sequence is invalid Unicode code point"):
		return true
	case strings.HasPrefix(message, "empty rune literal"),
		strings.HasPrefix(message, "more than one character in rune literal"),
		strings.HasPrefix(message, "newline in rune literal"):
		return true
	case message == "string literal not terminated", message == "rune literal not terminated", message == "raw string literal not terminated":
		return true
	case strings.HasPrefix(message, "'_' must separate successive digits"):
		return true
	case strings.Contains(message, " literal has no digits"), strings.Contains(message, "mantissa requires a 'p' exponent"):
		return true
	}
	return false
}

// discardLexicalRecoveryDiagnostics removes only known secondary diagnostics
// at a file:line where a scoped lexical diagnostic already satisfied an ERROR
// expectation. Unrelated diagnostics and recovery on every other line remain
// unmatched and fail the errorcheck case.
func discardLexicalRecoveryDiagnostics(lines []string, lexicalLocations map[string]bool) []string {
	out := lines[:0]
	for _, line := range lines {
		diagnostic, ok := parseCompilerDiagnostic(line)
		if ok && lexicalLocations[diagnostic.locationKey()] && isLexicalRecoveryDiagnostic(diagnostic.message) {
			continue
		}
		out = append(out, line)
	}
	return out
}

func isLexicalRecoveryDiagnostic(message string) bool {
	switch {
	case strings.HasPrefix(message, "malformed constant: "):
		return true
	case message == "illegal rune literal", message == "invalid import path (invalid syntax)":
		return true
	case strings.HasPrefix(message, "illegal character U+"):
		return true
	case strings.HasPrefix(message, "expected ") && strings.Contains(message, ", found "):
		return true
	case strings.HasPrefix(message, "syntax error: unexpected "):
		return true
	case strings.HasSuffix(message, " is not used"):
		return true
	}
	return false
}

func preferSpecificDiagnostics(lines []string) []string {
	discard := make([]bool, len(lines))
	parsed := make([]compilerDiagnostic, len(lines))
	for i, line := range lines {
		parsed[i], _ = parseCompilerDiagnostic(line)
	}
	for i := range lines {
		if parsed[i].file == "" || discard[i] {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			if parsed[i].line != parsed[j].line || !diagnosticPathsEqual(parsed[i].file, parsed[j].file) || discard[j] {
				continue
			}
			switch {
			case parsed[i].message == parsed[j].message:
				discard[j] = true
			case strings.HasPrefix(parsed[j].message, parsed[i].message):
				discard[i] = true
			case strings.HasPrefix(parsed[i].message, parsed[j].message):
				discard[j] = true
			}
		}
	}
	out := lines[:0]
	for i, line := range lines {
		if !discard[i] {
			out = append(out, line)
		}
	}
	return out
}

func splitCompilerOutput(output string, wantAuto bool) []string {
	var out []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case strings.HasPrefix(line, "\t") && len(out) != 0:
			out[len(out)-1] += "\n" + line
		case strings.HasPrefix(line, "go tool"), strings.HasPrefix(line, "#"):
		case !wantAuto && strings.HasPrefix(line, "<autogenerated>"):
		case strings.TrimSpace(line) != "":
			out = append(out, line)
		}
	}
	return out
}

func wantedErrors(fullPath, shortPath string) ([]wantedError, error) {
	src, err := os.ReadFile(fullPath)
	if err != nil {
		return nil, err
	}
	cache := make(map[string]*regexp.Regexp)
	var out []wantedError
	for index, sourceLine := range strings.Split(string(src), "\n") {
		lineNumber := index + 1
		if strings.Contains(sourceLine, "////") {
			continue
		}
		auto := false
		match := errorAutoRx.FindStringSubmatch(sourceLine)
		if match != nil {
			auto = true
		} else {
			match = errorCommentRx.FindStringSubmatch(sourceLine)
		}
		if match == nil {
			continue
		}
		quoted := errorQuotesRx.FindAllStringSubmatch(match[1], -1)
		if len(quoted) == 0 {
			return nil, fmt.Errorf("%s:%d: invalid ERROR comment", shortPath, lineNumber)
		}
		for _, item := range quoted {
			pattern := errorLineRx.ReplaceAllStringFunc(item[1], func(marker string) string {
				line := lineNumber
				if strings.HasPrefix(marker, "LINE+") {
					delta, _ := strconv.Atoi(marker[5:])
					line += delta
				} else if strings.HasPrefix(marker, "LINE-") {
					delta, _ := strconv.Atoi(marker[5:])
					line -= delta
				}
				return fmt.Sprintf("%s:%d", shortPath, line)
			})
			re := cache[pattern]
			if re == nil {
				re, err = regexp.Compile(pattern)
				if err != nil {
					return nil, fmt.Errorf("%s:%d: invalid ERROR regexp %q: %w", shortPath, lineNumber, pattern, err)
				}
				cache[pattern] = re
			}
			out = append(out, wantedError{
				regexp:  re,
				pattern: pattern,
				prefix:  fmt.Sprintf("%s:%d", shortPath, lineNumber),
				file:    shortPath,
				line:    lineNumber,
				auto:    auto,
				source:  sourceLine,
			})
		}
	}
	return out, nil
}

func hasDiagnosticPrefix(line, prefix string) bool {
	firstLine, _, _ := strings.Cut(line, "\n")
	diagnostic, ok := parseCompilerDiagnostic(firstLine)
	if !ok {
		return false
	}
	expectedPath := prefix
	expectedLine := 0
	if colon := strings.LastIndexByte(prefix, ':'); colon >= 0 {
		if lineNumber, err := strconv.Atoi(prefix[colon+1:]); err == nil {
			expectedPath = prefix[:colon]
			expectedLine = lineNumber
		}
	}
	if expectedLine != 0 && diagnostic.line != expectedLine {
		return false
	}
	return diagnosticPathsEqual(diagnostic.file, expectedPath)
}

func partitionCompilerOutput(prefix string, lines []string) (matched, unmatched []string) {
	for _, line := range lines {
		if hasDiagnosticPrefix(line, prefix) {
			matched = append(matched, line)
		} else {
			unmatched = append(unmatched, line)
		}
	}
	return matched, unmatched
}

func replaceDiagnosticPrefix(value, old, new string) string {
	if !strings.Contains(value, old) {
		return value
	}
	value = strings.ReplaceAll(value, " "+old, " "+new)
	value = strings.ReplaceAll(value, "\n"+old, "\n"+new)
	value = strings.ReplaceAll(value, "\n\t"+old, "\n\t"+new)
	if strings.HasPrefix(value, old) {
		value = new + value[len(old):]
	}
	return value
}

func trimLogTimestampPrefix(line string) string {
	if len(line) < 20 {
		return line
	}
	if line[4] != '/' || line[7] != '/' || line[10] != ' ' || line[13] != ':' || line[16] != ':' || line[19] != ' ' {
		return line
	}
	for _, pos := range []int{0, 1, 2, 3, 5, 6, 8, 9, 11, 12, 14, 15, 17, 18} {
		if line[pos] < '0' || line[pos] > '9' {
			return line
		}
	}
	return line[20:]
}

func releaseTagsFor(goVersion string) []string {
	major, minor, ok := parseGoVersion(goVersion)
	if !ok || major != 1 || minor < 1 {
		return nil
	}
	tags := make([]string, 0, minor)
	for i := 1; i <= minor; i++ {
		tags = append(tags, fmt.Sprintf("go1.%d", i))
	}
	return tags
}

func parseGoVersion(goVersion string) (int, int, bool) {
	if !strings.HasPrefix(goVersion, "go") {
		return 0, 0, false
	}
	body := strings.TrimPrefix(goVersion, "go")
	parts := strings.SplitN(body, ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	minorPart := parts[1]
	var digits strings.Builder
	for _, r := range minorPart {
		if r < '0' || r > '9' {
			break
		}
		digits.WriteRune(r)
	}
	if digits.Len() == 0 {
		return 0, 0, false
	}
	minor, err := strconv.Atoi(digits.String())
	if err != nil {
		return 0, 0, false
	}
	return major, minor, true
}

func (cfg xfailConfig) Match(goVersion, platform string, tc testCase) (bool, string) {
	return matchEntries(cfg.Entries, goVersion, platform, tc)
}

func (cfg notApplicableConfig) Match(goVersion, platform string, tc testCase) (bool, string) {
	return matchEntries(cfg.Entries, goVersion, platform, tc)
}

func (cfg xfailConfig) MatchFlaky(goVersion, platform string, tc testCase) (bool, string) {
	return matchEntries(cfg.Flakes, goVersion, platform, tc)
}

func (cfg xfailConfig) MatchHostSkip(goVersion, platform string, tc testCase) (bool, string) {
	return matchEntries(cfg.HostSkips, goVersion, platform, tc)
}

func (cfg xfailConfig) MatchTimeout(goVersion, platform string, tc testCase) (time.Duration, string, bool) {
	for _, entry := range cfg.Timeouts {
		if !entry.matches(goVersion, platform, tc) {
			continue
		}
		timeout, err := time.ParseDuration(entry.Timeout)
		if err != nil {
			return 0, fmt.Sprintf("invalid timeout override %q for %s: %v", entry.Timeout, entry.Case, err), false
		}
		reason := entry.Reason
		if reason == "" {
			reason = entry.Case
		}
		return timeout, reason, true
	}
	return 0, "", false
}

func matchEntries(entries []xfailEntry, goVersion, platform string, tc testCase) (bool, string) {
	for _, entry := range entries {
		if !entry.matches(goVersion, platform, tc) {
			continue
		}
		reason := entry.Reason
		if reason == "" {
			reason = entry.Case
		}
		return true, reason
	}
	return false, ""
}

func (entry xfailEntry) matches(goVersion, platform string, tc testCase) bool {
	return matchEntry(entry.Version, entry.Platform, entry.Directive, entry.Case, goVersion, platform, tc)
}

func (entry timeoutEntry) matches(goVersion, platform string, tc testCase) bool {
	return matchEntry(entry.Version, entry.Platform, entry.Directive, entry.Case, goVersion, platform, tc)
}

func matchEntry(version, platform, directive, casePattern, goVersion, goPlatform string, tc testCase) bool {
	if version != "" && !matchGoVersion(version, goVersion) {
		return false
	}
	if platform != "" && !matchPlatform(platform, goPlatform) {
		return false
	}
	if directive != "" && directive != tc.Directive {
		return false
	}
	if casePattern == "" {
		return true
	}
	ok, err := path.Match(casePattern, tc.RelPath)
	return err == nil && ok
}

func expectationPlatform(goos, goarch, windowsABI string) string {
	if goos == "windows" && (windowsABI == "msvc" || windowsABI == "mingw") {
		goos += "-" + windowsABI
	}
	return goos + "/" + goarch
}

func matchPlatform(want, got string) bool {
	if want == got {
		return true
	}
	switch got {
	case "J32-GoJS", "J32-Emscripten", "J64-Emscripten":
		return want == "js/wasm"
	case "W32-WASI":
		return want == "wasip1/wasm"
	}
	if strings.HasPrefix(got, "windows-msvc/") || strings.HasPrefix(got, "windows-mingw/") {
		_, arch, ok := strings.Cut(got, "/")
		return ok && want == "windows/"+arch
	}
	return false
}

func matchGoVersion(version, goVersion string) bool {
	if goVersion == version {
		return true
	}
	suffix, ok := strings.CutPrefix(goVersion, version)
	if !ok {
		return false
	}
	return strings.HasPrefix(suffix, ".") || strings.HasPrefix(suffix, "rc") || strings.HasPrefix(suffix, "beta")
}

func splitQuoted(s string) ([]string, error) {
	var args []string
	arg := make([]rune, len(s))
	escaped := false
	quoted := false
	quote := '\x00'
	i := 0
	for _, r := range s {
		switch {
		case escaped:
			escaped = false
		case r == '\\':
			escaped = true
			continue
		case quote != '\x00':
			if r == quote {
				quote = '\x00'
				continue
			}
		case r == '"' || r == '\'':
			quoted = true
			quote = r
			continue
		case unicode.IsSpace(r):
			if quoted || i > 0 {
				quoted = false
				args = append(args, string(arg[:i]))
				i = 0
			}
			continue
		}
		arg[i] = r
		i++
	}
	if quoted || i > 0 {
		args = append(args, string(arg[:i]))
	}
	if quote != '\x00' {
		return args, errors.New("unclosed quote")
	}
	return args, nil
}

func parseDirectiveOptions(directive string, args []string, defaultRunTimeout time.Duration) (directiveOptions, error) {
	opts := directiveOptions{
		Timeout:   defaultRunTimeout,
		WantError: directive == "errorcheck",
	}
	args = append([]string(nil), args...)
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "-1":
			opts.WantError = true
			args = args[1:]
		case "-0":
			opts.WantError = false
			args = args[1:]
		case "-s":
			opts.SingleFilePkgs = true
			args = args[1:]
		case "-t":
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for -t", directive)
			}
			secs, err := strconv.Atoi(args[1])
			if err != nil {
				return directiveOptions{}, fmt.Errorf("%s: invalid -t value %q: %w", directive, args[1], err)
			}
			opts.Timeout = time.Duration(secs) * time.Second
			args = args[2:]
		case "-goexperiment":
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for -goexperiment", directive)
			}
			opts.ExtraEnv = appendDirectiveEnv(opts.ExtraEnv, "GOEXPERIMENT", args[1])
			args = args[2:]
		case "-godebug":
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for -godebug", directive)
			}
			opts.ExtraEnv = appendDirectiveEnv(opts.ExtraEnv, "GODEBUG", args[1])
			args = args[2:]
		case "-gomodversion":
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for -gomodversion", directive)
			}
			opts.GoModVersion = args[1]
			args = args[2:]
		case "-gcflags", "-tags":
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for %s", directive, args[0])
			}
			opts.BuildFlags = append(opts.BuildFlags, args[0], args[1])
			args = args[2:]
		case "-ldflags":
			if usesCompilerFlags(directive) {
				opts.LinkerFlags = append(opts.LinkerFlags, args[1:]...)
				args = nil
				continue
			}
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for -ldflags", directive)
			}
			payload := []string{args[1]}
			args = args[2:]
			for len(args) > 0 && strings.HasPrefix(args[0], "-") {
				switch args[0] {
				case "-1", "-0", "-s", "-t", "-goexperiment", "-godebug", "-gomodversion", "-gcflags", "-tags", "-ldflags":
					goto doneLDFlags
				}
				payload = append(payload, args[0])
				args = args[1:]
			}
		doneLDFlags:
			opts.BuildFlags = append(opts.BuildFlags, "-ldflags", strings.Join(payload, " "))
		default:
			if usesCompilerFlags(directive) {
				opts.CompilerFlags = append(opts.CompilerFlags, args[0])
			} else {
				opts.BuildFlags = append(opts.BuildFlags, args[0])
			}
			args = args[1:]
		}
	}
	opts.ProgramArgs = append(opts.ProgramArgs, args...)
	return opts, nil
}

func usesCompilerFlags(directive string) bool {
	switch directive {
	case "compile", "errorcheck", "errorcheckandrundir", "rundir":
		return true
	default:
		return false
	}
}

func appendDirectiveEnv(env []string, key, value string) []string {
	kv := key + "=" + value
	for i, item := range env {
		if strings.HasPrefix(item, key+"=") {
			env[i] = item + "," + value
			return env
		}
	}
	return append(env, kv)
}

func runCompileCase(t *testing.T, repoRoot, goroot, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	stdout, stderr, exitCode, elapsed, err := runLLGOCompiler(repoRoot, goroot, llgoBin, tc, opts, false, buildTimeout)
	if err != nil {
		return commandFailure("llgo tool compile", elapsed, err, stdout, stderr, exitCode)
	}
	if exitCode != 0 {
		return commandFailure("llgo tool compile", elapsed, fmt.Errorf("compiler exited unsuccessfully"), stdout, stderr, exitCode)
	}
	return nil
}

func runErrorCheckCase(t *testing.T, repoRoot, goroot, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	stdout, stderr, exitCode, elapsed, err := runLLGOCompiler(repoRoot, goroot, llgoBin, tc, opts, true, buildTimeout)
	if err != nil {
		return commandFailure("llgo tool compile", elapsed, err, stdout, stderr, exitCode)
	}
	if opts.WantError && exitCode == 0 {
		return fmt.Errorf("llgo tool compile succeeded unexpectedly")
	}
	if !opts.WantError && exitCode != 0 {
		return commandFailure("llgo tool compile", elapsed, fmt.Errorf("compiler exited unsuccessfully"), stdout, stderr, exitCode)
	}
	output := append(append([]byte(nil), stdout...), stderr...)
	output = filterNoise(normalizeOutput(output))
	return checkExpectedErrors(string(output), tc.SourcePath(), tc.FileName)
}

func (tc testCase) SourcePath() string {
	return filepath.Join(tc.Dir, tc.FileName)
}

func runLLGOCompiler(repoRoot, goroot, llgoBin string, tc testCase, opts directiveOptions, errorCheck bool, timeout time.Duration) ([]byte, []byte, int, time.Duration, error) {
	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	sourcePath := tc.SourcePath()
	if strings.HasSuffix(filepath.Base(tc.Dir), ".dir") {
		sourcePath, err = stageNestedCompilerCase(ws.workDir, tc)
		if err != nil {
			return nil, nil, 0, 0, err
		}
	}
	// LLGo resolves imports from source and does not emit gc object files.
	// Keep the case's explicit flags, but do not synthesize gc-only options.
	args := []string{"tool", "compile", "-e"}
	if errorCheck {
		args = append(args, "-C", "-d=panic")
	}
	args = append(args, opts.CompilerFlags...)
	if errorCheck && !hasSSACheckFlag(opts.CompilerFlags) {
		args = append(args, "-d=ssa/check/on")
	}
	args = append(args, sourcePath)
	env := gorootTargetEnv(runnerEnv(repoRoot, goroot, ws.gopath, opts.ExtraEnv))
	return runProgram(ws.workDir, llgoBin, env, timeout, args...)
}

func stageNestedCompilerCase(workDir string, tc testCase) (string, error) {
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(tc.Dir)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || filepath.Ext(name) != ".go" {
			continue
		}
		src := filepath.Join(tc.Dir, name)
		targetDir := workDir
		if name != tc.FileName {
			targetDir = filepath.Join(workDir, strings.TrimSuffix(name, ".go"))
		}
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return "", err
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(targetDir, name), data, 0o644); err != nil {
			return "", err
		}
	}
	return filepath.Join(workDir, tc.FileName), nil
}

func hasSSACheckFlag(flags []string) bool {
	for _, compilerFlag := range flags {
		if strings.HasPrefix(compilerFlag, "-d=") && strings.Contains(compilerFlag, "ssa/check/") {
			return true
		}
	}
	return false
}

func runErrorCheckAndRunCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	srcDir := caseSourceDir(tc)
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	var goFiles []string
	for _, entry := range entries {
		if !entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") && filepath.Ext(entry.Name()) == ".go" {
			goFiles = append(goFiles, entry.Name())
		}
	}
	sort.Strings(goFiles)
	pkgs, err := groupDirPackages(srcDir, goFiles, opts.SingleFilePkgs)
	if err != nil {
		return err
	}
	if len(pkgs) == 0 {
		return fmt.Errorf("%s: no Go packages in %s", tc.RelPath, srcDir)
	}

	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	if err := stageRundirLayout(ws.workDir, srcDir, opts.SingleFilePkgs); err != nil {
		return err
	}
	modVersion, err := toolchainGoModVersion(goroot)
	if err != nil {
		return err
	}
	if err := ensureModuleWorkspace(ws.workDir, "test", modVersion); err != nil {
		return err
	}
	env := runnerEnv(repoRoot, goroot, ws.gopath, append(opts.ExtraEnv, "GO111MODULE=on"))
	compilerEnv := gorootTargetEnv(env)
	var diagnosticErrs []error
	for index, pkg := range pkgs {
		pkgDir := ws.workDir
		if pkg.name != "main" {
			pkgDir = filepath.Join(ws.workDir, pkg.dir)
		}
		// LLGo loads imports from source and does not consume gc object metadata.
		args := []string{"tool", "compile", "-e", "-C", "-d=panic"}
		args = append(args, opts.CompilerFlags...)
		var sources []diagnosticSource
		for _, fileName := range pkg.files {
			fullPath := filepath.Join(pkgDir, fileName)
			args = append(args, fullPath)
			sources = append(sources, diagnosticSource{full: fullPath, short: fileName})
		}
		stdout, stderr, exitCode, elapsed, runErr := runProgram(pkgDir, llgoBin, compilerEnv, buildTimeout, args...)
		expectFailure := opts.WantError && index == len(pkgs)-2
		if runErr != nil {
			diagnosticErrs = append(diagnosticErrs, commandFailure("llgo tool compile", elapsed, runErr, stdout, stderr, exitCode))
			continue
		}
		if expectFailure && exitCode == 0 {
			diagnosticErrs = append(diagnosticErrs, fmt.Errorf("%s: package %s compiled successfully, want failure", tc.RelPath, pkg.name))
		}
		if !expectFailure && exitCode != 0 {
			diagnosticErrs = append(diagnosticErrs, commandFailure("llgo tool compile", elapsed, fmt.Errorf("compiler exited unsuccessfully"), stdout, stderr, exitCode))
		}
		output := append(append([]byte(nil), stdout...), stderr...)
		output = filterNoise(normalizeOutput(output))
		if checkErr := checkExpectedErrorsForFiles(string(output), sources); checkErr != nil {
			diagnosticErrs = append(diagnosticErrs, fmt.Errorf("%s: package %s diagnostics: %w", tc.RelPath, pkg.name, checkErr))
		}
	}

	runErr := runBuildAndCompare(t, tc.RelPath, ws.workDir, ws.rootDir, env, goCmd, llgoBin, nil, nil, opts.ProgramArgs, buildTimeout, opts.Timeout)
	if runErr != nil {
		diagnosticErrs = append(diagnosticErrs, runErr)
	}
	return errors.Join(diagnosticErrs...)
}

func runSingleFileCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	goBin := gorootArtifactPath(ws.rootDir, "go", false)
	llgoOut := gorootArtifactPath(ws.rootDir, "llgo", true)
	metrics := caseMetrics{}
	sourceFiles, programArgs := splitSourceFiles(tc.FileName, opts.ProgramArgs)
	buildTarget := tc.FileName
	nestedDirCase := strings.HasSuffix(filepath.Base(tc.Dir), ".dir")
	extraEnv := append([]string{}, opts.ExtraEnv...)
	if nestedDirCase {
		preserveLayout, err := directoryHasSubdirectories(tc.Dir)
		if err != nil {
			return err
		}
		modulePath := "test"
		if preserveLayout {
			if err := overlayDir(ws.workDir, tc.Dir); err != nil {
				return err
			}
			modulePath = filepath.Base(tc.Dir)
		} else if err := stageRundirLayout(ws.workDir, tc.Dir, false); err != nil {
			return err
		}
		modVersion, err := toolchainGoModVersion(goroot)
		if err != nil {
			return err
		}
		if err := ensureModuleWorkspace(ws.workDir, modulePath, modVersion); err != nil {
			return err
		}
		extraEnv = append(extraEnv, "GO111MODULE=on")
		buildTarget = "."
	} else if len(sourceFiles) > 1 {
		if err := stageSelectedFiles(ws.workDir, tc.Dir, sourceFiles); err != nil {
			return err
		}
		buildTarget = "."
	} else {
		// Match the go command's named-file mode: files next to the selected
		// source are not part of the package. In particular, GOROOT/test keeps
		// generators such as cmplxdivide.c alongside unrelated run cases.
		if err := stageSelectedFiles(ws.workDir, tc.Dir, sourceFiles); err != nil {
			return err
		}
	}
	env := runnerEnv(repoRoot, goroot, ws.gopath, extraEnv)
	if !nestedDirCase && len(sourceFiles) == 1 {
		if count, err := normalizePrintConstants(filepath.Join(ws.workDir, sourceFiles[0]), targetGoArch(env)); err != nil {
			return err
		} else if count != 0 {
			t.Logf("made %d out-of-range print constants explicitly 64-bit for %s", count, targetGoArch(env))
		}
	}

	targetEnv := gorootTargetEnv(env)
	goBuildStdout, goBuildStderr, goBuildExit, goBuildDur, err := runProgram(ws.workDir, goCmd, baselineCgoEnv(targetEnv), buildTimeout, gorootBuildArgs(false, opts.BuildFlags, goBin, buildTarget)...)
	metrics.goBuild += goBuildDur
	if cmdErr := requireSuccessfulExit(err, goBuildExit); cmdErr != nil {
		return commandFailure("baseline go build", goBuildDur, cmdErr, goBuildStdout, goBuildStderr, goBuildExit)
	}
	if err := ensureBuiltBinary(goBin, "baseline go build"); err != nil {
		return err
	}
	llgoBuildStdout, llgoBuildStderr, llgoBuildExit, llgoBuildDur, err := runProgram(ws.workDir, llgoBin, targetEnv, buildTimeout, gorootBuildArgs(true, opts.BuildFlags, llgoOut, buildTarget)...)
	metrics.llgoBuild += llgoBuildDur
	if cmdErr := requireSuccessfulExit(err, llgoBuildExit); cmdErr != nil {
		return commandFailure("llgo build", llgoBuildDur, cmdErr, llgoBuildStdout, llgoBuildStderr, llgoBuildExit)
	}
	if err := ensureBuiltBinary(llgoOut, "llgo build"); err != nil {
		return err
	}

	runDir := ws.workDir
	if tc.Directive == "run" {
		runDir = filepath.Join(goroot, "test")
	}
	runEnv := restoreProcessEnv(append([]string{}, env...), "GO111MODULE")
	runEnv = restoreProcessEnv(runEnv, "GOPATH")
	goStdout, goStderr, goExit, goRunDur, err := runGOROOTArtifact(runDir, goBin, false, runEnv, opts.Timeout, programArgs...)
	metrics.goRun += goRunDur
	if cmdErr := requireSuccessfulExit(err, goExit); cmdErr != nil {
		return commandFailure("baseline go run", goRunDur, cmdErr, goStdout, goStderr, goExit)
	}
	llgoStdout, llgoStderr, llgoExit, llgoRunDur, err := runGOROOTArtifact(runDir, llgoOut, true, runEnv, opts.Timeout, programArgs...)
	metrics.llgoRun += llgoRunDur
	if cmdErr := requireSuccessfulExit(err, llgoExit); cmdErr != nil {
		return commandFailure("llgo run", llgoRunDur, cmdErr, llgoStdout, llgoStderr, llgoExit)
	}

	logSlowCase(t, tc.RelPath, metrics.goBuild, metrics.llgoBuild, metrics.goRun, metrics.llgoRun)
	return compareOutputs(goStdout, goStderr, goExit, llgoStdout, llgoStderr, llgoExit)
}

func runOutputCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	sourceFiles, programArgs := splitSourceFiles(tc.FileName, opts.ProgramArgs)
	env := runnerEnv(repoRoot, goroot, ws.gopath, opts.ExtraEnv)
	metrics := caseMetrics{}

	genWS, err := stageRunOutputWorkspace(ws, "go", tc.Dir, sourceFiles)
	if err != nil {
		return err
	}

	goModVersion, err := toolchainGoModVersion(goroot)
	if err != nil {
		return err
	}

	goGen, goGenRun, err := generateRunOutput(genWS, goCmd, env, sourceFiles, programArgs, opts.Timeout, false, "go", goModVersion)
	metrics.goRun += goGenRun
	if err != nil {
		return err
	}

	goWS, err := stageRunOutputWorkspace(ws, "go-generated", genWS.workDir, []string{goGen})
	if err != nil {
		return err
	}
	llgoWS, err := stageRunOutputWorkspace(ws, "llgo-generated", genWS.workDir, []string{goGen})
	if err != nil {
		return err
	}

	goStdout, goStderr, goExit, goBuildDur, goRunDur, err := runGeneratedProgram(goWS, goCmd, env, goGen, "go", buildTimeout, opts.Timeout)
	metrics.goBuild += goBuildDur
	metrics.goRun += goRunDur
	if err != nil {
		return err
	}
	llgoStdout, llgoStderr, llgoExit, llgoBuildDur, llgoRunDur, err := runGeneratedProgram(llgoWS, llgoBin, env, goGen, "llgo", buildTimeout, opts.Timeout)
	metrics.llgoBuild += llgoBuildDur
	metrics.llgoRun += llgoRunDur
	if err != nil {
		return err
	}

	logSlowCase(t, tc.RelPath, metrics.goBuild, metrics.llgoBuild, metrics.goRun, metrics.llgoRun)
	return compareOutputs(goStdout, goStderr, goExit, llgoStdout, llgoStderr, llgoExit)
}

func stageRunOutputWorkspace(base caseWorkspace, label, srcDir string, sourceFiles []string) (caseWorkspace, error) {
	workDir := filepath.Join(base.rootDir, label+"-work")
	if err := stageSelectedFiles(workDir, srcDir, sourceFiles); err != nil {
		return caseWorkspace{}, err
	}
	toolWS := base
	toolWS.workDir = workDir
	return toolWS, nil
}

func splitSourceFiles(entry string, args []string) ([]string, []string) {
	files := []string{entry}
	i := 0
	for i < len(args) {
		arg := filepath.Clean(args[i])
		if strings.HasSuffix(arg, ".go") && !filepath.IsAbs(arg) {
			files = append(files, arg)
			i++
			continue
		}
		break
	}
	return files, args[i:]
}

func runInDirCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, opts directiveOptions, buildTimeout time.Duration) error {
	t.Helper()
	srcDir := caseSourceDir(tc)
	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	if err := overlayDir(ws.workDir, srcDir); err != nil {
		return err
	}
	modVersion := opts.GoModVersion
	if modVersion == "" {
		modVersion = "1.14"
	}
	modName := filepath.Base(srcDir)
	if err := os.WriteFile(filepath.Join(ws.workDir, "go.mod"), []byte(fmt.Sprintf("module %s\ngo %s\n", modName, modVersion)), 0o644); err != nil {
		return err
	}
	env := runnerEnv(repoRoot, goroot, ws.gopath, append(opts.ExtraEnv, "GO111MODULE=on"))
	buildFlags := append([]string{}, opts.BuildFlags...)
	return runBuildAndCompare(t, tc.RelPath, ws.workDir, ws.rootDir, env, goCmd, llgoBin, buildFlags, buildFlags, opts.ProgramArgs, buildTimeout, opts.Timeout)
}

func runDirCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, opts directiveOptions, preserveLayout bool, buildTimeout time.Duration) error {
	t.Helper()
	srcDir := caseSourceDir(tc)
	ws, err := prepareCaseWorkspace(repoRoot)
	if err != nil {
		return err
	}
	if !*flagKeep {
		defer ws.cleanup()
	}
	if preserveLayout {
		if err := overlayDir(ws.workDir, srcDir); err != nil {
			return err
		}
	} else {
		if err := stageRundirLayout(ws.workDir, srcDir, opts.SingleFilePkgs); err != nil {
			return err
		}
	}
	modVersion, err := toolchainGoModVersion(goroot)
	if err != nil {
		return err
	}
	if err := ensureModuleWorkspace(ws.workDir, "test", modVersion); err != nil {
		return err
	}
	extraEnv := append([]string{}, opts.ExtraEnv...)
	extraEnv = append(extraEnv, "GO111MODULE=on")
	env := runnerEnv(repoRoot, goroot, ws.gopath, extraEnv)
	goBuildFlags, llgoBuildFlags := directoryBuildFlags(opts)
	return runBuildAndCompare(t, tc.RelPath, ws.workDir, ws.rootDir, env, goCmd, llgoBin, goBuildFlags, llgoBuildFlags, opts.ProgramArgs, buildTimeout, opts.Timeout)
}

func directoryBuildFlags(opts directiveOptions) (goFlags, llgoFlags []string) {
	goFlags = append(goFlags, opts.BuildFlags...)
	llgoFlags = append(llgoFlags, opts.BuildFlags...)
	if len(opts.CompilerFlags) != 0 {
		value := strings.Join(opts.CompilerFlags, " ")
		goFlags = append(goFlags, "-gcflags="+value)
		llgoFlags = append(llgoFlags, "-gcflags="+value)
	}
	if len(opts.LinkerFlags) != 0 {
		value := strings.Join(opts.LinkerFlags, " ")
		goFlags = append(goFlags, "-ldflags="+value)
		llgoFlags = append(llgoFlags, "-ldflags="+value)
	}
	return goFlags, llgoFlags
}

func runBuildAndCompare(t *testing.T, casePath, workDir, rootDir string, env []string, goCmd, llgoBin string, goBuildFlags, llgoBuildFlags, programArgs []string, buildTimeout, runTimeout time.Duration) error {
	t.Helper()
	goBin := gorootArtifactPath(rootDir, "go", false)
	llgoOut := gorootArtifactPath(rootDir, "llgo", true)
	metrics := caseMetrics{}
	targetEnv := gorootTargetEnv(env)

	goBuildStdout, goBuildStderr, goBuildExit, goBuildDur, err := runProgram(workDir, goCmd, baselineCgoEnv(targetEnv), buildTimeout, gorootBuildArgs(false, goBuildFlags, goBin, ".")...)
	metrics.goBuild += goBuildDur
	if cmdErr := requireSuccessfulExit(err, goBuildExit); cmdErr != nil {
		return commandFailure("baseline go build", goBuildDur, cmdErr, goBuildStdout, goBuildStderr, goBuildExit)
	}
	if err := ensureBuiltBinary(goBin, "baseline go build"); err != nil {
		return err
	}
	llgoBuildFlags = gorootWasmCaseBuildFlags(casePath, llgoBuildFlags)
	llgoBuildStdout, llgoBuildStderr, llgoBuildExit, llgoBuildDur, err := runProgram(workDir, llgoBin, targetEnv, buildTimeout, gorootBuildArgs(true, llgoBuildFlags, llgoOut, ".")...)
	metrics.llgoBuild += llgoBuildDur
	if cmdErr := requireSuccessfulExit(err, llgoBuildExit); cmdErr != nil {
		return commandFailure("llgo build", llgoBuildDur, cmdErr, llgoBuildStdout, llgoBuildStderr, llgoBuildExit)
	}
	if err := ensureBuiltBinary(llgoOut, "llgo build"); err != nil {
		return err
	}

	goStdout, goStderr, goExit, goRunDur, err := runGOROOTArtifact(workDir, goBin, false, env, runTimeout, programArgs...)
	metrics.goRun += goRunDur
	if cmdErr := requireSuccessfulExit(err, goExit); cmdErr != nil {
		return commandFailure("baseline go run", goRunDur, cmdErr, goStdout, goStderr, goExit)
	}
	llgoStdout, llgoStderr, llgoExit, llgoRunDur, err := runGOROOTArtifact(workDir, llgoOut, true, env, runTimeout, programArgs...)
	metrics.llgoRun += llgoRunDur
	if cmdErr := requireSuccessfulExit(err, llgoExit); cmdErr != nil {
		return commandFailure("llgo run", llgoRunDur, cmdErr, llgoStdout, llgoStderr, llgoExit)
	}

	logSlowCase(t, casePath, metrics.goBuild, metrics.llgoBuild, metrics.goRun, metrics.llgoRun)
	return compareOutputs(goStdout, goStderr, goExit, llgoStdout, llgoStderr, llgoExit)
}

func compareOutputs(goStdout, goStderr []byte, goExit int, llgoStdout, llgoStderr []byte, llgoExit int) error {
	goStdout = normalizeOutput(goStdout)
	goStderr = normalizeOutput(goStderr)
	llgoStdout = normalizeOutput(filterNoise(llgoStdout))
	llgoStderr = normalizeOutput(filterNoise(llgoStderr))
	if !bytes.Equal(llgoStdout, goStdout) {
		return fmt.Errorf("stdout mismatch\nllgo:\n%s\n\ngo:\n%s", llgoStdout, goStdout)
	}
	if !bytes.Equal(llgoStderr, goStderr) {
		return fmt.Errorf("stderr mismatch\nllgo:\n%s\n\ngo:\n%s", llgoStderr, goStderr)
	}
	if llgoExit != goExit {
		return fmt.Errorf("exit code mismatch: llgo=%d go=%d", llgoExit, goExit)
	}
	return nil
}

func directoryHasSubdirectories(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			return true, nil
		}
	}
	return false, nil
}

func caseSourceDir(tc testCase) string {
	base := strings.TrimSuffix(tc.FileName, filepath.Ext(tc.FileName)) + ".dir"
	return filepath.Join(tc.Dir, base)
}

func generateRunOutput(ws caseWorkspace, tool string, env []string, sourceFiles, programArgs []string, timeout time.Duration, packageRun bool, label, goModVersion string) (string, time.Duration, error) {
	if packageRun {
		if err := ensureModuleWorkspace(ws.workDir, "llgo-goroot-runoutput", goModVersion); err != nil {
			return "", 0, err
		}
		env = upsertEnv(env, "GO111MODULE=on")
	}
	args := []string{"run"}
	if packageRun {
		args = append(args, ".")
	} else {
		args = append(args, sourceFiles...)
	}
	args = append(args, programArgs...)
	stdout, stderr, exitCode, runDur, err := runProgram(
		ws.workDir,
		tool,
		env,
		timeout,
		args...,
	)
	if cmdErr := requireSuccessfulExit(err, exitCode); cmdErr != nil {
		return "", runDur, commandFailure(label+" generate run", runDur, cmdErr, stdout, stderr, exitCode)
	}
	genBase := label + "_tmp__.go"
	genFile := filepath.Join(ws.workDir, genBase)
	if err := os.WriteFile(genFile, stdout, 0o644); err != nil {
		return "", runDur, err
	}
	return genBase, runDur, nil
}

func ensureModuleWorkspace(dir, modulePath, goVersion string) error {
	modFile := filepath.Join(dir, "go.mod")
	if _, err := os.Stat(modFile); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data := fmt.Sprintf("module %s\ngo %s\n", modulePath, goVersion)
	return os.WriteFile(modFile, []byte(data), 0o644)
}

func toolchainGoModVersion(goroot string) (string, error) {
	data, err := os.ReadFile(filepath.Join(goroot, "VERSION"))
	if err != nil {
		return "", fmt.Errorf("read %s/VERSION: %w", goroot, err)
	}
	version := strings.TrimSpace(string(data))
	version = strings.TrimPrefix(version, "devel ")
	version = strings.TrimPrefix(version, "go")
	if version == "" {
		return "", fmt.Errorf("parse %s/VERSION: empty version", goroot)
	}
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return "", fmt.Errorf("parse %s/VERSION: unexpected version %q", goroot, string(data))
	}
	return parts[0] + "." + parts[1], nil
}

func runGeneratedProgram(ws caseWorkspace, tool string, env []string, fileName, label string, buildTimeout, runTimeout time.Duration) ([]byte, []byte, int, time.Duration, time.Duration, error) {
	isLLGO := label == "llgo"
	out := gorootArtifactPath(ws.rootDir, label+"-generated", isLLGO)
	buildEnv := gorootTargetEnv(env)
	if !isLLGO {
		buildEnv = baselineCgoEnv(buildEnv)
	}
	buildStdout, buildStderr, buildExit, buildDur, err := runProgram(ws.workDir, tool, buildEnv, buildTimeout, gorootBuildArgs(isLLGO, nil, out, fileName)...)
	if cmdErr := requireSuccessfulExit(err, buildExit); cmdErr != nil {
		return nil, nil, 0, buildDur, 0, commandFailure(label+" generated build", buildDur, cmdErr, buildStdout, buildStderr, buildExit)
	}
	if err := ensureBuiltBinary(out, label+" generated build"); err != nil {
		return nil, nil, 0, buildDur, 0, err
	}
	stdout, stderr, exitCode, runDur, err := runGOROOTArtifact(ws.workDir, out, isLLGO, env, runTimeout)
	if cmdErr := requireSuccessfulExit(err, exitCode); cmdErr != nil {
		return nil, nil, 0, buildDur, runDur, commandFailure(label+" generated run", runDur, cmdErr, stdout, stderr, exitCode)
	}
	return stdout, stderr, exitCode, buildDur, runDur, nil
}

func overlayDir(dstRoot, srcRoot string) error {
	dstRoot = filepath.Clean(dstRoot)
	if err := os.MkdirAll(dstRoot, 0o777); err != nil {
		return err
	}
	srcRoot, err := filepath.Abs(srcRoot)
	if err != nil {
		return err
	}
	return filepath.WalkDir(srcRoot, func(srcPath string, d fs.DirEntry, err error) error {
		if err != nil || srcPath == srcRoot {
			return err
		}
		suffix := strings.TrimPrefix(srcPath, srcRoot)
		for len(suffix) > 0 && suffix[0] == filepath.Separator {
			suffix = suffix[1:]
		}
		dstPath := filepath.Join(dstRoot, suffix)
		var info fs.FileInfo
		if d.Type()&os.ModeSymlink != 0 {
			info, err = os.Stat(srcPath)
		} else {
			info, err = d.Info()
		}
		if err != nil {
			return err
		}
		perm := info.Mode() & os.ModePerm
		if info.IsDir() {
			return os.MkdirAll(dstPath, perm|0o200)
		}
		if err := os.Symlink(srcPath, dstPath); err == nil {
			return nil
		}
		src, err := os.Open(srcPath)
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err != nil {
			return err
		}
		_, err = io.Copy(dst, src)
		if closeErr := dst.Close(); err == nil {
			err = closeErr
		}
		return err
	})
}

func stageSelectedFiles(dstRoot, srcRoot string, files []string) error {
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return err
	}
	for _, name := range files {
		clean := filepath.Clean(name)
		if filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("unsupported relative source path %q", name)
		}
		srcPath := filepath.Join(srcRoot, clean)
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dstRoot, clean)
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dstPath, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

type dirPackage struct {
	name  string
	files []string
	dir   string
}

func stageRundirLayout(dstRoot, srcRoot string, singleFilePkgs bool) error {
	entries, err := os.ReadDir(srcRoot)
	if err != nil {
		return err
	}
	var goFiles []string
	var auxFiles []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		switch filepath.Ext(name) {
		case ".go":
			goFiles = append(goFiles, name)
		case ".s":
			auxFiles = append(auxFiles, name)
		}
	}
	sort.Strings(goFiles)
	sort.Strings(auxFiles)
	pkgs, err := groupDirPackages(srcRoot, goFiles, singleFilePkgs)
	if err != nil {
		return err
	}
	hasMissingBody := false
	for _, pkg := range pkgs {
		targetDir := dstRoot
		if pkg.name != "main" {
			targetDir = filepath.Join(dstRoot, pkg.dir)
		}
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return err
		}
		for _, fileName := range pkg.files {
			data, err := os.ReadFile(filepath.Join(srcRoot, fileName))
			if err != nil {
				return err
			}
			data, err = rewriteRelativeImports(data, "test")
			if err != nil {
				return err
			}
			missingBody, err := sourceHasMissingFunctionBody(data)
			if err != nil {
				return err
			}
			hasMissingBody = hasMissingBody || missingBody
			if err := os.WriteFile(filepath.Join(targetDir, stagedRundirFileName(fileName)), data, 0o644); err != nil {
				return err
			}
		}
	}
	for _, name := range auxFiles {
		data, err := os.ReadFile(filepath.Join(srcRoot, name))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dstRoot, name), data, 0o644); err != nil {
			return err
		}
	}
	if hasMissingBody && len(auxFiles) == 0 {
		if err := os.WriteFile(filepath.Join(dstRoot, "testdir_empty.s"), nil, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func stagedRundirFileName(name string) string {
	if strings.HasSuffix(name, "_test.go") {
		return strings.TrimSuffix(name, "_test.go") + "_testdir.go"
	}
	return name
}

func sourceHasMissingFunctionBody(src []byte) (bool, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, 0)
	if err != nil {
		return false, err
	}
	missing := false
	ast.Inspect(file, func(node ast.Node) bool {
		if decl, ok := node.(*ast.FuncDecl); ok && decl.Body == nil {
			missing = true
			return false
		}
		return !missing
	})
	return missing, nil
}

func groupDirPackages(srcRoot string, goFiles []string, singleFilePkgs bool) ([]dirPackage, error) {
	var pkgs []dirPackage
	indexByName := map[string]int{}
	for _, name := range goFiles {
		pkgName, err := getPackageNameFromSource(filepath.Join(srcRoot, name))
		if err != nil {
			return nil, err
		}
		if singleFilePkgs {
			pkgs = append(pkgs, dirPackage{name: pkgName, files: []string{name}, dir: strings.TrimSuffix(name, ".go")})
			continue
		}
		if i, ok := indexByName[pkgName]; ok {
			pkgs[i].files = append(pkgs[i].files, name)
			continue
		}
		pkgs = append(pkgs, dirPackage{name: pkgName, files: []string{name}, dir: strings.TrimSuffix(name, ".go")})
		indexByName[pkgName] = len(pkgs) - 1
	}
	return pkgs, nil
}

func getPackageNameFromSource(filePath string) (string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, nil, parser.PackageClauseOnly)
	if err != nil {
		return "", err
	}
	return file.Name.Name, nil
}

func rewriteRelativeImports(src []byte, modulePath string) ([]byte, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	changed := false
	for _, imp := range file.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(p, "./") {
			imp.Path.Value = strconv.Quote(path.Join(modulePath, strings.TrimPrefix(p, "./")))
			changed = true
		}
	}
	if !changed {
		return src, nil
	}
	var out bytes.Buffer
	if err := format.Node(&out, fset, file); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func ensureBuiltBinary(path, step string) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s succeeded but did not produce %s", step, path)
		}
		return fmt.Errorf("%s output %s: %w", step, path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%s produced directory %s, want executable file", step, path)
	}
	return nil
}
