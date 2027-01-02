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
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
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
	ctx context.Context,
	ps *overlay.PackageSet,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	prof *pgo.Profile,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	rtOpts backend.Options,
) (*lir.CGU, error) {
	return d.buildRuntimeUnitCGUWithMode(ctx, ps, spec, goTC, prof, cfg, gcProf, coroMode, rtOpts, false, false)
}

func minimalRuntimeRootCalls(includeFloat bool) []string {
	calls := []string{
		"runtime.writeStdout",
		"runtime.osExit",
		"runtime.printstring",
		"runtime.printsp",
		"runtime.printnl",
		"runtime.printbool",
		"runtime.printuint",
		"runtime.printint",
		"runtime.printhex",
		"runtime.printpointer",
		"runtime.printslice",
		"runtime.printeface",
	}
	if includeFloat {
		calls = append(calls,
			"runtime.printfloat64",
			"runtime.printfloat",
			"runtime.printfloat32",
			"runtime.printcomplex128",
			"runtime.printcomplex64",
		)
	}
	return calls
}

func (d *Driver) buildRuntimeUnitCGUWithMode(
	ctx context.Context,
	ps *overlay.PackageSet,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	prof *pgo.Profile,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	rtOpts backend.Options,
	minimalIO bool,
	includeFloat bool,
) (*lir.CGU, error) {
	rtGC, err := resolveRuntimeUnitGCFlags(cfg, goTC)
	if err != nil {
		return nil, err
	}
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
		TrimPath:  d.buildNodeTrimPath(cfg.TrimPath, nil, goTC),
	})
	if err != nil {
		return nil, fmt.Errorf("dag: compile pure-Go runtime: %w", err)
	}
	if len(front.Diagnostics) != 0 {
		return nil, fmt.Errorf("dag: directive errors in runtime: %v", front.Diagnostics)
	}

	var analyzeReq *compiler.AnalyzeRequest
	if minimalIO {
		// Closed-world minimal IO root summary avoids KeepAllSafeStd so lower
		// emits zero RTTI/typelinks tables and zero undefined runtime.memequal /
		// runtime.strequal / runtime.rtRegisterTypelinks references.
		rootSum := &goir.RawSummary{
			PkgPath: "__llgo_minrt_roots",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{{
				Sym:         "__llgo_minrt_roots.main",
				DirectCalls: minimalRuntimeRootCalls(includeFloat),
			}},
		}
		analyzeReq = &compiler.AnalyzeRequest{
			Summaries: []*goir.RawSummary{front.Package.Summary(), rootSum},
			Options: ipa.PlanOptions{
				EntryID: "__llgo_minrt_roots",
			},
		}
	} else {
		// This unit is absent from the application graph. Analyze it separately,
		// keeping all runtime entry points that synthesized code may reference.
		analyzeReq = &compiler.AnalyzeRequest{
			Summaries: []*goir.RawSummary{front.Package.Summary()},
			Options: ipa.PlanOptions{
				EntryID:        "runtime",
				KeepAllSafeStd: []string{"runtime"},
			},
		}
	}
	plan, err := cc.AnalyzeProgram(ctx, analyzeReq)
	if err != nil {
		return nil, fmt.Errorf("dag: analyze pure-Go runtime: %w", err)
	}
	if plan == nil || plan.Facts == nil {
		return nil, fmt.Errorf("dag: analyze pure-Go runtime: compiler returned no facts")
	}

	ldSpec, _ := build.ParseLDFlags(cfg.LDFlags)
	effDbg := effectiveBuildDebugInfo(spec, cfg, ldSpec, false)
	rtDbg := effDbg
	rtGCProf := gcProf
	rtPCLNMode := cfg.PCLNMode
	if minimalIO {
		// Minimal freestanding IO programs have zero heap allocation, GC roots,
		// or goroutines; omit GC shadow-stack hooks (gcPush/gcPop) and line
		// tables so the single minimal IO shard stays 100% self-contained.
		rtGCProf = gc.ProfileNoGC
		rtPCLNMode = build.PCLNNone
		if !cfg.DebugInfo {
			rtDbg = false
		}
	}
	// Runtime uses its regular inlining budget even at -Os/-Oz to preserve
	// //go:nosplit invariants. LLVM still honors the selected size mode.
	opts := makeLowerOptions(spec, ps.GoVersion, rtGCProf, rtDbg, rtPCLNMode, rtOpts.EmitBitcode, nil)
	opts.CoroMode = coroMode
	opts.DisableDStack = true
	opts.DisableSingleThreadCCallElision = true
	opts.SaturatingFloatToInt = rtGC.SaturatingFloatToInt
	opts.DisableInline = rtGC.DisableInline
	opts.DisableOpt = rtGC.DisableOpt
	opts.Race = cfg.Race
	opts.Sanitizer = cfg.SanitizerEnabled()
	opts.PGO = prof
	out, err := cc.GenerateCode(ctx, &compiler.CodegenRequest{
		Package: front.Package, Facts: plan.Facts, Options: opts, BackendOptions: rtOpts,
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
		refs, hasInit, rerr := d.getOrBuildRuntimeUnitWithTrace(
			ctx, diskCache, prepared.spec, prepared.goTC, prepared.pgoProfile, cfg, gcProf, coroMode,
			baseCodegenCfg, backendOpts, maxWorkers, codegenSem, trace,
		)
		rtRef := trace.recordSpan("runtime_unit", "stage7", 0, rtStart, time.Now(), map[string]any{"shards": len(refs), "mode": "full"})
		prepared.traceState.recordRuntimeUnit(rtRef)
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
	prof *pgo.Profile,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	maxWorkers int,
	codegenSem *prioritySem,
) ([]ArtifactRef, bool, error) {
	return d.getOrBuildRuntimeUnitWithTrace(ctx, diskCache, spec, goTC, prof, cfg, gcProf, coroMode, baseCodegenCfg, backendOpts, maxWorkers, codegenSem, nil)
}

func (d *Driver) getOrBuildRuntimeUnitWithTrace(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	prof *pgo.Profile,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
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
	ovCfg, err := buildOverlayConfig(
		spec, goTC, gcProfileOverlayTag(gcProf), coroMode.String(),
		cfg.SanitizerEnabled(), true, cfg.BuildTags,
	)
	if err != nil {
		return nil, false, err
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

	rtOpts := backendOpts
	if rtGC.DisableOpt {
		rtOpts.OptLevel = backend.OptO0
	} else if rtOpts.OptLevel == backend.OptO0 {
		rtOpts.OptLevel = backend.OptO2
	}
	cgu, cerr := d.buildRuntimeUnitCGU(ctx, ps, spec, goTC, prof, cfg, gcProf, coroMode, rtOpts)
	if cerr != nil {
		return nil, false, cerr
	}
	hasInit := cguDefinesExternalFunc(cgu, "runtime.init")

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
					compiled, cerr := d.emitCGU(tCtx, shardCGU, rtOpts)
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
) (overlay.Config, error) {
	rtCap, err := resolveRuntimeCapability(spec, gcProf, sched)
	if err != nil {
		return overlay.Config{}, err
	}
	ovCfg := overlay.Config{
		Target:       spec,
		Freestanding: freestanding,
		GCProfile:    rtCap.GCName,
		Scheduler:    rtCap.SchedName,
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
	return ovCfg, nil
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
	ovCfg, err := buildOverlayConfig(spec, goTC, gcProf, sched, sanitizer, false, buildTags)
	if err != nil {
		return cachedOverlay{}, err
	}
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
