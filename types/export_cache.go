package types

import (
	gotypes "go/types"
	"sync"

	"github.com/xgo-dev/llgo/directive"
)

// MetadataImporter wraps a fallback gotypes.ImporterFrom with a lock-safe L1
// metadata registry so types.Config.Check preserves cross-package LLGo metadata
// (such as IsNoInterface and calling conventions) across both export-blob
// imports and source-checked dependency packages.
type MetadataImporter struct {
	fallback gotypes.ImporterFrom

	mu             sync.RWMutex
	callConvs      map[typeKey]directive.CallConv
	callConvsByPkg map[string]map[string]directive.CallConv
	objMetaByPkg   map[string]map[gotypes.Object]objectMeta
	genericByPkg   map[string]*GenericPackage
}

// NewMetadataImporter creates a MetadataImporter backed by fallback.
func NewMetadataImporter(fallback gotypes.ImporterFrom) *MetadataImporter {
	return &MetadataImporter{
		fallback:       fallback,
		callConvs:      make(map[typeKey]directive.CallConv),
		callConvsByPkg: make(map[string]map[string]directive.CallConv),
		objMetaByPkg:   make(map[string]map[gotypes.Object]objectMeta),
		genericByPkg:   make(map[string]*GenericPackage),
	}
}

func (m *MetadataImporter) Import(path string) (*gotypes.Package, error) {
	return m.fallback.Import(path)
}

func (m *MetadataImporter) ImportFrom(path, dir string, mode gotypes.ImportMode) (*gotypes.Package, error) {
	return m.fallback.ImportFrom(path, dir, mode)
}

// ImportExportData decodes an L1 export blob for pkgPath using an isolated
// exportImporter (avoiding re-entrant mutex acquisition across transitive
// fallback imports) and merges its decoded metadata into m.
func (m *MetadataImporter) ImportExportData(pkgPath string, data []byte) (*gotypes.Package, error) {
	exImp := ImporterFromExportData(map[string][]byte{pkgPath: data}, m).(*exportImporter)
	pkg, err := exImp.Import(pkgPath)
	if err != nil {
		return nil, err
	}
	m.mergeExportImporter(exImp)
	return pkg, nil
}

func (m *MetadataImporter) mergeExportImporter(ex *exportImporter) {
	ex.mu.RLock()
	defer ex.mu.RUnlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	for pPath, byName := range ex.callConvsByPkg {
		dst := m.callConvsByPkg[pPath]
		if dst == nil {
			dst = make(map[string]directive.CallConv, len(byName))
			m.callConvsByPkg[pPath] = dst
		}
		for name, cc := range byName {
			if cc.IsNative() {
				m.callConvs[typeKey{pkgPath: pPath, name: name}] = cc
				dst[name] = cc
			}
		}
	}
	for pPath, byObj := range ex.objMetaByPkg {
		dst := m.objMetaByPkg[pPath]
		if dst == nil {
			dst = make(map[gotypes.Object]objectMeta, len(byObj))
			m.objMetaByPkg[pPath] = dst
		}
		for obj, meta := range byObj {
			if obj != nil && meta.hasAny() {
				dst[obj] = meta.clone()
			}
		}
	}
	for pPath, gp := range ex.genericByPkg {
		if pPath != "" && gp != nil && len(gp.Files) > 0 {
			m.genericByPkg[pPath] = gp.clone()
		}
	}
}

// RegisterPackage records LLGo metadata from a source-checked dependency
// package on its live go/types objects so downstream packages observe exact
// IsNoInterface, calling-convention, and linkage attributes.
func (m *MetadataImporter) RegisterPackage(pkg *Package) {
	if pkg == nil || pkg.raw == nil {
		return
	}
	pkgPath := pkg.raw.Path()
	m.mu.Lock()
	defer m.mu.Unlock()
	if pkg.sizer != nil {
		for k, cc := range pkg.sizer.callConvs {
			if !cc.IsNative() {
				continue
			}
			m.callConvs[k] = cc
			dst := m.callConvsByPkg[k.pkgPath]
			if dst == nil {
				dst = make(map[string]directive.CallConv)
				m.callConvsByPkg[k.pkgPath] = dst
			}
			dst[k.name] = cc
		}
	}
	for rawObj, o := range pkg.objectsMap {
		if rawObj == nil || o == nil {
			continue
		}
		meta := objectMeta{
			link:           o.link,
			hasLink:        o.hasLink,
			storage:        o.storage,
			nonBlocking:    o.nonBlocking,
			noEscape:       o.noEscape,
			noCallback:     o.noCallback,
			uintptrEscapes: o.uintptrEscapes,
			weak:           o.weak,
			noInterface:    o.noInterface,
		}
		if !meta.hasAny() {
			continue
		}
		objPkgPath := pkgPath
		if rawObj.Pkg() != nil && rawObj.Pkg().Path() != "" {
			objPkgPath = rawObj.Pkg().Path()
		}
		if objPkgPath == "" {
			continue
		}
		dst := m.objMetaByPkg[objPkgPath]
		if dst == nil {
			dst = make(map[gotypes.Object]objectMeta)
			m.objMetaByPkg[objPkgPath] = dst
		}
		dst[rawObj] = meta.clone()
	}
	for gpPath, gp := range pkg.genericPkgs {
		if gpPath != "" && gp != nil && len(gp.Files) > 0 {
			m.genericByPkg[gpPath] = gp.clone()
		}
	}
}

func (m *MetadataImporter) lookupCallConv(pkgPath, name string) (directive.CallConv, bool) {
	m.mu.RLock()
	cc, ok := m.callConvs[typeKey{pkgPath: pkgPath, name: name}]
	m.mu.RUnlock()
	return cc, ok
}

func (m *MetadataImporter) pkgGenericPkg(pkgPath string) *GenericPackage {
	m.mu.RLock()
	gp := m.genericByPkg[pkgPath]
	m.mu.RUnlock()
	return gp.clone()
}

func (m *MetadataImporter) visitPkgMeta(
	pkgPath string,
	onCallConv func(name string, cc directive.CallConv),
	onObjMeta func(obj gotypes.Object, meta objectMeta),
) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if onCallConv != nil {
		for name, cc := range m.callConvsByPkg[pkgPath] {
			onCallConv(name, cc)
		}
	}
	if onObjMeta != nil {
		for obj, meta := range m.objMetaByPkg[pkgPath] {
			onObjMeta(obj, meta)
		}
	}
}
