package dag

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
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
	coroMode compiler.CoroMode,
	gcProf gc.Profile,
	br *compiler.BodySource,
	tid int,
	trace *traceRecorder,
) (*lir.CGU, time.Duration, time.Duration, error) {
	midStart := time.Now()
	gpkg, err := d.materializeGoIR(ctx, cfg, prep, pkgPath, diskCache)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("dag: materialize goir %s: %w", pkgPath, err)
	}
	l2 := prep.l2ByPkg[pkgPath]
	abiGoVersion := l2.goVersion
	if prep.goTC != nil && prep.goTC.Version != "" {
		abiGoVersion = prep.goTC.Version
	}
	lowerOpts := makeLowerOptions(prep.spec, abiGoVersion, gcProf, cfg.DebugInfo, prep.pkgOverrides[pkgPath])
	lowerOpts.HideInternalSymbols = cfg.Mode == build.ModeExe || cfg.Mode == build.ModeCArchive
	lowerOpts.InlineRuntimeHooks = cfg.OptLevel != build.OptO0 && pkgPath != "runtime"
	lowerOpts.CoroMode = coroMode
	lowerOpts.OptimizeSize = cfg.OptLevel == build.OptOz
	result, err := d.compilerAPI().GenerateCode(ctx, &compiler.CodegenRequest{
		Package: gpkg, Facts: prep.facts, Options: lowerOpts, Bodies: br,
	})
	if err != nil {
		return nil, 0, 0, fmt.Errorf("dag: %w", err)
	}
	if trace != nil {
		midEnd := midStart.Add(result.MidEnd)
		trace.recordSpan("midend:"+pkgPath, "stage4_5", tid, midStart, midEnd, map[string]any{"pkg": pkgPath})
		trace.recordSpan("lower:"+pkgPath, "stage6", tid, midEnd, midEnd.Add(result.Lower), map[string]any{"pkg": pkgPath})
	}
	return result.CGU, result.MidEnd, result.Lower, nil
}

func (d *Driver) emitCGU(ctx context.Context, cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
	return d.emit(ctx, cgu, "", opts)
}

func (d *Driver) emit(ctx context.Context, cgu *lir.CGU, ir string, opts backend.Options) (*backend.CompileOutput, error) {
	res, err := d.compilerAPI().GenerateCode(ctx, &compiler.CodegenRequest{Emit: &compiler.EmitRequest{
		CGU: cgu, IR: ir, Options: opts, BackendID: d.backend.ID(), Fingerprint: d.backend.Fingerprint(),
	}})
	if err != nil {
		return nil, err
	}
	return res.Output, nil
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
	coroMode compiler.CoroMode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	counters *codegenCounters,
	trace *traceRecorder,
) ([]Action, []pkgCodegenPlan) {
	plans := make([]pkgCodegenPlan, len(prep.reachableOrder))
	actions := make([]Action, 0, len(prep.reachableOrder)*2)
	workerCap := max(maxWorkers, 1)
	if codegenSem == nil {
		codegenSem = newPrioritySem(workerCap)
	}
	midSem := newPrioritySem(max(workerCap/2, 1))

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
					// hit the small-package bypass.
					pkgShardOpts = lir.ShardOptions{
						TargetShardWeight: 8192,
						SoloFuncWeight:    lir.DefaultSoloFuncWeight,
						MaxShards:         lir.DefaultMaxShards,
						MinFuncsToShard:   lir.DefaultMinFuncsToShard,
						FixedBuckets:      4,
					}
				}
				pl.preObjKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, pl.pkgCfg)
				pl.manifestKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, shardManifestConfig(pl.pkgCfg, pkgShardOpts))

				if ref, hit, gerr := diskCache.Get(pl.preObjKey); gerr == nil && hit {
					counters.cacheHitCnt.Add(1)
					pl.goReady = []ArtifactRef{ref}
				} else if refs, hit := loadKeyManifestRefs(diskCache, pl.manifestKey, false); hit {
					counters.cacheHitCnt.Add(int64(len(refs)))
					pl.goReady = refs
				} else {
					releaseMid, aerr := midSem.Acquire(runCtx, estBytes)
					if aerr != nil {
						return aerr
					}
					br := d.makeBodyReader(runCtx, cfg, prep, diskCache)
					cgu, midDur, lowDur, err := d.lowerPackageToCGU(
						runCtx, cfg, prep, pPath, diskCache, coroMode, gcProf, br, midTID, trace,
					)
					if err != nil {
						releaseMid()
						return err
					}
					counters.midEndNS.Add(midDur.Nanoseconds())
					counters.lowerNS.Add(lowDur.Nanoseconds())

					shards, err := lir.ShardCGU(cgu, pkgShardOpts)
					releaseMid()
					if err != nil {
						return fmt.Errorf("dag: stage 7 shard %s: %w", pPath, err)
					}
					pl.goShards = shards
					pl.goShardKeys = make([][32]byte, len(shards))
					pl.goShardRefs = make([]ArtifactRef, len(shards))
					for si, sc := range shards {
						pl.goShardKeys[si] = ObjectKey(d.backend, sc.Hash, pl.sliceHash, pl.pkgCfg)
					}
				}

				if l2.hasAsm {
					asmSigs := l2.asmSigsSnapshot()
					pl.asmManifestKey = ObjectKey(d.backend, computePreAsmKey(l2.l2Key, asmSigs, l2.asmGoAsmH, l2.asmSymAliases), [32]byte{}, baseCodegenCfg)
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
						if l2.asmGoAsmH != "" {
							if asmHeaders == nil {
								asmHeaders = make(map[string]string, 1)
							}
							if _, exists := asmHeaders["go_asm.h"]; !exists {
								asmHeaders["go_asm.h"] = l2.asmGoAsmH
							}
						}
						asmStart := time.Now()
						asmUnit, asmErr := plan9asm.Compile(plan9asm.Config{
							PkgPath:    pPath,
							Target:     prep.spec,
							Headers:    asmHeaders,
							Sigs:       asmSigs,
							SymAliases: l2.asmSymAliases,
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
					cgu := pl.goShards[0]
					preKey := pl.preObjKey
					cguKey := pl.goShardKeys[0]
					taskWeight := max(int64(lir.ShardWeight(cgu)), 1)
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

							llvmStart := time.Now()
							out, cerr := d.emitCGU(tCtx, cgu, backendOpts)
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
				} else if len(pl.goShards) > 1 {
					for si, sc := range pl.goShards {
						shardIdx := si
						shardCGU := sc
						shardKey := pl.goShardKeys[si]
						taskWeight := max(int64(lir.ShardWeight(shardCGU)), 1)
						addTask(taskWeight, func(tCtx context.Context) error {
							if err := tCtx.Err(); err != nil {
								return err
							}
							if ref, hit, gerr := diskCache.Get(shardKey); gerr == nil && hit {
								counters.cacheHitCnt.Add(1)
								pl.goShardRefs[shardIdx] = ref
								return nil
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

								llvmStart := time.Now()
								out, cerr := d.emitCGU(tCtx, shardCGU, backendOpts)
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
								out, cerr := d.emit(tCtx, nil, asmFile.IR, backendOpts)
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
					if err := runBoundedTasks(sCtx, workerCap, sortWeightedTasks(tasks)); err != nil {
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
	coroMode compiler.CoroMode,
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

func (d *Driver) makeBodyReader(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
) *compiler.BodySource {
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
	return &compiler.BodySource{Paths: pkgPaths, Load: func(p string) (*goir.Package, error) {
		return d.loadExportGoIR(ctx, cfg, prep, p, diskCache)
	}}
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
