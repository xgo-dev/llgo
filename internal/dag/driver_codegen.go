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
	pkgPath             string
	preObjKey           [32]byte
	manifestKey         [32]byte
	sliceHash           [32]byte
	pkgCfg              [32]byte
	needsRuntimeStartup bool
	disableOpt          bool
	goReady             []ArtifactRef
	goShardPlan         *lir.ShardPlan
	goNeedsManifest     bool
	goShardCount        int
	goShardKeys         [][32]byte
	goShardRefs         []ArtifactRef
	goShardHits         []bool
	asmManifestKey      [32]byte
	asmHit              bool
	asmReady            []ArtifactRef
	asmFiles            []plan9asm.CompiledFile
	asmKeys             [][32]byte
	asmRefs             []ArtifactRef
	wasmCallSigs        []string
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
	pkgGC, gcErr := resolvePkgGCFlags(cfg, prep, pkgPath)
	if gcErr != nil {
		return nil, 0, 0, gcErr
	}
	pkgOptO0 := cfg.OptLevel == build.OptO0 || pkgGC.DisableOpt
	var readFn, readRuntimeFn func(string) (goir.Func, bool)
	if br != nil && !pkgGC.DisableInline && !pkgGC.DisableOpt {
		readFn = wrapCrossPkgBodyReader(cfg, prep, pkgPath, pkgGC, br.read)
		if !pkgOptO0 && pkgUsesRuntimeInlineHelpers(prep, pkgPath) {
			readRuntimeFn = wrapRuntimeBodyReader(cfg, prep, pkgGC, br.readRuntime)
		}
	}
	optimizeSize := (cfg.OptLevel == build.OptOs || cfg.OptLevel == build.OptOz) && !pkgGC.DisableOpt
	pkgOptSize := optimizeSize && pkgPath != "runtime"
	if err := opt.RunOn(work, prep.facts, opt.Options{
		Target:          prep.spec,
		ReadBody:        readFn,
		ReadRuntimeBody: readRuntimeFn,
		DisableInline:   pkgGC.DisableInline || pkgGC.DisableOpt,
		OptimizeSize:    pkgOptSize,
	}); err != nil {
		return nil, 0, 0, fmt.Errorf("dag: stage 4 opt %s: %w", pkgPath, err)
	}
	if err := br.err(); err != nil {
		return nil, 0, 0, err
	}
	if err := coro.LowerInto(work, prep.facts, coro.Options{
		Mode:         coroMode,
		OptimizeSize: pkgOptSize,
		DisableDStack: prep.spec.IsFreestanding() || prep.spec.GOARCH == "wasm" ||
			prep.spec.GOOS == "wasip1" || prep.spec.GOOS == "js" ||
			prep.spec.WordSize() != 8 || prep.spec.PtrSize() != 8,
	}); err != nil {
		return nil, 0, 0, fmt.Errorf("dag: stage 5 coro %s: %w", pkgPath, err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		return nil, 0, 0, fmt.Errorf("dag: midend verify %s: %w", pkgPath, err)
	}
	midEnd := time.Now()
	midDur := midEnd.Sub(midStart)
	var midRef traceSpanRef
	if trace != nil {
		midRef = trace.recordSpan("midend:"+pkgPath, "stage4_5", tid, midStart, midEnd, map[string]any{"pkg": pkgPath})
		trace.recordFlow(prep.traceState.ipaRef(), midRef)
	}

	lowStart := time.Now()
	l2 := prep.l2ByPkg[pkgPath]
	abiGoVersion := l2.goVersion
	if prep.goTC != nil && prep.goTC.Version != "" {
		abiGoVersion = prep.goTC.Version
	}
	effDbg := effectiveBuildDebugInfo(prep.spec, cfg, prep.ldSpec, isIR)
	rtHooksDisabled := false
	if !pkgOptO0 && !pkgGC.DisableInline && pkgPath != "runtime" && len(cfg.GCFlags) > 0 {
		var rtErr error
		rtHooksDisabled, rtErr = resolveRuntimeHooksDisabled(cfg, prep)
		if rtErr != nil {
			return nil, midDur, 0, rtErr
		}
	}
	lowerOpts := makeLowerOptions(prep.spec, abiGoVersion, gcProf, effDbg, cfg.PCLNMode, prep.pkgOverrides[pkgPath])
	lowerOpts.SaturatingFloatToInt = pkgGC.SaturatingFloatToInt
	lowerOpts.DisableInline = pkgGC.DisableInline
	lowerOpts.DisableOpt = pkgGC.DisableOpt
	lowerOpts.OptimizeSize = pkgOptSize
	lowerOpts.MinSize = cfg.OptLevel == build.OptOz && !pkgGC.DisableOpt && pkgPath != "runtime"
	lowerOpts.HideInternalSymbols = cfg.Mode == build.ModeExe || cfg.Mode == build.ModeCArchive
	lowerOpts.InlineRuntimeHooks = !pkgOptO0 && !pkgGC.DisableInline && !rtHooksDisabled
	lowerOpts.DisableSingleThreadCCallElision = cfg.Mode != build.ModeExe ||
		coroMode != coro.ModeStackless ||
		(cfg.PCLNMode == build.PCLNExternal && cfg.PCLNLoad == build.PCLNLoadBackground)
	cgu, err := lower.Run(work, prep.facts, lowerOpts)
	if err != nil {
		return nil, midDur, 0, fmt.Errorf("dag: stage 6 lower %s: %w", pkgPath, err)
	}
	if err := cgu.VerifyAndFreeze(); err != nil {
		return nil, midDur, 0, fmt.Errorf("dag: freeze CGU %s: %w", pkgPath, err)
	}
	lowEnd := time.Now()
	lowDur := lowEnd.Sub(lowStart)
	if trace != nil {
		lowRef := trace.recordSpan("lower:"+pkgPath, "stage6", tid, lowStart, lowEnd, map[string]any{"pkg": pkgPath})
		trace.recordFlow(midRef, lowRef)
		prep.traceState.recordLower(pkgPath, lowRef)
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

// runCodegenTasks executes per-package LLVM codegen tasks heaviest-first under
// an RSS-aware parallelism cap. Heavyweight shards are further paced globally
// across all packages by weighted slot reservations on codegenSem without a
// serial barrier or forced runtime.GC() stall.
func runCodegenTasks(ctx context.Context, workerCap int, tasks []weightedCodegenTask) error {
	if len(tasks) == 0 {
		return nil
	}
	return runBoundedTasks(ctx, codegenTaskParallelCap(workerCap, tasks), sortWeightedTasks(tasks))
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
	return d.buildReachableCodegenActionsWithMidSem(cfg, prep, diskCache, maxWorkers, nil, codegenSem, gcProf, coroMode, baseCodegenCfg, backendOpts, counters, trace)
}

func (d *Driver) buildReachableCodegenActionsWithMidSem(
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	maxWorkers int,
	midSem *prioritySem,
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
	if midSem == nil {
		midSem = newPrioritySem(midendWorkerCap(workerCap))
	}
	needPCLN := needsPerCGUPCLNUnits(backendOpts)
	relTracker := newPkgReleaseTracker(prep)

	for i, pkgPath := range prep.reachableOrder {
		idx := i
		pPath := pkgPath
		l2 := prep.l2ByPkg[pPath]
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
				pkgGC, gcErr := resolvePkgGCFlags(cfg, prep, pPath)
				if gcErr != nil {
					return gcErr
				}
				pl.disableOpt = pkgGC.DisableOpt
				pkgCfg, scErr := computePkgCodegenConfig(baseCodegenCfg, cfg, prep, diskCache, pPath)
				if scErr != nil {
					return scErr
				}
				pl.pkgCfg = pkgCfg
				pl.sliceHash = prep.facts.SliceHash(pPath)
				pkgShardOpts := resolvePkgShardOpts(d.shardOpts, pPath, prep.nodeByPkg[pPath], prep.effectiveOverlay)
				pl.preObjKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, pl.pkgCfg)
				pl.manifestKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, shardManifestConfig(pl.pkgCfg, pkgShardOpts))

				if tryLoadCachedPkgObjs(prep, diskCache, pPath, needPCLN, pl, counters) {
				} else {
					releaseMid, aerr := midSem.Acquire(runCtx, estBytes)
					if aerr != nil {
						return aerr
					}
					br := d.makeBodyReader(runCtx, cfg, prep, diskCache)
					midLane := trace.acquireLane()
					cgu, midDur, lowDur, err := d.lowerPackageToCGU(runCtx, cfg, prep, pPath, diskCache, coroMode, gcProf, br, false, midLane, trace)
					trace.releaseLane(midLane)
					if err != nil {
						releaseMid()
						return err
					}
					counters.midEndNS.Add(midDur.Nanoseconds())
					counters.lowerNS.Add(lowDur.Nanoseconds())

					// Entry packages are never imported or cross-package inlined
					// by other packages; release their GoIR immediately. For
					// non-entry packages whose compact export snapshot is already
					// persisted on disk, release the full GoIR package now so
					// importers lazily load only the tiny inline-body snapshot.
					if pPath == prep.entryPkgPath {
						l2.releasePkg()
						maybeReclaimGiantPkgMemory(estBytes)
					} else if l2.exportSaved.Load() {
						l2.releaseFullPkg()
						maybeReclaimGiantPkgMemory(estBytes)
					}

					if pPath != "runtime" {
						pl.needsRuntimeStartup = cguRequiresRuntimeStartup(cgu)
						saveCGURuntimeReq(diskCache, pl.preObjKey, pl.needsRuntimeStartup)
					}
					recordWasmSigsIfNeeded(prep, diskCache, cgu, pl)
					err = d.planPackageShards(cgu, pkgShardOpts, pl, diskCache, needPCLN, counters)
					cgu = nil
					releaseMid()
					if err != nil {
						return err
					}
					if pPath == prep.entryPkgPath {
						maybeReclaimGiantPkgMemory(estBytes)
					}
				}
				relTracker.done(pPath)

				if l2.hasAsm {
					asmSigs, asmGoAsmH, asmSymAliases := l2.asmMetaSnapshot()
					var asmLiveSyms map[string]bool
					var asmSalt [32]byte
					if pPath == "reflect" && prep.facts != nil && !prep.facts.IsSharedStdPkg(pPath) && !prep.facts.ProgramCaps().PluginHostOpenWorld {
						asmLiveSyms = make(map[string]bool, 2)
						if prep.facts.Func("reflect.callReflect").Reachable() {
							asmLiveSyms["reflect.callReflect"] = true
							asmSalt[0] |= 1
						}
						if prep.facts.Func("reflect.callMethod").Reachable() {
							asmLiveSyms["reflect.callMethod"] = true
							asmSalt[0] |= 2
						}
						asmSalt[1] = 2
					}
					pl.asmManifestKey = ObjectKey(d.backend, computePreAsmKey(l2.l2Key, asmSigs, asmGoAsmH, asmSymAliases), asmSalt, baseCodegenCfg)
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
						asmLane := trace.acquireLane()
						asmStart := time.Now()
						asmUnit, asmErr := plan9asm.Compile(plan9asm.Config{
							PkgPath:    pPath,
							Target:     prep.spec,
							Headers:    asmHeaders,
							Sigs:       asmSigs,
							SymAliases: asmSymAliases,
							LiveSyms:   asmLiveSyms,
						}, asmSrcs)
						asmEnd := time.Now()
						trace.releaseLane(asmLane)
						if asmErr != nil {
							return fmt.Errorf("dag: stage 7 plan9asm %s: %w", pPath, asmErr)
						}
						counters.plan9AsmNS.Add(asmEnd.Sub(asmStart).Nanoseconds())
						asmRef := trace.recordSpan("plan9asm:"+pPath, "stage7", asmLane, asmStart, asmEnd, map[string]any{"pkg": pPath, "files": len(asmUnit.Files)})
						trace.recordFlow(prep.traceState.ipaRef(), asmRef)
						prep.traceState.recordAsm(pPath, asmRef)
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

				pkgBackendOpts := backendOpts
				if pl.disableOpt {
					pkgBackendOpts.OptLevel = backend.OptO0
				}
				d.appendLazyShardCodegenTasks(pl, diskCache, codegenSem, pkgBackendOpts, prep.traceState, counters, trace, addTask)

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

								cgLane := trace.acquireLane()
								llvmStart := time.Now()
								out, cerr := irCompiler.CompileIR(asmFile.IR, backendOpts)
								if cerr != nil {
									trace.releaseLane(cgLane)
									return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm plan9asm %s (%s): %w", pPath, asmFile.Name, cerr)
								}
								payload, perr := selectBackendArtifact(out, backendOpts)
								if perr != nil {
									trace.releaseLane(cgLane)
									return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm plan9asm %s (%s): %w", pPath, asmFile.Name, perr)
								}
								llvmEnd := time.Now()
								trace.releaseLane(cgLane)
								counters.llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
								llvmRef := trace.recordSpan("llvm:plan9asm:"+pPath+":"+asmFile.Name, "stage7", cgLane, llvmStart, llvmEnd, map[string]any{"pkg": pPath, "file": asmFile.Name, "bytes": len(payload)})
								prep.traceState.recordCodegen(pPath, true, llvmRef)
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
					if estBytes >= giantGoIRFreeThreshold || maxWeightedTaskWeight(tasks) >= giantShardWeightThreshold {
						maybeReclaimGiantPkgMemory(giantGoIRFreeThreshold)
					}
					if err := runCodegenTasks(sCtx, workerCap, tasks); err != nil {
						return err
					}
				}
				if pl.goShardCount > 1 && pl.goNeedsManifest {
					enqueueStoreKeyManifest(prep.diskWriter, diskCache, pl.manifestKey, pl.goShardKeys)
				}
				if l2.hasAsm && !pl.asmHit {
					enqueueStoreKeyManifest(prep.diskWriter, diskCache, pl.asmManifestKey, pl.asmKeys)
				}
				pl.goShardPlan = nil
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
	var midSem *prioritySem
	if pool := buildWorkerPoolFrom(ctx); pool != nil {
		midSem = pool.midSem
	}
	var counters codegenCounters
	actions, plans := d.buildReachableCodegenActionsWithMidSem(
		cfg, prep, diskCache, sched.maxWorkers, midSem, codegenSem, gcProf, coroMode, baseCodegenCfg, backendOpts, &counters, trace,
	)

	if len(actions) > 0 {
		// CPU concurrency across midend+lower and LLVM codegen is bounded by
		// midSem and codegenSem. Bound the DAG container scheduler so
		// codegenSem keeps a compact LPT lookahead buffer without pinning
		// excessive uncompiled ShardPlans in Go heap under low GOMAXPROCS.
		cgSched := NewScheduler(sched.budget, codegenSchedulerWorkers(sched.maxWorkers))
		if _, err := cgSched.Run(ctx, actions); err != nil {
			return nil, err
		}
	}

	pkgRefs := make(map[string][]ArtifactRef, len(plans))
	for i := range plans {
		pl := &plans[i]
		if pl.needsRuntimeStartup {
			prep.cguRequiresRuntime = true
		}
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

	if err := d.maybeAppendWasmMakeFuncObj(prep, plans, pkgRefs, diskCache, baseCodegenCfg, backendOpts); err != nil {
		return nil, err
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
	mu          sync.Mutex
	firstErr    error
	read        func(sym string) (goir.Func, bool)
	readRuntime func(sym string) (goir.Func, bool)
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
	if prep.l2ByPkg["runtime"] != nil {
		var rtOnce sync.Once
		var rtPkg *goir.Package
		br.readRuntime = func(sym string) (goir.Func, bool) {
			if br.err() != nil || !goir.IsRuntimeInlineHelper(sym) {
				return goir.Func{}, false
			}
			rtOnce.Do(func() {
				p, err := d.loadExportGoIR(ctx, cfg, prep, "runtime", diskCache)
				if err != nil {
					br.recordErr(fmt.Errorf("dag: materialize runtime body %s: %w", sym, err))
					return
				}
				rtPkg = p
			})
			if rtPkg == nil {
				return goir.Func{}, false
			}
			fn := rtPkg.Func(sym)
			return fn, fn.Valid() && fn.IsDefined()
		}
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
