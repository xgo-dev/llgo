package dag

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/toolchain"
)

type pkgCodegenPlan struct {
	pkgPath        string
	preObjKey      [32]byte
	manifestKey    [32]byte
	sliceHash      [32]byte
	pkgCfg         [32]byte
	goReady        []ArtifactRef
	goShards       []*lir.CGU
	goShardKeys    [][32]byte
	goShardRefs    []ArtifactRef
	asmManifestKey [32]byte
	asmHit         bool
	asmReady       []ArtifactRef
	asmFiles       []plan9asm.CompiledFile
	asmKeys        [][32]byte
	asmRefs        []ArtifactRef
}

// lowerPackageToCGU runs Stages 4, 5, and 6 for one package. Shared by both
// compileReachableCGUs and InspectPackages to eliminate duplicate pipelines.
func (d *Driver) lowerPackageToCGU(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	pkgPath string,
	diskCache *DiskCache,
	coroMode coro.Mode,
	gcProf gc.Profile,
	br *bodyReader,
	isIR bool,
	tid int,
	trace *traceRecorder,
) (*lir.CGU, time.Duration, time.Duration, error) {
	midStart := time.Now()
	gpkg, err := d.materializeGoIR(ctx, cfg, prep, pkgPath, diskCache)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("dag: materialize goir %s: %w", pkgPath, err)
	}
	work := gpkg.Derive()
	var readFn func(string) (goir.Func, bool)
	if br != nil {
		readFn = br.read
	}
	if err := opt.RunOn(work, prep.facts, opt.Options{
		Target:   prep.spec,
		ReadBody: readFn,
	}); err != nil {
		return nil, 0, 0, fmt.Errorf("dag: stage 4 opt %s: %w", pkgPath, err)
	}
	if err := br.err(); err != nil {
		return nil, 0, 0, err
	}
	if err := coro.LowerInto(work, prep.facts, coro.Options{
		Mode:         coroMode,
		OptimizeSize: cfg.OptLevel == build.OptOz,
	}); err != nil {
		return nil, 0, 0, fmt.Errorf("dag: stage 5 coro %s: %w", pkgPath, err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		return nil, 0, 0, fmt.Errorf("dag: midend verify %s: %w", pkgPath, err)
	}
	midEnd := time.Now()
	midDur := midEnd.Sub(midStart)
	if trace != nil {
		trace.recordSpan("midend:"+pkgPath, "stage4_5", tid, midStart, midEnd, map[string]any{"pkg": pkgPath})
	}

	lowStart := time.Now()
	l2 := prep.l2ByPkg[pkgPath]
	abiGoVersion := l2.goVersion
	if prep.goTC != nil && prep.goTC.Version != "" {
		abiGoVersion = prep.goTC.Version
	}
	effDbg := effectiveBuildDebugInfo(prep.spec, cfg, prep.ldSpec, isIR)
	lowerOpts := makeLowerOptions(prep.spec, abiGoVersion, gcProf, effDbg, cfg.PCLNMode, prep.pkgOverrides[pkgPath])
	lowerOpts.HideInternalSymbols = cfg.Mode == build.ModeExe || cfg.Mode == build.ModeCArchive
	lowerOpts.InlineRuntimeHooks = cfg.OptLevel != build.OptO0 && pkgPath != "runtime"
	cgu, err := lower.Run(work, prep.facts, lowerOpts)
	if err != nil {
		return nil, midDur, 0, fmt.Errorf("dag: stage 6 lower %s: %w", pkgPath, err)
	}
	lowEnd := time.Now()
	lowDur := lowEnd.Sub(lowStart)
	if trace != nil {
		trace.recordSpan("lower:"+pkgPath, "stage6", tid, lowStart, lowEnd, map[string]any{"pkg": pkgPath})
	}
	return cgu, midDur, lowDur, nil
}

type codegenCounters struct {
	rebuiltCnt  atomic.Int64
	cacheHitCnt atomic.Int64
	midEndNS    atomic.Int64
	lowerNS     atomic.Int64
	plan9AsmNS  atomic.Int64
	llvmNS      atomic.Int64
}

func runBoundedTasks(ctx context.Context, maxParallel int, tasks []func(context.Context) error) error {
	if len(tasks) == 0 {
		return nil
	}
	if len(tasks) == 1 {
		return tasks[0](ctx)
	}
	workers := min(len(tasks), max(maxParallel, 1))
	tCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		nextIdx  atomic.Int64
		errMu    sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	setErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		errMu.Unlock()
	}

	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if tCtx.Err() != nil {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(tasks) {
					return
				}
				if err := tasks[idx](tCtx); err != nil {
					setErr(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func (d *Driver) buildReachableCodegenActions(
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	maxWorkers int,
	codegenSem *prioritySem,
	gcProf gc.Profile,
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	counters *codegenCounters,
	trace *traceRecorder,
) ([]Action, []pkgCodegenPlan) {
	plans := make([]pkgCodegenPlan, len(prep.reachableOrder))
	actions := make([]Action, 0, len(prep.reachableOrder)*2)
	irCompiler, _ := d.backend.(backend.IRCompiler)
	workerCap := max(maxWorkers, 1)
	if codegenSem == nil {
		codegenSem = newPrioritySem(workerCap)
	}
	midSem := newPrioritySem(max(workerCap/2, 1))
	needPCLN := backendOpts.PCLNMode == backend.PCLNExternal && backendOpts.EmitObject

	for i, pkgPath := range prep.reachableOrder {
		idx := i
		pPath := pkgPath
		l2 := prep.l2ByPkg[pPath]
		midTID := 10 + idx
		cgTID := 100 + idx
		estBytes := estimatePkgCodegenWorkBytes(prep.nodeByPkg[pPath], l2, prep.effectiveOverlay)

		actions = append(actions, Action{
			ID:       "midend:" + pPath,
			Stage:    "midend",
			Priority: PriorityMidEnd,
			EstBytes: estBytes,
			Run: func(runCtx context.Context) error {
				if err := runCtx.Err(); err != nil {
					return err
				}
				pl := &plans[idx]
				pl.pkgPath = pPath
				pl.pkgCfg = StringOverridesConfig(baseCodegenCfg, prep.pkgOverrides[pPath])
				if pPath == prep.entryPkgPath {
					pl.pkgCfg = StartupConfig(pl.pkgCfg, prep.facts.ProgramCaps().RuntimeInitFlags)
				}
				pl.sliceHash = prep.facts.SliceHash(pPath)
				pkgShardOpts := d.shardOpts
				if pPath == prep.entryPkgPath && pkgShardOpts == (lir.ShardOptions{}) {
					// Entry packages are edited on incremental builds; shard medium-sized
					// entry packages into 4 stable buckets so single-function edits reuse
					// sibling shards from the L3 disk cache while tiny entry packages still
					// hit the small-package bypass. Giant generated entry packages use
					// adaptive sharding (FixedBuckets=0) to bound per-shard clang RSS.
					fixedBuckets := 4
					if entrySourceBytes(prep.nodeByPkg[pPath], prep.effectiveOverlay) >= giantEntrySourceThreshold {
						fixedBuckets = 0
					}
					pkgShardOpts = lir.ShardOptions{
						TargetShardWeight: 8192,
						SoloFuncWeight:    lir.DefaultSoloFuncWeight,
						MaxShards:         lir.DefaultMaxShards,
						MinFuncsToShard:   lir.DefaultMinFuncsToShard,
						FixedBuckets:      fixedBuckets,
					}
				}
				pl.preObjKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, pl.pkgCfg)
				pl.manifestKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, shardManifestConfig(pl.pkgCfg, pkgShardOpts))

				if ref, hit := getCachedObjectRef(diskCache, pl.preObjKey, needPCLN); hit {
					counters.cacheHitCnt.Add(1)
					pl.goReady = []ArtifactRef{ref}
				} else if refs, hit := loadKeyManifestRefsWithPCLN(diskCache, pl.manifestKey, false, needPCLN); hit {
					counters.cacheHitCnt.Add(int64(len(refs)))
					pl.goReady = refs
				} else {
					releaseMid, aerr := midSem.Acquire(runCtx, estBytes)
					if aerr != nil {
						return aerr
					}
					br := d.makeBodyReader(runCtx, cfg, prep, diskCache)
					cgu, midDur, lowDur, err := d.lowerPackageToCGU(
						runCtx, cfg, prep, pPath, diskCache, coroMode, gcProf, br, false, midTID, trace,
					)
					if err != nil {
						releaseMid()
						return err
					}
					counters.midEndNS.Add(midDur.Nanoseconds())
					counters.lowerNS.Add(lowDur.Nanoseconds())

					// Entry packages are never imported or cross-package inlined
					// by other packages; release their GoIR before sharding and
					// native clang codegen to cut peak RSS on giant files.
					if pPath == prep.entryPkgPath {
						l2.releasePkg()
					}

					shards, err := lir.ShardCGU(cgu, pkgShardOpts)
					cgu = nil
					releaseMid()
					if err != nil {
						return fmt.Errorf("dag: stage 7 shard %s: %w", pPath, err)
					}
					if pPath == prep.entryPkgPath {
						maybeReclaimGiantPkgMemory(estBytes)
					}
					pl.goShards = shards
					pl.goShardKeys = make([][32]byte, len(shards))
					pl.goShardRefs = make([]ArtifactRef, len(shards))
					for si, sc := range shards {
						pl.goShardKeys[si] = ObjectKey(d.backend, sc.Hash, pl.sliceHash, pl.pkgCfg)
					}
				}

				if l2.hasAsm {
					asmSigs, asmGoAsmH, asmSymAliases := l2.asmMetaSnapshot()
					pl.asmManifestKey = ObjectKey(d.backend, computePreAsmKey(l2.l2Key, asmSigs, asmGoAsmH, asmSymAliases), [32]byte{}, baseCodegenCfg)
					if refs, hit := loadKeyManifestRefs(diskCache, pl.asmManifestKey, true); hit {
						pl.asmHit = true
						pl.asmReady = refs
						counters.cacheHitCnt.Add(int64(len(refs)))
					} else {
						if _, ok := d.backend.(backend.IRCompiler); !ok {
							return fmt.Errorf("dag: backend %q does not implement backend.IRCompiler required for Stage 7 plan9asm", d.backend.ID())
						}
						node := prep.nodeByPkg[pPath]
						asmSrcs, serr := readAsmSources(node, prep.effectiveOverlay)
						if serr != nil {
							return serr
						}
						asmHeaders := readAsmHeaders(node, prep.goTC, prep.effectiveOverlay)
						if asmGoAsmH != "" {
							if asmHeaders == nil {
								asmHeaders = make(map[string]string, 1)
							}
							if _, exists := asmHeaders["go_asm.h"]; !exists {
								asmHeaders["go_asm.h"] = asmGoAsmH
							}
						}
						asmStart := time.Now()
						asmUnit, asmErr := plan9asm.Compile(plan9asm.Config{
							PkgPath:    pPath,
							Target:     prep.spec,
							Headers:    asmHeaders,
							Sigs:       asmSigs,
							SymAliases: asmSymAliases,
						}, asmSrcs)
						if asmErr != nil {
							return fmt.Errorf("dag: stage 7 plan9asm %s: %w", pPath, asmErr)
						}
						asmEnd := time.Now()
						counters.plan9AsmNS.Add(asmEnd.Sub(asmStart).Nanoseconds())
						trace.recordSpan("plan9asm:"+pPath, "stage7", midTID, asmStart, asmEnd, map[string]any{
							"pkg":   pPath,
							"files": len(asmUnit.Files),
						})
						pl.asmFiles = asmUnit.Files
						pl.asmKeys = make([][32]byte, len(asmUnit.Files))
						pl.asmRefs = make([]ArtifactRef, len(asmUnit.Files))
						for ai, af := range asmUnit.Files {
							pl.asmKeys[ai] = ObjectKey(d.backend, af.Hash, [32]byte{}, baseCodegenCfg)
						}
					}
				}
				return nil
			},
		})

		actions = append(actions, Action{
			ID:       "codegen:" + pPath,
			Stage:    "codegen",
			Priority: PriorityCodegen,
			EstBytes: estBytes,
			Deps:     []string{"midend:" + pPath},
			Run: func(sCtx context.Context) error {
				if err := sCtx.Err(); err != nil {
					return err
				}
				pl := &plans[idx]
				var tasks []weightedCodegenTask
				addTask := func(weight int64, fn func(context.Context) error) {
					tasks = append(tasks, weightedCodegenTask{weight: weight, run: fn})
				}

				if len(pl.goShards) == 1 {
					preKey := pl.preObjKey
					cguKey := pl.goShardKeys[0]
					taskWeight := max(int64(lir.ShardWeight(pl.goShards[0])), 1)
					addTask(taskWeight, func(tCtx context.Context) error {
						if err := tCtx.Err(); err != nil {
							return err
						}
						cgu := pl.goShards[0]
						pl.goShards[0] = nil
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
							release, aerr := codegenSem.Acquire(tCtx, taskWeight)
							if aerr != nil {
								return ArtifactRef{}, aerr
							}
							defer release()

							llvmStart := time.Now()
							out, cerr := d.backend.CompileCGU(cgu, backendOpts)
							if cerr != nil {
								return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm %s: %w", pPath, cerr)
							}
							payload, perr := selectBackendArtifact(out, backendOpts)
							if perr != nil {
								return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm %s: %w", pPath, perr)
							}
							llvmEnd := time.Now()
							counters.llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
							trace.recordSpan("llvm:"+pPath, "stage7", cgTID, llvmStart, llvmEnd, map[string]any{
								"pkg":   pPath,
								"bytes": len(payload),
							})
							ref, serr := putCachedObjectRef(diskCache, preKey, payload, out.PCLN, needPCLN)
							if serr != nil {
								return ArtifactRef{}, fmt.Errorf("dag: cache L3 artifact %s: %w", pPath, serr)
							}
							_, _ = putCachedObjectRef(diskCache, cguKey, payload, out.PCLN, needPCLN)
							counters.rebuiltCnt.Add(1)
							return ref, nil
						})
						if err != nil {
							return err
						}
						pl.goShardRefs[0] = ref
						return nil
					})
				} else if len(pl.goShards) > 1 {
					for si, sc := range pl.goShards {
						shardIdx := si
						shardKey := pl.goShardKeys[si]
						taskWeight := max(int64(lir.ShardWeight(sc)), 1)
						addTask(taskWeight, func(tCtx context.Context) error {
							if err := tCtx.Err(); err != nil {
								return err
							}
							shardCGU := pl.goShards[shardIdx]
							pl.goShards[shardIdx] = nil
							if ref, hit := getCachedObjectRef(diskCache, shardKey, needPCLN); hit {
								counters.cacheHitCnt.Add(1)
								pl.goShardRefs[shardIdx] = ref
								return nil
							}
							ref, err := d.objFlight.Do(shardKey, func() (ArtifactRef, error) {
								if ref, hit := getCachedObjectRef(diskCache, shardKey, needPCLN); hit {
									counters.cacheHitCnt.Add(1)
									return ref, nil
								}
								release, aerr := codegenSem.Acquire(tCtx, taskWeight)
								if aerr != nil {
									return ArtifactRef{}, aerr
								}
								defer release()

								llvmStart := time.Now()
								out, cerr := d.backend.CompileCGU(shardCGU, backendOpts)
								if cerr != nil {
									return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm shard %s: %w", shardCGU.ID, cerr)
								}
								payload, perr := selectBackendArtifact(out, backendOpts)
								if perr != nil {
									return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm shard %s: %w", shardCGU.ID, perr)
								}
								llvmEnd := time.Now()
								counters.llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
								trace.recordSpan("llvm:"+shardCGU.ID, "stage7", cgTID, llvmStart, llvmEnd, map[string]any{
									"pkg":   pPath,
									"shard": shardCGU.ID,
									"bytes": len(payload),
								})
								ref, serr := putCachedObjectRef(diskCache, shardKey, payload, out.PCLN, needPCLN)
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

				if !pl.asmHit && len(pl.asmFiles) > 0 {
					for ai, af := range pl.asmFiles {
						asmIdx := ai
						asmFile := af
						asmKey := pl.asmKeys[ai]
						taskWeight := max(int64(len(asmFile.IR))*4, 1)
						addTask(taskWeight, func(tCtx context.Context) error {
							if err := tCtx.Err(); err != nil {
								return err
							}
							if ref, hit, gerr := diskCache.Get(asmKey); gerr == nil && hit {
								counters.cacheHitCnt.Add(1)
								pl.asmRefs[asmIdx] = ref
								return nil
							}
							ref, err := d.objFlight.Do(asmKey, func() (ArtifactRef, error) {
								if ref, hit, gerr := diskCache.Get(asmKey); gerr == nil && hit {
									counters.cacheHitCnt.Add(1)
									return ref, nil
								}
								release, aerr := codegenSem.Acquire(tCtx, taskWeight)
								if aerr != nil {
									return ArtifactRef{}, aerr
								}
								defer release()

								llvmStart := time.Now()
								out, cerr := irCompiler.CompileIR(asmFile.IR, backendOpts)
								if cerr != nil {
									return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm plan9asm %s (%s): %w", pPath, asmFile.Name, cerr)
								}
								payload, perr := selectBackendArtifact(out, backendOpts)
								if perr != nil {
									return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm plan9asm %s (%s): %w", pPath, asmFile.Name, perr)
								}
								llvmEnd := time.Now()
								counters.llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
								trace.recordSpan("llvm:plan9asm:"+pPath+":"+asmFile.Name, "stage7", cgTID, llvmStart, llvmEnd, map[string]any{
									"pkg":   pPath,
									"file":  asmFile.Name,
									"bytes": len(payload),
								})
								ref, serr := diskCache.PutBytes(asmKey, payload)
								if serr != nil {
									return ArtifactRef{}, fmt.Errorf("dag: cache L3 asm artifact %s (%s): %w", pPath, asmFile.Name, serr)
								}
								counters.rebuiltCnt.Add(1)
								return ref, nil
							})
							if err != nil {
								return err
							}
							pl.asmRefs[asmIdx] = ref
							return nil
						})
					}
				}

				if len(tasks) > 0 {
					if err := runBoundedTasks(sCtx, codegenTaskParallelCap(workerCap, tasks), sortWeightedTasks(tasks)); err != nil {
						return err
					}
				}
				if len(pl.goShards) > 1 {
					storeKeyManifest(diskCache, pl.manifestKey, pl.goShardKeys)
				}
				if l2.hasAsm && !pl.asmHit {
					storeKeyManifest(diskCache, pl.asmManifestKey, pl.asmKeys)
				}
				pl.goShards = nil
				pl.asmFiles = nil
				return nil
			},
		})
	}

	return actions, plans
}

// compileReachableCGUs executes Stages 4-7 across all reachable packages in a
// single Scheduler.Run where each package's Stage 7 codegen action depends only
// on its own `midend:<pkg>` action (no global Phase A -> Phase B barrier).
// Multi-shard packages run their shards in parallel bounded by the session
// worker budget without oversubscription.
func (d *Driver) compileReachableCGUs(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	sched *Scheduler,
	codegenSem *prioritySem,
	gcProf gc.Profile,
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	metrics *BuildMetrics,
	trace *traceRecorder,
) (map[string][]ArtifactRef, error) {
	var counters codegenCounters
	actions, plans := d.buildReachableCodegenActions(
		cfg, prep, diskCache, sched.maxWorkers, codegenSem, gcProf, coroMode, baseCodegenCfg, backendOpts, &counters, trace,
	)

	if len(actions) > 0 {
		// CPU concurrency across midend+lower and LLVM codegen is strictly
		// bounded to sched.maxWorkers by codegenSem. Give the DAG container
		// scheduler enough slots so blocked codegen:<pkg> actions never starve
		// remaining midend:<pkg> actions or delay heavy shards (e.g. io/fs)
		// from entering codegenSem's global LPT priority queue.
		cgSched := NewScheduler(sched.budget, max(sched.maxWorkers, len(prep.reachableOrder)))
		if _, err := cgSched.Run(ctx, actions); err != nil {
			return nil, err
		}
	}

	pkgRefs := make(map[string][]ArtifactRef, len(plans))
	for i := range plans {
		pl := &plans[i]
		l2 := prep.l2ByPkg[pl.pkgPath]

		var objs []ArtifactRef
		if len(pl.goReady) > 0 {
			objs = append(objs, pl.goReady...)
		} else if len(pl.goShardRefs) > 0 {
			objs = append(objs, pl.goShardRefs...)
		}

		if l2.hasAsm {
			if pl.asmHit {
				objs = append(objs, pl.asmReady...)
			} else {
				objs = append(objs, pl.asmRefs...)
			}
		}
		pkgRefs[pl.pkgPath] = objs
	}

	metrics.CGUsRebuilt = int(counters.rebuiltCnt.Load())
	metrics.CGUsCacheHit = int(counters.cacheHitCnt.Load())
	metrics.StageDurations.MidEnd = time.Duration(counters.midEndNS.Load())
	metrics.StageDurations.Lower = time.Duration(counters.lowerNS.Load())
	metrics.StageDurations.Plan9Asm = time.Duration(counters.plan9AsmNS.Load())
	metrics.StageDurations.LLVM = time.Duration(counters.llvmNS.Load())
	return pkgRefs, nil
}

type bodyReader struct {
	mu       sync.Mutex
	firstErr error
	read     func(sym string) (goir.Func, bool)
}

func (b *bodyReader) err() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	err := b.firstErr
	b.mu.Unlock()
	return err
}

func (b *bodyReader) recordErr(err error) {
	if b == nil || err == nil {
		return
	}
	b.mu.Lock()
	if b.firstErr == nil {
		b.firstErr = err
	}
	b.mu.Unlock()
}

func (d *Driver) makeBodyReader(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
) *bodyReader {
	pkgPaths := make([]string, 0, len(prep.l2ByPkg))
	for p := range prep.l2ByPkg {
		pkgPaths = append(pkgPaths, p)
	}
	slices.SortFunc(pkgPaths, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	br := &bodyReader{}
	br.read = func(sym string) (goir.Func, bool) {
		if br.err() != nil {
			return goir.Func{}, false
		}
		for _, p := range pkgPaths {
			if strings.HasPrefix(sym, p+".") ||
				strings.HasPrefix(sym, "(*"+p+".") ||
				strings.HasPrefix(sym, "("+p+".") {
				gpkg, err := d.loadExportGoIR(ctx, cfg, prep, p, diskCache)
				if err != nil {
					br.recordErr(fmt.Errorf("dag: materialize body %s (%s): %w", sym, p, err))
					return goir.Func{}, false
				}
				if gpkg == nil {
					return goir.Func{}, false
				}
				if fn := gpkg.Func(sym); fn.Valid() {
					return fn, true
				}
				return goir.Func{}, false
			}
		}
		return goir.Func{}, false
	}
	return br
}

func readAsmSources(node *packages.GraphNode, overlay map[string][]byte) ([]plan9asm.SourceFile, error) {
	if node == nil || len(node.AsmFiles) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(node.AsmFiles)
	slices.Sort(sorted)
	srcs := make([]plan9asm.SourceFile, 0, len(sorted))
	for _, af := range sorted {
		data, err := readSourceBytes(af, node, overlay)
		if err != nil {
			return nil, fmt.Errorf("dag: read asm %s: %w", af, err)
		}
		srcs = append(srcs, plan9asm.SourceFile{
			Name: filepath.Base(af),
			Data: data,
		})
	}
	return srcs, nil
}

func extractNodeAsmRefs(pkgPath string, node *packages.GraphNode, overlay map[string][]byte, aliases map[string]string) []string {
	if node == nil || len(node.AsmFiles) == 0 {
		return nil
	}
	srcs, err := readAsmSources(node, overlay)
	if err != nil || len(srcs) == 0 {
		return nil
	}
	return plan9asm.ExtractSymRefs(pkgPath, srcs, aliases)
}

func readAsmHeaders(node *packages.GraphNode, goTC *toolchain.GoToolchain, overlay map[string][]byte) map[string]string {
	var headers map[string]string
	if node != nil && len(node.HeaderFiles) > 0 {
		headers = make(map[string]string, len(node.HeaderFiles))
		for _, hf := range node.HeaderFiles {
			if data, err := readSourceBytes(hf, node, overlay); err == nil {
				headers[filepath.Base(hf)] = string(data)
			}
		}
	}
	// GOROOT standard assembly headers fill in any names not overridden locally.
	headers = plan9asm.ReadGorootAsmHeaders(goTC, headers)
	if len(headers) == 0 {
		return nil
	}
	return headers
}
