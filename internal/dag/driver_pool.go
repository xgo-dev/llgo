package dag

import (
	"context"
	"math"
	"runtime"
	"sync"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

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

// buildWorkerPool coordinates global CPU concurrency across concurrent builds
// sharing one Driver or one parallel `llgo test` invocation so all cores stay
// saturated (including single-package tails) without oversubscribing clang or
// midend workers.
type buildWorkerPool struct {
	maxWorkers int
	frontSem   *prioritySem
	midSem     *prioritySem
	codegenSem *prioritySem
}

func newBuildWorkerPool(maxWorkers int) *buildWorkerPool {
	w := max(maxWorkers, 1)
	return &buildWorkerPool{
		maxWorkers: w,
		frontSem:   newPrioritySem(w),
		midSem:     newPrioritySem(midendWorkerCap(w)),
		codegenSem: newPrioritySem(w),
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

const linkSemPriorityWeight int64 = math.MaxInt64 / 2

func (d *Driver) acquireLinkSlot(ctx context.Context, pool *buildWorkerPool) (func(), error) {
	if pool == nil || pool.codegenSem == nil {
		return func() {}, nil
	}
	return pool.codegenSem.Acquire(ctx, linkSemPriorityWeight)
}

// getOrCompileFrontPkg loads a package's L1/L2 frontend artifacts from memory
// or disk cache, or compiles them once via frontFlight bounded by frontSem.
func (d *Driver) getOrCompileFrontPkg(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	diskCache *DiskCache,
	diskWriter *asyncDiskWriter,
	effectiveOverlay map[string][]byte,
	overlayDigest [32]byte,
	pkgNode *packages.GraphNode,
	pkgPath string,
	srcDigest, l1Key, l2Key [32]byte,
	depExports func() map[string][]byte,
	preParsed *parsedNodeFiles,
	frontSem *prioritySem,
	estBytes int64,
	trace *traceRecorder,
) (*l1Entry, *l2Entry, []diag.Diagnostic, stage12Timings, bool, error) {
	if !cfg.ForceRebuild {
		if l1, ok1 := d.l1Cache.Get(l1Key); ok1 {
			if l2, ok2 := d.l2Cache.Get(l2Key); ok2 {
				return l1, l2, nil, stage12Timings{}, false, nil
			}
		}
	}
	if diskL1, ok1 := loadDiskL1(diskCache, l1Key); ok1 {
		if diskL2, ok2 := loadDiskL2Index(diskCache, l2Key); ok2 {
			l2 := newL2EntryFromDisk(pkgPath, srcDigest, l2Key, diskL2)
			d.l1Cache.Put(l1Key, diskL1, int64(len(diskL1.exportData))+128)
			d.l2Cache.Put(l2Key, l2, 1024)
			return diskL1, l2, nil, stage12Timings{}, false, nil
		}
	}

	compileOnce := func() frontFlightResult {
		if !cfg.ForceRebuild {
			if l1, ok1 := d.l1Cache.Get(l1Key); ok1 {
				if l2, ok2 := d.l2Cache.Get(l2Key); ok2 {
					return frontFlightResult{l1: l1, l2: l2}
				}
			}
		}
		if frontSem != nil {
			release, aerr := frontSem.Acquire(ctx, estBytes)
			if aerr != nil {
				return frontFlightResult{err: aerr}
			}
			defer release()
		}
		lane := trace.acquireLane()
		builtL1, builtL2, pkgDiags, timings, err := d.compileStage12Package(
			ctx, cfg, spec, goTC, diskCache, diskWriter, effectiveOverlay, overlayDigest,
			pkgNode, pkgPath, srcDigest, l2Key, depExports(), preParsed, trace, lane,
		)
		trace.releaseLane(lane)
		if err != nil {
			return frontFlightResult{diags: pkgDiags, err: err}
		}
		pkg := builtL2.pkg
		d.l1Cache.Put(l1Key, builtL1, int64(len(builtL1.exportData))+128)
		d.l2Cache.Put(l2Key, builtL2, estimateGoIRBytes(pkg)+4096)
		enqueueSaveDiskL1L2(diskWriter, diskCache, l1Key, l2Key, builtL1, builtL2, pkg)
		return frontFlightResult{l1: builtL1, l2: builtL2, diags: pkgDiags, timings: timings}
	}

	if cfg.ForceRebuild {
		res := compileOnce()
		return res.l1, res.l2, res.diags, res.timings, res.err == nil, res.err
	}

	key := frontFlightKey{l1: l1Key, l2: l2Key}
	res, shared := d.frontFlight.Do(key, compileOnce)
	// If a sibling leader was cancelled while our own context is still live,
	// retry once under our context.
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
