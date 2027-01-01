package testrun

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/cover"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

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

// builtTestPackage holds a freshly linked test binary ready for decoupled
// execution on the test-execution worker pool.
type builtTestPackage struct {
	tgt                *testTarget
	binPath            string
	tmpDir             string
	compiledPath       string
	perPkgCoverProfile string
	buildRes           *build.Result
}

func (b *builtTestPackage) cleanup() {
	if b != nil && b.tmpDir != "" {
		_ = os.RemoveAll(b.tmpDir)
		b.tmpDir = ""
	}
}

func buildSinglePackageTest(
	ctx context.Context,
	host Host,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	effectiveOverlay map[string][]byte,
	testsGraph *packages.Graph,
	tgt *testTarget,
	multiPkg bool,
	harness *testHarnessCache,
	covState *testCoverState,
	perPkgCoverProfile string,
) (*builtTestPackage, *build.TestResult, error) {
	dt, err := discoverPackageTests(tgt, effectiveOverlay)
	if err != nil {
		return nil, nil, fmt.Errorf("dag: inspect tests for %s: %w", tgt.pkgPath, err)
	}

	needCover := covState != nil && covState.enabled
	needAtomic := needCover && covState.mode == cover.ModeAtomic
	virtualDir := filepath.Join(tgt.dir, testMainVirtualDirName)
	harnessGraph, err := harness.get(cfg, spec, goTC, effectiveOverlay, virtualDir, tgt.goVersion, dt.TestMain != nil, needCover, needAtomic)
	if err != nil {
		return nil, nil, fmt.Errorf("dag: load test harness for %s: %w", tgt.pkgPath, err)
	}
	testGraph, err := assembleTestGraph(tgt, testsGraph, harnessGraph, dt, virtualDir, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("dag: assemble test graph for %s: %w", tgt.pkgPath, err)
	}

	var covInfo *testMainCoverInfo
	if needCover {
		covInfo, err = instrumentTestGraph(testGraph, tgt, testsGraph, dt, effectiveOverlay, covState)
		if err != nil {
			return nil, nil, fmt.Errorf("dag: instrument coverage for %s: %w", tgt.pkgPath, err)
		}
	}
	testMode := build.ModeExe
	if cfg.Test.CompileOnly && isLibraryTestBuildMode(cfg.Mode) {
		testMode = cfg.Mode
	}
	testMainSrc, err := generateTestMainSourceWithOptions(dt, covInfo, testMode)
	if err != nil {
		return nil, nil, fmt.Errorf("dag: generate testmain for %s: %w", tgt.pkgPath, err)
	}
	testMainPath := filepath.Join(virtualDir, "_testmain.go")
	testGraph.Roots[0].SourceOverlay[testMainPath] = slices.Clone(testMainSrc)
	if err := checkTestGraphAcyclic(testGraph); err != nil {
		return nil, nil, fmt.Errorf("dag: assemble test graph for %s: %w", tgt.pkgPath, err)
	}

	outPath, tmpDir, keepBin, err := resolveTestOutputPath(cfg, tgt, spec, multiPkg)
	if err != nil {
		return nil, nil, err
	}
	keepTmp := false
	defer func() {
		if !keepTmp && tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	buildCfg := cfg
	buildCfg.Mode = testMode
	buildCfg.OutputPath = outPath
	buildCfg.LDFlags = withTestBinaryLDFlags(cfg.LDFlags)
	cmdPkgs := slices.Clone(cfg.CmdLinePkgs)
	addCmdPkg := func(p string) {
		if p != "" && !slices.Contains(cmdPkgs, p) {
			cmdPkgs = append(cmdPkgs, p)
		}
	}
	addCmdPkg(tgt.pkgPath)
	if tgt.internalNode != nil {
		addCmdPkg(tgt.internalNode.PkgPath)
	}
	if tgt.externalNode != nil {
		addCmdPkg(tgt.externalNode.PkgPath)
	}
	if len(testGraph.Roots) > 0 && testGraph.Roots[0] != nil {
		addCmdPkg(testGraph.Roots[0].PkgPath)
	}
	buildCfg.CmdLinePkgs = cmdPkgs
	if needCover {
		buildCfg.Cover = true
		buildCfg.CoverMode = string(covState.mode)
	}
	buildRes, buildErr := host.BuildWithGraph(traceBuildContext(ctx, tgt.pkgPath), buildCfg, testGraph)
	if buildErr != nil {
		emitBuildFailedOutput(cfg.Test.Stdout, tgt.pkgPath, buildErr, cfg.Test.JSON)
		return nil, &build.TestResult{
			PkgPath: tgt.pkgPath,
			Passed:  false,
		}, fmt.Errorf("dag: build test %s: %w", tgt.pkgPath, buildErr)
	}
	if cfg.Test.OnCompiled != nil {
		if err := cfg.Test.OnCompiled(tgt.pkgPath, buildRes.OutputPath); err != nil {
			return nil, &build.TestResult{
				PkgPath: tgt.pkgPath,
				Passed:  false,
			}, err
		}
	}

	compiledPath := ""
	if keepBin {
		compiledPath = buildRes.OutputPath
	}
	if cfg.Test.CompileOnly {
		return nil, &build.TestResult{
			PkgPath:     tgt.pkgPath,
			Passed:      true,
			Compiled:    compiledPath,
			Diagnostics: buildRes.Diagnostics,
		}, nil
	}

	keepTmp = true
	return &builtTestPackage{
		tgt:                tgt,
		binPath:            buildRes.OutputPath,
		tmpDir:             tmpDir,
		compiledPath:       compiledPath,
		perPkgCoverProfile: perPkgCoverProfile,
		buildRes:           buildRes,
	}, nil, nil
}

func execBuiltPackageTest(ctx context.Context, host Host, cfg build.Config, built *builtTestPackage) (*build.TestResult, error) {
	defer built.cleanup()

	releaseExec, err := acquireTestExecSlot(ctx, host)
	if err != nil {
		return nil, err
	}
	defer releaseExec()

	execTestOpts := cfg.Test
	execTestOpts.CoverProfile = built.perPkgCoverProfile
	binArgs := buildTestBinaryArgsForDir(execTestOpts, cfg.Dir)
	finishExec := startTraceExec(ctx, built.tgt.pkgPath)
	outBytes, dur, passed, execErr := runTestBinaryWithOutput(ctx, cfg, built.tgt, built.binPath, binArgs)
	finishExec(passed, execErr)
	res := &build.TestResult{
		PkgPath:  built.tgt.pkgPath,
		Passed:   passed,
		Compiled: built.compiledPath,
		Duration: dur,
		Output:   outBytes,
	}
	if built.buildRes != nil {
		res.Diagnostics = built.buildRes.Diagnostics
	}
	return res, execErr
}

const testBuildSessionBudgetBytes int64 = 32 << 20

func testPackageConcurrency(host Host, cfg build.Config, testableCount int) (workers, perPkgJobs, totalJobs int) {
	totalJobs = cfg.Jobs
	if totalJobs <= 0 {
		totalJobs = max(runtime.GOMAXPROCS(0), 1)
	}
	if testableCount <= 1 || cfg.Jobs == 1 || cfg.Test.FailFast ||
		cfg.OutputPath != "" || cfg.Test.CompileOnly || cfg.Test.JSON ||
		cfg.Test.Verbose || cfg.Test.Bench != "" || cfg.Test.List != "" ||
		hasTestProfileFlags(cfg.Test) {
		return 1, cfg.Jobs, totalJobs
	}
	workers = min(testableCount, totalJobs)
	if bh, ok := host.(BudgetHost); ok {
		if budgetBytes := bh.WorkBudgetBytes(); budgetBytes > 0 {
			budgetCap := max(int(budgetBytes/testBuildSessionBudgetBytes), 1)
			workers = min(workers, budgetCap)
		}
	}
	if workers <= 1 {
		return 1, cfg.Jobs, totalJobs
	}
	if _, sharedPool := host.(PoolHost); sharedPool {
		// With a shared Driver concurrency pool, every package build keeps the
		// full totalJobs budget so any remaining tail package immediately uses
		// 100% of available cores without oversubscribing when many packages run.
		return workers, totalJobs, totalJobs
	}
	perPkgJobs = max(totalJobs/workers, 1)
	return workers, perPkgJobs, totalJobs
}

// estimateTestTargetWeight scores each test target by transitive package and
// source file counts so heavy test packages start first (LPT dispatch) while
// stdout and results still flush in original CLI order.
func estimateTestTargetWeight(tgt *testTarget, g *packages.Graph) int {
	if tgt == nil || g == nil {
		return 0
	}
	seen := make(map[string]struct{}, 32)
	var stack []string
	if tgt.internalNode != nil {
		stack = append(stack, tgt.internalNode.ID)
	}
	if tgt.externalNode != nil {
		stack = append(stack, tgt.externalNode.ID)
	}
	weight := 0
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		n := g.Node(id)
		if n == nil {
			continue
		}
		weight += len(n.GoFiles)*4 + len(n.AsmFiles)*16 + len(n.NativeFiles)*8 + 1
		stack = append(stack, n.Imports...)
	}
	return weight
}

func orderTestableIndicesLPT(testableIdx []int, targets []*testTarget, testsGraph *packages.Graph) []int {
	if len(testableIdx) <= 1 {
		return testableIdx
	}
	type weightedIdx struct {
		idx    int
		weight int
	}
	items := make([]weightedIdx, len(testableIdx))
	for i, idx := range testableIdx {
		items[i] = weightedIdx{
			idx:    idx,
			weight: estimateTestTargetWeight(targets[idx], testsGraph),
		}
	}
	slices.SortStableFunc(items, func(a, b weightedIdx) int {
		if a.weight != b.weight {
			return cmp.Compare(b.weight, a.weight)
		}
		return cmp.Compare(a.idx, b.idx)
	})
	out := make([]int, len(items))
	for i, it := range items {
		out[i] = it.idx
	}
	return out
}

type targetSlot struct {
	done bool
	res  *build.TestResult
	out  []byte
	err  error
}

type readyExecJob struct {
	idx    int
	built  *builtTestPackage
	outBuf *bytes.Buffer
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
	totalJobs int,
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

	mu.Lock()
	flushLocked()
	mu.Unlock()
	if err := ctx.Err(); err != nil {
		return collectResults(), err
	}

	pCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	poolCtx := attachConcurrencyPool(pCtx, host, totalJobs)

	recordResult := func(idx int, res *build.TestResult, out []byte, err error) {
		mu.Lock()
		slots[idx] = targetSlot{
			done: true,
			res:  res,
			out:  out,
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

	// Decouple test compilation+linking from binary execution: build workers
	// push linked test binaries into execCh and immediately pick up the next
	// package while a dedicated bounded exec pool runs test binaries in parallel.
	workOrder := orderTestableIndicesLPT(testableIdx, targets, testsGraph)
	execCh := make(chan readyExecJob, len(workOrder))
	nExecWorkers := min(len(workOrder), max(totalJobs, 1))
	var execWG sync.WaitGroup
	execWG.Add(nExecWorkers)
	for range nExecWorkers {
		go func() {
			defer execWG.Done()
			for job := range execCh {
				if pCtx.Err() != nil {
					job.built.cleanup()
					recordResult(job.idx, nil, nil, pCtx.Err())
					continue
				}
				execCfg := cfg
				if cfg.Test.Stdout != nil {
					execCfg.Test.Stdout = job.outBuf
				}
				res, err := execBuiltPackageTest(poolCtx, host, execCfg, job.built)
				recordResult(job.idx, res, job.outBuf.Bytes(), err)
			}
		}()
	}

	var nextWork atomic.Int64
	var buildWG sync.WaitGroup
	nBuildWorkers := min(workers, len(workOrder))
	buildWG.Add(nBuildWorkers)
	for range nBuildWorkers {
		go func() {
			defer buildWG.Done()
			for {
				if pCtx.Err() != nil {
					return
				}
				pos := int(nextWork.Add(1) - 1)
				if pos >= len(workOrder) {
					return
				}
				idx := workOrder[pos]
				pkgCfg := cfg
				pkgCfg.Jobs = perPkgJobs
				outBuf := &bytes.Buffer{}
				if cfg.Test.Stdout != nil {
					pkgCfg.Test.Stdout = outBuf
				}
				pkgCtx := attachPkgAffinity(poolCtx, host, pos+1)
				built, res, err := buildSinglePackageTest(
					pkgCtx, host, pkgCfg, spec, goTC, effectiveOverlay, testsGraph,
					targets[idx], multiPkg, harness, covState, perPkgProfiles[idx],
				)
				if err != nil || built == nil {
					recordResult(idx, res, outBuf.Bytes(), err)
					continue
				}
				execCh <- readyExecJob{
					idx:    idx,
					built:  built,
					outBuf: outBuf,
				}
			}
		}()
	}
	buildWG.Wait()
	close(execCh)
	execWG.Wait()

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
