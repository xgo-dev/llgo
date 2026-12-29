package dag

import (
	"context"
	"fmt"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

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
	return nil
}

// compileAndCachePlannedShard acquires codegenSem, materializes shardIdx from
// plan, compiles it with d.backend, records tracing/timing metrics, and stores
// the artifact under storeKey (optionally aliasing aliasKey on single-shard
// packages). Shared by single-shard and multi-shard codegen tasks so both paths
// stay consistent.
func (d *Driver) compileAndCachePlannedShard(
	tCtx context.Context,
	plan *lir.ShardPlan,
	shardIdx int,
	pPath string,
	singleShard bool,
	storeKey [32]byte,
	aliasKey *[32]byte,
	taskWeight int64,
	diskCache *DiskCache,
	codegenSem *prioritySem,
	backendOpts backend.Options,
	cgTID int,
	counters *codegenCounters,
	trace *traceRecorder,
) (ArtifactRef, error) {
	slots := codegenShardSlots(codegenSem.Cap(), taskWeight)
	release, aerr := codegenSem.AcquireSlots(tCtx, taskWeight, slots)
	if aerr != nil {
		return ArtifactRef{}, aerr
	}
	defer release()

	shardCGU, merr := lir.MaterializeShard(plan, shardIdx)
	if merr != nil {
		if singleShard {
			return ArtifactRef{}, fmt.Errorf("dag: materialize CGU %s: %w", pPath, merr)
		}
		return ArtifactRef{}, fmt.Errorf("dag: materialize shard %s: %w", plan.ShardID(shardIdx), merr)
	}
	shardID := shardCGU.ID
	llvmStart := time.Now()
	out, cerr := d.backend.CompileCGU(shardCGU, backendOpts)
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
	if singleShard {
		trace.recordSpan("llvm:"+pPath, "stage7", cgTID, llvmStart, llvmEnd, map[string]any{
			"pkg":   pPath,
			"bytes": len(payload),
		})
	} else {
		trace.recordSpan("llvm:"+shardID, "stage7", cgTID, llvmStart, llvmEnd, map[string]any{
			"pkg":   pPath,
			"shard": shardID,
			"bytes": len(payload),
		})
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
	cgTID int,
	counters *codegenCounters,
	trace *traceRecorder,
	addTask func(weight int64, fn func(context.Context) error),
) {
	plan := pl.goShardPlan
	if plan == nil {
		return
	}
	needPCLN := needsPerCGUPCLNUnits(backendOpts)
	pPath := pl.pkgPath
	if plan.NumShards() == 1 {
		if len(pl.goShardHits) > 0 && pl.goShardHits[0] {
			return
		}
		preKey := pl.preObjKey
		cguKey := pl.goShardKeys[0]
		taskWeight := max(int64(plan.Weight(0)), 1)
		addTask(taskWeight, func(tCtx context.Context) error {
			if err := tCtx.Err(); err != nil {
				return err
			}
			ref, err := d.objFlight.Do(preKey, func() (ArtifactRef, error) {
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
				return d.compileAndCachePlannedShard(
					tCtx, plan, 0, pPath, true, preKey, &cguKey, taskWeight,
					diskCache, codegenSem, backendOpts, cgTID, counters, trace,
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

	for si := range plan.NumShards() {
		if si < len(pl.goShardHits) && pl.goShardHits[si] {
			continue // Already satisfied from L3 cache without materialization.
		}
		shardIdx := si
		shardKey := pl.goShardKeys[si]
		taskWeight := max(int64(plan.Weight(si)), 1)
		addTask(taskWeight, func(tCtx context.Context) error {
			if err := tCtx.Err(); err != nil {
				return err
			}
			ref, err := d.objFlight.Do(shardKey, func() (ArtifactRef, error) {
				if ref, hit := getCachedObjectRef(diskCache, shardKey, needPCLN); hit {
					counters.cacheHitCnt.Add(1)
					return ref, nil
				}
				return d.compileAndCachePlannedShard(
					tCtx, plan, shardIdx, pPath, false, shardKey, nil, taskWeight,
					diskCache, codegenSem, backendOpts, cgTID, counters, trace,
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
