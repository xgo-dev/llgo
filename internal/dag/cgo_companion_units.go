package dag

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/cgo"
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
