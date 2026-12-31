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
	fastO0 := pkgOptO0 && pkgPath != "runtime"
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
		FastO0:          fastO0,
		OptimizeSize:    pkgOptSize,
		Race:            cfg.Race,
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
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	counters *codegenCounters,
	trace *traceRecorder,
) ([]Action, []pkgCodegenPlan) {
	return d.buildCodegenActionsForIndices(
		cfg, prep, diskCache, maxWorkers, midGuard, cpuSem, pkgAffinity, gcProf, coroMode,
		baseCodegenCfg, backendOpts, counters, trace, nil, nil,
	)
}

func (d *Driver) buildCodegenActionsForIndices(
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	maxWorkers int,
	midGuard *prioritySem,
	cpuSem *prioritySem,
	pkgAffinity int,
	gcProf gc.Profile,
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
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
	actions := make([]Action, 0, nTarget*2)
	workerCap := max(maxWorkers, 1)
	if cpuSem == nil {
		cpuSem = newPrioritySem(workerCap)
	}
	if midGuard == nil {
		midGuard = newPrioritySem(midendGuardCap(workerCap))
	}
	needPCLN := needsPerCGUPCLNUnits(backendOpts)
	var relTracker *pkgReleaseTracker
	if indices == nil {
		relTracker = newPkgReleaseTracker(prep)
	}

	addIndex := func(idx int) {
		pPath := prep.reachableOrder[idx]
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

				if len(pl.goReady) == 0 && (cfg.ForceRebuild || !tryLoadCachedPkgObjs(prep, diskCache, pPath, needPCLN, pl, counters)) {
					if err := d.compileGoPkgWithFlight(
						runCtx, cfg, prep, diskCache, pl, pPath, pkgShardOpts, needPCLN,
						workerCap, midGuard, cpuSem, gcProf, coroMode, backendOpts,
						estBytes, pkgAffinity, counters, trace,
					); err != nil {
						return err
					}
				}
				relTracker.done(pPath)

				if l2.hasAsm && !pl.asmHit {
					if err := d.compileAsmPkgWithFlight(
						runCtx, cfg, prep, diskCache, pl, pPath, l2, workerCap, cpuSem,
						baseCodegenCfg, backendOpts, pkgAffinity, counters, trace,
					); err != nil {
						return err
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
				return sCtx.Err()
			},
		})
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
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	metrics *BuildMetrics,
	trace *traceRecorder,
) (map[string][]ArtifactRef, error) {
	var midGuard *prioritySem
	if pool := buildWorkerPoolFrom(ctx); pool != nil {
		midGuard = pool.midGuard
	}
	pkgAffinity := pkgAffinityFrom(ctx)
	var counters codegenCounters
	var plans []pkgCodegenPlan
	var actions []Action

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
				cfg, prep, diskCache, sched.maxWorkers, midGuard, codegenSem, pkgAffinity, gcProf, coroMode,
				baseCodegenCfg, backendOpts, &counters, trace, plans, missed,
			)
		}
	} else {
		actions, plans = d.buildReachableCodegenActionsWithPool(
			cfg, prep, diskCache, sched.maxWorkers, midGuard, codegenSem, pkgAffinity, gcProf, coroMode,
			baseCodegenCfg, backendOpts, &counters, trace,
		)
	}

	if len(actions) > 0 {
		// CPU concurrency across midend+lower and LLVM codegen is bounded by
		// midGuard and cpuSem. Bound the DAG container scheduler so cpuSem
		// keeps a compact LPT lookahead buffer without pinning excessive
		// uncompiled ShardPlans in Go heap under low GOMAXPROCS.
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
