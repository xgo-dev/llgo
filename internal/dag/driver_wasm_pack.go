package dag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/internal/wasmpack"
	"github.com/xgo-dev/llgo/target"
)

func wasmDebugSidecarKey(linkKey [32]byte) [32]byte {
	return deriveDiskKey("llgo-link-wasm-debug-v1", linkKey)
}

func wasmCompanionModuleKey(linkKey [32]byte) [32]byte {
	return deriveDiskKey("llgo-link-wasm-mod-v1", linkKey)
}

func deriveWasmLinkArtifactConfig(
	baseDigest [32]byte,
	debugArt build.DebugArtifactMode,
	effDbg bool,
	strip bool,
) [32]byte {
	if debugArt == build.DebugArtifactDefault && !effDbg && !strip {
		return baseDigest
	}
	h := sha256.New()
	writeLenStr(h, "llgo-link-wasm-art-v1")
	h.Write(baseDigest[:])
	h.Write([]byte{
		byte(debugArt),
		boolByte(effDbg),
		boolByte(strip),
	})
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func wasmModuleOutputPath(outPath string) string {
	switch ext := strings.ToLower(filepath.Ext(outPath)); ext {
	case ".mjs", ".js", ".html":
		return outPath[:len(outPath)-len(ext)] + ".wasm"
	default:
		return outPath
	}
}

func wasmDebugSidecarPath(wasmPath string) string {
	return filepath.Join(filepath.Dir(wasmPath), wasmpack.DefaultDebugWasmName(wasmPath))
}

func writeWasmSidecarAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".llgo-wasm-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode.Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func linkAndFinalizeWasmArtifact(
	ctx context.Context,
	diskCache *DiskCache,
	statIndex *StatIndex,
	spec *target.Spec,
	cfg build.Config,
	linkCfg linker.Config,
	linkPlan *linker.Plan,
	linkKey [32]byte,
	linkCacheable bool,
) (relinked bool, artifactSize int64, err error) {
	outPath := linkCfg.Output
	wasmPath := wasmModuleOutputPath(outPath)
	isExternalPCLN := cfg.PCLNMode == build.PCLNExternal
	isExternalDebug := cfg.DebugArtifact == build.DebugArtifactExternal
	pclnPath := externalSidecarPath(spec, outPath)
	pclnJSPath := pclnPath + ".js"
	debugPath := wasmDebugSidecarPath(wasmPath)
	ldSpec, _ := build.ParseLDFlags(cfg.LDFlags)
	effDbg := effectiveBuildDebugInfo(spec, cfg, ldSpec, false)

	if isExternalPCLN && linkCfg.LTOMode != linker.LTOOff {
		return false, 0, fmt.Errorf("dag: external PCLN metadata is not supported with -lto=%s", linkCfg.LTOMode)
	}

	// L4 cache hit check.
	if linkCacheable && diskCache != nil {
		if outRef, hit, gerr := diskCache.Get(linkKey); gerr == nil && hit {
			var (
				wasmRef  ArtifactRef
				pclnRef  ArtifactRef
				debugRef ArtifactRef
			)
			allOK := true
			if wasmPath != outPath {
				var wHit bool
				wasmRef, wHit, _ = diskCache.Get(wasmCompanionModuleKey(linkKey))
				allOK = allOK && wHit
			}
			if isExternalPCLN {
				var pHit bool
				pclnRef, pHit, _ = diskCache.Get(pclnLinkSidecarKey(linkKey))
				allOK = allOK && pHit
			}
			if isExternalDebug {
				var dHit bool
				debugRef, dHit, _ = diskCache.Get(wasmDebugSidecarKey(linkKey))
				allOK = allOK && dHit
			}
			if allOK {
				if !fileMatchesDigestWithStat(statIndex, outPath, outRef.Digest, outRef.Size) {
					if err := PublishFromFile(outPath, outRef.Path, 0o644); err != nil {
						return false, 0, fmt.Errorf("dag: restore cached link artifact %q: %w", outPath, err)
					}
					statIndex.Invalidate(outPath)
				}
				if wasmPath != outPath && !fileMatchesDigestWithStat(statIndex, wasmPath, wasmRef.Digest, wasmRef.Size) {
					if err := PublishFromFile(wasmPath, wasmRef.Path, 0o644); err != nil {
						return false, 0, fmt.Errorf("dag: restore cached wasm module %q: %w", wasmPath, err)
					}
					statIndex.Invalidate(wasmPath)
				}
				if isExternalDebug {
					if !fileMatchesDigestWithStat(statIndex, debugPath, debugRef.Digest, debugRef.Size) {
						if err := PublishFromFile(debugPath, debugRef.Path, 0o644); err != nil {
							return false, 0, fmt.Errorf("dag: restore cached debug wasm %q: %w", debugPath, err)
						}
						statIndex.Invalidate(debugPath)
					}
				} else {
					_ = os.Remove(debugPath)
				}
				if isExternalPCLN {
					if !fileMatchesDigestWithStat(statIndex, pclnPath, pclnRef.Digest, pclnRef.Size) {
						if err := PublishFromFile(pclnPath, pclnRef.Path, 0o644); err != nil {
							return false, 0, fmt.Errorf("dag: restore cached wasm pclntab %q: %w", pclnPath, err)
						}
						statIndex.Invalidate(pclnPath)
					}
					js := wasmpack.RenderPclntabJSLoader(url.PathEscape(filepath.Base(pclnPath)), cfg.PCLNLoad.String())
					if err := writeWasmSidecarAtomic(pclnJSPath, []byte(js), 0o644); err != nil {
						return false, 0, fmt.Errorf("dag: write wasm pclntab loader %q: %w", pclnJSPath, err)
					}
				} else {
					_ = os.Remove(pclnPath)
					_ = os.Remove(pclnJSPath)
				}
				return false, outRef.Size, nil
			}
		}
	}

	if linkCfg.LTOMode != linker.LTOOff {
		runtime.GC()
	}

	linkRes, lerr := linker.LinkWithPlan(ctx, linkCfg, linkPlan)
	if lerr != nil {
		return false, 0, lerr
	}
	statIndex.Invalidate(outPath)
	if wasmPath != outPath {
		statIndex.Invalidate(wasmPath)
	}

	var (
		pclnData  []byte
		debugData []byte
	)
	if cfg.Mode != build.ModeCArchive {
		if _, statErr := os.Stat(wasmPath); statErr == nil {
			pclnData, debugData, err = finalizeWasmBinaryOnDisk(
				wasmPath, debugPath, pclnPath, pclnJSPath,
				cfg, effDbg, ldSpec.Strip,
			)
			if err != nil {
				return false, 0, err
			}
		} else if isExternalPCLN || isExternalDebug {
			return false, 0, fmt.Errorf("dag: expected WebAssembly module %q: %w", wasmPath, statErr)
		}
	}

	outSize := linkRes.OutputSize
	if st, serr := os.Stat(outPath); serr == nil {
		outSize = st.Size()
	}

	if linkCacheable && diskCache != nil {
		if isExternalPCLN && len(pclnData) > 0 {
			_, _ = diskCache.PutBytes(pclnLinkSidecarKey(linkKey), pclnData)
		}
		if isExternalDebug && len(debugData) > 0 {
			_, _ = diskCache.PutBytes(wasmDebugSidecarKey(linkKey), debugData)
		}
		if wasmPath != outPath {
			if wf, oerr := os.Open(wasmPath); oerr == nil {
				_, _ = diskCache.Put(wasmCompanionModuleKey(linkKey), wf)
				_ = wf.Close()
			}
		}
		if f, oerr := os.Open(outPath); oerr == nil {
			_, _ = diskCache.Put(linkKey, f)
			_ = f.Close()
		}
	}
	return true, outSize, nil
}

func finalizeWasmBinaryOnDisk(
	wasmPath, debugPath, pclnPath, pclnJSPath string,
	cfg build.Config,
	effDbg, strip bool,
) (pclnData, debugMod []byte, err error) {
	isExternalPCLN := cfg.PCLNMode == build.PCLNExternal
	isExternalDebug := cfg.DebugArtifact == build.DebugArtifactExternal
	isStripDebugNone := cfg.DebugArtifact == build.DebugArtifactNone

	if !isExternalPCLN && !isExternalDebug && !isStripDebugNone {
		_ = os.Remove(debugPath)
		_ = os.Remove(pclnPath)
		_ = os.Remove(pclnJSPath)
		return nil, nil, nil
	}

	raw, err := os.ReadFile(wasmPath)
	if err != nil {
		return nil, nil, fmt.Errorf("dag: read linked wasm %q: %w", wasmPath, err)
	}

	var sidecar *wasmpack.PclntabSidecar
	if isExternalPCLN {
		sidecar, err = wasmpack.BuildPclntabSidecar(raw, cfg.PCLNLoad.String())
		if err != nil {
			return nil, nil, fmt.Errorf("dag: build external wasm pclntab for %q: %w", wasmPath, err)
		}
	}

	deployed := raw
	switch {
	case isExternalDebug:
		deployed, debugMod, err = wasmpack.ExternalizeDWARF(deployed, url.PathEscape(filepath.Base(debugPath)))
		if err != nil {
			return nil, nil, fmt.Errorf("dag: externalize wasm DWARF for %q: %w", wasmPath, err)
		}
	case isStripDebugNone || (isExternalPCLN && !effDbg):
		if strip {
			deployed, err = wasmpack.StripMetadata(deployed, false)
		} else {
			deployed, err = wasmpack.StripDWARF(deployed)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("dag: strip wasm DWARF for %q: %w", wasmPath, err)
		}
	case isExternalPCLN && strip && effDbg:
		deployed, err = wasmpack.RemoveCustomSections(deployed, "name")
		if err != nil {
			return nil, nil, fmt.Errorf("dag: strip wasm name section for %q: %w", wasmPath, err)
		}
	}

	if !bytes.Equal(deployed, raw) {
		mode := os.FileMode(0o644)
		if st, serr := os.Stat(wasmPath); serr == nil {
			mode = st.Mode()
		}
		if err := writeWasmSidecarAtomic(wasmPath, deployed, mode); err != nil {
			return nil, nil, fmt.Errorf("dag: write finalized wasm %q: %w", wasmPath, err)
		}
	}

	if isExternalDebug {
		if err := writeWasmSidecarAtomic(debugPath, debugMod, 0o644); err != nil {
			return nil, nil, fmt.Errorf("dag: write external debug wasm %q: %w", debugPath, err)
		}
	} else {
		_ = os.Remove(debugPath)
	}

	if isExternalPCLN {
		sidecar.SetFingerprint(deployed)
		pclnData, err = sidecar.Encode()
		if err != nil {
			return nil, nil, fmt.Errorf("dag: encode external wasm pclntab for %q: %w", wasmPath, err)
		}
		if err := objpcln.WriteExternalPCLN(pclnPath, pclnData); err != nil {
			return nil, nil, fmt.Errorf("dag: write external wasm pclntab %q: %w", pclnPath, err)
		}
		js := wasmpack.RenderPclntabJSLoader(url.PathEscape(filepath.Base(pclnPath)), cfg.PCLNLoad.String())
		if err := writeWasmSidecarAtomic(pclnJSPath, []byte(js), 0o644); err != nil {
			return nil, nil, fmt.Errorf("dag: write external wasm pclntab loader %q: %w", pclnJSPath, err)
		}
	} else {
		_ = os.Remove(pclnPath)
		_ = os.Remove(pclnJSPath)
	}

	return pclnData, debugMod, nil
}
