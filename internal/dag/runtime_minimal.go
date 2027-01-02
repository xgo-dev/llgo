package dag

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const runtimeMinimalUnitRevision = "llgo-purego-runtime-min-v3"

// canCandidateMinimalDirectMain checks the pre-codegen invariants of
// shouldUseMinimalDirectMain so freestanding builds that might qualify for
// zero-runtime or 1-shard minimal-IO runtime skip eagerly compiling all 8
// full runtime shards in parallel with package codegen.
func canCandidateMinimalDirectMain(
	prepared *preparedBuild,
	diskCache *DiskCache,
	cfg build.Config,
	gcProf gc.Profile,
) bool {
	if prepared == nil || prepared.spec == nil || prepared.facts == nil {
		return false
	}
	if slices.Contains(prepared.reachableOrder, "runtime") {
		return false
	}
	if cfg.Mode != build.ModeExe || cfg.CRTMode == build.CRTHostOwned {
		return false
	}
	if slices.Contains(overlay.NormalizeBuildTags(cfg.BuildTags), "llgo_dsim") {
		return false
	}
	hasGCRoots := false
	hasPkgInits := false
	hasNativeOrCgo := false
	for _, pkgPath := range prepared.reachableOrder {
		l2 := prepared.l2ByPkg[pkgPath]
		if l2 != nil {
			if l2.hasAsm {
				return false
			}
			if gcProf.Caps().NeedsShadowRoots && l2.hasGCRoots {
				hasGCRoots = true
			}
			if l2.hasPkgInit {
				if pf, ok := prepared.facts.PkgFacts(pkgPath); !ok || pf.ReachableInit {
					hasPkgInits = true
				}
			}
			if l2.cgoMeta != nil {
				hasNativeOrCgo = true
			}
		}
		if node := prepared.nodeByPkg[pkgPath]; node != nil {
			if len(node.DarwinFramework) > 0 || len(node.NativeFiles) > 0 {
				hasNativeOrCgo = true
			}
		}
	}
	return shouldUseMinimalDirectMain(prepared, diskCache, cfg, hasGCRoots, hasPkgInits, hasNativeOrCgo)
}

func canFinishMinimalDirectMain(
	prepared *preparedBuild,
	diskCache *DiskCache,
	cfg build.Config,
	gcProf gc.Profile,
	hasNativeOrCgo bool,
) bool {
	if prepared == nil || prepared.facts == nil {
		return false
	}
	hasGCRoots := false
	hasPkgInits := false
	for _, pkgPath := range prepared.reachableOrder {
		l2 := prepared.l2ByPkg[pkgPath]
		if l2 == nil {
			continue
		}
		if l2.hasAsm {
			return false
		}
		if gcProf.Caps().NeedsShadowRoots && l2.hasGCRoots {
			hasGCRoots = true
		}
		if l2.hasPkgInit {
			if pf, ok := prepared.facts.PkgFacts(pkgPath); !ok || pf.ReachableInit {
				hasPkgInits = true
			}
		}
	}
	return shouldUseMinimalDirectMain(prepared, diskCache, cfg, hasGCRoots, hasPkgInits, hasNativeOrCgo)
}

// getOrBuildMinimalRuntimeUnitWithTrace compiles and caches the single-shard
// minimal print/exit runtime unit (osWriteFD, osExit, writeStdout, print*,
// plus optional print_float.go) so minimal freestanding executables never
// compile all 8 shards of the full pure-Go runtime.
func (d *Driver) getOrBuildMinimalRuntimeUnitWithTrace(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	prof *pgo.Profile,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	includeFloat bool,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	codegenSem *prioritySem,
	trace *traceRecorder,
) ([]ArtifactRef, error) {
	rtGC, err := resolveRuntimeUnitGCFlags(cfg, goTC)
	if err != nil {
		return nil, err
	}
	ovCfg, err := buildOverlayConfig(
		spec, goTC, gcProfileOverlayTag(gcProf), coroMode.String(),
		cfg.SanitizerEnabled(), true, cfg.BuildTags,
	)
	if err != nil {
		return nil, err
	}
	ps, err := overlay.ResolveMinimalIO(ovCfg, includeFloat)
	if err != nil {
		return nil, fmt.Errorf("dag: resolve minimal pure-Go runtime overlay: %w", err)
	}

	h := sha256.New()
	writeLenStr(h, runtimeMinimalUnitRevision)
	writeLenStr(h, d.backend.ID())
	fp := d.backend.Fingerprint()
	h.Write(fp[:])
	h.Write(baseCodegenCfg[:])
	h.Write(ps.Hash[:])
	h.Write([]byte{boolByte(includeFloat), boolByte(cfg.DebugInfo)})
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
	objKey := deriveDiskKey("llgo-rt-min-obj-v1", key)
	if ref, hit := getCachedObjectRef(diskCache, objKey, needPCLN); hit {
		return []ArtifactRef{ref}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ref, err := d.doObjFlight(diskCache, objKey, func() (ArtifactRef, error) {
		if ref, hit := getCachedObjectRef(diskCache, objKey, needPCLN); hit {
			return ref, nil
		}
		rtOpts := backendOpts
		if !cfg.DebugInfo && rtOpts.PCLNMode == backend.PCLNEmbedded {
			rtOpts.PCLNMode = backend.PCLNNone
		}
		if rtGC.DisableOpt {
			rtOpts.OptLevel = backend.OptO0
		}
		cgu, cerr := d.buildRuntimeUnitCGUWithMode(ctx, ps, spec, goTC, prof, cfg, gcProf, coroMode, rtOpts, true, includeFloat)
		if cerr != nil {
			return ArtifactRef{}, cerr
		}
		shardID := "runtime#min"
		if includeFloat {
			shardID = "runtime#minf"
		}
		if !cgu.IsFrozen() {
			if err := cgu.VerifyAndFreeze(); err != nil {
				return ArtifactRef{}, fmt.Errorf("dag: freeze minimal runtime CGU %s: %w", shardID, err)
			}
		}

		taskWeight := max(int64(lir.ShardWeight(cgu)), 1)
		if codegenSem != nil {
			release, aerr := codegenSem.Acquire(ctx, packCPUPriority(cpuPrioHeavyCodegen, 0, taskWeight))
			if aerr != nil {
				return ArtifactRef{}, aerr
			}
			defer release()
		}
		cgLane := trace.acquireLane()
		defer trace.releaseLane(cgLane)
		llvmStart := time.Now()
		compiled, cerr := d.emitCGU(ctx, cgu, rtOpts)
		if cerr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: stage 7 compile minimal runtime %s: %w", shardID, cerr)
		}
		payload, perr := selectBackendArtifact(compiled, rtOpts)
		if perr != nil {
			return ArtifactRef{}, fmt.Errorf("dag: minimal runtime %s artifact: %w", shardID, perr)
		}
		trace.recordSpan("llvm:"+shardID, "stage7", cgLane, llvmStart, time.Now(), map[string]any{"pkg": "runtime", "shard": shardID, "bytes": len(payload)})
		return putCachedObjectRef(diskCache, objKey, payload, compiled.PCLN, needPCLN)
	})
	if err != nil {
		return nil, err
	}
	return []ArtifactRef{ref}, nil
}

// resolveDeferredFreestandingRuntime builds the exact freestanding runtime unit
// needed when eager 8-shard compilation was skipped for a minimal-direct-main
// candidate: 0 shards if zero runtime.* symbols are referenced, 1 minimal-IO
// shard if only print/stdout/exit hooks are referenced (concurrent with entry
// main when possible), or the full freestanding runtime unit as fallback.
func (d *Driver) resolveDeferredFreestandingRuntime(
	ctx context.Context,
	diskCache *DiskCache,
	prepared *preparedBuild,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	emitMain bool,
	hasNativeOrCgo bool,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	maxWorkers int,
	codegenSem *prioritySem,
	trace *traceRecorder,
) (refs []ArtifactRef, hasInit bool, entryRef ArtifactRef, entryBuilt bool, err error) {
	if emitMain && canFinishMinimalDirectMain(prepared, diskCache, cfg, gcProf, hasNativeOrCgo) {
		if prepared.cguRuntimeReq&cguRTReqMinimalIO == 0 {
			now := time.Now()
			rtRef := trace.recordSpan("runtime_unit", "stage7", 0, now, now, map[string]any{"shards": 0, "mode": "none"})
			prepared.traceState.recordRuntimeUnit(rtRef)
			return nil, false, ArtifactRef{}, false, nil
		}
		if overlay.SupportsMinimalIO(prepared.spec) {
			includeFloat := prepared.cguRuntimeReq&cguRTReqPrintFloat != 0
			mode := "minimal_io"
			if includeFloat {
				mode = "minimal_io_float"
			}
			rtCh := make(chan synthRuntimeResult, 1)
			go func() {
				rtStart := time.Now()
				minRefs, rerr := d.getOrBuildMinimalRuntimeUnitWithTrace(
					ctx, diskCache, prepared.spec, prepared.goTC, prepared.pgoProfile, cfg, gcProf, coroMode,
					includeFloat, baseCodegenCfg, backendOpts, codegenSem, trace,
				)
				rtRef := trace.recordSpan("runtime_unit", "stage7", 0, rtStart, time.Now(), map[string]any{"shards": len(minRefs), "mode": mode})
				prepared.traceState.recordRuntimeUnit(rtRef)
				rtCh <- synthRuntimeResult{refs: minRefs, err: rerr}
			}()
			var eRef ArtifactRef
			var eErr error
			if entryL2 := prepared.l2ByPkg[prepared.entryPkgPath]; entryL2 == nil || !entryL2.definesMain {
				initSyms, entryOpts := planExeEntryMain(prepared, diskCache, cfg, gcProf, false, hasNativeOrCgo)
				eRef, eErr = d.getOrBuildEntryMain(ctx,
					diskCache, prepared.spec, initSyms, prepared.entryPkgPath+".main", entryOpts, baseCodegenCfg, backendOpts,
				)
				entryBuilt = true
			}
			rtRes := <-rtCh
			if eErr != nil {
				return nil, false, ArtifactRef{}, false, eErr
			}
			if rtRes.err != nil {
				return nil, false, ArtifactRef{}, false, rtRes.err
			}
			return rtRes.refs, false, eRef, entryBuilt, nil
		}
	}
	rtStart := time.Now()
	fullRefs, fullHasInit, rerr := d.getOrBuildRuntimeUnitWithTrace(
		ctx, diskCache, prepared.spec, prepared.goTC, prepared.pgoProfile, cfg, gcProf, coroMode,
		baseCodegenCfg, backendOpts, maxWorkers, codegenSem, trace,
	)
	rtRef := trace.recordSpan("runtime_unit", "stage7", 0, rtStart, time.Now(), map[string]any{"shards": len(fullRefs), "mode": "full"})
	prepared.traceState.recordRuntimeUnit(rtRef)
	return fullRefs, fullHasInit, ArtifactRef{}, false, rerr
}

type earlyDeferredRTResult struct {
	refs       []ArtifactRef
	hasInit    bool
	entryRef   ArtifactRef
	entryBuilt bool
	mode       string // "none", "minimal_io", "minimal_io_float", "full"
	err        error
}

// deferredRuntimeCoordinator starts minimal-IO runtime and minimal direct-main
// entry compilation (or full freestanding runtime on startup requirement) as
// soon as every reachable non-runtime package finishes LIR lowering (or hits
// L3 cache), overlapping those compiles with package LLVM codegen.
type deferredRuntimeCoordinator struct {
	mu      sync.Mutex
	seen    map[string]bool
	rem     int
	reqMask uint8
	started atomic.Bool
	doneCh  chan earlyDeferredRTResult
	launch  func(reqMask uint8)
}

func newDeferredRuntimeCoordinator(
	d *Driver,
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
) *deferredRuntimeCoordinator {
	n := len(prepared.reachableOrder)
	if n == 0 {
		return nil
	}
	omitArgcArgv := !reachableSummariesRefArgcArgv(prepared, diskCache)
	c := &deferredRuntimeCoordinator{
		seen:   make(map[string]bool, n),
		rem:    n,
		doneCh: make(chan earlyDeferredRTResult, 1),
	}
	c.launch = func(reqMask uint8) {
		go func() {
			if reqMask&cguRTReqStartup != 0 || !overlay.SupportsMinimalIO(prepared.spec) {
				rtStart := time.Now()
				fullRefs, fullHasInit, rerr := d.getOrBuildRuntimeUnitWithTrace(
					ctx, diskCache, prepared.spec, prepared.goTC, prepared.pgoProfile, cfg, gcProf, coroMode,
					baseCodegenCfg, backendOpts, maxWorkers, codegenSem, trace,
				)
				rtRef := trace.recordSpan("runtime_unit", "stage7", 0, rtStart, time.Now(), map[string]any{"shards": len(fullRefs), "mode": "full"})
				prepared.traceState.recordRuntimeUnit(rtRef)
				c.doneCh <- earlyDeferredRTResult{refs: fullRefs, hasInit: fullHasInit, mode: "full", err: rerr}
				return
			}
			var entryCh chan struct {
				ref ArtifactRef
				err error
			}
			entryBuilt := false
			if entryL2 := prepared.l2ByPkg[prepared.entryPkgPath]; entryL2 == nil || !entryL2.definesMain {
				entryBuilt = true
				entryCh = make(chan struct {
					ref ArtifactRef
					err error
				}, 1)
				go func() {
					eRef, eErr := d.getOrBuildEntryMain(ctx,
						diskCache, prepared.spec, nil, prepared.entryPkgPath+".main",
						entryMainOpts{
							noUnwind:     true,
							omitArgcArgv: omitArgcArgv,
						}, baseCodegenCfg, backendOpts,
					)
					entryCh <- struct {
						ref ArtifactRef
						err error
					}{ref: eRef, err: eErr}
				}()
			}

			var minRefs []ArtifactRef
			var rerr error
			mode := "none"
			if reqMask&cguRTReqMinimalIO == 0 {
				now := time.Now()
				rtRef := trace.recordSpan("runtime_unit", "stage7", 0, now, now, map[string]any{"shards": 0, "mode": mode})
				prepared.traceState.recordRuntimeUnit(rtRef)
			} else {
				includeFloat := reqMask&cguRTReqPrintFloat != 0
				mode = "minimal_io"
				if includeFloat {
					mode = "minimal_io_float"
				}
				rtStart := time.Now()
				minRefs, rerr = d.getOrBuildMinimalRuntimeUnitWithTrace(
					ctx, diskCache, prepared.spec, prepared.goTC, prepared.pgoProfile, cfg, gcProf, coroMode,
					includeFloat, baseCodegenCfg, backendOpts, codegenSem, trace,
				)
				rtRef := trace.recordSpan("runtime_unit", "stage7", 0, rtStart, time.Now(), map[string]any{"shards": len(minRefs), "mode": mode})
				prepared.traceState.recordRuntimeUnit(rtRef)
			}

			var eRef ArtifactRef
			if entryCh != nil {
				er := <-entryCh
				if er.err != nil && rerr == nil {
					rerr = er.err
				}
				eRef = er.ref
			}
			c.doneCh <- earlyDeferredRTResult{
				refs:       minRefs,
				entryRef:   eRef,
				entryBuilt: entryBuilt,
				mode:       mode,
				err:        rerr,
			}
		}()
	}
	return c
}

func (c *deferredRuntimeCoordinator) notePkg(pkgPath string, mask uint8) {
	if c == nil || pkgPath == "runtime" {
		return
	}
	c.mu.Lock()
	if c.seen[pkgPath] {
		c.mu.Unlock()
		return
	}
	c.seen[pkgPath] = true
	c.reqMask |= mask
	c.rem--
	fire := c.rem == 0
	finalMask := c.reqMask
	c.mu.Unlock()
	if fire && c.started.CompareAndSwap(false, true) {
		c.launch(finalMask)
	}
}

func (c *deferredRuntimeCoordinator) await() (earlyDeferredRTResult, bool) {
	if c == nil || !c.started.Load() {
		return earlyDeferredRTResult{}, false
	}
	return <-c.doneCh, true
}

func (d *Driver) finalizeDeferredFreestandingRuntime(
	ctx context.Context,
	diskCache *DiskCache,
	prepared *preparedBuild,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	emitMain bool,
	hasNativeOrCgo bool,
	earlyRTRes earlyDeferredRTResult,
	earlyRTOK bool,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	maxWorkers int,
	codegenSem *prioritySem,
	trace *traceRecorder,
) (refs []ArtifactRef, hasInit bool, entryRef ArtifactRef, entryBuilt bool, err error) {
	useEarly := earlyRTOK && (earlyRTRes.mode == "full" || (emitMain && canFinishMinimalDirectMain(prepared, diskCache, cfg, gcProf, hasNativeOrCgo)))
	if useEarly {
		if earlyRTRes.err != nil {
			return nil, false, ArtifactRef{}, false, earlyRTRes.err
		}
		if emitMain && earlyRTRes.entryBuilt {
			return earlyRTRes.refs, earlyRTRes.hasInit, earlyRTRes.entryRef, true, nil
		}
		return earlyRTRes.refs, earlyRTRes.hasInit, ArtifactRef{}, false, nil
	}
	return d.resolveDeferredFreestandingRuntime(
		ctx, diskCache, prepared, cfg, gcProf, coroMode, emitMain, hasNativeOrCgo,
		baseCodegenCfg, backendOpts, maxWorkers, codegenSem, trace,
	)
}

func (d *Driver) startBuildRuntimeCoordination(
	ctx context.Context,
	diskCache *DiskCache,
	prepared *preparedBuild,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	maxWorkers int,
	cpuSem *prioritySem,
	trace *traceRecorder,
) (<-chan synthRuntimeResult, bool) {
	if slices.Contains(prepared.reachableOrder, "runtime") {
		return nil, false
	}
	if canCandidateMinimalDirectMain(prepared, diskCache, cfg, gcProf) {
		prepared.earlyRT = newDeferredRuntimeCoordinator(
			d, ctx, diskCache, prepared, cfg, gcProf, coroMode,
			baseCodegenCfg, backendOpts, maxWorkers, cpuSem, trace,
		)
		return nil, true
	}
	return d.startRuntimeUnitAsync(ctx, diskCache, prepared, cfg, gcProf, coroMode, baseCodegenCfg, backendOpts, maxWorkers, cpuSem, trace), false
}

func (d *Driver) appendDeferredRuntimeInputs(
	ctx context.Context,
	diskCache *DiskCache,
	diskWriter *asyncDiskWriter,
	prepared *preparedBuild,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	deferredRuntimeUnit, emitMain, hasNativeForMinimal bool,
	earlyRTRes earlyDeferredRTResult,
	earlyRTOK bool,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	maxWorkers int,
	cpuSem *prioritySem,
	artifactKind linker.InputKind,
	synthRuntimeHasInit *bool,
	inputs *[]linker.Input,
	inputDigests *[][32]byte,
	pclnRefs *[]ArtifactRef,
	trace *traceRecorder,
) (ArtifactRef, bool, error) {
	if !deferredRuntimeUnit {
		return ArtifactRef{}, false, nil
	}
	diskWriter.Flush()
	defRefs, hasInit, prebuiltEntryRef, prebuiltEntryOK, derr := d.finalizeDeferredFreestandingRuntime(
		ctx, diskCache, prepared, cfg, gcProf, coroMode, emitMain, hasNativeForMinimal,
		earlyRTRes, earlyRTOK, baseCodegenCfg, backendOpts, maxWorkers, cpuSem, trace,
	)
	if derr != nil {
		return ArtifactRef{}, false, derr
	}
	*synthRuntimeHasInit = hasInit
	for _, ref := range defRefs {
		*inputs = append(*inputs, linker.Input{Path: ref.Path, Kind: artifactKind})
		*inputDigests = append(*inputDigests, ref.Digest)
		if ref.PCLNPath != "" {
			*pclnRefs = append(*pclnRefs, ref)
		}
	}
	return prebuiltEntryRef, prebuiltEntryOK, nil
}

func (d *Driver) appendExeEntryAndTargetObjects(
	ctx context.Context,
	diskCache *DiskCache,
	prepared *preparedBuild,
	nativeTC *toolchain.NativeToolchain,
	cfg build.Config,
	gcProf gc.Profile,
	effDbg, synthRuntimeHasInit, hasNativeOrCgo bool,
	prebuiltEntryRef ArtifactRef,
	prebuiltEntryOK bool,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	artifactKind linker.InputKind,
	libcFlags []string,
	inputs *[]linker.Input,
	inputDigests *[][32]byte,
	pclnRefs *[]ArtifactRef,
) error {
	if entryL2 := prepared.l2ByPkg[prepared.entryPkgPath]; entryL2 == nil || !entryL2.definesMain {
		entryRef := prebuiltEntryRef
		if !prebuiltEntryOK {
			initSyms, entryOpts := planExeEntryMain(prepared, diskCache, cfg, gcProf, synthRuntimeHasInit, hasNativeOrCgo)
			var err error
			entryRef, err = d.getOrBuildEntryMain(ctx,
				diskCache, prepared.spec, initSyms, prepared.entryPkgPath+".main", entryOpts, baseCodegenCfg, backendOpts,
			)
			if err != nil {
				return err
			}
		}
		*inputs = append(*inputs, linker.Input{Path: entryRef.Path, Kind: artifactKind})
		*inputDigests = append(*inputDigests, entryRef.Digest)
		if entryRef.PCLNPath != "" {
			*pclnRefs = append(*pclnRefs, entryRef)
		}
	}
	return d.appendTargetExtraObjects(ctx, diskCache, prepared.spec, nativeTC, cfg, effDbg, libcFlags, inputs, inputDigests)
}
