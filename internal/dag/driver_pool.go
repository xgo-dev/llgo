package dag

import (
	"context"
	"runtime"
	"sync"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const (
	// High-bit priority bands packed into prioritySem weights (higher wakes
	// first). Every CPU-bound step shares one GOMAXPROCS-bounded cpuSem so
	// total concurrent workers never oversubscribe the machine while critical
	// work (test_exec, link, frontend, midend, heavy shared stdlib) runs first.
	cpuWeightMask         int64 = (1 << 36) - 1
	cpuAffinityMask       int64 = (1 << 12) - 1
	cpuPrioExec           int64 = 7 << 48
	cpuPrioLink           int64 = 6 << 48
	cpuPrioFront          int64 = 5 << 48
	cpuPrioMidEnd         int64 = 4 << 48
	cpuPrioHeavyCodegen   int64 = 3 << 48
	cpuPrioNormalCodegen  int64 = 2 << 48
	sharedHeavyShardFloor int64 = 32768
)

func packCPUPriority(band int64, affinity int, weight int64) int64 {
	w := min(max(weight, 0), cpuWeightMask)
	aff := int64(min(max(affinity, 0), int(cpuAffinityMask)))
	return band | (aff << 36) | w
}

func codegenCPUPriority(isShared bool, pkgAffinity int, taskWeight int64) int64 {
	if taskWeight >= sharedHeavyShardFloor {
		return packCPUPriority(cpuPrioHeavyCodegen, 0, taskWeight)
	}
	// Group normal shared and package-unique codegen in one affinity-ordered
	// band (with a slight +1 affinity nudge for package-unique leaves within
	// the same cohort) so an entire cohort completes, links, and executes
	// progressively instead of stalling behind another cohort's shared deps.
	aff := pkgAffinity * 2
	if !isShared {
		aff++
	}
	return packCPUPriority(cpuPrioNormalCodegen, aff, taskWeight)
}

func midendGuardCap(workerCap int) int {
	return max(min(max(workerCap/4, 2), 4), 1)
}

func linkGuardCap(workerCap int) int {
	return max(min(workerCap/2, 4), 1)
}

type frontFlightKey struct {
	l1 [32]byte
	l2 [32]byte
}

type frontFlightResult struct {
	l1      *l1Entry
	l2      *l2Entry
	diags   []diag.Diagnostic
	timings stage12Timings
	err     error
}

type frontFlightCall struct {
	done chan struct{}
	res  frontFlightResult
}

// frontFlight deduplicates concurrent frontend compilation of identical
// (l1Key, l2Key) packages across parallel test or build sessions sharing one
// Driver, avoiding redundant cold stdlib parsing and GoIR construction without
// serializing packages behind a warm-up barrier.
type frontFlight struct {
	mu       sync.Mutex
	inFlight map[frontFlightKey]*frontFlightCall
}

func (f *frontFlight) Do(key frontFlightKey, buildFn func() frontFlightResult) (frontFlightResult, bool) {
	f.mu.Lock()
	if f.inFlight == nil {
		f.inFlight = make(map[frontFlightKey]*frontFlightCall)
	}
	if c, ok := f.inFlight[key]; ok {
		f.mu.Unlock()
		<-c.done
		return c.res, true
	}
	c := &frontFlightCall{done: make(chan struct{})}
	f.inFlight[key] = c
	f.mu.Unlock()

	completed := false
	defer func() {
		if !completed {
			c.res = frontFlightResult{err: errInFlightAborted}
		}
		f.mu.Lock()
		delete(f.inFlight, key)
		f.mu.Unlock()
		close(c.done)
	}()

	c.res = buildFn()
	completed = true
	return c.res, false
}

// buildWorkerPool coordinates one unified GOMAXPROCS-bounded CPU semaphore
// across frontend, midend/lower, plan9asm, LLVM codegen, link, and test_exec,
// paired with Go-heap midGuard and linker-contention linkGuard acquired
// strictly outside cpuSem.
type buildWorkerPool struct {
	maxWorkers int
	midGuard   *prioritySem
	linkGuard  *prioritySem
	cpuSem     *prioritySem
}

func newBuildWorkerPool(maxWorkers int) *buildWorkerPool {
	w := max(maxWorkers, 1)
	return &buildWorkerPool{
		maxWorkers: w,
		midGuard:   newPrioritySem(midendGuardCap(w)),
		linkGuard:  newPrioritySem(linkGuardCap(w)),
		cpuSem:     newPrioritySem(w),
	}
}

type poolCtxKey struct{}

func withBuildWorkerPool(ctx context.Context, pool *buildWorkerPool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if pool == nil {
		return ctx
	}
	return context.WithValue(ctx, poolCtxKey{}, pool)
}

func buildWorkerPoolFrom(ctx context.Context) *buildWorkerPool {
	if ctx == nil {
		return nil
	}
	pool, _ := ctx.Value(poolCtxKey{}).(*buildWorkerPool)
	return pool
}

func (h *testRunHost) WithConcurrencyPool(ctx context.Context, maxWorkers int) context.Context {
	return withBuildWorkerPool(ctx, newBuildWorkerPool(maxWorkers))
}

func (h *testRunHost) WithPkgAffinity(ctx context.Context, rank int) context.Context {
	return withPkgAffinity(ctx, rank)
}

func (h *testRunHost) AcquireExecSlot(ctx context.Context) (func(), error) {
	pool := buildWorkerPoolFrom(ctx)
	if pool == nil {
		pool = h.d.resolveWorkerPool(ctx, 0)
	}
	if pool == nil || pool.cpuSem == nil {
		return func() {}, nil
	}
	return pool.cpuSem.Acquire(ctx, packCPUPriority(cpuPrioExec, 0, 1))
}

var (
	processPoolMu  sync.Mutex
	processDefPool *buildWorkerPool
)

func (d *Driver) resolveWorkerPool(ctx context.Context, jobs int) *buildWorkerPool {
	if pool := buildWorkerPoolFrom(ctx); pool != nil {
		return pool
	}
	defaultWorkers := max(runtime.GOMAXPROCS(0), 1)
	if jobs <= 0 || jobs == defaultWorkers {
		processPoolMu.Lock()
		if processDefPool == nil || processDefPool.maxWorkers != defaultWorkers {
			processDefPool = newBuildWorkerPool(defaultWorkers)
		}
		pool := processDefPool
		processPoolMu.Unlock()
		return pool
	}
	return newBuildWorkerPool(jobs)
}

func (d *Driver) acquireLinkSlot(ctx context.Context, pool *buildWorkerPool) (func(), error) {
	if pool == nil || pool.cpuSem == nil {
		return func() {}, nil
	}
	var releaseGuard func()
	if pool.linkGuard != nil {
		var gerr error
		releaseGuard, gerr = pool.linkGuard.Acquire(ctx, int64(pkgAffinityFrom(ctx)))
		if gerr != nil {
			return nil, gerr
		}
	}
	releaseCPU, err := pool.cpuSem.Acquire(ctx, packCPUPriority(cpuPrioLink, pkgAffinityFrom(ctx), 1))
	if err != nil {
		if releaseGuard != nil {
			releaseGuard()
		}
		return nil, err
	}
	return func() {
		releaseCPU()
		if releaseGuard != nil {
			releaseGuard()
		}
	}, nil
}

// getOrCompileFrontPkg loads a package's L1/L2 frontend artifacts from memory
// or disk cache, or compiles them once via frontFlight bounded by cpuSem.
func (d *Driver) getOrCompileFrontPkg(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	diskCache *DiskCache,
	diskWriter *asyncDiskWriter,
	effectiveOverlay map[string][]byte,
	ovIdx *overlayIndex,
	pkgNode *packages.GraphNode,
	pkgPath string,
	srcDigest, l1Key, l2Key [32]byte,
	srcBytes int64,
	depLookup depExportLookup,
	preParsed *parsedNodeFiles,
	cpuSem *prioritySem,
	estBytes int64,
	trace *traceRecorder,
) (*l1Entry, *l2Entry, []diag.Diagnostic, stage12Timings, bool, error) {
	useMemCache := d.usesDriverMemCache(cfg, diskCache)
	if useMemCache {
		if l1, ok1 := d.l1Cache.Get(l1Key); ok1 {
			if l2, ok2 := d.l2Cache.Get(l2Key); ok2 {
				return l1, l2, nil, stage12Timings{}, false, nil
			}
		}
	}
	if diskL1, ok1 := loadDiskL1(diskCache, l1Key); ok1 {
		if diskL2, ok2 := loadDiskL2Index(diskCache, l2Key); ok2 {
			l2 := newL2EntryFromDisk(pkgPath, srcDigest, l2Key, diskL2)
			if l2.srcBytes <= 0 {
				l2.srcBytes = srcBytes
			}
			if useMemCache {
				d.l1Cache.Put(l1Key, diskL1, 256)
				d.l2Cache.Put(l2Key, l2, 1024)
			}
			return diskL1, l2, nil, stage12Timings{}, false, nil
		}
	}

	compileOnce := func() frontFlightResult {
		if useMemCache {
			if l1, ok1 := d.l1Cache.Get(l1Key); ok1 {
				if l2, ok2 := d.l2Cache.Get(l2Key); ok2 {
					return frontFlightResult{l1: l1, l2: l2}
				}
			}
		}
		if cpuSem != nil {
			release, aerr := cpuSem.Acquire(ctx, packCPUPriority(cpuPrioFront, 0, estBytes))
			if aerr != nil {
				return frontFlightResult{err: aerr}
			}
			defer release()
		}
		lane := trace.acquireLane()
		builtL1, builtL2, pkgDiags, timings, err := d.compileStage12Package(
			ctx, cfg, spec, goTC, diskCache, diskWriter, effectiveOverlay, ovIdx,
			pkgNode, pkgPath, srcDigest, l2Key, srcBytes, depLookup, preParsed, trace, lane,
		)
		trace.releaseLane(lane)
		if err != nil {
			return frontFlightResult{diags: pkgDiags, err: err}
		}
		pkg := builtL2.pkg
		if useMemCache {
			d.l1Cache.Put(l1Key, builtL1, int64(len(builtL1.exportData))+128)
			d.l2Cache.Put(l2Key, builtL2, estimateGoIRBytes(pkg)+4096)
		}
		enqueueSaveDiskL1L2(diskWriter, diskCache, l1Key, l2Key, builtL1, builtL2, pkg)
		return frontFlightResult{l1: builtL1, l2: builtL2, diags: pkgDiags, timings: timings}
	}

	if !useMemCache {
		res := compileOnce()
		return res.l1, res.l2, res.diags, res.timings, res.err == nil, res.err
	}

	key := frontFlightKey{l1: l1Key, l2: l2Key}
	res, shared := d.frontFlight.Do(key, compileOnce)
	if shared && res.err != nil && ctx.Err() == nil {
		res, shared = d.frontFlight.Do(key, compileOnce)
	}
	if res.err != nil {
		return nil, nil, res.diags, stage12Timings{}, false, res.err
	}
	if shared {
		return res.l1, res.l2, res.diags, stage12Timings{}, false, nil
	}
	return res.l1, res.l2, res.diags, res.timings, true, nil
}
