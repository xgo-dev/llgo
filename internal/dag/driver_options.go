package dag

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/token"
	"go/version"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/cover"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// Resolve the environment once, before looking up objects or starting
// workers. Lowering and replay must use the same value as the cache key.
func disableDStackForBuild(spec *target.Spec, mode compiler.CoroMode) bool {
	return mode != compiler.CoroStackless || spec.IsFreestanding() || spec.GOARCH == "wasm" ||
		spec.GOOS == "wasip1" || spec.GOOS == "js" || spec.WordSize() != 8 || spec.PtrSize() != 8 ||
		os.Getenv("LLGO_NO_DSTACK") != ""
}

type parsedNodeFiles struct {
	node       *packages.GraphNode
	fset       *token.FileSet
	files      []*parser.ParsedFile
	rawSources map[string][]byte
	rawBytes   int64
	diags      []diag.Diagnostic
}

func (d *Driver) parseNodeGoFiles(node *packages.GraphNode, spec *target.Spec, overlay map[string][]byte) (*parsedNodeFiles, error) {
	return d.parseNodeGoFilesCtx(context.Background(), node, spec, overlay)
}

func (d *Driver) parseNodeGoFilesCtx(ctx context.Context, node *packages.GraphNode, spec *target.Spec, overlay map[string][]byte) (*parsedNodeFiles, error) {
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
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return res, err
			}
		}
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

func toLinkerOptLevel(lvl build.OptLevel) string {
	switch lvl {
	case build.OptO0:
		return "O0"
	case build.OptO1:
		return "O1"
	case build.OptO2:
		return "O2"
	case build.OptO3:
		return "O3"
	case build.OptOs:
		return "Os"
	case build.OptOz:
		return "Oz"
	default:
		return ""
	}
}

// pkgReleaseTracker reference-counts live GoIR package consumers during Stage
// 4-6 codegen so each package's frozen *goir.Package is released as soon as
// both its own midend and every importing midend finish, reusing prep.transDepsByPkg.
type pkgReleaseTracker struct {
	prep       *preparedBuild
	remaining  map[string]*atomic.Int32
	hasRuntime bool
}

func newPkgReleaseTracker(prep *preparedBuild) *pkgReleaseTracker {
	if prep == nil || len(prep.reachableOrder) == 0 {
		return nil
	}
	rem := make(map[string]*atomic.Int32, len(prep.reachableOrder))
	for _, p := range prep.reachableOrder {
		c := &atomic.Int32{}
		c.Store(1) // Package's own midend action.
		rem[p] = c
	}
	hasRuntime := rem["runtime"] != nil
	for _, p := range prep.reachableOrder {
		sawRT := p == "runtime"
		for _, dep := range prep.transDepsByPkg[p] {
			if dep == p {
				continue
			}
			if c := rem[dep]; c != nil {
				c.Add(1)
				if dep == "runtime" {
					sawRT = true
				}
			}
		}
		if hasRuntime && !sawRT {
			rem["runtime"].Add(1)
		}
	}
	return &pkgReleaseTracker{prep: prep, remaining: rem, hasRuntime: hasRuntime}
}

func (t *pkgReleaseTracker) done(pkgPath string) {
	if t == nil {
		return
	}
	releaseIfZero := func(p string) {
		if c := t.remaining[p]; c != nil && c.Add(-1) == 0 {
			if l2 := t.prep.l2ByPkg[p]; l2 != nil {
				if t.prep.facts != nil && t.prep.facts.IsSharedStdPkg(p) {
					if l2.exportSaved.Load() {
						l2.releaseFullPkg()
					}
					return
				}
				l2.releasePkg()
			}
		}
	}
	releaseIfZero(pkgPath)
	sawRT := pkgPath == "runtime"
	for _, dep := range t.prep.transDepsByPkg[pkgPath] {
		if dep == pkgPath {
			continue
		}
		releaseIfZero(dep)
		if dep == "runtime" {
			sawRT = true
		}
	}
	if t.hasRuntime && !sawRT {
		releaseIfZero("runtime")
	}
}

func releaseAllL2Pkgs(prep *preparedBuild) {
	if prep == nil {
		return
	}
	for p, l2 := range prep.l2ByPkg {
		if prep.facts != nil && prep.facts.IsSharedStdPkg(p) {
			if l2.exportSaved.Load() {
				l2.releaseFullPkg()
			}
			continue
		}
		l2.releasePkg()
	}
}

func releasePreparedForLink(prep *preparedBuild) {
	if prep == nil {
		return
	}
	releaseAllL2Pkgs(prep)
	prep.l2ByPkg = nil
	prep.facts = nil
	prep.factsEncoding = nil
	prep.nodeByPkg = nil
	prep.transDepsByPkg = nil
	prep.effectiveOverlay = nil
	prep.pkgOverrides = nil
}

func validateBuildConfig(cfg build.Config) error {
	if cfg.ASan && cfg.Race {
		return errors.New("dag: -asan and -race cannot be enabled together")
	}
	if cfg.MSan && (cfg.ASan || cfg.Race) {
		return errors.New("dag: -msan cannot be enabled together with -asan or -race")
	}
	if cfg.PthreadStackSize < 0 {
		return fmt.Errorf("dag: -pthread-stack-size must be >= 0 (got %d)", cfg.PthreadStackSize)
	}
	if !cfg.DebugArtifact.Valid() {
		return fmt.Errorf("dag: invalid debug artifact mode %d", uint8(cfg.DebugArtifact))
	}
	if isBuildCoverEnabled(cfg) {
		if _, err := build.ResolveCoverMode(cfg.CoverMode, cfg.Race); err != nil {
			return fmt.Errorf("dag: %w", err)
		}
	}
	if pgoVal := strings.TrimSpace(cfg.PGOProfile); pgoVal != "" && !strings.EqualFold(pgoVal, "off") && !strings.EqualFold(pgoVal, "auto") {
		if _, _, err := pgo.ResolvePath(pgoVal, cfg.Dir, ""); err != nil {
			return fmt.Errorf("dag: -pgo=%q: %w", cfg.PGOProfile, err)
		}
	}
	if _, err := parseLTOMode(cfg.LTO); err != nil {
		return err
	}
	if !cfg.CRTMode.Valid() {
		return fmt.Errorf("dag: unsupported CRT mode %s", cfg.CRTMode)
	}
	if _, err := build.ParseWindowsCRT(cfg.WindowsCRT); err != nil {
		return fmt.Errorf("dag: %w", err)
	}
	if !cfg.PCLNMode.Valid() {
		return fmt.Errorf("dag: invalid PCLN mode %d", uint8(cfg.PCLNMode))
	}
	if !cfg.PCLNLoad.Valid() {
		return fmt.Errorf("dag: invalid PCLN loading policy %q", cfg.PCLNLoad)
	}
	if err := build.ValidateModMode(cfg.ModMode); err != nil {
		return fmt.Errorf("dag: %w", err)
	}
	if err := build.ValidateGCFlags(cfg.GCFlags); err != nil {
		return fmt.Errorf("dag: %w", err)
	}
	if gv := strings.TrimSpace(cfg.GoVersion); gv != "" && !version.IsValid(gv) {
		return fmt.Errorf("dag: invalid Go language version %q", cfg.GoVersion)
	}
	if cfg.Target != nil && !cfg.Target.IsEmpty() {
		if _, err := resolveRuntimeCapability(cfg.Target, cfg.GCProfile, cfg.CoroMode); err != nil {
			return err
		}
	} else if err := rtcontract.ValidateRuntimeModeSyntax(cfg.GCProfile, cfg.CoroMode); err != nil {
		return fmt.Errorf("dag: %w", err)
	}
	return nil
}

func (d *Driver) effectiveDiskCacheForConfig(cfg build.Config) (*DiskCache, error) {
	clean := strings.TrimSpace(cfg.CacheDir)
	if clean == "" {
		clean = d.diskCache.Dir()
	} else {
		clean = filepath.Clean(clean)
	}
	if !cfg.ForceRebuild && clean == d.diskCache.Dir() {
		return d.diskCache, nil
	}
	return OpenDiskCache(clean, DiskCacheOptions{
		Verify:         d.diskCache.Verify(),
		BypassReads:    cfg.ForceRebuild,
		ReadOnlyLayers: d.diskCache.ReadOnlyLayers(),
		Remote:         d.diskCache.Remote(),
		RemoteReadOnly: d.diskCache.RemoteReadOnly(),
	})
}

func (d *Driver) usesDriverMemCache(cfg build.Config, diskCache *DiskCache) bool {
	return !cfg.ForceRebuild && (diskCache == nil || diskCache == d.diskCache)
}

func (d *Driver) doObjFlight(diskCache *DiskCache, key [32]byte, fn func() (ArtifactRef, error)) (ArtifactRef, error) {
	if diskCache != nil && diskCache != d.diskCache {
		key = deriveDiskKey(diskCache.Dir(), key)
	}
	return d.objFlight.Do(key, fn)
}

func effectiveUserOverlay(cfg build.Config) (map[string][]byte, error) {
	if strings.TrimSpace(cfg.OverlayFile) == "" {
		return cfg.Overlay, nil
	}
	fromFile, err := build.LoadOverlayFile(cfg.Dir, cfg.OverlayFile)
	if err != nil {
		return nil, err
	}
	return build.MergeOverlay(fromFile, cfg.Overlay), nil
}

func applyEffectiveGoVersion(node *packages.GraphNode, cfg build.Config) *packages.GraphNode {
	gv := strings.TrimSpace(cfg.GoVersion)
	if node == nil || gv == "" || node.IsStd() || node.GoVersion == gv {
		return node
	}
	cp := *node
	cp.GoVersion = gv
	return &cp
}

func resolveConfigFilePath(dir, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) && strings.TrimSpace(dir) != "" {
		p = filepath.Join(dir, p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

// mixBuildOptionsDigest folds module-resolution build flags into a package
// source digest. Per-package overlay files are already hashed individually in
// computeNodeSourceDigestWithIndex, so -overlay never invalidates untouched
// packages globally.
func mixBuildOptionsDigest(base [32]byte, cfg build.Config) ([32]byte, error) {
	modMode := strings.TrimSpace(cfg.ModMode)
	modFile := strings.TrimSpace(cfg.ModFile)
	if modMode == "" && modFile == "" && !cfg.ModCacheRW {
		return base, nil
	}
	h := sha256.New()
	writeLenStr(h, "llgo-build-opts-v2")
	h.Write(base[:])
	writeLenStr(h, modMode)
	h.Write([]byte{boolByte(cfg.ModCacheRW)})
	writeLenStr(h, "modfile")
	if modFile == "" {
		h.Write([]byte{0})
	} else {
		abs := resolveConfigFilePath(cfg.Dir, modFile)
		raw, err := os.ReadFile(abs)
		if err != nil {
			return [32]byte{}, fmt.Errorf("dag: digest modfile %q: %w", modFile, err)
		}
		h.Write([]byte{1})
		writeLenStr(h, abs)
		sum := sha256.Sum256(raw)
		h.Write(sum[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out, nil
}

func hasBuildIDFlag(flags []string) bool {
	for _, f := range flags {
		if strings.Contains(f, "--build-id") {
			return true
		}
	}
	return false
}

// LoadPackageGraph resolves the package graph for patterns using the driver's
// effective target, Go toolchain, runtime overlay, and module/overlay options.
func (d *Driver) LoadPackageGraph(cfg build.Config, patterns ...string) (*packages.Graph, error) {
	if d == nil || d.closed.Load() {
		return nil, errors.New("dag: driver is nil or closed")
	}
	if err := validateBuildConfig(cfg); err != nil {
		return nil, err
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
	userOverlay, err := effectiveUserOverlay(cfg)
	if err != nil {
		return nil, err
	}
	effectiveOverlay, _, err := d.effectiveOverlayMapWithRuntime(spec, goTC, rtCap.GCName, rtCap.SchedName, cfg.SanitizerEnabled(), cfg.BuildTags, userOverlay)
	if err != nil {
		return nil, err
	}
	effectiveTags := effectiveBuildTagsForConfig(cfg.BuildTags, cfg.GCProfile, spec)
	cacheDir := strings.TrimSpace(cfg.CacheDir)
	if cacheDir == "" && d.diskCache != nil {
		cacheDir = d.diskCache.Dir()
	}
	pkgCfg := packages.Config{
		Dir:         cfg.Dir,
		Target:      spec,
		GoToolchain: goTC,
		BuildTags:   effectiveTags,
		ModMode:     cfg.ModMode,
		ModFile:     cfg.ModFile,
		ModCacheRW:  cfg.ModCacheRW,
		Overlay:     effectiveOverlay,
		CacheDir:    cacheDir,
	}
	return pkgCfg.LoadGraph(patterns...)
}

func isBuildCoverEnabled(cfg build.Config) bool {
	return cfg.Cover || strings.TrimSpace(cfg.CoverMode) != "" || len(cfg.CoverPkg) > 0
}

func resolveBuildPGO(cfg build.Config, entryNode *packages.GraphNode) (*pgo.Profile, [32]byte, error) {
	mainDir := ""
	if entryNode != nil && strings.TrimSpace(entryNode.Dir) != "" {
		mainDir = entryNode.Dir
		if filepath.Base(mainDir) == "__llgo_testmain__.test" {
			mainDir = filepath.Dir(mainDir)
		}
	}
	resolved, enabled, err := pgo.ResolvePath(cfg.PGOProfile, cfg.Dir, mainDir)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("dag: -pgo=%q: %w", cfg.PGOProfile, err)
	}
	if !enabled {
		return nil, [32]byte{}, nil
	}
	prof, digest, err := pgo.LoadFile(resolved)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("dag: -pgo=%q: %w", cfg.PGOProfile, err)
	}
	return prof, digest, nil
}

func effectiveAutoPGOOptLevel(cfg build.Config, spec *target.Spec, pgoProf *pgo.Profile) build.OptLevel {
	if cfg.OptLevelAutoPGO && pgoProf != nil && spec != nil && !spec.IsBareMetal() && !spec.IsWasm() && cfg.OptLevel == build.OptOs {
		return build.OptO2
	}
	return cfg.OptLevel
}

func bindBuildPGO(spec *target.Spec, prof *pgo.Profile) (*target.Spec, func()) {
	if spec == nil || prof == nil {
		return spec, func() {}
	}
	cp := *spec
	return &cp, compiler.BindPGO(&cp, prof)
}

func setupBuildPGOAndCover(
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	effectiveTags []string,
	effectiveOverlay map[string][]byte,
	cacheDir string,
	graph *packages.Graph,
	preloaded *packages.Graph,
) (*target.Spec, *pgo.Profile, [32]byte, func(), error) {
	pgoProf, pgoDigest, err := resolveBuildPGO(cfg, graph.Roots[0])
	if err != nil {
		return spec, nil, [32]byte{}, func() {}, err
	}
	boundSpec, unbind := bindBuildPGO(spec, pgoProf)
	if isBuildCoverEnabled(cfg) && preloaded == nil {
		if err := instrumentBuildGraphForCover(cfg, boundSpec, goTC, effectiveTags, effectiveOverlay, cacheDir, graph); err != nil {
			unbind()
			return spec, nil, [32]byte{}, func() {}, err
		}
	}
	return boundSpec, pgoProf, pgoDigest, unbind, nil
}

func finalizeBuildSpecPGO(spec *target.Spec, cfg build.Config, prof *pgo.Profile, unbind func()) (*target.Spec, func()) {
	finalSpec := applySanitizerCFlags(spec, cfg)
	if finalSpec != spec && prof != nil {
		if unbind != nil {
			unbind()
		}
		return bindBuildPGO(finalSpec, prof)
	}
	return finalSpec, unbind
}

func mixL2InlineCostKey(l2Key [32]byte, maxInlineCost int32) [32]byte {
	if maxInlineCost <= 0 {
		return l2Key
	}
	h := sha256.New()
	writeLenStr(h, "llgo-l2-pgo-inl-v1")
	h.Write(l2Key[:])
	writeU64(h, uint64(maxInlineCost))
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func mixCodegenPGOAndCoverDigest(base [32]byte, cfg build.Config, pgoDigest [32]byte) [32]byte {
	coverOn := isBuildCoverEnabled(cfg)
	if pgoDigest == ([32]byte{}) && !coverOn {
		return base
	}
	h := sha256.New()
	writeLenStr(h, "llgo-codegen-pgo-cover-v1")
	h.Write(base[:])
	h.Write(pgoDigest[:])
	h.Write([]byte{boolByte(coverOn)})
	if coverOn {
		mode, _ := build.ResolveCoverMode(cfg.CoverMode, cfg.Race)
		writeLenStr(h, mode)
		pkgs := slices.Clone(cfg.CoverPkg)
		slices.Sort(pkgs)
		writeU64(h, uint64(len(pkgs)))
		for _, p := range pkgs {
			writeLenStr(h, p)
		}
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func instrumentBuildGraphForCover(
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	effectiveTags []string,
	effectiveOverlay map[string][]byte,
	cacheDir string,
	graph *packages.Graph,
) error {
	if !isBuildCoverEnabled(cfg) || graph == nil {
		return nil
	}
	mode, err := cover.ResolveMode(cfg.CoverMode, cfg.Race)
	if err != nil {
		return fmt.Errorf("dag: %w", err)
	}

	var explicitPkgs map[string]bool
	if len(cfg.CoverPkg) > 0 {
		pkgCfg := packages.Config{
			Dir:         cfg.Dir,
			Target:      spec,
			GoToolchain: goTC,
			BuildTags:   effectiveTags,
			ModMode:     cfg.ModMode,
			ModFile:     cfg.ModFile,
			ModCacheRW:  cfg.ModCacheRW,
			Overlay:     effectiveOverlay,
			CacheDir:    cacheDir,
			Mode:        packages.NeedName,
		}
		loaded, err := pkgCfg.Load(cfg.CoverPkg...)
		if err != nil {
			return fmt.Errorf("dag: load -coverpkg packages: %w", err)
		}
		explicitPkgs = make(map[string]bool, len(loaded))
		for _, p := range loaded {
			if p != nil && p.PkgPath != "" {
				explicitPkgs[p.PkgPath] = true
			}
		}
	}

	needAtomicPkg := false
	nodeIDs := make([]string, 0, len(graph.Nodes))
	for id := range graph.Nodes {
		nodeIDs = append(nodeIDs, id)
	}
	slices.Sort(nodeIDs)

	for _, id := range nodeIDs {
		node := graph.Nodes[id]
		if node == nil || cover.ShouldSkipPackage(node.PkgPath, mode) {
			continue
		}
		if explicitPkgs != nil {
			if !explicitPkgs[node.PkgPath] {
				continue
			}
		} else if node.IsStd() {
			continue
		}

		files := slices.Clone(node.GoFiles)
		slices.Sort(files)
		pkgChanged := false
		for _, gf := range files {
			if strings.HasSuffix(filepath.Base(gf), "_test.go") {
				continue
			}
			raw, err := readSourceBytes(gf, node, effectiveOverlay)
			if err != nil {
				return fmt.Errorf("dag: read %s for coverage: %w", gf, err)
			}
			displayName := cover.DisplayFileName(node.PkgPath, gf)
			res, err := cover.InstrumentFile(node.PkgPath, gf, displayName, raw, mode)
			if err != nil {
				return fmt.Errorf("dag: instrument %s: %w", gf, err)
			}
			if !res.Changed {
				continue
			}
			if node.SourceOverlay == nil {
				node.SourceOverlay = make(map[string][]byte, len(files))
			} else {
				node.SourceOverlay = maps.Clone(node.SourceOverlay)
			}
			node.SourceOverlay[gf] = res.Source
			pkgChanged = true
		}
		if pkgChanged && mode == cover.ModeAtomic && node.PkgPath != "sync/atomic" {
			if !slices.Contains(node.Imports, "sync/atomic") {
				node.Imports = append(node.Imports, "sync/atomic")
				slices.Sort(node.Imports)
			}
			needAtomicPkg = true
		}
	}

	if needAtomicPkg && graph.Nodes["sync/atomic"] == nil {
		pkgCfg := packages.Config{
			Dir:         cfg.Dir,
			Target:      spec,
			GoToolchain: goTC,
			BuildTags:   effectiveTags,
			ModMode:     cfg.ModMode,
			ModFile:     cfg.ModFile,
			ModCacheRW:  cfg.ModCacheRW,
			Overlay:     effectiveOverlay,
			CacheDir:    cacheDir,
		}
		atomicGraph, err := pkgCfg.LoadGraph("sync/atomic")
		if err != nil {
			return fmt.Errorf("dag: load sync/atomic for -covermode=atomic: %w", err)
		}
		for id, n := range atomicGraph.Nodes {
			if graph.Nodes[id] == nil {
				graph.Nodes[id] = n
			}
		}
	}
	return nil
}

// ResolveDefaultCRTMode resolves the executable CRT mode default for spec via linker.ResolveCRTMode.
func ResolveDefaultCRTMode(spec *target.Spec, sdkPath string) string {
	if spec == nil {
		return linker.CRTAuto.String()
	}
	if sdkPath = strings.TrimSpace(sdkPath); sdkPath == "" && spec.IsWasm() {
		sdkPath = strings.TrimSpace(os.Getenv("SYSROOT"))
	}
	if m, err := linker.ResolveCRTMode(linker.Config{Target: spec, Tools: &toolchain.NativeToolchain{SDKPath: sdkPath}, BuildMode: linker.BuildModeExe}); err == nil {
		return m.String()
	}
	return linker.CRTAuto.String()
}
