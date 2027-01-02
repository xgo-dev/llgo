package dag

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/testrun"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// DriverConfig configures an in-process compiler Driver.
// Concrete backend implementations (e.g. internal/backend/llvm) are injected
// through Backend so internal/dag stays cleanly decoupled from LLVM/CGo.
type DriverConfig struct {
	ActionTrace     *ActionTrace
	Compiler        compiler.Compiler // nil selects direct calls. The driver owns Close.
	Backend         backend.Backend
	CacheDir        string
	Memory          MemoryBudget
	GoToolchain     *toolchain.GoToolchain
	NativeToolchain *toolchain.NativeToolchain
	ClangPath       string
	VerifyCache     bool
	ReadOnlyLayers  []string
	RemoteCache     RemoteBackend
	RemoteReadOnly  bool
	ShardOptions    lir.ShardOptions
}

// StageDurations records wall-clock durations for each pipeline phase.
type StageDurations struct {
	Load           time.Duration
	Specialize     time.Duration
	CGo            time.Duration
	ParseTypecheck time.Duration
	GoIR           time.Duration
	IPA            time.Duration
	MidEnd         time.Duration
	Lower          time.Duration
	Plan9Asm       time.Duration
	LLVM           time.Duration
	Link           time.Duration
	Total          time.Duration

	// GoIR materialization, action setup and IPC outside midend and lowering.
	CodegenOverhead time.Duration
}

// BuildMetrics exposes cache-hit and stage-timing observability for a build.
type BuildMetrics struct {
	CompilerStats            *compiler.ExecStats
	PlanCacheHit             bool
	DepSummariesDecoded      int
	PackagesLoaded           int
	PackagesCompiledStage2   int
	SpecializeRewrites       int
	SpecializePackagesPruned int
	CGUsRebuilt              int
	CGUsCacheHit             int
	SysrootHits              int64
	RemoteHits               int64
	RemotePuts               int64
	RemoteErrors             int64
	Relinked                 bool
	StageDurations           StageDurations
	ArtifactSizeBytes        int64
}

// PackageArtifact holds intermediate Stage 6/7 outputs returned by InspectPackages.
type PackageArtifact struct {
	PkgPath string
	Facts   *ipa.ProgramFacts
	CGU     *lir.CGU
	IR      string
	Object  []byte
	Bitcode []byte
}

// Driver orchestrates the full LLGo compiler pipeline with
// StatIndex, L1/L2 in-memory caches, Stage 3 PlanCache, L3/L4 DiskCache,
// ArtifactFlight single-flight deduplication, and bounded DAG scheduling.
type Driver struct {
	compiler         compiler.Compiler
	externalCompiler [32]byte
	backend          backend.Backend
	memory           MemoryBudget
	workBudget       *workBudgetCoordinator
	diskCache        *DiskCache
	statIndex        *StatIndex
	l1Cache          *ByteCache[[32]byte, *l1Entry]
	l2Cache          *ByteCache[[32]byte, *l2Entry]
	planCache        *ipa.PlanCache
	objFlight        ArtifactFlight
	frontFlight      frontFlight
	pkgFlight        sharedFlight[pkgCodegenFlightKey, pkgCodegenFlightResult]
	asmFlight        sharedFlight[asmCodegenFlightKey, asmCodegenFlightResult]
	clangPath        string
	shardOpts        lir.ShardOptions

	tcMu           sync.Mutex
	goTC           *toolchain.GoToolchain
	nativeByID     map[string]*toolchain.NativeToolchain
	nativeInFlight map[string]*nativeTCFlight
	defaultTgt     *target.Spec

	overlayMu   sync.Mutex
	overlayMaps map[string]cachedOverlay

	gorootImpMu sync.Mutex
	gorootImps  map[string]*gorootSourceImporter

	closeMu     sync.Mutex
	trimmedDirs map[string]bool
	pending     sync.WaitGroup
	evalCache   sync.Map

	metricsMu   sync.Mutex
	lastMetrics *BuildMetrics

	parseHook atomic.Pointer[func(string)]
	closed    atomic.Bool
}

func (d *Driver) compilerAPI() compiler.Compiler {
	if d.compiler != nil {
		return d.compiler
	}
	return &compiler.Local{Backend: d.backend}
}

func (d *Driver) isExecCompiler() bool {
	switch c := d.compiler.(type) {
	case *compiler.Exec:
		return true
	case *recordingCompiler:
		_, ok := c.Compiler.(*compiler.Exec)
		return ok
	default:
		return false
	}
}

var _ build.Driver = (*Driver)(nil)

// NewDriver initializes a reusable warm compiler Driver and schedules a
// non-blocking DiskCache.Trim check for its cache directory.
func NewDriver(cfg DriverConfig) (*Driver, error) {
	if cfg.Backend == nil {
		return nil, errors.New("dag: DriverConfig.Backend is required")
	}

	mem := cfg.Memory
	if mem.WorkBytes <= 0 {
		mem.WorkBytes = DefaultWorkBytes
	}
	if mem.PackageCacheBytes == 0 {
		mem.PackageCacheBytes = DefaultPackageCacheBytes
	}
	if mem.PlanCacheBytes == 0 {
		mem.PlanCacheBytes = DefaultPlanCacheBytes
	}
	var l1Budget, l2Budget int64
	if mem.PackageCacheBytes > 0 {
		l1Budget = max(mem.PackageCacheBytes/2, 1)
		l2Budget = mem.PackageCacheBytes
	}
	var planBudget int64
	if mem.PlanCacheBytes > 0 {
		planBudget = mem.PlanCacheBytes
	}

	cacheDir := strings.TrimSpace(cfg.CacheDir)
	if cacheDir == "" {
		var err error
		cacheDir, err = DefaultCacheDir()
		if err != nil {
			return nil, err
		}
	}
	var external [32]byte
	if cfg.Compiler == nil {
		cfg.Compiler = &compiler.Local{Backend: cfg.Backend}
	} else if cc, ok := cfg.Compiler.(*compiler.Exec); ok {
		var err error
		external, err = externalCompilerID(cc.Path)
		if err != nil {
			return nil, fmt.Errorf("dag: identify compiler: %w", err)
		}
	}
	dc, err := OpenDiskCache(cacheDir, DiskCacheOptions{
		Verify:         cfg.VerifyCache,
		ReadOnlyLayers: cfg.ReadOnlyLayers,
		Remote:         cfg.RemoteCache,
		RemoteReadOnly: cfg.RemoteReadOnly,
	})
	if err != nil {
		return nil, err
	}

	d := &Driver{
		compiler:         cfg.Compiler,
		externalCompiler: external,
		backend:          cfg.Backend,
		memory:           mem,
		workBudget:       driverWorkBudget(mem.WorkBytes),
		diskCache:        dc,
		statIndex:        NewStatIndex(DefaultStatTickMargin, nil),
		l1Cache:          NewByteCache[[32]byte, *l1Entry](l1Budget),
		l2Cache:          NewByteCache[[32]byte, *l2Entry](l2Budget),
		planCache:        ipa.NewPlanCache(planBudget),
		clangPath:        strings.TrimSpace(cfg.ClangPath),
		shardOpts:        cfg.ShardOptions,
		goTC:             cfg.GoToolchain,
		nativeByID:       make(map[string]*toolchain.NativeToolchain),
		overlayMaps:      make(map[string]cachedOverlay),
		gorootImps:       make(map[string]*gorootSourceImporter),
		trimmedDirs:      make(map[string]bool),
	}
	if cfg.ActionTrace != nil {
		d.compiler = &recordingCompiler{Compiler: d.compilerAPI(), trace: *cfg.ActionTrace, backend: d.backend}
	}
	if cfg.NativeToolchain != nil {
		d.nativeByID["default"] = cfg.NativeToolchain
	}
	_ = d.statIndex.LoadFile(filepath.Join(dc.Dir(), "statindex.bin"))
	warmCompilerDigest(d.statIndex)
	d.scheduleTrim(dc)
	return d, nil
}

// beginBackgroundWork prevents a new Add from racing with Close's Wait.
// Every successful call must be paired with pending.Done.
func (d *Driver) beginBackgroundWork() bool {
	d.closeMu.Lock()
	defer d.closeMu.Unlock()
	if d.closed.Load() {
		return false
	}
	d.pending.Add(1)
	return true
}

func (d *Driver) scheduleTrim(dc *DiskCache) {
	if d == nil || dc == nil {
		return
	}
	dir := dc.Dir()
	d.closeMu.Lock()
	if d.closed.Load() || d.trimmedDirs[dir] {
		d.closeMu.Unlock()
		return
	}
	d.trimmedDirs[dir] = true
	d.closeMu.Unlock()

	if raw, err := os.ReadFile(filepath.Join(dir, "trim.txt")); err == nil {
		if sec, perr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); perr == nil {
			age := time.Since(time.Unix(sec, 0))
			if age < DefaultTrimInterval && age > -DefaultMtimeInterval {
				return
			}
		}
		if !d.beginBackgroundWork() {
			return
		}
		go func() {
			defer d.pending.Done()
			_, _ = dc.Trim()
		}()
		return
	}
	if !d.beginBackgroundWork() {
		return
	}
	defer d.pending.Done()
	_, _ = dc.Trim()
}

// Build implements build.Driver.
func (d *Driver) Build(ctx context.Context, cfg build.Config, patterns ...string) (*build.Result, error) {
	res, _, err := d.BuildWithMetrics(ctx, cfg, patterns...)
	return res, err
}

// Test implements build.Driver.
func (d *Driver) Test(ctx context.Context, cfg build.Config, patterns ...string) ([]*build.TestResult, error) {
	if d == nil || d.closed.Load() {
		return nil, errors.New("dag: driver is nil or closed")
	}
	return testrun.Run(ctx, &testRunHost{d: d}, cfg, patterns...)
}

// Close waits for disk cache trims and subprocess emission cleanup before
// closing the compiler and backend.
func (d *Driver) Close() error {
	if d == nil {
		return nil
	}
	d.closeMu.Lock()
	alreadyClosed := d.closed.Swap(true)
	d.closeMu.Unlock()
	if alreadyClosed {
		return nil
	}
	d.pending.Wait()
	if d.diskCache != nil {
		_ = d.diskCache.Close()
	}
	err := d.compilerAPI().Close()
	if d.backend != nil {
		return errors.Join(err, d.backend.Close())
	}
	return err
}

func (d *Driver) newSessionScheduler(jobs int) *Scheduler {
	if jobs <= 0 {
		jobs = max(runtime.GOMAXPROCS(0), 1)
	}
	return newSchedulerWithCoordinator(d.memory, jobs, d.workBudget)
}

// BuildWithMetrics runs all 7 stages on a single bounded session Scheduler and
// returns both the build Result and cache/timing metrics.
func (d *Driver) BuildWithMetrics(
	ctx context.Context,
	cfg build.Config,
	patterns ...string,
) (*build.Result, *BuildMetrics, error) {
	return d.buildWithGraph(ctx, cfg, nil, patterns...)
}

func (d *Driver) buildWithGraph(
	ctx context.Context,
	cfg build.Config,
	preloaded *packages.Graph,
	patterns ...string,
) (*build.Result, *BuildMetrics, error) {
	return d.buildWithGraphAndDiag(ctx, cfg, preloaded, nil, patterns...)
}

func (d *Driver) buildWithGraphAndDiag(
	ctx context.Context,
	cfg build.Config,
	preloaded *packages.Graph,
	diagReq *buildDiagRequest,
	patterns ...string,
) (*build.Result, *BuildMetrics, error) {
	if d == nil || d.closed.Load() {
		return nil, nil, errors.New("dag: driver is nil or closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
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
	d.scheduleTrim(diskCache)

	diskWriter := newAsyncDiskWriter(defaultAsyncDiskWorkers, defaultAsyncDiskQueueCap)
	defer diskWriter.Close()
	statIndexPath := filepath.Join(diskCache.Dir(), "statindex.bin")

	pool := d.resolveWorkerPool(ctx, cfg.Jobs)
	ctx = withBuildWorkerPool(ctx, pool)
	ctx, closeSpill := d.withSessionGoIRSpill(ctx, diskCache)
	defer closeSpill()
	sched := d.newSessionScheduler(pool.maxWorkers)
	nativeProbe := d.startNativeToolchainProbe(cfg, diskCache.Dir())
	sharedTrace, testPkg := traceFromContext(ctx)
	trace := sharedTrace
	if trace == nil {
		trace = newTraceRecorderWithLanes(cfg.DebugTrace != "", sched.maxWorkers)
	}
	prepared, err := d.prepareFrontendAndIPAWithGraph(ctx, cfg, patterns, preloaded, diskCache, diskWriter, sched, metrics, trace)
	if err != nil {
		return nil, metrics, err
	}
	if prepared.factsEncoding != nil {
		defer prepared.factsEncoding.Close()
	}
	diskWriter.Go(func() { _ = d.statIndex.SaveFile(statIndexPath) })
	cfg.OptLevel = prepared.optLevel
	if err := build.ValidatePCLNConfig(prepared.spec, cfg.Mode, cfg.PCLNMode, cfg.PCLNLoad, cfg.LTO, false); err != nil {
		return nil, metrics, err
	}
	if err := build.ValidateDebugArtifactConfig(prepared.spec, cfg.Mode, cfg.DebugArtifact, prepared.ldSpec, false); err != nil {
		return nil, metrics, err
	}
	effDbg := effectiveBuildDebugInfo(prepared.spec, cfg, prepared.ldSpec, false)

	gcProf, gcName := prepared.rtCap.GCProfile, prepared.rtCap.GCName
	coroMode := coroModeFromCapability(prepared.rtCap)
	ltoEnabled, err := parseLTOMode(cfg.LTO)
	if err != nil {
		return nil, metrics, err
	}
	if earlyCRT, cerr := toLinkerCRTMode(cfg.CRTMode); cerr == nil && earlyCRT == linker.CRTNone {
		var earlyFW, earlyLibs, earlyExtra []string
		for _, pkgPath := range prepared.reachableOrder {
			if node := prepared.nodeByPkg[pkgPath]; node != nil {
				earlyFW = appendUniqueStrings(earlyFW, node.DarwinFramework...)
			}
			if l2 := prepared.l2ByPkg[pkgPath]; l2 != nil && l2.cgoMeta != nil {
				earlyFW = appendUniqueStrings(earlyFW, l2.cgoMeta.darwinFrameworks...)
				fw, _, ldLibs, ldExtra := splitCgoLDFlags(l2.cgoMeta.ldFlags)
				earlyFW = appendUniqueStrings(earlyFW, fw...)
				earlyLibs = appendUniqueStrings(earlyLibs, ldLibs...)
				earlyExtra = appendUniqueStrings(earlyExtra, ldExtra...)
			}
		}
		allEarlyFlags := make([]string, 0, len(prepared.ldSpec.DirectExtra)+len(earlyExtra)+len(prepared.ldSpec.ExtLDFlags))
		allEarlyFlags = append(allEarlyFlags, prepared.ldSpec.DirectExtra...)
		allEarlyFlags = append(allEarlyFlags, earlyExtra...)
		allEarlyFlags = append(allEarlyFlags, prepared.ldSpec.ExtLDFlags...)
		if detectCInterop(prepared, earlyFW, earlyLibs, allEarlyFlags) {
			return nil, metrics, fmt.Errorf(
				"dag: CRTNone cannot be combined with CGo or external C libraries/objects requiring libc (mode=%d); use CRTSystem or CRTHostOwned",
				cfg.Mode,
			)
		}
	}
	disableShrinkWrap := shouldDisableShrinkWrap(prepared)
	ltoEnabled = effectiveLTOForShrinkWrap(cfg, ltoEnabled, disableShrinkWrap)
	baseCodegenCfg := computeCodegenConfigDigestWithPGO(prepared.spec, cfg, gcName, coroMode, prepared.pgoDigest, prepared.disableDStack)
	baseCodegenCfg = mixCodegenFaultOpts(baseCodegenCfg, disableShrinkWrap, shouldEnableAsyncUnwind(prepared))
	// Synthetic runtime and entry objects bypass the source and IPA caches.
	baseCodegenCfg = d.compilerKey(baseCodegenCfg)
	backendOpts := makeBackendOptions(prepared.spec, cfg, ltoEnabled, false, true)
	applyPreparedFaultBackendOpts(&backendOpts, prepared)

	// Share the unified CPU concurrency pool across package codegen, runtime unit, and link.
	rtCh, deferredRuntimeUnit := d.startBuildRuntimeCoordination(ctx, diskCache, prepared, cfg, gcProf, coroMode, baseCodegenCfg, backendOpts, sched.maxWorkers, pool.cpuSem, trace)
	pkgRefs, err := d.compileReachableCGUs(ctx, cfg, prepared, diskCache, sched, pool.cpuSem, gcProf, coroMode, baseCodegenCfg, backendOpts, metrics, trace)
	var rtRes synthRuntimeResult
	if rtCh != nil {
		rtRes = <-rtCh
	}
	earlyRTRes, earlyRTOK := prepared.earlyRT.await()
	if err != nil {
		return nil, metrics, err
	}
	if rtRes.err != nil {
		return nil, metrics, rtRes.err
	}
	releaseAllL2Pkgs(prepared)
	closeSpill()

	// Stage 7 Link: pure-Go runtime unit + synthesized LIR entry main (or
	// llgo.entry.cinit for host-owned/library builds) + L4 LinkKey cache.
	linkPrepStart := time.Now()
	outPath, err := resolveOutputPath(cfg, prepared.spec, prepared.entryNode)
	if err != nil {
		return nil, metrics, err
	}
	nativeTC, err := nativeProbe.resolve(d, cfg, prepared.spec, diskCache.Dir())
	if err != nil {
		return nil, metrics, err
	}
	libc, err := resolveBaremetalLibc(prepared.spec, cfg, nativeTC)
	if err != nil {
		return nil, metrics, err
	}

	artifactKind := linker.InputObject
	if ltoEnabled {
		artifactKind = linker.InputBitcode
	}

	inputs := make([]linker.Input, 0, len(prepared.reachableOrder)*2+2)
	inputDigests := make([][32]byte, 0, len(prepared.reachableOrder)*2+2)
	var pclnRefs []ArtifactRef
	var (
		cgoFrameworks  []string
		cgoLibDirs     []string
		cgoLibs        []string
		cgoExtraFlags  []string
		hasNativeOrCgo bool
	)
	for _, pkgPath := range prepared.reachableOrder {
		for _, ref := range pkgRefs[pkgPath] {
			inputs = append(inputs, linker.Input{Path: ref.Path, Kind: artifactKind})
			inputDigests = append(inputDigests, ref.Digest)
			if ref.PCLNPath != "" {
				pclnRefs = append(pclnRefs, ref)
			}
		}
		if node := prepared.nodeByPkg[pkgPath]; node != nil {
			cgoFrameworks = appendUniqueStrings(cgoFrameworks, node.DarwinFramework...)
		}
		l2 := prepared.l2ByPkg[pkgPath]
		var cm *cgoPkgMeta
		if l2 != nil && l2.cgoMeta != nil {
			hasNativeOrCgo = true
			cm = l2.cgoMeta
			cgoFrameworks = appendUniqueStrings(cgoFrameworks, cm.darwinFrameworks...)
			fw, ldDirs, ldLibs, ldExtra := splitCgoLDFlags(cm.ldFlags)
			cgoFrameworks = appendUniqueStrings(cgoFrameworks, fw...)
			cgoLibDirs = appendUniqueStrings(cgoLibDirs, ldDirs...)
			cgoLibs = append(cgoLibs, ldLibs...)
			cgoExtraFlags = append(cgoExtraFlags, ldExtra...)
			if cerr := d.appendCgoPreambleInputs(ctx, diskCache, prepared.spec, nativeTC, pkgPath, cm, cfg.TrimPath, disableShrinkWrap, shouldForceNativeNoLTO(ltoEnabled, disableShrinkWrap), &inputs, &inputDigests); cerr != nil {
				return nil, metrics, cerr
			}
		}
		if node := prepared.nodeByPkg[pkgPath]; node != nil && len(node.NativeFiles) > 0 {
			hasNativeOrCgo = true
			natRefs, nerr := d.getOrBuildSiblingNativeObjects(ctx, diskCache, prepared.spec, nativeTC, node, cm, prepared.effectiveOverlay, effDbg, cfg.TrimPath, disableShrinkWrap, shouldForceNativeNoLTO(ltoEnabled, disableShrinkWrap), libc.CFlags)
			if nerr != nil {
				return nil, metrics, nerr
			}
			for _, ref := range natRefs {
				inputs = append(inputs, linker.Input{Path: ref.Path, Kind: linker.InputObject})
				inputDigests = append(inputDigests, ref.Digest)
			}
		}
	}

	synthRuntimeHasInit := false
	if rtCh != nil {
		synthRuntimeHasInit = rtRes.hasInit
		for _, ref := range rtRes.refs {
			inputs = append(inputs, linker.Input{Path: ref.Path, Kind: artifactKind})
			inputDigests = append(inputDigests, ref.Digest)
			if ref.PCLNPath != "" {
				pclnRefs = append(pclnRefs, ref)
			}
		}
	}

	extraLinkFlags := make([]string, 0, len(prepared.ldSpec.DirectExtra)+len(cgoExtraFlags))
	extraLinkFlags = append(extraLinkFlags, prepared.ldSpec.DirectExtra...)
	extraLinkFlags = append(extraLinkFlags, cgoExtraFlags...)

	linkerCRT, err := toLinkerCRTMode(cfg.CRTMode)
	if err != nil {
		return nil, metrics, err
	}
	linkerWinCRT, err := toLinkerWindowsCRT(cfg.WindowsCRT)
	if err != nil {
		return nil, metrics, err
	}
	crtProbeCfg := linker.Config{
		Target:     prepared.spec,
		Tools:      nativeTC,
		BuildMode:  toLinkerBuildMode(cfg.Mode),
		CRTMode:    linkerCRT,
		WindowsCRT: linkerWinCRT,
		Libs:       cgoLibs,
		ExtraFlags: extraLinkFlags,
		ExtLD:      prepared.ldSpec.ExtLD,
		ExtLDFlags: prepared.ldSpec.ExtLDFlags,
	}
	effectiveCRT, err := linker.ResolveCRTMode(crtProbeCfg)
	if err != nil {
		return nil, metrics, err
	}
	if effectiveCRT == linker.CRTNone {
		// The target opted out of the C runtime (freestanding tag, -nostdlib
		// in target LDFlags, libc "none"): do not drag libc archives back in.
		libc.LDFlags = nil
	}
	allExtraLinkFlags := append(extraLinkFlags[:len(extraLinkFlags):len(extraLinkFlags)], prepared.ldSpec.ExtLDFlags...)
	hasCInterop := detectCInterop(prepared, cgoFrameworks, cgoLibs, allExtraLinkFlags)
	if effectiveCRT == linker.CRTNone && hasCInterop {
		return nil, metrics, fmt.Errorf(
			"dag: CRTNone cannot be combined with CGo or external C libraries/objects requiring libc (mode=%d); use CRTSystem or CRTHostOwned",
			cfg.Mode,
		)
	}
	noDefaultLibs := prepared.spec.IsBareMetal() && effectiveCRT == linker.CRTNone
	emitMain, err := linker.ShouldEmitMain(crtProbeCfg)
	if err != nil {
		return nil, metrics, err
	}

	prebuiltEntryRef, prebuiltEntryOK, derr := d.appendDeferredRuntimeInputs(
		ctx, diskCache, diskWriter, prepared, cfg, gcProf, coroMode, deferredRuntimeUnit, emitMain,
		hasNativeOrCgo || len(cgoFrameworks) > 0 || len(cgoLibs) > 0, earlyRTRes, earlyRTOK,
		baseCodegenCfg, backendOpts, sched.maxWorkers, pool.cpuSem, artifactKind, &synthRuntimeHasInit,
		&inputs, &inputDigests, &pclnRefs, trace,
	)
	if derr != nil {
		return nil, metrics, derr
	}

	if !emitMain {
		initSyms := collectInitSyms(prepared, gcProf, synthRuntimeHasInit)
		libInitRef, err := d.getOrBuildLibraryInit(ctx,
			diskCache, prepared.spec, cfg.Mode, initSyms, baseCodegenCfg, backendOpts,
		)
		if err != nil {
			return nil, metrics, err
		}
		inputs = append(inputs, linker.Input{Path: libInitRef.Path, Kind: artifactKind})
		inputDigests = append(inputDigests, libInitRef.Digest)
	} else {
		hasNativeOrCgo = hasNativeOrCgo || len(cgoFrameworks) > 0 || len(cgoLibs) > 0
		if !deferredRuntimeUnit {
			diskWriter.Flush()
		}
		if err := d.appendExeEntryAndTargetObjects(ctx, diskCache, prepared, nativeTC, cfg, gcProf, effDbg, synthRuntimeHasInit, hasNativeOrCgo, prebuiltEntryRef, prebuiltEntryOK, baseCodegenCfg, backendOpts, artifactKind, libc.CFlags, &inputs, &inputDigests, &pclnRefs); err != nil {
			return nil, metrics, err
		}
	}

	ltoCacheDir := ""
	if ltoEnabled {
		ltoCacheDir = filepath.Join(diskCache.Dir(), "lto")
	}

	if !hasBuildIDFlag(prepared.ldSpec.ExtLDFlags) {
		extraLinkFlags = ensureLinuxExternalBuildIDFlag(prepared.spec, cfg.PCLNMode, extraLinkFlags)
	}
	// The libc/rtlib archive flags stay out of the CRT probe above: the
	// export's -nostdlib would make ResolveCRTMode report CRTNone for a
	// target that does link against newlib. They still belong on the final
	// link line (after the objects) so crt0, libc and compiler-rt resolve.
	linkExtraFlags := extraLinkFlags
	if len(libc.LDFlags) > 0 {
		linkExtraFlags = append(append([]string{}, extraLinkFlags...), libc.LDFlags...)
	}

	wasmDeferStrip := prepared.spec.IsWasm() && cfg.PCLNMode == build.PCLNExternal
	linkCfg := linker.Config{
		Target:            prepared.spec,
		Tools:             nativeTC,
		Output:            outPath,
		WorkDir:           cfg.Dir,
		BuildMode:         toLinkerBuildMode(cfg.Mode),
		CRTMode:           effectiveCRT,
		WindowsCRT:        linkerWinCRT,
		HasCInterop:       hasCInterop,
		LTOMode:           effectiveLinkerLTOMode(cfg, ltoEnabled),
		LTOCacheDir:       ltoCacheDir,
		OptLevel:          toLinkerOptLevel(cfg.OptLevel),
		DisableShrinkWrap: disableShrinkWrap,
		Inputs:            inputs,
		Frameworks:        cgoFrameworks,
		LibDirs:           cgoLibDirs,
		Libs:              cgoLibs,
		LinkerScript:      prepared.spec.LinkerScript,
		Strip:             prepared.ldSpec.Strip && !wasmDeferStrip,
		StripDebug:        !effDbg && !wasmDeferStrip,
		PreserveDebug:     effDbg && prepared.ldSpec.Strip && !wasmDeferStrip,
		CompressDWARF:     effectiveLinkCompressDWARF(prepared.spec, cfg, effDbg),
		FastLink:          cfg.OptLevel == build.OptO0,
		Race:              cfg.Race,
		ASan:              cfg.ASan,
		MSan:              cfg.MSan,
		PthreadStackSize:  cfg.PthreadStackSize,
		ExtraFlags:        linkExtraFlags,
		ExtLD:             prepared.ldSpec.ExtLD,
		ExtLDFlags:        prepared.ldSpec.ExtLDFlags,
		NoDefaultLibs:     noDefaultLibs,
	}
	linkPlan, err := linker.PlanLink(linkCfg)
	if err != nil {
		return nil, metrics, err
	}
	extInputs := linkPlan.ResolveExternalInputs()
	linkCacheable := true
	for _, ei := range extInputs {
		if !ei.Readable {
			if ei.Explicit {
				linkCacheable = false
			}
			continue
		}
		inputDigests = append(inputDigests, ei.Digest)
	}
	if cfg.PCLNMode == build.PCLNExternal {
		inputDigests = append(inputDigests, collectExternalPCLNDigests(pclnRefs)...)
	}
	linkCfgDigest := derivePCLNLinkConfig(linker.ConfigDigest(linkPlan), cfg.PCLNMode, cfg.PCLNLoad)
	if prepared.spec.IsWasm() {
		linkCfgDigest = deriveWasmLinkArtifactConfig(linkCfgDigest, cfg.DebugArtifact, effDbg, prepared.ldSpec.Strip)
	}
	linkKey := LinkKey(linkCfgDigest, inputDigests)
	pkgRefs = nil
	if diagReq != nil {
		if derr := d.populateBuildDiag(ctx, cfg, prepared, diskCache, diskWriter, sched.maxWorkers, diagReq); derr != nil {
			return nil, metrics, derr
		}
	}
	releasePreparedForLink(prepared)
	diskWriter.Go(func() { _ = d.statIndex.SaveFile(statIndexPath) })

	releaseLinkSlot, linkSemErr := d.acquireLinkSlot(ctx, pool)
	if linkSemErr != nil {
		return nil, metrics, linkSemErr
	}
	linkLane := trace.acquireLane()
	linkStart := time.Now()
	relinked, artifactSize, err := linkAndFinalizeArtifactWithStat(
		ctx, diskCache, d.statIndex, diskWriter, prepared.spec, cfg, nativeTC, linkCfg, linkPlan, linkKey, linkCacheable, pclnRefs,
	)
	linkEnd := time.Now()
	trace.releaseLane(linkLane)
	releaseLinkSlot()
	if err != nil {
		return nil, metrics, err
	}
	diskWriter.Go(func() { _ = d.statIndex.SaveFile(statIndexPath) })

	metrics.Relinked = relinked
	metrics.ArtifactSizeBytes = artifactSize
	metrics.StageDurations.Link = linkEnd.Sub(linkPrepStart)
	metrics.StageDurations.Total = linkEnd.Sub(totalStart)
	diskWriter.Close()
	diskCache.FlushRemote()
	cacheStatsAfter := diskCache.Stats()
	metrics.SysrootHits = cacheStatsAfter.SysrootHits - cacheStatsBefore.SysrootHits
	metrics.RemoteHits = cacheStatsAfter.RemoteHits - cacheStatsBefore.RemoteHits
	metrics.RemotePuts = cacheStatsAfter.RemotePuts - cacheStatsBefore.RemotePuts
	metrics.RemoteErrors = cacheStatsAfter.RemoteErrors - cacheStatsBefore.RemoteErrors
	d.setLastMetrics(metrics)

	if err := finishBuildTrace(trace, sharedTrace, testPkg, prepared.traceState, linkLane, totalStart, linkStart, linkEnd, outPath, metrics, cfg.DebugTrace); err != nil {
		return nil, metrics, err
	}

	res := &build.Result{
		OutputPath:  outPath,
		Diagnostics: prepared.diags,
		Size: &build.SizeReport{
			Path:  outPath,
			Total: uint64(max(artifactSize, 0)),
		},
	}
	return res, metrics, nil
}
