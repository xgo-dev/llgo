package dag

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const runtimeUnitRevision = "llgo-purego-runtime-unit-v9"

type cachedOverlay struct {
	files  map[string][]byte
	digest [32]byte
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
	ctx context.Context,
	ps *overlay.PackageSet,
	spec *target.Spec,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
) (*lir.CGU, error) {
	cc := d.compilerAPI()
	files := make([]compiler.SourceFile, len(ps.Sources))
	for i, sf := range ps.Sources {
		files[i] = compiler.SourceFile{Name: sf.Name, Data: sf.Src}
	}
	front, err := cc.CompilePackage(ctx, &compiler.CompileRequest{
		PkgPath:   "runtime",
		Scope:     directive.ScopeRuntime,
		Target:    spec,
		GoVersion: ps.GoVersion,
		Files:     files,
	})
	if err != nil {
		return nil, fmt.Errorf("dag: compile pure-Go runtime: %w", err)
	}
	if len(front.Diagnostics) != 0 {
		return nil, fmt.Errorf("dag: directive errors in runtime: %v", front.Diagnostics)
	}

	// This unit is absent from the application graph. Analyze it separately,
	// keeping all runtime entry points that synthesized code may reference.
	plan, err := cc.AnalyzeProgram(ctx, &compiler.AnalyzeRequest{
		Summaries: []*goir.RawSummary{front.Package.Summary()},
		Options: ipa.PlanOptions{
			EntryID:        "runtime",
			KeepAllSafeStd: []string{"runtime"},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("dag: analyze pure-Go runtime: %w", err)
	}

	nativeOS := spec != nil && !spec.IsBareMetal() && !spec.IsWasm()
	out, err := cc.GenerateCode(ctx, &compiler.CodegenRequest{
		Package: front.Package,
		Facts:   plan.Facts,
		Options: compiler.LowerOptions{
			Target:         spec,
			GoVersion:      ps.GoVersion,
			GCCaps:         gcProf.Caps(),
			DebugInfo:      cfg.DebugInfo || nativeOS,
			LineTablesOnly: !cfg.DebugInfo && nativeOS,
			CoroMode:       coroMode,
			OptimizeSize:   cfg.OptLevel == build.OptOz,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("dag: generate pure-Go runtime: %w", err)
	}
	return out.CGU, nil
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
	coroMode compiler.CoroMode,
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
		refs, hasInit, rerr := d.getOrBuildRuntimeUnit(
			ctx, diskCache, prepared.spec, prepared.goTC, cfg, gcProf, coroMode,
			baseCodegenCfg, backendOpts, maxWorkers, codegenSem,
		)
		trace.recordSpan("runtime_unit", "stage7", 900, rtStart, time.Now(), map[string]any{"shards": len(refs)})
		rtCh <- synthRuntimeResult{refs: refs, hasInit: hasInit, err: rerr}
	}()
	return rtCh
}

// getOrBuildRuntimeUnit compiles the pure-Go runtime from internal/runtime/overlay
// through the same compiler as application packages, caching artifacts across
// sessions and processes. It coordinates concurrent builds via a per-manifest OS
// file lock and routes shard compiles through codegenSem so peak backend
// concurrency never exceeds maxWorkers.
func (d *Driver) getOrBuildRuntimeUnit(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	maxWorkers int,
	codegenSem *prioritySem,
) ([]ArtifactRef, bool, error) {
	ovCfg := overlay.Config{
		Target:       spec,
		Freestanding: true,
		GCProfile:    gcProfileOverlayTag(gcProf),
		Scheduler:    coroMode.String(),
	}
	if goTC != nil {
		ovCfg.GoVersion = goTC.Version
		ovCfg.GoMinor = goTC.Minor
	}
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
	var key [32]byte
	h.Sum(key[:0])

	if diskCache == nil {
		diskCache = d.diskCache
	}
	manifestKey := deriveDiskKey("llgo-rt-shards-v1", key)
	metaKey := deriveDiskKey("llgo-rt-meta-v1", key)
	if refs, hit := loadKeyManifestRefs(diskCache, manifestKey, false); hit {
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
		unlock, lerr := lockFile(diskCache.lockPath(manifestKey))
		if lerr != nil {
			return nil, false, fmt.Errorf("dag: lock runtime manifest %x: %w", manifestKey[:8], lerr)
		}
		defer func() { _ = unlock() }()
		if refs, hit := loadKeyManifestRefs(diskCache, manifestKey, false); hit {
			if hasInit, ok := loadRuntimeInitMeta(diskCache, metaKey); ok {
				return refs, hasInit, nil
			}
		}
	}

	cgu, cerr := d.buildRuntimeUnitCGU(ctx, ps, spec, cfg, gcProf, coroMode)
	if cerr != nil {
		return nil, false, cerr
	}
	hasInit := cguDefinesExternalFunc(cgu, "runtime.init")

	rtOpts := backendOpts
	if rtOpts.OptLevel == backend.OptO0 {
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
				ref, err := d.objFlight.Do(sk, func() (ArtifactRef, error) {
					if ref, hit, gerr := diskCache.Get(sk); gerr == nil && hit {
						return ref, nil
					}
					if codegenSem != nil {
						release, aerr := codegenSem.Acquire(tCtx, taskWeight)
						if aerr != nil {
							return ArtifactRef{}, aerr
						}
						defer release()
					}
					compiled, cerr := d.emitCGU(tCtx, shardCGU, rtOpts)
					if cerr != nil {
						return ArtifactRef{}, fmt.Errorf("dag: stage 7 compile pure-Go runtime shard %s: %w", shardCGU.ID, cerr)
					}
					payload, perr := selectBackendArtifact(compiled, rtOpts)
					if perr != nil {
						return ArtifactRef{}, fmt.Errorf("dag: pure-Go runtime shard %s artifact: %w", shardCGU.ID, perr)
					}
					return diskCache.PutBytes(sk, payload)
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

func (d *Driver) effectiveOverlayMap(spec *target.Spec, goTC *toolchain.GoToolchain, user map[string][]byte) (map[string][]byte, [32]byte, error) {
	return d.effectiveOverlayMapWithRuntime(spec, goTC, "", "", user)
}

func (d *Driver) effectiveOverlayMapWithRuntime(spec *target.Spec, goTC *toolchain.GoToolchain, gcProf, sched string, user map[string][]byte) (map[string][]byte, [32]byte, error) {
	var base cachedOverlay
	if goTC != nil && goTC.GOROOT != "" && spec != nil {
		var err error
		base, err = d.cachedRuntimeOverlay(spec, goTC, gcProf, sched)
		if err != nil {
			return nil, [32]byte{}, fmt.Errorf("dag: build runtime overlay map: %w", err)
		}
	}
	if len(base.files) == 0 {
		return user, computeOverlayDigest(user), nil
	}
	if len(user) == 0 {
		return base.files, base.digest, nil
	}
	out := make(map[string][]byte, len(base.files)+len(user))
	for k, v := range base.files {
		out[k] = v
	}
	for k, v := range user {
		out[k] = v
	}
	return out, computeOverlayDigest(out), nil
}

func (d *Driver) cachedRuntimeOverlay(spec *target.Spec, goTC *toolchain.GoToolchain, gcProf, sched string) (cachedOverlay, error) {
	effGC := gcProf
	if effGC == "" {
		effGC = spec.GC
	}
	effSched := sched
	if effSched == "" {
		effSched = spec.Scheduler
	}
	if spec.IsBareMetal() {
		if effGC == "" {
			effGC = "nogc"
		}
		if effSched == "" {
			effSched = "none"
		}
	}
	key := fmt.Sprintf("%s/%s/%s/%d/%s/%d/%s/%s", spec.GOOS, spec.GOARCH, spec.Triple, spec.PtrSize(), goTC.GOROOT, goTC.Minor, effGC, effSched)
	d.overlayMu.Lock()
	if m, ok := d.overlayMaps[key]; ok {
		d.overlayMu.Unlock()
		return m, nil
	}
	d.overlayMu.Unlock()

	built, err := overlay.BuildOverlayMap(overlay.Config{
		Target:    spec,
		GOROOT:    goTC.GOROOT,
		GoVersion: goTC.Version,
		GoMinor:   goTC.Minor,
		GCProfile: effGC,
		Scheduler: effSched,
	})
	if err != nil {
		return cachedOverlay{}, err
	}
	entry := cachedOverlay{
		files:  built,
		digest: computeOverlayDigest(built),
	}
	d.overlayMu.Lock()
	d.overlayMaps[key] = entry
	d.overlayMu.Unlock()
	return entry, nil
}
