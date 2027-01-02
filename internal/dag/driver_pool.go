package dag

import (
	"context"
	"runtime"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const (
	// High-bit priority bands packed into prioritySem weights (higher wakes
	// first). Every CPU-bound step shares one GOMAXPROCS-bounded cpuSem so
	// total concurrent workers never oversubscribe the machine while critical
	// work (test_exec, link, frontend export, GoIR, solo codegen, midend)
	// runs first.
	cpuWeightMask          int64 = (1 << 36) - 1
	cpuAffinityMask        int64 = (1 << 12) - 1
	cpuPrioExec            int64 = 10 << 48
	cpuPrioLink            int64 = 9 << 48
	cpuPrioFrontExport     int64 = 8 << 48
	cpuPrioFront           int64 = cpuPrioFrontExport
	cpuPrioFrontGoIR       int64 = 7 << 48
	cpuPrioFrontPreParse   int64 = 6 << 48
	cpuPrioCriticalCodegen int64 = 5 << 48
	cpuPrioMidEnd          int64 = 4 << 48
	cpuPrioHeavyCodegen    int64 = 3 << 48
	cpuPrioNormalCodegen   int64 = 2 << 48
	sharedHeavyShardFloor  int64 = 32768
	criticalShardFloor     int64 = 262144
)

func packCPUPriority(band int64, affinity int, weight int64) int64 {
	w := min(max(weight, 0), cpuWeightMask)
	aff := int64(min(max(affinity, 0), int(cpuAffinityMask)))
	return band | (aff << 36) | w
}

func codegenCPUPriority(isShared bool, pkgAffinity int, taskWeight int64) int64 {
	if taskWeight >= criticalShardFloor {
		return packCPUPriority(cpuPrioCriticalCodegen, 0, taskWeight)
	}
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

// midendGuardCap sizes concurrent in-process midend+lower capacity based on
// workerCap and host RAM so multi-core hosts saturate during ramp-up and L3
// cache-hit lowers while low-RAM containers remain strictly bounded.
func midendGuardCap(workerCap int) int {
	return midendGuardCapForLimit(workerCap, effectiveNativeCodegenMemLimit())
}

func midendGuardCapForLimit(workerCap int, memLimit int64) int {
	w := max(workerCap, 1)
	if memLimit > 0 && memLimit <= giantShardLowMemLimit {
		return max(min(max(w/4, 2), 4), 1)
	}
	return w
}

// midendGuardSlots reserves weighted midGuard slots for GoIR packages in
// in-process mode. Giant/heavy packages stay strictly capped to protect peak
// Go heap RSS, while normal packages burst up to full workerCap when cpuSem
// has idle cores (ramp-up and L3 cache-hit lowering) and throttle back when
// LLVM shards already saturate cpuSem.
func midendGuardSlots(midCap int, memEstBytes int64, isExec bool, cpuInUse, cpuCap int) int {
	if isExec || midCap <= 1 {
		return 1
	}
	switch {
	case memEstBytes >= 8<<20:
		return min(max(midCap/2, 2), midCap)
	case memEstBytes >= 2<<20:
		return min(max(midCap/4, 2), midCap)
	case cpuCap > 2 && cpuInUse >= cpuCap-2:
		return min(max(midCap/3, 2), midCap)
	default:
		return 1
	}
}

func frontInFlightCap(workerCap int) int {
	w := max(workerCap, 1)
	if w == 1 {
		return 1
	}
	// Bound suspended decoupled frontend goroutines holding ASTs and
	// go/types.Info while typecheck L1 export runs at higher priority than GoIR.
	return min(max(w/2, 4), 8)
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
	l1Ready chan struct{}
	l1Once  sync.Once
	l1      *l1Entry
	done    chan struct{}
	res     frontFlightResult
}

func (c *frontFlightCall) publishL1(l1 *l1Entry) {
	if l1 == nil {
		return
	}
	c.l1Once.Do(func() {
		c.l1 = l1
		close(c.l1Ready)
	})
}

// frontFlight deduplicates concurrent frontend compilation of identical
// (l1Key, l2Key) packages across parallel test or build sessions sharing one
// Driver, publishing L1 export data as soon as type checking finishes so
// downstream importers unblock before GoIR construction completes.
type frontFlight struct {
	mu       sync.Mutex
	inFlight map[frontFlightKey]*frontFlightCall
}

func (f *frontFlight) Start(key frontFlightKey, buildFn func(onL1 func(*l1Entry)) frontFlightResult) (*frontFlightCall, bool) {
	f.mu.Lock()
	if f.inFlight == nil {
		f.inFlight = make(map[frontFlightKey]*frontFlightCall)
	}
	if c, ok := f.inFlight[key]; ok {
		f.mu.Unlock()
		return c, true
	}
	c := &frontFlightCall{
		l1Ready: make(chan struct{}),
		done:    make(chan struct{}),
	}
	f.inFlight[key] = c
	f.mu.Unlock()

	go func() {
		completed := false
		defer func() {
			if !completed {
				c.res = frontFlightResult{err: errInFlightAborted}
			}
			if c.res.l1 != nil {
				c.publishL1(c.res.l1)
			}
			f.mu.Lock()
			delete(f.inFlight, key)
			f.mu.Unlock()
			close(c.done)
		}()
		c.res = buildFn(c.publishL1)
		completed = true
	}()
	return c, false
}

func (f *frontFlight) Do(key frontFlightKey, buildFn func() frontFlightResult) (frontFlightResult, bool) {
	c, shared := f.Start(key, func(func(*l1Entry)) frontFlightResult {
		return buildFn()
	})
	<-c.done
	return c.res, shared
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

func (d *Driver) lookupCachedFrontPkg(
	cfg build.Config,
	diskCache *DiskCache,
	pkgPath string,
	srcDigest, l1Key, l2Key [32]byte,
	srcBytes int64,
) (*l1Entry, *l2Entry, bool) {
	useMemCache := d.usesDriverMemCache(cfg, diskCache)
	if useMemCache {
		if l1, ok1 := d.l1Cache.Get(l1Key); ok1 {
			if l2, ok2 := d.l2Cache.Get(l2Key); ok2 {
				return l1, l2, true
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
			return diskL1, l2, true
		}
	}
	return nil, nil, false
}

// startDecoupledFrontPkg starts a frontend compile via frontFlight, releasing
// cpuSem and publishing L1 export data immediately after type checking so
// downstream importers unblock before GoIR construction runs.
func (d *Driver) startDecoupledFrontPkg(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	pgoProf *pgo.Profile,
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
	exportPrio int64,
	goirPrio int64,
	trace *traceRecorder,
) (*frontFlightCall, bool) {
	useMemCache := d.usesDriverMemCache(cfg, diskCache)
	buildFn := func(onL1 func(*l1Entry)) frontFlightResult {
		if useMemCache {
			if l1, ok1 := d.l1Cache.Get(l1Key); ok1 {
				if l2, ok2 := d.l2Cache.Get(l2Key); ok2 {
					onL1(l1)
					return frontFlightResult{l1: l1, l2: l2}
				}
			}
		}
		var releaseCPU func()
		if cpuSem != nil {
			rel, aerr := cpuSem.Acquire(ctx, packCPUPriority(cpuPrioFrontExport, 0, exportPrio))
			if aerr != nil {
				return frontFlightResult{err: aerr}
			}
			releaseCPU = rel
		}
		curLane := trace.acquireLane()
		defer func() {
			if curLane > 0 {
				trace.releaseLane(curLane)
			}
			if releaseCPU != nil {
				releaseCPU()
			}
		}()

		var hook frontExportTransition
		if !d.isExecCompiler() {
			hook = func(data []byte, hash [32]byte, s1Start time.Time) (int, time.Time, traceSpanRef, error) {
				s1End := time.Now()
				s1Ref := trace.recordSpan("stage1:"+pkgPath, "stage1", curLane, s1Start, s1End, map[string]any{"pkg": pkgPath})
				if curLane > 0 {
					trace.releaseLane(curLane)
					curLane = 0
				}
				if releaseCPU != nil {
					releaseCPU()
					releaseCPU = nil
				}
				onL1(&l1Entry{
					exportData: data,
					exportHash: hash,
					goVersion:  pkgNode.GoVersion,
				})
				if cpuSem != nil {
					rel2, aerr := cpuSem.Acquire(ctx, packCPUPriority(cpuPrioFrontGoIR, 0, goirPrio))
					if aerr != nil {
						return 0, time.Time{}, s1Ref, aerr
					}
					releaseCPU = rel2
				}
				curLane = trace.acquireLane()
				return curLane, time.Now(), s1Ref, nil
			}
		}

		builtL1, builtL2, pkgDiags, timings, err := d.compileStage12PackageWithHook(
			ctx, cfg, spec, goTC, pgoProf, diskCache, diskWriter, effectiveOverlay, ovIdx,
			pkgNode, pkgPath, srcDigest, l2Key, srcBytes, depLookup, preParsed, trace, curLane, hook,
		)
		if err != nil {
			return frontFlightResult{diags: pkgDiags, err: err}
		}
		pkg := builtL2.pkg
		estBytes := builtL2.goirEstBytes
		if estBytes <= 0 {
			estBytes = estimateGoIRBytes(pkg)
			builtL2.goirEstBytes = estBytes
		}
		l1Cost := int64(len(builtL1.ExportData())) + 128
		enqueueSaveDiskL1L2(diskWriter, diskCache, l1Key, l2Key, builtL1, builtL2, pkg)
		spilled := false
		if spill := goirSpillStoreFrom(ctx); diskCache != nil && spill != nil {
			if pkgPath == "runtime" {
				spill.reserve(estBytes)
			} else {
				spilled = spill.maybeSpill(builtL2, pkg, estBytes)
			}
		}
		if useMemCache {
			d.l1Cache.Put(l1Key, builtL1, l1Cost)
			l2Cost := estBytes + 4096
			if spilled {
				l2Cost = 4096
			}
			d.l2Cache.Put(l2Key, builtL2, l2Cost)
		}
		return frontFlightResult{l1: builtL1, l2: builtL2, diags: pkgDiags, timings: timings}
	}

	if !useMemCache {
		c := &frontFlightCall{
			l1Ready: make(chan struct{}),
			done:    make(chan struct{}),
		}
		go func() {
			defer close(c.done)
			c.res = buildFn(c.publishL1)
			if c.res.l1 != nil {
				c.publishL1(c.res.l1)
			}
		}()
		return c, false
	}
	return d.frontFlight.Start(frontFlightKey{l1: l1Key, l2: l2Key}, buildFn)
}

// getOrCompileFrontPkg loads a package's L1/L2 frontend artifacts from memory
// or disk cache, or compiles them once via frontFlight bounded by cpuSem.
func (d *Driver) getOrCompileFrontPkg(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	pgoProf *pgo.Profile,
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
	if l1, l2, hit := d.lookupCachedFrontPkg(cfg, diskCache, pkgPath, srcDigest, l1Key, l2Key, srcBytes); hit {
		return l1, l2, nil, stage12Timings{}, false, nil
	}
	return d.compileFrontPkgAfterMiss(
		ctx, cfg, spec, goTC, pgoProf, diskCache, diskWriter, effectiveOverlay, ovIdx,
		pkgNode, pkgPath, srcDigest, l1Key, l2Key, srcBytes, depLookup, preParsed,
		cpuSem, estBytes, trace,
	)
}

// compileFrontPkgAfterMiss compiles a package after the caller has already
// observed a cache miss in lookupCachedFrontPkg, avoiding duplicate lookups.
func (d *Driver) compileFrontPkgAfterMiss(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	pgoProf *pgo.Profile,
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

	compileOnce := func() frontFlightResult {
		if useMemCache {
			if l1, ok1 := d.l1Cache.Get(l1Key); ok1 {
				if l2, ok2 := d.l2Cache.Get(l2Key); ok2 {
					return frontFlightResult{l1: l1, l2: l2}
				}
			}
		}
		if cpuSem != nil {
			release, aerr := cpuSem.Acquire(ctx, packCPUPriority(cpuPrioFrontExport, 0, estBytes))
			if aerr != nil {
				return frontFlightResult{err: aerr}
			}
			defer release()
		}
		lane := trace.acquireLane()
		builtL1, builtL2, pkgDiags, timings, err := d.compileStage12Package(
			ctx, cfg, spec, goTC, pgoProf, diskCache, diskWriter, effectiveOverlay, ovIdx,
			pkgNode, pkgPath, srcDigest, l2Key, srcBytes, depLookup, preParsed, trace, lane,
		)
		trace.releaseLane(lane)
		if err != nil {
			return frontFlightResult{diags: pkgDiags, err: err}
		}
		pkg := builtL2.pkg
		estBytes := builtL2.goirEstBytes
		if estBytes <= 0 {
			estBytes = estimateGoIRBytes(pkg)
			builtL2.goirEstBytes = estBytes
		}
		l1Cost := int64(len(builtL1.ExportData())) + 128
		enqueueSaveDiskL1L2(diskWriter, diskCache, l1Key, l2Key, builtL1, builtL2, pkg)
		spilled := false
		if spill := goirSpillStoreFrom(ctx); diskCache != nil && spill != nil {
			if pkgPath == "runtime" {
				spill.reserve(estBytes)
			} else {
				spilled = spill.maybeSpill(builtL2, pkg, estBytes)
			}
		}
		if useMemCache {
			d.l1Cache.Put(l1Key, builtL1, l1Cost)
			l2Cost := estBytes + 4096
			if spilled {
				l2Cost = 4096
			}
			d.l2Cache.Put(l2Key, builtL2, l2Cost)
		}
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
