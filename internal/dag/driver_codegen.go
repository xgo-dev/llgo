package dag

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

type pkgCodegenPlan struct {
	pkgPath        string
	preObjKey      [32]byte
	manifestKey    [32]byte
	sliceHash      [32]byte
	pkgCfg         [32]byte
	goReady        []ArtifactRef
	goShards       []*lir.CGU
	goShardKeys    [][32]byte
	goShardRefs    []ArtifactRef
	asmManifestKey [32]byte
	asmHit         bool
	asmReady       []ArtifactRef
	asmFiles       []plan9asm.CompiledFile
	asmKeys        [][32]byte
	asmRefs        []ArtifactRef
}

// lowerPackageToCGU runs Stages 4, 5, and 6 for one package. Shared by both
// compileReachableCGUs and InspectPackages to eliminate duplicate pipelines.
func (d *Driver) lowerPackageToCGU(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	pkgPath string,
	diskCache *DiskCache,
	coroMode coro.Mode,
	gcProf gc.Profile,
	readBody func(string) (goir.Func, bool),
	tid int,
	trace *traceRecorder,
) (*lir.CGU, time.Duration, time.Duration, error) {
	midStart := time.Now()
	gpkg, err := d.materializeGoIR(ctx, cfg, prep, pkgPath, diskCache)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("dag: materialize goir %s: %w", pkgPath, err)
	}
	work := gpkg.Derive()
	if err := opt.RunOn(work, prep.facts, opt.Options{
		Target:   prep.spec,
		ReadBody: readBody,
	}); err != nil {
		return nil, 0, 0, fmt.Errorf("dag: stage 4 opt %s: %w", pkgPath, err)
	}
	if err := coro.LowerInto(work, prep.facts, coro.Options{
		Mode:         coroMode,
		OptimizeSize: cfg.OptLevel == build.OptOz,
	}); err != nil {
		return nil, 0, 0, fmt.Errorf("dag: stage 5 coro %s: %w", pkgPath, err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		return nil, 0, 0, fmt.Errorf("dag: midend verify %s: %w", pkgPath, err)
	}
	midEnd := time.Now()
	midDur := midEnd.Sub(midStart)
	if trace != nil {
		trace.recordSpan("midend:"+pkgPath, "stage4_5", tid, midStart, midEnd, map[string]any{"pkg": pkgPath})
	}

	lowStart := time.Now()
	l2 := prep.l2ByPkg[pkgPath]
	lowerOpts := makeLowerOptions(prep.spec, l2.goVersion, gcProf, cfg.DebugInfo, prep.pkgOverrides[pkgPath])
	cgu, err := lower.Run(work, prep.facts, lowerOpts)
	if err != nil {
		return nil, midDur, 0, fmt.Errorf("dag: stage 6 lower %s: %w", pkgPath, err)
	}
	lowEnd := time.Now()
	lowDur := lowEnd.Sub(lowStart)
	if trace != nil {
		trace.recordSpan("lower:"+pkgPath, "stage6", tid, lowStart, lowEnd, map[string]any{"pkg": pkgPath})
	}
	return cgu, midDur, lowDur, nil
}

// compileReachableCGUs executes Stages 4-7 across all reachable packages on the
// single shared session Scheduler (Phase A: parallel MidEnd/Lower/Shard + L3/Asm
// cache lookup; Phase B: flat parallel Stage 7 backend compilation of all shards
// and Plan 9 assembly units without nested Scheduler oversubscription).
func (d *Driver) compileReachableCGUs(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
	sched *Scheduler,
	gcProf gc.Profile,
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
	metrics *BuildMetrics,
	trace *traceRecorder,
) (map[string][]ArtifactRef, error) {
	var (
		rebuiltCnt  atomic.Int64
		cacheHitCnt atomic.Int64
		midEndNS    atomic.Int64
		lowerNS     atomic.Int64
		plan9AsmNS  atomic.Int64
		llvmNS      atomic.Int64
	)

	plans := make([]pkgCodegenPlan, len(prep.reachableOrder))
	phaseAActions := make([]Action, len(prep.reachableOrder))

	for i, pkgPath := range prep.reachableOrder {
		idx := i
		pPath := pkgPath
		l2 := prep.l2ByPkg[pPath]
		tid := 10 + idx

		phaseAActions[i] = Action{
			ID:       "midend:" + pPath,
			Stage:    "midend",
			Priority: PriorityMidEnd,
			EstBytes: max(estimateGoIRBytes(l2.pkg), 1<<20),
			Run: func(runCtx context.Context) error {
				if err := runCtx.Err(); err != nil {
					return err
				}
				pl := &plans[idx]
				pl.pkgPath = pPath
				pl.pkgCfg = StringOverridesConfig(baseCodegenCfg, prep.pkgOverrides[pPath])
				if pPath == prep.entryPkgPath {
					pl.pkgCfg = StartupConfig(pl.pkgCfg, prep.facts.ProgramCaps().RuntimeInitFlags)
				}
				pl.sliceHash = prep.facts.SliceHash(pPath)
				pl.preObjKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, pl.pkgCfg)
				pl.manifestKey = ObjectKey(d.backend, l2.l2Key, pl.sliceHash, shardManifestConfig(pl.pkgCfg, d.shardOpts))

				if ref, hit, gerr := diskCache.Get(pl.preObjKey); gerr == nil && hit {
					cacheHitCnt.Add(1)
					pl.goReady = []ArtifactRef{ref}
				} else if refs, hit := loadKeyManifestRefs(diskCache, pl.manifestKey, false); hit {
					cacheHitCnt.Add(int64(len(refs)))
					pl.goReady = refs
				} else {
					readBody := d.makeBodyReader(runCtx, cfg, prep, diskCache)
					cgu, midDur, lowDur, err := d.lowerPackageToCGU(
						runCtx, cfg, prep, pPath, diskCache, coroMode, gcProf, readBody, tid, trace,
					)
					if err != nil {
						return err
					}
					midEndNS.Add(midDur.Nanoseconds())
					lowerNS.Add(lowDur.Nanoseconds())

					shards, err := lir.ShardCGU(cgu, d.shardOpts)
					if err != nil {
						return fmt.Errorf("dag: stage 7 shard %s: %w", pPath, err)
					}
					pl.goShards = shards
					pl.goShardKeys = make([][32]byte, len(shards))
					pl.goShardRefs = make([]ArtifactRef, len(shards))
					for si, sc := range shards {
						pl.goShardKeys[si] = ObjectKey(d.backend, sc.Hash, pl.sliceHash, pl.pkgCfg)
					}
				}

				if l2.hasAsm {
					pl.asmManifestKey = ObjectKey(d.backend, computePreAsmKey(l2.l2Key, l2.asmSigs), [32]byte{}, baseCodegenCfg)
					if refs, hit := loadKeyManifestRefs(diskCache, pl.asmManifestKey, true); hit {
						pl.asmHit = true
						pl.asmReady = refs
						cacheHitCnt.Add(int64(len(refs)))
					} else {
						if _, ok := d.backend.(backend.IRCompiler); !ok {
							return fmt.Errorf("dag: backend %q does not implement backend.IRCompiler required for Stage 7 plan9asm", d.backend.ID())
						}
						node := prep.nodeByPkg[pPath]
						asmSrcs, serr := readAsmSources(node, prep.effectiveOverlay)
						if serr != nil {
							return serr
						}
						asmHeaders := readAsmHeaders(node, prep.effectiveOverlay)
						asmStart := time.Now()
						asmUnit, asmErr := plan9asm.Compile(plan9asm.Config{
							PkgPath: pPath,
							Target:  prep.spec,
							Headers: asmHeaders,
							Sigs:    l2.asmSigs,
						}, asmSrcs)
						if asmErr != nil {
							return fmt.Errorf("dag: stage 7 plan9asm %s: %w", pPath, asmErr)
						}
						asmEnd := time.Now()
						plan9AsmNS.Add(asmEnd.Sub(asmStart).Nanoseconds())
						trace.recordSpan("plan9asm:"+pPath, "stage7", tid, asmStart, asmEnd, map[string]any{
							"pkg":   pPath,
							"files": len(asmUnit.Files),
						})
						pl.asmFiles = asmUnit.Files
						pl.asmKeys = make([][32]byte, len(asmUnit.Files))
						pl.asmRefs = make([]ArtifactRef, len(asmUnit.Files))
						for ai, af := range asmUnit.Files {
							pl.asmKeys[ai] = ObjectKey(d.backend, af.Hash, [32]byte{}, baseCodegenCfg)
						}
					}
				}
				return nil
			},
		}
	}

	if _, err := sched.Run(ctx, phaseAActions); err != nil {
		return nil, err
	}

	// Phase B: Flatten all Stage 7 shard and Plan 9 asm compilations onto the SAME Scheduler.
	var stage7Actions []Action
	irCompiler, _ := d.backend.(backend.IRCompiler)

	for i := range plans {
		pl := &plans[i]
		tid := 100 + i

		if len(pl.goShards) == 1 {
			cgu := pl.goShards[0]
			preKey := pl.preObjKey
			cguKey := pl.goShardKeys[0]
			pkgPath := pl.pkgPath
			stage7Actions = append(stage7Actions, Action{
				ID:       "llvm:" + pkgPath,
				Stage:    "codegen",
				Priority: PriorityCodegen,
				EstBytes: max(int64(lir.ShardWeight(cgu))*4096, 1<<20),
				Run: func(sCtx context.Context) error {
					if err := sCtx.Err(); err != nil {
						return err
					}
					ref, err := d.objFlight.Do(preKey, func() (ArtifactRef, error) {
						if ref, hit, gerr := diskCache.Get(preKey); gerr == nil && hit {
							cacheHitCnt.Add(1)
							return ref, nil
						}
						if ref, hit, gerr := diskCache.Get(cguKey); gerr == nil && hit {
							if raw, rerr := os.ReadFile(ref.Path); rerr == nil {
								_, _ = diskCache.PutBytes(preKey, raw)
							}
							cacheHitCnt.Add(1)
							return ref, nil
						}
						llvmStart := time.Now()
						out, cerr := d.backend.CompileCGU(cgu, backendOpts)
						if cerr != nil {
							return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm %s: %w", pkgPath, cerr)
						}
						payload, perr := selectBackendArtifact(out, backendOpts)
						if perr != nil {
							return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm %s: %w", pkgPath, perr)
						}
						llvmEnd := time.Now()
						llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
						trace.recordSpan("llvm:"+pkgPath, "stage7", tid, llvmStart, llvmEnd, map[string]any{
							"pkg":   pkgPath,
							"bytes": len(payload),
						})
						ref, serr := diskCache.PutBytes(preKey, payload)
						if serr != nil {
							return ArtifactRef{}, fmt.Errorf("dag: cache L3 artifact %s: %w", pkgPath, serr)
						}
						_, _ = diskCache.PutBytes(cguKey, payload)
						rebuiltCnt.Add(1)
						return ref, nil
					})
					if err != nil {
						return err
					}
					pl.goShardRefs[0] = ref
					return nil
				},
			})
		} else if len(pl.goShards) > 1 {
			for si, sc := range pl.goShards {
				shardIdx := si
				shardCGU := sc
				shardKey := pl.goShardKeys[si]
				pkgPath := pl.pkgPath
				stage7Actions = append(stage7Actions, Action{
					ID:       fmt.Sprintf("llvm-shard:%s:%d:%s", pkgPath, si, sc.ID),
					Stage:    "codegen",
					Priority: PriorityCodegen,
					EstBytes: max(int64(lir.ShardWeight(sc))*4096, 1<<20),
					Run: func(sCtx context.Context) error {
						if err := sCtx.Err(); err != nil {
							return err
						}
						if ref, hit, gerr := diskCache.Get(shardKey); gerr == nil && hit {
							cacheHitCnt.Add(1)
							pl.goShardRefs[shardIdx] = ref
							return nil
						}
						ref, err := d.objFlight.Do(shardKey, func() (ArtifactRef, error) {
							if ref, hit, gerr := diskCache.Get(shardKey); gerr == nil && hit {
								cacheHitCnt.Add(1)
								return ref, nil
							}
							llvmStart := time.Now()
							out, cerr := d.backend.CompileCGU(shardCGU, backendOpts)
							if cerr != nil {
								return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm shard %s: %w", shardCGU.ID, cerr)
							}
							payload, perr := selectBackendArtifact(out, backendOpts)
							if perr != nil {
								return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm shard %s: %w", shardCGU.ID, perr)
							}
							llvmEnd := time.Now()
							llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
							trace.recordSpan("llvm:"+shardCGU.ID, "stage7", tid, llvmStart, llvmEnd, map[string]any{
								"pkg":   pkgPath,
								"shard": shardCGU.ID,
								"bytes": len(payload),
							})
							ref, serr := diskCache.PutBytes(shardKey, payload)
							if serr != nil {
								return ArtifactRef{}, fmt.Errorf("dag: cache L3 shard %s: %w", shardCGU.ID, serr)
							}
							rebuiltCnt.Add(1)
							return ref, nil
						})
						if err != nil {
							return err
						}
						pl.goShardRefs[shardIdx] = ref
						return nil
					},
				})
			}
		}

		if !pl.asmHit && len(pl.asmFiles) > 0 {
			for ai, af := range pl.asmFiles {
				asmIdx := ai
				asmFile := af
				asmKey := pl.asmKeys[ai]
				pkgPath := pl.pkgPath
				stage7Actions = append(stage7Actions, Action{
					ID:       fmt.Sprintf("llvm-asm:%s:%d:%s", pkgPath, ai, af.Name),
					Stage:    "codegen",
					Priority: PriorityCodegen,
					EstBytes: max(int64(len(af.IR))*4, 1<<20),
					Run: func(sCtx context.Context) error {
						if err := sCtx.Err(); err != nil {
							return err
						}
						if ref, hit, gerr := diskCache.Get(asmKey); gerr == nil && hit {
							cacheHitCnt.Add(1)
							pl.asmRefs[asmIdx] = ref
							return nil
						}
						ref, err := d.objFlight.Do(asmKey, func() (ArtifactRef, error) {
							if ref, hit, gerr := diskCache.Get(asmKey); gerr == nil && hit {
								cacheHitCnt.Add(1)
								return ref, nil
							}
							llvmStart := time.Now()
							out, cerr := irCompiler.CompileIR(asmFile.IR, backendOpts)
							if cerr != nil {
								return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm plan9asm %s (%s): %w", pkgPath, asmFile.Name, cerr)
							}
							payload, perr := selectBackendArtifact(out, backendOpts)
							if perr != nil {
								return ArtifactRef{}, fmt.Errorf("dag: stage 7 llvm plan9asm %s (%s): %w", pkgPath, asmFile.Name, perr)
							}
							llvmEnd := time.Now()
							llvmNS.Add(llvmEnd.Sub(llvmStart).Nanoseconds())
							trace.recordSpan("llvm:plan9asm:"+pkgPath+":"+asmFile.Name, "stage7", tid, llvmStart, llvmEnd, map[string]any{
								"pkg":   pkgPath,
								"file":  asmFile.Name,
								"bytes": len(payload),
							})
							ref, serr := diskCache.PutBytes(asmKey, payload)
							if serr != nil {
								return ArtifactRef{}, fmt.Errorf("dag: cache L3 asm artifact %s (%s): %w", pkgPath, asmFile.Name, serr)
							}
							rebuiltCnt.Add(1)
							return ref, nil
						})
						if err != nil {
							return err
						}
						pl.asmRefs[asmIdx] = ref
						return nil
					},
				})
			}
		}
	}

	if len(stage7Actions) > 0 {
		if _, err := sched.Run(ctx, stage7Actions); err != nil {
			return nil, err
		}
	}

	pkgRefs := make(map[string][]ArtifactRef, len(plans))
	for i := range plans {
		pl := &plans[i]
		l2 := prep.l2ByPkg[pl.pkgPath]

		var objs []ArtifactRef
		if len(pl.goReady) > 0 {
			objs = append(objs, pl.goReady...)
		} else if len(pl.goShardRefs) > 0 {
			if len(pl.goShards) > 1 {
				storeKeyManifest(diskCache, pl.manifestKey, pl.goShardKeys)
			}
			objs = append(objs, pl.goShardRefs...)
		}

		if l2.hasAsm {
			if pl.asmHit {
				objs = append(objs, pl.asmReady...)
			} else {
				storeKeyManifest(diskCache, pl.asmManifestKey, pl.asmKeys)
				objs = append(objs, pl.asmRefs...)
			}
		}
		pkgRefs[pl.pkgPath] = objs
	}

	metrics.CGUsRebuilt = int(rebuiltCnt.Load())
	metrics.CGUsCacheHit = int(cacheHitCnt.Load())
	metrics.StageDurations.MidEnd = time.Duration(midEndNS.Load())
	metrics.StageDurations.Lower = time.Duration(lowerNS.Load())
	metrics.StageDurations.Plan9Asm = time.Duration(plan9AsmNS.Load())
	metrics.StageDurations.LLVM = time.Duration(llvmNS.Load())
	return pkgRefs, nil
}

func parseGCProfile(explicit string, spec *target.Spec) (gc.Profile, string, error) {
	name := strings.ToLower(strings.TrimSpace(explicit))
	if name == "" && spec != nil {
		name = strings.ToLower(strings.TrimSpace(spec.GC))
	}
	switch name {
	case "", "precise":
		return gc.ProfilePrecise, "precise", nil
	case "linear":
		return gc.ProfileLinear, "linear", nil
	case "tiny":
		return gc.ProfileTiny, "tiny", nil
	case "nogc":
		return gc.ProfileNoGC, "nogc", nil
	case "bdwgc":
		return gc.ProfileBDWGC, "bdwgc", nil
	case "arena":
		return gc.ProfileArena, "arena", nil
	default:
		return gc.ProfilePrecise, "", fmt.Errorf("dag: unsupported GC profile %q", name)
	}
}

func makeLowerOptions(
	spec *target.Spec,
	goVersion string,
	gcProf gc.Profile,
	debugInfo bool,
	overrides map[string]string,
) lower.Options {
	return lower.Options{
		Target:          spec,
		GoVersion:       goVersion,
		GCCaps:          gcProf.Caps(),
		DebugInfo:       debugInfo,
		StringOverrides: overrides,
	}
}

func parseCoroMode(explicit string, spec *target.Spec) (coro.Mode, error) {
	m := strings.ToLower(strings.TrimSpace(explicit))
	if m == "" && spec != nil {
		m = strings.ToLower(strings.TrimSpace(spec.Scheduler))
	}
	switch m {
	case "", "stackless":
		return coro.ModeStackless, nil
	case "stackful":
		return coro.ModeStackful, nil
	case "pthread":
		return coro.ModePthread, nil
	default:
		return coro.ModeStackless, fmt.Errorf("dag: unsupported coro mode %q", m)
	}
}

func parseLTOMode(lto string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(lto)) {
	case "", "off":
		return false, nil
	case "thin", "full":
		return true, nil
	default:
		return false, fmt.Errorf("dag: unsupported LTO mode %q (expected off|thin|full)", lto)
	}
}

func makeBackendOptions(spec *target.Spec, cfg build.Config, ltoEnabled, emitIR, emitArtifact bool) backend.Options {
	return backend.Options{
		Target:      spec,
		OptLevel:    toBackendOptLevel(cfg.OptLevel),
		EmitIR:      emitIR,
		EmitObject:  emitArtifact && !ltoEnabled,
		EmitBitcode: emitArtifact && ltoEnabled,
		DebugInfo:   cfg.DebugInfo,
		Race:        cfg.Race,
		ASan:        cfg.ASan,
		LLVMPGO:     cfg.LLVMPGO,
	}
}

func (d *Driver) makeBodyReader(
	ctx context.Context,
	cfg build.Config,
	prep *preparedBuild,
	diskCache *DiskCache,
) func(sym string) (goir.Func, bool) {
	pkgPaths := make([]string, 0, len(prep.l2ByPkg))
	for p := range prep.l2ByPkg {
		pkgPaths = append(pkgPaths, p)
	}
	slices.SortFunc(pkgPaths, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return func(sym string) (goir.Func, bool) {
		for _, p := range pkgPaths {
			if strings.HasPrefix(sym, p+".") ||
				strings.HasPrefix(sym, "(*"+p+".") ||
				strings.HasPrefix(sym, "("+p+".") {
				gpkg, err := d.materializeGoIR(ctx, cfg, prep, p, diskCache)
				if err != nil || gpkg == nil {
					return goir.Func{}, false
				}
				if fn := gpkg.Func(sym); fn.Valid() && fn.IsDefined() {
					return fn, true
				}
				return goir.Func{}, false
			}
		}
		return goir.Func{}, false
	}
}

func readAsmSources(node *packages.GraphNode, overlay map[string][]byte) ([]plan9asm.SourceFile, error) {
	if node == nil || len(node.AsmFiles) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(node.AsmFiles)
	slices.Sort(sorted)
	srcs := make([]plan9asm.SourceFile, 0, len(sorted))
	for _, af := range sorted {
		data, err := readSourceBytes(af, node, overlay)
		if err != nil {
			return nil, fmt.Errorf("dag: read asm %s: %w", af, err)
		}
		srcs = append(srcs, plan9asm.SourceFile{
			Name: filepath.Base(af),
			Data: data,
		})
	}
	return srcs, nil
}

func readAsmHeaders(node *packages.GraphNode, overlay map[string][]byte) map[string]string {
	if node == nil || len(node.HeaderFiles) == 0 {
		return nil
	}
	headers := make(map[string]string, len(node.HeaderFiles))
	for _, hf := range node.HeaderFiles {
		if data, err := readSourceBytes(hf, node, overlay); err == nil {
			headers[filepath.Base(hf)] = string(data)
		}
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}
