package dag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

var updatePlanSnapshots = flag.Bool("update-plan-snapshots", false, "update golden build-plan snapshots under internal/dag/testdata/")

// planRecordingBackend is a deterministic in-process backend that records every
// Stage 7 CompileCGU invocation (including runtime shards and entry main) while
// returning content-addressed object bytes derived from cgu.Hash.
type planRecordingBackend struct {
	mu       sync.Mutex
	compiled []string
}

func (b *planRecordingBackend) ID() string { return "plan-snapshot-backend" }
func (b *planRecordingBackend) Fingerprint() [32]byte {
	return sha256.Sum256([]byte("plan-snapshot-backend-v1"))
}
func (b *planRecordingBackend) Close() error { return nil }

func (b *planRecordingBackend) CompileCGU(cgu *lir.CGU, _ backend.Options) (*backend.CompileOutput, error) {
	label := classifyCompiledCGULabel(cgu)
	b.mu.Lock()
	b.compiled = append(b.compiled, label)
	b.mu.Unlock()
	sum := cgu.Hash
	if sum == ([32]byte{}) {
		sum = cgu.ComputeHash()
	}
	payload := fmt.Appendf(nil, "plan-obj:%s:%x\n", label, sum[:8])
	return &backend.CompileOutput{Object: payload}, nil
}

func (b *planRecordingBackend) takeCompiled() []string {
	b.mu.Lock()
	out := slices.Clone(b.compiled)
	b.compiled = b.compiled[:0]
	b.mu.Unlock()
	slices.Sort(out)
	return out
}

func classifyCompiledCGULabel(cgu *lir.CGU) string {
	if cgu == nil {
		return "<nil>"
	}
	if cgu.ID != "runtime" {
		return cgu.ID
	}
	hasPrintString := false
	hasPrintFloat := false
	hasFullRuntime := false
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		switch fn.Spec.Sym {
		case "runtime.printstring":
			hasPrintString = true
		case "runtime.printfloat64":
			hasPrintFloat = true
		case "runtime.gcAlloc", "runtime.rtMainInit", "runtime.rtStart":
			hasFullRuntime = true
		}
	}
	if hasPrintString && !hasFullRuntime {
		if hasPrintFloat {
			return "runtime#minf"
		}
		return "runtime#min"
	}
	return cgu.ID
}

func countCompiledRuntimeShards(compiled []string) int {
	n := 0
	for _, id := range compiled {
		if id == "runtime" || strings.HasPrefix(id, "runtime#") {
			n++
		}
	}
	return n
}

var (
	mockLinkerOnce sync.Once
	mockLinkerPath string
	mockLinkerErr  error
)

// buildCrossPlatformMockLinker compiles a tiny native executable once per test
// binary that accepts clang/ld -o <out> arguments and writes deterministic
// linked bytes. Works identically on Linux, macOS, and Windows without clang.
func buildCrossPlatformMockLinker(t *testing.T) string {
	t.Helper()
	mockLinkerOnce.Do(func() {
		dir, err := os.MkdirTemp("", "llgo-plan-mock-linker-*")
		if err != nil {
			mockLinkerErr = err
			return
		}
		src := `package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
)

func main() {
	var outPath string
	h := sha256.New()
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-o" && i+1 < len(args) {
			outPath = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "-o") && len(a) > 2 {
			outPath = a[2:]
			continue
		}
		if strings.HasPrefix(a, "/OUT:") {
			outPath = a[5:]
			continue
		}
		if !strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "/") {
			if raw, err := os.ReadFile(a); err == nil {
				h.Write(raw)
			}
		}
	}
	if outPath == "" {
		os.Exit(2)
	}
	sum := h.Sum(nil)
	if err := os.WriteFile(outPath, fmt.Appendf(nil, "mock-exe:%x\n", sum[:8]), 0o755); err != nil {
		os.Exit(3)
	}
}
`
		srcPath := filepath.Join(dir, "main.go")
		if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
			mockLinkerErr = err
			return
		}
		binName := "mock-clang"
		if runtime.GOOS == "windows" {
			binName += ".exe"
		}
		binPath := filepath.Join(dir, binName)
		cmd := exec.Command("go", "build", "-o", binPath, srcPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			mockLinkerErr = fmt.Errorf("build mock linker: %v\n%s", err, out)
			return
		}
		mockLinkerPath = binPath
	})
	if mockLinkerErr != nil {
		t.Fatalf("buildCrossPlatformMockLinker: %v", mockLinkerErr)
	}
	return mockLinkerPath
}

type runtimeUnitTraceInfo struct {
	mode   string
	shards int
}

func readRuntimeUnitTrace(t *testing.T, tracePath string) runtimeUnitTraceInfo {
	t.Helper()
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace %s: %v", tracePath, err)
	}
	var doc TraceDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal trace %s: %v", tracePath, err)
	}
	for _, ev := range doc.TraceEvents {
		if ev.Ph == "X" && ev.Name == "runtime_unit" {
			mode, _ := ev.Args["mode"].(string)
			shardsF, _ := ev.Args["shards"].(float64)
			return runtimeUnitTraceInfo{mode: mode, shards: int(shardsF)}
		}
	}
	return runtimeUnitTraceInfo{mode: "reachable_pkg", shards: -1}
}

type planStepRecord struct {
	stepName           string
	runtimeMode        string
	runtimeShardsTrace int
	runtimeShardsBuilt int
	planCacheHit       bool
	specPrunedAny      bool
	cgusRebuilt        int
	cgusCacheHit       int
	shardsMaterialized int64
	relinked           bool
	compiledCGUs       []string
}

func formatPlanStep(r planStepRecord) string {
	cgus := "<none>"
	if len(r.compiledCGUs) > 0 {
		cgus = strings.Join(r.compiledCGUs, ",")
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "[step=%s]\n", r.stepName)
	fmt.Fprintf(&sb, "runtime_mode=%s\n", r.runtimeMode)
	fmt.Fprintf(&sb, "runtime_shards_planned=%d\n", r.runtimeShardsTrace)
	fmt.Fprintf(&sb, "runtime_shards_compiled=%d\n", r.runtimeShardsBuilt)
	fmt.Fprintf(&sb, "plan_cache_hit=%v\n", r.planCacheHit)
	fmt.Fprintf(&sb, "specialize_pruned_stdlib=%v\n", r.specPrunedAny)
	fmt.Fprintf(&sb, "cgus_rebuilt=%d\n", r.cgusRebuilt)
	fmt.Fprintf(&sb, "cgus_cache_hit=%d\n", r.cgusCacheHit)
	fmt.Fprintf(&sb, "shards_materialized=%d\n", r.shardsMaterialized)
	fmt.Fprintf(&sb, "relinked=%v\n", r.relinked)
	fmt.Fprintf(&sb, "compiled_cgus=%s\n", cgus)
	return sb.String()
}

func formatPlanSnapshot(title string, steps []planStepRecord) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n", title)
	sb.WriteString("# target=<canonical:linux/amd64> paths=<normalized>\n")
	for _, s := range steps {
		sb.WriteByte('\n')
		sb.WriteString(formatPlanStep(s))
	}
	return sb.String()
}

func assertOrUpdatePlanSnapshot(t *testing.T, relPath, got string) {
	t.Helper()
	got = strings.ReplaceAll(got, "\r\n", "\n")
	if *updatePlanSnapshots {
		if err := os.MkdirAll(filepath.Dir(relPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(relPath), err)
		}
		if err := os.WriteFile(relPath, []byte(got), 0o644); err != nil {
			t.Fatalf("write snapshot %s: %v", relPath, err)
		}
		t.Logf("updated golden build-plan snapshot %s", relPath)
		return
	}
	wantBytes, err := os.ReadFile(relPath)
	if err != nil {
		t.Fatalf("read golden snapshot %s (run with -update-plan-snapshots to create): %v", relPath, err)
	}
	want := strings.ReplaceAll(string(wantBytes), "\r\n", "\n")
	if got != want {
		t.Fatalf("build-plan snapshot mismatch for %s (re-run with -update-plan-snapshots only if plan change is intentional)\n--- want ---\n%s\n--- got ---\n%s",
			relPath, want, got)
	}
}

func newPlanSnapshotDriver(t *testing.T, cacheDir string, shardOpts lir.ShardOptions) (*Driver, *planRecordingBackend, *target.Spec) {
	t.Helper()
	mockLinker := buildCrossPlatformMockLinker(t)
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}
	be := &planRecordingBackend{}
	drv, err := NewDriver(DriverConfig{
		Backend:  be,
		CacheDir: cacheDir,
		NativeToolchain: &toolchain.NativeToolchain{
			Clang:  mockLinker,
			Linker: mockLinker,
		},
		ShardOptions: shardOpts,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	t.Cleanup(func() { _ = drv.Close() })
	return drv, be, spec
}

func runPlanSnapshotStep(
	t *testing.T,
	drv *Driver,
	be *planRecordingBackend,
	spec *target.Spec,
	modDir, outBin, stepName string,
) planStepRecord {
	t.Helper()
	tracePath := filepath.Join(t.TempDir(), stepName+".trace.json")
	be.takeCompiled()
	s0 := lir.SnapshotVerifyStats()
	_, m, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO2,
		OutputPath: outBin,
		DebugTrace: tracePath,
		Jobs:       4,
	}, ".")
	if err != nil {
		t.Fatalf("step %s BuildWithMetrics failed: %v", stepName, err)
	}
	s1 := lir.SnapshotVerifyStats()
	compiled := be.takeCompiled()
	rtInfo := readRuntimeUnitTrace(t, tracePath)
	return planStepRecord{
		stepName:           stepName,
		runtimeMode:        rtInfo.mode,
		runtimeShardsTrace: rtInfo.shards,
		runtimeShardsBuilt: countCompiledRuntimeShards(compiled),
		planCacheHit:       m.PlanCacheHit,
		specPrunedAny:      m.SpecializePackagesPruned > 0,
		cgusRebuilt:        m.CGUsRebuilt,
		cgusCacheHit:       m.CGUsCacheHit,
		shardsMaterialized: s1.ShardsMaterialized - s0.ShardsMaterialized,
		relinked:           m.Relinked,
		compiledCGUs:       compiled,
	}
}

// TestBuildPlanSnapshot_FreestandingHelloCold locks the deterministic CGU and
// runtime-shard build plan for empty-cache freestanding executables so empty
// and println-only programs never regress to compiling all 8 full runtime
// shards (runtime#s0..s7).
func TestBuildPlanSnapshot_FreestandingHelloCold(t *testing.T) {
	var steps []planStepRecord

	// Step 1: Empty `func main() {}` on a fresh empty cache -> 0 runtime shards.
	emptyDir := t.TempDir()
	writeUnitFile(t, emptyDir, "go.mod", "module example.com/planempty\n\ngo 1.24\n")
	writeUnitFile(t, emptyDir, "main.go", "package main\n\nfunc main() {}\n")
	drvEmpty, beEmpty, spec := newPlanSnapshotDriver(t, filepath.Join(t.TempDir(), "cache"), lir.ShardOptions{})
	s1 := runPlanSnapshotStep(t, drvEmpty, beEmpty, spec, emptyDir, filepath.Join(t.TempDir(), "empty"), "1_empty_main_cold")
	if s1.runtimeShardsBuilt != 0 || s1.runtimeMode != "none" {
		t.Fatalf("empty main cold must compile 0 runtime shards (mode=none), got shards=%d mode=%q cgus=%v",
			s1.runtimeShardsBuilt, s1.runtimeMode, s1.compiledCGUs)
	}
	steps = append(steps, s1)

	// Steps 2-5: Freestanding hello on a fresh empty cache -> warm -> 1-line edit -> float print.
	helloDir := t.TempDir()
	helloOut := filepath.Join(t.TempDir(), "hello")
	writeUnitFile(t, helloDir, "go.mod", "module example.com/planhello\n\ngo 1.24\n")
	writeUnitFile(t, helloDir, "main.go", "package main\n\nfunc main() {\n\tprintln(\"hello\", 0)\n}\n")
	drvHello, beHello, spec := newPlanSnapshotDriver(t, filepath.Join(t.TempDir(), "cache"), lir.ShardOptions{})

	s2 := runPlanSnapshotStep(t, drvHello, beHello, spec, helloDir, helloOut, "2_hello_cold")
	if s2.runtimeShardsBuilt != 1 || s2.runtimeMode != "minimal_io" {
		t.Fatalf("freestanding hello cold must compile <=1 minimal runtime shard, got shards=%d mode=%q cgus=%v",
			s2.runtimeShardsBuilt, s2.runtimeMode, s2.compiledCGUs)
	}
	steps = append(steps, s2)

	s3 := runPlanSnapshotStep(t, drvHello, beHello, spec, helloDir, helloOut, "3_hello_warm")
	if len(s3.compiledCGUs) != 0 || s3.relinked {
		t.Fatalf("freestanding hello warm must hit L4 cache with 0 CGUs compiled, got cgus=%v relinked=%v",
			s3.compiledCGUs, s3.relinked)
	}
	steps = append(steps, s3)

	writeUnitFile(t, helloDir, "main.go", "package main\n\nfunc main() {\n\tprintln(\"hello\", 1)\n}\n")
	s4 := runPlanSnapshotStep(t, drvHello, beHello, spec, helloDir, helloOut, "4_hello_incr_1line")
	if s4.runtimeShardsBuilt != 0 || !slices.Equal(s4.compiledCGUs, []string{"main"}) {
		t.Fatalf("freestanding hello 1-line edit must compile ONLY [main] (0 runtime shards), got %v", s4.compiledCGUs)
	}
	steps = append(steps, s4)

	writeUnitFile(t, helloDir, "main.go", "package main\n\nfunc main() {\n\tprintln(\"hello\", 1.5)\n}\n")
	s5 := runPlanSnapshotStep(t, drvHello, beHello, spec, helloDir, helloOut, "5_hello_float_upgrade")
	if s5.runtimeShardsBuilt != 1 || s5.runtimeMode != "minimal_io_float" {
		t.Fatalf("freestanding hello float upgrade must compile 1 minimal_io_float shard, got shards=%d mode=%q cgus=%v",
			s5.runtimeShardsBuilt, s5.runtimeMode, s5.compiledCGUs)
	}
	steps = append(steps, s5)

	got := formatPlanSnapshot("Freestanding Hello Cold & Incremental Build-Plan Snapshot", steps)
	assertOrUpdatePlanSnapshot(t, filepath.Join("testdata", "freestanding_hello_cold.plan.snap"), got)

	// Cross-OS sanity check: darwin/arm64, linux/amd64, and windows/amd64 all
	// use the 1-shard minimal_io runtime plan on freestanding hello cold builds.
	for _, pair := range [][2]string{{"darwin", "arm64"}, {"windows", "amd64"}} {
		tSpec, err := target.Resolve(pair[0], pair[1], "")
		if err != nil {
			t.Fatalf("target.Resolve(%s/%s): %v", pair[0], pair[1], err)
		}
		dOS, beOS, _ := newPlanSnapshotDriver(t, filepath.Join(t.TempDir(), "cache-"+pair[0]), lir.ShardOptions{})
		outOS := filepath.Join(t.TempDir(), "hello-"+pair[0])
		if pair[0] == "windows" {
			outOS += ".exe"
		}
		writeUnitFile(t, helloDir, "main.go", "package main\n\nfunc main() {\n\tprintln(\"hello\", 0)\n}\n")
		st := runPlanSnapshotStep(t, dOS, beOS, tSpec, helloDir, outOS, "hello_"+pair[0])
		if st.runtimeShardsBuilt != 1 || st.runtimeMode != "minimal_io" {
			t.Fatalf("target %s/%s freestanding hello cold compiled %d runtime shards (mode=%s, cgus=%v), want 1 minimal_io",
				pair[0], pair[1], st.runtimeShardsBuilt, st.runtimeMode, st.compiledCGUs)
		}
	}
}

// TestBuildPlanSnapshot_MultiPkgIncrEdit locks the deterministic CGU/shard
// build plan and lazy shard materialization count for 1-line incremental edits
// in multi-package apps (both production default #spec isolation and
// multi-bucket same-package sharding).
func TestBuildPlanSnapshot_MultiPkgIncrEdit(t *testing.T) {
	var steps []planStepRecord

	// Section A: Default production ShardOptions{} with dep + specialized encoding/json
	// (encoding/json is pruned; main splits into main#s0 + main#spec).
	specDir := t.TempDir()
	specOut := filepath.Join(t.TempDir(), "specapp")
	writeUnitFile(t, specDir, "go.mod", "module example.com/planspec\n\ngo 1.24\n")
	writeUnitFile(t, specDir, "dep/dep.go", `package dep

//go:noinline
func Score(n, rev int) int {
	acc := rev
	for i := 0; i < n; i++ {
		acc = acc*3 + i + 1
	}
	return acc
}
`)
	writeSpecMain := func(buildRev int) {
		src := fmt.Sprintf(`package main

import (
	"encoding/json"
	"example.com/planspec/dep"
)

const buildRev = %d

type Item struct {
	ID    int    `+"`json:\"id\"`"+`
	Name  string `+"`json:\"name\"`"+`
	Score int    `+"`json:\"score\"`"+`
	Tags  []int  `+"`json:\"tags\"`"+`
}

func main() {
	in := Item{ID: 7, Name: "alpha", Score: dep.Score(4, buildRev), Tags: []int{1, 2, 3}}
	raw, err := json.Marshal(in)
	if err != nil {
		panic(err)
	}
	var out Item
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(err)
	}
	println(out.Name, out.Score, len(out.Tags))
}
`, buildRev)
		writeUnitFile(t, specDir, "main.go", src)
	}
	writeSpecMain(0)
	drvSpec, beSpec, spec := newPlanSnapshotDriver(t, filepath.Join(t.TempDir(), "cache-spec"), lir.ShardOptions{})

	a1 := runPlanSnapshotStep(t, drvSpec, beSpec, spec, specDir, specOut, "A1_spec_app_cold")
	if !a1.specPrunedAny {
		t.Fatalf("expected encoding/json pruned by specialize (SpecializePackagesPruned > 0)")
	}
	if !slices.Contains(a1.compiledCGUs, "main#spec") || !slices.Contains(a1.compiledCGUs, "main#s0") {
		t.Fatalf("expected main to split into main#s0 + main#spec, got %v", a1.compiledCGUs)
	}
	steps = append(steps, a1)

	a2 := runPlanSnapshotStep(t, drvSpec, beSpec, spec, specDir, specOut, "A2_spec_app_warm")
	if len(a2.compiledCGUs) != 0 || a2.shardsMaterialized != 0 || a2.relinked {
		t.Fatalf("spec app warm must hit L4 with 0 compiled/materialized, got cgus=%v mat=%d relinked=%v",
			a2.compiledCGUs, a2.shardsMaterialized, a2.relinked)
	}
	steps = append(steps, a2)

	writeSpecMain(1)
	a3 := runPlanSnapshotStep(t, drvSpec, beSpec, spec, specDir, specOut, "A3_spec_app_incr_1line")
	if a3.cgusRebuilt != 1 || a3.shardsMaterialized != 1 || !slices.Equal(a3.compiledCGUs, []string{"main#s0"}) {
		t.Fatalf("1-line edit must materialize & rebuild ONLY [main#s0] (dep and main#spec cached), got rebuilt=%d mat=%d cgus=%v",
			a3.cgusRebuilt, a3.shardsMaterialized, a3.compiledCGUs)
	}
	steps = append(steps, a3)

	writeSpecMain(0)
	a4 := runPlanSnapshotStep(t, drvSpec, beSpec, spec, specDir, specOut, "A4_spec_app_revert")
	if len(a4.compiledCGUs) != 0 || a4.shardsMaterialized != 0 || a4.relinked {
		t.Fatalf("revert to cached version must hit L4 with 0 compiled/materialized, got cgus=%v mat=%d relinked=%v",
			a4.compiledCGUs, a4.shardsMaterialized, a4.relinked)
	}
	steps = append(steps, a4)

	// Section B: Multi-package + multi-bucket same-package sharding on freestanding
	// minimal-IO runtime (verifies sibling shards + dep + runtime#min all hit L3).
	bucketDir := t.TempDir()
	bucketOut := filepath.Join(t.TempDir(), "bucketapp")
	writeUnitFile(t, bucketDir, "go.mod", "module example.com/planbuckets\n\ngo 1.24\n")
	writeUnitFile(t, bucketDir, "dep/dep.go", "package dep\n\n//go:noinline\nfunc Base(x int) int { return x + 100 }\n")
	writeBucketMain := func(f00Delta int) {
		var sb bytes.Buffer
		sb.WriteString("package main\n\nimport \"example.com/planbuckets/dep\"\n\n")
		sb.WriteString("//go:noinline\nfunc GiantSolo(x int) int {\n\tacc := x\n")
		for i := range 60 {
			fmt.Fprintf(&sb, "\tacc = acc + %d\n\tacc = acc ^ %d\n", (i%7)+1, (i%5)+3)
		}
		sb.WriteString("\treturn dep.Base(acc)\n}\n\n")
		for i := range 16 {
			d := i + 1
			if i == 0 {
				d = f00Delta
			}
			fmt.Fprintf(&sb, "//go:noinline\nfunc F%02d(x int) int { return dep.Base(x + %d) }\n", i, d)
		}
		sb.WriteString("\nfunc main() {\n\tsum := GiantSolo(1)\n")
		for i := range 16 {
			fmt.Fprintf(&sb, "\tsum += F%02d(%d)\n", i, i)
		}
		sb.WriteString("\tprintln(\"buckets\", sum)\n}\n")
		writeUnitFile(t, bucketDir, "main.go", sb.String())
	}
	writeBucketMain(1)
	bucketOpts := lir.ShardOptions{
		TargetShardWeight: 80,
		SoloFuncWeight:    150,
		MaxShards:         6,
		MinFuncsToShard:   8,
		FixedBuckets:      4,
	}
	drvB, beB, spec := newPlanSnapshotDriver(t, filepath.Join(t.TempDir(), "cache-buckets"), bucketOpts)

	b1 := runPlanSnapshotStep(t, drvB, beB, spec, bucketDir, bucketOut, "B1_buckets_cold")
	if b1.runtimeShardsBuilt != 1 || b1.runtimeMode != "minimal_io" {
		t.Fatalf("buckets cold expected 1 minimal_io runtime shard, got shards=%d mode=%q", b1.runtimeShardsBuilt, b1.runtimeMode)
	}
	steps = append(steps, b1)

	b2 := runPlanSnapshotStep(t, drvB, beB, spec, bucketDir, bucketOut, "B2_buckets_warm")
	if len(b2.compiledCGUs) != 0 || b2.shardsMaterialized != 0 || b2.relinked {
		t.Fatalf("buckets warm expected 0 compiled/materialized and relinked=false, got cgus=%v mat=%d relinked=%v",
			b2.compiledCGUs, b2.shardsMaterialized, b2.relinked)
	}
	steps = append(steps, b2)

	writeBucketMain(99)
	b3 := runPlanSnapshotStep(t, drvB, beB, spec, bucketDir, bucketOut, "B3_buckets_incr_1line")
	if b3.cgusRebuilt != 1 || b3.shardsMaterialized != 1 || len(b3.compiledCGUs) != 1 || b3.runtimeShardsBuilt != 0 {
		t.Fatalf("1-line func edit must materialize & rebuild ONLY 1 shard (0 dep/sibling/runtime rebuilds), got rebuilt=%d mat=%d cgus=%v",
			b3.cgusRebuilt, b3.shardsMaterialized, b3.compiledCGUs)
	}
	steps = append(steps, b3)

	writeBucketMain(1)
	b4 := runPlanSnapshotStep(t, drvB, beB, spec, bucketDir, bucketOut, "B4_buckets_revert")
	if len(b4.compiledCGUs) != 0 || b4.shardsMaterialized != 0 || b4.relinked {
		t.Fatalf("buckets revert expected L4 cache hit (0 compiled/materialized, relinked=false), got cgus=%v mat=%d relinked=%v",
			b4.compiledCGUs, b4.shardsMaterialized, b4.relinked)
	}
	steps = append(steps, b4)

	got := formatPlanSnapshot("Multi-Package Incremental Edit Build-Plan Snapshot", steps)
	assertOrUpdatePlanSnapshot(t, filepath.Join("testdata", "multi_pkg_incr_edit.plan.snap"), got)
}
