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

func bindAndValidateDirectives(
	fset *token.FileSet,
	pkgPath string,
	spec *target.Spec,
	scope directive.PackageScope,
	dirs []*directive.FileDirectives,
	idx *declIndex,
	rawPkg *gotypes.Package,
	callConvs map[typeKey]directive.CallConv,
	ensureObj func(gotypes.Object) *Object,
	scopeErrorAtPos map[diag.Span]bool,
	bag *diag.Bag,
) {
	emitScopeError := func(pos token.Pos, msg string) {
		sp := spanFromPos(fset, pos)
		if scopeErrorAtPos[sp] {
			return
		}
		scopeErrorAtPos[sp] = true
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0203",
			Severity: diag.SeverityError,
			Span:     sp,
			Message:  msg,
		})
	}

	for _, fd := range dirs {
		if fd == nil {
			continue
		}
		for _, d := range fd.All() {
			if !d.AllowedIn(scope) {
				emitScopeError(d.Pos, fmt.Sprintf("directive %q is restricted to runtime and stdlib-patch packages and is forbidden in user packages", d.Raw))
				continue
			}

			switch d.Kind {
			case directive.KindLLGoCdecl, directive.KindLLGoStdcall:
				bindCallConvDirective(fset, pkgPath, spec, d, idx, callConvs, bag)

			case directive.KindLLGoInternalTLS, directive.KindLLGoInternalGLS:
				bindStorageDirective(fset, d, idx, ensureObj, bag)

			case directive.KindLLGoLink, directive.KindGoLinkname:
				bindLinkDirective(fset, spec, d, idx, rawPkg, ensureObj, bag)

			case directive.KindGoExport:
				bindExportDirective(fset, d, idx, ensureObj, bag)

			case directive.KindGoWasmExport:
				bindWasmExportDirective(fset, d, idx, ensureObj, bag)

			case directive.KindGoWasmImport:
				bindWasmImportDirective(fset, d, idx, ensureObj, bag)

			case directive.KindLLGoNonBlocking:
				if fnDecl, ok := d.Target.(*ast.FuncDecl); ok {
					if fn := idx.funcObjByDecl[fnDecl]; fn != nil {
						ensureObj(fn).nonBlocking = true
					}
				}

			case directive.KindGoNoEscape:
				if fnDecl, ok := d.Target.(*ast.FuncDecl); ok {
					if fn := idx.funcObjByDecl[fnDecl]; fn != nil {
						ensureObj(fn).noEscape = true
					}
				}
			}
		}
	}
}

func bindCallConvDirective(
	fset *token.FileSet,
	pkgPath string,
	spec *target.Spec,
	d directive.Directive,
	idx *declIndex,
	callConvs map[typeKey]directive.CallConv,
	bag *diag.Bag,
) {
	cc := directive.CallConvCdecl
	if d.Kind == directive.KindLLGoStdcall {
		cc = directive.CallConvStdcall
	}
	ts, ok := d.Target.(*ast.TypeSpec)
	if !ok || ts == nil {
		return // directive.ParseFile already reported placement error.
	}
	if ts.Assign.IsValid() {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:%s cannot be applied to type alias %q; use a defined `type Name func(...)` declaration", cc, ts.Name.Name),
		})
		return
	}
	if _, isFunc := ts.Type.(*ast.FuncType); !isFunc {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:%s is valid only on named function types (`type %s func(...)`)", cc, ts.Name.Name),
			FixHint:  "for C struct memory layout use `structs.HostLayout`; legacy struct-level `//llgo:cdecl`/`//llgo:type C` are retired in LLGo NewGen (#3337)",
		})
		return
	}
	if ts.TypeParams != nil && ts.TypeParams.NumFields() > 0 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:%s cannot be applied to generic type %q", cc, ts.Name.Name),
		})
		return
	}
	if cc == directive.CallConvStdcall && !spec.IsWindows() {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:stdcall on %q is only supported on Windows targets (current target: %s/%s)", ts.Name.Name, spec.GOOS, spec.GOARCH),
		})
		return
	}

	tn := idx.typeObjBySpec[ts]
	if tn != nil {
		if sig, ok := tn.Type().Underlying().(*gotypes.Signature); ok {
			if cc == directive.CallConvStdcall && sig.Variadic() {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0201",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, d.Pos),
					Message:  fmt.Sprintf("//llgo:stdcall function type %q cannot be variadic", ts.Name.Name),
				})
				return
			}
		}
	}

	key := typeKey{pkgPath: pkgPath, name: ts.Name.Name}
	if prev, exists := callConvs[key]; exists && prev != cc {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("conflicting calling convention directives on type %q (%s vs %s)", ts.Name.Name, prev, cc),
		})
		return
	}
	callConvs[key] = cc
}

func bindStorageDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	sc := StorageTLS
	if d.Kind == directive.KindLLGoInternalGLS {
		sc = StorageGLS
	}
	vs, ok := d.Target.(*ast.ValueSpec)
	if !ok || vs == nil {
		return // directive.ParseFile already reported placement error.
	}
	vars := idx.varObjBySpec[vs]
	if len(vars) != 1 {
		return
	}
	v := vars[0]
	o := ensureObj(v)
	if o.storage != StorageDefault {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0204",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("conflicting or duplicate storage class directive on variable %q (%s vs %s)", v.Name(), o.storage, sc),
		})
		return
	}
	o.storage = sc
}

func bindLinkDirective(
	fset *token.FileSet,
	spec *target.Spec,
	d directive.Directive,
	idx *declIndex,
	rawPkg *gotypes.Package,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	rawObj, fnDecl, varSpec := idx.resolveLinkTarget(d, rawPkg)
	if rawObj == nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("link directive references undeclared local symbol %q", d.LocalName),
		})
		return
	}

	isPullOnly := d.Kind == directive.KindLLGoLink
	isExport := false

	switch o := rawObj.(type) {
	case *gotypes.Func:
		if fnDecl == nil {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0205",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("cannot locate declaration for linked function %q", d.LocalName),
			})
			return
		}
		if isPullOnly && fnDecl.Body == nil {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0205",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("//llgo:link target %q requires a placeholder function body (use //go:linkname for bodyless prototypes)", d.LocalName),
			})
			return
		}
		if d.LinkOrigin == directive.LinkOriginStdcall {
			if !spec.IsWindows() {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0205",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, d.Pos),
					Message:  fmt.Sprintf("stdcall link target %q is only supported on Windows targets (current target: %s/%s)", d.LinkTarget, spec.GOOS, spec.GOARCH),
				})
				return
			}
			if sig, ok := o.Type().(*gotypes.Signature); ok && sig.Variadic() {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0205",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, d.Pos),
					Message:  fmt.Sprintf("stdcall linked function %q cannot be variadic", d.LocalName),
				})
				return
			}
		}
		if !isPullOnly && (d.LinkOrigin == directive.LinkOriginC || d.LinkOrigin == directive.LinkOriginStdcall) && fnDecl.Body != nil {
			isExport = true
		}

	case *gotypes.Var:
		if d.LinkOrigin == directive.LinkOriginStdcall && !spec.IsWindows() {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0205",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("stdcall link target %q is only supported on Windows targets", d.LinkTarget),
			})
			return
		}
		if (d.LinkOrigin == directive.LinkOriginC || d.LinkOrigin == directive.LinkOriginStdcall) && varSpec != nil && len(varSpec.Values) > 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0205",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("external C/stdcall linked variable %q cannot have a Go initializer", d.LocalName),
			})
			return
		}

	default:
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("link directive target %q must be a function, method, or package-level variable", d.LocalName),
		})
		return
	}

	obj := ensureObj(rawObj)
	if obj.hasLink {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("duplicate or conflicting link directive on %q", d.LocalName),
		})
		return
	}

	var llvmSpec *directive.LLVMIntrinsicSpec
	if d.LLVMIntrinsic != nil {
		cp := *d.LLVMIntrinsic
		cp.ImmArgIdx = slices.Clone(d.LLVMIntrinsic.ImmArgIdx)
		llvmSpec = &cp
	}

	obj.hasLink = true
	obj.link = LinkSpec{
		Origin:        d.LinkOrigin,
		TargetSym:     d.LinkTarget,
		Builtin:       d.Builtin,
		LLVMIntrinsic: llvmSpec,
		IsPullOnly:    isPullOnly,
		IsExport:      isExport,
	}
}

func bindExportDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	fnDecl, ok := d.Target.(*ast.FuncDecl)
	if !ok || fnDecl == nil {
		return
	}
	if fnDecl.Recv != nil {
		return // Already reported by directive.ParseFile.
	}
	fn := idx.funcObjByDecl[fnDecl]
	if fn == nil {
		return
	}
	if fnDecl.Body == nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//export function %q must have a function body", fn.Name()),
		})
		return
	}
	obj := ensureObj(fn)
	if obj.hasLink {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("conflicting linkage directive on //export function %q", fn.Name()),
		})
		return
	}
	obj.hasLink = true
	obj.link = LinkSpec{
		Origin:    directive.LinkOriginC,
		TargetSym: d.LinkTarget,
		IsExport:  true,
	}
}

func bindWasmExportDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	fnDecl, ok := d.Target.(*ast.FuncDecl)
	if !ok || fnDecl == nil || fnDecl.Recv != nil {
		return
	}
	fn := idx.funcObjByDecl[fnDecl]
	if fn == nil {
		return
	}
	if fnDecl.Body == nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//go:wasmexport function %q must have a function body", fn.Name()),
		})
		return
	}
	obj := ensureObj(fn)
	if obj.hasLink {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("conflicting linkage directive on //go:wasmexport function %q", fn.Name()),
		})
		return
	}
	obj.hasLink = true
	obj.link = LinkSpec{
		Origin:    directive.LinkOriginGo,
		TargetSym: d.WasmName,
		IsExport:  true,
		WasmName:  d.WasmName,
	}
}

func bindWasmImportDirective(
	fset *token.FileSet,
	d directive.Directive,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
	bag *diag.Bag,
) {
	fnDecl, ok := d.Target.(*ast.FuncDecl)
	if !ok || fnDecl == nil || fnDecl.Recv != nil {
		return
	}
	fn := idx.funcObjByDecl[fnDecl]
	if fn == nil {
		return
	}
	if fnDecl.Body != nil {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//go:wasmimport function %q must not have a function body", fn.Name()),
		})
		return
	}
	obj := ensureObj(fn)
	if obj.hasLink {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0206",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("conflicting linkage directive on //go:wasmimport function %q", fn.Name()),
		})
		return
	}
	obj.hasLink = true
	obj.link = LinkSpec{
		Origin:     directive.LinkOriginGo,
		TargetSym:  d.WasmName,
		IsExport:   false,
		WasmModule: d.WasmModule,
		WasmName:   d.WasmName,
	}
}

func applyCgoCallFlags(
	dirs []*directive.FileDirectives,
	rawPkg *gotypes.Package,
	idx *declIndex,
	ensureObj func(gotypes.Object) *Object,
) {
	var cgoList []*directive.CgoFlags
	for _, fd := range dirs {
		if fd != nil && fd.HasCgo() {
			if cf := fd.CgoFlags(); cf != nil {
				cgoList = append(cgoList, cf)
			}
		}
	}
	if len(cgoList) == 0 {
		return
	}

	applyForFunc := func(fn *gotypes.Func) {
		if fn == nil {
			return
		}
		// Restrict #cgo noescape / #cgo nocallback strictly to foreign C/stdcall linked
		// declarations (matched by external C symbol name) and cmd/cgo `_Cfunc_<sym>`
		// wrappers so ordinary Go functions sharing a C symbol name are never misclassified.
		var candidates []string
		o := ensureObj(fn)
		if o.hasLink && o.link.IsForeign() && o.link.TargetSym != "" {
			candidates = append(candidates, o.link.TargetSym)
		}
		if stripped, ok := strings.CutPrefix(fn.Name(), "_Cfunc_"); ok && stripped != "" {
			candidates = append(candidates, stripped)
		}
		if len(candidates) == 0 {
			return
		}
		for _, cf := range cgoList {
			for _, name := range candidates {
				if cf.IsNoEscape(name) {
					o.noEscape = true
				}
				if cf.IsNoCallback(name) {
					o.noCallback = true
				}
			}
		}
	}

	for fn := range idx.funcDeclByObj {
		applyForFunc(fn)
	}
	if rawPkg != nil && rawPkg.Scope() != nil {
		for _, name := range rawPkg.Scope().Names() {
			if fn, ok := rawPkg.Scope().Lookup(name).(*gotypes.Func); ok {
				applyForFunc(fn)
			}
		}
	}
}

const vaListParamName = "__llgo_va_list"

func isEmptyInterfaceSlice(t gotypes.Type) bool {
	sl, ok := gotypes.Unalias(t).Underlying().(*gotypes.Slice)
	if !ok {
		return false
	}
	iface, ok := gotypes.Unalias(sl.Elem()).Underlying().(*gotypes.Interface)
	return ok && iface.NumMethods() == 0 && iface.NumEmbeddeds() == 0
}

func validateVaListUsage(
	fset *token.FileSet,
	rawPkg *gotypes.Package,
	idx *declIndex,
	objState map[gotypes.Object]*Object,
	sizer *targetSizes,
	bag *diag.Bag,
) {
	checkSig := func(sig *gotypes.Signature, allowCVariadic bool, ownerName string, ownerPos token.Pos) bool {
		if sig == nil || sig.Params() == nil {
			return false
		}
		n := sig.Params().Len()
		validVaList := false
		for i := range n {
			p := sig.Params().At(i)
			if p.Name() != vaListParamName {
				continue
			}
			pos := p.Pos()
			if !pos.IsValid() {
				pos = ownerPos
			}
			if !allowCVariadic {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0205",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("%s parameter is allowed only on C.* linked declarations or //llgo:cdecl function types (not %q)", vaListParamName, ownerName),
				})
				continue
			}
			if i != n-1 || !sig.Variadic() || !isEmptyInterfaceSlice(p.Type()) {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0205",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("%s must be the final variadic parameter with type `...any` on %q", vaListParamName, ownerName),
				})
				continue
			}
			validVaList = true
		}
		return validVaList
	}

	// Sort functions deterministically by position for deterministic diagnostics.
	funcs := make([]*gotypes.Func, 0, len(idx.funcDeclByObj))
	for fn := range idx.funcDeclByObj {
		funcs = append(funcs, fn)
	}
	slices.SortFunc(funcs, func(a, b *gotypes.Func) int {
		if a.Pos() < b.Pos() {
			return -1
		}
		if a.Pos() > b.Pos() {
			return 1
		}
		return strings.Compare(a.Name(), b.Name())
	})
	for _, fn := range funcs {
		sig, ok := fn.Type().(*gotypes.Signature)
		if !ok {
			continue
		}
		o := objState[fn]
		allowC := o != nil && o.hasLink && o.link.Origin == directive.LinkOriginC
		if checkSig(sig, allowC, fn.Name(), fn.Pos()) && o != nil {
			o.link.Variadic = true
		}
	}

	// Check named function types (//llgo:cdecl allows __llgo_va_list ...any; Go/stdcall do not).
	if rawPkg != nil && rawPkg.Scope() != nil {
		for _, name := range rawPkg.Scope().Names() {
			tn, ok := rawPkg.Scope().Lookup(name).(*gotypes.TypeName)
			if !ok {
				continue
			}
			if tn.IsAlias() {
				continue
			}
			sig, ok := tn.Type().Underlying().(*gotypes.Signature)
			if !ok {
				continue
			}
			allowC := sizer.callConvOf(tn.Type()) == directive.CallConvCdecl
			checkSig(sig, allowC, tn.Name(), tn.Pos())
		}
	}
}

// checkCallConvUsage enforces calling-convention agreement and rejects capturing Go
// closures across assignments, conversions, calls, returns, channel sends, and composite
// literals. Note on interface boxing and type assertions (`any(v).(CB)` / `case CB:`):
// because every native function type is a distinct defined named type (`type CB func(...)`),
// Go's dynamic RTTI check guarantees `i.(CB)` succeeds ONLY when `i` actually holds a `CB`
// (already validated at boxing time) and never succeeds for an unnamed Go `func(...)` value;
// conversely, comma-ok and single-value assertions whose static result flows across Go <->
// native boundaries (e.g. `cb, ok = i.(func(...))` or `var g func(...) = i.(CB)`) are caught
// by the assignment / declaration checks below.
func checkCallConvUsage(
	fset *token.FileSet,
	files []*ast.File,
	info *gotypes.Info,
	rawPkg *gotypes.Package,
	sizer *targetSizes,
	objState map[gotypes.Object]*Object,
	bag *diag.Bag,
) {
	checkExprAssign := func(dstType gotypes.Type, srcExpr ast.Expr, srcType gotypes.Type) {
		if dstType == nil || srcExpr == nil {
			return
		}
		dstU := gotypes.Unalias(dstType)
		if _, isSig := dstU.Underlying().(*gotypes.Signature); !isSig {
			return
		}
		dstCC := sizer.callConvOf(dstU)

		// Untyped nil is assignable to any function calling convention.
		if srcType != nil {
			if b, ok := srcType.(*gotypes.Basic); ok && b.Kind() == gotypes.UntypedNil {
				return
			}
		}

		e := ast.Unparen(srcExpr)
		if dstCC.IsNative() {
			switch x := e.(type) {
			case *ast.FuncLit:
				if funcLitCaptures(x, info, rawPkg) {
					bag.Add(diag.Diagnostic{
						Code:     "LLGO0202",
						Severity: diag.SeverityError,
						Span:     spanFromPos(fset, x.Pos()),
						Message:  fmt.Sprintf("capturing Go closure cannot be assigned or converted to native %s function type %s", dstCC, dstType),
					})
				}
				return

			case *ast.Ident:
				if fn, ok := info.Uses[x].(*gotypes.Func); ok && fn != nil {
					if fnCC, ok := linkedFuncNativeCC(fn, objState); ok && fnCC != dstCC {
						bag.Add(diag.Diagnostic{
							Code:     "LLGO0202",
							Severity: diag.SeverityError,
							Span:     spanFromPos(fset, x.Pos()),
							Message:  fmt.Sprintf("calling convention mismatch: cannot use %s function %q as %s function type %s", fnCC, fn.Name(), dstCC, dstType),
						})
					}
					return
				}

			case *ast.SelectorExpr:
				if sel, isSel := info.Selections[x]; isSel {
					if sel.Kind() == gotypes.MethodVal {
						bag.Add(diag.Diagnostic{
							Code:     "LLGO0202",
							Severity: diag.SeverityError,
							Span:     spanFromPos(fset, x.Pos()),
							Message:  fmt.Sprintf("bound method value %q captures receiver and cannot be used as native %s function type %s", x.Sel.Name, dstCC, dstType),
						})
						return
					}
					if sel.Kind() == gotypes.MethodExpr {
						return
					}
				} else if fn, ok := info.Uses[x.Sel].(*gotypes.Func); ok && fn != nil {
					if fnCC, ok := linkedFuncNativeCC(fn, objState); ok && fnCC != dstCC {
						bag.Add(diag.Diagnostic{
							Code:     "LLGO0202",
							Severity: diag.SeverityError,
							Span:     spanFromPos(fset, x.Pos()),
							Message:  fmt.Sprintf("calling convention mismatch: cannot use %s function %q as %s function type %s", fnCC, fn.Name(), dstCC, dstType),
						})
					}
					return
				}
			}

			srcCC := sizer.callConvOf(srcType)
			if srcCC != dstCC {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0202",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, srcExpr.Pos()),
					Message:  fmt.Sprintf("calling convention mismatch: cannot use %s function value as %s function type %s", srcCC, dstCC, dstType),
				})
			}
			return
		}

		// Destination is ordinary Go func: reject native cdecl/stdcall values.
		srcCC := sizer.callConvOf(srcType)
		if srcCC.IsNative() {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0202",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, srcExpr.Pos()),
				Message:  fmt.Sprintf("calling convention mismatch: cannot use native %s function value as Go function type %s", srcCC, dstType),
			})
		}
	}

	exprType := func(e ast.Expr) gotypes.Type {
		if tv, ok := info.Types[e]; ok {
			return tv.Type
		}
		return nil
	}

	checkMultiAssign := func(lhsTypes []gotypes.Type, rhs []ast.Expr) {
		if len(rhs) == 1 && len(lhsTypes) > 1 {
			if tup, ok := exprType(rhs[0]).(*gotypes.Tuple); ok && tup.Len() == len(lhsTypes) {
				for i, lt := range lhsTypes {
					checkExprAssign(lt, rhs[0], tup.At(i).Type())
				}
			}
			return
		}
		n := min(len(lhsTypes), len(rhs))
		for i := range n {
			checkExprAssign(lhsTypes[i], rhs[i], exprType(rhs[i]))
		}
	}

	var sigStack []*gotypes.Signature
	for _, f := range files {
		if f == nil {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			switch x := n.(type) {
			case *ast.FuncDecl:
				var sig *gotypes.Signature
				if x.Name != nil {
					if fn, ok := info.Defs[x.Name].(*gotypes.Func); ok && fn != nil {
						sig, _ = fn.Type().(*gotypes.Signature)
					}
				}
				if x.Body != nil {
					sigStack = append(sigStack, sig)
					ast.Inspect(x.Body, func(sub ast.Node) bool {
						return walkCallConvNode(sub, &sigStack, info, exprType, checkExprAssign, checkMultiAssign)
					})
					sigStack = sigStack[:len(sigStack)-1]
				}
				return false

			case *ast.ValueSpec:
				if x.Type != nil && len(x.Values) > 0 {
					dt := exprType(x.Type)
					lhs := make([]gotypes.Type, len(x.Names))
					for i := range lhs {
						lhs[i] = dt
					}
					checkMultiAssign(lhs, x.Values)
				}
				return true
			}
			return walkCallConvNode(n, &sigStack, info, exprType, checkExprAssign, checkMultiAssign)
		})
	}
}

func walkCallConvNode(
	n ast.Node,
	sigStack *[]*gotypes.Signature,
	info *gotypes.Info,
	exprType func(ast.Expr) gotypes.Type,
	checkExprAssign func(gotypes.Type, ast.Expr, gotypes.Type),
	checkMultiAssign func([]gotypes.Type, []ast.Expr),
) bool {
	if n == nil {
		return false
	}
	switch x := n.(type) {
	case *ast.FuncLit:
		sig, _ := exprType(x).(*gotypes.Signature)
		if x.Body != nil {
			*sigStack = append(*sigStack, sig)
			ast.Inspect(x.Body, func(sub ast.Node) bool {
				return walkCallConvNode(sub, sigStack, info, exprType, checkExprAssign, checkMultiAssign)
			})
			*sigStack = (*sigStack)[:len(*sigStack)-1]
		}
		return false

	case *ast.AssignStmt:
		if x.Tok == token.ASSIGN {
			lhs := make([]gotypes.Type, len(x.Lhs))
			for i, l := range x.Lhs {
				lhs[i] = exprType(l)
			}
			checkMultiAssign(lhs, x.Rhs)
		}

	case *ast.ValueSpec:
		if x.Type != nil && len(x.Values) > 0 {
			dt := exprType(x.Type)
			lhs := make([]gotypes.Type, len(x.Names))
			for i := range lhs {
				lhs[i] = dt
			}
			checkMultiAssign(lhs, x.Values)
		}

	case *ast.ReturnStmt:
		if len(*sigStack) > 0 && len(x.Results) > 0 {
			sig := (*sigStack)[len(*sigStack)-1]
			if sig != nil && sig.Results() != nil {
				res := make([]gotypes.Type, sig.Results().Len())
				for i := range res {
					res[i] = sig.Results().At(i).Type()
				}
				checkMultiAssign(res, x.Results)
			}
		}

	case *ast.SendStmt:
		if ct, ok := exprType(x.Chan).(*gotypes.Chan); ok {
			checkExprAssign(ct.Elem(), x.Value, exprType(x.Value))
		} else if t := exprType(x.Chan); t != nil {
			if ct, ok := t.Underlying().(*gotypes.Chan); ok {
				checkExprAssign(ct.Elem(), x.Value, exprType(x.Value))
			}
		}

	case *ast.CompositeLit:
		lt := exprType(x)
		if lt == nil {
			return true
		}
		switch ut := lt.Underlying().(type) {
		case *gotypes.Struct:
			for i, elt := range x.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if keyId, ok := kv.Key.(*ast.Ident); ok {
						for fi := range ut.NumFields() {
							if ut.Field(fi).Name() == keyId.Name {
								checkExprAssign(ut.Field(fi).Type(), kv.Value, exprType(kv.Value))
								break
							}
						}
					}
				} else if i < ut.NumFields() {
					checkExprAssign(ut.Field(i).Type(), elt, exprType(elt))
				}
			}
		case *gotypes.Slice:
			for _, elt := range x.Elts {
				val := elt
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					val = kv.Value
				}
				checkExprAssign(ut.Elem(), val, exprType(val))
			}
		case *gotypes.Array:
			for _, elt := range x.Elts {
				val := elt
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					val = kv.Value
				}
				checkExprAssign(ut.Elem(), val, exprType(val))
			}
		case *gotypes.Map:
			for _, elt := range x.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					checkExprAssign(ut.Key(), kv.Key, exprType(kv.Key))
					checkExprAssign(ut.Elem(), kv.Value, exprType(kv.Value))
				}
			}
		}

	case *ast.CallExpr:
		ftv, ok := info.Types[x.Fun]
		if !ok {
			return true
		}
		if ftv.IsType() {
			if len(x.Args) == 1 {
				checkExprAssign(ftv.Type, x.Args[0], exprType(x.Args[0]))
			}
			return true
		}
		sig, ok := ftv.Type.Underlying().(*gotypes.Signature)
		if !ok || sig.Params() == nil {
			return true
		}
		nParams := sig.Params().Len()
		if nParams == 0 {
			return true
		}
		if len(x.Args) == 1 && nParams > 1 {
			if tup, ok := exprType(x.Args[0]).(*gotypes.Tuple); ok && tup.Len() == nParams {
				for i := range nParams {
					checkExprAssign(sig.Params().At(i).Type(), x.Args[0], tup.At(i).Type())
				}
				return true
			}
		}
		for i, arg := range x.Args {
			var pType gotypes.Type
			if sig.Variadic() && i >= nParams-1 {
				lastParam := sig.Params().At(nParams - 1).Type()
				if x.Ellipsis.IsValid() && i == nParams-1 {
					pType = lastParam
				} else if sl, ok := lastParam.Underlying().(*gotypes.Slice); ok {
					pType = sl.Elem()
				}
			} else if i < nParams {
				pType = sig.Params().At(i).Type()
			}
			if pType != nil {
				checkExprAssign(pType, arg, exprType(arg))
			}
		}
	}
	return true
}

func linkedFuncNativeCC(fn *gotypes.Func, objState map[gotypes.Object]*Object) (directive.CallConv, bool) {
	o := objState[fn]
	if o == nil || !o.hasLink {
		return directive.CallConvGo, false
	}
	switch o.link.Origin {
	case directive.LinkOriginC:
		return directive.CallConvCdecl, true
	case directive.LinkOriginStdcall:
		return directive.CallConvStdcall, true
	default:
		return directive.CallConvGo, false
	}
}

func funcLitCaptures(lit *ast.FuncLit, info *gotypes.Info, rawPkg *gotypes.Package) bool {
	if lit == nil || lit.Body == nil || info == nil {
		return false
	}
	litScope := info.Scopes[lit.Type]
	if litScope == nil {
		return false
	}
	var pkgScope *gotypes.Scope
	if rawPkg != nil {
		pkgScope = rawPkg.Scope()
	}
	captured := false
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		if captured || n == nil {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		v, ok := info.Uses[id].(*gotypes.Var)
		if !ok || v == nil {
			return true
		}
		parent := v.Parent()
		if parent == nil || parent == pkgScope {
			return true
		}
		if v.Pkg() != nil && parent == v.Pkg().Scope() {
			return true
		}
		for sc := parent; sc != nil; sc = sc.Parent() {
			if sc == litScope {
				return true
			}
		}
		captured = true
		return false
	})
	return captured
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
