package dag

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

// shardPlanLease reference-counts pending shard materializations for one
// package so pl.goShardPlan (and its underlying source *lir.CGU) is cleared as
// soon as the last missed shard finishes lir.MaterializeShardMove, BEFORE the
// final clang subprocess compiles it.
type shardPlanLease struct {
	mu        sync.Mutex
	pl        *pkgCodegenPlan
	plan      *lir.ShardPlan
	remaining int
	onRelease func()
}

func (l *shardPlanLease) materializeAndRelease(shardIdx int) (*lir.CGU, string, error) {
	l.mu.Lock()
	plan := l.plan
	l.mu.Unlock()
	if plan == nil {
		return nil, "", fmt.Errorf("dag: shard plan already released")
	}
	shardID := plan.ShardID(shardIdx)
	shardCGU, err := lir.MaterializeShardMove(plan, shardIdx)
	l.releaseOne()
	return shardCGU, shardID, err
}

func (l *shardPlanLease) discardAndRelease(shardIdx int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	plan := l.plan
	l.mu.Unlock()
	if plan != nil {
		plan.DiscardShard(shardIdx)
	}
	l.releaseOne()
}

func (l *shardPlanLease) releaseOne() {
	if l == nil {
		return
	}
	var cb func()
	l.mu.Lock()
	if l.remaining > 0 {
		l.remaining--
		if l.remaining == 0 {
			l.plan = nil
			if l.pl != nil {
				l.pl.goShardPlan = nil
			}
			cb = l.onRelease
			l.onRelease = nil
		}
	}
	l.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// planPackageShards builds a read-only lir.ShardPlan for cgu, computes every
// shard's L3 ObjectKey directly from ShardPlanEntry.ContentHash, and probes the
// L3 DiskCache BEFORE any shard materialization. Every L3 hit populates
// pl.goShardRefs[si] immediately without calling lir.MaterializeShard; if all
// shards hit L3, pl.goShardPlan is dropped immediately so the source CGU can be
// reclaimed without waiting for the codegen action.
func (d *Driver) planPackageShards(
	cgu *lir.CGU,
	pkgShardOpts lir.ShardOptions,
	pl *pkgCodegenPlan,
	diskCache *DiskCache,
	needPCLN bool,
	counters *codegenCounters,
) error {
	plan, err := lir.PlanShards(cgu, pkgShardOpts)
	if err != nil {
		return fmt.Errorf("dag: plan shards %s: %w", pl.pkgPath, err)
	}
	n := plan.NumShards()
	pl.goShardCount = n
	pl.goShardKeys = make([][32]byte, n)
	pl.goShardRefs = make([]ArtifactRef, n)
	pl.goShardHits = make([]bool, n)
	for si := range n {
		pl.goShardKeys[si] = ObjectKey(d.backend, plan.ContentHash(si), pl.sliceHash, pl.pkgCfg)
	}

	if n == 1 {
		if ref, hit := getCachedObjectRef(diskCache, pl.goShardKeys[0], needPCLN); hit {
			if copyCachedObjectAlias(diskCache, pl.preObjKey, ref, needPCLN) {
				counters.cacheHitCnt.Add(1)
				pl.goShardRefs[0] = ref
				pl.goShardHits[0] = true
				pl.goShardPlan = nil
				return nil
			}
		}
		pl.goShardPlan = plan
		return nil
	}

	misses := 0
	for si := range n {
		if ref, hit := getCachedObjectRef(diskCache, pl.goShardKeys[si], needPCLN); hit {
			counters.cacheHitCnt.Add(1)
			pl.goShardRefs[si] = ref
			pl.goShardHits[si] = true
			plan.DiscardShard(si)
			continue
		}
		misses++
	}
	if misses == 0 {
		// All shards already exist in L3; record the manifest and drop the plan
		// immediately without materializing a single shard CGU.
		storeKeyManifest(diskCache, pl.manifestKey, pl.goShardKeys)
		pl.goShardPlan = nil
		return nil
	}
	pl.goShardPlan = plan
	pl.goNeedsManifest = true
	return nil
}

// compileAndCachePlannedShard acquires codegenSem, materializes shardIdx from
// lease (releasing the underlying ShardPlan as soon as the final missed shard
// materializes), emits it through the compiler, records tracing/timing metrics,
// and stores the artifact under storeKey (optionally aliasing aliasKey on
// single-shard packages). Shared by single-shard and multi-shard codegen tasks
// so both paths stay consistent.
func (d *Driver) compileAndCachePlannedShard(
	tCtx context.Context,
	lease *shardPlanLease,
	shardIdx int,
	pPath string,
	singleShard bool,
	storeKey [32]byte,
	aliasKey *[32]byte,
	taskWeight int64,
	prioWeight int64,
	diskCache *DiskCache,
	codegenSem *prioritySem,
	backendOpts backend.Options,
	tState *buildTraceState,
	onSpan func(traceSpanRef),
	counters *codegenCounters,
	trace *traceRecorder,
) (ArtifactRef, error) {
	slots := codegenShardSlots(codegenSem.Cap(), taskWeight)
	release, aerr := codegenSem.AcquireSlots(tCtx, prioWeight, slots)
	if aerr != nil {
		lease.discardAndRelease(shardIdx)
		return ArtifactRef{}, aerr
	}
	defer release()

	cgLane := trace.acquireLane()
	defer trace.releaseLane(cgLane)

	shardCGU, shardID, merr := lease.materializeAndRelease(shardIdx)
	if merr != nil {
		if singleShard {
			return ArtifactRef{}, fmt.Errorf("dag: materialize CGU %s: %w", pPath, merr)
		}
		return ArtifactRef{}, fmt.Errorf("dag: materialize shard %s: %w", shardID, merr)
	}
	if shardCGU.ID != "" {
		shardID = shardCGU.ID
	}
	llvmStart := time.Now()
	out, cerr := d.emitCGU(tCtx, shardCGU, backendOpts)
	shardCGU = nil
	if cerr != nil {
		if singleShard {
			return ArtifactRef{}, fmt.Errorf("dag: llvm codegen %s: %w", pPath, cerr)
		}
		return ArtifactRef{}, fmt.Errorf("dag: llvm shard %s: %w", shardID, cerr)
	}
	payload, perr := selectBackendArtifact(out, backendOpts)
	if perr != nil {
		if singleShard {
			return ArtifactRef{}, fmt.Errorf("dag: llvm codegen %s: %w", pPath, perr)
		}
		return ArtifactRef{}, fmt.Errorf("dag: llvm shard %s: %w", shardID, perr)
	}
	llvmEnd := time.Now()
	counters.llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
	var llvmRef traceSpanRef
	if singleShard {
		llvmRef = trace.recordSpan("llvm:"+pPath, "stage7", cgLane, llvmStart, llvmEnd, map[string]any{
			"pkg":   pPath,
			"bytes": len(payload),
		})
	} else {
		llvmRef = trace.recordSpan("llvm:"+shardID, "stage7", cgLane, llvmStart, llvmEnd, map[string]any{
			"pkg":   pPath,
			"shard": shardID,
			"bytes": len(payload),
		})
	}
	tState.recordCodegen(pPath, false, llvmRef)
	if onSpan != nil {
		onSpan(llvmRef)
	}
	needPCLN := needsPerCGUPCLNUnits(backendOpts)
	ref, serr := putCachedObjectRef(diskCache, storeKey, payload, out.PCLN, needPCLN)
	if serr != nil {
		if singleShard {
			return ArtifactRef{}, fmt.Errorf("dag: cache L3 artifact %s: %w", pPath, serr)
		}
		return ArtifactRef{}, fmt.Errorf("dag: cache L3 shard %s: %w", shardID, serr)
	}
	if aliasKey != nil {
		_ = copyCachedObjectAlias(diskCache, *aliasKey, ref, needPCLN)
	}
	counters.rebuiltCnt.Add(1)
	maybeReclaimBoundedShardMemory(taskWeight)
	return ref, nil
}

// appendLazyShardCodegenTasks schedules backend codegen tasks ONLY for shards
// that missed the L3 DiskCache probe in planPackageShards, deferring
// lir.MaterializeShard until inside objFlight.Do + codegenSem so cache-hit
// shards are never cloned or verified.
func (d *Driver) appendLazyShardCodegenTasks(
	pl *pkgCodegenPlan,
	diskCache *DiskCache,
	codegenSem *prioritySem,
	backendOpts backend.Options,
	tState *buildTraceState,
	counters *codegenCounters,
	trace *traceRecorder,
	addTask func(weight int64, fn func(context.Context) error),
) {
	d.appendLazyShardCodegenTasksWithPrio(
		pl, diskCache, codegenSem, backendOpts, tState, false, 0, nil, nil, counters, trace,
		func(schedWeight, _ int64, fn func(context.Context) error) {
			addTask(schedWeight, fn)
		},
	)
}

func shardSchedulingWeight(plan *lir.ShardPlan, si int, linearWeight int64) int64 {
	w := max(plan.ScheduleWeight(si), linearWeight)
	if plan.Entry(si).Kind == lir.ShardSolo && w < criticalShardFloor {
		w = criticalShardFloor
	}
	return w
}

func (d *Driver) appendLazyShardCodegenTasksWithPrio(
	pl *pkgCodegenPlan,
	diskCache *DiskCache,
	codegenSem *prioritySem,
	backendOpts backend.Options,
	tState *buildTraceState,
	isShared bool,
	pkgAffinity int,
	onSpan func(traceSpanRef),
	onPlanRelease func(),
	counters *codegenCounters,
	trace *traceRecorder,
	addTask func(schedWeight, linearWeight int64, fn func(context.Context) error),
) {
	plan := pl.goShardPlan
	if plan == nil {
		if onPlanRelease != nil {
			onPlanRelease()
		}
		return
	}
	needPCLN := needsPerCGUPCLNUnits(backendOpts)
	pPath := pl.pkgPath
	if plan.NumShards() == 1 {
		if len(pl.goShardHits) > 0 && pl.goShardHits[0] {
			pl.goShardPlan = nil
			if onPlanRelease != nil {
				onPlanRelease()
			}
			return
		}
		preKey := pl.preObjKey
		cguKey := pl.goShardKeys[0]
		linearWeight := max(int64(plan.Weight(0)), 1)
		schedWeight := shardSchedulingWeight(plan, 0, linearWeight)
		prioWeight := codegenCPUPriority(isShared, pkgAffinity, schedWeight)
		lease := &shardPlanLease{pl: pl, plan: plan, remaining: 1, onRelease: onPlanRelease}
		addTask(schedWeight, linearWeight, func(tCtx context.Context) error {
			if err := tCtx.Err(); err != nil {
				lease.discardAndRelease(0)
				return err
			}
			leasedToCompile := false
			defer func() {
				if !leasedToCompile {
					lease.discardAndRelease(0)
				}
			}()
			ref, err := d.doObjFlight(diskCache, preKey, func() (ArtifactRef, error) {
				if ref, hit := getCachedObjectRef(diskCache, preKey, needPCLN); hit {
					counters.cacheHitCnt.Add(1)
					return ref, nil
				}
				if ref, hit := getCachedObjectRef(diskCache, cguKey, needPCLN); hit {
					if copyCachedObjectAlias(diskCache, preKey, ref, needPCLN) {
						counters.cacheHitCnt.Add(1)
						return ref, nil
					}
				}
				leasedToCompile = true
				return d.compileAndCachePlannedShard(
					tCtx, lease, 0, pPath, true, preKey, &cguKey, linearWeight, prioWeight,
					diskCache, codegenSem, backendOpts, tState, onSpan, counters, trace,
				)
			})
			if err != nil {
				return err
			}
			pl.goShardRefs[0] = ref
			return nil
		})
		return
	}

	missed := 0
	for si := range plan.NumShards() {
		if si >= len(pl.goShardHits) || !pl.goShardHits[si] {
			missed++
		}
	}
	if missed == 0 {
		pl.goShardPlan = nil
		if onPlanRelease != nil {
			onPlanRelease()
		}
		return
	}
	lease := &shardPlanLease{pl: pl, plan: plan, remaining: missed, onRelease: onPlanRelease}
	for si := range plan.NumShards() {
		if si < len(pl.goShardHits) && pl.goShardHits[si] {
			continue // Already satisfied from L3 cache without materialization.
		}
		shardIdx := si
		shardKey := pl.goShardKeys[si]
		linearWeight := max(int64(plan.Weight(si)), 1)
		schedWeight := shardSchedulingWeight(plan, si, linearWeight)
		prioWeight := codegenCPUPriority(isShared, pkgAffinity, schedWeight)
		addTask(schedWeight, linearWeight, func(tCtx context.Context) error {
			if err := tCtx.Err(); err != nil {
				lease.discardAndRelease(shardIdx)
				return err
			}
			leasedToCompile := false
			defer func() {
				if !leasedToCompile {
					lease.discardAndRelease(shardIdx)
				}
			}()
			ref, err := d.doObjFlight(diskCache, shardKey, func() (ArtifactRef, error) {
				if ref, hit := getCachedObjectRef(diskCache, shardKey, needPCLN); hit {
					counters.cacheHitCnt.Add(1)
					return ref, nil
				}
				leasedToCompile = true
				return d.compileAndCachePlannedShard(
					tCtx, lease, shardIdx, pPath, false, shardKey, nil, linearWeight, prioWeight,
					diskCache, codegenSem, backendOpts, tState, onSpan, counters, trace,
				)
			})
			if err != nil {
				return err
			}
			pl.goShardRefs[shardIdx] = ref
			return nil
		})
	}
}
