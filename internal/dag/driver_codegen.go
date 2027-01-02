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
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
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
	runtimeReq          uint8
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
	waitGo              func(context.Context) error
	abortGo             func()
}

type loweringTime struct {
	midEnd, lower, overhead time.Duration
}

// Use the worker's actual start time for both local and subprocess calls.
// The enclosing action also covers driver setup, serialization and IPC.
func recordLoweringTime(trace *traceRecorder, state *buildTraceState, pkgPath string, tid int, start, end time.Time, result *compiler.CodegenResult) loweringTime {
	timing := loweringTime{
		midEnd:   result.MidEnd,
		lower:    result.Lower,
		overhead: max(0, end.Sub(start)-result.MidEnd-result.Lower),
	}
	if trace != nil && trace.enabled {
		args := map[string]any{"pkg": pkgPath}
		trace.recordSpan("lower-package:"+pkgPath, "compiler", tid, start, end, args)
		if !result.MidStart.IsZero() {
			midEnd := result.MidStart.Add(result.MidEnd)
			midRef := trace.recordSpan("midend:"+pkgPath, "stage4_5", tid, result.MidStart, midEnd, args)
			lowRef := trace.recordSpan("lower:"+pkgPath, "stage6", tid, midEnd, midEnd.Add(result.Lower), args)
			trace.recordFlow(state.ipaRef(), midRef)
			trace.recordFlow(midRef, lowRef)
			state.recordLower(pkgPath, lowRef)
		}
	}
	return timing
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
	backendOpts backend.Options,
	isIR bool,
	tid int,
	trace *traceRecorder,
) (*lir.CGU, loweringTime, error) {
	start := time.Now()
	gpkg, err := d.materializeGoIR(ctx, cfg, prep, pkgPath, diskCache)
	if err != nil {
		return nil, loweringTime{}, fmt.Errorf("dag: materialize goir %s: %w", pkgPath, err)
	}
	pkgGC, gcErr := resolvePkgGCFlags(cfg, prep, pkgPath)
	if gcErr != nil {
		return nil, loweringTime{}, gcErr
	}
	pkgOptO0 := cfg.OptLevel == build.OptO0 || pkgGC.DisableOpt
	optimizeSize := (cfg.OptLevel == build.OptOs || cfg.OptLevel == build.OptOz) && !pkgGC.DisableOpt
	pkgOptSize := optimizeSize && pkgPath != "runtime"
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
			return nil, loweringTime{}, rtErr
		}
	}
	lowerOpts := makeLowerOptions(prep.spec, abiGoVersion, gcProf, effDbg, cfg.PCLNMode, backendOpts.EmitBitcode, prep.pkgOverrides[pkgPath])
	lowerOpts.SaturatingFloatToInt = pkgGC.SaturatingFloatToInt
	lowerOpts.DisableInline = pkgGC.DisableInline
	lowerOpts.DisableOpt = pkgGC.DisableOpt
	lowerOpts.FastO0 = pkgOptO0 && pkgPath != "runtime"
	lowerOpts.Race = cfg.Race
	lowerOpts.OptimizeSize = pkgOptSize
	lowerOpts.MinSize = cfg.OptLevel == build.OptOz && !pkgGC.DisableOpt && pkgPath != "runtime"
	lowerOpts.Sanitizer = cfg.SanitizerEnabled()
	lowerOpts.DisableMemProfile = prep.memProfilePruned
	lowerOpts.HideInternalSymbols = cfg.Mode == build.ModeExe || cfg.Mode == build.ModeCArchive
	lowerOpts.InlineRuntimeHooks = !pkgOptO0 && !pkgGC.DisableInline && !rtHooksDisabled
	lowerOpts.DisableSingleThreadCCallElision = cfg.Mode != build.ModeExe ||
		coroMode != compiler.CoroStackless ||
		(cfg.PCLNMode == build.PCLNExternal && cfg.PCLNLoad == build.PCLNLoadBackground)
	lowerOpts.CoroMode = coroMode
	lowerOpts.DisableDStack = prep.disableDStack
	lowerOpts.PGO = prep.pgoProfile
	if br != nil && !pkgGC.DisableInline && !pkgGC.DisableOpt {
		lowerOpts.BlockedInlinePkgs = blockedInlinePackages(cfg, prep, pkgPath, pkgGC)
		lowerOpts.ReadRuntimeBody = !pkgOptO0 && prep.l2ByPkg["runtime"] != nil &&
			pkgUsesRuntimeInlineHelpers(prep, pkgPath) && allowRuntimeBody(cfg, prep, pkgGC)
	}
	result, err := d.compilerAPI().GenerateCode(ctx, &compiler.CodegenRequest{
		Package: gpkg, Facts: prep.facts, FactsEncoding: prep.factsEncoding, Options: lowerOpts, Bodies: br, BackendOptions: backendOpts,
	})
	if err != nil {
		return nil, loweringTime{}, fmt.Errorf("dag: %w", err)
	}
	if result == nil || result.CGU == nil {
		return nil, loweringTime{}, fmt.Errorf("dag: missing lowered CGU for %s", pkgPath)
	}
	return result.CGU, recordLoweringTime(trace, prep.traceState, pkgPath, tid, start, time.Now(), result), nil
}

func (d *Driver) emitCGU(ctx context.Context, cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
	return d.emit(ctx, cgu, "", opts)
}

func (d *Driver) emit(ctx context.Context, cgu *lir.CGU, ir string, opts backend.Options) (*backend.CompileOutput, error) {
	// A canceled shared flight can return to its last waiter before the
	// worker has exited. Keep Close from racing its scratch cleanup.
	if d.isExecCompiler() {
		if !d.beginBackgroundWork() {
			return nil, fmt.Errorf("dag: driver is closed")
		}
		defer d.pending.Done()
	}
	var cfg backend.ActionConfig
	if b, ok := d.backend.(backend.ActionConfigurer); ok {
		cfg = b.ActionConfig()
	}
	res, err := d.compilerAPI().GenerateCode(ctx, &compiler.CodegenRequest{Emit: &compiler.EmitRequest{
		Config: cfg,
		CGU:    cgu, IR: ir, Options: opts, BackendID: d.backend.ID(), Fingerprint: d.backend.Fingerprint(),
	}})
	if err != nil {
		return nil, err
	}
	if res == nil || res.Output == nil {
		return nil, fmt.Errorf("dag: missing backend output")
	}
	return res.Output, nil
}

type codegenCounters struct {
	rebuiltCnt  atomic.Int64
	cacheHitCnt atomic.Int64
	overheadNS  atomic.Int64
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
		wg       sync.WaitGroup
		errLatch = newDAGErrLatch(ctx, cancel)
	)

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
					errLatch.Record(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := errLatch.Err(); err != nil {
		return err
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
	coroMode compiler.CoroMode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	counters *codegenCounters,
	trace *traceRecorder,
) ([]Action, []pkgCodegenPlan) {
	return d.buildReachableCodegenActionsWithPool(cfg, prep, diskCache, maxWorkers, nil, codegenSem, 0, gcProf, coroMode, baseCodegenCfg, backendOpts, counters, trace)
}

func (d *Driver) buildReachableCodegenActionsWithPool(
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	maxWorkers int,
	midGuard *prioritySem,
	cpuSem *prioritySem,
	pkgAffinity int,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	counters *codegenCounters,
	trace *traceRecorder,
) ([]Action, []pkgCodegenPlan) {
	return d.buildCodegenActionsForIndices(
		cfg, prep, diskCache, maxWorkers, nil, midGuard, cpuSem, pkgAffinity, gcProf, coroMode,
		baseCodegenCfg, backendOpts, nil, counters, trace, nil, nil,
	)
}

func (d *Driver) buildCodegenActionsForIndices(
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	maxWorkers int,
	pendingPlansSem *prioritySem,
	midGuard *prioritySem,
	cpuSem *prioritySem,
	pkgAffinity int,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	onAsyncErr func(error),
	counters *codegenCounters,
	trace *traceRecorder,
	existingPlans []pkgCodegenPlan,
	indices []int,
) ([]Action, []pkgCodegenPlan) {
	plans := existingPlans
	if plans == nil {
		plans = make([]pkgCodegenPlan, len(prep.reachableOrder))
	}
	nTarget := len(prep.reachableOrder)
	if indices != nil {
		nTarget = len(indices)
	}
	actions := make([]Action, 0, nTarget*3)
	workerCap := max(maxWorkers, 1)
	if cpuSem == nil {
		cpuSem = newPrioritySem(workerCap)
	}
	if midGuard == nil && !d.isExecCompiler() {
		midGuard = newPrioritySem(midendGuardCap(workerCap))
	}
	if pendingPlansSem == nil {
		pendingPlansSem = newPrioritySem(pendingPlanCap(workerCap))
	}
	needPCLN := needsPerCGUPCLNUnits(backendOpts)
	relTracker := newPkgReleaseTracker(prep, indices, plans)

	addIndex := func(idx int) {
		pPath := prep.reachableOrder[idx]
		l2 := prep.l2ByPkg[pPath]
		plans[idx].pkgPath = pPath
		memEstBytes := estimatePkgCodegenWorkBytes(prep.nodeByPkg[pPath], l2, prep.effectiveOverlay)
		goWorkCost := estimateGoPkgCodegenWorkCost(prep.nodeByPkg[pPath], l2, prep.effectiveOverlay)

		actions = append(actions, Action{
			ID:       "midend:" + pPath,
			Stage:    "midend",
			Priority: PriorityMidEnd,
			EstBytes: memEstBytes,
			WorkCost: goWorkCost,
			Run: func(runCtx context.Context) error {
				if err := runCtx.Err(); err != nil {
					return err
				}
				pl := &plans[idx]
				pkgShardOpts := resolvePkgShardOptsWithL2(d.shardOpts, pPath, prep.nodeByPkg[pPath], l2, prep.effectiveOverlay)
				if pl.preObjKey == ([32]byte{}) {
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
					pl.preObjKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, pl.pkgCfg)
					pl.manifestKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, shardManifestConfig(pl.pkgCfg, pkgShardOpts))
				}

				var midEndDoneOnce sync.Once
				markMidEndDone := func() {
					midEndDoneOnce.Do(func() {
						relTracker.done(pPath)
					})
				}
				if len(pl.goReady) == 0 && (cfg.ForceRebuild || !tryLoadCachedPkgObjs(prep, diskCache, pPath, needPCLN, pl, counters)) {
					if err := d.startGoPkgWithFlight(
						runCtx, cfg, prep, diskCache, pl, pPath, pkgShardOpts, needPCLN,
						workerCap, pendingPlansSem, midGuard, cpuSem, gcProf, coroMode, backendOpts,
						memEstBytes, goWorkCost, pkgAffinity, onAsyncErr, markMidEndDone, counters, trace,
					); err != nil {
						return err
					}
				}
				markMidEndDone()
				return nil
			},
		})

		actions = append(actions, Action{
			ID:       "codegen:" + pPath,
			Stage:    "codegen",
			Priority: PriorityFront,
			EstBytes: 1,
			WorkCost: goWorkCost,
			Deps:     []string{"midend:" + pPath},
			Run: func(sCtx context.Context) error {
				if pl := &plans[idx]; pl.waitGo != nil {
					return pl.waitGo(sCtx)
				}
				return sCtx.Err()
			},
		})

		if l2.hasAsm && !plans[idx].asmHit {
			asmWorkCost := estimatePkgAsmWorkBytes(prep.nodeByPkg[pPath], prep.effectiveOverlay)
			actions = append(actions, Action{
				ID:       "plan9asm:" + pPath,
				Stage:    "plan9asm",
				Priority: PriorityCodegen,
				EstBytes: max(min(asmWorkCost, 16<<20), 4096),
				WorkCost: asmWorkCost,
				Run: func(runCtx context.Context) error {
					return d.compileAsmPkgWithFlight(
						runCtx, cfg, prep, diskCache, &plans[idx], pPath, l2, workerCap, cpuSem,
						baseCodegenCfg, backendOpts, asmWorkCost, pkgAffinity, counters, trace,
					)
				},
			})
		}
	}

	if indices != nil {
		for _, idx := range indices {
			addIndex(idx)
		}
	} else {
		for i := range prep.reachableOrder {
			addIndex(i)
		}
	}

	return actions, plans
}

// probeCachedReachableCGUs checks L3 cache hits across all reachable packages
// concurrently without allocating DAG scheduler structures or running serial
// filesystem stat scans, returning the indices of packages that still need
// compilation. On warm no-op builds all packages hit and the scheduler is
// bypassed completely; on incremental edits only missed packages enter the DAG.
func (d *Driver) probeCachedReachableCGUs(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	maxWorkers int,
	baseCodegenCfg [32]byte,
	needPCLN bool,
	counters *codegenCounters,
) ([]pkgCodegenPlan, []int, error) {
	n := len(prep.reachableOrder)
	plans := make([]pkgCodegenPlan, n)
	missedFlags := make([]bool, n)

	workers := min(max(maxWorkers, 1), n)
	var (
		nextIdx  atomic.Int64
		errMu    sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	probeOne := func(idx int) error {
		pPath := prep.reachableOrder[idx]
		l2 := prep.l2ByPkg[pPath]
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
		pkgShardOpts := resolvePkgShardOptsWithL2(d.shardOpts, pPath, prep.nodeByPkg[pPath], l2, prep.effectiveOverlay)
		pl.preObjKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, pl.pkgCfg)
		pl.manifestKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, shardManifestConfig(pl.pkgCfg, pkgShardOpts))

		goHit := tryLoadCachedPkgObjs(prep, diskCache, pPath, needPCLN, pl, counters)
		if goHit {
			prep.earlyRT.notePkg(pPath, pl.runtimeReq)
		}
		asmHit := !l2.hasAsm
		if l2.hasAsm {
			asmManifestKey, _, _, _, _ := computePkgAsmKeyAndLiveSyms(d.backend, prep, pPath, l2, baseCodegenCfg)
			pl.asmManifestKey = asmManifestKey
			if refs, hit := loadKeyManifestRefs(diskCache, asmManifestKey, true); hit {
				pl.asmHit = true
				pl.asmReady = refs
				counters.cacheHitCnt.Add(int64(len(refs)))
				asmHit = true
			}
		}
		if !goHit || !asmHit {
			missedFlags[idx] = true
		}
		return nil
	}

	if workers == 1 {
		for i := range n {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			if err := probeOne(i); err != nil {
				return nil, nil, err
			}
		}
	} else {
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					if ctx.Err() != nil {
						return
					}
					idx := int(nextIdx.Add(1) - 1)
					if idx >= n {
						return
					}
					if err := probeOne(idx); err != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						errMu.Unlock()
						return
					}
				}
			}()
		}
		wg.Wait()
	}
	if firstErr != nil {
		return nil, nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var missed []int
	for i, m := range missedFlags {
		if m {
			missed = append(missed, i)
		}
	}
	return plans, missed, nil
}

// compileReachableCGUs executes midend, lower, plan9asm, and LLVM codegen
// across all reachable packages in one bounded DAG where each package is
// deduplicated via Driver-level pkgFlight/asmFlight and paced by cpuSem.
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
	var midGuard *prioritySem
	if !d.isExecCompiler() {
		if pool := buildWorkerPoolFrom(ctx); pool != nil {
			midGuard = pool.midGuard
		}
	}
	pkgAffinity := pkgAffinityFrom(ctx)
	var counters codegenCounters
	var plans []pkgCodegenPlan
	var actions []Action

	cgCtx, cgCancel := context.WithCancel(ctx)
	defer cgCancel()
	errLatch := newDAGErrLatch(ctx, cgCancel)
	onAsyncErr := errLatch.Record
	pendingPlansSem := newPrioritySem(pendingPlanCap(sched.maxWorkers))

	if !cfg.ForceRebuild && len(prep.reachableOrder) > 0 {
		probedPlans, missed, perr := d.probeCachedReachableCGUs(
			ctx, cfg, prep, diskCache, sched.maxWorkers, baseCodegenCfg, needsPerCGUPCLNUnits(backendOpts), &counters,
		)
		if perr != nil {
			return nil, perr
		}
		plans = probedPlans
		if len(missed) > 0 {
			actions, plans = d.buildCodegenActionsForIndices(
				cfg, prep, diskCache, sched.maxWorkers, pendingPlansSem, midGuard, codegenSem, pkgAffinity, gcProf, coroMode,
				baseCodegenCfg, backendOpts, onAsyncErr, &counters, trace, plans, missed,
			)
		} else {
			releaseAllL2Pkgs(prep)
		}
	} else {
		actions, plans = d.buildCodegenActionsForIndices(
			cfg, prep, diskCache, sched.maxWorkers, pendingPlansSem, midGuard, codegenSem, pkgAffinity, gcProf, coroMode,
			baseCodegenCfg, backendOpts, onAsyncErr, &counters, trace, nil, nil,
		)
	}

	if len(actions) > 0 {
		// Lowering is decoupled from shard emission and backpressured by
		// pendingPlansSem, midGuard, and cpuSem so the outer DAG dispatcher
		// never stalls new lowers behind long-running LLVM shards. Share the
		// driver's workBudgetCoordinator across nested schedulers.
		cgSched := newSchedulerWithCoordinator(sched.budget, min(codegenDAGWorkers(sched.maxWorkers), len(actions)), sched.coord)
		_, runErr := cgSched.Run(cgCtx, actions)
		// Record runErr before canceling cgCtx / aborting async flights so
		// derived context.Canceled from unwinding shard workers never masks
		// the root build error.
		errLatch.Record(runErr)
		cgCancel()
		for i := range plans {
			if plans[i].abortGo != nil {
				plans[i].abortGo()
			}
		}
		if err := errLatch.Err(); err != nil {
			return nil, err
		}
	}

	pkgRefs := make(map[string][]ArtifactRef, len(plans))
	for i := range plans {
		pl := &plans[i]
		if pl.needsRuntimeStartup {
			prep.cguRequiresRuntime = true
		}
		prep.cguRuntimeReq |= pl.runtimeReq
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

	if err := d.maybeAppendWasmMakeFuncObj(ctx, prep, plans, pkgRefs, diskCache, baseCodegenCfg, backendOpts); err != nil {
		return nil, err
	}
	metrics.CGUsRebuilt = int(counters.rebuiltCnt.Load())
	metrics.CGUsCacheHit = int(counters.cacheHitCnt.Load())
	metrics.StageDurations.CodegenOverhead = time.Duration(counters.overheadNS.Load())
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
