package dag

import (
	"context"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

const runtimeUnitRevision = "llgo-purego-runtime-unit-v12"

type cachedOverlay struct {
	files map[string][]byte
	index *overlayIndex
}

func cguDefinesExternalFunc(cgu *lir.CGU, sym string) bool {
	if cgu == nil {
		return false
	}
	for _, fn := range cgu.Funcs {
		if fn != nil && fn.Spec.Sym == sym && fn.NumBlocks() > 0 && fn.Spec.Linkage == lir.LinkExternal {
			return true
		}
	}
	return false
}

func loadRuntimeInitMeta(dc *DiskCache, metaKey [32]byte) (bool, bool) {
	if dc == nil {
		return false, false
	}
	ref, hit, err := dc.Get(metaKey)
	if err != nil || !hit {
		return false, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil || len(raw) != 1 {
		return false, false
	}
	return raw[0] != 0, true
}

func (d *Driver) buildRuntimeUnitCGU(
	ps *overlay.PackageSet,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode coro.Mode,
) (*lir.CGU, error) {
	rtGC, err := resolveRuntimeUnitGCFlags(cfg, goTC)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(ps.Sources))
	fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		pf, perr := parser.ParseFile(fset, sf.Name, sf.Src, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
		if perr != nil {
			return nil, fmt.Errorf("dag: parse runtime/%s: %w", sf.Name, perr)
		}
		if ds := pf.Diagnostics(); len(ds) != 0 {
			return nil, fmt.Errorf("dag: directive errors in runtime/%s: %v", sf.Name, ds)
		}
		astFiles = append(astFiles, pf.AST)
		fileDirs = append(fileDirs, pf.Directives)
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
	tcfg := &types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: ps.GoVersion,
		Importer:  types.ImporterFromExportData(nil, nil),
	}
	tpkg, err := tcfg.Check(fset, "runtime", astFiles, fileDirs, info)
	if err != nil {
		return nil, fmt.Errorf("dag: typecheck pure-Go runtime: %w", err)
	}

	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         fileDirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeRuntime,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
		TrimPath:     d.buildNodeTrimPath(cfg.TrimPath, nil, goTC),
	}, tpkg, fset, astFiles, info)
	if err != nil {
		return nil, fmt.Errorf("dag: goir.BuildPackage pure-Go runtime: %w", err)
	}

	facts, err := ipa.AnalyzeChecked([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{
		EntryID:        "runtime",
		KeepAllSafeStd: []string{"runtime"},
	})
	if err != nil {
		return nil, fmt.Errorf("dag: ipa verify pure-Go runtime: %w", err)
	}
	work := goPkg.Derive()
	// Keep runtime GoIR inlining and inline runtime hooks unthrottled so
	// //go:nosplit zero-alloc invariants (closechan, winProf*, maps) hold under
	// -Os/-Oz while LLVM backend codegen still optimizes machine code for size.
	if err := opt.RunOn(work, facts, opt.Options{
		Target:        spec,
		DisableInline: rtGC.DisableInline || rtGC.DisableOpt,
		Race:          cfg.Race,
	}); err != nil {
		return nil, fmt.Errorf("dag: stage 4 opt pure-Go runtime: %w", err)
	}
	if err := coro.LowerInto(work, facts, coro.Options{
		Mode:          coroMode,
		DisableDStack: true,
	}); err != nil {
		return nil, fmt.Errorf("dag: stage 5 coro pure-Go runtime: %w", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("dag: midend verify pure-Go runtime: %w", err)
	}

	ldSpec, _ := build.ParseLDFlags(cfg.LDFlags)
	effDbg := effectiveBuildDebugInfo(spec, cfg, ldSpec, false)
	needLineTables := !effDbg && spec != nil && !spec.IsBareMetal() &&
		((!spec.IsWasm() && cfg.PCLNMode != build.PCLNNone) || (spec.IsWasm() && cfg.PCLNMode == build.PCLNExternal))
	cgu, err := lower.Run(work, facts, lower.Options{
		Target:                          spec,
		GoVersion:                       ps.GoVersion,
		GCCaps:                          gcProf.Caps(),
		DebugInfo:                       effDbg || needLineTables,
		LineTablesOnly:                  needLineTables,
		DisableSingleThreadCCallElision: true,
		SaturatingFloatToInt:            rtGC.SaturatingFloatToInt,
		DisableInline:                   rtGC.DisableInline,
		DisableOpt:                      rtGC.DisableOpt,
	})
	if err != nil {
		return nil, fmt.Errorf("dag: stage 6 lower pure-Go runtime: %w", err)
	}
	return cgu, nil
}

type synthRuntimeResult struct {
	refs    []ArtifactRef
	hasInit bool
	err     error
}

// startRuntimeUnitAsync launches pure-Go runtime unit compilation concurrently
// with reachable package CGUs whenever "runtime" is not already in
// prepared.reachableOrder, sharing codegenSem so peak clang concurrency stays
// bounded by maxWorkers.
func (d *Driver) startRuntimeUnitAsync(
	ctx context.Context,
	diskCache *DiskCache,
	prepared *preparedBuild,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	maxWorkers int,
	codegenSem *prioritySem,
	trace *traceRecorder,
) <-chan synthRuntimeResult {
	if slices.Contains(prepared.reachableOrder, "runtime") {
		return nil
	}
	rtCh := make(chan synthRuntimeResult, 1)
	go func() {
		rtStart := time.Now()
		refs, hasInit, rerr := d.getOrBuildRuntimeUnitWithTrace(
			ctx, diskCache, prepared.spec, prepared.goTC, cfg, gcProf, coroMode,
			baseCodegenCfg, backendOpts, maxWorkers, codegenSem, trace,
		)
		rtRef := trace.recordSpan("runtime_unit", "stage7", 0, rtStart, time.Now(), map[string]any{"shards": len(refs)})
		prepared.traceState.recordRuntimeUnit(rtRef)
		rtCh <- synthRuntimeResult{refs: refs, hasInit: hasInit, err: rerr}
	}()
	return rtCh
}

// getOrBuildRuntimeUnit compiles the pure-Go runtime from internal/runtime/overlay
// directly through the real 7-stage compiler pipeline (parser -> types -> goir ->
// ipa -> opt -> coro -> lower -> backend.CompileCGU), cached across sessions and
// processes in DiskCache. It coordinates concurrent builds via a per-manifest OS
// file lock and routes shard compiles through codegenSem so peak backend
// concurrency never exceeds maxWorkers.
func (d *Driver) getOrBuildRuntimeUnit(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	maxWorkers int,
	codegenSem *prioritySem,
) ([]ArtifactRef, bool, error) {
	return d.getOrBuildRuntimeUnitWithTrace(ctx, diskCache, spec, goTC, cfg, gcProf, coroMode, baseCodegenCfg, backendOpts, maxWorkers, codegenSem, nil)
}

func (d *Driver) getOrBuildRuntimeUnitWithTrace(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	maxWorkers int,
	codegenSem *prioritySem,
	trace *traceRecorder,
) ([]ArtifactRef, bool, error) {
	rtGC, err := resolveRuntimeUnitGCFlags(cfg, goTC)
	if err != nil {
		return nil, false, err
	}
	ovCfg := buildOverlayConfig(
		spec, goTC, gcProfileOverlayTag(gcProf), coroMode.String(),
		cfg.ASan || cfg.Race || cfg.MSan, true, cfg.BuildTags,
	)
	ps, err := overlay.Resolve("runtime", ovCfg)
	if err != nil {
		return nil, false, fmt.Errorf("dag: resolve pure-Go runtime overlay: %w", err)
	}

	h := sha256.New()
	writeLenStr(h, runtimeUnitRevision)
	writeLenStr(h, d.backend.ID())
	fp := d.backend.Fingerprint()
	h.Write(fp[:])
	h.Write(baseCodegenCfg[:])
	h.Write(ps.Hash[:])
	if b := gcFlagsOptionsByte(rtGC); b != 0 {
		writeLenStr(h, "llgo-rt-gcflags-v1")
		h.Write([]byte{b})
	}
	var key [32]byte
	h.Sum(key[:0])

	if diskCache == nil {
		diskCache = d.diskCache
	}
	needPCLN := needsPerCGUPCLNUnits(backendOpts)
	manifestKey := deriveDiskKey("llgo-rt-shards-v1", key)
	metaKey := deriveDiskKey("llgo-rt-meta-v1", key)
	if refs, hit := loadKeyManifestRefsWithPCLN(diskCache, manifestKey, false, needPCLN); hit {
		if hasInit, ok := loadRuntimeInitMeta(diskCache, metaKey); ok {
			return refs, hasInit, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	// Coordinate concurrent drivers/processes sharing diskCache so only one
	// builder runs the pure-Go runtime pipeline and compiles its shards.
	if diskCache != nil {
		unlock, lerr := diskCache.LockKey(manifestKey)
		if lerr != nil {
			return nil, false, fmt.Errorf("dag: lock runtime manifest %x: %w", manifestKey[:8], lerr)
		}
		defer func() { _ = unlock() }()
		if refs, hit := loadKeyManifestRefsWithPCLN(diskCache, manifestKey, false, needPCLN); hit {
			if hasInit, ok := loadRuntimeInitMeta(diskCache, metaKey); ok {
				return refs, hasInit, nil
			}
		}
	}

	cgu, cerr := d.buildRuntimeUnitCGU(ps, spec, goTC, cfg, gcProf, coroMode)
	if cerr != nil {
		return nil, false, cerr
	}
	hasInit := cguDefinesExternalFunc(cgu, "runtime.init")

	rtOpts := backendOpts
	if rtGC.DisableOpt {
		rtOpts.OptLevel = backend.OptO0
	} else if rtOpts.OptLevel == backend.OptO0 {
		rtOpts.OptLevel = backend.OptO2
	}
	shards, serr := lir.ShardCGU(cgu, lir.ShardOptions{
		TargetShardWeight: 4096,
		SoloFuncWeight:    16384,
		MinFuncsToShard:   16,
		MaxShards:         8,
		FixedBuckets:      8,
	})
	if serr != nil {
		return nil, false, fmt.Errorf("dag: shard pure-Go runtime CGU: %w", serr)
	}

	shardKeys := make([][32]byte, len(shards))
	shardRefs := make([]ArtifactRef, len(shards))
	weighted := make([]weightedCodegenTask, len(shards))
	for i, sc := range shards {
		idx := i
		shardCGU := sc
		sk := ObjectKey(d.backend, shardCGU.Hash, [32]byte{}, key)
		shardKeys[idx] = sk
		taskWeight := max(int64(lir.ShardWeight(shardCGU)), 1)
		weighted[idx] = weightedCodegenTask{
			weight: taskWeight,
			run: func(tCtx context.Context) error {
				if err := tCtx.Err(); err != nil {
					return err
				}
				ref, err := d.doObjFlight(diskCache, sk, func() (ArtifactRef, error) {
					if ref, hit := getCachedObjectRef(diskCache, sk, needPCLN); hit {
						return ref, nil
					}
					if codegenSem != nil {
						release, aerr := codegenSem.Acquire(tCtx, packCPUPriority(cpuPrioHeavyCodegen, 0, taskWeight))
						if aerr != nil {
							return ArtifactRef{}, aerr
						}
						defer release()
					}
					cgLane := trace.acquireLane()
					defer trace.releaseLane(cgLane)
					llvmStart := time.Now()
					compiled, cerr := d.backend.CompileCGU(shardCGU, rtOpts)
					if cerr != nil {
						return ArtifactRef{}, fmt.Errorf("dag: stage 7 compile pure-Go runtime shard %s: %w", shardCGU.ID, cerr)
					}
					payload, perr := selectBackendArtifact(compiled, rtOpts)
					if perr != nil {
						return ArtifactRef{}, fmt.Errorf("dag: pure-Go runtime shard %s artifact: %w", shardCGU.ID, perr)
					}
					trace.recordSpan("llvm:"+shardCGU.ID, "stage7", cgLane, llvmStart, time.Now(), map[string]any{"pkg": "runtime", "shard": shardCGU.ID, "bytes": len(payload)})
					return putCachedObjectRef(diskCache, sk, payload, compiled.PCLN, needPCLN)
				})
				if err != nil {
					return err
				}
				shardRefs[idx] = ref
				return nil
			},
		}
	}
	if err := runBoundedTasks(ctx, max(maxWorkers, 1), sortWeightedTasks(weighted)); err != nil {
		return nil, false, err
	}
	// Publish metaKey before manifestKey so any lock-free reader observing the
	// manifest is guaranteed to find the matching init metadata immediately.
	_, _ = diskCache.PutBytes(metaKey, []byte{boolByte(hasInit)})
	storeKeyManifest(diskCache, manifestKey, shardKeys)
	return shardRefs, hasInit, nil
}

func computeOverlayDigest(overlay map[string][]byte) [32]byte {
	if len(overlay) == 0 {
		return [32]byte{}
	}
	h := sha256.New()
	writeLenStr(h, "llgo-overlay-v1")
	keys := slices.Sorted(maps.Keys(overlay))
	writeU64(h, uint64(len(keys)))
	for _, k := range keys {
		writeLenStr(h, k)
		v := overlay[k]
		if v == nil {
			h.Write([]byte{0})
			continue
		}
		h.Write([]byte{1})
		sum := sha256.Sum256(v)
		h.Write(sum[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func gcProfileOverlayTag(p gc.Profile) string {
	switch p {
	case gc.ProfileNoGC:
		return "nogc"
	case gc.ProfileTiny:
		return "tiny"
	case gc.ProfileLinear:
		return "linear"
	case gc.ProfileBDWGC:
		return "bdwgc"
	case gc.ProfileArena:
		return "arena"
	default:
		return "precise"
	}
}

func buildOverlayConfig(
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	gcProf, sched string,
	sanitizer, freestanding bool,
	buildTags []string,
) overlay.Config {
	effGC := strings.ToLower(strings.TrimSpace(gcProf))
	if effGC == "" && spec != nil {
		effGC = strings.ToLower(strings.TrimSpace(spec.GC))
	}
	effSched := strings.ToLower(strings.TrimSpace(sched))
	if effSched == "" && spec != nil {
		effSched = strings.ToLower(strings.TrimSpace(spec.Scheduler))
	}
	if spec != nil && spec.IsBareMetal() {
		if effGC == "" {
			effGC = "nogc"
		}
		if effSched == "" {
			effSched = "none"
		}
	}
	ovCfg := overlay.Config{
		Target:       spec,
		Freestanding: freestanding,
		GCProfile:    effGC,
		Scheduler:    effSched,
		Sanitizer:    sanitizer,
		BuildTags:    overlay.NormalizeBuildTags(buildTags),
	}
	if goTC != nil {
		ovCfg.GoVersion = goTC.Version
		ovCfg.GoMinor = goTC.Minor
		if !freestanding {
			ovCfg.GOROOT = goTC.GOROOT
		}
	}
	return ovCfg
}

func (d *Driver) effectiveOverlayMap(spec *target.Spec, goTC *toolchain.GoToolchain, user map[string][]byte) (map[string][]byte, [32]byte, error) {
	return d.effectiveOverlayMapWithRuntime(spec, goTC, "", "", false, nil, user)
}

func (d *Driver) effectiveOverlayMapWithRuntime(spec *target.Spec, goTC *toolchain.GoToolchain, gcProf, sched string, sanitizer bool, buildTags []string, user map[string][]byte) (map[string][]byte, [32]byte, error) {
	return d.effectiveOverlayMapWithMemProfile(spec, goTC, gcProf, sched, sanitizer, buildTags, false, user)
}

func (d *Driver) effectiveOverlayWithIndex(spec *target.Spec, goTC *toolchain.GoToolchain, gcProf, sched string, sanitizer bool, buildTags []string, disableMemProfile bool, user map[string][]byte) (map[string][]byte, *overlayIndex, error) {
	var base cachedOverlay
	if goTC != nil && goTC.GOROOT != "" && spec != nil {
		var err error
		base, err = d.cachedRuntimeOverlayWithMemProfile(spec, goTC, gcProf, sched, sanitizer, buildTags, disableMemProfile)
		if err != nil {
			return nil, nil, fmt.Errorf("dag: build runtime overlay map: %w", err)
		}
	}
	if len(base.files) == 0 {
		idx := newOverlayIndex(user)
		return user, idx, nil
	}
	if len(user) == 0 {
		return base.files, base.index, nil
	}
	idx := mergeOverlayIndex(base.index, user)
	return idx.files, idx, nil
}

func (d *Driver) effectiveOverlayMapWithMemProfile(spec *target.Spec, goTC *toolchain.GoToolchain, gcProf, sched string, sanitizer bool, buildTags []string, disableMemProfile bool, user map[string][]byte) (map[string][]byte, [32]byte, error) {
	files, idx, err := d.effectiveOverlayWithIndex(spec, goTC, gcProf, sched, sanitizer, buildTags, disableMemProfile, user)
	if err != nil {
		return nil, [32]byte{}, err
	}
	return files, idx.Digest(), nil
}

func (d *Driver) cachedRuntimeOverlay(spec *target.Spec, goTC *toolchain.GoToolchain, gcProf, sched string, sanitizer bool, buildTags []string) (cachedOverlay, error) {
	return d.cachedRuntimeOverlayWithMemProfile(spec, goTC, gcProf, sched, sanitizer, buildTags, false)
}

func (d *Driver) cachedRuntimeOverlayWithMemProfile(spec *target.Spec, goTC *toolchain.GoToolchain, gcProf, sched string, sanitizer bool, buildTags []string, disableMemProfile bool) (cachedOverlay, error) {
	ovCfg := buildOverlayConfig(spec, goTC, gcProf, sched, sanitizer, false, buildTags)
	ovCfg.DisableMemProfile = disableMemProfile
	key := ovCfg.CacheKey()
	d.overlayMu.Lock()
	if m, ok := d.overlayMaps[key]; ok {
		d.overlayMu.Unlock()
		return m, nil
	}
	d.overlayMu.Unlock()

	built, err := overlay.BuildOverlayMap(ovCfg)
	if err != nil {
		return cachedOverlay{}, err
	}
	idx := newOverlayIndex(built)
	entry := cachedOverlay{
		files: built,
		index: idx,
	}
	d.overlayMu.Lock()
	d.overlayMaps[key] = entry
	d.overlayMu.Unlock()
	return entry, nil
}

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

// maybePruneRuntimeMemProfile switches package "runtime" to the zero-overhead
// MemProfile-pruned overlay variant after whole-program IPA proves MemProfile
// is unreachable in a closed-world executable build. Exported runtime API
// (including MemProfileRate) is unchanged, and pruned runtime L2/L3 cache keys
// remain strictly isolated from enabled builds via content-addressed digests.
func (d *Driver) maybePruneRuntimeMemProfile(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	prep *preparedBuild,
	diskCache *DiskCache,
	effectiveTags []string,
	trace *traceRecorder,
) error {
	if !shouldPruneRuntimeMemProfile(cfg, spec, prep.facts) {
		return nil
	}
	origRTNode := prep.nodeByPkg["runtime"]
	if origRTNode == nil || prep.goTC == nil || prep.goTC.GOROOT == "" {
		return nil
	}
	rtOverlayDir := filepath.Clean(filepath.Join(prep.goTC.GOROOT, "src", "runtime"))
	if userOverlayTouchesDir(cfg.Overlay, rtOverlayDir, origRTNode.Dir) {
		return nil
	}
	prunedOverlay, prunedIndex, err := d.effectiveOverlayWithIndex(
		spec, prep.goTC, cfg.GCProfile, cfg.CoroMode, cfg.ASan || cfg.Race || cfg.MSan, cfg.BuildTags, true, cfg.Overlay,
	)
	if err != nil {
		return err
	}

	seen := make(map[string]bool, len(origRTNode.GoFiles)+2)
	goFiles := make([]string, 0, len(origRTNode.GoFiles))
	for _, gf := range origRTNode.GoFiles {
		if data, inOrig := prep.overlayIndex.lookup(gf, nil); inOrig && data != nil {
			if next, inPruned := prunedIndex.lookup(gf, nil); !inPruned || next == nil {
				continue
			}
		}
		goFiles = append(goFiles, gf)
		seen[filepath.Clean(gf)] = true
	}
	for k, v := range prunedOverlay {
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
	if slices.Equal(goFiles, origRTNode.GoFiles) {
		return nil
	}

	rtNode := *origRTNode
	rtNode.GoFiles = goFiles

	srcDigest, srcBytes, err := d.computeNodeSourceDigestWithIndex(&rtNode, "runtime", spec, prep.goTC, effectiveTags, prunedIndex)
	if err != nil {
		return fmt.Errorf("dag: digest pruned runtime: %w", err)
	}
	transDeps := prep.transDepsByPkg["runtime"]
	depExportHashes := make([][32]byte, 0, len(transDeps))
	for _, depPkgPath := range transDeps {
		if depL1 := prep.l1ByPkg[depPkgPath]; depL1 != nil {
			depExportHashes = append(depExportHashes, depL1.exportHash)
		}
	}
	prunedL2Key := computeL2CacheKey(srcDigest, depExportHashes, cfg.TrimPath, rtNode.PkgPath, rtNode.Dir)

	useMemCache := d.usesDriverMemCache(cfg, diskCache)
	var prunedL2 *l2Entry
	if cached, ok := d.l2Cache.Get(prunedL2Key); ok && useMemCache {
		prunedL2 = cached
	} else if diskL2, ok := loadDiskL2Index(diskCache, prunedL2Key); ok {
		prunedL2 = newL2EntryFromDisk("runtime", srcDigest, prunedL2Key, diskL2)
		if prunedL2.srcBytes <= 0 {
			prunedL2.srcBytes = srcBytes
		}
		if useMemCache {
			d.l2Cache.Put(prunedL2Key, prunedL2, 1024)
		}
	} else {
		var releaseCPU func()
		if pool := buildWorkerPoolFrom(ctx); pool != nil && pool.cpuSem != nil {
			var aerr error
			releaseCPU, aerr = pool.cpuSem.Acquire(ctx, packCPUPriority(cpuPrioFront, 0, max(srcBytes*8, 16<<10)))
			if aerr != nil {
				return aerr
			}
		}
		lane := trace.acquireLane()
		_, builtL2, _, _, cerr := d.compileStage12Package(
			ctx, cfg, spec, prep.goTC, diskCache, prep.diskWriter, prunedOverlay, prunedIndex,
			&rtNode, "runtime", srcDigest, prunedL2Key, srcBytes, prep.depExportLookupFor("runtime"), nil, trace, lane,
		)
		trace.releaseLane(lane)
		if releaseCPU != nil {
			releaseCPU()
		}
		if cerr != nil {
			return cerr
		}
		pkg := builtL2.pkg
		if useMemCache {
			d.l2Cache.Put(prunedL2Key, builtL2, estimateGoIRBytes(pkg)+4096)
		}
		enqueueSaveDiskL1L2(prep.diskWriter, diskCache, [32]byte{}, prunedL2Key, nil, builtL2, pkg)
		prunedL2 = builtL2
	}

	prep.effectiveOverlay = prunedOverlay
	prep.overlayIndex = prunedIndex
	prep.nodeByPkg["runtime"] = &rtNode
	prep.l2ByPkg["runtime"] = prunedL2
	return nil
}
