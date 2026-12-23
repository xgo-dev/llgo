package types

import (
	"fmt"
	"go/token"
	gotypes "go/types"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/directive"
)

type exportImporter struct {
	mu             sync.RWMutex
	blobs          map[string][]byte
	fallback       gotypes.Importer
	pkgs           map[string]*gotypes.Package
	visiting       map[string]bool
	callConvs      map[typeKey]directive.CallConv
	callConvsByPkg map[string]map[string]directive.CallConv
}

// ImporterFromExportData returns a concurrency-safe go/types.Importer that imports
// upstream packages directly from canonical L1 ExportData blobs (preserving LLGo
// calling-convention and HostLayout metadata across packages) with an optional
// fallback importer.
func ImporterFromExportData(blobs map[string][]byte, fallback gotypes.Importer) gotypes.Importer {
	cp := make(map[string][]byte, len(blobs))
	for k, v := range blobs {
		cp[k] = slices.Clone(v)
	}
	return &exportImporter{
		blobs:          cp,
		fallback:       fallback,
		pkgs:           make(map[string]*gotypes.Package),
		visiting:       make(map[string]bool),
		callConvs:      make(map[typeKey]directive.CallConv),
		callConvsByPkg: make(map[string]map[string]directive.CallConv),
	}
}

func (imp *exportImporter) recordCallConvLocked(pkgPath, name string, cc directive.CallConv) {
	if !cc.IsNative() {
		return
	}
	imp.callConvs[typeKey{pkgPath: pkgPath, name: name}] = cc
	byName := imp.callConvsByPkg[pkgPath]
	if byName == nil {
		byName = make(map[string]directive.CallConv)
		imp.callConvsByPkg[pkgPath] = byName
	}
	byName[name] = cc
}

func (imp *exportImporter) lookupCallConv(pkgPath, name string) (directive.CallConv, bool) {
	imp.mu.RLock()
	cc, ok := imp.callConvs[typeKey{pkgPath: pkgPath, name: name}]
	imp.mu.RUnlock()
	return cc, ok
}

func (imp *exportImporter) pkgCallConvs(pkgPath string) map[string]directive.CallConv {
	imp.mu.RLock()
	m := imp.callConvsByPkg[pkgPath]
	if len(m) == 0 {
		imp.mu.RUnlock()
		return nil
	}
	cp := maps.Clone(m)
	imp.mu.RUnlock()
	return cp
}

// peekExportPkgName reads the declared PkgName from a valid export blob header without
// decoding the full type table, so forward-created placeholder packages use the true
// package name even when it differs from the last import-path segment (e.g. foo/v2 -> foo).
func peekExportPkgName(data []byte) string {
	if len(data) < len(exportMagic) || string(data[:len(exportMagic)]) != exportMagic {
		return ""
	}
	r := &binReader{data: data, pos: len(exportMagic)}
	ver, err := r.readUvarint()
	if err != nil || ver != exportVersion {
		return ""
	}
	if _, err := r.readString(); err != nil { // GOOS
		return ""
	}
	if _, err := r.readString(); err != nil { // GOARCH
		return ""
	}
	for range 3 {
		if _, err := r.readUvarint(); err != nil { // PtrSize, WordSize, I64Align
			return ""
		}
	}
	if _, err := r.readString(); err != nil { // PkgPath
		return ""
	}
	pkgName, err := r.readString()
	if err != nil {
		return ""
	}
	return pkgName
}

func (imp *exportImporter) getOrCreatePkg(path, name string) *gotypes.Package {
	if path == "" {
		return nil
	}
	if p, ok := imp.pkgs[path]; ok {
		if name != "" && !p.Complete() && p.Name() != name {
			p.SetName(name)
		}
		return p
	}
	if name == "" {
		if blob, ok := imp.blobs[path]; ok {
			name = peekExportPkgName(blob)
		}
	}
	if name == "" {
		if i := strings.LastIndexByte(path, '/'); i >= 0 {
			name = path[i+1:]
		} else {
			name = path
		}
	}
	p := gotypes.NewPackage(path, name)
	imp.pkgs[path] = p
	return p
}

func (imp *exportImporter) Import(path string) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	return imp.importLocked(path)
}

func (imp *exportImporter) importLocked(path string) (retPkg *gotypes.Package, retErr error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	if p, ok := imp.pkgs[path]; ok && p.Complete() {
		return p, nil
	}
	if imp.visiting[path] {
		return nil, fmt.Errorf("types: cyclic package import %q in export data", path)
	}
	blob, ok := imp.blobs[path]
	if !ok {
		if imp.fallback != nil {
			imp.visiting[path] = true
			p, err := imp.fallback.Import(path)
			delete(imp.visiting, path)
			if err == nil && p != nil {
				imp.pkgs[path] = p
			}
			return p, err
		}
		return nil, fmt.Errorf("types: export data not found for package %q", path)
	}

	imp.visiting[path] = true
	defer delete(imp.visiting, path)

	dec, err := decodeExportRaw(blob)
	if err != nil {
		return nil, fmt.Errorf("types: decode export data for %q: %w", path, err)
	}
	if dec.summary.PkgPath == "" {
		return nil, fmt.Errorf("types: export data for %q declares an empty package path", path)
	}
	if dec.summary.PkgPath != path {
		return nil, fmt.Errorf("types: export data package path mismatch: requested %q, blob declares %q", path, dec.summary.PkgPath)
	}

	_, existedBefore := imp.pkgs[path]
	cleanupOnErr := func(err error) (*gotypes.Package, error) {
		if !existedBefore {
			delete(imp.pkgs, path)
		}
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			retPkg, retErr = cleanupOnErr(fmt.Errorf("types: malformed export data for %q: %v", path, r))
		}
	}()

	pkg := imp.getOrCreatePkg(dec.summary.PkgPath, dec.summary.PkgName)
	re := &typeReconstructor{
		imp:          imp,
		curPkg:       pkg,
		ctxt:         gotypes.NewContext(),
		typeDefs:     dec.typeDefs,
		resolved:     make([]gotypes.Type, len(dec.typeDefs)+1),
		visiting:     make([]bool, len(dec.typeDefs)+1),
		boundTParams: make(map[*gotypes.TypeParam]bool),
	}

	// Reconstruct exported declarations in package scope.
	for _, dt := range dec.types {
		if dt.callConv.IsNative() {
			imp.recordCallConvLocked(pkg.Path(), dt.name, dt.callConv)
		}
		t, err := re.resolve(dt.typeIdx)
		if err != nil {
			return cleanupOnErr(err)
		}
		if pkg.Scope().Lookup(dt.name) == nil {
			switch x := t.(type) {
			case *gotypes.Named:
				pkg.Scope().Insert(x.Obj())
			case *gotypes.Alias:
				pkg.Scope().Insert(x.Obj())
			default:
				tn := gotypes.NewTypeName(token.NoPos, pkg, dt.name, t)
				pkg.Scope().Insert(tn)
			}
		}
	}

	for _, dc := range dec.consts {
		t, err := re.resolve(dc.typeIdx)
		if err != nil {
			return cleanupOnErr(err)
		}
		if pkg.Scope().Lookup(dc.name) == nil {
			pkg.Scope().Insert(gotypes.NewConst(token.NoPos, pkg, dc.name, t, dc.val))
		}
	}

	for _, dv := range dec.vars {
		t, err := re.resolve(dv.typeIdx)
		if err != nil {
			return cleanupOnErr(err)
		}
		if pkg.Scope().Lookup(dv.name) == nil {
			pkg.Scope().Insert(gotypes.NewVar(token.NoPos, pkg, dv.name, t))
		}
	}

	for _, df := range dec.funcs {
		t, err := re.resolve(df.typeIdx)
		if err != nil {
			return cleanupOnErr(err)
		}
		sig, ok := t.(*gotypes.Signature)
		if !ok {
			return cleanupOnErr(fmt.Errorf("types: exported func %q has non-signature type %T", df.name, t))
		}
		if pkg.Scope().Lookup(df.name) == nil {
			pkg.Scope().Insert(gotypes.NewFunc(token.NoPos, pkg, df.name, sig))
		}
	}

	for _, iface := range re.interfaces {
		iface.Complete()
	}

	pkg.MarkComplete()
	return pkg, nil
}

type typeReconstructor struct {
	imp          *exportImporter
	curPkg       *gotypes.Package
	ctxt         *gotypes.Context
	typeDefs     [][]byte
	resolved     []gotypes.Type
	visiting     []bool
	boundTParams map[*gotypes.TypeParam]bool
	interfaces   []*gotypes.Interface
}

func (re *typeReconstructor) resolveExternalPkg(pPath, pName string) (*gotypes.Package, error) {
	if pPath == "" {
		return nil, nil
	}
	if re.curPkg != nil && pPath == re.curPkg.Path() {
		return re.curPkg, nil
	}
	if p, ok := re.imp.pkgs[pPath]; ok && p.Complete() {
		return p, nil
	}
	if re.imp.visiting[pPath] {
		return nil, fmt.Errorf("types: cyclic package import %q in export data", pPath)
	}
	if _, hasBlob := re.imp.blobs[pPath]; hasBlob || re.imp.fallback != nil {
		imported, err := re.imp.importLocked(pPath)
		if err == nil && imported != nil {
			return imported, nil
		}
		if hasBlob {
			return nil, err
		}
	}
	return re.imp.getOrCreatePkg(pPath, pName), nil
}

func isValidVariadicLastParam(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if tp, ok := u.(*gotypes.TypeParam); ok {
		iface, ok := tp.Constraint().Underlying().(*gotypes.Interface)
		if !ok || iface.NumEmbeddeds() == 0 {
			return false
		}
		for i := range iface.NumEmbeddeds() {
			emb := iface.EmbeddedType(i)
			if union, ok := emb.(*gotypes.Union); ok {
				for ti := range union.Len() {
					if !isValidVariadicLastParam(union.Term(ti).Type()) {
						return false
					}
				}
				continue
			}
			if !isValidVariadicLastParam(emb) {
				return false
			}
		}
		return true
	}
	switch x := u.Underlying().(type) {
	case *gotypes.Slice:
		return true
	case *gotypes.Basic:
		return x.Kind() == gotypes.String
	default:
		return false
	}
}

func (re *typeReconstructor) readTypeParams(r *binReader) ([]*gotypes.TypeParam, error) {
	n, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	if err := r.checkCount(n); err != nil {
		return nil, err
	}
	out := make([]*gotypes.TypeParam, n)
	for i := range n {
		idx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		t, err := re.resolve(uint32(idx))
		if err != nil {
			return nil, err
		}
		tp, ok := t.(*gotypes.TypeParam)
		if !ok {
			return nil, fmt.Errorf("types: expected TypeParam at index %d, got %T", idx, t)
		}
		out[i] = tp
	}
	return out, nil
}

func (re *typeReconstructor) readTuple(r *binReader) (*gotypes.Tuple, error) {
	n, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	if err := r.checkCount(n); err != nil {
		return nil, err
	}
	vars := make([]*gotypes.Var, n)
	for i := range n {
		name, err := r.readString()
		if err != nil {
			return nil, err
		}
		pPath, err := r.readString()
		if err != nil {
			return nil, err
		}
		tIdx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		t, err := re.resolve(uint32(tIdx))
		if err != nil {
			return nil, err
		}
		vars[i] = gotypes.NewParam(token.NoPos, re.imp.getOrCreatePkg(pPath, ""), name, t)
	}
	return gotypes.NewTuple(vars...), nil
}
