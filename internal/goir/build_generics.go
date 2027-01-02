package goir

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"slices"

	"github.com/xgo-dev/llgo/types"
)

type extGenericDecl struct {
	fn   *gotypes.Func
	decl *ast.FuncDecl
}

type extGenericUnit struct {
	pkgPath       string
	goVersion     string
	fset          *token.FileSet
	info          *gotypes.Info
	fileByTokFile map[*token.File]*ast.File
	decls         map[string]extGenericDecl
}

type pkgMapImporter struct {
	pkgs map[string]*gotypes.Package
}

func (p *pkgMapImporter) Import(path string) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	if pkg, ok := p.pkgs[path]; ok && pkg != nil {
		return pkg, nil
	}
	return nil, fmt.Errorf("goir: imported package %q not found while instantiating generic body", path)
}

func collectImportedPackages(root *gotypes.Package) map[string]*gotypes.Package {
	out := make(map[string]*gotypes.Package)
	if root == nil {
		return out
	}
	var walk func(p *gotypes.Package)
	walk = func(p *gotypes.Package) {
		if p == nil || p == gotypes.Unsafe {
			return
		}
		path := p.Path()
		if path != "" {
			if _, seen := out[path]; seen {
				return
			}
			out[path] = p
		}
		for _, imp := range p.Imports() {
			walk(imp)
		}
	}
	for _, imp := range root.Imports() {
		walk(imp)
	}
	return out
}

func hasObjectLLGoMeta(o *types.Object) bool {
	if o == nil {
		return false
	}
	if _, hasLink := o.LinkSpec(); hasLink {
		return true
	}
	return o.StorageClass() != types.StorageDefault ||
		o.IsNonBlocking() || o.IsNoEscape() || o.IsNoCallback() || o.IsUintptrEscapes() ||
		o.IsWeak() || o.IsNoInterface()
}

// lookupObject resolves LLGo object metadata for obj, falling back to the
// canonical imported *gotypes.Package when obj belongs to a re-parsed external
// generic source unit.
func (b *pkgBuilder) lookupObject(obj gotypes.Object) *types.Object {
	if obj == nil {
		return nil
	}
	direct := b.tpkg.Object(obj)
	if hasObjectLLGoMeta(direct) {
		return direct
	}
	if obj.Pkg() == nil || obj.Pkg() == b.rawPkg {
		return direct
	}
	canonPkg := b.importedPkgs[obj.Pkg().Path()]
	if canonPkg == nil || canonPkg == obj.Pkg() || canonPkg.Scope() == nil {
		return direct
	}
	switch o := obj.(type) {
	case *gotypes.Func:
		orig := o.Origin()
		sig, _ := orig.Type().(*gotypes.Signature)
		if sig != nil && sig.Recv() != nil {
			rt := gotypes.Unalias(sig.Recv().Type())
			if ptr, ok := rt.(*gotypes.Pointer); ok {
				rt = gotypes.Unalias(ptr.Elem())
			}
			if named, ok := rt.(*gotypes.Named); ok && named.Obj() != nil {
				if tn, ok := canonPkg.Scope().Lookup(named.Obj().Name()).(*gotypes.TypeName); ok {
					if cn, ok := tn.Type().(*gotypes.Named); ok {
						for i := range cn.NumMethods() {
							if m := cn.Method(i); m.Name() == orig.Name() {
								return b.tpkg.Object(m)
							}
						}
					}
				}
			}
		} else if co := canonPkg.Scope().Lookup(orig.Name()); co != nil {
			return b.tpkg.Object(co)
		}
	case *gotypes.Var:
		if co := canonPkg.Scope().Lookup(o.Name()); co != nil {
			return b.tpkg.Object(co)
		}
	}
	return direct
}

func genericDeclKey(fn *gotypes.Func) string {
	if fn == nil {
		return ""
	}
	orig := fn.Origin()
	sig, _ := orig.Type().(*gotypes.Signature)
	if sig != nil && sig.Recv() != nil {
		rt := gotypes.Unalias(sig.Recv().Type())
		if ptr, ok := rt.(*gotypes.Pointer); ok {
			rt = gotypes.Unalias(ptr.Elem())
		}
		if named, ok := rt.(*gotypes.Named); ok && named.Obj() != nil {
			return "method:" + named.Obj().Name() + "." + orig.Name()
		}
	}
	return "func:" + orig.Name()
}

func (b *pkgBuilder) resolveExternalGenericDecl(orig *gotypes.Func) (*gotypes.Func, *ast.FuncDecl, *extGenericUnit, bool) {
	if orig == nil || orig.Pkg() == nil {
		return nil, nil, nil, false
	}
	pkgPath := orig.Pkg().Path()
	if pkgPath == "" {
		return nil, nil, nil, false
	}
	unit, ok := b.extGenericUnits[pkgPath]
	if !ok {
		if b.extGenericFailed[pkgPath] {
			return nil, nil, nil, false
		}
		var gp *types.GenericPackage
		if b.cfg.GenericSourceProvider != nil {
			if provided, found := b.cfg.GenericSourceProvider(pkgPath); found && provided != nil && len(provided.Files) > 0 {
				gp = provided
			}
		}
		if gp == nil {
			if fromExport, found := b.tpkg.GenericPackage(pkgPath); found && fromExport != nil && len(fromExport.Files) > 0 {
				gp = fromExport
			}
		}
		if gp == nil {
			b.extGenericFailed[pkgPath] = true
			return nil, nil, nil, false
		}
		loaded, err := b.loadExternalGenericUnit(gp)
		if err != nil {
			b.extGenericFailed[pkgPath] = true
			if b.extGenericErr == nil {
				b.extGenericErr = err
			}
			return nil, nil, nil, false
		}
		unit = loaded
		b.extGenericUnits[pkgPath] = unit
	}
	ed, found := unit.decls[genericDeclKey(orig)]
	if !found || ed.decl == nil || ed.decl.Body == nil {
		return nil, nil, nil, false
	}
	return ed.fn, ed.decl, unit, true
}

func (b *pkgBuilder) loadExternalGenericUnit(gp *types.GenericPackage) (*extGenericUnit, error) {
	fset := token.NewFileSet()
	parsedFiles := make([]*ast.File, 0, len(gp.Files))
	fileByTokFile := make(map[*token.File]*ast.File, len(gp.Files))
	for _, gf := range gp.Files {
		f, err := parser.ParseFile(fset, gf.Name, gf.Source, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("goir: parse generic body for %q (%s): %w", gp.PkgPath, gf.Name, err)
		}
		parsedFiles = append(parsedFiles, f)
		if f.Pos().IsValid() {
			if tf := fset.File(f.Pos()); tf != nil {
				fileByTokFile[tf] = f
			}
		}
	}
	info := &gotypes.Info{
		Types:        make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:    make(map[*ast.Ident]gotypes.Instance),
		Defs:         make(map[*ast.Ident]gotypes.Object),
		Uses:         make(map[*ast.Ident]gotypes.Object),
		Implicits:    make(map[ast.Node]gotypes.Object),
		Selections:   make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:       make(map[ast.Node]*gotypes.Scope),
		FileVersions: make(map[*ast.File]string, len(parsedFiles)),
	}
	goVer := gp.GoVersion
	if goVer == "" {
		if impPkg := b.importedPkgs[gp.PkgPath]; impPkg != nil {
			goVer = impPkg.GoVersion()
		}
	}
	conf := gotypes.Config{
		Importer:  &pkgMapImporter{pkgs: b.importedPkgs},
		Sizes:     b.tpkg.Sizes(),
		GoVersion: goVer,
	}
	if _, err := conf.Check(gp.PkgPath, fset, parsedFiles, info); err != nil {
		return nil, fmt.Errorf("goir: type-check generic body for %q: %w", gp.PkgPath, err)
	}
	decls := make(map[string]extGenericDecl)
	extGen := 0
	indexExtLocal := func(root ast.Node) {
		if root == nil {
			return
		}
		ast.Inspect(root, func(n ast.Node) bool {
			if fl, ok := n.(*ast.FuncLit); ok && fl.Body != nil {
				b.indexedLocalTypes[fl.Body] = true
				return true
			}
			ts, ok := n.(*ast.TypeSpec)
			if !ok || ts.Name == nil || ts.Assign.IsValid() {
				return true
			}
			if tn, ok := info.Defs[ts.Name].(*gotypes.TypeName); ok && tn != nil {
				if _, exists := b.localNamedScope[tn]; exists {
					return true
				}
				extGen++
				b.localNamedGen[tn] = extGen
				b.localNamedScope[tn] = formatLocalTypeName(gp.PkgPath, tn.Name(), nil, nil, extGen)
			}
			return true
		})
	}
	for _, f := range parsedFiles {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Body != nil {
					b.indexedLocalTypes[d.Body] = true
					indexExtLocal(d.Body)
				}
				if d.Name == nil || d.Body == nil {
					continue
				}
				if fn, ok := info.Defs[d.Name].(*gotypes.Func); ok && fn != nil {
					decls[genericDeclKey(fn)] = extGenericDecl{fn: fn, decl: d}
				}
			case *ast.GenDecl:
				if d.Tok != token.VAR {
					continue
				}
				for _, spec := range d.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						for _, valExpr := range vs.Values {
							indexExtLocal(valExpr)
						}
					}
				}
			}
		}
	}
	return &extGenericUnit{
		pkgPath:       gp.PkgPath,
		goVersion:     goVer,
		fset:          fset,
		info:          info,
		fileByTokFile: fileByTokFile,
		decls:         decls,
	}, nil
}

func (b *pkgBuilder) drainInstQueue(start int) error {
	for i := start; ; {
		if err := b.materializeStaticInitFuncs(); err != nil {
			return err
		}
		if i >= len(b.instQueue) {
			break
		}
		inst := b.instQueue[i]
		i++
		if b.pkg.Func(inst.sym).IsDefined() {
			continue
		}
		if err := b.buildGenericInst(inst); err != nil {
			return err
		}
	}
	return b.extGenericErr
}

func (b *pkgBuilder) enqueueGenericFuncOrExternal(orig *gotypes.Func, targs []gotypes.Type, sig *gotypes.Signature) (string, bool) {
	if orig == nil || len(targs) == 0 || sig == nil {
		return "", false
	}
	for _, ta := range targs {
		if containsUninstantiatedTypeParam(ta, nil) {
			return "", false
		}
	}
	if decl := b.genericDecls[orig]; decl != nil {
		return b.enqueueGenericInst(orig, decl, nil, targs, sig, true), true
	}
	if extFn, extDecl, unit, ok := b.resolveExternalGenericDecl(orig); ok {
		return b.enqueueGenericInst(extFn, extDecl, unit, targs, sig, true), true
	}
	return b.instantiatedFuncSym(orig, targs), false
}

func (b *pkgBuilder) enqueueGenericInst(
	orig *gotypes.Func,
	decl *ast.FuncDecl,
	unit *extGenericUnit,
	targs []gotypes.Type,
	sig *gotypes.Signature,
	linkOnce bool,
) string {
	sym := b.instantiatedFuncSym(orig, targs)
	if !b.instQueued[sym] {
		b.instQueued[sym] = true
		pi := pendingInst{
			sym:      sym,
			origFunc: orig,
			decl:     decl,
			typeArgs: slices.Clone(targs),
			sig:      sig,
			linkOnce: linkOnce,
		}
		if unit != nil {
			pi.info = unit.info
			pi.fset = unit.fset
			pi.fileByTokFile = unit.fileByTokFile
			pi.goVersion = unit.goVersion
			pi.isExternal = true
		}
		b.instQueue = append(b.instQueue, pi)
	}
	return sym
}

func (b *pkgBuilder) enqueueBoxedGenericMethods(concreteGoT gotypes.Type) {
	if concreteGoT == nil || containsUninstantiatedTypeParam(concreteGoT, nil) {
		return
	}
	mset := gotypes.NewMethodSet(concreteGoT)
	for i := range mset.Len() {
		fn, ok := mset.At(i).Obj().(*gotypes.Func)
		if !ok || fn == nil || b.isNoInterfaceFunc(fn) {
			continue
		}
		orig := fn.Origin()
		origSig, _ := orig.Type().(*gotypes.Signature)
		if origSig == nil || origSig.RecvTypeParams().Len() == 0 || origSig.TypeParams().Len() > 0 {
			continue
		}
		instSig, ok := fn.Type().(*gotypes.Signature)
		if !ok || instSig.Recv() == nil {
			continue
		}
		rt := gotypes.Unalias(instSig.Recv().Type())
		if ptr, ok := rt.(*gotypes.Pointer); ok {
			rt = gotypes.Unalias(ptr.Elem())
		}
		named, ok := rt.(*gotypes.Named)
		if !ok || named.TypeArgs().Len() == 0 {
			continue
		}
		targs := make([]gotypes.Type, named.TypeArgs().Len())
		for j := range named.TypeArgs().Len() {
			targs[j] = named.TypeArgs().At(j)
		}
		b.enqueueGenericFuncOrExternal(orig, targs, instSig)
	}
}

func classifyTypeParamConstraint(tp *gotypes.TypeParam, tpIdx map[*gotypes.TypeParam]int, nTP int) tpShapeCaps {
	iface, ok := gotypes.Unalias(tp.Constraint()).Underlying().(*gotypes.Interface)
	if !ok {
		return tpShapeCaps{role: tpRoleNone}
	}
	if iface.NumMethods() > 0 {
		return tpShapeCaps{role: tpRoleNone}
	}
	if iface.Empty() {
		return tpShapeCaps{role: tpRoleOpaque}
	}
	if iface.IsComparable() && iface.NumEmbeddeds() == 0 {
		return tpShapeCaps{role: tpRoleOpaque, usesEq: true}
	}
	if iface.IsComparable() {
		return tpShapeCaps{role: tpRoleOpaque, usesEq: true, usesOrdered: true}
	}
	return tpShapeCaps{role: tpRoleNone}
}

func matchSliceOfTypeParamConstraint(tp *gotypes.TypeParam, tpIdx map[*gotypes.TypeParam]int) (int, bool) {
	iface, ok := gotypes.Unalias(tp.Constraint()).Underlying().(*gotypes.Interface)
	if !ok || iface.NumMethods() > 0 || iface.NumEmbeddeds() != 1 {
		return -1, false
	}
	emb := iface.EmbeddedType(0)
	if u, ok := emb.(*gotypes.Union); ok && u.Len() == 1 {
		emb = u.Term(0).Type()
	}
	if sl, ok := gotypes.Unalias(emb).(*gotypes.Slice); ok {
		if etp, ok := gotypes.Unalias(sl.Elem()).(*gotypes.TypeParam); ok {
			if idx, found := tpIdx[etp]; found {
				return idx, true
			}
		}
	}
	return -1, false
}

func isSafeSliceTPConvert(srcT, dstT gotypes.Type, tpIdx map[*gotypes.TypeParam]int, caps []tpShapeCaps) bool {
	if srcT == nil || dstT == nil {
		return false
	}
	checkPair := func(a, c gotypes.Type) bool {
		tp, okA := gotypes.Unalias(a).(*gotypes.TypeParam)
		sl, okC := gotypes.Unalias(c).(*gotypes.Slice)
		if !okA || !okC {
			return false
		}
		idx, ok := tpIdx[tp]
		if !ok || caps[idx].role != tpRoleSliceOf {
			return false
		}
		etp, okE := gotypes.Unalias(sl.Elem()).(*gotypes.TypeParam)
		return okE && tpIdx[etp] == caps[idx].elemTPIdx
	}
	return checkPair(srcT, dstT) || checkPair(dstT, srcT)
}

func typeParamMask(t gotypes.Type, tpIdx map[*gotypes.TypeParam]int, seen map[gotypes.Type]bool) uint64 {
	if t == nil {
		return 0
	}
	u := gotypes.Unalias(t)
	if seen[u] {
		return 0
	}
	switch x := u.(type) {
	case *gotypes.TypeParam:
		if idx, ok := tpIdx[x]; ok && idx < 64 {
			return uint64(1) << uint(idx)
		}
	case *gotypes.Pointer:
		return typeParamMask(x.Elem(), tpIdx, seen)
	case *gotypes.Slice:
		return typeParamMask(x.Elem(), tpIdx, seen)
	case *gotypes.Array:
		return typeParamMask(x.Elem(), tpIdx, seen)
	case *gotypes.Chan:
		return typeParamMask(x.Elem(), tpIdx, seen)
	case *gotypes.Map:
		return typeParamMask(x.Key(), tpIdx, seen) | typeParamMask(x.Elem(), tpIdx, seen)
	case *gotypes.Signature:
		return typeParamMask(x.Params(), tpIdx, seen) | typeParamMask(x.Results(), tpIdx, seen)
	case *gotypes.Tuple:
		var m uint64
		for i := range x.Len() {
			m |= typeParamMask(x.At(i).Type(), tpIdx, seen)
		}
		return m
	case *gotypes.Struct:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		var m uint64
		for i := range x.NumFields() {
			m |= typeParamMask(x.Field(i).Type(), tpIdx, seen)
		}
		return m
	case *gotypes.Interface:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		var m uint64
		for i := range x.NumMethods() {
			m |= typeParamMask(x.Method(i).Type(), tpIdx, seen)
		}
		for i := range x.NumEmbeddeds() {
			m |= typeParamMask(x.EmbeddedType(i), tpIdx, seen)
		}
		return m
	case *gotypes.Union:
		var m uint64
		for i := range x.Len() {
			m |= typeParamMask(x.Term(i).Type(), tpIdx, seen)
		}
		return m
	case *gotypes.Named:
		if x.TypeArgs().Len() == 0 {
			return 0
		}
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		var m uint64
		for i := range x.TypeArgs().Len() {
			m |= typeParamMask(x.TypeArgs().At(i), tpIdx, seen)
		}
		return m
	}
	return 0
}

func unpackShapeExprTypes(exprs []ast.Expr, exprType func(ast.Expr) gotypes.Type) []gotypes.Type {
	if len(exprs) == 1 {
		if tup, ok := exprType(exprs[0]).(*gotypes.Tuple); ok {
			out := make([]gotypes.Type, tup.Len())
			for i := range tup.Len() {
				out[i] = tup.At(i).Type()
			}
			return out
		}
	}
	out := make([]gotypes.Type, len(exprs))
	for i, e := range exprs {
		out[i] = exprType(e)
	}
	return out
}

func checkCompositeLitShapeAssign(
	cl *ast.CompositeLit,
	info *gotypes.Info,
	exprType func(ast.Expr) gotypes.Type,
	checkAssign func(srcT, dstT gotypes.Type),
	forbidExpr func(ast.Expr),
) {
	litT := exprType(cl)
	if litT == nil {
		return
	}
	u := gotypes.Unalias(litT).Underlying()
	if ptr, ok := u.(*gotypes.Pointer); ok {
		u = gotypes.Unalias(ptr.Elem()).Underlying()
	}
	switch c := u.(type) {
	case *gotypes.Slice:
		elemT := c.Elem()
		for _, elt := range cl.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				checkAssign(exprType(kv.Value), elemT)
			} else {
				checkAssign(exprType(elt), elemT)
			}
		}
	case *gotypes.Array:
		elemT := c.Elem()
		for _, elt := range cl.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				checkAssign(exprType(kv.Value), elemT)
			} else {
				checkAssign(exprType(elt), elemT)
			}
		}
	case *gotypes.Map:
		kT, vT := c.Key(), c.Elem()
		for _, elt := range cl.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				checkAssign(exprType(kv.Key), kT)
				checkAssign(exprType(kv.Value), vT)
			}
		}
	case *gotypes.Struct:
		for i, elt := range cl.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if id, okID := kv.Key.(*ast.Ident); okID {
					if f, okF := info.Uses[id].(*gotypes.Var); okF && f != nil {
						checkAssign(exprType(kv.Value), f.Type())
						continue
					}
				}
				forbidExpr(kv.Value)
			} else if i < c.NumFields() {
				checkAssign(exprType(elt), c.Field(i).Type())
			}
		}
	}
}

func rangeKeyValTypes(
	xType gotypes.Type,
	sig *gotypes.Signature,
	tpIdx map[*gotypes.TypeParam]int,
	caps []tpShapeCaps,
) (keyT, valT gotypes.Type) {
	if xType == nil {
		return nil, nil
	}
	u := gotypes.Unalias(xType)
	if tp, isTP := u.(*gotypes.TypeParam); isTP {
		if idx, ok := tpIdx[tp]; ok && caps[idx].role == tpRoleSliceOf && caps[idx].elemTPIdx >= 0 {
			return gotypes.Typ[gotypes.Int], sig.TypeParams().At(caps[idx].elemTPIdx)
		}
		return nil, nil
	}
	switch c := u.Underlying().(type) {
	case *gotypes.Slice:
		return gotypes.Typ[gotypes.Int], c.Elem()
	case *gotypes.Array:
		return gotypes.Typ[gotypes.Int], c.Elem()
	case *gotypes.Pointer:
		if arr, ok := gotypes.Unalias(c.Elem()).Underlying().(*gotypes.Array); ok {
			return gotypes.Typ[gotypes.Int], arr.Elem()
		}
	case *gotypes.Map:
		return c.Key(), c.Elem()
	case *gotypes.Chan:
		return c.Elem(), nil
	case *gotypes.Signature:
		if c.Params().Len() == 1 {
			if ySig, ok := gotypes.Unalias(c.Params().At(0).Type()).Underlying().(*gotypes.Signature); ok {
				if ySig.Params().Len() >= 1 {
					keyT = ySig.Params().At(0).Type()
				}
				if ySig.Params().Len() >= 2 {
					valT = ySig.Params().At(1).Type()
				}
			}
		}
	}
	return keyT, valT
}
