package dag

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/cgo"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const multiCompanionCMagic = "/* LLGO_CGO_MULTI_UNIT_V1 */\n"

type encodedCompanionCUnit struct {
	Filename string `json:"filename"`
	Content  []byte `json:"content"`
}

func encodeCompanionCUnits(units []cgo.GeneratedFile) []byte {
	if len(units) == 0 {
		return nil
	}
	if len(units) == 1 {
		return slices.Clone(units[0].Content)
	}
	items := make([]encodedCompanionCUnit, len(units))
	for i, u := range units {
		items[i] = encodedCompanionCUnit{Filename: u.Filename, Content: u.Content}
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return slices.Clone(units[0].Content)
	}
	out := make([]byte, 0, len(multiCompanionCMagic)+len(raw))
	out = append(out, multiCompanionCMagic...)
	out = append(out, raw...)
	return out
}

func decodeCompanionCUnits(raw []byte) []cgo.GeneratedFile {
	if len(raw) == 0 {
		return nil
	}
	if !bytes.HasPrefix(raw, []byte(multiCompanionCMagic)) {
		return []cgo.GeneratedFile{{Filename: "cgo_preamble.c", Content: raw}}
	}
	var items []encodedCompanionCUnit
	if err := json.Unmarshal(raw[len(multiCompanionCMagic):], &items); err != nil || len(items) == 0 {
		return []cgo.GeneratedFile{{Filename: "cgo_preamble.c", Content: raw}}
	}
	units := make([]cgo.GeneratedFile, len(items))
	for i, it := range items {
		fname := it.Filename
		if fname == "" {
			fname = fmt.Sprintf("cgo_preamble_%d.c", i)
		}
		units[i] = cgo.GeneratedFile{Filename: fname, Content: it.Content}
	}
	return units
}

func (d *Driver) appendCgoPreambleInputs(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	pkgPath string,
	cm *cgoPkgMeta,
	trimPath bool,
	disableShrinkWrap bool,
	forceNoLTO bool,
	inputs *[]linker.Input,
	inputDigests *[][32]byte,
) error {
	if cm == nil || len(cm.companionC) == 0 {
		return nil
	}
	compRefs, err := d.getOrBuildCgoPreambleObjects(ctx, diskCache, spec, native, pkgPath, cm, trimPath, disableShrinkWrap, forceNoLTO)
	if err != nil {
		return err
	}
	for _, compRef := range compRefs {
		*inputs = append(*inputs, linker.Input{Path: compRef.Path, Kind: linker.InputObject})
		*inputDigests = append(*inputDigests, compRef.Digest)
	}
	return nil
}

func (d *Driver) getOrBuildCgoPreambleObjects(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	pkgPath string,
	cm *cgoPkgMeta,
	trimPath bool,
	disableShrinkWrap bool,
	forceNoLTO bool,
) ([]ArtifactRef, error) {
	units := decodeCompanionCUnits(cm.companionC)
	if len(units) == 0 {
		return nil, nil
	}
	if len(units) == 1 {
		ref, err := d.getOrBuildCgoPreambleObject(ctx, diskCache, spec, native, pkgPath, cm, trimPath, disableShrinkWrap, forceNoLTO)
		if err != nil {
			return nil, err
		}
		return []ArtifactRef{ref}, nil
	}
	refs := make([]ArtifactRef, 0, len(units))
	for i, u := range units {
		unitMeta := *cm
		unitMeta.companionC = u.Content
		ref, err := d.getOrBuildCgoPreambleObjectNamed(ctx, diskCache, spec, native, pkgPath, &unitMeta, fmt.Sprintf("cgo_preamble_%d.c", i), trimPath, disableShrinkWrap, forceNoLTO)
		if err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

func (d *Driver) getOrBuildCgoPreambleObject(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	pkgPath string,
	cm *cgoPkgMeta,
	trimPath bool,
	disableShrinkWrap bool,
	forceNoLTO bool,
) (ArtifactRef, error) {
	return d.getOrBuildCgoPreambleObjectNamed(ctx, diskCache, spec, native, pkgPath, cm, "cgo_preamble.c", trimPath, disableShrinkWrap, forceNoLTO)
}

func (d *Driver) getOrBuildCgoPreambleObjectNamed(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	pkgPath string,
	cm *cgoPkgMeta,
	unitName string,
	trimPath bool,
	disableShrinkWrap bool,
	forceNoLTO bool,
) (ArtifactRef, error) {
	clangPath, err := d.resolveClangPath(native)
	if err != nil {
		return ArtifactRef{}, err
	}

	key := mixNativeShrinkWrapAndNoLTO(computeCgoPreambleCacheKey(clangPath, spec, native, pkgPath, cm, trimPath), disableShrinkWrap, forceNoLTO)
	if unitName != "" && unitName != "cgo_preamble.c" {
		key = deriveDiskKey("llgo-cgo-preamble-unit:"+unitName, key)
	}

	if diskCache == nil {
		diskCache = d.diskCache
	}
	ref, _, err := diskCache.GetOrBuildShared(key, func(workDir string, out io.Writer) error {
		extra := make([]string, 0, len(cm.cppFlags)+len(cm.cFlags)+10)
		extra = append(extra, "-I", workDir)
		if cm.pkgDir != "" {
			extra = append(extra, "-I", cm.pkgDir)
		}
		extra = append(extra, d.clangFilePrefixMapFlags(trimPath, pkgPath, workDir, cm.pkgDir)...)
		if len(cm.exportHeader) > 0 {
			if err := os.WriteFile(filepath.Join(workDir, "_cgo_export.h"), cm.exportHeader, 0o644); err != nil {
				return fmt.Errorf("dag: write _cgo_export.h: %w", err)
			}
		}
		extra = append(extra, cm.cppFlags...)
		extra = append(extra, cm.cFlags...)
		extra = append(extra, nativeDisableShrinkWrapFlags(unitName, disableShrinkWrap, forceNoLTO)...)
		return compileCgoSourceToObjectNamed(ctx, clangPath, spec, native, unitName, cm.companionC, extra, workDir, out)
	})
	return ref, err
}

func compileCgoSourceToObjectNamed(
	ctx context.Context,
	clangPath string,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	unitName string,
	cSource []byte,
	extraFlags []string,
	workDir string,
	out io.Writer,
) error {
	if unitName == "" {
		unitName = "cgo_preamble.c"
	}
	srcPath := filepath.Join(workDir, unitName)
	objPath := filepath.Join(workDir, strings.TrimSuffix(unitName, ".c")+".o")
	if err := os.WriteFile(srcPath, cSource, 0o644); err != nil {
		return fmt.Errorf("dag: write cgo C preamble: %w", err)
	}
	args := buildCgoPreambleClangArgs(spec, native, srcPath, objPath, extraFlags)

	cmd := exec.CommandContext(ctx, clangPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("dag: compile cgo preamble (%s) failed: %w\n%s", clangPath, err, msg)
		}
		return fmt.Errorf("dag: compile cgo preamble (%s) failed: %w", clangPath, err)
	}
	f, err := os.Open(objPath)
	if err != nil {
		return fmt.Errorf("dag: open compiled cgo object: %w", err)
	}
	defer f.Close()
	if _, err := io.Copy(out, f); err != nil {
		return fmt.Errorf("dag: stream compiled cgo object: %w", err)
	}
	return nil
}
