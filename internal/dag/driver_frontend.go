package dag

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/specialize"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

type l1Entry struct {
	dataMu     sync.Mutex
	exportData []byte
	exportHash [32]byte
	goVersion  string
	diskPath   string
	dataOff    int64
	diskLoc    atomic.Pointer[l1DiskLoc]
}

// l2Entry stores strictly pure data (never closures capturing prior ctx/cfg).
type l2Entry struct {
	pkgPath         string
	srcDigest       [32]byte
	l2Key           [32]byte
	srcBytes        int64
	goirEstBytes    int64
	codegenWorkCost int64
	pkgMu           sync.Mutex
	pkg             *goir.Package
	pkgSpillPath    string
	exportPkg       *goir.Package
	exportRaw       []byte
	rawSummary      *goir.RawSummary
	exportSaved     atomic.Bool
	summarySaved    atomic.Bool
	summaryDigest   [32]byte
	hasPkgInit      bool
	definesMain     bool
	hasGCRoots      bool
	hasTypelinks    bool
	goVersion       string
	cgoMeta         *cgoPkgMeta
	hasAsm          bool
	asmSigs         map[string]plan9asm.FuncSig
	asmGoAsmH       string
	asmSymAliases   map[string]string
}

func (e *l2Entry) clearSpillPath() {
	if e == nil {
		return
	}
	e.pkgMu.Lock()
	e.pkgSpillPath = ""
	e.pkgMu.Unlock()
}

func (e *l2Entry) pkgSnapshot() *goir.Package {
	if e == nil {
		return nil
	}
	e.pkgMu.Lock()
	p := e.pkg
	e.pkgMu.Unlock()
	return p
}

func (e *l2Entry) asmSigsSnapshot() map[string]plan9asm.FuncSig {
	if e == nil {
		return nil
	}
	e.pkgMu.Lock()
	var sigs map[string]plan9asm.FuncSig
	if len(e.asmSigs) > 0 {
		sigs = maps.Clone(e.asmSigs)
	}
	e.pkgMu.Unlock()
	return sigs
}

type preparedBuild struct {
	spec               *target.Spec
	rtCap              rtcontract.RuntimeCapability
	goTC               *toolchain.GoToolchain
	userOverlay        map[string][]byte
	effectiveOverlay   map[string][]byte
	overlayIndex       *overlayIndex
	sourceDigestEnv    *sourceDigestEnv
	graph              *packages.Graph
	entryNode          *packages.GraphNode
	entryPkgPath       string
	topo               []*packages.GraphNode
	pkgPathByID        map[string]string
	nodeByPkg          map[string]*packages.GraphNode
	l1ByPkg            map[string]*l1Entry
	l2ByPkg            map[string]*l2Entry
	transDepsByPkg     map[string][]string
	disableDStack      bool
	planOpts           ipa.PlanOptions
	facts              *ipa.ProgramFacts
	factsEncoding      *compiler.FactsEncoding
	reachableOrder     []string
	ldSpec             build.LDFlagsSpec
	pkgOverrides       map[string]map[string]string
	pgoProfile         *pgo.Profile
	pgoDigest          [32]byte
	optLevel           build.OptLevel
	diags              []diag.Diagnostic
	cguRequiresRuntime bool
	cguRuntimeReq      uint8
	memProfilePruned   bool
	earlyRT            *deferredRuntimeCoordinator
	diskWriter         *asyncDiskWriter
	gcDepIdxOnce       sync.Once
	gcDepIdx           *gcFlagsDepIndex
	traceState         *buildTraceState
}

func (p *preparedBuild) depExportLookupFor(pkgPath string) depExportLookup {
	deps := p.transDepsByPkg[pkgPath]
	if len(deps) == 0 {
		return depExportLookup{}
	}
	return depExportLookup{
		knownPaths: deps,
		lookup: func(dp string) ([]byte, bool) {
			if l1 := p.l1ByPkg[dp]; l1 != nil {
				return l1.ExportData(), true
			}
			return nil, false
		},
		fileLookup: func(dp string) (compiler.ExportFileRef, bool) {
			return p.l1ByPkg[dp].diskLocation()
		},
	}
}

func newFrontDepExportLookup(transDeps []string, idxByPkg map[string]int, l1Results []*l1Entry) depExportLookup {
	return depExportLookup{
		knownPaths: transDeps,
		lookup: func(dp string) ([]byte, bool) {
			if depIdx, ok := idxByPkg[dp]; ok {
				if depL1 := l1Results[depIdx]; depL1 != nil {
					return depL1.ExportData(), true
				}
			}
			return nil, false
		},
		fileLookup: func(dp string) (compiler.ExportFileRef, bool) {
			if depIdx, ok := idxByPkg[dp]; ok {
				return l1Results[depIdx].diskLocation()
			}
			return compiler.ExportFileRef{}, false
		},
	}
}

const maxPreParsedBytes = 2 << 20

func (d *Driver) prepareFrontendAndIPA(ctx context.Context, cfg build.Config, patterns []string, diskCache *DiskCache, sched *Scheduler, metrics *BuildMetrics, trace *traceRecorder) (*preparedBuild, error) {
	return d.prepareFrontendAndIPAWithGraph(ctx, cfg, patterns, nil, diskCache, nil, sched, metrics, trace)
}

func (d *Driver) prepareFrontendAndIPAWithGraph(ctx context.Context, cfg build.Config, patterns []string, preloaded *packages.Graph, diskCache *DiskCache, diskWriter *asyncDiskWriter, sched *Scheduler, metrics *BuildMetrics, trace *traceRecorder) (*preparedBuild, error) {
	var frontSem *prioritySem
	if pool := buildWorkerPoolFrom(ctx); pool != nil {
		frontSem = pool.cpuSem
	}
	spec, err := d.resolveTarget(cfg.Target)
	if err != nil {
		return nil, err
	}
	rtCap, err := resolveRuntimeCapability(spec, cfg.GCProfile, cfg.CoroMode)
	if err != nil {
		return nil, err
	}
	goTC, err := d.resolveGoToolchain(cfg)
	if err != nil {
		return nil, err
	}
	ldSpec, err := build.ParseLDFlags(cfg.LDFlags)
	if err != nil {
		return nil, err
	}
	userOverlay, err := effectiveUserOverlay(cfg)
	if err != nil {
		return nil, err
	}
	currentDisableMProf := canSpeculativelyPruneRuntimeMemProfile(ctx, cfg, spec, goTC, preloaded, userOverlay)
	effectiveOverlay, ovIndex, err := d.effectiveOverlayWithIndex(spec, goTC, rtCap.GCName, rtCap.SchedName, cfg.SanitizerEnabled(), cfg.BuildTags, currentDisableMProf, userOverlay)
	if err != nil {
		return nil, err
	}

	effectiveTags := effectiveBuildTagsForConfig(cfg.BuildTags, cfg.GCProfile, spec)
	cacheDir := ""
	if diskCache != nil {
		cacheDir = diskCache.Dir()
	}
	// Resolve package graph in-process with overlaid stdlib packages.
	loadStart := time.Now()
	graph := preloaded
	if graph == nil {
		pkgCfg := packages.Config{
			Dir: cfg.Dir, Target: spec, GoToolchain: goTC, BuildTags: effectiveTags,
			ModMode: cfg.ModMode, ModFile: cfg.ModFile, ModCacheRW: cfg.ModCacheRW,
			Overlay: effectiveOverlay, CacheDir: cacheDir,
		}
		graph, err = pkgCfg.LoadGraph(patterns...)
		if err != nil {
			return nil, fmt.Errorf("dag: load graph: %w", err)
		}
	}
	loadEnd := time.Now()
	metrics.StageDurations.Load = loadEnd.Sub(loadStart)
	trace.recordSpan("load", "stage0", 0, loadStart, loadEnd, map[string]any{"packages": len(graph.Nodes)})

	if len(graph.Roots) == 0 {
		return nil, errors.New("dag: pattern matched zero packages")
	}
	entryNode := graph.Roots[0]
	pgoProf, pgoDigest, err := setupBuildPGOAndCover(cfg, spec, goTC, effectiveTags, effectiveOverlay, cacheDir, graph, preloaded)
	if err != nil {
		return nil, err
	}
	cfg.OptLevel = effectiveAutoPGOOptLevel(cfg, spec, pgoProf)

	var entryParsed *parsedNodeFiles
	// Entry specialization: rewrite statically safe fmt, encoding/binary, and
	// encoding/json calls on the entry root and prune dead stdlib subgraphs.
	if !isBuildCoverEnabled(cfg) && hasSpecializableImport(graph, entryNode) && len(entryNode.GoFiles) > 0 {
		specStart := time.Now()
		if parsed, perr := d.parseNodeGoFiles(entryNode, spec, effectiveOverlay); perr == nil && len(parsed.files) > 0 {
			specASTs := make([]*ast.File, len(parsed.files))
			for i, pf := range parsed.files {
				specASTs[i] = pf.AST
			}
			specOpts := specialize.DefaultOptions(spec)
			specOpts.DirectStdout = true
			specRes, specErr := specialize.AnalyzeAndRewrite(parsed.fset, graph, entryNode.ID, specASTs, specOpts)
			if specErr != nil {
				return nil, fmt.Errorf("dag: specialize %s: %w", entryNode.PkgPath, specErr)
			}
			if specRes != nil && specRes.Changed() {
				metrics.SpecializeRewrites = specRes.Stats.TotalRewrites()
				metrics.SpecializePackagesPruned = specRes.Stats.PackagesPruned
				if specRes.PrunedGraph != nil && len(specRes.PrunedGraph.Roots) > 0 {
					graph = specRes.PrunedGraph
					entryNode = graph.Roots[0]
				}
			} else if parsed.rawBytes <= maxPreParsedBytes {
				// AnalyzeAndRewrite never mutates caller ASTs or fset; reuse bounded entries directly.
				entryParsed = parsed
			}
		}
		specEnd := time.Now()
		metrics.StageDurations.Specialize = specEnd.Sub(specStart)
		trace.recordSpan("specialize", "stage1_5", 0, specStart, specEnd, map[string]any{"rewrites": metrics.SpecializeRewrites, "packages_pruned": metrics.SpecializePackagesPruned})
	}

	rawTopo := graph.TopologicalOrder()
	topo := make([]*packages.GraphNode, 0, len(rawTopo))
	for _, n := range rawTopo {
		if n.PkgPath != "unsafe" {
			topo = append(topo, n)
		}
	}
	metrics.PackagesLoaded = len(topo)

	pkgPathByID := make(map[string]string, len(topo))
	nodeByPkg := make(map[string]*packages.GraphNode, len(topo))
	idxByPkg := make(map[string]int, len(topo))
	for i, n := range topo {
		p := n.PkgPath
		if n.ID == entryNode.ID && n.Name == "main" {
			p = "main"
		}
		eff := applyEffectiveGoVersion(n, cfg)
		topo[i] = eff
		pkgPathByID[eff.ID] = p
		nodeByPkg[p] = eff
		idxByPkg[p] = i
	}
	entryPkgPath := pkgPathByID[entryNode.ID]
	effectiveOverlay, ovIndex, currentDisableMProf, err = d.maybeDisableSpeculativeMProfPreStage12(cfg, spec, rtCap, goTC, graph, entryNode, topo, nodeByPkg, idxByPkg, userOverlay, effectiveOverlay, ovIndex, currentDisableMProf)
	if err != nil {
		return nil, err
	}
	transDepsByPkg := computeTransitiveDeps(topo, pkgPathByID, nodeByPkg)
	srcEnv, err := newSourceDigestEnv(cfg, d.statIndex)
	if err != nil {
		return nil, err
	}

	frontRes, err := d.runFrontendDAG(
		ctx, cfg, spec, goTC, effectiveTags, effectiveOverlay, ovIndex, srcEnv, pgoProf, diskCache, diskWriter,
		sched, frontSem, topo, pkgPathByID, idxByPkg, transDepsByPkg, entryParsed, trace,
	)
	entryParsed = nil
	if err != nil {
		return nil, err
	}

	metrics.StageDurations.CGo = frontRes.cgoDur
	metrics.StageDurations.ParseTypecheck = frontRes.parseTypeDur
	metrics.StageDurations.GoIR = frontRes.goirDur
	metrics.PackagesCompiledStage2 = frontRes.compiledGoIRCt
	l1Results := frontRes.l1Results
	l2Results := frontRes.l2Results
	diagResults := frontRes.diagResults
	frontSpans := frontRes.frontSpans

	l1ByPkg := make(map[string]*l1Entry, len(topo))
	l2ByPkg := make(map[string]*l2Entry, len(topo))
	var allDiags []diag.Diagnostic
	for i, n := range topo {
		p := pkgPathByID[n.ID]
		l1ByPkg[p] = l1Results[i]
		l2ByPkg[p] = l2Results[i]
		if len(diagResults[i]) > 0 {
			allDiags = append(allDiags, diagResults[i]...)
		}
	}

	prep := &preparedBuild{
		spec:             spec,
		rtCap:            rtCap,
		goTC:             goTC,
		userOverlay:      userOverlay,
		effectiveOverlay: effectiveOverlay,
		overlayIndex:     ovIndex,
		sourceDigestEnv:  srcEnv,
		graph:            graph,
		entryNode:        entryNode,
		entryPkgPath:     entryPkgPath,
		topo:             topo,
		pkgPathByID:      pkgPathByID,
		nodeByPkg:        nodeByPkg,
		l1ByPkg:          l1ByPkg,
		l2ByPkg:          l2ByPkg,
		transDepsByPkg:   transDepsByPkg,
		ldSpec:           ldSpec,
		optLevel:         cfg.OptLevel,
		diags:            allDiags,
		diskWriter:       diskWriter,
	}

	// Stage 3: Whole-program IPA PlanKey lookup -> in-memory or disk PlanCache hit, or Analyze on miss.
	ipaStart := time.Now()
	depDigests := make(map[string][32]byte, max(len(topo)-1, 0))
	for _, node := range topo {
		p := pkgPathByID[node.ID]
		if p != entryPkgPath {
			depDigests[p] = l2ByPkg[p].summaryDigest
		}
	}
	coroMode := coroModeFromCapability(rtCap)
	prep.disableDStack = disableDStackForBuild(spec, coroMode)
	planOpts := ipa.PlanOptions{
		EntryID:             entryPkgPath,
		KeepAllSafeStd:      selectSharedStdPkgs(ctx, cfg, prep),
		PluginHostOpenWorld: cfg.Mode == build.ModePlugin,
		EnableLoopPreempt:   !spec.IsWasm() && !spec.IsBareMetal() && coroMode == compiler.CoroStackless,
		NeedPCLNBackground:  !spec.IsWasm() && !spec.IsBareMetal() && cfg.PCLNMode == build.PCLNExternal && cfg.PCLNLoad == build.PCLNLoadBackground,
		BuildConfigSalt:     d.compilerKey(computePlanConfigSalt(spec, cfg.Mode)),
	}
	planKey := ipa.PlanKey(depDigests, l2ByPkg[entryPkgPath].summaryDigest, planOpts)
	useMemCache := d.usesDriverMemCache(cfg, diskCache)
	var facts *ipa.ProgramFacts
	var planRef ArtifactRef
	var planHit bool
	if useMemCache {
		facts, planHit = d.planCache.Get(planKey)
	}
	if planHit {
		if diskCache != nil {
			if ref, hit, err := diskCache.Get(deriveDiskKey("llgo-disk-plan-v2", planKey)); err == nil && hit {
				planRef = ref
			}
		}
	} else if diskFacts, ref, ok := loadDiskPlanWithRef(diskCache, planKey); ok {
		facts = diskFacts
		planRef = ref
		planHit = true
		if useMemCache {
			d.planCache.Put(planKey, facts)
		}
	}
	if planHit {
		metrics.PlanCacheHit = true
		for _, l2 := range l2ByPkg {
			if l2 != nil && diskCache != nil && l2.summarySaved.Load() {
				l2.clearRawSummary()
			}
		}
	} else {
		summaries := make([]*goir.RawSummary, len(topo))
		tasks := make([]func(context.Context) error, len(topo))
		for i, node := range topo {
			idx := i
			p := pkgPathByID[node.ID]
			if p != entryPkgPath {
				metrics.DepSummariesDecoded++
			}
			tasks[idx] = func(tCtx context.Context) error {
				rs, serr := d.loadRawSummary(tCtx, cfg, prep, p, diskCache)
				if serr != nil {
					return fmt.Errorf("dag: load raw summary %s: %w", p, serr)
				}
				summaries[idx] = rs
				return nil
			}
		}
		if err := runBoundedTasks(ctx, sched.maxWorkers, tasks); err != nil {
			return nil, err
		}
		result, err := d.compilerAPI().AnalyzeProgram(ctx, &compiler.AnalyzeRequest{
			Summaries: summaries, Options: planOpts,
		})
		if err != nil {
			return nil, fmt.Errorf("dag: analyze %s: %w", entryPkgPath, err)
		}
		if result == nil || result.Facts == nil {
			return nil, fmt.Errorf("dag: analyze %s: compiler returned no facts", entryPkgPath)
		}
		facts = result.Facts
		if useMemCache {
			d.planCache.Put(planKey, facts)
		}
		enqueueSaveDiskPlan(diskWriter, diskCache, planKey, result)
	}
	ipaEnd := time.Now()
	metrics.StageDurations.IPA = ipaEnd.Sub(ipaStart)
	ipaRef := trace.recordSpan("ipa", "stage3", 0, ipaStart, ipaEnd, map[string]any{"plan_cache_hit": metrics.PlanCacheHit, "dep_summaries_decoded": metrics.DepSummariesDecoded})
	prep.traceState = newBuildTraceState(trace, ipaRef, frontSpans)

	reachableOrder := make([]string, 0, len(topo))
	for _, node := range topo {
		p := pkgPathByID[node.ID]
		if p == entryPkgPath {
			reachableOrder = append(reachableOrder, p)
			continue
		}
		if pf, ok := facts.PkgFacts(p); !ok || pf.Reachable {
			reachableOrder = append(reachableOrder, p)
		}
	}

	prep.planOpts = planOpts
	prep.facts = facts
	if planRef.Path != "" {
		prep.factsEncoding = compiler.NewFactsEncodingWithFile(facts, planRef.Path, planRef.Digest)
	} else {
		prep.factsEncoding = compiler.NewFactsEncoding(facts)
	}
	prep.reachableOrder = reachableOrder
	prep.pgoProfile, prep.pgoDigest = pgoProf, pgoDigest
	if err := d.syncRuntimeMemProfileVariantAndIPA(ctx, cfg, spec, prep, diskCache, sched, effectiveTags, currentDisableMProf, trace); err != nil {
		return nil, err
	}
	releaseUnreachableL2Pkgs(prep)
	if goirSpillStoreFrom(ctx) != nil {
		for _, l2 := range prep.l2ByPkg {
			if l2 != nil && diskCache != nil && l2.summarySaved.Load() {
				l2.clearRawSummary()
			}
		}
		for _, l1 := range prep.l1ByPkg {
			l1.releaseExportDataIfSaved()
		}
	}
	prep.spec = applySanitizerCFlags(spec, cfg)
	prep.pkgOverrides = build.PartitionStringOverrides(ldSpec.StringOverrides, entryNode.PkgPath, entryNode.Name == "main", entryPkgPath)
	return prep, nil
}

type stage12Timings struct {
	cgo       time.Duration
	parseType time.Duration
	goir      time.Duration
	endSpan   traceSpanRef
}

type frontExportTransition func(data []byte, hash [32]byte, s1Start time.Time) (nextLane int, s2Start time.Time, s1Ref traceSpanRef, err error)

func (d *Driver) compileStage12Package(
	ctx context.Context, cfg build.Config, spec *target.Spec, goTC *toolchain.GoToolchain, pgoProf *pgo.Profile, diskCache *DiskCache, diskWriter *asyncDiskWriter,
	effectiveOverlay map[string][]byte, ovIdx *overlayIndex, node *packages.GraphNode, pkgPath string,
	srcDigest, l2Key [32]byte, srcBytes int64, depLookup depExportLookup, preParsed *parsedNodeFiles, trace *traceRecorder, tid int,
) (*l1Entry, *l2Entry, []diag.Diagnostic, stage12Timings, error) {
	return d.compileStage12PackageWithHook(
		ctx, cfg, spec, goTC, pgoProf, diskCache, diskWriter, effectiveOverlay, ovIdx,
		node, pkgPath, srcDigest, l2Key, srcBytes, depLookup, preParsed, trace, tid, nil,
	)
}

func (d *Driver) compileStage12PackageWithHook(
	ctx context.Context, cfg build.Config, spec *target.Spec, goTC *toolchain.GoToolchain, pgoProf *pgo.Profile, diskCache *DiskCache, diskWriter *asyncDiskWriter,
	effectiveOverlay map[string][]byte, ovIdx *overlayIndex, node *packages.GraphNode, pkgPath string,
	srcDigest, l2Key [32]byte, srcBytes int64, depLookup depExportLookup, preParsed *parsedNodeFiles, trace *traceRecorder, tid int,
	onExport frontExportTransition,
) (*l1Entry, *l2Entry, []diag.Diagnostic, stage12Timings, error) {
	var timings stage12Timings
	req := &compiler.CompileRequest{
		PkgPath:       pkgPath,
		GoVersion:     node.GoVersion,
		Target:        spec,
		Scope:         node.Scope(),
		Files:         make([]compiler.SourceFile, len(node.GoFiles)),
		HasAsm:        node.HasPlan9Asm(),
		AsmGlobalDefs: node.AsmGlobalDefs,
		MaxInlineCost: compiler.PGOInlineCostLimit(pgoProf, pkgPath),
		TrimPath:      d.buildNodeTrimPath(cfg.TrimPath, node, goTC),
	}
	req.SetDepExportLookup(depLookup.knownPaths, depLookup.lookup)
	if depLookup.fileLookup != nil {
		req.SetDepExportFileLookup(depLookup.fileLookup)
	}
	if preParsed != nil && (preParsed.node == nil || preParsed.node.ID != node.ID || preParsed.fset == nil || len(preParsed.files) != len(node.GoFiles)) {
		preParsed = nil
	}
	for i, gf := range node.GoFiles {
		if preParsed != nil {
			req.Files[i] = compiler.SourceFile{Name: gf, Data: preParsed.rawSources[gf]}
			continue
		}
		data, err := readSourceBytes(gf, node, effectiveOverlay)
		if err != nil {
			return nil, nil, nil, timings, fmt.Errorf("dag: read %s: %w", gf, err)
		}
		req.Files[i] = compiler.SourceFile{Name: gf, Data: data}
	}

	var cgoMeta *cgoPkgMeta
	var pkgDiags []diag.Diagnostic
	runCGo := func() error {
		meta, diags, elapsed, err := d.runStage15CGo(
			ctx, cfg, goTC, diskCache, node, srcDigest, effectiveOverlay, ovIdx, req, trace, tid,
		)
		cgoMeta, timings.cgo = meta, elapsed
		pkgDiags = append(pkgDiags, diags...)
		return err
	}
	if node.HasImportC() {
		if err := runCGo(); err != nil {
			return nil, nil, pkgDiags, timings, err
		}
	}
	// Only an unchanged entry may reuse the specialization pass's parse.
	// An exec compiler always reparses the effective files in the request.
	if preParsed != nil && cgoMeta == nil {
		req.ReuseParsedFiles(preParsed.fset, preParsed.files)
	}
	if hook := d.parseHook.Load(); hook != nil {
		req.SetParseHook(*hook)
	}
	var (
		hookFired bool
		s1Ref     traceSpanRef
		s2Start   time.Time
		s2Lane    = tid
	)
	if onExport != nil {
		s1Start := time.Now()
		req.SetExportHook(func(data []byte, hash [32]byte) error {
			nextLane, nextStart, ref, herr := onExport(data, hash, s1Start)
			if herr != nil {
				return herr
			}
			hookFired, s1Ref, s2Start, s2Lane = true, ref, nextStart, nextLane
			return nil
		})
	}
	var err error
	req.Embeds, err = readEmbedMap(node, effectiveOverlay)
	if err != nil {
		return nil, nil, pkgDiags, timings, fmt.Errorf("dag: read embeds %s: %w", pkgPath, err)
	}
	out, err := d.compilerAPI().CompilePackage(ctx, req)
	if out != nil {
		pkgDiags = append(pkgDiags, out.Diagnostics...)
	}
	if err != nil {
		return nil, nil, pkgDiags, timings, fmt.Errorf("dag: %w", err)
	}
	if out == nil || out.Package == nil {
		return nil, nil, pkgDiags, timings, fmt.Errorf("dag: compile %s: compiler returned an incomplete package", pkgPath)
	}
	// Without import "C" only linker metadata is needed. Rely on validated
	// directives from the frontend instead of scanning every source again.
	if !node.HasImportC() && out.HasCgoLDFlag {
		tid = s2Lane
		if err := runCGo(); err != nil {
			return nil, nil, pkgDiags, timings, err
		}
	}
	timings.parseType, timings.goir = out.ParseTypeTime, out.GoIRTime
	if trace != nil {
		if hookFired {
			timings.endSpan = trace.recordSpan("stage2:"+pkgPath, "stage2", s2Lane, s2Start, s2Start.Add(out.GoIRTime), map[string]any{"pkg": pkgPath})
			trace.recordFlow(s1Ref, timings.endSpan)
		} else {
			s2Start := out.Start.Add(out.ParseTypeTime)
			trace.recordSpan("stage1:"+pkgPath, "stage1", tid, out.Start, s2Start, map[string]any{"pkg": pkgPath})
			timings.endSpan = trace.recordSpan("stage2:"+pkgPath, "stage2", tid, s2Start, s2Start.Add(out.GoIRTime), map[string]any{"pkg": pkgPath})
		}
	}
	l1 := &l1Entry{
		exportData: out.ExportData,
		exportHash: out.ExportHash,
		goVersion:  node.GoVersion,
	}

	gpkg := out.Package
	rawSum := buildPackageRawSummary(gpkg, pkgPath, node, effectiveOverlay, out.AsmSymAliases)
	if rawSum == nil {
		return nil, nil, pkgDiags, timings, fmt.Errorf("dag: missing raw summary %s", pkgPath)
	}
	sumDigest := rawSum.Digest()
	rawSumBytes, err := goir.EncodeRawSummary(rawSum)
	if err != nil {
		return nil, nil, pkgDiags, timings, fmt.Errorf("dag: encode raw summary %s: %w", pkgPath, err)
	}

	l2 := &l2Entry{
		pkgPath:         pkgPath,
		srcDigest:       srcDigest,
		l2Key:           l2Key,
		srcBytes:        srcBytes,
		goirEstBytes:    estimateGoIRBytes(gpkg),
		codegenWorkCost: estimateGoIRCodegenCost(gpkg),
		pkg:             gpkg,
		rawSummary:      rawSum,
		summaryDigest:   sumDigest,
		hasPkgInit:      gpkg.Func(pkgPath + ".init").IsDefined(),
		definesMain:     gpkg.Func("main").IsDefined(),
		hasGCRoots:      out.HasGCRoots,
		hasTypelinks:    out.HasTypelinks,
		goVersion:       node.GoVersion,
		cgoMeta:         cgoMeta,
		hasAsm:          len(node.AsmFiles) > 0,
		asmSigs:         out.AsmSigs,
		asmGoAsmH:       out.AsmGoAsmH,
		asmSymAliases:   out.AsmSymAliases,
	}
	if saveDiskL2Summary(diskCache, l2Key, rawSumBytes) {
		l2.summarySaved.Store(true)
	}
	return l1, l2, pkgDiags, timings, nil
}

// materializeGoIR lazily builds and caches the frozen Stage 2 *goir.Package for
// pkgPath using the CURRENT build's live ctx, cfg, and prep (never stale closures).
func (d *Driver) materializeGoIR(ctx context.Context, cfg build.Config, prep *preparedBuild, pkgPath string, diskCache *DiskCache) (*goir.Package, error) {
	l2 := prep.l2ByPkg[pkgPath]
	if l2 == nil {
		return nil, fmt.Errorf("dag: missing l2Entry for %s", pkgPath)
	}
	l2.pkgMu.Lock()
	if l2.pkg != nil {
		p := l2.pkg
		l2.pkgMu.Unlock()
		return p, nil
	}
	spillPath := l2.pkgSpillPath
	l2.pkgMu.Unlock()
	if spillPath != "" {
		if p, derr := decodeSpilledGoIR(spillPath); derr == nil && p != nil {
			return p, nil
		}
	}
	l2.pkgMu.Lock()
	if l2.pkg != nil {
		p := l2.pkg
		l2.pkgMu.Unlock()
		return p, nil
	}
	node := prep.nodeByPkg[pkgPath]
	if node == nil {
		l2.pkgMu.Unlock()
		return nil, fmt.Errorf("dag: missing graph node for %s", pkgPath)
	}
	_, builtL2, _, _, err := d.compileStage12Package(ctx, cfg, prep.spec, prep.goTC, prep.pgoProfile, diskCache, prep.diskWriter, prep.effectiveOverlay, prep.overlayIndex, node, pkgPath, l2.srcDigest, l2.l2Key, l2.srcBytes, prep.depExportLookupFor(pkgPath), nil, nil, 0)
	if err != nil {
		l2.pkgMu.Unlock()
		return nil, err
	}
	l2.pkg = builtL2.pkg
	if l2.rawSummary == nil && !l2.summarySaved.Load() {
		l2.rawSummary = builtL2.rawSummary
	}
	if len(l2.asmSigs) == 0 && len(builtL2.asmSigs) > 0 {
		l2.asmSigs = builtL2.asmSigs
	}
	if l2.asmGoAsmH == "" && builtL2.asmGoAsmH != "" {
		l2.asmGoAsmH = builtL2.asmGoAsmH
	}
	if len(l2.asmSymAliases) == 0 && len(builtL2.asmSymAliases) > 0 {
		l2.asmSymAliases = builtL2.asmSymAliases
	}
	pkg, l2Key := l2.pkg, l2.l2Key
	l2.pkgMu.Unlock()
	enqueueSaveDiskL2ExportIR(prep.diskWriter, diskCache, l2Key, pkg, l2)
	return pkg, nil
}

// loadExportGoIR returns a frozen *goir.Package for cross-package Stage 4
// BodyReader lookups, preferring in-memory/on-disk L2 exported-bodies snapshots.
func (d *Driver) loadExportGoIR(ctx context.Context, cfg build.Config, prep *preparedBuild, pkgPath string, diskCache *DiskCache) (*goir.Package, error) {
	l2 := prep.l2ByPkg[pkgPath]
	if l2 == nil {
		return nil, fmt.Errorf("dag: missing l2Entry for %s", pkgPath)
	}
	if p := l2.loadExportOrDiskPkg(diskCache); p != nil {
		return p, nil
	}
	return d.materializeGoIR(ctx, cfg, prep, pkgPath, diskCache)
}
