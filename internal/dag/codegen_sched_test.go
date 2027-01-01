package dag

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

func TestPrioritySemWakesHeaviestFirstAndHandlesCancel(t *testing.T) {
	// Zero/negative capacity normalizes cleanly to 1.
	sem := newPrioritySem(0)

	// Pre-cancelled context returns immediately without acquiring.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if rel, err := sem.Acquire(preCtx, 10); err == nil || rel != nil {
		t.Fatalf("expected pre-cancelled Acquire to fail, got rel!=nil:%v err=%v", rel != nil, err)
	}

	// Hold the sole slot so subsequent waiters enqueue.
	rel0, err := sem.Acquire(context.Background(), 100)
	if err != nil {
		t.Fatalf("initial Acquire failed: %v", err)
	}

	weights := []int64{10, 500, 50, 1000, 200, 500}
	var (
		mu       sync.Mutex
		acquired []int64
		wg       sync.WaitGroup
	)
	enqueued := func(want int) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			sem.mu.Lock()
			n := len(sem.waiters)
			sem.mu.Unlock()
			if n >= want {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d waiters", want)
	}

	for _, w := range weights {
		wg.Add(1)
		go func(weight int64) {
			defer wg.Done()
			rel, err := sem.Acquire(context.Background(), weight)
			if err != nil {
				t.Errorf("Acquire(%d) failed: %v", weight, err)
				return
			}
			mu.Lock()
			acquired = append(acquired, weight)
			mu.Unlock()
			rel()
		}(w)
	}
	enqueued(len(weights))

	// Queue a cancellable waiter and cancel it before releasing the slot.
	cCtx, cancel := context.WithCancel(context.Background())
	cancelDone := make(chan error, 1)
	go func() {
		rel, err := sem.Acquire(cCtx, 750)
		if rel != nil {
			rel()
		}
		cancelDone <- err
	}()
	enqueued(len(weights) + 1)
	cancel()
	if err := <-cancelDone; err == nil {
		t.Fatal("expected cancelled Acquire to return error")
	}

	// Release the initial slot: waiters wake strictly heaviest-first.
	rel0()
	wg.Wait()

	want := []int64{1000, 500, 500, 200, 50, 10}
	if len(acquired) != len(want) {
		t.Fatalf("acquired = %v, want %v", acquired, want)
	}
	for i := range want {
		if acquired[i] != want[i] {
			t.Fatalf("wake order[%d] = %d, full=%v, want %v", i, acquired[i], acquired, want)
		}
	}

	// Verify semaphore slot was cleanly returned with no leak.
	relFinal, err := sem.Acquire(context.Background(), 1)
	if err != nil {
		t.Fatalf("post-test Acquire failed: %v", err)
	}
	relFinal()
}

func TestSortWeightedTasksAndWorkEstimators(t *testing.T) {
	var order []string
	mk := func(label string, w int64) weightedCodegenTask {
		return weightedCodegenTask{
			weight: w,
			run: func(context.Context) error {
				order = append(order, label)
				return nil
			},
		}
	}
	sorted := sortWeightedTasks([]weightedCodegenTask{
		mk("small", 100),
		mk("tie-1", 500),
		mk("tie-2", 500),
		mk("huge", 9000),
	})
	for _, fn := range sorted {
		if err := fn(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"huge", "tie-1", "tie-2", "small"}
	for i, w := range want {
		if order[i] != w {
			t.Fatalf("order[%d] = %q, full=%v, want %v", i, order[i], order, want)
		}
	}

	// Exercise both overlay lookup and on-disk os.Stat paths.
	tmpDir := t.TempDir()
	diskGo := filepath.Join(tmpDir, "disk.go")
	if err := os.WriteFile(diskGo, make([]byte, 4000), 0o644); err != nil {
		t.Fatal(err)
	}
	overlay := map[string][]byte{
		"/v/a.go":   make([]byte, 50_000),
		"/v/b.go":   make([]byte, 10_000),
		"/v/p256.s": make([]byte, 20_000),
	}
	nodeGo := &packages.GraphNode{GoFiles: []string{"/v/a.go", diskGo}}
	nodeAsm := &packages.GraphNode{GoFiles: []string{"/v/b.go"}, AsmFiles: []string{"/v/p256.s"}}

	if got := estimateSourceWorkBytes(nil, nil); got != 16<<10 {
		t.Fatalf("estimateSourceWorkBytes(nil) = %d, want %d", got, 16<<10)
	}
	if sAsm, sGo := estimateSourceWorkBytes(nodeAsm, overlay), estimateSourceWorkBytes(nodeGo, overlay); sAsm <= sGo {
		t.Fatalf("expected asm source weight (%d) > go source weight (%d)", sAsm, sGo)
	}
	if wAsm, wGo := estimatePkgCodegenWorkBytes(nodeAsm, nil, overlay), estimatePkgCodegenWorkBytes(nodeGo, nil, overlay); wAsm <= wGo {
		t.Fatalf("expected asm codegen weight (%d) > go codegen weight (%d)", wAsm, wGo)
	}
	if wFloor := estimatePkgCodegenWorkBytes(nil, nil, nil); wFloor != 4096 {
		t.Fatalf("nil node floor weight = %d, want 4096", wFloor)
	}
	if missing := fileByteSize(filepath.Join(tmpDir, "nonexistent.go"), nil, nil); missing != 0 {
		t.Fatalf("missing file size = %d, want 0", missing)
	}
}

type fakeRuntimeUnitBackend struct {
	delay       time.Duration
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	totalCalls  atomic.Int32
}

func (b *fakeRuntimeUnitBackend) ID() string { return "fake-rt-unit" }

func (b *fakeRuntimeUnitBackend) Fingerprint() [32]byte {
	return sha256.Sum256([]byte("fake-rt-unit-v1"))
}

func (b *fakeRuntimeUnitBackend) CompileCGU(cgu *lir.CGU, _ backend.Options) (*backend.CompileOutput, error) {
	cur := b.inFlight.Add(1)
	for {
		prev := b.maxInFlight.Load()
		if cur <= prev || b.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	b.totalCalls.Add(1)
	if b.delay > 0 {
		time.Sleep(b.delay)
	}
	b.inFlight.Add(-1)
	return &backend.CompileOutput{Object: []byte("fake-obj:" + cgu.ID)}, nil
}

func (b *fakeRuntimeUnitBackend) Close() error { return nil }

func TestRuntimeUnitCrossDriverManifestLock(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(t.TempDir(), "cache")
	be1 := &fakeRuntimeUnitBackend{delay: 30 * time.Millisecond}
	be2 := &fakeRuntimeUnitBackend{delay: 30 * time.Millisecond}

	drv1, err := NewDriver(DriverConfig{Backend: be1, CacheDir: cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	defer drv1.Close()
	drv2, err := NewDriver(DriverConfig{Backend: be2, CacheDir: cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	defer drv2.Close()

	baseCfg := sha256.Sum256([]byte("rt-lock-test"))
	var (
		wg           sync.WaitGroup
		refs1, refs2 []ArtifactRef
		err1, err2   error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		refs1, _, err1 = drv1.getOrBuildRuntimeUnit(
			context.Background(), drv1.diskCache, spec, nil, nil, build.Config{},
			gc.ProfilePrecise, coro.ModeStackless, baseCfg, backend.Options{}, 4, nil,
		)
	}()
	go func() {
		defer wg.Done()
		refs2, _, err2 = drv2.getOrBuildRuntimeUnit(
			context.Background(), drv2.diskCache, spec, nil, nil, build.Config{},
			gc.ProfilePrecise, coro.ModeStackless, baseCfg, backend.Options{}, 4, nil,
		)
	}()
	wg.Wait()
	if err1 != nil || err2 != nil {
		t.Fatalf("getOrBuildRuntimeUnit failed: err1=%v err2=%v", err1, err2)
	}
	if len(refs1) < 2 || len(refs1) != len(refs2) {
		t.Fatalf("unexpected shard counts: len1=%d len2=%d", len(refs1), len(refs2))
	}
	c1, c2 := be1.totalCalls.Load(), be2.totalCalls.Load()
	if (c1 > 0) == (c2 > 0) {
		t.Fatalf("expected exactly one driver to compile runtime shards under manifest lock, got driver1=%d driver2=%d", c1, c2)
	}
}

func TestRuntimeUnitRespectsSharedCodegenSem(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	be := &fakeRuntimeUnitBackend{delay: 20 * time.Millisecond}
	drv, err := NewDriver(DriverConfig{Backend: be, CacheDir: filepath.Join(t.TempDir(), "cache")})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	// Create a shared semaphore of capacity 2 and pre-hold 1 slot simulating
	// an active package codegen worker. Runtime shard compiles must never
	// exceed the remaining 1 slot even when maxWorkers=4.
	sem := newPrioritySem(2)
	releaseHeld, err := sem.Acquire(context.Background(), 100)
	if err != nil {
		t.Fatalf("Acquire held slot: %v", err)
	}
	defer releaseHeld()

	refs, _, err := drv.getOrBuildRuntimeUnit(
		context.Background(), drv.diskCache, spec, nil, nil, build.Config{},
		gc.ProfilePrecise, coro.ModeStackless, sha256.Sum256([]byte("rt-sem-test")), backend.Options{}, 4, sem,
	)
	if err != nil {
		t.Fatalf("getOrBuildRuntimeUnit: %v", err)
	}
	if len(refs) < 2 {
		t.Fatalf("expected sharded runtime unit, got %d shards", len(refs))
	}
	if got := be.maxInFlight.Load(); got > 1 {
		t.Fatalf("runtime unit exceeded shared codegenSem budget: maxInFlight=%d, want <= 1", got)
	}
}

func TestSuperlinearPkgCostAndAdaptiveGuards(t *testing.T) {
	// Package with 1 giant function (~8k values) must rank strictly above a
	// package with 200 small functions (~100 values each = 20k total values).
	mkPkg := func(path string, nFuncs, nOps int) *goir.Package {
		pkg := goir.NewPackage(path, 8, 8)
		intT := pkg.AddBasicType(goir.TypeInt64)
		sigT := pkg.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)
		for i := range nFuncs {
			fb := pkg.NewFuncBuilder(path+".F"+string(rune('A'+i%26))+string(rune('0'+i/26)), sigT)
			b := fb.AddBlock()
			acc := fb.AddConstInt(b, intT, 1)
			for j := range nOps {
				acc = fb.AddConstInt(b, intT, int64(j+2))
			}
			fb.SetBlock(b, goir.Ret(acc))
			pkg.AddFunc(fb)
		}
		pkg.Freeze()
		return pkg
	}
	giantPkg := mkPkg("example.com/giant", 1, 8000)
	manySmallPkg := mkPkg("example.com/many", 200, 100)

	if estimateGoIRBytes(manySmallPkg) <= estimateGoIRBytes(giantPkg) {
		t.Fatalf("expected linear bytes of manySmall (%d) > giant (%d)", estimateGoIRBytes(manySmallPkg), estimateGoIRBytes(giantPkg))
	}
	if estimateGoIRCodegenCost(giantPkg) <= estimateGoIRCodegenCost(manySmallPkg) {
		t.Fatalf("expected superlinear cost of giant (%d) > manySmall (%d)",
			estimateGoIRCodegenCost(giantPkg), estimateGoIRCodegenCost(manySmallPkg))
	}

	// Adaptive midGuard and pendingPlans caps.
	if got := midendGuardCapForLimit(16, 2<<30); got != 4 {
		t.Fatalf("low-RAM midendGuardCapForLimit(16, 2GiB) = %d, want 4", got)
	}
	if got := midendGuardCapForLimit(16, 32<<30); got != 16 {
		t.Fatalf("high-RAM midendGuardCapForLimit(16, 32GiB) = %d, want 16", got)
	}
	if got := midendGuardSlots(16, 1<<20, false, 4, 16); got != 1 {
		t.Fatalf("idle cpuSem small pkg midendGuardSlots = %d, want 1", got)
	}
	if got := midendGuardSlots(16, 1<<20, false, 15, 16); got <= 1 {
		t.Fatalf("saturated cpuSem small pkg midendGuardSlots = %d, want > 1", got)
	}
	if got := midendGuardSlots(16, 20<<20, false, 0, 16); got < 4 {
		t.Fatalf("giant pkg midendGuardSlots = %d, want >= 4", got)
	}
	if got := midendGuardSlots(16, 20<<20, true, 16, 16); got != 1 {
		t.Fatalf("exec mode midendGuardSlots = %d, want 1", got)
	}
	if got := pendingPlanCapForLimit(16, 2<<30); got > 4 {
		t.Fatalf("low-RAM pendingPlanCapForLimit(16, 2GiB) = %d, want <= 4", got)
	}
	if got := pendingPlanCapForLimit(16, 32<<30); got != 8 {
		t.Fatalf("high-RAM pendingPlanCapForLimit(16, 32GiB) = %d, want 8", got)
	}

	// Action.WorkCost orders ready actions independently of EstBytes without
	// inflating MemoryBudget admission into solo execution.
	var (
		mu    sync.Mutex
		order []string
	)
	sched := NewScheduler(MemoryBudget{WorkBytes: 1000}, 1)
	_, err := sched.Run(context.Background(), []Action{
		{
			ID:       "low-work",
			Priority: PriorityMidEnd,
			EstBytes: 500,
			WorkCost: 500,
			Run: func(context.Context) error {
				mu.Lock()
				order = append(order, "low-work")
				mu.Unlock()
				return nil
			},
		},
		{
			ID:       "high-work",
			Priority: PriorityMidEnd,
			EstBytes: 100,
			WorkCost: 10_000_000,
			Run: func(context.Context) error {
				mu.Lock()
				order = append(order, "high-work")
				mu.Unlock()
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Scheduler.Run(WorkCost): %v", err)
	}
	if len(order) != 2 || order[0] != "high-work" {
		t.Fatalf("WorkCost run order = %v, want [high-work low-work]", order)
	}
}

type decoupledFrontTestCompiler struct {
	compiler.Local
	depExported   chan struct{}
	mainStarted   chan struct{}
	depGoIRBlocks chan struct{}
	onceMain      sync.Once
}

func (c *decoupledFrontTestCompiler) CompilePackage(ctx context.Context, req *compiler.CompileRequest) (*compiler.CompileResult, error) {
	if req.PkgPath == "main" {
		c.onceMain.Do(func() { close(c.mainStarted) })
		return c.Local.CompilePackage(ctx, req)
	}
	if req.PkgPath == "example.com/decouple/dep" {
		origReq := *req
		// Pause dep right after its L1 export hook returns until main has
		// actually started compiling (proving L1 unblocked main before GoIR).
		res, err := c.Local.CompilePackage(ctx, &origReq)
		if err != nil {
			return res, err
		}
		select {
		case <-c.mainStarted:
		case <-time.After(10 * time.Second):
			return nil, context.DeadlineExceeded
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return res, nil
	}
	return c.Local.CompilePackage(ctx, req)
}

func TestFrontendDecouplesExportFromGoIR(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/decouple\n\ngo 1.24\n")
	writeUnitFile(t, modDir, "dep/dep.go", "package dep\n\nfunc Answer() int { return 42 }\n")
	writeUnitFile(t, modDir, "main.go", "package main\n\nimport \"example.com/decouple/dep\"\n\nfunc main() { println(dep.Answer()) }\n")

	cc := &decoupledFrontTestCompiler{
		Local:         compiler.Local{Backend: &stubUnitBackend{}},
		depExported:   make(chan struct{}),
		mainStarted:   make(chan struct{}),
		depGoIRBlocks: make(chan struct{}),
	}
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		Compiler: cc,
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	cfg := build.Config{Dir: modDir, Target: spec, OptLevel: build.OptO0, Jobs: 4}
	sched := drv.newSessionScheduler(4)
	metrics := &BuildMetrics{}
	prep, err := drv.prepareFrontendAndIPA(context.Background(), cfg, []string{"."}, drv.diskCache, sched, metrics, nil)
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA (decoupled L1 export): %v", err)
	}
	if prep.l2ByPkg["main"] == nil || prep.l2ByPkg["example.com/decouple/dep"] == nil {
		t.Fatalf("expected both main and dep L2 entries after decoupled frontend")
	}
}

func TestCodegenActionsLaunchPlan9AsmIndependently(t *testing.T) {
	spec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/asmdag\n\ngo 1.24\n")
	writeUnitFile(t, modDir, "main.go", "package main\n\nfunc noopAsm()\n\nfunc main() { noopAsm() }\n")
	writeUnitFile(t, modDir, "noop_arm64.s", "#include \"textflag.h\"\nTEXT \u00b7noopAsm(SB), NOSPLIT, $0-0\n\tRET\n")

	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	cfg := build.Config{Dir: modDir, Target: spec, OptLevel: build.OptO2, Jobs: 4}
	sched := drv.newSessionScheduler(4)
	prep, err := drv.prepareFrontendAndIPA(context.Background(), cfg, []string{"."}, drv.diskCache, sched, &BuildMetrics{}, nil)
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA: %v", err)
	}
	baseCfg := computeCodegenConfigDigest(spec, cfg, "precise", coro.ModeStackless)
	backendOpts := makeBackendOptions(spec, cfg, false, false, true)
	var counters codegenCounters
	actions, _ := drv.buildReachableCodegenActions(
		cfg, prep, drv.diskCache, 4, nil, gc.ProfilePrecise, coro.ModeStackless, baseCfg, backendOpts, &counters, nil,
	)

	var foundAsm, foundMid, foundCG bool
	for _, a := range actions {
		switch a.ID {
		case "plan9asm:main":
			foundAsm = true
			if len(a.Deps) != 0 {
				t.Fatalf("plan9asm:main must have no deps on Go midend, got %v", a.Deps)
			}
			if a.Priority >= PriorityMidEnd {
				t.Fatalf("plan9asm:main Priority=%d, want < PriorityMidEnd(%d)", a.Priority, PriorityMidEnd)
			}
		case "midend:main":
			foundMid = true
		case "codegen:main":
			foundCG = true
			if a.Priority <= PriorityMidEnd {
				t.Fatalf("codegen:main joiner Priority=%d, want > PriorityMidEnd(%d) so waiting joins never starve lowers", a.Priority, PriorityMidEnd)
			}
		}
	}
	if !foundAsm || !foundMid || !foundCG {
		t.Fatalf("expected plan9asm/midend/codegen actions for main, got asm=%v mid=%v cg=%v", foundAsm, foundMid, foundCG)
	}
}
