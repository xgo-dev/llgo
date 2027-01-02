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

type importOwner struct {
	waitingOn *inFlightImport // Guarded by exportImporter.mu
}

type inFlightImport struct {
	done  chan struct{}
	owner *importOwner // Guarded by exportImporter.mu; cleared on completion
	pkg   *gotypes.Package
	err   error
}

type exportImporter struct {
	mu             sync.RWMutex
	blobs          map[string][]byte
	knownPaths     []string
	lookup         func(pkgPath string) ([]byte, bool)
	fallback       gotypes.Importer
	pkgs           map[string]*gotypes.Package
	inFlight       map[string]*inFlightImport
	callConvs      map[typeKey]directive.CallConv
	callConvsByPkg map[string]map[string]directive.CallConv
	objMetaByPkg   map[string]map[gotypes.Object]objectMeta
	genericByPkg   map[string]*GenericPackage
}

// ImporterFromExportData returns a go/types.Importer that imports upstream
// packages directly from canonical L1 ExportData blobs (preserving LLGo
// calling-convention, HostLayout, linkage, storage-class, and call-attribute
// metadata across packages) with an optional fallback importer.
//
// Concurrency safety: the importer's internal state is synchronized and
// singleflights concurrent imports of the same path; when fallback is non-nil,
// fallback.Import is invoked without holding the internal mutex so distinct
// missing paths proceed in parallel, which requires fallback itself to be
// concurrency-safe when the returned importer is used concurrently.
//
// Callers must treat the byte slices inside blobs as immutable after passing
// them to ImporterFromExportData: the map header is shallow-cloned, while the
// underlying byte slices are retained directly without per-blob byte copying.
func ImporterFromExportData(blobs map[string][]byte, fallback gotypes.Importer) gotypes.Importer {
	return &exportImporter{
		blobs:          maps.Clone(blobs),
		fallback:       fallback,
		pkgs:           make(map[string]*gotypes.Package),
		inFlight:       make(map[string]*inFlightImport),
		callConvs:      make(map[typeKey]directive.CallConv),
		callConvsByPkg: make(map[string]map[string]directive.CallConv),
		objMetaByPkg:   make(map[string]map[gotypes.Object]objectMeta),
		genericByPkg:   make(map[string]*GenericPackage),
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

func (imp *exportImporter) recordObjMetaLocked(pkgPath string, obj gotypes.Object, meta objectMeta) {
	if obj == nil || !meta.hasAny() {
		return
	}
	if pkgPath == "" && obj.Pkg() != nil {
		pkgPath = obj.Pkg().Path()
	}
	if pkgPath == "" {
		return
	}
	byObj := imp.objMetaByPkg[pkgPath]
	if byObj == nil {
		byObj = make(map[gotypes.Object]objectMeta)
		imp.objMetaByPkg[pkgPath] = byObj
	}
	byObj[obj] = meta.clone()
}

func (imp *exportImporter) lookupCallConv(pkgPath, name string) (directive.CallConv, bool) {
	imp.mu.RLock()
	cc, ok := imp.callConvs[typeKey{pkgPath: pkgPath, name: name}]
	imp.mu.RUnlock()
	return cc, ok
}

func (imp *exportImporter) visitPkgMeta(
	pkgPath string,
	onCallConv func(name string, cc directive.CallConv),
	onObjMeta func(obj gotypes.Object, meta objectMeta),
) {
	imp.mu.RLock()
	defer imp.mu.RUnlock()
	if onCallConv != nil {
		for name, cc := range imp.callConvsByPkg[pkgPath] {
			onCallConv(name, cc)
		}
	}
	if onObjMeta != nil {
		for obj, meta := range imp.objMetaByPkg[pkgPath] {
			onObjMeta(obj, meta)
		}
	}
}

func (imp *exportImporter) recordGenericPkgLocked(pkgPath string, gp *GenericPackage) {
	if pkgPath == "" || gp == nil || len(gp.Files) == 0 {
		return
	}
	imp.genericByPkg[pkgPath] = gp.clone()
}

func (imp *exportImporter) pkgGenericPkg(pkgPath string) *GenericPackage {
	imp.mu.RLock()
	gp := imp.genericByPkg[pkgPath]
	imp.mu.RUnlock()
	return gp.clone()
}

// GenericPackage returns the decoded L1 ExportData generic source bundle for pkgPath.
func (imp *exportImporter) GenericPackage(pkgPath string) (*GenericPackage, bool) {
	gp := imp.pkgGenericPkg(pkgPath)
	if gp == nil {
		return nil, false
	}
	return gp, true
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
		if blob, ok := imp.loadBlobLocked(path); ok {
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
	imp.mu.RLock()
	if p, ok := imp.pkgs[path]; ok && p.Complete() {
		imp.mu.RUnlock()
		return p, nil
	}
	imp.mu.RUnlock()

	imp.mu.Lock()
	defer imp.mu.Unlock()
	return imp.importLocked(path, &importOwner{}, make(map[string]bool))
}

func (imp *exportImporter) callFallbackUnlocked(path string) (*gotypes.Package, error) {
	imp.mu.Unlock()
	defer imp.mu.Lock()
	return imp.fallback.Import(path)
}

func (imp *exportImporter) wouldDeadlockLocked(owner *importOwner, wait *inFlightImport) bool {
	for cur := wait.owner; cur != nil; {
		if cur == owner {
			return true
		}
		next := cur.waitingOn
		if next == nil {
			return false
		}
		cur = next.owner
	}
	return false
}

func (imp *exportImporter) waitInFlightUnlocked(owner *importOwner, call *inFlightImport) (*gotypes.Package, error) {
	owner.waitingOn = call
	imp.mu.Unlock()
	<-call.done
	imp.mu.Lock()
	owner.waitingOn = nil
	return call.pkg, call.err
}

func (imp *exportImporter) decodeBlobUnlocked(blob []byte) (*decodedExport, error) {
	imp.mu.Unlock()
	defer imp.mu.Lock()
	return decodeExportRaw(blob)
}

func (imp *exportImporter) resolveVendoredBlobPath(path string) (string, bool) {
	if path == "" || strings.HasPrefix(path, "vendor/") || strings.Contains(path, "/vendor/") {
		return "", false
	}
	// Lazy imports only populate blobs as they are read. Choosing among
	// those alone would make vendor resolution depend on import order.
	if len(imp.knownPaths) != 0 {
		return imp.resolveVendoredKnownPath(path)
	}
	if _, ok := imp.blobs["vendor/"+path]; ok {
		return "vendor/" + path, true
	}
	suffix := "/vendor/" + path
	best := ""
	for k := range imp.blobs {
		if strings.HasSuffix(k, suffix) {
			if best == "" || len(k) > len(best) || (len(k) == len(best) && k < best) {
				best = k
			}
		}
	}
	return best, best != ""
}

func (imp *exportImporter) importLocked(path string, owner *importOwner, stack map[string]bool) (retPkg *gotypes.Package, retErr error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	if p, ok := imp.pkgs[path]; ok && p.Complete() {
		return p, nil
	}
	if stack[path] {
		return nil, fmt.Errorf("types: cyclic package import %q in export data", path)
	}
	if wait := imp.inFlight[path]; wait != nil {
		if imp.wouldDeadlockLocked(owner, wait) {
			return nil, fmt.Errorf("types: cyclic package import %q in export data", path)
		}
		return imp.waitInFlightUnlocked(owner, wait)
	}

	call := &inFlightImport{done: make(chan struct{}), owner: owner}
	imp.inFlight[path] = call
	stack[path] = true
	defer func() {
		delete(stack, path)
		call.pkg = retPkg
		call.err = retErr
		call.owner = nil
		delete(imp.inFlight, path)
		close(call.done)
	}()

	blob, ok := imp.loadBlobLocked(path)
	if !ok {
		if vendored, vOK := imp.resolveVendoredBlobPath(path); vOK {
			return imp.importLocked(vendored, owner, stack)
		}
		if imp.fallback != nil {
			p, err := imp.callFallbackUnlocked(path)
			if err == nil && p != nil {
				imp.pkgs[path] = p
			}
			return p, err
		}
		return nil, fmt.Errorf("types: export data not found for package %q", path)
	}

	dec, err := imp.decodeBlobUnlocked(blob)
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
		owner:        owner,
		stack:        stack,
		ctxt:         gotypes.NewContext(),
		typeDefs:     dec.typeDefs,
		resolved:     make([]gotypes.Type, len(dec.typeDefs)+1),
		visiting:     make([]bool, len(dec.typeDefs)+1),
		boundTParams: make(map[*gotypes.TypeParam]bool),
		imports:      make(map[string]*gotypes.Package),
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
	if err := re.drainPending(); err != nil {
		return cleanupOnErr(err)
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
		obj := pkg.Scope().Lookup(dv.name)
		if obj == nil {
			v := gotypes.NewVar(token.NoPos, pkg, dv.name, t)
			pkg.Scope().Insert(v)
			obj = v
		}
		if dv.meta.hasAny() {
			imp.recordObjMetaLocked(pkg.Path(), obj, dv.meta)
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
		obj := pkg.Scope().Lookup(df.name)
		if obj == nil {
			fn := gotypes.NewFunc(token.NoPos, pkg, df.name, sig)
			pkg.Scope().Insert(fn)
			obj = fn
		}
		if df.meta.hasAny() {
			imp.recordObjMetaLocked(pkg.Path(), obj, df.meta)
		}
	}

	if err := re.drainPending(); err != nil {
		return cleanupOnErr(err)
	}

	for i := 0; i < len(re.interfaces); i++ {
		re.interfaces[i].Complete()
	}

	if dec.genericPkg != nil {
		imp.recordGenericPkgLocked(pkg.Path(), dec.genericPkg)
		for _, gImpPath := range dec.genericPkg.Imports {
			if gImpPath == "" || gImpPath == "unsafe" || gImpPath == pkg.Path() {
				continue
			}
			_, hasBlob := imp.loadBlobLocked(gImpPath)
			if !hasBlob && imp.fallback == nil {
				continue
			}
			if _, err := re.resolveExternalPkg(gImpPath, ""); err != nil && hasBlob {
				return cleanupOnErr(err)
			}
		}
	}

	if imports := re.sortedImports(); len(imports) > 0 {
		pkg.SetImports(imports)
	}
	pkg.MarkComplete()
	return pkg, nil
}

type pendingNamedMethod struct {
	name    string
	pkgPath string
	sigIdx  uint32
	meta    objectMeta
}

type pendingNamedDef struct {
	named      *gotypes.Named
	ownerPkg   *gotypes.Package
	tName      string
	uIdx       uint32
	methods    []pendingNamedMethod
	underDone  bool
	methodDone bool
}

type pendingConstraint struct {
	tp   *gotypes.TypeParam
	cIdx uint32
}

type typeReconstructor struct {
	imp                *exportImporter
	curPkg             *gotypes.Package
	owner              *importOwner
	stack              map[string]bool
	ctxt               *gotypes.Context
	typeDefs           [][]byte
	resolved           []gotypes.Type
	visiting           []bool
	boundTParams       map[*gotypes.TypeParam]bool
	interfaces         []*gotypes.Interface
	imports            map[string]*gotypes.Package
	pendingNamed       []*pendingNamedDef
	pendingConstraints []pendingConstraint
}

func (re *typeReconstructor) recordImport(p *gotypes.Package) {
	if p == nil || p == re.curPkg || p == gotypes.Unsafe || p.Path() == "" {
		return
	}
	re.imports[p.Path()] = p
}

func (re *typeReconstructor) pkgFor(pPath, pName string) *gotypes.Package {
	if pPath == "" {
		return nil
	}
	if re.curPkg != nil && pPath == re.curPkg.Path() {
		return re.curPkg
	}
	p := re.imp.getOrCreatePkg(pPath, pName)
	re.recordImport(p)
	return p
}

func (re *typeReconstructor) sortedImports() []*gotypes.Package {
	if len(re.imports) == 0 {
		return nil
	}
	paths := make([]string, 0, len(re.imports))
	for p := range re.imports {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	out := make([]*gotypes.Package, len(paths))
	for i, p := range paths {
		out[i] = re.imports[p]
	}
	return out
}

func (re *typeReconstructor) resolveExternalPkg(pPath, pName string) (*gotypes.Package, error) {
	if pPath == "" {
		return nil, nil
	}
	if re.curPkg != nil && pPath == re.curPkg.Path() {
		return re.curPkg, nil
	}
	if p, ok := re.imp.pkgs[pPath]; ok && p.Complete() {
		re.recordImport(p)
		return p, nil
	}
	if re.stack[pPath] {
		return nil, fmt.Errorf("types: cyclic package import %q in export data", pPath)
	}
	if _, hasBlob := re.imp.loadBlobLocked(pPath); hasBlob || re.imp.fallback != nil {
		imported, err := re.imp.importLocked(pPath, re.owner, re.stack)
		if err == nil && imported != nil {
			re.recordImport(imported)
			return imported, nil
		}
		if hasBlob {
			return nil, err
		}
	}
	p := re.imp.getOrCreatePkg(pPath, pName)
	re.recordImport(p)
	return p, nil
}

func isValidVariadicLastParam(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if tp, ok := u.(*gotypes.TypeParam); ok {
		if tp.Constraint() == nil {
			return false
		}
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

func (re *typeReconstructor) readTypeParamIndices(r *binReader) ([]uint32, error) {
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
	out := make([]uint32, n)
	for i := range n {
		idx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		out[i] = uint32(idx)
	}
	return out, nil
}

func (re *typeReconstructor) readTypeParamsDeferConstraints(r *binReader) ([]*gotypes.TypeParam, error) {
	idxs, err := re.readTypeParamIndices(r)
	if err != nil || len(idxs) == 0 {
		return nil, err
	}
	out := make([]*gotypes.TypeParam, len(idxs))
	for i, idx := range idxs {
		tp, err := re.resolveTypeParamPlaceholder(idx)
		if err != nil {
			return nil, err
		}
		out[i] = tp
	}
	return out, nil
}

func (re *typeReconstructor) resolveTypeParamPlaceholder(idx uint32) (*gotypes.TypeParam, error) {
	if idx == 0 || int(idx) > len(re.typeDefs) {
		return nil, fmt.Errorf("types: invalid type param index %d in export data", idx)
	}
	if t := re.resolved[idx]; t != nil {
		tp, ok := t.(*gotypes.TypeParam)
		if !ok {
			return nil, fmt.Errorf("types: expected TypeParam at index %d, got %T", idx, t)
		}
		return tp, nil
	}
	r := &binReader{data: re.typeDefs[idx-1]}
	tag, err := r.readByte()
	if err != nil {
		return nil, err
	}
	if tag != encTypeTypeParam {
		return nil, fmt.Errorf("types: expected TypeParam at index %d, got tag %d", idx, tag)
	}
	pPath, err := r.readString()
	if err != nil {
		return nil, err
	}
	tpName, err := r.readString()
	if err != nil {
		return nil, err
	}
	cIdx, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	tn := gotypes.NewTypeName(token.NoPos, re.pkgFor(pPath, ""), tpName, nil)
	tp := gotypes.NewTypeParam(tn, nil)
	re.resolved[idx] = tp
	re.pendingConstraints = append(re.pendingConstraints, pendingConstraint{tp: tp, cIdx: uint32(cIdx)})
	return tp, nil
}

func (re *typeReconstructor) drainUnderlyingsAndConstraints() error {
	if err := re.drainNamedUnderlyings(); err != nil {
		return err
	}
	for len(re.pendingConstraints) > 0 {
		pc := re.pendingConstraints[0]
		re.pendingConstraints = re.pendingConstraints[1:]
		ct, err := re.resolve(pc.cIdx)
		if err != nil {
			return err
		}
		// Populate any newly discovered Named underlyings (such as unexported
		// named interface constraints) before SetConstraint calls t.iface().
		if err := re.drainNamedUnderlyings(); err != nil {
			return err
		}
		pc.tp.SetConstraint(ct)
	}
	return nil
}

func (re *typeReconstructor) drainPending() error {
	for {
		if err := re.drainUnderlyingsAndConstraints(); err != nil {
			return err
		}
		progressed := false
		for i := 0; i < len(re.pendingNamed); i++ {
			nd := re.pendingNamed[i]
			if nd.methodDone {
				continue
			}
			nd.methodDone = true
			progressed = true
			for _, m := range nd.methods {
				mt, err := re.resolve(m.sigIdx)
				if err != nil {
					return err
				}
				if sig, ok := mt.(*gotypes.Signature); ok {
					mPkg := re.pkgFor(m.pkgPath, "")
					if mPkg == nil {
						mPkg = nd.ownerPkg
					}
					mFunc := gotypes.NewFunc(token.NoPos, mPkg, m.name, sig)
					nd.named.AddMethod(mFunc)
					if m.meta.hasAny() {
						ownerPath := m.pkgPath
						if ownerPath == "" && mPkg != nil {
							ownerPath = mPkg.Path()
						}
						re.imp.recordObjMetaLocked(ownerPath, mFunc, m.meta)
					}
				}
			}
		}
		if !progressed && len(re.pendingConstraints) == 0 {
			return nil
		}
	}
}
