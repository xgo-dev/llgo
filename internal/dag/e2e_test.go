package dag_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
)

var e2eSharedCacheDir string

func TestMain(m *testing.M) {
	if dir, err := os.MkdirTemp("", "llgo-dag-e2e-cache-*"); err == nil {
		e2eSharedCacheDir = dir
	}
	code := m.Run()
	if e2eSharedCacheDir != "" {
		_ = os.RemoveAll(e2eSharedCacheDir)
	}
	os.Exit(code)
}

func sharedE2ECache(t *testing.T) string {
	t.Helper()
	if e2eSharedCacheDir != "" {
		return e2eSharedCacheDir
	}
	return filepath.Join(t.TempDir(), "cache")
}

func requireNativeToolchain(t *testing.T) (*target.Spec, *llvm.Backend) {
	t.Helper()
	if runtime.GOARCH == "wasm" {
		t.Skip("native compile-link-run tests skipped under wasm")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX native E2E harness skipped on windows")
	}
	spec, err := target.Resolve("", "", "")
	if err != nil {
		t.Fatalf("target.Resolve host: %v", err)
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	if be.ClangPath() == "" {
		_ = be.Close()
		t.Skip("clang not found on PATH; skipping native E2E compile-link-run tests")
	}
	t.Cleanup(func() { _ = be.Close() })
	return spec, be
}

func newTestDriver(t *testing.T, be *llvm.Backend, cacheDir string) *dag.Driver {
	t.Helper()
	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("dag.NewDriver: %v", err)
	}
	return drv
}

func writeTestFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func runNativeBinaryStreams(t *testing.T, binPath string) (string, string) {
	t.Helper()
	cmd := exec.Command(binPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s", binPath, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String())
}

func runNativeBinary(t *testing.T, binPath string) string {
	t.Helper()
	stdout, stderr := runNativeBinaryStreams(t, binPath)
	if stdout != "" {
		t.Fatalf("expected empty stdout for builtin println binary %s, got stdout=%q stderr=%q", binPath, stdout, stderr)
	}
	return stderr
}

func runNativeBinaryRaw(t *testing.T, binPath string) []byte {
	t.Helper()
	cmd := exec.Command(binPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s", binPath, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr for stdout binary %s, got stderr=%q", binPath, stderr.String())
	}
	return stdout.Bytes()
}

func runNativeBinaryWithEnv(t *testing.T, binPath string, extraEnv []string, timeout time.Duration) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s", binPath, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr for %s, got %q", binPath, stderr.String())
	}
	return stdout.Bytes()
}

func runStockGoRunRaw(t *testing.T, modDir string) []byte {
	t.Helper()
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = modDir
	env := append(os.Environ(), "GOWORK=off")
	if os.Getenv("CC") == "" {
		if _, err := exec.LookPath("gcc"); err != nil {
			if clang, cerr := exec.LookPath("clang"); cerr == nil {
				env = append(env, "CGO_ENABLED=1", "CC="+clang)
			}
		}
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("stock `go run .` in %s failed: %v\nstdout:\n%s\nstderr:\n%s", modDir, err, stdout.String(), stderr.String())
	}
	return stdout.Bytes()
}

// TestE2E_NativeCompileLinkRun_MultiPkg compiles a real 2-package Go module
// (`main` + `calc`) using the pure-Go runtime overlay and synthesized LIR entry
// main (zero runtime.c, zero main.c), links natively, executes, and checks output.
func TestE2E_NativeCompileLinkRun_MultiPkg(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/e2e\n\ngo 1.24\n")
	writeTestFile(t, modDir, "calc/calc.go", `package calc

var InitTrace string

func init() {
	InitTrace = "calc-init"
}

type Op interface {
	Apply(x int) int
}

type Adder struct{ Delta int }

func (a *Adder) Apply(x int) int { return x + a.Delta }

type Scaler struct{ Factor int }

func (s *Scaler) Apply(x int) int { return x * s.Factor }

type Solo interface{ Bonus() int }
type FixedBonus struct{ N int }

func (f *FixedBonus) Bonus() int { return f.N * 2 }

func Fib(n int) int {
	if n <= 1 {
		return n
	}
	return Fib(n-1) + Fib(n-2)
}

func SumSlice(xs []int) int {
	total := 0
	for i := 0; i < len(xs); i++ {
		total += xs[i]
	}
	return total
}

func MakeCounter(start int) func(int) int {
	acc := start
	return func(step int) int {
		acc += step
		return acc
	}
}

func ApplyAll(ops []Op, start int) int {
	v := start
	for i := 0; i < len(ops); i++ {
		v = ops[i].Apply(v)
	}
	return v
}

func ApplySolo(s Solo) int { return s.Bonus() }
`)

	writeTestFile(t, modDir, "main.go", `package main

import "example.com/e2e/calc"

var bootOrder string

func init() {
	bootOrder = calc.InitTrace + "->main-init"
}

func square(x int) int { return x * x }

func main() {
	println("init:", bootOrder)
	println("fib10:", calc.Fib(10))

	s := make([]int, 0, 2)
	for i := 1; i <= 5; i++ {
		s = append(s, i*10)
	}
	cp := make([]int, 3)
	nCopied := copy(cp, s[1:4])
	println("slice:", len(s), cap(s), calc.SumSlice(s), nCopied, calc.SumSlice(cp))

	greeting := "llgo" + "-" + "newgen"
	bs := []byte(greeting)
	bs[4] = '_'
	mutated := string(bs)
	println("str:", greeting, len(greeting), greeting[0:4] == "llgo", mutated)

	ctr := calc.MakeCounter(10)
	c1 := ctr(5)
	c2 := ctr(7)
	var fn func(int) int = square
	println("closure:", c1, c2, fn(6))

	var solo calc.Solo = &calc.FixedBonus{N: 11}
	ops := make([]calc.Op, 0, 2)
	ops = append(ops, &calc.Adder{Delta: 3})
	ops = append(ops, &calc.Scaler{Factor: 4})
	println("iface:", calc.ApplySolo(solo), calc.ApplyAll(ops, 5))
}
`)

	binPath := filepath.Join(t.TempDir(), "e2e-multipkg")
	res, metrics, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("BuildWithMetrics failed: %v", err)
	}

	got := runNativeBinary(t, res.OutputPath)
	want := strings.Join([]string{
		"init: calc-init->main-init",
		"fib10: 55",
		"slice: 5 8 150 3 90",
		"str: llgo-newgen 11 true llgo_newgen",
		"closure: 15 22 36",
		"iface: 22 32",
	}, "\n")
	if got != want {
		t.Fatalf("native output mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	t.Logf("TestE2E_NativeCompileLinkRun_MultiPkg OK: size=%dB cgus_rebuilt=%d total=%s (load=%s s1=%s s2=%s ipa=%s midend=%s lower=%s llvm=%s link=%s)",
		metrics.ArtifactSizeBytes, metrics.CGUsRebuilt, metrics.StageDurations.Total,
		metrics.StageDurations.Load, metrics.StageDurations.ParseTypecheck, metrics.StageDurations.GoIR,
		metrics.StageDurations.IPA, metrics.StageDurations.MidEnd, metrics.StageDurations.Lower,
		metrics.StageDurations.LLVM, metrics.StageDurations.Link)
}

// TestE2E_LDFlagsX_ConsecutiveWarmBuilds builds a 3-package Go module
// consecutively with `-ldflags -X` values A -> B -> A against one warm cache.
func TestE2E_LDFlagsX_ConsecutiveWarmBuilds(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/xapp\n\ngo 1.24\n")
	writeTestFile(t, modDir, "dep/version.go", "package dep\n\nvar Version = \"default\"\n")
	writeTestFile(t, modDir, "util/util.go", "package util\n\nfunc Format(v string) string { return \"ver=\" + v }\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"example.com/xapp/dep"
	"example.com/xapp/util"
)

func main() {
	println(util.Format(dep.Version))
}
`)

	buildAndRun := func(tag, val string) (string, *dag.BuildMetrics) {
		t.Helper()
		binPath := filepath.Join(t.TempDir(), "xapp-"+tag)
		res, m, err := drv.BuildWithMetrics(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			OptLevel:   build.OptO2,
			LDFlags:    []string{"-X", "example.com/xapp/dep.Version=" + val},
		}, ".")
		if err != nil {
			t.Fatalf("build (%s=%s) failed: %v", tag, val, err)
		}
		return runNativeBinary(t, res.OutputPath), m
	}

	outA1, mA1 := buildAndRun("A1", "A")
	outB, mB := buildAndRun("B", "B")
	outA2, mA2 := buildAndRun("A2", "A")

	if outA1 != "ver=A" || outB != "ver=B" || outA2 != "ver=A" {
		t.Fatalf("-ldflags -X sequence outputs = (%q, %q, %q), want (ver=A, ver=B, ver=A)", outA1, outB, outA2)
	}
	if mA1.CGUsRebuilt != 3 {
		t.Fatalf("cold build A1 CGUsRebuilt = %d, want 3", mA1.CGUsRebuilt)
	}
	if !mB.PlanCacheHit || mB.DepSummariesDecoded != 0 {
		t.Fatalf("build B expected PlanCacheHit=true DepSummariesDecoded=0, got hit=%v decoded=%d", mB.PlanCacheHit, mB.DepSummariesDecoded)
	}
	if mB.CGUsRebuilt != 1 || mB.CGUsCacheHit != 2 {
		t.Fatalf("build B expected CGUsRebuilt=1 CGUsCacheHit=2, got rebuilt=%d hit=%d", mB.CGUsRebuilt, mB.CGUsCacheHit)
	}
	if !mA2.PlanCacheHit || mA2.DepSummariesDecoded != 0 || mA2.CGUsRebuilt != 0 || mA2.CGUsCacheHit != 3 || mA2.Relinked {
		t.Fatalf("build A2 expected full warm restore, got %+v", mA2)
	}
	t.Logf("TestE2E_LDFlagsX_ConsecutiveWarmBuilds OK: A1=%s B=%s A2=%s",
		mA1.StageDurations.Total, mB.StageDurations.Total, mA2.StageDurations.Total)
}

// TestE2E_WarmEntryEdit_PlanCacheHitAndStageTimings verifies cold, warm no-edit,
// and warm in-place entry edit builds plus Chrome trace stage timings.
func TestE2E_WarmEntryEdit_PlanCacheHitAndStageTimings(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/warmapp\n\ngo 1.24\n")
	writeTestFile(t, modDir, "core/core.go", `package core

func Compute(seed int) int {
	acc := seed
	for i := 1; i <= 10; i++ {
		acc += i * 3
	}
	return acc
}
`)
	writeTestFile(t, modDir, "label/label.go", "package label\n\nfunc ServiceName() string { return \"warm-svc\" }\n")
	makeMain := func(rev string) string {
		return `package main

import (
	"example.com/warmapp/core"
	"example.com/warmapp/label"
)

var buildRev = ` + rev + `

func main() {
	println(label.ServiceName(), "rev=", buildRev, "score=", core.Compute(buildRev))
}
`
	}
	mainPath := writeTestFile(t, modDir, "main.go", makeMain("1"))
	binPath := filepath.Join(t.TempDir(), "warmapp")
	tracePath := filepath.Join(t.TempDir(), "trace.json")

	buildCfg := build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
		DebugTrace: tracePath,
	}

	// 1. Cold build (rev=1).
	res1, m1, err := drv.BuildWithMetrics(context.Background(), buildCfg, ".")
	if err != nil {
		t.Fatalf("cold build failed: %v", err)
	}
	out1 := runNativeBinary(t, res1.OutputPath)
	if out1 != "warm-svc rev= 1 score= 166" {
		t.Fatalf("rev=1 output = %q", out1)
	}
	if m1.PlanCacheHit || m1.DepSummariesDecoded != 2 || m1.CGUsRebuilt != 3 || !m1.Relinked {
		t.Fatalf("unexpected cold build metrics: %+v", m1)
	}

	// 2. Warm no-edit build.
	res2, m2, err := drv.BuildWithMetrics(context.Background(), buildCfg, ".")
	if err != nil {
		t.Fatalf("warm no-edit build failed: %v", err)
	}
	if !m2.PlanCacheHit || m2.DepSummariesDecoded != 0 || m2.CGUsRebuilt != 0 || m2.CGUsCacheHit != 3 || m2.Relinked {
		t.Fatalf("unexpected warm no-edit metrics: %+v", m2)
	}
	if got := runNativeBinary(t, res2.OutputPath); got != out1 {
		t.Fatalf("warm no-edit output changed: got %q, want %q", got, out1)
	}

	// 3. Warm in-place edit: `var buildRev = 1` -> `2`.
	if err := os.WriteFile(mainPath, []byte(makeMain("2")), 0o644); err != nil {
		t.Fatalf("edit main.go: %v", err)
	}
	res3, m3, err := drv.BuildWithMetrics(context.Background(), buildCfg, ".")
	if err != nil {
		t.Fatalf("warm edit build failed: %v", err)
	}
	out3 := runNativeBinary(t, res3.OutputPath)
	if out3 != "warm-svc rev= 2 score= 167" {
		t.Fatalf("rev=2 output = %q", out3)
	}
	if !m3.PlanCacheHit || m3.DepSummariesDecoded != 0 || m3.CGUsRebuilt != 1 || m3.CGUsCacheHit != 2 || !m3.Relinked {
		t.Fatalf("unexpected warm edit metrics: %+v", m3)
	}

	rawTrace, err := os.ReadFile(tracePath)
	if err != nil || !strings.Contains(string(rawTrace), `"traceEvents"`) {
		t.Fatalf("expected Chrome trace JSON at %s, err=%v", tracePath, err)
	}

	logStage := func(label string, m *dag.BuildMetrics) {
		d := m.StageDurations
		t.Logf("  %-14s planHit=%-5v depDec=%d s2=%d rebuilt=%d hit=%d relink=%-5v | load=%s s1=%s s2=%s ipa=%s midend=%s lower=%s llvm=%s link=%s total=%s",
			label, m.PlanCacheHit, m.DepSummariesDecoded, m.PackagesCompiledStage2,
			m.CGUsRebuilt, m.CGUsCacheHit, m.Relinked,
			d.Load, d.ParseTypecheck, d.GoIR, d.IPA, d.MidEnd, d.Lower, d.LLVM, d.Link, d.Total)
	}
	logStage("cold(rev=1)", m1)
	logStage("warm(no-edit)", m2)
	logStage("warm(edit->2)", m3)
}

func runClangOptIR(t *testing.T, clangPath, triple, irText string) string {
	t.Helper()
	cmd := exec.Command(clangPath, "-x", "ir", "-O2", "-S", "-emit-llvm", "-target", triple, "-Wno-override-module", "-o", "-", "-")
	cmd.Stdin = strings.NewReader(irText)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("clang -O2 -emit-llvm failed: %v\n%s", err, stderr.String())
	}
	return stdout.String()
}

func extractLLVMFuncBody(irText, sym string) (header string, blocks map[string][]string, order []string, ok bool) {
	quoted := `@"` + sym + `"(`
	unquoted := `@` + sym + `(`
	lines := strings.Split(irText, "\n")
	inFn := false
	curBlk := "entry"
	blocks = make(map[string][]string)
	for _, line := range lines {
		if !inFn {
			if strings.HasPrefix(line, "define ") && (strings.Contains(line, quoted) || strings.Contains(line, unquoted)) {
				inFn = true
				header = line
				blocks[curBlk] = nil
				order = append(order, curBlk)
			}
			continue
		}
		if strings.TrimSpace(line) == "}" {
			return header, blocks, order, true
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ";") {
			continue
		}
		beforeComment := strings.TrimSpace(strings.Split(trimmed, ";")[0])
		if !strings.HasPrefix(line, " ") && strings.HasSuffix(beforeComment, ":") {
			curBlk = strings.TrimSuffix(beforeComment, ":")
			if _, exists := blocks[curBlk]; !exists {
				order = append(order, curBlk)
			}
			continue
		}
		blocks[curBlk] = append(blocks[curBlk], trimmed)
	}
	return "", nil, nil, false
}

func countShadowFrameStores(blocks map[string][]string, order []string) (hotStores, coldStores int) {
	shadowPtrs := make(map[string]bool)
	for _, blk := range order {
		for _, inst := range blocks[blk] {
			if strings.Contains(inst, " = alloca ") {
				if name, _, ok := strings.Cut(inst, " = "); ok {
					shadowPtrs[strings.TrimSpace(name)] = true
				}
			}
			if strings.Contains(inst, " = getelementptr ") {
				if name, rhs, ok := strings.Cut(inst, " = "); ok {
					for sp := range shadowPtrs {
						if strings.Contains(rhs, sp+",") || strings.HasSuffix(rhs, sp) {
							shadowPtrs[strings.TrimSpace(name)] = true
							break
						}
					}
				}
			}
		}
	}
	for _, blk := range order {
		text := strings.Join(blocks[blk], "\n")
		isCold := strings.Contains(text, "runtime.gcPush") || strings.Contains(text, "runtime.gcAlloc")
		for _, inst := range blocks[blk] {
			if !strings.HasPrefix(inst, "store ptr ") {
				continue
			}
			isShadow := false
			for sp := range shadowPtrs {
				if strings.Contains(inst, ", ptr "+sp+",") || strings.HasSuffix(inst, ", ptr "+sp) {
					isShadow = true
					break
				}
			}
			if !isShadow {
				continue
			}
			if isCold {
				coldStores++
			} else {
				hotStores++
			}
		}
	}
	return hotStores, coldStores
}

func measureObjectTextBytes(t *testing.T, objBytes []byte) (totalObj int, textBytes int, symbols string) {
	t.Helper()
	objPath := filepath.Join(t.TempDir(), "unit.o")
	if err := os.WriteFile(objPath, objBytes, 0o644); err != nil {
		t.Fatalf("write obj: %v", err)
	}
	if out, err := exec.Command("nm", objPath).CombinedOutput(); err == nil {
		symbols = string(out)
	}
	if out, err := exec.Command("size", objPath).CombinedOutput(); err == nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) >= 2 {
			fields := strings.Fields(lines[1])
			re := regexp.MustCompile(`^[0-9]+$`)
			if len(fields) >= 1 && re.MatchString(fields[0]) {
				for _, c := range fields[0] {
					textBytes = textBytes*10 + int(c-'0')
				}
			}
		}
	}
	return len(objBytes), textBytes, symbols
}

// TestE2E_PreciseShadowGC_And_Coro2Symbol_Measurements verifies cold-branch
// shrink-wrapped shadow GC, small-callee inlining, and 2-symbol stackless coro.
func TestE2E_PreciseShadowGC_And_Coro2Symbol_Measurements(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/measure\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

type Node struct {
	Val  int
	Next *Node
}

var sinkNode *Node

func smallAdd(a, b int) int { return a + b + 1 }
func CallerInline(x int) int { return smallAdd(x, 7) * 2 }

func HotCold(p *Node, slow bool) int {
	if !slow {
		return p.Val + 1
	}
	n := &Node{Val: p.Val + 2, Next: p}
	sinkNode = n
	return p.Val + n.Val
}

func SuspendingWork(ch chan int, base int) int {
	v := <-ch
	return base + v*3 + 1
}

func main() {
	n := &Node{Val: 10}
	println(CallerInline(5), HotCold(n, false), HotCold(n, true))
	var ch chan int
	if n.Val < 0 {
		println(SuspendingWork(ch, 4))
	}
}
`)

	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:       modDir,
		Target:    spec,
		OptLevel:  build.OptO2,
		GCProfile: "precise",
		CoroMode:  "stackless",
	}, true, ".")
	if err != nil {
		t.Fatalf("InspectPackages failed: %v", err)
	}
	art := arts["main"]
	if art == nil {
		t.Fatalf("missing main package artifact")
	}

	preIR := art.IR
	postIR := runClangOptIR(t, be.ClangPath(), spec.Triple, preIR)

	_, preHC, preHCOrder, ok := extractLLVMFuncBody(preIR, "main.HotCold")
	if !ok {
		t.Fatalf("main.HotCold missing from pre-opt IR")
	}
	entryText := strings.Join(preHC[preHCOrder[0]], "\n")
	if strings.Contains(entryText, "runtime.gcPush") || strings.Contains(entryText, "runtime.gcPop") || strings.Contains(entryText, "runtime.tlsPtr") {
		t.Fatalf("HotCold hot path must perform 0 gcPush/gcPop/tlsPtr, got:\n%s", entryText)
	}
	hotShadowStores, _ := countShadowFrameStores(preHC, preHCOrder)
	if hotShadowStores != 0 {
		t.Fatalf("HotCold hot path expected 0 shadow-frame pointer stores, got %d", hotShadowStores)
	}

	_, postHC, postHCOrder, ok := extractLLVMFuncBody(postIR, "main.HotCold")
	if !ok {
		t.Fatalf("main.HotCold missing from post--O2 IR")
	}
	postHotFastStores, _ := countShadowFrameStores(postHC, postHCOrder)
	if postHotFastStores != 0 {
		t.Fatalf("HotCold post--O2 expected hot_shadow_stores=0, got %d", postHotFastStores)
	}

	_, postCaller, _, ok := extractLLVMFuncBody(postIR, "main.CallerInline")
	if !ok {
		t.Fatalf("main.CallerInline missing from post--O2 IR")
	}
	for _, insts := range postCaller {
		if strings.Contains(strings.Join(insts, "\n"), "main.smallAdd") {
			t.Fatalf("CallerInline expected smallAdd to be fully inlined at -O2")
		}
	}

	if _, _, _, okF := extractLLVMFuncBody(preIR, "main.SuspendingWork"); !okF {
		t.Fatal("missing main.SuspendingWork")
	}
	if _, _, _, okR := extractLLVMFuncBody(preIR, "main.SuspendingWork$resume"); !okR {
		t.Fatal("missing main.SuspendingWork$resume")
	}
	if !strings.Contains(preIR, "cold") || !strings.Contains(preIR, "optsize") {
		t.Fatal("expected cold/optsize attribute group for acyclic SuspendingWork$resume")
	}

	objLen, textBytes, nmOut := measureObjectTextBytes(t, art.Object)
	if !strings.Contains(nmOut, "main.SuspendingWork") || !strings.Contains(nmOut, "main.SuspendingWork$resume") {
		t.Fatalf("expected both SuspendingWork and SuspendingWork$resume in compiled .o:\n%s", nmOut)
	}
	t.Logf("TestE2E_PreciseShadowGC_And_Coro2Symbol_Measurements OK: total_obj=%dB text=%dB", objLen, textBytes)
}
