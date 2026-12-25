package dag

import (
	"context"
	"fmt"
	"os"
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
	for si := range n {
		pl.goShardKeys[si] = ObjectKey(d.backend, plan.ContentHash(si), pl.sliceHash, pl.pkgCfg)
	}

	if n == 1 {
		if ref, hit, gerr := diskCache.Get(pl.goShardKeys[0]); gerr == nil && hit {
			if raw, rerr := os.ReadFile(ref.Path); rerr == nil {
				_, _ = diskCache.PutBytes(pl.preObjKey, raw)
			}
			counters.cacheHitCnt.Add(1)
			pl.goShardRefs[0] = ref
			pl.goShardPlan = nil
			return nil
		}
		pl.goShardPlan = plan
		return nil
	}

	misses := 0
	for si := range n {
		if ref, hit, gerr := diskCache.Get(pl.goShardKeys[si]); gerr == nil && hit {
			counters.cacheHitCnt.Add(1)
			pl.goShardRefs[si] = ref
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
	pPath := pl.pkgPath
	if plan.NumShards() == 1 {
		preKey := pl.preObjKey
		cguKey := pl.goShardKeys[0]
		taskWeight := max(int64(plan.Weight(0)), 1)
		addTask(taskWeight, func(tCtx context.Context) error {
			if err := tCtx.Err(); err != nil {
				return err
			}
			ref, err := d.objFlight.Do(preKey, func() (ArtifactRef, error) {
				if ref, hit, gerr := diskCache.Get(preKey); gerr == nil && hit {
					counters.cacheHitCnt.Add(1)
					return ref, nil
				}
				if ref, hit, gerr := diskCache.Get(cguKey); gerr == nil && hit {
					if raw, rerr := os.ReadFile(ref.Path); rerr == nil {
						_, _ = diskCache.PutBytes(preKey, raw)
					}
					counters.cacheHitCnt.Add(1)
					return ref, nil
				}
				release, aerr := codegenSem.Acquire(tCtx, taskWeight)
				if aerr != nil {
					return ArtifactRef{}, aerr
				}
				defer release()

				cgu, merr := lir.MaterializeShard(plan, 0)
				if merr != nil {
					return ArtifactRef{}, fmt.Errorf("dag: materialize CGU %s: %w", pPath, merr)
				}
				llvmStart := time.Now()
				out, cerr := d.backend.CompileCGU(cgu, backendOpts)
				if cerr != nil {
					return ArtifactRef{}, fmt.Errorf("dag: llvm codegen %s: %w", pPath, cerr)
				}
				payload, perr := selectBackendArtifact(out, backendOpts)
				if perr != nil {
					return ArtifactRef{}, fmt.Errorf("dag: llvm codegen %s: %w", pPath, perr)
				}
				llvmEnd := time.Now()
				counters.llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
				trace.recordSpan("llvm:"+pPath, "codegen", cgTID, llvmStart, llvmEnd, map[string]any{
					"pkg":   pPath,
					"bytes": len(payload),
				})
				ref, serr := diskCache.PutBytes(preKey, payload)
				if serr != nil {
					return ArtifactRef{}, fmt.Errorf("dag: cache L3 artifact %s: %w", pPath, serr)
				}
				_, _ = diskCache.PutBytes(cguKey, payload)
				counters.rebuiltCnt.Add(1)
				return ref, nil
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
		if pl.goShardRefs[si].Path != "" {
			continue // Already satisfied from L3 cache without materialization.
		}
		shardIdx := si
		shardID := plan.ShardID(si)
		shardKey := pl.goShardKeys[si]
		taskWeight := max(int64(plan.Weight(si)), 1)
		addTask(taskWeight, func(tCtx context.Context) error {
			if err := tCtx.Err(); err != nil {
				return err
			}
			ref, err := d.objFlight.Do(shardKey, func() (ArtifactRef, error) {
				if ref, hit, gerr := diskCache.Get(shardKey); gerr == nil && hit {
					counters.cacheHitCnt.Add(1)
					return ref, nil
				}
				release, aerr := codegenSem.Acquire(tCtx, taskWeight)
				if aerr != nil {
					return ArtifactRef{}, aerr
				}
				defer release()

				shardCGU, merr := lir.MaterializeShard(plan, shardIdx)
				if merr != nil {
					return ArtifactRef{}, fmt.Errorf("dag: materialize shard %s: %w", shardID, merr)
				}
				llvmStart := time.Now()
				out, cerr := d.backend.CompileCGU(shardCGU, backendOpts)
				if cerr != nil {
					return ArtifactRef{}, fmt.Errorf("dag: llvm shard %s: %w", shardCGU.ID, cerr)
				}
				payload, perr := selectBackendArtifact(out, backendOpts)
				if perr != nil {
					return ArtifactRef{}, fmt.Errorf("dag: llvm shard %s: %w", shardCGU.ID, perr)
				}
				llvmEnd := time.Now()
				counters.llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
				trace.recordSpan("llvm:"+shardCGU.ID, "codegen", cgTID, llvmStart, llvmEnd, map[string]any{
					"pkg":   pPath,
					"shard": shardCGU.ID,
					"bytes": len(payload),
				})
				ref, serr := diskCache.PutBytes(shardKey, payload)
				if serr != nil {
					return ArtifactRef{}, fmt.Errorf("dag: cache L3 shard %s: %w", shardCGU.ID, serr)
				}
				counters.rebuiltCnt.Add(1)
				return ref, nil
			})
			if err != nil {
				return err
			}
			pl.goShardRefs[shardIdx] = ref
			return nil
		})
	}
}
