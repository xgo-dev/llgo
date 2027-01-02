package dag

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func extractLocalIncludes(srcData []byte) []string {
	var incs []string
	for _, rawLine := range strings.Split(string(srcData), "\n") {
		line := strings.TrimSpace(rawLine)
		var rest string
		switch {
		case strings.HasPrefix(line, "#"):
			after := strings.TrimSpace(line[1:])
			if !strings.HasPrefix(after, "include") {
				continue
			}
			after = after[len("include"):]
			if len(after) > 0 && after[0] != ' ' && after[0] != '\t' && after[0] != '"' {
				continue
			}
			rest = strings.TrimSpace(after)
		case strings.HasPrefix(line, ".include"):
			after := line[len(".include"):]
			if len(after) > 0 && after[0] != ' ' && after[0] != '\t' && after[0] != '"' {
				continue
			}
			rest = strings.TrimSpace(after)
		default:
			continue
		}
		if len(rest) >= 2 && rest[0] == '"' {
			if end := strings.IndexByte(rest[1:], '"'); end > 0 {
				incs = append(incs, rest[1:1+end])
			}
		}
	}
	return incs
}

// digestTargetExtraIncludes recursively hashes local #include "..." and
// .include "..." files referenced by a target extra-file (for example
// pico-boot-stage2.S including rp2040-boot-stage2.S) so edits to included
// files invalidate the DiskCache object entry.
func digestTargetExtraIncludes(srcPath string, srcData []byte, rootDir string) [32]byte {
	visited := make(map[string]bool)
	entries := make(map[string][32]byte)
	var walk func(curPath string, data []byte)
	walk = func(curPath string, data []byte) {
		curDir := filepath.Dir(curPath)
		for _, inc := range extractLocalIncludes(data) {
			var cand string
			if filepath.IsAbs(inc) {
				cand = inc
			} else {
				tryPaths := []string{filepath.Join(curDir, inc)}
				if rootDir != "" {
					tryPaths = append(tryPaths, filepath.Join(rootDir, inc))
				}
				for _, tp := range tryPaths {
					if _, err := os.Stat(tp); err == nil {
						cand = tp
						break
					}
				}
			}
			if cand == "" {
				continue
			}
			clean := filepath.Clean(cand)
			if visited[clean] {
				continue
			}
			visited[clean] = true
			incData, err := os.ReadFile(clean)
			if err != nil {
				continue
			}
			entries[clean] = sha256.Sum256(incData)
			walk(clean, incData)
		}
	}
	walk(srcPath, srcData)
	if len(entries) == 0 {
		return [32]byte{}
	}
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		writeLenStr(h, k)
		sum := entries[k]
		h.Write(sum[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func effectiveTargetLLGORoot(spec *target.Spec) string {
	if root := strings.TrimSpace(spec.RootDir()); root != "" {
		return root
	}
	return target.ResolveLLGORoot()
}

func resolveTargetExtraFile(rel, workDir, llgoRoot string) (string, error) {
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
	root := strings.TrimSpace(llgoRoot)
	if root == "" {
		root = target.ResolveLLGORoot()
	}
	if root != "" {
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
	llgoRoot := effectiveTargetLLGORoot(spec)
	for _, ef := range spec.ExtraFiles {
		srcPath, err := resolveTargetExtraFile(ef, cfg.Dir, llgoRoot)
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
		incDigest := digestTargetExtraIncludes(srcPath, srcData, llgoRoot)
		key := computeNativeUnitCacheKey(
			compilerPath, spec, native, "target.extra", filepath.Dir(srcPath), filepath.Base(srcPath),
			srcData, incDigest, nil, nil, isCXX, debugInfo, false,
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
