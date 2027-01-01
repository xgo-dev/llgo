package dag

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/packages"
)

func TestCodegenMemoryHelpers(t *testing.T) {
	t.Run("ReleasePkg", func(t *testing.T) {
		var nilEntry *l2Entry
		nilEntry.releasePkg()      // Must be a safe no-op.
		nilEntry.releaseFullPkg()  // Must be a safe no-op.
		nilEntry.clearRawSummary() // Must be a safe no-op.

		p := goir.NewPackage("main", 8, 8)
		exp := goir.NewPackage("main", 8, 8)
		e := &l2Entry{pkgPath: "main", pkg: p, exportPkg: exp, rawSummary: &goir.RawSummary{PkgPath: "main"}}
		e.releaseFullPkg()
		if e.pkgSnapshot() != nil {
			t.Fatalf("releaseFullPkg failed to clear full pkg")
		}
		if e.exportPkg != exp {
			t.Fatalf("releaseFullPkg unexpectedly cleared exportPkg")
		}
		e.clearRawSummary()
		if e.rawSummary != nil {
			t.Fatalf("clearRawSummary failed to clear rawSummary")
		}
		e.releasePkg()
		if e.pkgSnapshot() != nil || e.exportPkg != nil {
			t.Fatalf("releasePkg failed to clear pkg/exportPkg")
		}
	})

	t.Run("CodegenSchedulerWorkers", func(t *testing.T) {
		if got := codegenSchedulerWorkers(1); got != 2 {
			t.Fatalf("codegenSchedulerWorkers(1) = %d, want 2", got)
		}
		if got := codegenSchedulerWorkers(4); got != 6 {
			t.Fatalf("codegenSchedulerWorkers(4) = %d, want 6", got)
		}
		if got := codegenSchedulerWorkers(16); got != 20 {
			t.Fatalf("codegenSchedulerWorkers(16) = %d, want 20", got)
		}
	})

	t.Run("ShardPlanLeaseReleasesAfterFinalMaterialize", func(t *testing.T) {
		cgu := lir.NewCGU("lease.test", 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		for _, sym := range []string{"lease.F1", "lease.F2"} {
			fn := cgu.AddFunc(lir.FuncSpec{
				Sym:     sym,
				Sig:     lir.FuncSig{Results: []lir.TypeID{i64}},
				Linkage: lir.LinkExternal,
			})
			b0 := fn.AddBlock()
			v := fn.AddValue(b0, lir.OpConstInt, i64, 1, "")
			fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{v}, nil)
		}
		cgu.Freeze()
		plan, err := lir.PlanShards(cgu, lir.ShardOptions{MaxShards: 2, MinFuncsToShard: 2, TargetShardWeight: 1})
		if err != nil {
			t.Fatalf("PlanShards: %v", err)
		}
		if plan.NumShards() < 2 {
			t.Fatalf("expected >= 2 shards, got %d", plan.NumShards())
		}
		pl := &pkgCodegenPlan{pkgPath: "lease", goShardPlan: plan}
		lease := &shardPlanLease{pl: pl, plan: plan, remaining: plan.NumShards()}
		for si := range plan.NumShards() - 1 {
			if _, _, err := lease.materializeAndRelease(si); err != nil {
				t.Fatalf("materialize shard %d: %v", si, err)
			}
			if pl.goShardPlan == nil {
				t.Fatalf("goShardPlan released early after shard %d/%d", si+1, plan.NumShards())
			}
		}
		if _, _, err := lease.materializeAndRelease(plan.NumShards() - 1); err != nil {
			t.Fatalf("materialize final shard: %v", err)
		}
		if pl.goShardPlan != nil || lease.plan != nil {
			t.Fatalf("goShardPlan was not released immediately after final shard materialization")
		}
	})

	t.Run("EntrySourceBytes", func(t *testing.T) {
		if got := entrySourceBytes(nil, nil); got != 0 {
			t.Fatalf("nil node entrySourceBytes = %d, want 0", got)
		}
		dir := t.TempDir()
		diskFile := filepath.Join(dir, "disk.go")
		if err := os.WriteFile(diskFile, []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ovFile := filepath.Join(dir, "ov.go")
		node := &packages.GraphNode{
			Dir:     dir,
			GoFiles: []string{diskFile, ovFile},
		}
		overlay := map[string][]byte{ovFile: []byte("package main\nfunc main() {}\n")}
		want := int64(len("package main\n") + len(overlay[ovFile]))
		if got := entrySourceBytes(node, overlay); got != want {
			t.Fatalf("entrySourceBytes = %d, want %d", got, want)
		}
	})

	t.Run("ResolvePkgShardOpts", func(t *testing.T) {
		dir := t.TempDir()
		smallPath := filepath.Join(dir, "small.go")
		giantPath := filepath.Join(dir, "giant.go")
		smallNode := &packages.GraphNode{Dir: dir, GoFiles: []string{smallPath}}
		giantNode := &packages.GraphNode{Dir: dir, GoFiles: []string{giantPath}}
		overlay := map[string][]byte{
			smallPath: make([]byte, giantEntrySourceThreshold-1),
			giantPath: make([]byte, giantEntrySourceThreshold),
		}

		if got := resolvePkgShardOpts(lir.ShardOptions{}, "main", smallNode, overlay); got != (lir.ShardOptions{}) {
			t.Fatalf("small package shard opts = %+v, want zero", got)
		}
		gotGiant := resolvePkgShardOpts(lir.ShardOptions{}, "main", giantNode, overlay)
		if gotGiant.MaxShards != giantPkgMaxShards || gotGiant.MaxShardWeight != giantPkgMaxShardWeight || gotGiant.FixedBuckets != 0 {
			t.Fatalf("giant package shard opts = %+v, want MaxShards=%d MaxShardWeight=%d FixedBuckets=0",
				gotGiant, giantPkgMaxShards, giantPkgMaxShardWeight)
		}
		if got := resolvePkgShardOpts(lir.ShardOptions{}, "runtime", giantNode, overlay); got != (lir.ShardOptions{MaxShards: 8}) {
			t.Fatalf("runtime package shard opts = %+v, want MaxShards=8", got)
		}
		explicit := lir.ShardOptions{MaxShards: 2, FixedBuckets: 2}
		if got := resolvePkgShardOpts(explicit, "main", giantNode, overlay); got != explicit {
			t.Fatalf("explicit shard opts overridden: got %+v, want %+v", got, explicit)
		}
	})

	t.Run("MaybeReclaimGiantPkgMemory", func(t *testing.T) {
		maybeReclaimGiantPkgMemory(giantGoIRFreeThreshold - 1)
		maybeReclaimGiantPkgMemory(giantGoIRFreeThreshold)
	})

	t.Run("CodegenTaskParallelCapForLimit", func(t *testing.T) {
		normal := []weightedCodegenTask{{weight: 4096}, {weight: 8192}}
		medHeavy := []weightedCodegenTask{{weight: heavyShardWeightThreshold}, {weight: heavyShardWeightThreshold + 1024}}
		heavy := []weightedCodegenTask{{weight: heavyShardWeightThreshold}, {weight: heavyShardWeightThreshold * 2}}
		giant := []weightedCodegenTask{{weight: giantShardWeightThreshold}, {weight: giantShardWeightThreshold}}
		single := []weightedCodegenTask{{weight: heavyShardWeightThreshold * 4}}

		if got := codegenTaskParallelCapForLimit(16, single, 1<<30); got != 16 {
			t.Fatalf("single task cap = %d, want 16", got)
		}
		if got := codegenTaskParallelCapForLimit(16, normal, 1<<30); got != 16 {
			t.Fatalf("normal shards cap = %d, want 16", got)
		}
		if got := codegenTaskParallelCapForLimit(16, giant, math.MaxInt64); got != heavyShardMaxParallel {
			t.Fatalf("giant shards unlimited cap = %d, want %d", got, heavyShardMaxParallel)
		}
		if got := codegenTaskParallelCapForLimit(16, heavy, math.MaxInt64); got != heavyShardMaxParallel*2 {
			t.Fatalf("heavy shards unlimited cap = %d, want %d", got, heavyShardMaxParallel*2)
		}
		if got := codegenTaskParallelCapForLimit(16, medHeavy, 2<<30); got != 6 {
			t.Fatalf("medium-heavy shards 2GiB cap = %d, want 6", got)
		}
		if got := codegenTaskParallelCapForLimit(16, medHeavy, 1<<30); got != 3 {
			t.Fatalf("medium-heavy shards 1GiB cap = %d, want 3", got)
		}
		if got := codegenTaskParallelCapForLimit(4, giant, 3<<30); got != 2 {
			t.Fatalf("giant shards 3GiB workerCap=4 cap = %d, want 2", got)
		}
		if got := codegenTaskParallelCapForLimit(16, giant, 3<<30); got != 2 {
			t.Fatalf("giant shards 3GiB cap = %d, want 2", got)
		}
		if got := codegenTaskParallelCapForLimit(16, giant, 2<<30); got != 1 {
			t.Fatalf("giant shards 2GiB cap = %d, want 1", got)
		}
		if got := codegenTaskParallelCapForLimit(4, giant, 1536<<20); got != 1 {
			t.Fatalf("giant shards 1536MiB workerCap=4 cap = %d, want 1", got)
		}
		if got := codegenTaskParallelCapForLimit(16, heavy, 1<<30); got != 1 {
			t.Fatalf("heavy shards 1GiB cap = %d, want 1", got)
		}
		if got := codegenTaskParallelCapForLimit(1, heavy, 4<<30); got != 1 {
			t.Fatalf("heavy shards workerCap=1 = %d, want 1", got)
		}
	})

	t.Run("CodegenShardSlotsForLimit", func(t *testing.T) {
		if got := codegenShardSlotsForLimit(16, heavyShardWeightThreshold-1, 2<<30); got != 1 {
			t.Fatalf("normal weight slots = %d, want 1", got)
		}
		if got := codegenShardSlotsForLimit(16, heavyShardWeightThreshold, 2<<30); got != 3 {
			t.Fatalf("medium-heavy weight 2GiB slots = %d, want 3", got)
		}
		if got := codegenShardSlotsForLimit(16, heavyShardWeightThreshold, 1<<30); got != 6 {
			t.Fatalf("medium-heavy weight 1GiB slots = %d, want 6", got)
		}
		if got := codegenShardSlotsForLimit(16, heavyShardWeightThreshold, 20<<30); got != 1 {
			t.Fatalf("medium-heavy weight high-RAM slots = %d, want 1", got)
		}
		if got := codegenShardSlotsForLimit(16, heavyShardWeightThreshold*2, 2<<30); got != 6 {
			t.Fatalf("heavy weight 2GiB slots = %d, want 6", got)
		}
		if got := codegenShardSlotsForLimit(16, giantShardWeightThreshold, math.MaxInt64); got != 4 {
			t.Fatalf("giant weight unlimited slots = %d, want 4", got)
		}
		if got := codegenShardSlotsForLimit(4, giantShardWeightThreshold, 3<<30); got != 2 {
			t.Fatalf("giant weight 3GiB workerCap=4 slots = %d, want 2", got)
		}
		if got := codegenShardSlotsForLimit(16, giantShardWeightThreshold, 3<<30); got != 8 {
			t.Fatalf("giant weight 3GiB workerCap=16 slots = %d, want 8", got)
		}
		if got := codegenShardSlotsForLimit(4, giantShardWeightThreshold, 2<<30); got != 4 {
			t.Fatalf("giant weight 2GiB workerCap=4 slots = %d, want 4", got)
		}
		if got := codegenShardSlotsForLimit(16, giantShardWeightThreshold, 2<<30); got != 16 {
			t.Fatalf("giant weight 2GiB slots = %d, want 16", got)
		}
		if got := codegenShardSlotsForLimit(4, giantShardWeightThreshold, 1536<<20); got != 4 {
			t.Fatalf("giant weight 1536MiB workerCap=4 slots = %d, want 4", got)
		}
		if got := codegenShardSlotsForLimit(16, giantShardWeightThreshold, 1<<30); got != 16 {
			t.Fatalf("giant weight 1GiB slots = %d, want 16", got)
		}
		if got := codegenShardSlotsForLimit(1, giantShardWeightThreshold, 1<<30); got != 1 {
			t.Fatalf("workerCap=1 slots = %d, want 1", got)
		}
		if got := codegenShardSlotsForLimit(16, heavyShardWeightThreshold*2, 22<<30); got != 1 {
			t.Fatalf("heavy weight high-RAM slots = %d, want 1", got)
		}
		if got := codegenShardSlotsForLimit(16, giantShardWeightThreshold, 22<<30); got != 1 {
			t.Fatalf("giant weight high-RAM slots = %d, want 1", got)
		}
	})

	t.Run("EffectiveNativeCodegenMemLimitFor", func(t *testing.T) {
		giant := []weightedCodegenTask{{weight: giantShardWeightThreshold}, {weight: giantShardWeightThreshold}}
		medHeavy := []weightedCodegenTask{{weight: heavyShardWeightThreshold}, {weight: heavyShardWeightThreshold}}

		// Unknown host RAM conservatively falls back to GOMEMLIMIT.
		if got := effectiveNativeCodegenMemLimitFor(2<<30, 0); got != 2<<30 {
			t.Fatalf("unknown hostRAM limit = %d, want 2GiB", got)
		}
		if cap := codegenTaskParallelCapForLimit(16, giant, effectiveNativeCodegenMemLimitFor(2<<30, 0)); cap != 1 {
			t.Fatalf("unknown hostRAM + 2GiB GOMEMLIMIT giant cap = %d, want 1", cap)
		}

		// Tight 4 GiB hosted runner stays strictly protected at 1 giant shard.
		tight4 := effectiveNativeCodegenMemLimitFor(2<<30, 4<<30)
		if cap := codegenTaskParallelCapForLimit(4, giant, tight4); cap != 1 {
			t.Fatalf("4GiB host + 2GiB GOMEMLIMIT giant cap = %d (avail=%d), want 1", cap, tight4)
		}
		tight4LowGo := effectiveNativeCodegenMemLimitFor(1<<30, 4<<30)
		if cap := codegenTaskParallelCapForLimit(4, giant, tight4LowGo); cap != 1 {
			t.Fatalf("4GiB host + 1GiB GOMEMLIMIT giant cap = %d (avail=%d), want 1", cap, tight4LowGo)
		}

		// Tight 2 GiB cgroup container stays protected even when GOMEMLIMIT=off.
		tight2 := effectiveNativeCodegenMemLimitFor(math.MaxInt64, 2<<30)
		if cap := codegenTaskParallelCapForLimit(8, giant, tight2); cap != 1 {
			t.Fatalf("2GiB cgroup + unlimited GOMEMLIMIT giant cap = %d (avail=%d), want 1", cap, tight2)
		}

		// 7 GiB GitHub runner with GOMEMLIMIT=2GiB safely runs 2 giant shards.
		med7 := effectiveNativeCodegenMemLimitFor(2<<30, 7<<30)
		if cap := codegenTaskParallelCapForLimit(4, giant, med7); cap != 2 {
			t.Fatalf("7GiB host + 2GiB GOMEMLIMIT giant cap = %d (avail=%d), want 2", cap, med7)
		}

		// High-RAM workstations with unbounded GOMEMLIMIT saturate all 16 cores.
		for _, hostRAM := range []int64{32 << 30, 64 << 30} {
			avail := effectiveNativeCodegenMemLimitFor(math.MaxInt64, hostRAM)
			if cap := codegenTaskParallelCapForLimit(16, giant, avail); cap != 16 {
				t.Fatalf("%dGiB workstation unlimited GOMEMLIMIT giant cap = %d (avail=%d), want 16", hostRAM>>30, cap, avail)
			}
			if slots := codegenShardSlotsForLimit(16, giantShardWeightThreshold, avail); slots != 1 {
				t.Fatalf("%dGiB workstation unlimited GOMEMLIMIT giant slots = %d, want 1", hostRAM>>30, slots)
			}
		}

		// High-RAM runners with explicit GOMEMLIMIT derive a proportional native
		// budget (min(hostAvail, max(goMemLimit*2, 1GiB))) so Go + clang stays bounded.
		avail2G := effectiveNativeCodegenMemLimitFor(2<<30, 64<<30)
		if avail2G != 4<<30 {
			t.Fatalf("64GiB host + 2GiB GOMEMLIMIT avail = %d, want 4GiB", avail2G)
		}
		if slots := codegenShardSlotsForLimit(16, heavyShardWeightThreshold, avail2G); slots != 2 {
			t.Fatalf("64GiB host + 2GiB GOMEMLIMIT med-heavy slots = %d, want 2", slots)
		}
		avail1G := effectiveNativeCodegenMemLimitFor(1<<30, 64<<30)
		if avail1G != 2<<30 {
			t.Fatalf("64GiB host + 1GiB GOMEMLIMIT avail = %d, want 2GiB", avail1G)
		}
		if cap := codegenTaskParallelCapForLimit(16, medHeavy, avail1G); cap != 6 {
			t.Fatalf("64GiB host + 1GiB GOMEMLIMIT med-heavy cap = %d, want 6", cap)
		}

		// Explicit LLGO_MEM_BUDGET takes top priority as total process-group budget.
		if got := parseMemBudgetEnv("4GiB"); got != 4<<30 {
			t.Fatalf("parseMemBudgetEnv(4GiB) = %d, want 4GiB", got)
		}
		if got := parseMemBudgetEnv("1.5GiB"); got != 1536<<20 {
			t.Fatalf("parseMemBudgetEnv(1.5GiB) = %d, want 1536MiB", got)
		}
		if got := parseMemBudgetEnv("off"); got != 0 {
			t.Fatalf("parseMemBudgetEnv(off) = %d, want 0", got)
		}
		t.Setenv("LLGO_MEM_BUDGET", "2GiB")
		budget2G := effectiveNativeCodegenMemLimitForBudget(parseMemBudgetEnv("2GiB"), 1<<30, 64<<30)
		if budget2G != 1<<30 {
			t.Fatalf("LLGO_MEM_BUDGET=2GiB + 1GiB GOMEMLIMIT avail = %d, want 1GiB", budget2G)
		}
		budget4GUnsetGo := effectiveNativeCodegenMemLimitForBudget(parseMemBudgetEnv("4GiB"), math.MaxInt64, 64<<30)
		if budget4GUnsetGo <= 2<<30 || budget4GUnsetGo >= 3<<30 {
			t.Fatalf("LLGO_MEM_BUDGET=4GiB (unset GOMEMLIMIT) avail = %d, want ~2.67GiB", budget4GUnsetGo)
		}
		if got := effectiveNativeCodegenMemLimit(); got >= 2<<30 {
			t.Fatalf("effectiveNativeCodegenMemLimit() with LLGO_MEM_BUDGET=2GiB = %d, want < 2GiB", got)
		}
		if got := pendingPlanCapForLimit(16, budget2G); got > 4 {
			t.Fatalf("pendingPlanCapForLimit under LLGO_MEM_BUDGET=2GiB = %d, want <= 4", got)
		}
		if got := midendGuardCapForLimit(16, budget2G); got != 4 {
			t.Fatalf("midendGuardCapForLimit under LLGO_MEM_BUDGET=2GiB = %d, want 4", got)
		}
	})

	t.Run("ParseLinuxMemoryLimits", func(t *testing.T) {
		meminfo := "MemTotal:       33554432 kB\nMemFree:        16777216 kB\n"
		if got := parseLinuxMemoryLimits(meminfo, "max", ""); got != 32<<30 {
			t.Fatalf("parseLinuxMemoryLimits(unlimited cgroup) = %d, want %d", got, int64(32<<30))
		}
		if got := parseLinuxMemoryLimits(meminfo, "4294967296", ""); got != 4<<30 {
			t.Fatalf("parseLinuxMemoryLimits(cgroup v2 4GiB) = %d, want %d", got, int64(4<<30))
		}
		if got := parseLinuxMemoryLimits(meminfo, "", "2147483648"); got != 2<<30 {
			t.Fatalf("parseLinuxMemoryLimits(cgroup v1 2GiB) = %d, want %d", got, int64(2<<30))
		}
		if got := parseLinuxMemoryLimits(meminfo, "", "9223372036854771712"); got != 32<<30 {
			t.Fatalf("parseLinuxMemoryLimits(cgroup v1 sentinel) = %d, want %d", got, int64(32<<30))
		}
	})
}

func TestPrioritySemAcquireSlotsAndCancelUnblocks(t *testing.T) {
	sem := newPrioritySem(4)

	// Hold 2 slots so a 4-slot waiter must block at the head of waiters.
	rel2, err := sem.AcquireSlots(context.Background(), 100, 2)
	if err != nil {
		t.Fatalf("AcquireSlots(2): %v", err)
	}

	cCtx, cancel := context.WithCancel(context.Background())
	heavyDone := make(chan error, 1)
	go func() {
		rel, err := sem.AcquireSlots(cCtx, 1000, 4)
		if rel != nil {
			rel()
		}
		heavyDone <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sem.mu.Lock()
		n := len(sem.waiters)
		sem.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// A 1-slot waiter behind the blocked 4-slot head must wait (no starvation of heavy head).
	smallAcquired := make(chan struct{})
	go func() {
		rel, err := sem.AcquireSlots(context.Background(), 10, 1)
		if err != nil {
			t.Errorf("AcquireSlots(1): %v", err)
			return
		}
		close(smallAcquired)
		rel()
	}()

	for time.Now().Before(deadline) {
		sem.mu.Lock()
		n := len(sem.waiters)
		sem.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Cancelling the blocked 4-slot head must immediately unblock the 1-slot waiter behind it!
	cancel()
	if err := <-heavyDone; err == nil {
		t.Fatal("expected cancelled 4-slot waiter to return error")
	}
	select {
	case <-smallAcquired:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelling blocked head waiter failed to wake eligible waiter behind it")
	}
	rel2()

	// Verify full capacity restored cleanly.
	relAll, err := sem.AcquireSlots(context.Background(), 50, 99)
	if err != nil {
		t.Fatalf("AcquireSlots(clamped): %v", err)
	}
	relAll()
}

func TestAsyncDiskWriterBoundedFlushAndClose(t *testing.T) {
	// Nil writer executes inline without panicking.
	var nilW *asyncDiskWriter
	var ran atomic.Bool
	nilW.Go(func() { ran.Store(true) })
	nilW.Flush()
	nilW.Close()
	if !ran.Load() {
		t.Fatal("nil asyncDiskWriter.Go did not run inline")
	}

	w := newAsyncDiskWriter(2, 4)
	var done atomic.Int32
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.Go(func() {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				inFlight.Add(-1)
				done.Add(1)
			})
		}()
	}
	wg.Wait()
	w.Flush()
	if got := done.Load(); got != 16 {
		t.Fatalf("after Flush done=%d, want 16", got)
	}
	if got := maxInFlight.Load(); got > 2 {
		t.Fatalf("asyncDiskWriter exceeded worker cap: maxInFlight=%d, want <= 2", got)
	}
	w.Go(func() { done.Add(1) })
	w.Close()
	w.Close() // Idempotent close.
	if got := done.Load(); got != 17 {
		t.Fatalf("after Close done=%d, want 17", got)
	}
}
