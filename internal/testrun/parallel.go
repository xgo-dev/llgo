package testrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const maxParallelTestPackages = 4

type testHarnessKey struct {
	goVersion   string
	needReflect bool
	needCover   bool
	needAtomic  bool
}

type testHarnessEntry struct {
	done  chan struct{}
	graph *packages.Graph
	err   error
}

type testHarnessCache struct {
	mu      sync.Mutex
	entries map[testHarnessKey]*testHarnessEntry
}

func newTestHarnessCache() *testHarnessCache {
	return &testHarnessCache{
		entries: make(map[testHarnessKey]*testHarnessEntry, 2),
	}
}

func (c *testHarnessCache) get(
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	effectiveOverlay map[string][]byte,
	virtualDir string,
	goVersion string,
	needReflect bool,
	needCover bool,
	needAtomic bool,
) (*packages.Graph, error) {
	if c == nil {
		return loadTestHarnessGraphWithCover(cfg, spec, goTC, effectiveOverlay, virtualDir, needReflect, needCover, needAtomic)
	}
	key := testHarnessKey{
		goVersion:   goVersion,
		needReflect: needReflect,
		needCover:   needCover,
		needAtomic:  needAtomic,
	}
	c.mu.Lock()
	if ent, ok := c.entries[key]; ok {
		c.mu.Unlock()
		<-ent.done
		return ent.graph, ent.err
	}
	ent := &testHarnessEntry{done: make(chan struct{})}
	c.entries[key] = ent
	c.mu.Unlock()

	ent.graph, ent.err = loadTestHarnessGraphWithCover(cfg, spec, goTC, effectiveOverlay, virtualDir, needReflect, needCover, needAtomic)
	if ent.err != nil {
		c.mu.Lock()
		if c.entries[key] == ent {
			delete(c.entries, key)
		}
		c.mu.Unlock()
	}
	close(ent.done)
	return ent.graph, ent.err
}

func testPackageConcurrency(cfg build.Config, testableCount int) (workers, perPkgJobs int) {
	if testableCount <= 2 || cfg.Jobs == 1 || cfg.Test.FailFast || cfg.DebugTrace != "" ||
		cfg.OutputPath != "" || cfg.Test.CompileOnly || cfg.Test.JSON ||
		cfg.Test.Verbose || cfg.Test.Bench != "" || cfg.Test.List != "" ||
		hasTestProfileFlags(cfg.Test) {
		return 1, cfg.Jobs
	}
	totalJobs := cfg.Jobs
	if totalJobs <= 0 {
		totalJobs = max(runtime.GOMAXPROCS(0), 1)
	}
	workers = min(testableCount-1, min(totalJobs, maxParallelTestPackages))
	if workers <= 1 {
		return 1, cfg.Jobs
	}
	perPkgJobs = max(totalJobs/workers, 1)
	return workers, perPkgJobs
}

type targetSlot struct {
	done bool
	res  *build.TestResult
	out  []byte
	err  error
}

func runTargetsParallel(
	ctx context.Context,
	host Host,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	effectiveOverlay map[string][]byte,
	testsGraph *packages.Graph,
	targets []*testTarget,
	multiPkg bool,
	harness *testHarnessCache,
	covState *testCoverState,
	perPkgProfiles []string,
	workers int,
	perPkgJobs int,
) ([]*build.TestResult, error) {
	slots := make([]targetSlot, len(targets))
	testableIdx := make([]int, 0, len(targets))
	for i, tgt := range targets {
		if tgt.internalNode == nil && tgt.externalNode == nil {
			var line []byte
			if cfg.Test.Stdout != nil {
				line = fmt.Appendf(nil, "?   \t%s\t[no test files]\n", tgt.pkgPath)
			}
			slots[i] = targetSlot{
				done: true,
				res: &build.TestResult{
					PkgPath:     tgt.pkgPath,
					Passed:      true,
					NoTestFiles: true,
				},
				out: line,
			}
			continue
		}
		testableIdx = append(testableIdx, i)
	}

	var (
		mu          sync.Mutex
		nextFlush   int
		firstErrIdx = -1
		firstErr    error
	)

	flushLocked := func() {
		for nextFlush < len(slots) && slots[nextFlush].done {
			s := slots[nextFlush]
			if s.err != nil {
				return
			}
			if cfg.Test.Stdout != nil && len(s.out) > 0 {
				_, _ = cfg.Test.Stdout.Write(s.out)
			}
			nextFlush++
		}
	}

	collectResults := func() []*build.TestResult {
		limit := len(slots)
		if firstErrIdx >= 0 {
			limit = firstErrIdx + 1
		}
		out := make([]*build.TestResult, 0, limit)
		for i := range limit {
			if slots[i].res != nil {
				out = append(out, slots[i].res)
			}
		}
		return out
	}

	// Warm shared stdlib caches with the first testable package before
	// fanning out so workers reuse cached L1/L2/L3 stdlib artifacts.
	warmIdx := testableIdx[0]
	mu.Lock()
	flushLocked()
	mu.Unlock()

	if err := ctx.Err(); err != nil {
		return collectResults(), err
	}
	warmCfg := cfg
	var warmOut bytes.Buffer
	if cfg.Test.Stdout != nil {
		warmCfg.Test.Stdout = &warmOut
	}
	warmRes, warmErr := runSinglePackageTest(ctx, host, warmCfg, spec, goTC, effectiveOverlay, testsGraph, targets[warmIdx], multiPkg, harness, covState, perPkgProfiles[warmIdx])
	mu.Lock()
	slots[warmIdx] = targetSlot{
		done: true,
		res:  warmRes,
		out:  warmOut.Bytes(),
		err:  warmErr,
	}
	if warmErr != nil {
		firstErrIdx = warmIdx
		firstErr = warmErr
	}
	flushLocked()
	if warmErr != nil && cfg.Test.Stdout != nil && len(slots[warmIdx].out) > 0 {
		_, _ = cfg.Test.Stdout.Write(slots[warmIdx].out)
	}
	mu.Unlock()
	if warmErr != nil {
		return collectResults(), warmErr
	}

	remaining := testableIdx[1:]
	pCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var nextWork atomic.Int64
	var wg sync.WaitGroup
	nWorkers := min(workers, len(remaining))
	wg.Add(nWorkers)
	for range nWorkers {
		go func() {
			defer wg.Done()
			for {
				if pCtx.Err() != nil {
					return
				}
				pos := int(nextWork.Add(1) - 1)
				if pos >= len(remaining) {
					return
				}
				idx := remaining[pos]
				pkgCfg := cfg
				pkgCfg.Jobs = perPkgJobs
				var outBuf bytes.Buffer
				if cfg.Test.Stdout != nil {
					pkgCfg.Test.Stdout = &outBuf
				}
				res, err := runSinglePackageTest(pCtx, host, pkgCfg, spec, goTC, effectiveOverlay, testsGraph, targets[idx], multiPkg, harness, covState, perPkgProfiles[idx])
				mu.Lock()
				slots[idx] = targetSlot{
					done: true,
					res:  res,
					out:  outBuf.Bytes(),
					err:  err,
				}
				if err != nil {
					isDerivedCancel := errors.Is(err, context.Canceled) && ctx.Err() == nil
					if firstErr == nil || (!isDerivedCancel && (errors.Is(firstErr, context.Canceled) || idx < firstErrIdx)) {
						firstErrIdx = idx
						firstErr = err
					}
					cancel()
				}
				flushLocked()
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	mu.Lock()
	flushLocked()
	if firstErrIdx >= 0 && cfg.Test.Stdout != nil && len(slots[firstErrIdx].out) > 0 {
		_, _ = cfg.Test.Stdout.Write(slots[firstErrIdx].out)
	}
	mu.Unlock()
	if firstErr != nil {
		return collectResults(), firstErr
	}
	if err := ctx.Err(); err != nil {
		return collectResults(), err
	}
	return collectResults(), nil
}
