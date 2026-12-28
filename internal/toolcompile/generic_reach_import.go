package toolcompile

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/types"
)

func computeRelevantGenericPkgs(tpkg *types.Package, match func(*types.GenericPackage) bool) map[string]bool {
	gps := tpkg.GenericPackages()
	if len(gps) == 0 {
		return nil
	}
	if match == nil {
		out := make(map[string]bool, len(gps))
		for p := range gps {
			out[p] = true
		}
		return out
	}
	rel := make(map[string]bool)
	for p, gp := range gps {
		if match(gp) {
			rel[p] = true
		}
	}
	if len(rel) == 0 {
		return nil
	}
	for changed := true; changed; {
		changed = false
		for p, gp := range gps {
			if rel[p] || gp == nil {
				continue
			}
			for _, imp := range gp.Imports {
				if rel[imp] {
					rel[p] = true
					changed = true
					break
				}
			}
		}
	}
	return rel
}

func (w *genericReachWalker) resolveEntry(origin *gotypes.Func) (genericFuncEntry, bool, bool) {
	if origin == nil {
		return genericFuncEntry{}, false, false
	}
	pkgPath := ""
	if origin.Pkg() != nil {
		pkgPath = origin.Pkg().Path()
	}
	k := makeFuncReachKey(origin, pkgPath)
	if ent, ok := w.localFuncs[k]; ok {
		return ent, true, true
	}
	if w.tpkg == nil || pkgPath == "" || !w.pkgRelevant[pkgPath] {
		return genericFuncEntry{}, false, false
	}
	cache := w.loadImportedGenericPkg(pkgPath)
	if cache == nil {
		return genericFuncEntry{}, false, false
	}
	ent, ok := cache.funcs[k]
	return ent, false, ok
}

func (w *genericReachWalker) loadImportedGenericPkg(pkgPath string) *importedGenericCache {
	if c, ok := w.imported[pkgPath]; ok {
		return c
	}
	c := &importedGenericCache{loaded: true, funcs: make(map[funcReachKey]genericFuncEntry)}
	w.imported[pkgPath] = c

	gp, ok := w.tpkg.GenericPackage(pkgPath)
	if !ok || gp == nil || len(gp.Files) == 0 {
		return c
	}
	if w.importByPth == nil {
		w.importByPth = collectTransitiveImports(w.tpkg.GoPackage())
	}
	gpFset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(gp.Files))
	for _, gf := range gp.Files {
		af, err := goparser.ParseFile(gpFset, gf.Name, gf.Source, 0)
		if err != nil || af == nil {
			return c
		}
		astFiles = append(astFiles, af)
	}
	gpInfo := newTypesInfo(len(astFiles))
	conf := gotypes.Config{
		Importer:  &pkgMapImporter{byPath: w.importByPth, fallback: w.fallbackImp},
		Sizes:     w.tpkg.Sizes(),
		GoVersion: gp.GoVersion,
		Error:     func(error) {},
	}
	if _, err := conf.Check(pkgPath, gpFset, astFiles, gpInfo); err != nil {
		return c
	}
	for _, af := range astFiles {
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Body == nil || !isGenericFuncDecl(fn) {
				continue
			}
			if obj, ok := gpInfo.Defs[fn.Name].(*gotypes.Func); ok && obj != nil {
				k := makeFuncReachKey(obj, pkgPath)
				c.funcs[k] = genericFuncEntry{
					origin: obj,
					decl:   fn,
					info:   gpInfo,
					fset:   gpFset,
				}
			}
		}
	}
	return c
}

func makeFuncReachKey(fn *gotypes.Func, fallbackPkgPath string) funcReachKey {
	pkgPath := fallbackPkgPath
	if fn.Pkg() != nil && fn.Pkg().Path() != "" {
		pkgPath = fn.Pkg().Path()
	}
	recvName := ""
	if sig, ok := fn.Type().(*gotypes.Signature); ok && sig.Recv() != nil {
		rt := gotypes.Unalias(sig.Recv().Type())
		if ptr, ok := rt.(*gotypes.Pointer); ok {
			rt = gotypes.Unalias(ptr.Elem())
		}
		if named, ok := rt.(*gotypes.Named); ok && named.Obj() != nil {
			recvName = named.Obj().Name()
		}
	}
	return funcReachKey{pkgPath: pkgPath, recvName: recvName, name: fn.Name()}
}

func collectTransitiveImports(root *gotypes.Package) map[string]*gotypes.Package {
	out := map[string]*gotypes.Package{"unsafe": gotypes.Unsafe}
	if root == nil {
		return out
	}
	var walk func(p *gotypes.Package)
	walk = func(p *gotypes.Package) {
		if p == nil {
			return
		}
		if _, seen := out[p.Path()]; seen {
			return
		}
		out[p.Path()] = p
		for _, imp := range p.Imports() {
			walk(imp)
		}
	}
	for _, imp := range root.Imports() {
		walk(imp)
	}
	return out
}

type pkgMapImporter struct {
	byPath   map[string]*gotypes.Package
	fallback gotypes.Importer
}

func (p *pkgMapImporter) Import(path string) (*gotypes.Package, error) {
	if pkg, ok := p.byPath[path]; ok {
		return pkg, nil
	}
	if p.fallback != nil {
		pkg, err := p.fallback.Import(path)
		if err == nil && pkg != nil {
			p.byPath[path] = pkg
		}
		return pkg, err
	}
	return nil, gotypes.Error{Msg: "cannot import " + path}
}
