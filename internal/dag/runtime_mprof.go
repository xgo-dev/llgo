package dag

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func shouldPruneRuntimeMemProfile(cfg build.Config, spec *target.Spec, facts *ipa.ProgramFacts) bool {
	if cfg.Mode != build.ModeExe || spec == nil || spec.IsFreestanding() || facts == nil {
		return false
	}
	return !facts.UsesMemProfile()
}

func userOverlayTouchesDir(user map[string][]byte, dirs ...string) bool {
	if len(user) == 0 {
		return false
	}
	for k := range user {
		kDir := filepath.Clean(filepath.Dir(k))
		for _, dir := range dirs {
			if dir != "" && kDir == filepath.Clean(dir) {
				return true
			}
		}
	}
	return false
}

// canSpeculativelyPruneRuntimeMemProfile reports whether a fresh closed-world
// executable build should start with the MemProfile-pruned runtime overlay so
// ordinary executables compile runtime Stage 1+2 once instead of twice.
func canSpeculativelyPruneRuntimeMemProfile(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	preloaded *packages.Graph,
	userOverlay map[string][]byte,
) bool {
	if preloaded != nil || isTestBuildMode(ctx) || cfg.Mode != build.ModeExe {
		return false
	}
	if spec == nil || spec.IsFreestanding() || goTC == nil || goTC.GOROOT == "" {
		return false
	}
	rtOverlayDir := filepath.Clean(filepath.Join(goTC.GOROOT, "src", "runtime"))
	return !userOverlayTouchesDir(userOverlay, rtOverlayDir)
}

func graphLikelyUsesMemProfile(graph *packages.Graph, entryNode *packages.GraphNode) bool {
	if graph == nil {
		return false
	}
	if entryNode != nil && entryNode.PkgPath == "runtime" {
		return true
	}
	for _, n := range graph.Nodes {
		if n == nil {
			continue
		}
		if n.PkgPath == "runtime/pprof" || n.PkgPath == "plugin" {
			return true
		}
	}
	return false
}

func rewriteRuntimeGoFilesForOverlay(
	origGoFiles []string,
	rtOverlayDir string,
	prevIndex *overlayIndex,
	nextOverlay map[string][]byte,
	nextIndex *overlayIndex,
) []string {
	seen := make(map[string]bool, len(origGoFiles)+2)
	goFiles := make([]string, 0, len(origGoFiles))
	for _, gf := range origGoFiles {
		if data, inPrev := prevIndex.lookup(gf, nil); inPrev && data != nil {
			if next, inNext := nextIndex.lookup(gf, nil); !inNext || next == nil {
				continue
			}
		}
		goFiles = append(goFiles, gf)
		seen[filepath.Clean(gf)] = true
	}
	for k, v := range nextOverlay {
		if v == nil || !strings.HasSuffix(k, ".go") {
			continue
		}
		clean := filepath.Clean(k)
		if filepath.Dir(clean) == rtOverlayDir && !seen[clean] {
			goFiles = append(goFiles, k)
			seen[clean] = true
		}
	}
	slices.Sort(goFiles)
	return goFiles
}

// switchRuntimeMemProfileVariant switches package "runtime" between the full
// and MemProfile-pruned overlay variants when IPA proves the initially selected
// variant differs from wantDisableMProf. Returns changed=true when prep's
// runtime L2 entry was updated.
func (d *Driver) switchRuntimeMemProfileVariant(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	prep *preparedBuild,
	diskCache *DiskCache,
	effectiveTags []string,
	wantDisableMProf bool,
	trace *traceRecorder,
) (bool, error) {
	origRTNode := prep.nodeByPkg["runtime"]
	if origRTNode == nil || prep.goTC == nil || prep.goTC.GOROOT == "" {
		return false, nil
	}
	rtOverlayDir := filepath.Clean(filepath.Join(prep.goTC.GOROOT, "src", "runtime"))
	userOv := prep.userOverlay
	if userOv == nil {
		userOv = cfg.Overlay
	}
	if userOverlayTouchesDir(userOv, rtOverlayDir, origRTNode.Dir) {
		return false, nil
	}
	nextOverlay, nextIndex, err := d.effectiveOverlayWithIndex(
		spec, prep.goTC, prep.rtCap.GCName, prep.rtCap.SchedName, cfg.SanitizerEnabled(), cfg.BuildTags, wantDisableMProf, userOv,
	)
	if err != nil {
		return false, err
	}
	goFiles := rewriteRuntimeGoFilesForOverlay(origRTNode.GoFiles, rtOverlayDir, prep.overlayIndex, nextOverlay, nextIndex)
	if slices.Equal(goFiles, origRTNode.GoFiles) {
		return false, nil
	}

	rtNode := *origRTNode
	rtNode.GoFiles = goFiles

	srcDigest, srcBytes, err := d.computeNodeSourceDigestWithIndex(&rtNode, "runtime", spec, prep.goTC, effectiveTags, nextIndex)
	if err != nil {
		return false, fmt.Errorf("dag: digest runtime memprofile variant: %w", err)
	}
	srcDigest, err = mixBuildOptionsDigest(srcDigest, cfg)
	if err != nil {
		return false, fmt.Errorf("dag: digest runtime memprofile build options: %w", err)
	}
	transDeps := prep.transDepsByPkg["runtime"]
	depExportHashes := make([][32]byte, 0, len(transDeps))
	for _, depPkgPath := range transDeps {
		if depL1 := prep.l1ByPkg[depPkgPath]; depL1 != nil {
			depExportHashes = append(depExportHashes, depL1.exportHash)
		}
	}
	nextL2Key := mixL2InlineCostKey(computeL2CacheKey(srcDigest, depExportHashes, cfg.TrimPath, rtNode.PkgPath, rtNode.Dir), compiler.PGOInlineCostLimit(spec, "runtime"))

	useMemCache := d.usesDriverMemCache(cfg, diskCache)
	var nextL2 *l2Entry
	if cached, ok := d.l2Cache.Get(nextL2Key); ok && useMemCache {
		nextL2 = cached
	} else if diskL2, ok := loadDiskL2Index(diskCache, nextL2Key); ok {
		nextL2 = newL2EntryFromDisk("runtime", srcDigest, nextL2Key, diskL2)
		if nextL2.srcBytes <= 0 {
			nextL2.srcBytes = srcBytes
		}
		if useMemCache {
			d.l2Cache.Put(nextL2Key, nextL2, 1024)
		}
	} else {
		var releaseCPU func()
		if pool := buildWorkerPoolFrom(ctx); pool != nil && pool.cpuSem != nil {
			var aerr error
			releaseCPU, aerr = pool.cpuSem.Acquire(ctx, packCPUPriority(cpuPrioFront, 0, max(srcBytes*8, 16<<10)))
			if aerr != nil {
				return false, aerr
			}
		}
		lane := trace.acquireLane()
		_, builtL2, _, _, cerr := d.compileStage12Package(
			ctx, cfg, spec, prep.goTC, diskCache, prep.diskWriter, nextOverlay, nextIndex,
			&rtNode, "runtime", srcDigest, nextL2Key, srcBytes, prep.depExportLookupFor("runtime"), nil, trace, lane,
		)
		trace.releaseLane(lane)
		if releaseCPU != nil {
			releaseCPU()
		}
		if cerr != nil {
			return false, cerr
		}
		pkg := builtL2.pkg
		if useMemCache {
			d.l2Cache.Put(nextL2Key, builtL2, estimateGoIRBytes(pkg)+4096)
		}
		enqueueSaveDiskL1L2(prep.diskWriter, diskCache, [32]byte{}, nextL2Key, nil, builtL2, pkg)
		nextL2 = builtL2
	}

	if origL2 := prep.l2ByPkg["runtime"]; origL2 != nil && origL2 != nextL2 && origL2.hasExportBackup() {
		origL2.releaseFullPkg()
	}
	prep.effectiveOverlay = nextOverlay
	prep.overlayIndex = nextIndex
	prep.nodeByPkg["runtime"] = &rtNode
	prep.l2ByPkg["runtime"] = nextL2
	return true, nil
}

// maybeDisableSpeculativeMProfPreStage12 switches a speculatively
// MemProfile-pruned runtime node back to the full MemProfile overlay BEFORE
// Stage 1+2 compiles runtime whenever the loaded graph imports runtime/pprof
// or plugin or builds package runtime directly, avoiding a double compile.
func (d *Driver) maybeDisableSpeculativeMProfPreStage12(
	cfg build.Config,
	spec *target.Spec,
	rtCap rtcontract.RuntimeCapability,
	goTC *toolchain.GoToolchain,
	graph *packages.Graph,
	entryNode *packages.GraphNode,
	topo []*packages.GraphNode,
	nodeByPkg map[string]*packages.GraphNode,
	idxByPkg map[string]int,
	userOverlay map[string][]byte,
	effectiveOverlay map[string][]byte,
	ovIndex *overlayIndex,
	currentDisableMProf bool,
) (map[string][]byte, *overlayIndex, bool, error) {
	if !currentDisableMProf || !graphLikelyUsesMemProfile(graph, entryNode) {
		return effectiveOverlay, ovIndex, currentDisableMProf, nil
	}
	origRTNode := nodeByPkg["runtime"]
	if origRTNode == nil || goTC == nil || goTC.GOROOT == "" {
		return effectiveOverlay, ovIndex, false, nil
	}
	fullOv, fullIdx, err := d.effectiveOverlayWithIndex(
		spec, goTC, rtCap.GCName, rtCap.SchedName, cfg.SanitizerEnabled(), cfg.BuildTags, false, userOverlay,
	)
	if err != nil {
		return nil, nil, false, err
	}
	rtOverlayDir := filepath.Clean(filepath.Join(goTC.GOROOT, "src", "runtime"))
	goFiles := rewriteRuntimeGoFilesForOverlay(origRTNode.GoFiles, rtOverlayDir, ovIndex, fullOv, fullIdx)
	if !slices.Equal(goFiles, origRTNode.GoFiles) {
		rtNode := *origRTNode
		rtNode.GoFiles = goFiles
		nodeByPkg["runtime"] = &rtNode
		if rtIdx, ok := idxByPkg["runtime"]; ok && rtIdx >= 0 && rtIdx < len(topo) {
			topo[rtIdx] = &rtNode
		}
	}
	return fullOv, fullIdx, false, nil
}

// syncRuntimeMemProfileVariantAndIPA aligns package "runtime" with IPA's exact
// UsesMemProfile decision. On ordinary closed-world executable builds started
// with disableMemProfile=true, wantDisableMProf == currentDisableMProf and this
// returns immediately with zero extra overlay/digest/Stage12 work. If a build
// started pruned and IPA proves MemProfile is directly reachable (without
// importing runtime/pprof), it switches to the full runtime overlay and reruns
// IPA so ProgramFacts accurately covers gcMProf* functions.
func (d *Driver) syncRuntimeMemProfileVariantAndIPA(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	prep *preparedBuild,
	diskCache *DiskCache,
	sched *Scheduler,
	effectiveTags []string,
	currentDisableMProf bool,
	trace *traceRecorder,
) error {
	wantDisableMProf := shouldPruneRuntimeMemProfile(cfg, spec, prep.facts)
	runtimeIsPruned := func() bool {
		if !wantDisableMProf {
			return false
		}
		origRTNode := prep.nodeByPkg["runtime"]
		if origRTNode == nil {
			// Freestanding synthetic runtime units (pprof_mprof_stub.go) always
			// disable MemProfile sampling.
			return true
		}
		if prep.goTC == nil || prep.goTC.GOROOT == "" {
			return false
		}
		rtOverlayDir := filepath.Clean(filepath.Join(prep.goTC.GOROOT, "src", "runtime"))
		userOv := prep.userOverlay
		if userOv == nil {
			userOv = cfg.Overlay
		}
		return !userOverlayTouchesDir(userOv, rtOverlayDir, origRTNode.Dir)
	}
	if wantDisableMProf == currentDisableMProf {
		prep.memProfilePruned = runtimeIsPruned()
		return nil
	}
	changed, err := d.switchRuntimeMemProfileVariant(
		ctx, cfg, spec, prep, diskCache, effectiveTags, wantDisableMProf, trace,
	)
	if err != nil {
		return err
	}
	prep.memProfilePruned = runtimeIsPruned()
	if !changed || wantDisableMProf {
		return nil
	}
	// Switched pruned -> full MemProfile runtime: rerun Stage 3 IPA against
	// the full runtime RawSummary so ProgramFacts reflects gcMProf* reachability.
	depDigests := make(map[string][32]byte, max(len(prep.topo)-1, 0))
	for _, node := range prep.topo {
		p := prep.pkgPathByID[node.ID]
		if p != prep.entryPkgPath {
			depDigests[p] = prep.l2ByPkg[p].summaryDigest
		}
	}
	planKey := ipa.PlanKey(depDigests, prep.l2ByPkg[prep.entryPkgPath].summaryDigest, prep.planOpts)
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
	if !planHit {
		summaries := make([]*goir.RawSummary, len(prep.topo))
		tasks := make([]func(context.Context) error, len(prep.topo))
		for i, node := range prep.topo {
			idx := i
			p := prep.pkgPathByID[node.ID]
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
			return err
		}
		result, ipaErr := d.compilerAPI().AnalyzeProgram(ctx, &compiler.AnalyzeRequest{
			Summaries: summaries, Options: prep.planOpts,
		})
		if ipaErr != nil {
			return fmt.Errorf("dag: analyze (full memprofile): %w", ipaErr)
		}
		if result == nil || result.Facts == nil {
			return fmt.Errorf("dag: analyze (full memprofile): compiler returned no facts")
		}
		facts = result.Facts
		if useMemCache {
			d.planCache.Put(planKey, facts)
		}
		enqueueSaveDiskPlan(prep.diskWriter, diskCache, planKey, result)
	}
	reachableOrder := make([]string, 0, len(prep.topo))
	for _, node := range prep.topo {
		p := prep.pkgPathByID[node.ID]
		if p == prep.entryPkgPath {
			reachableOrder = append(reachableOrder, p)
			continue
		}
		if pf, ok := facts.PkgFacts(p); !ok || pf.Reachable {
			reachableOrder = append(reachableOrder, p)
		}
	}
	prep.facts = facts
	if planRef.Path != "" {
		prep.factsEncoding = compiler.NewFactsEncodingWithFile(facts, planRef.Path, planRef.Digest)
	} else {
		prep.factsEncoding = compiler.NewFactsEncoding(facts)
	}
	prep.reachableOrder = reachableOrder
	return nil
}
