package goroot

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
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
	flagWorkers       = flag.Int("workers", 0, "maximum concurrent GOROOT cases (0 selects a bounded host default; 1 runs sequentially)")
)

var writeCaseResultMu sync.Mutex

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
	started    int
	completed  int
	active     map[string]time.Time
	suiteStart time.Time
	done       bool
}

func startGorootProgress(total int, interval time.Duration) (*gorootProgress, func()) {
	progress := &gorootProgress{
		total:      total,
		active:     make(map[string]time.Time),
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
	if index > p.started {
		p.started = index
	}
	p.active[casePath] = time.Now()
	p.done = false
	p.mu.Unlock()
	fmt.Fprintf(os.Stderr, "goroot case START %d/%d: %s\n", index, p.total, casePath)
}

func (p *gorootProgress) FinishCase(casePath string) {
	p.mu.Lock()
	start, ok := p.active[casePath]
	if !ok {
		p.mu.Unlock()
		return
	}
	delete(p.active, casePath)
	p.completed++
	elapsed := time.Since(start)
	completed := p.completed
	total := p.total
	p.done = completed >= total
	p.mu.Unlock()

	fmt.Fprintf(os.Stderr, "goroot case END %d/%d: %s (%s)\n", completed, total, casePath, elapsed.Round(time.Millisecond))
}

func (p *gorootProgress) Log() {
	p.mu.Lock()
	completed := p.completed
	total := p.total
	totalElapsed := time.Since(p.suiteStart)
	done := p.done
	var oldestPath string
	var oldestStart time.Time
	nActive := len(p.active)
	for path, st := range p.active {
		if oldestPath == "" || st.Before(oldestStart) {
			oldestPath = path
			oldestStart = st
		}
	}
	p.mu.Unlock()

	if done {
		return
	}
	if nActive == 0 {
		fmt.Fprintf(os.Stderr, "goroot runner progress: waiting for next case after %s (%d/%d done)\n", totalElapsed.Round(time.Second), completed, total)
		return
	}
	fmt.Fprintf(os.Stderr, "goroot runner progress: %d/%d done (%d active, oldest %s for %s), total %s\n", completed, total, nActive, oldestPath, time.Since(oldestStart).Round(time.Second), totalElapsed.Round(time.Second))
}

func defaultGorootWorkers() int {
	if *flagWorkers > 0 {
		return *flagWorkers
	}
	if runtime.GOOS == "windows" {
		return 2
	}
	w := runtime.GOMAXPROCS(0) / 2
	if w < 2 {
		w = 2
	}
	if w > 6 {
		w = 6
	}
	return w
}

func isExclusiveGorootCase(tc testCase, hasTimeoutOverride bool) bool {
	if hasTimeoutOverride {
		return true
	}
	base := filepath.Base(tc.RelPath)
	switch base {
	case "rangegen.go", "gcgort.go", "stackobj.go", "stackobj2.go", "stackobj3.go":
		return true
	}
	return strings.HasPrefix(base, "stress")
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
	stdlibImportCfg := writeStdlibImportCfg(t, goCmd)

	llgoBin := *flagLLGO
	if llgoBin == "" {
		llgoBin = buildLLGOBinary(t, repoRoot, goCmd)
	}

	workers := defaultGorootWorkers()
	var (
		caseGate sync.RWMutex
		sem      = make(chan struct{}, workers)
	)

	fmt.Fprintf(os.Stderr, "goroot=%s goversion=%s platform=%s wasm_profile=%s shard=%d/%d cases=%d workers=%d directive_mode=%s\n", goroot, envInfo.GOVERSION, targetPlatform, *flagWasmProfile, *flagShardI, *flagShardN, len(cases), workers, mode.Name)
	progress, stopProgress := startGorootProgress(len(cases), *flagProgress)
	defer stopProgress()
	t.Run("cases", func(t *testing.T) {
		for i, tc := range cases {
			i := i
			tc := tc
			t.Run(tc.RelPath, func(t *testing.T) {
				if workers > 1 {
					t.Parallel()
				}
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
				timeout, timeoutReason, hasTimeout := xfails.MatchTimeout(envInfo.GOVERSION, targetPlatform, tc)
				if hasTimeout {
					runTimeout = timeout
					t.Logf("using timeout override %s: %s", timeout, timeoutReason)
				}
				buildTimeout := effectiveBuildTimeout(*flagBuildTO, runTimeout)

				if workers > 1 {
					if isExclusiveGorootCase(tc, hasTimeout) {
						caseGate.Lock()
						defer caseGate.Unlock()
					} else {
						sem <- struct{}{}
						defer func() { <-sem }()
						caseGate.RLock()
						defer caseGate.RUnlock()
					}
				}
				progress.StartCase(i+1, tc.RelPath)
				defer progress.FinishCase(tc.RelPath)

				err := runCaseWithImportCfg(t, repoRoot, goroot, goCmd, llgoBin, stdlibImportCfg, tc, buildTimeout, runTimeout)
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
	})
}

func targetLayoutSkip(targetPlatform string, tc testCase) string {
	if tc.Directive == "run" && tc.RelPath == "nilptr.go" {
		switch targetPlatform {
		case "darwin/amd64":
			return "nilptr.go requires dummy below 256 MiB, but LLD's 64-bit Mach-O image starts at 4 GiB; TestNilArrayPointerSlicesPanic and TestNilGlobalPointerLoadsPanic cover the nil semantics without that layout precondition"
		case "linux/amd64":
			return "nilptr.go requires dummy below 256 MiB, but default Linux/amd64 PIE executables load above 256 MiB under ASLR; TestNilArrayPointerSlicesPanic and TestNilGlobalPointerLoadsPanic cover the nil semantics without that layout precondition"
		}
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
	writeCaseResultMu.Lock()
	defer writeCaseResultMu.Unlock()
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
