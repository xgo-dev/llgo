package dag

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/internal/specialize"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

type l1Entry struct {
	exportData []byte
	exportHash [32]byte
	goVersion  string
}

// l2Entry stores strictly pure data (never closures capturing prior ctx/cfg).
type l2Entry struct {
	pkgPath       string
	srcDigest     [32]byte
	l2Key         [32]byte
	pkgMu         sync.Mutex
	pkg           *goir.Package
	exportPkg     *goir.Package
	rawSummary    *goir.RawSummary
	summaryDigest [32]byte
	hasPkgInit    bool
	definesMain   bool
	hasGCRoots    bool
	hasTypelinks  bool
	goVersion     string
	cgoMeta       *cgoPkgMeta
	hasAsm        bool
	asmSigs       map[string]plan9asm.FuncSig
	asmGoAsmH     string
	asmSymAliases map[string]string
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
	spec             *target.Spec
	goTC             *toolchain.GoToolchain
	effectiveOverlay map[string][]byte
	overlayDigest    [32]byte
	graph            *packages.Graph
	entryNode        *packages.GraphNode
	entryPkgPath     string
	topo             []*packages.GraphNode
	pkgPathByID      map[string]string
	nodeByPkg        map[string]*packages.GraphNode
	l1ByPkg          map[string]*l1Entry
	l2ByPkg          map[string]*l2Entry
	transDepsByPkg   map[string][]string
	facts            *ipa.ProgramFacts
	reachableOrder   []string
	ldSpec           build.LDFlagsSpec
	pkgOverrides     map[string]map[string]string
	diags            []diag.Diagnostic
}

func (p *preparedBuild) depExportsFor(pkgPath string) map[string][]byte {
	deps := p.transDepsByPkg[pkgPath]
	if len(deps) == 0 {
		return nil
	}
	out := make(map[string][]byte, len(deps))
	for _, dp := range deps {
		if l1 := p.l1ByPkg[dp]; l1 != nil {
			out[dp] = l1.exportData
		}
	}
	return out
}

const maxPreParsedBytes = 2 << 20

type parsedNodeFiles struct {
	node       *packages.GraphNode
	fset       *token.FileSet
	files      []*parser.ParsedFile
	rawSources map[string][]byte
	rawBytes   int64
	diags      []diag.Diagnostic
}

func (d *Driver) parseNodeGoFiles(node *packages.GraphNode, spec *target.Spec, overlay map[string][]byte) (*parsedNodeFiles, error) {
	res := &parsedNodeFiles{
		node:       node,
		fset:       token.NewFileSet(),
		files:      make([]*parser.ParsedFile, 0, len(node.GoFiles)),
		rawSources: make(map[string][]byte, len(node.GoFiles)),
	}
	var hook func(string)
	if d != nil {
		if fn := d.parseHook.Load(); fn != nil {
			hook = *fn
		}
	}
	for _, gf := range node.GoFiles {
		srcBytes, err := readSourceBytes(gf, node, overlay)
		if err != nil {
			return res, fmt.Errorf("dag: read %s: %w", gf, err)
		}
		res.rawSources[gf] = srcBytes
		res.rawBytes += int64(len(srcBytes))
		if hook != nil {
			hook(gf)
		}
		pf, parseErr := parser.ParseFile(res.fset, gf, srcBytes, spec.GOOS, spec.GOARCH, node.Scope())
		if pf != nil {
			res.diags = append(res.diags, pf.Diagnostics()...)
		}
		if parseErr != nil {
			return res, fmt.Errorf("dag: parse %s: %w", gf, parseErr)
		}
		if pf == nil || pf.AST == nil {
			return res, fmt.Errorf("dag: parse %s: empty AST", gf)
		}
		res.files = append(res.files, pf)
	}
	return res, nil
}

func (d *Driver) prepareFrontendAndIPA(ctx context.Context, cfg build.Config, patterns []string, diskCache *DiskCache, sched *Scheduler, metrics *BuildMetrics, trace *traceRecorder) (*preparedBuild, error) {
	return d.prepareFrontendAndIPAWithGraph(ctx, cfg, patterns, nil, diskCache, sched, metrics, trace)
}

func (d *Driver) prepareFrontendAndIPAWithGraph(ctx context.Context, cfg build.Config, patterns []string, preloaded *packages.Graph, diskCache *DiskCache, sched *Scheduler, metrics *BuildMetrics, trace *traceRecorder) (*preparedBuild, error) {
	spec, err := d.resolveTarget(cfg.Target)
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
	effectiveOverlay, overlayDigest, err := d.effectiveOverlayMapWithRuntime(spec, goTC, cfg.GCProfile, cfg.CoroMode, cfg.ASan || cfg.Race, cfg.BuildTags, cfg.Overlay)
	if err != nil {
		return nil, err
	}

	effectiveTags := effectiveBuildTagsForConfig(cfg.BuildTags, cfg.GCProfile, spec)
	// Stage 0: resolve package graph in-process with overlaid stdlib packages.
	loadStart := time.Now()
	graph := preloaded
	if graph == nil {
		pkgCfg := packages.Config{Dir: cfg.Dir, Target: spec, GoToolchain: goTC, BuildTags: effectiveTags, Overlay: effectiveOverlay}
		graph, err = pkgCfg.LoadGraph(patterns...)
		if err != nil {
			return nil, fmt.Errorf("dag: load graph: %w", err)
		}
	}
	loadEnd := time.Now()
	metrics.StageDurations.Load = loadEnd.Sub(loadStart)
	trace.recordSpan("load", "stage0", 1, loadStart, loadEnd, map[string]any{"packages": len(graph.Nodes)})

	if len(graph.Roots) == 0 {
		return nil, errors.New("dag: pattern matched zero packages")
	}
	entryNode := graph.Roots[0]

	var entryParsed *parsedNodeFiles
	// Entry specialization: rewrite statically safe fmt, encoding/binary, and
	// encoding/json calls on the entry root and prune dead stdlib subgraphs.
	if hasSpecializableImport(graph, entryNode) && len(entryNode.GoFiles) > 0 {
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
		trace.recordSpan("specialize", "stage1_5", 1, specStart, specEnd, map[string]any{"rewrites": metrics.SpecializeRewrites, "packages_pruned": metrics.SpecializePackagesPruned})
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
		pkgPathByID[n.ID] = p
		nodeByPkg[p] = n
		idxByPkg[p] = i
	}
	entryPkgPath := pkgPathByID[entryNode.ID]
	transDepsByPkg := computeTransitiveDeps(topo, pkgPathByID, nodeByPkg)

	// Stage 1 -> Stage 2 scheduled concurrently in topological dependency order on dag.Scheduler.
	l1Results := make([]*l1Entry, len(topo))
	l2Results := make([]*l2Entry, len(topo))
	diagResults := make([][]diag.Diagnostic, len(topo))
	var cgoNS, parseTypeNS, goirNS, compiledStage2 atomic.Int64

	stage12Actions := make([]Action, len(topo))
	for i, node := range topo {
		pkgIdx := i
		pkgNode := node
		pkgPath := pkgPathByID[pkgNode.ID]

		var preParsed *parsedNodeFiles
		if entryParsed != nil && pkgNode == entryParsed.node {
			preParsed = entryParsed
			entryParsed = nil
		}
		depActIDs := make([]string, 0, len(pkgNode.Imports))
		for _, depID := range pkgNode.Imports {
			if depPath, ok := pkgPathByID[depID]; ok && depPath != pkgPath {
				depActIDs = append(depActIDs, "stage12:"+depPath)
			}
		}

		stage12Actions[i] = Action{
			ID:       "stage12:" + pkgPath,
			Stage:    "frontend",
			Priority: PriorityFront,
			EstBytes: estimateSourceWorkBytes(pkgNode, effectiveOverlay),
			Deps:     depActIDs,
			Run: func(runCtx context.Context) error {
				localPreParsed := preParsed
				preParsed = nil
				if err := runCtx.Err(); err != nil {
					return err
				}
				srcDigest, err := d.computeNodeSourceDigest(pkgNode, pkgPath, spec, goTC, effectiveTags, effectiveOverlay)
				if err != nil {
					return fmt.Errorf("dag: digest package %s: %w", pkgPath, err)
				}

				transDeps := transDepsByPkg[pkgPath]
				depExportHashes := make([][32]byte, 0, len(transDeps))
				for _, depPkgPath := range transDeps {
					if depIdx, ok := idxByPkg[depPkgPath]; ok {
						if depL1 := l1Results[depIdx]; depL1 != nil {
							depExportHashes = append(depExportHashes, depL1.exportHash)
						}
					}
				}

				l1Key := computeStage12Key("llgo-l1-v2", srcDigest, depExportHashes)
				l2Key := computeL2CacheKey(srcDigest, depExportHashes, cfg.TrimPath, pkgNode.PkgPath, pkgNode.Dir)

				if l1, ok1 := d.l1Cache.Get(l1Key); ok1 {
					if l2, ok2 := d.l2Cache.Get(l2Key); ok2 {
						l1Results[pkgIdx] = l1
						l2Results[pkgIdx] = l2
						return nil
					}
				}

				if diskL1, ok1 := loadDiskL1(diskCache, l1Key); ok1 {
					if diskL2, ok2 := loadDiskL2Index(diskCache, l2Key); ok2 {
						l2 := &l2Entry{
							pkgPath:       pkgPath,
							srcDigest:     srcDigest,
							l2Key:         l2Key,
							summaryDigest: diskL2.SummaryDigest,
							hasPkgInit:    diskL2.HasPkgInit,
							definesMain:   diskL2.DefinesMain,
							hasGCRoots:    diskL2.HasGCRoots,
							hasTypelinks:  diskL2.HasTypelinks,
							goVersion:     diskL2.GoVersion,
							cgoMeta:       fromDiskCgoMeta(diskL2.CgoMeta),
							hasAsm:        diskL2.HasAsm,
							asmSigs:       diskL2.AsmSigs,
							asmGoAsmH:     diskL2.AsmGoAsmH,
							asmSymAliases: diskL2.AsmSymAliases,
						}
						d.l1Cache.Put(l1Key, diskL1, int64(len(diskL1.exportData))+128)
						d.l2Cache.Put(l2Key, l2, 1024)
						l1Results[pkgIdx] = diskL1
						l2Results[pkgIdx] = l2
						return nil
					}
				}

				depExports := make(map[string][]byte, len(transDeps))
				for _, depPkgPath := range transDeps {
					if depIdx, ok := idxByPkg[depPkgPath]; ok {
						if depL1 := l1Results[depIdx]; depL1 != nil {
							depExports[depPkgPath] = depL1.exportData
						}
					}
				}

				builtL1, builtL2, pkgDiags, s12Timings, err := d.compileStage12Package(runCtx, cfg, spec, goTC, diskCache, effectiveOverlay, overlayDigest, pkgNode, pkgPath, srcDigest, l2Key, depExports, localPreParsed, trace, 2+pkgIdx)
				localPreParsed = nil
				diagResults[pkgIdx] = pkgDiags
				if err != nil {
					return err
				}
				cgoNS.Add(s12Timings.cgo.Nanoseconds())
				parseTypeNS.Add(s12Timings.parseType.Nanoseconds())
				goirNS.Add(s12Timings.goir.Nanoseconds())
				compiledStage2.Add(1)

				d.l1Cache.Put(l1Key, builtL1, int64(len(builtL1.exportData))+128)
				d.l2Cache.Put(l2Key, builtL2, estimateGoIRBytes(builtL2.pkg)+4096)
				saveDiskL1(diskCache, l1Key, builtL1)
				saveDiskL2Index(diskCache, l2Key, builtL2)
				saveDiskL2ExportIR(diskCache, l2Key, builtL2.pkg)
				l1Results[pkgIdx] = builtL1
				l2Results[pkgIdx] = builtL2
				return nil
			},
		}
	}

	entryParsed = nil
	if _, err := sched.Run(ctx, stage12Actions); err != nil {
		return nil, err
	}

	metrics.StageDurations.CGo = time.Duration(cgoNS.Load())
	metrics.StageDurations.ParseTypecheck = time.Duration(parseTypeNS.Load())
	metrics.StageDurations.GoIR = time.Duration(goirNS.Load())
	metrics.PackagesCompiledStage2 = int(compiledStage2.Load())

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
		goTC:             goTC,
		effectiveOverlay: effectiveOverlay,
		overlayDigest:    overlayDigest,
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
		diags:            allDiags,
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
	coroMode, err := parseCoroMode(cfg.CoroMode, spec)
	if err != nil {
		return nil, err
	}
	planOpts := ipa.PlanOptions{
		EntryID:             entryPkgPath,
		PluginHostOpenWorld: cfg.Mode == build.ModePlugin,
		EnableLoopPreempt:   !spec.IsWasm() && !spec.IsBareMetal() && coroMode == coro.ModeStackless,
		BuildConfigSalt:     computePlanConfigSalt(spec, cfg.Mode),
	}
	planKey := ipa.PlanKey(depDigests, l2ByPkg[entryPkgPath].summaryDigest, planOpts)
	facts, planHit := d.planCache.Get(planKey)
	if !planHit {
		if diskFacts, ok := loadDiskPlan(diskCache, planKey); ok {
			facts = diskFacts
			planHit = true
			d.planCache.Put(planKey, facts)
		}
	}
	if planHit {
		metrics.PlanCacheHit = true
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
		facts = ipa.Analyze(summaries, planOpts)
		d.planCache.Put(planKey, facts)
		saveDiskPlan(diskCache, planKey, facts)
	}
	ipaEnd := time.Now()
	metrics.StageDurations.IPA = ipaEnd.Sub(ipaStart)
	trace.recordSpan("ipa", "stage3", 3, ipaStart, ipaEnd, map[string]any{
		"plan_cache_hit":        metrics.PlanCacheHit,
		"dep_summaries_decoded": metrics.DepSummariesDecoded,
	})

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

	prep.facts = facts
	prep.reachableOrder = reachableOrder
	prep.spec = applySanitizerCFlags(spec, cfg)
	prep.pkgOverrides = build.PartitionStringOverrides(ldSpec.StringOverrides, entryNode.PkgPath, entryNode.Name == "main", entryPkgPath)
	return prep, nil
}

type stage12Timings struct {
	cgo       time.Duration
	parseType time.Duration
	goir      time.Duration
}

func (d *Driver) compileStage12Package(
	ctx context.Context, cfg build.Config, spec *target.Spec, goTC *toolchain.GoToolchain, diskCache *DiskCache,
	effectiveOverlay map[string][]byte, overlayDigest [32]byte, node *packages.GraphNode, pkgPath string,
	srcDigest, l2Key [32]byte, depExports map[string][]byte, preParsed *parsedNodeFiles, trace *traceRecorder, tid int,
) (*l1Entry, *l2Entry, []diag.Diagnostic, stage12Timings, error) {
	var pkgDiags []diag.Diagnostic
	var timings stage12Timings
	s1Start := time.Now()
	parsed := preParsed
	if parsed == nil || parsed.node != node || parsed.fset == nil || len(parsed.files) != len(node.GoFiles) {
		var perr error
		if parsed, perr = d.parseNodeGoFiles(node, spec, effectiveOverlay); perr != nil {
			if parsed != nil {
				pkgDiags = append(pkgDiags, parsed.diags...)
			}
			return nil, nil, pkgDiags, timings, perr
		}
	}
	pkgDiags = append(pkgDiags, parsed.diags...)
	fset, parsedFiles, rawSources := parsed.fset, parsed.files, parsed.rawSources

	fset, parsedFiles, cgoMeta, cgoDiags, cgoDur, err := d.runStage15CGo(
		ctx, cfg, spec, goTC, diskCache, node, pkgPath, srcDigest, fset, parsedFiles, rawSources, trace, tid,
	)
	timings.cgo = cgoDur
	pkgDiags = append(pkgDiags, cgoDiags...)
	if err != nil {
		return nil, nil, pkgDiags, timings, err
	}

	astFiles := make([]*ast.File, len(parsedFiles))
	fileDirs := make([]*directive.FileDirectives, len(parsedFiles))
	for i, pf := range parsedFiles {
		astFiles[i] = pf.AST
		fileDirs[i] = pf.Directives
	}

	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}

	var fallback gotypes.Importer
	if cgoMeta != nil {
		fallback = d.getGorootSourceImporter(spec, goTC, effectiveOverlay, overlayDigest).newSessionImporter()
	}
	tcfg := &types.Config{
		Target:    spec,
		GoVersion: node.GoVersion,
		Scope:     node.Scope(),
		Importer:  types.ImporterFromExportData(depExports, fallback),
	}
	embeds, err := readEmbedMap(node, effectiveOverlay)
	if err != nil {
		return nil, nil, pkgDiags, timings, fmt.Errorf("dag: read embeds %s: %w", pkgPath, err)
	}
	tpkg, checkErr := tcfg.Check(fset, pkgPath, astFiles, fileDirs, info)
	if tpkg != nil {
		pkgDiags = append(pkgDiags, tpkg.Diagnostics()...)
	}
	if checkErr != nil {
		return nil, nil, pkgDiags, timings, fmt.Errorf("dag: typecheck %s: %w", pkgPath, checkErr)
	}
	s1End := time.Now()
	timings.parseType = s1End.Sub(s1Start)
	if trace != nil {
		trace.recordSpan("stage1:"+pkgPath, "stage1", tid, s1Start, s1End, map[string]any{"pkg": pkgPath})
	}

	var asmSigs map[string]plan9asm.FuncSig
	var asmGoAsmH string
	var asmSymAliases map[string]string
	if len(node.AsmFiles) > 0 {
		asmSigs = plan9asm.ExtractSigs(pkgPath, astFiles, fileDirs, info, spec)
		asmGoAsmH = plan9asm.GenerateGoAsmHeader(tpkg)
		asmSymAliases = plan9asm.ExtractSymAliases(fileDirs)
	}

	l1 := &l1Entry{exportData: tpkg.ExportData(), exportHash: tpkg.ExportHash(), goVersion: node.GoVersion}

	// Stage 2: Canonical GoIR (100% -ldflags -X free).
	s2Start := time.Now()
	gpkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         fileDirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        node.Scope(),
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
		EmbedFiles:   embeds,
		TrimPath:     d.buildNodeTrimPath(cfg.TrimPath, node, goTC),
	}, tpkg, fset, astFiles, info)
	if err != nil {
		return nil, nil, pkgDiags, timings, fmt.Errorf("dag: goir %s: %w", pkgPath, err)
	}
	rawSum := gpkg.Summary()
	if len(node.AsmFiles) > 0 && rawSum.Reach != nil {
		rawSum.Reach.AsmRefs = extractNodeAsmRefs(pkgPath, node, effectiveOverlay, asmSymAliases)
	}
	sumDigest := rawSum.Digest()
	rawSumBytes, err := goir.EncodeRawSummary(rawSum)
	if err != nil {
		return nil, nil, pkgDiags, timings, fmt.Errorf("dag: encode raw summary %s: %w", pkgPath, err)
	}
	saveDiskL2Summary(diskCache, l2Key, rawSumBytes)
	s2End := time.Now()
	timings.goir = s2End.Sub(s2Start)
	if trace != nil {
		trace.recordSpan("stage2:"+pkgPath, "stage2", tid, s2Start, s2End, map[string]any{"pkg": pkgPath})
	}

	l2 := &l2Entry{
		pkgPath:       pkgPath,
		srcDigest:     srcDigest,
		l2Key:         l2Key,
		pkg:           gpkg,
		rawSummary:    rawSum,
		summaryDigest: sumDigest,
		hasPkgInit:    gpkg.Func(pkgPath + ".init").IsDefined(),
		definesMain:   gpkg.Func("main").IsDefined(),
		hasGCRoots:    lower.HasGlobalGCRoots(gpkg),
		hasTypelinks:  lower.HasTypelinks(gpkg),
		goVersion:     node.GoVersion,
		cgoMeta:       cgoMeta,
		hasAsm:        len(node.AsmFiles) > 0,
		asmSigs:       asmSigs,
		asmGoAsmH:     asmGoAsmH,
		asmSymAliases: asmSymAliases,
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
	node := prep.nodeByPkg[pkgPath]
	if node == nil {
		l2.pkgMu.Unlock()
		return nil, fmt.Errorf("dag: missing graph node for %s", pkgPath)
	}
	_, builtL2, _, _, err := d.compileStage12Package(ctx, cfg, prep.spec, prep.goTC, diskCache, prep.effectiveOverlay, prep.overlayDigest, node, pkgPath, l2.srcDigest, l2.l2Key, prep.depExportsFor(pkgPath), nil, nil, 0)
	if err != nil {
		l2.pkgMu.Unlock()
		return nil, err
	}
	l2.pkg = builtL2.pkg
	if l2.rawSummary == nil {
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
	saveDiskL2ExportIR(diskCache, l2Key, pkg)
	return pkg, nil
}

// loadExportGoIR returns a frozen *goir.Package for cross-package Stage 4
// BodyReader lookups, preferring in-memory/on-disk L2 exported-bodies snapshots.
func (d *Driver) loadExportGoIR(ctx context.Context, cfg build.Config, prep *preparedBuild, pkgPath string, diskCache *DiskCache) (*goir.Package, error) {
	l2 := prep.l2ByPkg[pkgPath]
	if l2 == nil {
		return nil, fmt.Errorf("dag: missing l2Entry for %s", pkgPath)
	}
	l2.pkgMu.Lock()
	p := l2.pkg
	if p == nil {
		p = l2.exportPkg
	}
	l2.pkgMu.Unlock()
	if p != nil {
		return p, nil
	}
	if exp, ok := loadDiskL2ExportIR(diskCache, l2.l2Key); ok {
		l2.pkgMu.Lock()
		if l2.exportPkg == nil {
			l2.exportPkg = exp
		}
		p := l2.exportPkg
		l2.pkgMu.Unlock()
		return p, nil
	}
	return d.materializeGoIR(ctx, cfg, prep, pkgPath, diskCache)
}

func (d *Driver) loadRawSummary(ctx context.Context, cfg build.Config, prep *preparedBuild, pkgPath string, diskCache *DiskCache) (*goir.RawSummary, error) {
	l2 := prep.l2ByPkg[pkgPath]
	if l2 == nil {
		return nil, fmt.Errorf("dag: missing l2Entry for %s", pkgPath)
	}
	l2.pkgMu.Lock()
	rs := l2.rawSummary
	l2.rawSummary = nil
	l2.pkgMu.Unlock()
	if rs != nil {
		return rs, nil
	}
	if decoded, ok, err := decodeDiskL2Summary(diskCache, l2.l2Key); ok {
		if err != nil {
			return nil, fmt.Errorf("dag: decode raw summary %s: %w", pkgPath, err)
		}
		return decoded, nil
	}
	if _, err := d.materializeGoIR(ctx, cfg, prep, pkgPath, diskCache); err != nil {
		return nil, err
	}
	l2.pkgMu.Lock()
	rs = l2.rawSummary
	l2.rawSummary = nil
	l2.pkgMu.Unlock()
	if rs == nil {
		return nil, fmt.Errorf("dag: missing raw summary for %s", pkgPath)
	}
	return rs, nil
}
