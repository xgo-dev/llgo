package dag

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func resolveTargetExtraFile(rel, workDir string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", fmt.Errorf("dag: empty target extra-file path")
	}
	if filepath.IsAbs(rel) {
		if _, err := os.Stat(rel); err != nil {
			return "", fmt.Errorf("dag: target extra-file %q: %w", rel, err)
		}
		return rel, nil
	}
	if workDir != "" {
		cand := filepath.Join(workDir, rel)
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
	}
	if root := target.ResolveLLGORoot(); root != "" {
		cand := filepath.Join(root, rel)
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
	}
	if _, err := os.Stat(rel); err == nil {
		return rel, nil
	}
	return "", fmt.Errorf("dag: target extra-file %q not found", rel)
}

func (d *Driver) appendTargetExtraObjects(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	cfg build.Config,
	debugInfo bool,
	inputs *[]linker.Input,
	inputDigests *[][32]byte,
) error {
	if spec == nil || !spec.IsBareMetal() || len(spec.ExtraFiles) == 0 || cfg.Mode != build.ModeExe {
		return nil
	}
	clangPath, err := d.resolveClangPath(native)
	if err != nil {
		return err
	}
	if diskCache == nil {
		diskCache = d.diskCache
	}
	for _, ef := range spec.ExtraFiles {
		srcPath, err := resolveTargetExtraFile(ef, cfg.Dir)
		if err != nil {
			return err
		}
		ext := filepath.Ext(srcPath)
		lowerExt := strings.ToLower(ext)
		if lowerExt != ".s" && lowerExt != ".c" && lowerExt != ".cc" && lowerExt != ".cpp" && lowerExt != ".cxx" {
			continue
		}
		srcData, err := os.ReadFile(srcPath)
		if err != nil {
			return fmt.Errorf("dag: read target extra-file %s: %w", srcPath, err)
		}
		isCXX := isClangCXXSource(srcPath)
		compilerPath := clangPath
		if isCXX {
			compilerPath = resolveClangXXFromConfig(d.clangPath, clangPath, native)
		}
		var zeroHdr [32]byte
		key := computeNativeUnitCacheKey(
			compilerPath, spec, native, "target.extra", filepath.Dir(srcPath), filepath.Base(srcPath),
			srcData, zeroHdr, nil, nil, isCXX, debugInfo, false,
		)
		ref, _, err := diskCache.GetOrBuildShared(key, func(workDir string, out io.Writer) error {
			localSrc := filepath.Join(workDir, filepath.Base(srcPath))
			if err := os.WriteFile(localSrc, srcData, 0o644); err != nil {
				return fmt.Errorf("dag: write target extra-file %s: %w", srcPath, err)
			}
			var extra []string
			if ext == ".s" {
				// Target board JSONs use lowercase .s for GNU/LLVM assembly
				// (e.g. targets/device/avr/atmega328p.s).
				extra = append(extra, "-x", "assembler")
			}
			if dir := filepath.Dir(srcPath); dir != "" {
				extra = append(extra, "-I", dir)
			}
			return compileNativeUnitToObject(ctx, compilerPath, spec, native, localSrc, extra, debugInfo, workDir, out)
		})
		if err != nil {
			return err
		}
		*inputs = append(*inputs, linker.Input{Path: ref.Path, Kind: linker.InputObject})
		*inputDigests = append(*inputDigests, ref.Digest)
	}
	return nil
}
