package dag

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

type pkgCodegenFlightKey struct {
	cacheDir    string
	preObjKey   [32]byte
	manifestKey [32]byte
	needPCLN    bool
}

type asmCodegenFlightKey struct {
	cacheDir       string
	asmManifestKey [32]byte
}

type pkgCodegenFlightResult struct {
	refs                []ArtifactRef
	needsRuntimeStartup bool
	runtimeReq          uint8
	wasmCallSigs        []string
	codegenSpans        []traceSpanRef
}

type asmCodegenFlightResult struct {
	refs         []ArtifactRef
	codegenSpans []traceSpanRef
}

type testBuildModeCtxKey struct{}

func withTestBuildMode(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, testBuildModeCtxKey{}, true)
}

func isTestBuildMode(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(testBuildModeCtxKey{}).(bool)
	return v
}

type pkgAffinityCtxKey struct{}

func withPkgAffinity(ctx context.Context, rank int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, pkgAffinityCtxKey{}, rank)
}

func pkgAffinityFrom(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	v, _ := ctx.Value(pkgAffinityCtxKey{}).(int)
	return v
}

// selectSharedStdPkgs selects entry-independent standard library dependency
// packages for KeepAllSafeStd during `llgo test` builds and unoptimized (-O0)
// executable builds so programs share compiled midend/lower/LLVM artifacts
// instead of recompiling runtime/fmt/os/reflect per binary. Optimized builds
// (-O1/-O2/-O3/-Os/-Oz) and LTO builds keep full closed-world stdlib pruning.
func effectiveCohortAffinity(prep *preparedBuild, isShared bool, pkgAffinity int) int {
	cohortBase := 1024
	if prep != nil && prep.facts != nil && prep.facts.HasCCallback() {
		cohortBase = 0
	}
	if isShared {
		return cohortBase
	}
	return cohortBase + min(max(pkgAffinity, 0), 1023)
}

func isHeavyAppOnlyStdPkg(pkgPath string) bool {
	return pkgPath == "net/http" ||
		len(pkgPath) > len("net/http/") && pkgPath[:len("net/http/")] == "net/http/" ||
		pkgPath == "crypto/tls" ||
		pkgPath == "crypto/x509"
}

func selectSharedStdPkgs(ctx context.Context, cfg build.Config, prep *preparedBuild) []string {
	if prep == nil || prep.spec == nil {
		return nil
	}
	testMode := isTestBuildMode(ctx)
	if !testMode && cfg.OptLevel != build.OptO0 {
		return nil
	}
	explicitSizeOpt := cfg.OptLevel == build.OptOz || (cfg.OptLevel == build.OptOs && !cfg.OptLevelAutoPGO)
	if cfg.Mode != build.ModeExe || explicitSizeOpt {
		return nil
	}
	if lto, err := parseLTOMode(cfg.LTO); err != nil || lto {
		return nil
	}
	if prep.spec.IsBareMetal() || prep.spec.IsWasm() {
		return nil
	}
	if cfg.Cover && len(cfg.CoverPkg) > 0 {
		return nil
	}
	baseGC := build.GCFlagsPkgOptions{SaturatingFloatToInt: cfg.SaturatingFloatToInt}
	out := make([]string, 0, len(prep.topo))
	for _, node := range prep.topo {
		if node == nil || !node.IsStd() || node.IsTest() {
			continue
		}
		p := prep.pkgPathByID[node.ID]
		if p == "" || p == prep.entryPkgPath {
			continue
		}
		if !testMode && isHeavyAppOnlyStdPkg(p) {
			continue
		}
		if isCmdLinePkg(cfg, prep, p, node.PkgPath) {
			continue
		}
		if len(cfg.GCFlags) > 0 {
			gcOpts, err := resolvePkgGCFlags(cfg, prep, p)
			if err != nil || gcOpts != baseGC {
				continue
			}
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

// startGoPkgWithFlight lowers and plans shards for pPath under bounded
// pending-plan and midend guards, then releases the midend slot immediately
// while dispatched LLVM shard compiles complete asynchronously on cpuSem.
func (d *Driver) startGoPkgWithFlight(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	pl *pkgCodegenPlan,
	pPath string,
	pkgShardOpts lir.ShardOptions,
	needPCLN bool,
	workerCap int,
	pendingPlansSem *prioritySem,
	midGuard *prioritySem,
	cpuSem *prioritySem,
	gcProf gc.Profile,
	coroMode compiler.CoroMode,
	backendOpts backend.Options,
	memEstBytes int64,
	workCost int64,
	pkgAffinity int,
	onAsyncErr func(error),
	onMidEndDone func(),
	counters *codegenCounters,
	trace *traceRecorder,
) error {
	isExec := d.isExecCompiler()
	preObjKey := pl.preObjKey
	manifestKey := pl.manifestKey
	sliceHash := pl.sliceHash
	pkgCfg := pl.pkgCfg
	disableOpt := pl.disableOpt

	runBuild := func(runCtx context.Context, onLowerDone func()) (pkgCodegenFlightResult, error) {
		localPl := &pkgCodegenPlan{
			pkgPath:     pPath,
			preObjKey:   preObjKey,
			manifestKey: manifestKey,
			sliceHash:   sliceHash,
			pkgCfg:      pkgCfg,
			disableOpt:  disableOpt,
		}
		if !cfg.ForceRebuild && tryLoadCachedPkgObjs(prep, diskCache, pPath, needPCLN, localPl, counters) {
			prep.earlyRT.notePkg(pPath, localPl.runtimeReq)
			return pkgCodegenFlightResult{
				refs:                localPl.goReady,
				needsRuntimeStartup: localPl.needsRuntimeStartup,
				runtimeReq:          localPl.runtimeReq,
				wasmCallSigs:        localPl.wasmCallSigs,
			}, nil
		}

		isShared := prep.facts != nil && prep.facts.IsSharedStdPkg(pPath)
		effAffinity := effectiveCohortAffinity(prep, isShared, pkgAffinity)

		// Lock order: pendingPlansSem -> midGuard -> cpuSem.
		var releasePending func()
		if pendingPlansSem != nil {
			slots := pendingPlanSlots(pendingPlansSem.Cap(), memEstBytes)
			rel, perr := pendingPlansSem.AcquireSlots(runCtx, workCost, slots)
			if perr != nil {
				return pkgCodegenFlightResult{}, perr
			}
			releasePending = rel
		}
		var pendingOnce sync.Once
		freePending := func() {
			pendingOnce.Do(func() {
				if releasePending != nil {
					releasePending()
				}
			})
		}

		var releaseMidGuard func()
		if midGuard != nil && !isExec {
			slots := midendGuardSlots(midGuard.Cap(), memEstBytes, isExec, cpuSem.InUse(), cpuSem.Cap())
			rel, gerr := midGuard.AcquireSlots(runCtx, workCost, slots)
			if gerr != nil {
				freePending()
				return pkgCodegenFlightResult{}, gerr
			}
			releaseMidGuard = rel
		}
		releaseCPU, aerr := cpuSem.Acquire(runCtx, packCPUPriority(cpuPrioMidEnd, effAffinity, workCost))
		if aerr != nil {
			if releaseMidGuard != nil {
				releaseMidGuard()
			}
			freePending()
			return pkgCodegenFlightResult{}, aerr
		}

		pkgBackendOpts := backendOpts
		if localPl.disableOpt {
			pkgBackendOpts.OptLevel = backend.OptO0
		}
		br := d.makeBodyReader(runCtx, cfg, prep, diskCache)
		midLane := trace.acquireLane()
		cgu, timing, err := d.lowerPackageToCGU(runCtx, cfg, prep, pPath, diskCache, coroMode, gcProf, br, pkgBackendOpts, false, midLane, trace)
		trace.releaseLane(midLane)
		if err != nil {
			releaseCPU()
			if releaseMidGuard != nil {
				releaseMidGuard()
			}
			freePending()
			return pkgCodegenFlightResult{}, err
		}
		counters.overheadNS.Add(timing.overhead.Nanoseconds())
		counters.midEndNS.Add(timing.midEnd.Nanoseconds())
		counters.lowerNS.Add(timing.lower.Nanoseconds())

		l2 := prep.l2ByPkg[pPath]
		if pPath == prep.entryPkgPath {
			l2.releasePkg()
			l2.clearExportRawIfSaved()
			maybeReclaimGiantPkgMemory(memEstBytes)
		} else if l2.hasExportBackup() {
			l2.releaseFullPkg()
			maybeReclaimGiantPkgMemory(memEstBytes)
		}
		if onMidEndDone != nil {
			onMidEndDone()
		}
		if pPath != "runtime" {
			localPl.runtimeReq = analyzeCGURuntimeReq(cgu)
			localPl.needsRuntimeStartup = localPl.runtimeReq&cguRTReqStartup != 0
			saveCGURuntimeReqMask(diskCache, localPl.preObjKey, localPl.runtimeReq)
			prep.earlyRT.notePkg(pPath, localPl.runtimeReq)
		}
		recordWasmSigsIfNeeded(prep, diskCache, cgu, localPl)
		err = d.planPackageShards(cgu, pkgShardOpts, localPl, diskCache, needPCLN, counters)
		cgu = nil
		releaseCPU()
		if releaseMidGuard != nil {
			releaseMidGuard()
		}
		if err != nil {
			freePending()
			return pkgCodegenFlightResult{}, err
		}
		if pPath == prep.entryPkgPath {
			maybeReclaimGiantPkgMemory(memEstBytes)
		}

		var (
			tasks      []weightedCodegenTask
			spanMu     sync.Mutex
			shardSpans []traceSpanRef
		)
		addTask := func(schedWeight, linearWeight int64, fn func(context.Context) error) {
			tasks = append(tasks, weightedCodegenTask{
				weight:       schedWeight,
				linearWeight: linearWeight,
				run:          fn,
			})
		}
		onSpan := func(ref traceSpanRef) {
			if ref.end.IsZero() {
				return
			}
			spanMu.Lock()
			shardSpans = append(shardSpans, ref)
			spanMu.Unlock()
		}
		d.appendLazyShardCodegenTasksWithPrio(
			localPl, diskCache, cpuSem, pkgBackendOpts, prep.traceState, isShared, effAffinity, onSpan, freePending, counters, trace, addTask,
		)
		if len(tasks) == 0 {
			freePending()
		} else {
			// Lowering and shard planning are done; unblock the outer midend
			// action immediately so subsequent packages can lower while shards
			// run independently on cpuSem.
			onLowerDone()
			if memEstBytes >= giantGoIRFreeThreshold || maxWeightedTaskWeight(tasks) >= giantShardWeightThreshold {
				maybeReclaimGiantPkgMemory(giantGoIRFreeThreshold)
			}
			if err := runCodegenTasks(runCtx, workerCap, tasks); err != nil {
				freePending()
				if onAsyncErr != nil {
					onAsyncErr(err)
				}
				return pkgCodegenFlightResult{}, err
			}
		}
		freePending()
		if localPl.goShardCount > 1 && localPl.goNeedsManifest {
			storeKeyManifest(diskCache, localPl.manifestKey, localPl.goShardKeys)
		}
		localPl.goShardPlan = nil
		refs := localPl.goReady
		if len(refs) == 0 {
			refs = localPl.goShardRefs
		}
		return pkgCodegenFlightResult{
			refs:                refs,
			needsRuntimeStartup: localPl.needsRuntimeStartup,
			runtimeReq:          localPl.runtimeReq,
			wasmCallSigs:        localPl.wasmCallSigs,
			codegenSpans:        shardSpans,
		}, nil
	}

	applyResult := func(res pkgCodegenFlightResult, shared bool) {
		pl.goReady = res.refs
		pl.needsRuntimeStartup = res.needsRuntimeStartup
		pl.runtimeReq = res.runtimeReq
		pl.wasmCallSigs = res.wasmCallSigs
		pl.goShardPlan = nil
		if shared {
			prep.earlyRT.notePkg(pPath, pl.runtimeReq)
			counters.cacheHitCnt.Add(int64(len(res.refs)))
			for _, sp := range res.codegenSpans {
				prep.traceState.addSharedCodegenSpan(sp)
			}
		}
	}

	if cfg.ForceRebuild {
		var oneShot sharedFlight[struct{}, pkgCodegenFlightResult]
		ticket, _, err := oneShot.Start(ctx, struct{}{}, runBuild)
		if err != nil {
			return err
		}
		pl.waitGo = func(wCtx context.Context) error {
			res, shared, werr := ticket.Wait(wCtx)
			if werr != nil {
				return werr
			}
			applyResult(res, shared)
			return nil
		}
		pl.abortGo = ticket.Abort
		return nil
	}

	cacheDir := ""
	if diskCache != nil {
		cacheDir = diskCache.Dir()
	}
	key := pkgCodegenFlightKey{
		cacheDir:    cacheDir,
		preObjKey:   preObjKey,
		manifestKey: manifestKey,
		needPCLN:    needPCLN,
	}
	ticket, _, err := d.pkgFlight.Start(ctx, key, runBuild)
	if err != nil {
		return err
	}
	pl.waitGo = func(wCtx context.Context) error {
		res, shared, werr := ticket.Wait(wCtx)
		if werr != nil {
			return werr
		}
		applyResult(res, shared)
		return nil
	}
	pl.abortGo = ticket.Abort
	return nil
}

func computePkgAsmKeyAndLiveSyms(
	b backend.Backend,
	prep *preparedBuild,
	pPath string,
	l2 *l2Entry,
	baseCodegenCfg [32]byte,
) (manifestKey [32]byte, asmSigs map[string]plan9asm.FuncSig, asmGoAsmH string, asmSymAliases map[string]string, asmLiveSyms map[string]bool) {
	asmSigs, asmGoAsmH, asmSymAliases = l2.asmMetaSnapshot()
	var asmSalt [32]byte
	if pPath == "reflect" && prep.facts != nil && !prep.facts.IsSharedStdPkg(pPath) && !prep.facts.ProgramCaps().PluginHostOpenWorld {
		asmLiveSyms = make(map[string]bool, 2)
		callReflect, callMethod := prep.facts.ReflectAsmReachable()
		if callReflect {
			asmLiveSyms["reflect.callReflect"] = true
			asmSalt[0] |= 1
		}
		if callMethod {
			asmLiveSyms["reflect.callMethod"] = true
			asmSalt[0] |= 2
		}
		asmSalt[1] = 2
	}
	manifestKey = ObjectKey(b, computePreAsmKey(l2.l2Key, asmSigs, asmGoAsmH, asmSymAliases), asmSalt, baseCodegenCfg)
	return manifestKey, asmSigs, asmGoAsmH, asmSymAliases, asmLiveSyms
}

func (d *Driver) compileAsmPkgWithFlight(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	pl *pkgCodegenPlan,
	pPath string,
	l2 *l2Entry,
	workerCap int,
	cpuSem *prioritySem,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	asmWorkCost int64,
	pkgAffinity int,
	counters *codegenCounters,
	trace *traceRecorder,
) error {
	manifestKey, asmSigs, asmGoAsmH, asmSymAliases, asmLiveSyms := computePkgAsmKeyAndLiveSyms(d.backend, prep, pPath, l2, baseCodegenCfg)
	pl.asmManifestKey = manifestKey
	if !cfg.ForceRebuild {
		if refs, hit := loadKeyManifestRefs(diskCache, pl.asmManifestKey, true); hit {
			pl.asmHit = true
			pl.asmReady = refs
			counters.cacheHitCnt.Add(int64(len(refs)))
			return nil
		}
	}
	if _, ok := d.backend.(backend.IRCompiler); !ok {
		return fmt.Errorf("dag: backend %q does not implement backend.IRCompiler required for plan9asm", d.backend.ID())
	}

	isShared := prep.facts != nil && prep.facts.IsSharedStdPkg(pPath)
	effAffinity := effectiveCohortAffinity(prep, isShared, pkgAffinity)
	runAsm := func(runCtx context.Context) (asmCodegenFlightResult, error) {
		if !cfg.ForceRebuild {
			if refs, hit := loadKeyManifestRefs(diskCache, pl.asmManifestKey, true); hit {
				counters.cacheHitCnt.Add(int64(len(refs)))
				return asmCodegenFlightResult{refs: refs}, nil
			}
		}
		node := prep.nodeByPkg[pPath]
		asmSrcs, serr := readAsmSources(node, prep.effectiveOverlay)
		if serr != nil {
			return asmCodegenFlightResult{}, serr
		}
		asmHeaders := readAsmHeaders(node, prep.goTC, prep.effectiveOverlay)
		if asmGoAsmH != "" {
			if asmHeaders == nil {
				asmHeaders = make(map[string]string, 1)
			}
			if _, exists := asmHeaders["go_asm.h"]; !exists {
				asmHeaders["go_asm.h"] = asmGoAsmH
			}
		}
		releaseAsm, aerr := cpuSem.Acquire(runCtx, packCPUPriority(cpuPrioCriticalCodegen, 0, max(asmWorkCost, 64<<10)))
		if aerr != nil {
			return asmCodegenFlightResult{}, aerr
		}
		asmLane := trace.acquireLane()
		asmStart := time.Now()
		asmUnit, asmErr := plan9asm.Compile(plan9asm.Config{
			PkgPath:    pPath,
			Target:     prep.spec,
			Headers:    asmHeaders,
			Sigs:       asmSigs,
			SymAliases: asmSymAliases,
			LiveSyms:   asmLiveSyms,
		}, asmSrcs)
		asmEnd := time.Now()
		trace.releaseLane(asmLane)
		releaseAsm()
		if asmErr != nil {
			return asmCodegenFlightResult{}, fmt.Errorf("dag: plan9asm %s: %w", pPath, asmErr)
		}
		counters.plan9AsmNS.Add(asmEnd.Sub(asmStart).Nanoseconds())
		asmRef := trace.recordSpan("plan9asm:"+pPath, "stage7", asmLane, asmStart, asmEnd, map[string]any{"pkg": pPath, "files": len(asmUnit.Files)})
		trace.recordFlow(prep.traceState.ipaRef(), asmRef)
		prep.traceState.recordAsm(pPath, asmRef)

		asmKeys := make([][32]byte, len(asmUnit.Files))
		asmRefs := make([]ArtifactRef, len(asmUnit.Files))
		tasks := make([]weightedCodegenTask, 0, len(asmUnit.Files))
		var (
			spanMu   sync.Mutex
			asmSpans []traceSpanRef
		)
		for ai, af := range asmUnit.Files {
			asmIdx := ai
			asmFile := af
			asmKey := ObjectKey(d.backend, af.Hash, [32]byte{}, baseCodegenCfg)
			asmKeys[ai] = asmKey
			taskWeight := max(int64(len(asmFile.IR))*4, 1)
			prioWeight := codegenCPUPriority(isShared, effAffinity, taskWeight)
			tasks = append(tasks, weightedCodegenTask{
				weight:       taskWeight,
				linearWeight: taskWeight,
				run: func(tCtx context.Context) error {
					if err := tCtx.Err(); err != nil {
						return err
					}
					if ref, hit, gerr := diskCache.Get(asmKey); gerr == nil && hit {
						counters.cacheHitCnt.Add(1)
						asmRefs[asmIdx] = ref
						return nil
					}
					ref, err := d.doObjFlight(diskCache, asmKey, func() (ArtifactRef, error) {
						if ref, hit, gerr := diskCache.Get(asmKey); gerr == nil && hit {
							counters.cacheHitCnt.Add(1)
							return ref, nil
						}
						release, aerr := cpuSem.Acquire(tCtx, prioWeight)
						if aerr != nil {
							return ArtifactRef{}, aerr
						}
						defer release()
						cgLane := trace.acquireLane()
						llvmStart := time.Now()
						// Plan 9 assembly routines (e.g. syscall.rawVforkSyscall,
						// internal/runtime/syscall/linux.Syscall6) are never race-instrumented
						// in Go; passing -fsanitize=thread to Clang would still inject
						// __tsan_func_entry/__tsan_func_exit into post-clone child syscalls.
						asmOpts := backendOpts
						asmOpts.Race = false
						out, cerr := d.emit(tCtx, nil, asmFile.IR, asmOpts)
						if cerr != nil {
							trace.releaseLane(cgLane)
							return ArtifactRef{}, fmt.Errorf("dag: llvm plan9asm %s (%s): %w", pPath, asmFile.Name, cerr)
						}
						payload, perr := selectBackendArtifact(out, backendOpts)
						if perr != nil {
							trace.releaseLane(cgLane)
							return ArtifactRef{}, fmt.Errorf("dag: llvm plan9asm %s (%s): %w", pPath, asmFile.Name, perr)
						}
						llvmEnd := time.Now()
						trace.releaseLane(cgLane)
						counters.llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
						llvmRef := trace.recordSpan("llvm:plan9asm:"+pPath+":"+asmFile.Name, "stage7", cgLane, llvmStart, llvmEnd, map[string]any{"pkg": pPath, "file": asmFile.Name, "bytes": len(payload)})
						prep.traceState.recordCodegen(pPath, true, llvmRef)
						spanMu.Lock()
						asmSpans = append(asmSpans, llvmRef)
						spanMu.Unlock()
						ref, serr := diskCache.PutBytes(asmKey, payload)
						if serr != nil {
							return ArtifactRef{}, fmt.Errorf("dag: cache L3 asm artifact %s (%s): %w", pPath, asmFile.Name, serr)
						}
						counters.rebuiltCnt.Add(1)
						return ref, nil
					})
					if err != nil {
						return err
					}
					asmRefs[asmIdx] = ref
					return nil
				},
			})
		}
		if len(tasks) > 0 {
			if err := runCodegenTasks(runCtx, workerCap, tasks); err != nil {
				return asmCodegenFlightResult{}, err
			}
		}
		storeKeyManifest(diskCache, pl.asmManifestKey, asmKeys)
		return asmCodegenFlightResult{refs: asmRefs, codegenSpans: asmSpans}, nil
	}

	var (
		res    asmCodegenFlightResult
		shared bool
		err    error
	)
	if cfg.ForceRebuild {
		res, err = runAsm(ctx)
	} else {
		cacheDir := ""
		if diskCache != nil {
			cacheDir = diskCache.Dir()
		}
		key := asmCodegenFlightKey{
			cacheDir:       cacheDir,
			asmManifestKey: pl.asmManifestKey,
		}
		res, shared, err = d.asmFlight.Do(ctx, key, runAsm)
	}
	if err != nil {
		return err
	}
	pl.asmHit = true
	pl.asmReady = res.refs
	if shared {
		counters.cacheHitCnt.Add(int64(len(res.refs)))
		for _, sp := range res.codegenSpans {
			prep.traceState.addSharedCodegenSpan(sp)
		}
	}
	return nil
}
