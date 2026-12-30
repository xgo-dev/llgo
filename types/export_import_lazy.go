package types

import (
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

// ImporterFromExportDataLazy returns a go/types.Importer that loads canonical
// L1 ExportData blobs on demand via lookup only for packages actually imported
// during type checking, avoiding eager disk reads for unused transitive deps.
// knownPaths lists candidate import paths so vendored sub-packages resolve
// identically to ImporterFromExportData.
func ImporterFromExportDataLazy(
	knownPaths []string,
	lookup func(pkgPath string) ([]byte, bool),
	fallback gotypes.Importer,
) gotypes.Importer {
	return &exportImporter{
		blobs:          make(map[string][]byte, min(len(knownPaths), 32)),
		knownPaths:     slices.Clone(knownPaths),
		lookup:         lookup,
		fallback:       fallback,
		pkgs:           make(map[string]*gotypes.Package),
		inFlight:       make(map[string]*inFlightImport),
		callConvs:      make(map[typeKey]directive.CallConv),
		callConvsByPkg: make(map[string]map[string]directive.CallConv),
		objMetaByPkg:   make(map[string]map[gotypes.Object]objectMeta),
		genericByPkg:   make(map[string]*GenericPackage),
	}
}

func (imp *exportImporter) loadBlobLocked(path string) ([]byte, bool) {
	if blob, ok := imp.blobs[path]; ok {
		return blob, true
	}
	if imp.lookup == nil {
		return nil, false
	}
	imp.mu.Unlock()
	blob, ok := imp.lookup(path)
	imp.mu.Lock()
	if !ok {
		return nil, false
	}
	if imp.blobs == nil {
		imp.blobs = make(map[string][]byte)
	}
	imp.blobs[path] = blob
	return blob, true
}

func (imp *exportImporter) resolveVendoredKnownPath(path string) (string, bool) {
	if len(imp.knownPaths) == 0 {
		return "", false
	}
	direct := "vendor/" + path
	suffix := "/vendor/" + path
	best := ""
	for _, k := range imp.knownPaths {
		if k == direct {
			return direct, true
		}
		if strings.HasSuffix(k, suffix) {
			if best == "" || len(k) > len(best) || (len(k) == len(best) && k < best) {
				best = k
			}
		}
	}
	return best, best != ""
}
