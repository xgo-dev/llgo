package types

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

// Check runs stdlib go/types and LLGo #3337 validation (mirroring go/types.Config.Check).
// info is populated strictly for the caller (Stage 2 goir) and is NOT retained
// inside *Package so GC frees *ast.File and *gotypes.Info right after Stage 2.
func (c *Config) Check(
	fset *token.FileSet,
	pkgPath string,
	files []*ast.File,
	dirs []*directive.FileDirectives,
	info *gotypes.Info,
) (*Package, error) {
	if c == nil {
		c = &Config{}
	}
	if fset == nil {
		fset = token.NewFileSet()
	}
	spec := resolveTargetSpec(c.Target)

	// Auto-parse directives when caller omitted pre-parsed FileDirectives.
	if dirs == nil && len(files) > 0 {
		dirs = make([]*directive.FileDirectives, len(files))
		for i, f := range files {
			if f != nil {
				dirs[i] = directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, c.Scope)
			}
		}
	}

	var bag diag.Bag
	// Track positions that already received a scope error from directive.ParseFile
	// so we enforce PackageScope in types.Check without duplicating identical errors.
	scopeErrorAtPos := make(map[diag.Span]bool)
	for _, fd := range dirs {
		if fd == nil {
			continue
		}
		for _, d := range fd.Diagnostics() {
			bag.Add(d)
			if d.Code == "LLGO0103" {
				scopeErrorAtPos[d.Span] = true
			}
		}
	}

	// Pre-scan valid //llgo:cdecl and //llgo:stdcall declarations so targetSizes
	// computes exact physical pointer sizes for native function types DURING go/types
	// constant evaluation (e.g. unsafe.Sizeof(CFunc(nil)) on wasip1/wasm).
	preCallConvs := collectDeclaredCallConvs(pkgPath, spec, dirs)

	var extMeta exportMetadataProvider
	if mp, ok := c.Importer.(exportMetadataProvider); ok {
		extMeta = mp
	}
	sizer := newTargetSizes(spec, preCallConvs, extMeta)

	goVersion := normalizeGoVersion(c.GoVersion)

	// Strip flag-only `import "C"` declarations on shallow AST copies so pure
	// `#cgo` / `#cgo noescape` / `#cgo nocallback` packages type-check cleanly
	// without invoking cmd/cgo or mutating caller-owned *ast.File trees.
	checkFiles := stripFlagOnlyImportC(files, dirs)

	localInfo := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	if info != nil {
		if info.Types != nil {
			localInfo.Types = info.Types
		}
		if info.Instances != nil {
			localInfo.Instances = info.Instances
		}
		if info.Defs != nil {
			localInfo.Defs = info.Defs
		}
		if info.Uses != nil {
			localInfo.Uses = info.Uses
		}
		if info.Implicits != nil {
			localInfo.Implicits = info.Implicits
		}
		if info.Selections != nil {
			localInfo.Selections = info.Selections
		}
		if info.Scopes != nil {
			localInfo.Scopes = info.Scopes
		}
		localInfo.FileVersions = info.FileVersions
	}

	goConf := gotypes.Config{
		Importer:  wrapImporter(c.Importer),
		Sizes:     sizer,
		GoVersion: goVersion,
		Error: func(err error) {
			bag.Add(goTypesErrorToDiag(fset, err))
		},
	}

	rawPkg, goTypesErr := goConf.Check(pkgPath, fset, checkFiles, localInfo)
	if info != nil {
		info.InitOrder = localInfo.InitOrder
	}

	// Collect imported calling conventions from any imported packages so the frozen
	// sizer retains cross-package CallConv facts without retaining c.Importer.
	importedCallConvs := collectImportedCallConvs(rawPkg, extMeta)

	pkg := &Package{
		raw:        rawPkg,
		typesMap:   make(map[gotypes.Type]*Type),
		objectsMap: make(map[gotypes.Object]*Object),
	}

	// Build AST lookup tables across all files in the package (supports cross-file
	// //go:linkname and //llgo:link directives).
	idx := buildDeclIndex(files, localInfo, rawPkg)

	// Bind and validate #3337 directives onto checked objects & types.
	validatedCallConvs := make(map[typeKey]directive.CallConv)
	objState := make(map[gotypes.Object]*Object)
	ensureObj := func(raw gotypes.Object) *Object {
		if o, ok := objState[raw]; ok {
			return o
		}
		o := &Object{raw: raw}
		objState[raw] = o
		return o
	}

	bindAndValidateDirectives(
		fset,
		pkgPath,
		spec,
		c.Scope,
		dirs,
		idx,
		rawPkg,
		validatedCallConvs,
		ensureObj,
		scopeErrorAtPos,
		&bag,
	)

	// Apply #cgo noescape / #cgo nocallback flags onto matching functions.
	applyCgoCallFlags(dirs, rawPkg, idx, ensureObj)

	// Freeze sizer using ONLY validated calling conventions (plus imported ones).
	frozenCallConvs := make(map[typeKey]directive.CallConv, len(importedCallConvs)+len(validatedCallConvs))
	for k, v := range importedCallConvs {
		frozenCallConvs[k] = v
	}
	for k, v := range validatedCallConvs {
		frozenCallConvs[k] = v
	}
	pkg.sizer = sizer.freeze(frozenCallConvs)

	// Validate __llgo_va_list usage on all functions, methods, and native func types.
	validateVaListUsage(fset, rawPkg, idx, objState, pkg.sizer, &bag)

	// Merge imported LLGo object metadata (LinkSpec, StorageClass, call flags,
	// UintptrEscapes) from transitively imported packages before ABI validation
	// and freezing so Package never retains c.Importer.
	for rawObj, meta := range collectImportedObjMeta(rawPkg, extMeta) {
		if _, exists := objState[rawObj]; !exists {
			objState[rawObj] = meta.toObject(rawObj)
		}
	}

	// Validate calling-convention agreement and closure capture rules across AST.
	if rawPkg != nil {
		checkCallConvUsage(fset, files, localInfo, rawPkg, pkg.sizer, objState, &bag)
	}

	// Populate frozen typesMap and objectsMap (no AST or gotypes.Info retained).
	populatePackageMaps(pkg, rawPkg, localInfo, objState)

	pkg.diags = bag.All()
	if bag.HasErrors() || goTypesErr != nil {
		return pkg, firstCheckError(pkg.diags, goTypesErr)
	}

	// Encode canonical, body-independent L1 ExportData and SHA-256 ExportHash.
	exportBytes, exportHash := encodeExportData(pkg, spec, goVersion, c.Scope)
	pkg.exportData = exportBytes
	pkg.exportHash = exportHash
	return pkg, nil
}

func normalizeGoVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if !strings.HasPrefix(v, "go") {
		return "go" + v
	}
	return v
}

type unsafeImporter struct {
	base gotypes.Importer
}

func (u unsafeImporter) Import(path string) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	if u.base == nil {
		return nil, fmt.Errorf("no importer provided")
	}
	return u.base.Import(path)
}

type unsafeImporterFrom struct {
	base gotypes.ImporterFrom
}

func (u unsafeImporterFrom) Import(path string) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	return u.base.Import(path)
}

func (u unsafeImporterFrom) ImportFrom(path, dir string, mode gotypes.ImportMode) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	return u.base.ImportFrom(path, dir, mode)
}

func wrapImporter(base gotypes.Importer) gotypes.Importer {
	if impFrom, ok := base.(gotypes.ImporterFrom); ok {
		return unsafeImporterFrom{base: impFrom}
	}
	return unsafeImporter{base: base}
}

func spanFromPos(fset *token.FileSet, pos token.Pos) diag.Span {
	if fset == nil || !pos.IsValid() {
		return diag.Span{}
	}
	p := fset.Position(pos)
	if !p.IsValid() {
		return diag.Span{}
	}
	return diag.Span{
		File: p.Filename,
		Line: p.Line,
		Col:  p.Column,
	}
}

func goTypesErrorToDiag(fset *token.FileSet, err error) diag.Diagnostic {
	var te gotypes.Error
	if errors.As(err, &te) {
		fs := te.Fset
		if fs == nil {
			fs = fset
		}
		return diag.Diagnostic{
			Code:     "LLGO0200",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fs, te.Pos),
			Message:  te.Msg,
		}
	}
	return diag.Diagnostic{
		Code:     "LLGO0200",
		Severity: diag.SeverityError,
		Message:  err.Error(),
	}
}

func firstCheckError(diags []diag.Diagnostic, fallback error) error {
	for _, d := range diags {
		if d.IsError() {
			return d
		}
	}
	return fallback
}

func collectDeclaredCallConvs(pkgPath string, spec *target.Spec, dirs []*directive.FileDirectives) map[typeKey]directive.CallConv {
	var out map[typeKey]directive.CallConv
	for _, fd := range dirs {
		if fd == nil {
			continue
		}
		for _, d := range fd.All() {
			var cc directive.CallConv
			switch d.Kind {
			case directive.KindLLGoCdecl:
				cc = directive.CallConvCdecl
			case directive.KindLLGoStdcall:
				if !spec.IsWindows() {
					continue
				}
				cc = directive.CallConvStdcall
			default:
				continue
			}
			ts, ok := d.Target.(*ast.TypeSpec)
			if !ok || ts.Assign.IsValid() || ts.Name == nil {
				continue
			}
			if ts.TypeParams != nil && ts.TypeParams.NumFields() > 0 {
				continue
			}
			if _, isFunc := ts.Type.(*ast.FuncType); !isFunc {
				continue
			}
			if out == nil {
				out = make(map[typeKey]directive.CallConv)
			}
			out[typeKey{pkgPath: pkgPath, name: ts.Name.Name}] = cc
		}
	}
	return out
}

// stripFlagOnlyImportC returns a slice of *ast.File where any file whose
// corresponding FileDirectives reports a flag-only `import "C"` has that single
// import spec omitted on a shallow copy (keeping all other AST node pointers
// identical and leaving caller-owned *ast.File values untouched).
func stripFlagOnlyImportC(files []*ast.File, dirs []*directive.FileDirectives) []*ast.File {
	var out []*ast.File
	for i, f := range files {
		if f == nil || i >= len(dirs) || dirs[i] == nil || !dirs[i].HasCgo() {
			continue
		}
		cf := dirs[i].CgoFlags()
		if cf == nil || !cf.IsFlagOnly() {
			continue
		}
		cloned, changed := cloneFileWithoutImportC(f)
		if !changed {
			continue
		}
		if out == nil {
			out = slices.Clone(files)
		}
		out[i] = cloned
	}
	if out == nil {
		return files
	}
	return out
}

func cloneFileWithoutImportC(f *ast.File) (*ast.File, bool) {
	changed := false
	newDecls := make([]ast.Decl, 0, len(f.Decls))
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			newDecls = append(newDecls, decl)
			continue
		}
		var kept []ast.Spec
		removedInDecl := false
		for _, sp := range gd.Specs {
			is, ok := sp.(*ast.ImportSpec)
			if ok && is.Name == nil && is.Path != nil && is.Path.Value == `"C"` {
				removedInDecl = true
				changed = true
				continue
			}
			kept = append(kept, sp)
		}
		if !removedInDecl {
			newDecls = append(newDecls, decl)
		} else if len(kept) > 0 {
			gdCopy := *gd
			gdCopy.Specs = kept
			newDecls = append(newDecls, &gdCopy)
		}
	}
	if !changed {
		return f, false
	}
	newImports := make([]*ast.ImportSpec, 0, len(f.Imports))
	for _, is := range f.Imports {
		if is.Name == nil && is.Path != nil && is.Path.Value == `"C"` {
			continue
		}
		newImports = append(newImports, is)
	}
	fCopy := *f
	fCopy.Decls = newDecls
	fCopy.Imports = newImports
	return &fCopy, true
}

func collectImportedCallConvs(rawPkg *gotypes.Package, extMeta exportMetadataProvider) map[typeKey]directive.CallConv {
	if rawPkg == nil || extMeta == nil {
		return nil
	}
	var out map[typeKey]directive.CallConv
	visited := make(map[*gotypes.Package]bool)
	var walk func(p *gotypes.Package)
	walk = func(p *gotypes.Package) {
		if p == nil || visited[p] {
			return
		}
		visited[p] = true
		if ccs := extMeta.pkgCallConvs(p.Path()); len(ccs) > 0 {
			if out == nil {
				out = make(map[typeKey]directive.CallConv, len(ccs))
			}
			for name, cc := range ccs {
				if cc.IsNative() {
					out[typeKey{pkgPath: p.Path(), name: name}] = cc
				}
			}
		}
		for _, imp := range p.Imports() {
			walk(imp)
		}
	}
	for _, imp := range rawPkg.Imports() {
		walk(imp)
	}
	return out
}

func collectImportedObjMeta(rawPkg *gotypes.Package, extMeta exportMetadataProvider) map[gotypes.Object]objectMeta {
	if rawPkg == nil || extMeta == nil {
		return nil
	}
	var out map[gotypes.Object]objectMeta
	visited := make(map[*gotypes.Package]bool)
	var walk func(p *gotypes.Package)
	walk = func(p *gotypes.Package) {
		if p == nil || visited[p] {
			return
		}
		visited[p] = true
		if metas := extMeta.pkgObjMeta(p.Path()); len(metas) > 0 {
			if out == nil {
				out = make(map[gotypes.Object]objectMeta, len(metas))
			}
			for obj, m := range metas {
				out[obj] = m
			}
		}
		for _, imp := range p.Imports() {
			walk(imp)
		}
	}
	for _, imp := range rawPkg.Imports() {
		walk(imp)
	}
	return out
}

type declIndex struct {
	funcDeclByObj map[*gotypes.Func]*ast.FuncDecl
	varSpecByObj  map[*gotypes.Var]*ast.ValueSpec
	typeSpecByObj map[*gotypes.TypeName]*ast.TypeSpec
	funcObjByDecl map[*ast.FuncDecl]*gotypes.Func
	typeObjBySpec map[*ast.TypeSpec]*gotypes.TypeName
	varObjBySpec  map[*ast.ValueSpec][]*gotypes.Var
	methodByKey   map[string]*gotypes.Func
}

func buildDeclIndex(files []*ast.File, info *gotypes.Info, rawPkg *gotypes.Package) *declIndex {
	idx := &declIndex{
		funcDeclByObj: make(map[*gotypes.Func]*ast.FuncDecl),
		varSpecByObj:  make(map[*gotypes.Var]*ast.ValueSpec),
		typeSpecByObj: make(map[*gotypes.TypeName]*ast.TypeSpec),
		funcObjByDecl: make(map[*ast.FuncDecl]*gotypes.Func),
		typeObjBySpec: make(map[*ast.TypeSpec]*gotypes.TypeName),
		varObjBySpec:  make(map[*ast.ValueSpec][]*gotypes.Var),
		methodByKey:   make(map[string]*gotypes.Func),
	}
	for _, f := range files {
		if f == nil {
			continue
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name == nil {
					continue
				}
				if fn, ok := info.Defs[d.Name].(*gotypes.Func); ok && fn != nil {
					idx.funcDeclByObj[fn] = d
					idx.funcObjByDecl[d] = fn
					if d.Recv != nil {
						for _, key := range methodKeysForFunc(fn, d) {
							idx.methodByKey[key] = fn
						}
					}
				}
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					switch s := sp.(type) {
					case *ast.TypeSpec:
						if s.Name == nil {
							continue
						}
						if tn, ok := info.Defs[s.Name].(*gotypes.TypeName); ok && tn != nil {
							idx.typeSpecByObj[tn] = s
							idx.typeObjBySpec[s] = tn
						}
					case *ast.ValueSpec:
						if d.Tok != token.VAR {
							continue
						}
						for _, ident := range s.Names {
							if v, ok := info.Defs[ident].(*gotypes.Var); ok && v != nil {
								idx.varSpecByObj[v] = s
								idx.varObjBySpec[s] = append(idx.varObjBySpec[s], v)
							}
						}
					}
				}
			}
		}
	}
	// Also index named type methods directly from checked package scope.
	if rawPkg != nil && rawPkg.Scope() != nil {
		for _, name := range rawPkg.Scope().Names() {
			tn, ok := rawPkg.Scope().Lookup(name).(*gotypes.TypeName)
			if !ok {
				continue
			}
			named, ok := tn.Type().(*gotypes.Named)
			if !ok {
				continue
			}
			for i := range named.NumMethods() {
				m := named.Method(i)
				sig, ok := m.Type().(*gotypes.Signature)
				if !ok || sig.Recv() == nil {
					continue
				}
				if _, isPtr := sig.Recv().Type().(*gotypes.Pointer); isPtr {
					idx.methodByKey["(*"+name+")."+m.Name()] = m
				} else {
					idx.methodByKey[name+"."+m.Name()] = m
					idx.methodByKey["("+name+")."+m.Name()] = m
				}
			}
		}
	}
	return idx
}

func methodKeysForFunc(fn *gotypes.Func, fd *ast.FuncDecl) []string {
	if fd == nil || fd.Recv == nil || len(fd.Recv.List) == 0 || fn == nil {
		return nil
	}
	recvType := fd.Recv.List[0].Type
	isPtr := false
	if star, ok := recvType.(*ast.StarExpr); ok {
		isPtr = true
		recvType = star.X
	}
	switch x := recvType.(type) {
	case *ast.IndexExpr:
		recvType = x.X
	case *ast.IndexListExpr:
		recvType = x.X
	}
	ident, ok := recvType.(*ast.Ident)
	if !ok {
		return nil
	}
	m := fn.Name()
	if isPtr {
		return []string{"(*" + ident.Name + ")." + m}
	}
	return []string{ident.Name + "." + m, "(" + ident.Name + ")." + m}
}

func (idx *declIndex) resolveLinkTarget(d directive.Directive, rawPkg *gotypes.Package) (gotypes.Object, *ast.FuncDecl, *ast.ValueSpec) {
	// 1. Direct AST node attachment (same file).
	switch n := d.Target.(type) {
	case *ast.FuncDecl:
		if fn := idx.funcObjByDecl[n]; fn != nil {
			return fn, n, nil
		}
	case *ast.ValueSpec:
		for _, v := range idx.varObjBySpec[n] {
			if v.Name() == d.LocalName {
				return v, nil, n
			}
		}
		if len(idx.varObjBySpec[n]) == 1 {
			return idx.varObjBySpec[n][0], nil, n
		}
	}

	// 2. Cross-file package-scope or method lookup by LocalName.
	if d.LocalName == "" {
		return nil, nil, nil
	}
	if fn, ok := idx.methodByKey[d.LocalName]; ok {
		return fn, idx.funcDeclByObj[fn], nil
	}
	if rawPkg != nil && rawPkg.Scope() != nil {
		obj := rawPkg.Scope().Lookup(d.LocalName)
		switch o := obj.(type) {
		case *gotypes.Func:
			return o, idx.funcDeclByObj[o], nil
		case *gotypes.Var:
			return o, nil, idx.varSpecByObj[o]
		case nil:
			return nil, nil, nil
		default:
			return o, nil, nil
		}
	}
	return nil, nil, nil
}

func populatePackageMaps(
	pkg *Package,
	rawPkg *gotypes.Package,
	info *gotypes.Info,
	objState map[gotypes.Object]*Object,
) {
	registerType := func(t gotypes.Type) *Type {
		if t == nil {
			return nil
		}
		if h, ok := pkg.typesMap[t]; ok {
			return h
		}
		h := pkg.sizer.buildTypeHandle(pkg, t)
		pkg.typesMap[t] = h
		if u := t.Underlying(); u != nil && u != t {
			if _, ok := pkg.typesMap[u]; !ok {
				pkg.typesMap[u] = pkg.sizer.buildTypeHandle(pkg, u)
			}
		}
		if ua := gotypes.Unalias(t); ua != nil && ua != t {
			if _, ok := pkg.typesMap[ua]; !ok {
				pkg.typesMap[ua] = pkg.sizer.buildTypeHandle(pkg, ua)
			}
		}
		return h
	}

	registerObj := func(raw gotypes.Object) {
		if raw == nil {
			return
		}
		if _, exists := pkg.objectsMap[raw]; exists {
			return
		}
		o := objState[raw]
		if o == nil {
			o = &Object{raw: raw}
		} else {
			cp := *o
			o = &cp
		}
		o.typ = registerType(raw.Type())
		pkg.objectsMap[raw] = o
	}

	// Register all package-scope objects and methods of package-scope named types.
	if rawPkg != nil && rawPkg.Scope() != nil {
		for _, name := range rawPkg.Scope().Names() {
			obj := rawPkg.Scope().Lookup(name)
			registerObj(obj)
			if tn, ok := obj.(*gotypes.TypeName); ok {
				if named, ok := tn.Type().(*gotypes.Named); ok {
					for i := range named.NumMethods() {
						registerObj(named.Method(i))
					}
				}
			}
		}
	}

	// Register any directive-bound objects (e.g. methods on unexported or alias receivers).
	for raw := range objState {
		registerObj(raw)
	}

	// Register relevant checked types from expressions & generic instantiations.
	for _, tv := range info.Types {
		if tv.Type != nil {
			registerType(tv.Type)
		}
	}
	for _, inst := range info.Instances {
		if inst.Type != nil {
			registerType(inst.Type)
		}
	}
}
