package dag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func needsPerCGUPCLNUnits(opts backend.Options) bool {
	return opts.PCLNMode == backend.PCLNExternal && opts.EmitObject && (opts.Target == nil || !opts.Target.IsWasm())
}

func pclnUnitKey(objKey [32]byte) [32]byte {
	return deriveDiskKey("llgo-pcln-unit-v1", objKey)
}

func pclnLinkSidecarKey(linkKey [32]byte) [32]byte {
	return deriveDiskKey("llgo-link-pclntab-v1", linkKey)
}

func getCachedObjectRef(dc *DiskCache, objKey [32]byte, needPCLN bool) (ArtifactRef, bool) {
	if dc == nil {
		return ArtifactRef{}, false
	}
	ref, hit, err := dc.Get(objKey)
	if err != nil || !hit {
		return ArtifactRef{}, false
	}
	if needPCLN {
		pRef, pHit, pErr := dc.Get(pclnUnitKey(objKey))
		if pErr != nil || !pHit {
			return ArtifactRef{}, false
		}
		ref.PCLNPath = pRef.Path
		ref.PCLNDigest = pRef.Digest
	}
	return ref, true
}

func putCachedObjectRef(dc *DiskCache, objKey [32]byte, payload, pclnUnit []byte, needPCLN bool) (ArtifactRef, error) {
	var pRef ArtifactRef
	if needPCLN {
		var perr error
		pRef, perr = dc.PutBytes(pclnUnitKey(objKey), pclnUnit)
		if perr != nil {
			return ArtifactRef{}, perr
		}
	}
	ref, err := dc.PutBytes(objKey, payload)
	if err != nil {
		return ArtifactRef{}, err
	}
	if needPCLN {
		ref.PCLNPath = pRef.Path
		ref.PCLNDigest = pRef.Digest
	}
	return ref, nil
}

// copyCachedObjectAlias aliases a cached object (and its companion PCLN unit
// when needPCLN is true) under preKey without re-reading or rewriting payload
// blobs. Any missing or unreadable payload aborts before writing action entries
// so a missing PCLN unit can never poison preKey with an empty unit.
func copyCachedObjectAlias(dc *DiskCache, preKey [32]byte, ref ArtifactRef, needPCLN bool) bool {
	if dc == nil || ref.Path == "" {
		return false
	}
	if !needPCLN {
		_, err := dc.Alias(preKey, ref)
		return err == nil
	}
	if ref.PCLNPath == "" {
		return false
	}
	objInfo, err := os.Lstat(ref.Path)
	if err != nil || !objInfo.Mode().IsRegular() || objInfo.Size() != ref.Size {
		return false
	}
	pInfo, err := os.Lstat(ref.PCLNPath)
	if err != nil || !pInfo.Mode().IsRegular() {
		return false
	}
	if _, err := dc.Alias(pclnUnitKey(preKey), ArtifactRef{
		Path:   ref.PCLNPath,
		Digest: ref.PCLNDigest,
		Size:   pInfo.Size(),
	}); err != nil {
		return false
	}
	_, err = dc.Alias(preKey, ref)
	return err == nil
}

// ensureLinuxExternalBuildIDFlag guarantees Linux executables built with
// -pclntab=external carry a deterministic NT_GNU_BUILD_ID note so runtime
// pairing can verify the binary in O(1) I/O instead of hashing the full file,
// while honoring any explicit --build-id flag set by the target or user.
func ensureLinuxExternalBuildIDFlag(spec *target.Spec, mode build.PCLNMode, flags []string) []string {
	if spec == nil || !spec.IsLinux() || mode != build.PCLNExternal {
		return flags
	}
	hasBuildID := func(list []string) bool {
		for _, f := range list {
			if strings.Contains(f, "--build-id") {
				return true
			}
		}
		return false
	}
	if hasBuildID(spec.LDFlags) || hasBuildID(flags) {
		return flags
	}
	return append(flags, "-Wl,--build-id=sha1")
}

func derivePCLNLinkConfig(baseDigest [32]byte, mode build.PCLNMode, load build.PCLNLoadPolicy) [32]byte {
	if mode == build.PCLNEmbedded && load == build.PCLNLoadLazy {
		return baseDigest
	}
	h := sha256.New()
	writeLenStr(h, "llgo-link-pcln-cfg-v1")
	h.Write(baseDigest[:])
	h.Write([]byte{byte(mode)})
	writeLenStr(h, string(load))
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func externalSidecarPath(spec *target.Spec, outPath string) string {
	if spec != nil && spec.IsWasm() {
		return wasmModuleOutputPath(outPath) + ".pclntab"
	}
	return outPath + ".pclntab"
}

func collectExternalPCLNDigests(refs []ArtifactRef) [][32]byte {
	digests := make([][32]byte, 0, len(refs))
	for _, ref := range refs {
		if ref.PCLNPath == "" {
			continue
		}
		digests = append(digests, ref.PCLNDigest)
	}
	return digests
}

func readExternalPCLNUnits(refs []ArtifactRef) ([][]byte, error) {
	units := make([][]byte, 0, len(refs))
	for _, ref := range refs {
		if ref.PCLNPath == "" {
			continue
		}
		raw, err := os.ReadFile(ref.PCLNPath)
		if err != nil {
			return nil, fmt.Errorf("dag: read cached PCLN unit %s: %w", ref.PCLNPath, err)
		}
		units = append(units, raw)
	}
	return units, nil
}

func linkAndFinalizeArtifact(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	cfg build.Config,
	nativeTC *toolchain.NativeToolchain,
	linkCfg linker.Config,
	linkPlan *linker.Plan,
	linkKey [32]byte,
	linkCacheable bool,
	pclnRefs []ArtifactRef,
) (relinked bool, artifactSize int64, err error) {
	return linkAndFinalizeArtifactWithStat(ctx, diskCache, nil, nil, spec, cfg, nativeTC, linkCfg, linkPlan, linkKey, linkCacheable, pclnRefs)
}

func linkAndFinalizeArtifactWithStat(
	ctx context.Context,
	diskCache *DiskCache,
	statIndex *StatIndex,
	diskWriter *asyncDiskWriter,
	spec *target.Spec,
	cfg build.Config,
	nativeTC *toolchain.NativeToolchain,
	linkCfg linker.Config,
	linkPlan *linker.Plan,
	linkKey [32]byte,
	linkCacheable bool,
	pclnRefs []ArtifactRef,
) (relinked bool, artifactSize int64, err error) {
	if spec != nil && spec.IsWasm() {
		return linkAndFinalizeWasmArtifact(ctx, diskCache, statIndex, spec, cfg, linkCfg, linkPlan, linkKey, linkCacheable)
	}
	outPath := linkCfg.Output
	sidecarPath := externalSidecarPath(spec, outPath)
	isExternal := cfg.PCLNMode == build.PCLNExternal
	if isExternal && linkCfg.LTOMode != linker.LTOOff {
		return false, 0, fmt.Errorf("dag: external PCLN metadata is not supported with -lto=%s", linkCfg.LTOMode)
	}

	// L4 cache hit check.
	if linkCacheable {
		if ref, hit, gerr := diskCache.Get(linkKey); gerr == nil && hit {
			sideOK := true
			var sideRef ArtifactRef
			if isExternal {
				var sErr error
				sideRef, sideOK, sErr = diskCache.Get(pclnLinkSidecarKey(linkKey))
				if sErr != nil {
					sideOK = false
				}
			}
			if sideOK {
				if !fileMatchesDigestWithStat(statIndex, outPath, ref.Digest, ref.Size) {
					if err := PublishFromFile(outPath, ref.Path, 0o755); err != nil {
						return false, 0, fmt.Errorf("dag: restore cached link artifact %q: %w", outPath, err)
					}
					statIndex.Invalidate(outPath)
				}
				if isExternal {
					if !fileMatchesDigestWithStat(statIndex, sidecarPath, sideRef.Digest, sideRef.Size) {
						if err := PublishFromFile(sidecarPath, sideRef.Path, 0o644); err != nil {
							return false, 0, fmt.Errorf("dag: restore cached sidecar %q: %w", sidecarPath, err)
						}
						statIndex.Invalidate(sidecarPath)
					}
				} else {
					_ = os.Remove(sidecarPath)
				}
				return false, ref.Size, nil
			}
		}
	}

	if linkCfg.LTOMode != linker.LTOOff {
		runtime.GC()
	}

	if !isExternal {
		linkRes, lerr := linker.LinkWithPlan(ctx, linkCfg, linkPlan)
		if lerr != nil {
			return false, 0, lerr
		}
		statIndex.Invalidate(outPath)
		_ = os.Remove(sidecarPath)
		if linkCacheable && diskCache != nil {
			digest := linkRes.OutputDigest
			size := linkRes.OutputSize
			diskWriter.Go(func() {
				_, _ = diskCache.PutFileWithDigest(linkKey, digest, outPath, size)
			})
		}
		return true, linkRes.OutputSize, nil
	}

	pclnUnits, uerr := readExternalPCLNUnits(pclnRefs)
	if uerr != nil {
		return false, 0, uerr
	}

	linkedSyms, outSize, lerr := linkForExternalPCLN(ctx, spec, nativeTC, linkCfg, linkPlan)
	if lerr != nil {
		return false, 0, lerr
	}
	statIndex.Invalidate(outPath)

	ptrSize := int(spec.PtrSize())
	if ptrSize != 2 && ptrSize != 4 && ptrSize != 8 {
		ptrSize = 8
	}
	sidecarData, serr := objpcln.BuildExternalPCLN(outPath, linkedSyms, pclnUnits, objpcln.ExternalOptions{
		GOOS:    spec.GOOS,
		GOARCH:  spec.GOARCH,
		PtrSize: ptrSize,
	})
	if serr != nil {
		return false, 0, fmt.Errorf("dag: build external pclntab for %q: %w", outPath, serr)
	}
	if err := objpcln.WriteExternalPCLN(sidecarPath, sidecarData); err != nil {
		return false, 0, fmt.Errorf("dag: write external pclntab %q: %w", sidecarPath, err)
	}
	statIndex.Invalidate(sidecarPath)
	if linkCacheable {
		_, _ = diskCache.PutBytes(pclnLinkSidecarKey(linkKey), sidecarData)
		if f, oerr := os.Open(outPath); oerr == nil {
			_, _ = diskCache.Put(linkKey, f)
			_ = f.Close()
		}
	}
	return true, outSize, nil
}

func linkForExternalPCLN(
	ctx context.Context,
	spec *target.Spec,
	nativeTC *toolchain.NativeToolchain,
	linkCfg linker.Config,
	linkPlan *linker.Plan,
) (map[string]objpcln.LinkedSymbol, int64, error) {
	outPath := linkCfg.Output
	switch {
	case spec.IsDarwin():
		if linkCfg.Strip {
			tmpDir, err := os.MkdirTemp("", "llgo-pcln-map-*")
			if err != nil {
				return nil, 0, fmt.Errorf("dag: create map temp dir: %w", err)
			}
			defer os.RemoveAll(tmpDir)
			mapCfg := linkCfg
			mapCfg.MapFile = filepath.Join(tmpDir, "link.map")
			linkRes, err := linker.Link(ctx, mapCfg)
			if err != nil {
				return nil, 0, err
			}
			syms, err := objpcln.ReadLinkedSymbolsFromDarwinMap(mapCfg.MapFile)
			if err != nil {
				return nil, 0, err
			}
			return syms, linkRes.OutputSize, nil
		}
		linkRes, err := linker.LinkWithPlan(ctx, linkCfg, linkPlan)
		if err != nil {
			return nil, 0, err
		}
		syms, err := objpcln.ReadLinkedSymbolsFromMachO(outPath)
		if err != nil {
			return nil, 0, err
		}
		return syms, linkRes.OutputSize, nil

	case spec.IsLinux():
		if linkCfg.Strip && !linkCfg.PreserveDebug {
			outDir := filepath.Dir(outPath)
			if err := os.MkdirAll(outDir, 0o755); err != nil {
				return nil, 0, fmt.Errorf("dag: create output dir %s: %w", outDir, err)
			}
			tmpDir, err := os.MkdirTemp(outDir, ".llgo-extstrip-*")
			if err != nil {
				return nil, 0, fmt.Errorf("dag: create strip staging dir: %w", err)
			}
			defer os.RemoveAll(tmpDir)
			stageOut := filepath.Join(tmpDir, filepath.Base(outPath))
			stageCfg := linkCfg
			stageCfg.Output = stageOut
			stageCfg.Strip = false
			if _, err := linker.Link(ctx, stageCfg); err != nil {
				return nil, 0, err
			}
			syms, err := objpcln.ReadLinkedSymbolsFromELF(stageOut)
			if err != nil {
				return nil, 0, err
			}
			if err := stripELFAll(ctx, nativeTC, stageOut); err != nil {
				return nil, 0, err
			}
			st, err := os.Stat(stageOut)
			if err != nil {
				return nil, 0, err
			}
			if err := os.Rename(stageOut, outPath); err != nil {
				return nil, 0, fmt.Errorf("dag: publish stripped binary %s: %w", outPath, err)
			}
			return syms, st.Size(), nil
		}
		linkRes, err := linker.LinkWithPlan(ctx, linkCfg, linkPlan)
		if err != nil {
			return nil, 0, err
		}
		syms, err := objpcln.ReadLinkedSymbolsFromELF(outPath)
		if err != nil {
			return nil, 0, err
		}
		return syms, linkRes.OutputSize, nil

	default:
		return nil, 0, fmt.Errorf("dag: external PCLN metadata is not supported for target %s/%s", spec.GOOS, spec.GOARCH)
	}
}

func stripELFAll(ctx context.Context, tools *toolchain.NativeToolchain, path string) error {
	var cands []string
	if tools != nil {
		for _, hint := range []string{tools.Linker, tools.Clang} {
			if hint != "" && strings.ContainsAny(hint, `/\`) {
				cands = append(cands, filepath.Join(filepath.Dir(hint), "llvm-strip"))
			}
		}
	}
	cands = append(cands, "llvm-strip", "strip")
	for _, cand := range cands {
		exe, err := exec.LookPath(cand)
		if err != nil {
			continue
		}
		flag := "--strip-all"
		if filepath.Base(exe) == "strip" {
			flag = "-s"
		}
		cmd := exec.CommandContext(ctx, exe, flag, path)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("dag: %s %s %s failed: %w\n%s", exe, flag, path, err, strings.TrimSpace(out.String()))
		}
		return nil
	}
	return fmt.Errorf("dag: cannot strip ELF executable %s: neither llvm-strip nor strip found on PATH", path)
}

func fileMatchesDigestWithStat(statIndex *StatIndex, path string, wantDigest [32]byte, wantSize int64) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != wantSize {
		return false
	}
	if statIndex != nil {
		got, _, derr := statIndex.Digest(path)
		return derr == nil && got == wantDigest
	}
	return fileMatchesDigest(path, wantDigest, wantSize)
}

func fileMatchesDigest(path string, wantDigest [32]byte, wantSize int64) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != wantSize {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	var got [32]byte
	h.Sum(got[:0])
	return got == wantDigest
}
