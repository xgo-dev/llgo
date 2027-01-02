package dag

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/toolchain"
)

// BuildNonMainPackages compiles non-main library root packages using the
// driver's full L1/L2/L3/L4 cache pipeline (including CGo preambles and sibling
// native sources) without linking an executable. When cfg.OutputPath is set, it
// writes a static archive (.a) at the resolved path (or <dir>/<pkg>.a when -o
// targets a directory).
func (d *Driver) BuildNonMainPackages(
	ctx context.Context,
	cfg build.Config,
	preloaded *packages.Graph,
	patterns ...string,
) (*BuildMetrics, error) {
	if d == nil || d.closed.Load() {
		return nil, errors.New("dag: driver is nil or closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateBuildConfig(cfg); err != nil {
		return nil, err
	}
	defer pushBuildVerifyIR(cfg.VerifyIR)()

	if preloaded == nil {
		var err error
		preloaded, err = d.LoadPackageGraph(cfg, patterns...)
		if err != nil {
			return nil, err
		}
	}
	roots := make([]*packages.GraphNode, 0, len(preloaded.Roots))
	for _, r := range preloaded.Roots {
		if r != nil {
			roots = append(roots, r)
		}
	}
	if len(roots) == 0 {
		return nil, errors.New("dag: pattern matched zero packages")
	}

	outPaths, err := resolveNonMainOutputPaths(cfg, roots)
	if err != nil {
		return nil, err
	}

	totalStart := time.Now()
	agg := &BuildMetrics{
		CompilerStats: new(compiler.ExecStats),
		PlanCacheHit:  true,
	}
	for i, root := range roots {
		sub := subgraphForRoot(preloaded, root)
		m, berr := d.buildSingleNonMainRoot(ctx, cfg, sub, outPaths[i], patterns)
		if berr != nil {
			return agg, berr
		}
		mergeBuildMetrics(agg, m)
	}
	agg.StageDurations.Total = time.Since(totalStart)
	d.setLastMetrics(agg)
	return agg, nil
}

func resolveNonMainOutputPaths(cfg build.Config, roots []*packages.GraphNode) ([]string, error) {
	out := make([]string, len(roots))
	rawOut := strings.TrimSpace(cfg.OutputPath)
	if rawOut == "" || rawOut == os.DevNull || strings.EqualFold(rawOut, os.DevNull) {
		return out, nil
	}
	resolved := rawOut
	if !filepath.IsAbs(resolved) && strings.TrimSpace(cfg.Dir) != "" {
		resolved = filepath.Join(cfg.Dir, resolved)
	}
	absOut, err := filepath.Abs(resolved)
	if err != nil {
		return nil, fmt.Errorf("dag: resolve output path %q: %w", rawOut, err)
	}
	hasTrailingSep := strings.HasSuffix(rawOut, "/") ||
		(filepath.Separator != '/' && strings.HasSuffix(rawOut, string(filepath.Separator)))
	info, statErr := os.Stat(absOut)
	isDir := hasTrailingSep || (statErr == nil && info.IsDir())
	if !isDir {
		if len(roots) > 1 {
			return nil, fmt.Errorf("dag: cannot write multiple non-main packages to non-directory output %q", rawOut)
		}
		out[0] = absOut
		return out, nil
	}
	if err := os.MkdirAll(absOut, 0o755); err != nil {
		return nil, fmt.Errorf("dag: create output directory %q: %w", absOut, err)
	}
	for i, r := range roots {
		out[i] = filepath.Join(absOut, nonMainArchiveName(r))
	}
	return out, nil
}

func nonMainArchiveName(root *packages.GraphNode) string {
	name := ""
	if root != nil {
		if root.Name != "" {
			name = root.Name
		} else if base := filepath.Base(root.Dir); base != "" && base != "." && base != string(filepath.Separator) {
			name = base
		}
	}
	if name == "" {
		name = "pkg"
	}
	return name + ".a"
}

func subgraphForRoot(g *packages.Graph, root *packages.GraphNode) *packages.Graph {
	nodes := make(map[string]*packages.GraphNode)
	var visit func(n *packages.GraphNode)
	visit = func(n *packages.GraphNode) {
		if n == nil {
			return
		}
		if _, seen := nodes[n.ID]; seen {
			return
		}
		nodes[n.ID] = n
		for _, impID := range n.Imports {
			visit(g.Nodes[impID])
		}
	}
	visit(root)
	return &packages.Graph{
		Roots: []*packages.GraphNode{root},
		Nodes: nodes,
	}
}

func (d *Driver) buildSingleNonMainRoot(
	ctx context.Context,
	cfg build.Config,
	graph *packages.Graph,
	archiveOutPath string,
	patterns []string,
) (*BuildMetrics, error) {
	totalStart := time.Now()
	metrics := &BuildMetrics{CompilerStats: new(compiler.ExecStats)}
	ctx = compiler.WithExecStats(ctx, metrics.CompilerStats)

	diskCache, err := d.effectiveDiskCacheForConfig(cfg)
	if err != nil {
		return metrics, err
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
	trace := newTraceRecorderWithLanes(cfg.DebugTrace != "", sched.maxWorkers)

	prepared, err := d.prepareFrontendAndIPAWithGraph(ctx, cfg, patterns, graph, diskCache, diskWriter, sched, metrics, trace)
	if err != nil {
		return metrics, err
	}
	diskWriter.Go(func() { _ = d.statIndex.SaveFile(statIndexPath) })
	cfg.OptLevel = prepared.optLevel
	if err := build.ValidatePCLNConfig(prepared.spec, cfg.Mode, cfg.PCLNMode, cfg.PCLNLoad, cfg.LTO, false); err != nil {
		return metrics, err
	}
	if err := build.ValidateDebugArtifactConfig(prepared.spec, cfg.Mode, cfg.DebugArtifact, prepared.ldSpec, false); err != nil {
		return metrics, err
	}
	effDbg := effectiveBuildDebugInfo(prepared.spec, cfg, prepared.ldSpec, false)

	gcProf, gcName := prepared.rtCap.GCProfile, prepared.rtCap.GCName
	coroMode := coroModeFromCapability(prepared.rtCap)
	ltoEnabled, err := parseLTOMode(cfg.LTO)
	if err != nil {
		return metrics, err
	}
	disableShrinkWrap := shouldDisableShrinkWrap(prepared)
	ltoEnabled = effectiveLTOForShrinkWrap(cfg, ltoEnabled, disableShrinkWrap)
	baseCodegenCfg := computeCodegenConfigDigestWithPGO(prepared.spec, cfg, gcName, coroMode, prepared.pgoDigest, prepared.disableDStack)
	baseCodegenCfg = mixCodegenFaultOpts(baseCodegenCfg, disableShrinkWrap, shouldEnableAsyncUnwind(prepared))
	baseCodegenCfg = d.compilerKey(baseCodegenCfg)
	backendOpts := makeBackendOptions(prepared.spec, cfg, ltoEnabled, false, true)
	applyPreparedFaultBackendOpts(&backendOpts, prepared)

	pkgRefs, err := d.compileReachableCGUs(ctx, cfg, prepared, diskCache, sched, pool.cpuSem, gcProf, coroMode, baseCodegenCfg, backendOpts, metrics, trace)
	if err != nil {
		return metrics, err
	}

	needNativeTC := archiveOutPath != ""
	if !needNativeTC {
		for _, pkgPath := range prepared.reachableOrder {
			l2 := prepared.l2ByPkg[pkgPath]
			node := prepared.nodeByPkg[pkgPath]
			if (l2 != nil && l2.cgoMeta != nil && len(l2.cgoMeta.companionC) > 0) ||
				(node != nil && len(node.NativeFiles) > 0) {
				needNativeTC = true
				break
			}
		}
	}
	var nativeTC *toolchain.NativeToolchain
	if needNativeTC {
		nativeTC, err = d.resolveNativeToolchain(cfg, prepared.spec, diskCache.Dir())
		if err != nil {
			return metrics, err
		}
	}

	libc, err := resolveBaremetalLibc(prepared.spec, cfg, nativeTC)
	if err != nil {
		return metrics, err
	}

	nativeRefsByPkg := make(map[string][]ArtifactRef)
	forceNativeNoLTO := shouldForceNativeNoLTO(ltoEnabled, disableShrinkWrap)
	for _, pkgPath := range prepared.reachableOrder {
		l2 := prepared.l2ByPkg[pkgPath]
		var cm *cgoPkgMeta
		if l2 != nil && l2.cgoMeta != nil {
			cm = l2.cgoMeta
			if len(cm.companionC) > 0 {
				compRefs, cerr := d.getOrBuildCgoPreambleObjects(ctx, diskCache, prepared.spec, nativeTC, pkgPath, cm, cfg.TrimPath, disableShrinkWrap, forceNativeNoLTO)
				if cerr != nil {
					return metrics, cerr
				}
				nativeRefsByPkg[pkgPath] = append(nativeRefsByPkg[pkgPath], compRefs...)
			}
		}
		if node := prepared.nodeByPkg[pkgPath]; node != nil && len(node.NativeFiles) > 0 {
			natRefs, nerr := d.getOrBuildSiblingNativeObjects(ctx, diskCache, prepared.spec, nativeTC, node, cm, prepared.effectiveOverlay, effDbg, cfg.TrimPath, disableShrinkWrap, forceNativeNoLTO, libc.CFlags)
			if nerr != nil {
				return metrics, nerr
			}
			nativeRefsByPkg[pkgPath] = append(nativeRefsByPkg[pkgPath], natRefs...)
		}
	}

	rootPkgPath := prepared.entryPkgPath
	spec := prepared.spec
	releaseAllL2Pkgs(prepared)
	releasePreparedForLink(prepared)

	if archiveOutPath != "" {
		linkStart := time.Now()
		artifactKind := linker.InputObject
		if ltoEnabled {
			artifactKind = linker.InputBitcode
		}
		rootGoRefs := pkgRefs[rootPkgPath]
		rootNatRefs := nativeRefsByPkg[rootPkgPath]
		inputs := make([]linker.Input, 0, len(rootGoRefs)+len(rootNatRefs))
		inputDigests := make([][32]byte, 0, len(rootGoRefs)+len(rootNatRefs))
		for _, ref := range rootGoRefs {
			inputs = append(inputs, linker.Input{Path: ref.Path, Kind: artifactKind})
			inputDigests = append(inputDigests, ref.Digest)
		}
		for _, ref := range rootNatRefs {
			inputs = append(inputs, linker.Input{Path: ref.Path, Kind: linker.InputObject})
			inputDigests = append(inputDigests, ref.Digest)
		}
		if len(inputs) == 0 {
			return metrics, fmt.Errorf("dag: package %s produced no compiled objects for %q", rootPkgPath, archiveOutPath)
		}
		linkCfg := linker.Config{
			Target:    spec,
			Tools:     nativeTC,
			Output:    archiveOutPath,
			WorkDir:   cfg.Dir,
			BuildMode: linker.BuildModeCArchive,
			Archiver:  resolveNonMainArchiver(nativeTC, ltoEnabled),
			Inputs:    inputs,
		}
		linkPlan, perr := linker.PlanLink(linkCfg)
		if perr != nil {
			return metrics, perr
		}
		linkKey := LinkKey(linker.ConfigDigest(linkPlan), inputDigests)

		relinked, outSize, aerr := d.archiveNonMainObjects(ctx, diskCache, diskWriter, pool, cfg.ForceRebuild, linkCfg, linkPlan, linkKey)
		if aerr != nil {
			return metrics, aerr
		}
		metrics.Relinked = relinked
		metrics.ArtifactSizeBytes = outSize
		metrics.StageDurations.Link = time.Since(linkStart)
	}

	diskWriter.Go(func() { _ = d.statIndex.SaveFile(statIndexPath) })
	diskWriter.Close()
	diskCache.FlushRemote()
	cacheStatsAfter := diskCache.Stats()
	metrics.SysrootHits = cacheStatsAfter.SysrootHits - cacheStatsBefore.SysrootHits
	metrics.RemoteHits = cacheStatsAfter.RemoteHits - cacheStatsBefore.RemoteHits
	metrics.RemotePuts = cacheStatsAfter.RemotePuts - cacheStatsBefore.RemotePuts
	metrics.RemoteErrors = cacheStatsAfter.RemoteErrors - cacheStatsBefore.RemoteErrors
	metrics.StageDurations.Total = time.Since(totalStart)
	if err := trace.writeFile(cfg.DebugTrace); err != nil {
		return metrics, err
	}
	return metrics, nil
}

func resolveNonMainArchiver(nativeTC *toolchain.NativeToolchain, ltoEnabled bool) string {
	if !ltoEnabled || nativeTC == nil {
		return ""
	}
	names := []string{"llvm-ar"}
	if runtime.GOOS == "windows" {
		names = []string{"llvm-ar.exe", "llvm-ar"}
	}
	for _, toolPath := range []string{nativeTC.Clang, nativeTC.LLVMConfig} {
		if toolPath == "" {
			continue
		}
		dir := filepath.Dir(toolPath)
		for _, name := range names {
			cand := filepath.Join(dir, name)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand
			}
		}
	}
	return ""
}

func (d *Driver) archiveNonMainObjects(
	ctx context.Context,
	diskCache *DiskCache,
	diskWriter *asyncDiskWriter,
	pool *buildWorkerPool,
	forceRebuild bool,
	linkCfg linker.Config,
	linkPlan *linker.Plan,
	linkKey [32]byte,
) (relinked bool, size int64, err error) {
	outPath := linkCfg.Output
	if !forceRebuild && diskCache != nil {
		if ref, hit, gerr := diskCache.Get(linkKey); gerr == nil && hit {
			if !fileMatchesDigestWithStat(d.statIndex, outPath, ref.Digest, ref.Size) {
				if err := PublishFromFile(outPath, ref.Path, 0o644); err != nil {
					return false, 0, fmt.Errorf("dag: restore cached archive %q: %w", outPath, err)
				}
				d.statIndex.Invalidate(outPath)
			}
			return false, ref.Size, nil
		}
	}
	releaseLinkSlot, err := d.acquireLinkSlot(ctx, pool)
	if err != nil {
		return false, 0, err
	}
	defer releaseLinkSlot()

	linkRes, err := linker.LinkWithPlan(ctx, linkCfg, linkPlan)
	if err != nil {
		return false, 0, err
	}
	d.statIndex.Invalidate(outPath)
	if diskCache != nil {
		digest := linkRes.OutputDigest
		outSize := linkRes.OutputSize
		diskWriter.Go(func() {
			_, _ = diskCache.PutFileWithDigest(linkKey, digest, outPath, outSize)
		})
	}
	return true, linkRes.OutputSize, nil
}

func mergeBuildMetrics(dst, src *BuildMetrics) {
	if dst == nil || src == nil {
		return
	}
	if !src.PlanCacheHit {
		dst.PlanCacheHit = false
	}
	dst.DepSummariesDecoded += src.DepSummariesDecoded
	dst.PackagesLoaded += src.PackagesLoaded
	dst.PackagesCompiledStage2 += src.PackagesCompiledStage2
	dst.SpecializeRewrites += src.SpecializeRewrites
	dst.SpecializePackagesPruned += src.SpecializePackagesPruned
	dst.CGUsRebuilt += src.CGUsRebuilt
	dst.CGUsCacheHit += src.CGUsCacheHit
	dst.Relinked = dst.Relinked || src.Relinked
	dst.ArtifactSizeBytes += src.ArtifactSizeBytes
	dst.SysrootHits += src.SysrootHits
	dst.RemoteHits += src.RemoteHits
	dst.RemotePuts += src.RemotePuts
	dst.RemoteErrors += src.RemoteErrors
	dst.StageDurations.Load += src.StageDurations.Load
	dst.StageDurations.Specialize += src.StageDurations.Specialize
	dst.StageDurations.CGo += src.StageDurations.CGo
	dst.StageDurations.ParseTypecheck += src.StageDurations.ParseTypecheck
	dst.StageDurations.GoIR += src.StageDurations.GoIR
	dst.StageDurations.IPA += src.StageDurations.IPA
	dst.StageDurations.MidEnd += src.StageDurations.MidEnd
	dst.StageDurations.Lower += src.StageDurations.Lower
	dst.StageDurations.Plan9Asm += src.StageDurations.Plan9Asm
	dst.StageDurations.LLVM += src.StageDurations.LLVM
	dst.StageDurations.Link += src.StageDurations.Link
	dst.StageDurations.CodegenOverhead += src.StageDurations.CodegenOverhead
	if dst.CompilerStats != nil && src.CompilerStats != nil {
		dst.CompilerStats.Processes.Add(src.CompilerStats.Processes.Load())
		dst.CompilerStats.BytesSent.Add(src.CompilerStats.BytesSent.Load())
		dst.CompilerStats.BytesReceived.Add(src.CompilerStats.BytesReceived.Load())
		dst.CompilerStats.SpawnNanos.Add(src.CompilerStats.SpawnNanos.Load())
	}
}
