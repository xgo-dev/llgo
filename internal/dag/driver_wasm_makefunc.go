package dag

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/lir"
)

func tryLoadCachedPkgObjs(
	prep *preparedBuild,
	diskCache *DiskCache,
	pPath string,
	needPCLN bool,
	pl *pkgCodegenPlan,
	counters *codegenCounters,
) bool {
	cachedSigs, hasSigs := loadCachedWasmSigsIfNeeded(prep, diskCache, pl.preObjKey)
	if !hasSigs {
		return false
	}
	if ref, hit := getCachedObjectRef(diskCache, pl.preObjKey, needPCLN); hit {
		counters.cacheHitCnt.Add(1)
		pl.goReady, pl.wasmCallSigs = []ArtifactRef{ref}, cachedSigs
		if pPath != "runtime" {
			pl.runtimeReq = cachedCGURuntimeReqMask(diskCache, pl.preObjKey)
			pl.needsRuntimeStartup = pl.runtimeReq&cguRTReqStartup != 0
		}
		return true
	}
	if refs, hit := loadKeyManifestRefsWithPCLN(diskCache, pl.manifestKey, false, needPCLN); hit {
		counters.cacheHitCnt.Add(int64(len(refs)))
		pl.goReady, pl.wasmCallSigs = refs, cachedSigs
		if pPath != "runtime" {
			pl.runtimeReq = cachedCGURuntimeReqMask(diskCache, pl.preObjKey)
			pl.needsRuntimeStartup = pl.runtimeReq&cguRTReqStartup != 0
		}
		return true
	}
	return false
}

func loadCachedWasmSigsIfNeeded(prep *preparedBuild, dc *DiskCache, preObjKey [32]byte) ([]string, bool) {
	if prep == nil || prep.spec == nil || !prep.spec.IsWasm() {
		return nil, true
	}
	return loadCachedWasmCallSigs(dc, preObjKey)
}

func recordWasmSigsIfNeeded(prep *preparedBuild, dc *DiskCache, cgu *lir.CGU, pl *pkgCodegenPlan) {
	if prep == nil || prep.spec == nil || !prep.spec.IsWasm() {
		return
	}
	pl.wasmCallSigs = compiler.CollectWasmCallSigs(cgu, prep.spec)
	saveCachedWasmCallSigs(dc, pl.preObjKey, pl.wasmCallSigs)
}

func wasmCallSigsCacheKey(preObjKey [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("llgo-wasm-call-sigs-v1\x00"))
	h.Write(preObjKey[:])
	return [32]byte(h.Sum(nil))
}

func loadCachedWasmCallSigs(dc *DiskCache, preObjKey [32]byte) ([]string, bool) {
	if dc == nil {
		return nil, false
	}
	ref, hit, err := dc.Get(wasmCallSigsCacheKey(preObjKey))
	if err != nil || !hit {
		return nil, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil {
		return nil, false
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return nil, true
	}
	return strings.Split(s, "\n"), true
}

func saveCachedWasmCallSigs(dc *DiskCache, preObjKey [32]byte, sigs []string) {
	if dc == nil {
		return
	}
	_, _ = dc.PutBytes(wasmCallSigsCacheKey(preObjKey), []byte(strings.Join(sigs, "\n")))
}

func (d *Driver) maybeAppendWasmMakeFuncObj(
	ctx context.Context,
	prep *preparedBuild,
	plans []pkgCodegenPlan,
	pkgRefs map[string][]ArtifactRef,
	diskCache *DiskCache,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
) error {
	if prep == nil || prep.spec == nil || !prep.spec.IsWasm() || len(prep.reachableOrder) == 0 {
		return nil
	}
	needsAdapters := prep.l2ByPkg["reflect"] != nil || (prep.facts != nil && prep.facts.UsesDynamicIfaceMethod())
	if !needsAdapters {
		return nil
	}
	sigSet := make(map[string]struct{})
	for i := range plans {
		for _, s := range plans[i].wasmCallSigs {
			sigSet[s] = struct{}{}
		}
	}
	allSigs := make([]string, 0, len(sigSet))
	for s := range sigSet {
		allSigs = append(allSigs, s)
	}
	slices.Sort(allSigs)

	cgu, err := compiler.BuildWasmMakeFuncCGU(prep.spec, allSigs)
	if err != nil {
		return fmt.Errorf("dag: build wasm makefunc CGU: %w", err)
	}
	key := ObjectKey(d.backend, cgu.Hash, [32]byte{}, baseCodegenCfg)
	var ref ArtifactRef
	if diskCache != nil {
		if cached, hit, gerr := diskCache.Get(key); gerr == nil && hit {
			ref = cached
		}
	}
	if ref.Path == "" {
		out, cerr := d.emitCGU(ctx, cgu, backendOpts)
		if cerr != nil {
			return fmt.Errorf("dag: compile wasm makefunc CGU: %w", cerr)
		}
		payload, perr := selectBackendArtifact(out, backendOpts)
		if perr != nil {
			return fmt.Errorf("dag: select wasm makefunc artifact: %w", perr)
		}
		if diskCache == nil {
			return fmt.Errorf("dag: wasm makefunc requires diskCache")
		}
		stored, serr := diskCache.PutBytes(key, payload)
		if serr != nil {
			return fmt.Errorf("dag: cache wasm makefunc artifact: %w", serr)
		}
		ref = stored
	}
	targetPkg := prep.entryPkgPath
	if _, ok := pkgRefs[targetPkg]; !ok {
		targetPkg = prep.reachableOrder[0]
	}
	pkgRefs[targetPkg] = append(pkgRefs[targetPkg], ref)
	return nil
}
