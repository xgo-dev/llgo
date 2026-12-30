//go:build !llgo

package buildcache_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

type buildTelemetry struct {
	planCacheHit        bool
	depSummariesDecoded int
	pkgsLoaded          int
	pkgsFrontend        int
	cgusRebuilt         int
	cgusCacheHit        int
	relinked            bool
	raw                 string
}

type traceEvent struct {
	Name string         `json:"name"`
	Cat  string         `json:"cat"`
	Ph   string         `json:"ph"`
	Args map[string]any `json:"args"`
}

func resolveLLGO(t *testing.T) string {
	t.Helper()
	if env := strings.TrimSpace(os.Getenv("LLGO")); env != "" {
		return env
	}
	if bin, err := exec.LookPath("llgo"); err == nil {
		return bin
	}
	t.Skip("LLGO env var not set and llgo binary not found on PATH")
	return ""
}

func parseTelemetry(t *testing.T, stderr string) buildTelemetry {
	t.Helper()
	var line string
	for _, l := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "llgo: plan_cache_hit=") {
			line = strings.TrimSpace(l)
			break
		}
	}
	if line == "" {
		t.Fatalf("missing llgo -v telemetry line in stderr:\n%s", stderr)
	}
	out := buildTelemetry{raw: line}
	for _, field := range strings.Fields(strings.TrimPrefix(line, "llgo:")) {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch {
		case k == "plan_cache_hit":
			out.planCacheHit = v == "true"
		case k == "dep_summaries_decoded":
			out.depSummariesDecoded, _ = strconv.Atoi(v)
		case k == "pkgs_loaded":
			out.pkgsLoaded, _ = strconv.Atoi(v)
		case strings.HasPrefix(k, "pkgs_") && strings.HasSuffix(k, "2"):
			out.pkgsFrontend, _ = strconv.Atoi(v)
		case k == "cgus_rebuilt":
			out.cgusRebuilt, _ = strconv.Atoi(v)
		case k == "cgus_cache_hit":
			out.cgusCacheHit, _ = strconv.Atoi(v)
		case k == "relinked":
			out.relinked = v == "true"
		}
	}
	return out
}

func loadTraceEvents(t *testing.T, tracePath string) []traceEvent {
	t.Helper()
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace %s: %v", tracePath, err)
	}
	var events []traceEvent
	if err := json.Unmarshal(raw, &events); err != nil {
		var wrapped struct {
			TraceEvents []traceEvent `json:"traceEvents"`
		}
		if wErr := json.Unmarshal(raw, &wrapped); wErr != nil {
			t.Fatalf("decode trace %s: %v (wrapped: %v)", tracePath, err, wErr)
		}
		events = wrapped.TraceEvents
	}
	return events
}

// frontendBuiltPkgs returns packages that executed GoIR compilation in trace
// events (spans carrying args.pkg whose name ends with ":"+pkg and is not
// a codegen/lower/midend/cgo/asm span).
func frontendBuiltPkgs(events []traceEvent) map[string]int {
	counts := make(map[string]int)
	for _, ev := range events {
		if ev.Ph != "X" || ev.Args == nil {
			continue
		}
		pkg, _ := ev.Args["pkg"].(string)
		if pkg == "" || !strings.HasSuffix(ev.Name, ":"+pkg) {
			continue
		}
		prefix := strings.TrimSuffix(ev.Name, ":"+pkg)
		if strings.HasSuffix(prefix, "2") {
			counts[pkg]++
		}
	}
	return counts
}

func llvmCompiledPkgs(events []traceEvent) map[string]int {
	counts := make(map[string]int)
	for _, ev := range events {
		if ev.Ph != "X" || !strings.HasPrefix(ev.Name, "llvm:") {
			continue
		}
		if ev.Args != nil {
			if pkg, _ := ev.Args["pkg"].(string); pkg != "" {
				counts[pkg]++
				continue
			}
		}
		counts[strings.TrimPrefix(ev.Name, "llvm:")]++
	}
	return counts
}

func runLLGO(t *testing.T, llgoBin, dir string, args ...string) (string, string) {
	t.Helper()
	cmd := exec.Command(llgoBin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("llgo %v failed in %s: %v\nstdout:\n%s\nstderr:\n%s",
			args, dir, err, stdout.String(), stderr.String())
	}
	return stdout.String(), stderr.String()
}

func runBin(t *testing.T, binPath string) string {
	t.Helper()
	out, err := exec.Command(binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("exec %s failed: %v\n%s", binPath, err, out)
	}
	return strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n"))
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exeName(base string) string {
	if runtime.GOOS == "windows" {
		return base + ".exe"
	}
	return base
}

func sharedCacheDir(t *testing.T) string {
	t.Helper()
	if env := strings.TrimSpace(os.Getenv("LLGO_CACHE")); env != "" {
		return env
	}
	return filepath.Join(t.TempDir(), "cache")
}

func TestDAGCacheColdWarmForceAndRecover(t *testing.T) {
	llgoBin := resolveLLGO(t)
	fixtureDir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	// Use a dedicated cache dir so the cold build assertion is deterministic
	// even when invoked with a pre-warmed LLGO_CACHE.
	cacheDir := filepath.Join(t.TempDir(), "cache")
	binPath := filepath.Join(t.TempDir(), exeName("buildcache"))

	const wantOut = "dep1.Add(1,2) = 3\ndep2.Double(1,2) = 6\ndep3.Triple(1,2) = 9\nMessages: dep1, dep2:dep1, dep3:dep1"

	// 1. Cold build populates L1/L2/Plan/L3/L4 caches and verifies recover cache fixture.
	_, coldErr := runLLGO(t, llgoBin, fixtureDir, "build", "-O2", "-v", "-cache-dir="+cacheDir, "-o", binPath, ".")
	cold := parseTelemetry(t, coldErr)
	if cold.planCacheHit || cold.cgusRebuilt == 0 || !cold.relinked {
		t.Fatalf("cold build telemetry unexpected: %s", cold.raw)
	}
	if got := runBin(t, binPath); got != wantOut {
		t.Fatalf("cold output = %q, want %q", got, wantOut)
	}

	// 2. Warm no-op rebuild hits all cache tiers with zero recompilation or relinking.
	_, warmErr := runLLGO(t, llgoBin, fixtureDir, "build", "-O2", "-v", "-cache-dir="+cacheDir, "-o", binPath, ".")
	warm := parseTelemetry(t, warmErr)
	if !warm.planCacheHit || warm.depSummariesDecoded != 0 || warm.pkgsFrontend != 0 ||
		warm.cgusRebuilt != 0 || warm.cgusCacheHit == 0 || warm.relinked {
		t.Fatalf("warm no-op build did not hit full cache: %s", warm.raw)
	}
	if got := runBin(t, binPath); got != wantOut {
		t.Fatalf("warm output = %q, want %q", got, wantOut)
	}

	// 3. Force rebuild (-a) bypasses cached artifacts and relinks cleanly.
	_, forceErr := runLLGO(t, llgoBin, fixtureDir, "build", "-a", "-O2", "-v", "-cache-dir="+cacheDir, "-o", binPath, ".")
	forced := parseTelemetry(t, forceErr)
	if forced.cgusRebuilt == 0 || !forced.relinked {
		t.Fatalf("-a force rebuild did not rebuild artifacts: %s", forced.raw)
	}
	if got := runBin(t, binPath); got != wantOut {
		t.Fatalf("forced output = %q, want %q", got, wantOut)
	}
}

func TestDAGCacheExportHashEarlyCutoff(t *testing.T) {
	llgoBin := resolveLLGO(t)
	modDir := t.TempDir()
	cacheDir := sharedCacheDir(t)
	binPath := filepath.Join(t.TempDir(), exeName("cutoff"))

	writeFile(t, modDir, "go.mod", "module example.com/cutoff\n\ngo 1.24\n")
	writeFile(t, modDir, "pkgb/pkgb.go", `package pkgb

//go:noinline
func Compute(x int) int {
	return x + 10
}
`)
	writeFile(t, modDir, "pkga/pkga.go", `package pkga

import "example.com/cutoff/pkgb"

//go:noinline
func Run(x int) int {
	return pkgb.Compute(x) * 2
}
`)
	writeFile(t, modDir, "main.go", `package main

import (
	"fmt"

	"example.com/cutoff/pkga"
)

func main() {
	fmt.Println(pkga.Run(5))
}
`)

	// Initial cold build + warm confirmation.
	_, _ = runLLGO(t, llgoBin, modDir, "build", "-O2", "-v", "-cache-dir="+cacheDir, "-o", binPath, ".")
	if got := runBin(t, binPath); got != "30" {
		t.Fatalf("initial output = %q, want 30", got)
	}

	// Positive control: modify pkgb.Compute body ONLY (same exported signature).
	// ExportHash stays identical so dependent pkga and main MUST NOT recompile L1/L2.
	writeFile(t, modDir, "pkgb/pkgb.go", `package pkgb

//go:noinline
func Compute(x int) int {
	y := x + 20
	return y + 1
}
`)
	posTrace := filepath.Join(t.TempDir(), "pos_trace.json")
	_, posErr := runLLGO(t, llgoBin, modDir, "build", "-O2", "-v",
		"-cache-dir="+cacheDir, "-debug-trace="+posTrace, "-o", binPath, ".")
	pos := parseTelemetry(t, posErr)
	posFront := frontendBuiltPkgs(loadTraceEvents(t, posTrace))
	if pos.pkgsFrontend != 1 {
		t.Fatalf("positive early-cutoff expected exactly 1 package frontend rebuild (pkgb), got %d (%s); trace=%v",
			pos.pkgsFrontend, pos.raw, posFront)
	}
	if posFront["example.com/cutoff/pkgb"] != 1 {
		t.Fatalf("positive early-cutoff expected pkgb in frontend trace, got %v", posFront)
	}
	if posFront["example.com/cutoff/pkga"] != 0 || posFront["example.com/cutoff"] != 0 {
		t.Fatalf("positive early-cutoff unnecessarily recompiled dependent pkga/main: %v", posFront)
	}
	if pos.cgusRebuilt != 1 || pos.cgusCacheHit == 0 || !pos.relinked {
		t.Fatalf("positive early-cutoff expected only pkgb CGU rebuilt: %s", pos.raw)
	}
	if got := runBin(t, binPath); got != "52" {
		t.Fatalf("positive early-cutoff output = %q, want 52", got)
	}

	// Negative control: change pkgb's exported API (add exported symbol) without
	// editing pkga or main. pkgb's ExportHash MUST change and force pkga to
	// recompile frontend L1/L2.
	writeFile(t, modDir, "pkgb/pkgb.go", `package pkgb

//go:noinline
func Compute(x int) int {
	y := x + 20
	return y + 1
}

//go:noinline
func Extra(x int) int {
	return x * 3
}
`)
	negTrace := filepath.Join(t.TempDir(), "neg_trace.json")
	_, negErr := runLLGO(t, llgoBin, modDir, "build", "-O2", "-v",
		"-cache-dir="+cacheDir, "-debug-trace="+negTrace, "-o", binPath, ".")
	neg := parseTelemetry(t, negErr)
	negFront := frontendBuiltPkgs(loadTraceEvents(t, negTrace))
	if neg.pkgsFrontend < 2 {
		t.Fatalf("negative early-cutoff expected >=2 frontend rebuilds (pkgb + pkga), got %d (%s); trace=%v",
			neg.pkgsFrontend, neg.raw, negFront)
	}
	if negFront["example.com/cutoff/pkgb"] == 0 || negFront["example.com/cutoff/pkga"] == 0 {
		t.Fatalf("negative early-cutoff expected both pkgb and pkga to recompile frontend, got %v", negFront)
	}
	if got := runBin(t, binPath); got != "52" {
		t.Fatalf("negative early-cutoff output = %q, want 52", got)
	}
}

func TestDAGCacheMultiPkgTestSharedDepReuse(t *testing.T) {
	llgoBin := resolveLLGO(t)
	modDir := t.TempDir()
	cacheDir := sharedCacheDir(t)

	writeFile(t, modDir, "go.mod", "module example.com/testreuse\n\ngo 1.24\n")
	writeFile(t, modDir, "shared/shared.go", `package shared

import "fmt"

//go:noinline
func FormatSum(a, b int) string {
	return fmt.Sprintf("%d+%d=%d", a, b, a+b)
}
`)
	writeFile(t, modDir, "alpha/alpha_test.go", `package alpha

import (
	"testing"

	"example.com/testreuse/shared"
)

func TestAlpha(t *testing.T) {
	if got := shared.FormatSum(2, 3); got != "2+3=5" {
		t.Fatalf("got %q", got)
	}
}
`)
	writeFile(t, modDir, "beta/beta_test.go", `package beta

import (
	"testing"

	"example.com/testreuse/shared"
)

func TestBeta(t *testing.T) {
	if got := shared.FormatSum(10, 20); got != "10+20=30" {
		t.Fatalf("got %q", got)
	}
}
`)

	traceBoth := filepath.Join(t.TempDir(), "multi_test_trace.json")
	outBoth, _ := runLLGO(t, llgoBin, modDir, "test", "-count=1",
		"-cache-dir="+cacheDir, "-debug-trace="+traceBoth, "./alpha", "./beta")
	if !strings.Contains(outBoth, "example.com/testreuse/alpha") || !strings.Contains(outBoth, "example.com/testreuse/beta") {
		t.Fatalf("multi-package llgo test missing ok lines:\n%s", outBoth)
	}
	compiledCold := llvmCompiledPkgs(loadTraceEvents(t, traceBoth))
	if compiledCold["example.com/testreuse/shared"] > 1 {
		t.Fatalf("shared dep compiled %d times across multi-pkg llgo test (expected L3 reuse <=1): %v",
			compiledCold["example.com/testreuse/shared"], compiledCold)
	}

	// Second run must reuse cached L3 objects for shared dep and both test packages.
	traceWarm := filepath.Join(t.TempDir(), "multi_test_warm.json")
	outWarm, _ := runLLGO(t, llgoBin, modDir, "test", "-count=1",
		"-cache-dir="+cacheDir, "-debug-trace="+traceWarm, "./alpha", "./beta")
	if !strings.Contains(outWarm, "example.com/testreuse/alpha") || !strings.Contains(outWarm, "example.com/testreuse/beta") {
		t.Fatalf("warm multi-package llgo test missing ok lines:\n%s", outWarm)
	}
	compiledWarm := llvmCompiledPkgs(loadTraceEvents(t, traceWarm))
	if compiledWarm["example.com/testreuse/shared"] != 0 {
		t.Fatalf("warm llgo test unnecessarily recompiled shared dep: %v", compiledWarm)
	}
}

func TestDAGCacheLDFlagsXIsolation(t *testing.T) {
	llgoBin := resolveLLGO(t)
	modDir := t.TempDir()
	cacheDir := sharedCacheDir(t)
	binPath := filepath.Join(t.TempDir(), exeName("xiso"))

	writeFile(t, modDir, "go.mod", "module example.com/xiso\n\ngo 1.24\n")
	writeFile(t, modDir, "dep/dep.go", `package dep

var Version = "unset"

//go:noinline
func GetVersion() string {
	return Version
}
`)
	writeFile(t, modDir, "main.go", `package main

import (
	"fmt"

	"example.com/xiso/dep"
)

func main() {
	fmt.Println(dep.GetVersion())
}
`)

	// 1. Cold build with Version=alpha.
	_, errA := runLLGO(t, llgoBin, modDir, "build", "-O2", "-v",
		"-cache-dir="+cacheDir,
		"-ldflags=-X example.com/xiso/dep.Version=alpha",
		"-o", binPath, ".")
	_ = parseTelemetry(t, errA)
	if got := runBin(t, binPath); got != "alpha" {
		t.Fatalf("build A output = %q, want alpha", got)
	}

	// 2. Build with Version=beta: L1/L2 & IPA plan stay cached, only dep CGU
	// rebuilds under the new -X override, while main/stdlib reuse L3 objects.
	_, errB := runLLGO(t, llgoBin, modDir, "build", "-O2", "-v",
		"-cache-dir="+cacheDir,
		"-ldflags=-X example.com/xiso/dep.Version=beta",
		"-o", binPath, ".")
	mB := parseTelemetry(t, errB)
	if !mB.planCacheHit || mB.pkgsFrontend != 0 || mB.cgusRebuilt != 1 || mB.cgusCacheHit == 0 || !mB.relinked {
		t.Fatalf("build B (-ldflags -X change) expected plan hit + 0 frontend + 1 CGU rebuild, got: %s", mB.raw)
	}
	if got := runBin(t, binPath); got != "beta" {
		t.Fatalf("build B output = %q, want beta", got)
	}

	// 3. Return to Version=alpha: full L1/L2/L3/L4 cache hit with zero rebuilds.
	_, errA2 := runLLGO(t, llgoBin, modDir, "build", "-O2", "-v",
		"-cache-dir="+cacheDir,
		"-ldflags=-X example.com/xiso/dep.Version=alpha",
		"-o", binPath, ".")
	mA2 := parseTelemetry(t, errA2)
	if !mA2.planCacheHit || mA2.pkgsFrontend != 0 || mA2.cgusRebuilt != 0 || mA2.relinked {
		t.Fatalf("build A2 (-ldflags -X return) expected full cache hit, got: %s", mA2.raw)
	}
	if got := runBin(t, binPath); got != "alpha" {
		t.Fatalf("build A2 output = %q, want alpha", got)
	}
}
