package dag

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/compiler"
)

// InspectPackages runs frontend, IPA, midend, lowering, and IR/object emission
// across all reachable packages without linking.
func (d *Driver) InspectPackages(
	ctx context.Context,
	cfg build.Config,
	emitObject bool,
	patterns ...string,
) (map[string]*PackageArtifact, *BuildMetrics, error) {
	return d.InspectSelectedPackages(ctx, cfg, emitObject, nil, patterns...)
}

// InspectSelectedPackages runs frontend and whole-program IPA, then lowers and
// compiles only packages matched by onlyPkgs (or all reachable packages when
// onlyPkgs is nil/empty) in parallel under the driver's bounded worker pool.
func (d *Driver) InspectSelectedPackages(
	ctx context.Context,
	cfg build.Config,
	emitObject bool,
	onlyPkgs map[string]bool,
	patterns ...string,
) (map[string]*PackageArtifact, *BuildMetrics, error) {
	if d == nil || d.closed.Load() {
		return nil, nil, errors.New("dag: driver is nil or closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateBuildConfig(cfg); err != nil {
		return nil, nil, err
	}
	defer pushBuildVerifyIR(cfg.VerifyIR)()

	totalStart := time.Now()
	metrics := &BuildMetrics{CompilerStats: new(compiler.ExecStats)}
	ctx = compiler.WithExecStats(ctx, metrics.CompilerStats)

	diskCache, err := d.effectiveDiskCacheForConfig(cfg)
	if err != nil {
		return nil, metrics, err
	}
	if diskCache != d.diskCache {
		defer diskCache.Close()
	}
	cacheStatsBefore := diskCache.Stats()
	diskWriter := newAsyncDiskWriter(defaultAsyncDiskWorkers, defaultAsyncDiskQueueCap)
	defer diskWriter.Close()
	pool := d.resolveWorkerPool(ctx, cfg.Jobs)
	ctx = withBuildWorkerPool(ctx, pool)
	spill := newGoIRSpillStore(goirSpillBudget(d.memory.WorkBytes))
	defer spill.Close()
	ctx = withGoIRSpillStore(ctx, spill)
	sched := d.newSessionScheduler(pool.maxWorkers)
	trace := newTraceRecorderWithLanes(cfg.DebugTrace != "", sched.maxWorkers)
	prepared, err := d.prepareFrontendAndIPAWithGraph(ctx, cfg, patterns, nil, diskCache, diskWriter, sched, metrics, trace)
	if err != nil {
		return nil, metrics, err
	}
	if prepared.factsEncoding != nil {
		defer prepared.factsEncoding.Close()
	}
	cfg.OptLevel = prepared.optLevel
	if err := build.ValidatePCLNConfig(prepared.spec, cfg.Mode, cfg.PCLNMode, cfg.PCLNLoad, cfg.LTO, true); err != nil {
		return nil, metrics, err
	}
	if err := build.ValidateDebugArtifactConfig(prepared.spec, cfg.Mode, cfg.DebugArtifact, prepared.ldSpec, true); err != nil {
		return nil, metrics, err
	}

	gcProf := prepared.rtCap.GCProfile
	coroMode := coroModeFromCapability(prepared.rtCap)
	ltoEnabled, err := parseLTOMode(cfg.LTO)
	if err != nil {
		return nil, metrics, err
	}
	ltoEnabled = effectiveLTOForShrinkWrap(cfg, ltoEnabled, shouldDisableShrinkWrap(prepared))
	backendOpts := makeBackendOptions(prepared.spec, cfg, ltoEnabled, true, emitObject)

	selected := make([]string, 0, len(prepared.reachableOrder))
	for _, pkgPath := range prepared.reachableOrder {
		if len(onlyPkgs) > 0 && !onlyPkgs[pkgPath] {
			continue
		}
		selected = append(selected, pkgPath)
	}

	var (
		outMu      sync.Mutex
		out        = make(map[string]*PackageArtifact, len(selected))
		overheadNS atomic.Int64
		midNS      atomic.Int64
		lowNS      atomic.Int64
		llvmNS     atomic.Int64
		rebuilt    atomic.Int64
	)
	tasks := make([]func(context.Context) error, len(selected))
	for i, p := range selected {
		pkgPath := p
		tasks[i] = func(tCtx context.Context) error {
			pkgBackendOpts, gcErr := pkgBackendOptions(backendOpts, cfg, prepared, pkgPath)
			if gcErr != nil {
				return gcErr
			}
			var releaseCPU func()
			if pool != nil && pool.cpuSem != nil {
				var aerr error
				releaseCPU, aerr = pool.cpuSem.Acquire(tCtx, packCPUPriority(cpuPrioMidEnd, 0, 1))
				if aerr != nil {
					return aerr
				}
				defer releaseCPU()
			}
			br := d.makeBodyReader(tCtx, cfg, prepared, diskCache)
			lane := trace.acquireLane()
			cgu, timing, lerr := d.lowerPackageToCGU(tCtx, cfg, prepared, pkgPath, diskCache, coroMode, gcProf, br, pkgBackendOpts, true, lane, trace)
			trace.releaseLane(lane)
			if lerr != nil {
				return lerr
			}
			overheadNS.Add(timing.overhead.Nanoseconds())
			midNS.Add(timing.midEnd.Nanoseconds())
			lowNS.Add(timing.lower.Nanoseconds())

			llvmStart := time.Now()
			compiled, cerr := d.emitCGU(tCtx, cgu, pkgBackendOpts)
			if cerr != nil {
				return fmt.Errorf("dag: llvm %s: %w", pkgPath, cerr)
			}
			llvmNS.Add(time.Since(llvmStart).Nanoseconds())
			rebuilt.Add(1)

			outMu.Lock()
			out[pkgPath] = &PackageArtifact{
				PkgPath: pkgPath,
				Facts:   prepared.facts,
				CGU:     cgu,
				IR:      compiled.IR,
				Object:  compiled.Object,
				Bitcode: compiled.Bitcode,
			}
			outMu.Unlock()
			return nil
		}
	}
	if err := runBoundedTasks(ctx, pool.maxWorkers, tasks); err != nil {
		return nil, metrics, err
	}

	metrics.StageDurations.CodegenOverhead = time.Duration(overheadNS.Load())
	metrics.StageDurations.MidEnd = time.Duration(midNS.Load())
	metrics.StageDurations.Lower = time.Duration(lowNS.Load())
	metrics.StageDurations.LLVM = time.Duration(llvmNS.Load())
	metrics.CGUsRebuilt = int(rebuilt.Load())
	metrics.StageDurations.Total = time.Since(totalStart)
	diskWriter.Close()
	diskCache.FlushRemote()
	cacheStatsAfter := diskCache.Stats()
	metrics.SysrootHits = cacheStatsAfter.SysrootHits - cacheStatsBefore.SysrootHits
	metrics.RemoteHits = cacheStatsAfter.RemoteHits - cacheStatsBefore.RemoteHits
	metrics.RemotePuts = cacheStatsAfter.RemotePuts - cacheStatsBefore.RemotePuts
	metrics.RemoteErrors = cacheStatsAfter.RemoteErrors - cacheStatsBefore.RemoteErrors
	d.setLastMetrics(metrics)
	if err := trace.writeFile(cfg.DebugTrace); err != nil {
		return nil, metrics, err
	}
	return out, metrics, nil
}
