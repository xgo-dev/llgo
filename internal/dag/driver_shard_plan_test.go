package dag

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// irToObjBackend wraps the real pure-Go llvm.Backend so tests exercise real
// Backend.CompileCGU (including its IsFrozen fast-path and full LLVM IR emitter)
// and persist deterministic bytes into DiskCache without requiring external clang.
type irToObjBackend struct {
	be *llvm.Backend
}

func (b *irToObjBackend) ID() string            { return b.be.ID() }
func (b *irToObjBackend) Fingerprint() [32]byte { return b.be.Fingerprint() }
func (b *irToObjBackend) Close() error          { return b.be.Close() }
func (b *irToObjBackend) CompileCGU(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
	irOpts := opts
	irOpts.EmitIR = true
	irOpts.EmitObject = false
	irOpts.EmitBitcode = false
	out, err := b.be.CompileCGU(cgu, irOpts)
	if err != nil {
		return nil, err
	}
	return &backend.CompileOutput{IR: out.IR, Object: []byte(out.IR)}, nil
}

func testHostAddrSize() int64 {
	if ^uintptr(0)>>63 == 1 {
		return 8
	}
	return 4
}

func buildDriverTestMultiShardCGU(pkgPath string, nFuncs int, editConst int64) *lir.CGU {
	addrSize := testHostAddrSize()
	cgu := lir.NewCGU(pkgPath, addrSize)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptr := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	blobT := cgu.AddArrayType(i8, 2048)

	for g := range 8 {
		data := make([]byte, 2048)
		data[0] = byte(g + 1)
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:     fmt.Sprintf("%s.Data%02d", pkgPath, g),
			TypeID:  blobT,
			Linkage: lir.LinkExternal,
			Const:   true,
			Align:   8,
			Data:    data,
		})
	}

	// One heavy solo function (> solo weight threshold).
	solo := cgu.AddFunc(lir.FuncSpec{
		Sym:     pkgPath + ".GiantSolo",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
	})
	sb := solo.AddBlock()
	sacc := solo.AddValue(sb, lir.OpParam, i64, 0, "")
	sone := solo.AddValue(sb, lir.OpConstInt, i64, 1, "")
	for range 400 {
		sacc = solo.AddValue(sb, lir.OpIAdd, i64, 0, "", sacc, sone)
	}
	solo.SetBlock(sb, lir.BlockRet, []ssa.ValueID{sacc}, nil)

	for i := range nFuncs {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     fmt.Sprintf("%s.Fn%03d", pkgPath, i),
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		})
		b := fn.AddBlock()
		acc := fn.AddValue(b, lir.OpParam, i64, 0, "")
		k := int64(i + 1)
		if i == 0 {
			k = editConst
		}
		step := fn.AddValue(b, lir.OpConstInt, i64, k, "")
		_ = fn.AddValue(b, lir.OpSymAddr, ptr, 0, fmt.Sprintf("%s.Data%02d", pkgPath, i%8))
		for range 40 {
			acc = fn.AddValue(b, lir.OpIAdd, i64, 0, "", acc, step)
		}
		fn.SetBlock(b, lir.BlockRet, []ssa.ValueID{acc}, nil)
	}
	cgu.Freeze()
	return cgu
}

func runLazyPlanPipeline(
	t *testing.T,
	drv *Driver,
	dc *DiskCache,
	cgu *lir.CGU,
	opts lir.ShardOptions,
	l2Tag string,
	beOpts backend.Options,
) (refs []ArtifactRef, rebuilt int64, hits int64) {
	t.Helper()
	var counters codegenCounters
	pkgCfg := sha256.Sum256([]byte("driver-shard-plan-cfg"))
	sliceHash := sha256.Sum256([]byte("driver-shard-plan-slice"))
	l2Key := sha256.Sum256([]byte(l2Tag))
	pl := &pkgCodegenPlan{
		pkgPath:     cgu.ID,
		pkgCfg:      pkgCfg,
		sliceHash:   sliceHash,
		preObjKey:   ObjectKey(drv.backend, l2Key, sliceHash, pkgCfg),
		manifestKey: ObjectKey(drv.backend, l2Key, sliceHash, shardManifestConfig(pkgCfg, opts)),
	}
	needPCLN := beOpts.PCLNMode == backend.PCLNExternal && beOpts.EmitObject
	if err := drv.planPackageShards(cgu, opts, pl, dc, needPCLN, &counters); err != nil {
		t.Fatalf("planPackageShards(%s): %v", l2Tag, err)
	}
	var tasks []weightedCodegenTask
	addTask := func(weight int64, fn func(context.Context) error) {
		tasks = append(tasks, weightedCodegenTask{weight: weight, run: fn})
	}
	sem := newPrioritySem(4)
	drv.appendLazyShardCodegenTasks(pl, dc, sem, beOpts, nil, &counters, nil, addTask)
	if len(tasks) > 0 {
		if err := runBoundedTasks(context.Background(), 4, sortWeightedTasks(tasks)); err != nil {
			t.Fatalf("runBoundedTasks(%s): %v", l2Tag, err)
		}
	}
	if pl.goShardCount > 1 {
		storeKeyManifest(dc, pl.manifestKey, pl.goShardKeys)
	}
	pl.goShardPlan = nil
	return pl.goShardRefs, counters.rebuiltCnt.Load(), counters.cacheHitCnt.Load()
}

func TestLazyShardPlanDriverCacheHitSkipsMaterialization(t *testing.T) {
	rawBE, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	be := &irToObjBackend{be: rawBE}
	defer be.Close()

	cacheDir := filepath.Join(t.TempDir(), "cache")
	drv, err := NewDriver(DriverConfig{
		Backend:  be,
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	dc := drv.diskCache
	beOpts := backend.Options{
		Target:     &target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH},
		EmitObject: true,
	}
	shardOpts := lir.ShardOptions{
		TargetShardWeight: 200,
		SoloFuncWeight:    300,
		MaxShards:         8,
		MinFuncsToShard:   8,
		FixedBuckets:      4,
	}

	// 1. Cold build: all shards miss, materialize, and compile with 0 redundant backend verifies.
	cguCold := buildDriverTestMultiShardCGU("example.com/drvshard", 48, 10)
	s0 := lir.SnapshotVerifyStats()
	refs1, rebuilt1, hits1 := runLazyPlanPipeline(t, drv, dc, cguCold, shardOpts, "l2-v1", beOpts)
	s1 := lir.SnapshotVerifyStats()
	if len(refs1) < 5 || rebuilt1 != int64(len(refs1)) || hits1 != 0 {
		t.Fatalf("cold build expected >=5 rebuilt and 0 hits, got len=%d rebuilt=%d hits=%d", len(refs1), rebuilt1, hits1)
	}
	if s1.ShardsMaterialized-s0.ShardsMaterialized != int64(len(refs1)) {
		t.Fatalf("cold build ShardsMaterialized=%d, want %d", s1.ShardsMaterialized-s0.ShardsMaterialized, len(refs1))
	}
	if s1.CGUsVerified-s0.CGUsVerified != int64(len(refs1)) {
		t.Fatalf("cold build CGUsVerified=%d, want exactly %d (1 per materialized shard, 0 in backend)",
			s1.CGUsVerified-s0.CGUsVerified, len(refs1))
	}

	// 2. Hot 1-line edit: l2Key changes (manifest miss), ONLY 1 shard misses L3 cache;
	// all N-1 sibling shards hit L3 directly WITHOUT MaterializeShard!
	cguEdit := buildDriverTestMultiShardCGU("example.com/drvshard", 48, 99)
	s2 := lir.SnapshotVerifyStats()
	refs2, rebuilt2, hits2 := runLazyPlanPipeline(t, drv, dc, cguEdit, shardOpts, "l2-v2", beOpts)
	s3 := lir.SnapshotVerifyStats()
	if len(refs2) != len(refs1) {
		t.Fatalf("hot edit shard count drifted: %d vs %d", len(refs2), len(refs1))
	}
	if rebuilt2 != 1 || hits2 != int64(len(refs1)-1) {
		t.Fatalf("hot 1-line edit expected rebuilt=1 hits=%d, got rebuilt=%d hits=%d", len(refs1)-1, rebuilt2, hits2)
	}
	if matDelta := s3.ShardsMaterialized - s2.ShardsMaterialized; matDelta != 1 {
		t.Fatalf("hot 1-line edit materialized %d shards, want ONLY 1", matDelta)
	}
	if verDelta := s3.CGUsVerified - s2.CGUsVerified; verDelta != 1 {
		t.Fatalf("hot 1-line edit verified %d CGUs, want ONLY 1 (0 in PlanShards, 0 in backend)", verDelta)
	}
	reusedRefs := 0
	for i := range refs1 {
		if refs1[i].Digest == refs2[i].Digest {
			reusedRefs++
		}
	}
	if reusedRefs != len(refs1)-1 {
		t.Fatalf("expected %d identical ArtifactRefs reused from L3, got %d", len(refs1)-1, reusedRefs)
	}

	// 3. Revert back to v1 under a fresh l2Key (manifest miss, ALL shards hit L3):
	// 0 shards materialized, 0 CGUs verified, 0 shards recompiled!
	cguRevert := buildDriverTestMultiShardCGU("example.com/drvshard", 48, 10)
	s4 := lir.SnapshotVerifyStats()
	refs3, rebuilt3, hits3 := runLazyPlanPipeline(t, drv, dc, cguRevert, shardOpts, "l2-v3-reverted", beOpts)
	s5 := lir.SnapshotVerifyStats()
	if rebuilt3 != 0 || hits3 != int64(len(refs1)) || len(refs3) != len(refs1) {
		t.Fatalf("all-hit revert expected rebuilt=0 hits=%d, got rebuilt=%d hits=%d", len(refs1), rebuilt3, hits3)
	}
	if s5.ShardsMaterialized-s4.ShardsMaterialized != 0 || s5.CGUsVerified-s4.CGUsVerified != 0 {
		t.Fatalf("all-hit revert must materialize/verify 0 shards, got mat=%d ver=%d",
			s5.ShardsMaterialized-s4.ShardsMaterialized, s5.CGUsVerified-s4.CGUsVerified)
	}

	// 4. Single-shard bypass path: miss -> compile -> hit via cguKey under new l2Key!
	small := lir.NewCGU("example.com/tinybypass", testHostAddrSize())
	i64 := small.AddType(lir.PhysI64, 8, 8)
	sf := small.AddFunc(lir.FuncSpec{Sym: "example.com/tinybypass.F", Linkage: lir.LinkExternal, Sig: lir.FuncSig{Results: []lir.TypeID{i64}}})
	sb := sf.AddBlock()
	sv := sf.AddValue(sb, lir.OpConstInt, i64, 7, "")
	sf.SetBlock(sb, lir.BlockRet, []ssa.ValueID{sv}, nil)
	small.Freeze()

	refsSmall1, rebSmall1, hitSmall1 := runLazyPlanPipeline(t, drv, dc, small, lir.ShardOptions{}, "small-v1", beOpts)
	if len(refsSmall1) != 1 || rebSmall1 != 1 || hitSmall1 != 0 {
		t.Fatalf("small bypass cold expected 1 rebuilt / 0 hits, got len=%d reb=%d hit=%d", len(refsSmall1), rebSmall1, hitSmall1)
	}
	refsSmall2, rebSmall2, hitSmall2 := runLazyPlanPipeline(t, drv, dc, small, lir.ShardOptions{}, "small-v2-same-cgu", beOpts)
	if len(refsSmall2) != 1 || rebSmall2 != 0 || hitSmall2 != 1 || refsSmall2[0].Digest != refsSmall1[0].Digest {
		t.Fatalf("small bypass cguKey hit expected 0 rebuilt / 1 hit, got len=%d reb=%d hit=%d", len(refsSmall2), rebSmall2, hitSmall2)
	}
}

func TestLazyShardPlanDriverErrorsAndFullCompileReachable(t *testing.T) {
	// 1. planPackageShards propagates PlanShards error on invalid unfrozen CGU.
	rawBE, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	be := &irToObjBackend{be: rawBE}
	defer be.Close()

	drv, err := NewDriver(DriverConfig{
		Backend:  be,
		CacheDir: filepath.Join(t.TempDir(), "err-cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	badCGU := lir.NewCGU("example.com/badplan", testHostAddrSize())
	badCGU.Globals = append(badCGU.Globals, lir.Global{Sym: "bad.g", TypeID: lir.TypeID(99)})
	var counters codegenCounters
	if err := drv.planPackageShards(badCGU, lir.ShardOptions{}, &pkgCodegenPlan{pkgPath: badCGU.ID}, drv.diskCache, false, &counters); err == nil {
		t.Fatal("expected planPackageShards to fail on invalid CGU")
	}

	// 2. appendLazyShardCodegenTasks handles cancelled context and backend errors
	// cleanly for both single-shard bypass and multi-shard plans.
	failBE := &stubUnitBackend{
		onCompile: func(*lir.CGU, backend.Options) (*backend.CompileOutput, error) {
			return nil, fmt.Errorf("injected compile error")
		},
	}
	drvFail, err := NewDriver(DriverConfig{
		Backend:  failBE,
		CacheDir: filepath.Join(t.TempDir(), "fail-cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver(fail): %v", err)
	}
	defer drvFail.Close()

	beOpts := backend.Options{Target: &target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}, EmitObject: true}
	small := lir.NewCGU("example.com/smallerr", testHostAddrSize())
	i64 := small.AddType(lir.PhysI64, 8, 8)
	sf := small.AddFunc(lir.FuncSpec{Sym: "example.com/smallerr.F", Linkage: lir.LinkExternal, Sig: lir.FuncSig{Results: []lir.TypeID{i64}}})
	sb := sf.AddBlock()
	sv := sf.AddValue(sb, lir.OpConstInt, i64, 1, "")
	sf.SetBlock(sb, lir.BlockRet, []ssa.ValueID{sv}, nil)
	small.Freeze()

	for _, tc := range []struct {
		name string
		cgu  *lir.CGU
		opts lir.ShardOptions
	}{
		{"single_bypass", small, lir.ShardOptions{}},
		{"multi_shard", buildDriverTestMultiShardCGU("example.com/multierr", 12, 1), lir.ShardOptions{TargetShardWeight: 50, SoloFuncWeight: 300, MinFuncsToShard: 4, FixedBuckets: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pl := &pkgCodegenPlan{pkgPath: tc.cgu.ID}
			if err := drvFail.planPackageShards(tc.cgu, tc.opts, pl, drvFail.diskCache, false, &counters); err != nil {
				t.Fatalf("planPackageShards: %v", err)
			}
			var tasks []weightedCodegenTask
			drvFail.appendLazyShardCodegenTasks(pl, drvFail.diskCache, newPrioritySem(2), beOpts, nil, &counters, nil, func(w int64, fn func(context.Context) error) {
				tasks = append(tasks, weightedCodegenTask{weight: w, run: fn})
			})
			if len(tasks) == 0 {
				t.Fatal("expected codegen tasks")
			}
			ctxCancel, cancel := context.WithCancel(context.Background())
			cancel()
			if err := tasks[0].run(ctxCancel); err == nil {
				t.Fatal("expected cancelled context error")
			}
			if err := tasks[0].run(context.Background()); err == nil {
				t.Fatal("expected injected backend compile error")
			}
		})
	}

	// 3. Pure-Go (zero-clang) end-to-end compileReachableCGUs covering
	// lowerPackageToCGU -> VerifyAndFreeze -> planPackageShards -> appendLazyShardCodegenTasks.
	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/puregocg\n\ngo 1.24\n")
	writeUnitFile(t, modDir, "main.go", `package main

//go:noinline
func f0(x int) int { return x + 1 }
//go:noinline
func f1(x int) int { return x + 2 }
//go:noinline
func f2(x int) int { return x + 3 }
//go:noinline
func f3(x int) int { return x + 4 }
//go:noinline
func f4(x int) int { return x + 5 }
//go:noinline
func f5(x int) int { return x + 6 }

func main() {
	_ = f0(1) + f1(2) + f2(3) + f3(4) + f4(5) + f5(6)
}
`)
	drvPure, err := NewDriver(DriverConfig{
		Backend:  be,
		CacheDir: filepath.Join(t.TempDir(), "pure-cache"),
		ShardOptions: lir.ShardOptions{
			TargetShardWeight: 1,
			SoloFuncWeight:    10000,
			MinFuncsToShard:   4,
			FixedBuckets:      2,
		},
	})
	if err != nil {
		t.Fatalf("NewDriver(pure): %v", err)
	}
	defer drvPure.Close()

	cfg := build.Config{
		Dir:      modDir,
		Target:   &target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH},
		OptLevel: build.OptO0,
	}
	vBefore := lir.SnapshotVerifyStats()
	arts, _, err := drvPure.InspectPackages(context.Background(), cfg, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(pure): %v", err)
	}
	vAfter := lir.SnapshotVerifyStats()
	if len(arts) == 0 {
		t.Fatal("InspectPackages(pure) returned empty map")
	}
	if delta := vAfter.CGUsVerified - vBefore.CGUsVerified; delta != int64(len(arts)) {
		t.Fatalf("InspectPackages(pure) CGUsVerified delta = %d, want exactly %d (1 per lowered package, 0 redundant freeze verifies)",
			delta, len(arts))
	}
	var entryPkg string
	for p, art := range arts {
		if art == nil || art.CGU == nil || !art.CGU.IsFrozen() {
			t.Fatalf("lowerPackageToCGU(%s) must return a frozen CGU, got art=%v", p, art)
		}
		if p == "main" || p == "example.com/puregocg" {
			entryPkg = p
		}
	}
	if entryPkg == "" {
		t.Fatalf("entry package not found in InspectPackages: %v", arts)
	}

	var m1 BuildMetrics
	sched := NewScheduler(drvPure.memory, 2)
	prep, err := drvPure.prepareFrontendAndIPA(context.Background(), cfg, []string{"."}, drvPure.diskCache, sched, &m1, nil)
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA(pure): %v", err)
	}
	gcProf, _, err := parseGCProfile(cfg.GCProfile, prep.spec)
	if err != nil {
		t.Fatalf("parseGCProfile: %v", err)
	}
	coroMode, err := parseCoroMode(cfg.CoroMode, prep.spec)
	if err != nil {
		t.Fatalf("parseCoroMode: %v", err)
	}
	tr := newTraceRecorder(true)
	pkgRefs, err := drvPure.compileReachableCGUs(
		context.Background(), cfg, prep, drvPure.diskCache, sched, newPrioritySem(2),
		gcProf, coroMode, [32]byte{1}, beOpts, &m1, tr,
	)
	if err != nil {
		t.Fatalf("compileReachableCGUs(pure): %v", err)
	}
	if len(pkgRefs[entryPkg]) < 2 || m1.CGUsRebuilt < 2 {
		t.Fatalf("expected >= 2 sharded refs compiled for %s, got refs=%d rebuilt=%d",
			entryPkg, len(pkgRefs[entryPkg]), m1.CGUsRebuilt)
	}
	foundStage7LLVM := false
	for _, ev := range tr.events {
		if len(ev.Name) >= 5 && ev.Name[:5] == "llvm:" {
			if ev.Cat != "stage7" {
				t.Fatalf("LLVM trace event %q has category %q, want \"stage7\"", ev.Name, ev.Cat)
			}
			foundStage7LLVM = true
		}
	}
	if !foundStage7LLVM {
		t.Fatal("expected at least one stage7 llvm trace event")
	}
}
