package types

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"slices"
	"strconv"
)

// GenericFile holds one canonical formatted Go source file extracted from a
// package for cross-package generic function/method instantiation. Non-generic
// function bodies are stripped (retaining only bodyless prototype signatures
// when needed for type-checking) so editing non-generic bodies never perturbs
// L1 ExportData or ExportHash.
type GenericFile struct {
	Name   string
	Source string
}

// GenericPackage bundles canonical generic source files and external import
// paths for one package.
type GenericPackage struct {
	PkgPath   string
	PkgName   string
	GoVersion string
	Imports   []string
	Files     []GenericFile
}

func (g *GenericPackage) clone() *GenericPackage {
	if g == nil {
		return nil
	}
	return &GenericPackage{
		PkgPath: g.PkgPath, PkgName: g.PkgName, GoVersion: g.GoVersion,
		Imports: slices.Clone(g.Imports), Files: slices.Clone(g.Files),
	}
}

func writeGenericPackage(buf *bytes.Buffer, gp *GenericPackage) {
	if gp == nil || len(gp.Files) == 0 {
		writeUvarint(buf, 0)
		writeUvarint(buf, 0)
		return
	}
	writeUvarint(buf, uint64(len(gp.Imports)))
	for _, imp := range gp.Imports {
		writeString(buf, imp)
	}
	writeUvarint(buf, uint64(len(gp.Files)))
	for _, gf := range gp.Files {
		writeString(buf, gf.Name)
		writeString(buf, gf.Source)
	}
}

func readGenericPackage(r *binReader, pkgPath, pkgName, goVersion string) (*GenericPackage, error) {
	nImps, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if err := r.checkCount(nImps); err != nil {
		return nil, err
	}
	var imps []string
	if nImps > 0 {
		imps = make([]string, nImps)
		for i := range nImps {
			s, err := r.readString()
			if err != nil {
				return nil, err
			}
			imps[i] = s
		}
	}
	nFiles, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if err := r.checkCount(nFiles); err != nil {
		return nil, err
	}
	var files []GenericFile
	if nFiles > 0 {
		files = make([]GenericFile, nFiles)
		for i := range nFiles {
			name, err := r.readString()
			if err != nil {
				return nil, err
			}
			src, err := r.readString()
			if err != nil {
				return nil, err
			}
			files[i] = GenericFile{Name: name, Source: src}
		}
	}
	if len(files) == 0 && len(imps) == 0 {
		return nil, nil
	}
	return &GenericPackage{
		PkgPath: pkgPath, PkgName: pkgName, GoVersion: goVersion,
		Imports: imps, Files: files,
	}, nil
}

func collectAndExtractGenericPackages(
	rawPkg *gotypes.Package,
	files []*ast.File,
	info *gotypes.Info,
	goVersion string,
	extMeta exportMetadataProvider,
) map[string]*GenericPackage {
	var out map[string]*GenericPackage
	add := func(path string, gp *GenericPackage) {
		if path == "" || gp == nil || len(gp.Files) == 0 {
			return
		}
		if out == nil {
			out = make(map[string]*GenericPackage)
		}
		out[path] = gp.clone()
	}

	if rawPkg != nil && extMeta != nil {
		visited := make(map[*gotypes.Package]bool)
		var walk func(p *gotypes.Package)
		walk = func(p *gotypes.Package) {
			if p == nil || visited[p] {
				return
			}
			visited[p] = true
			if gp := extMeta.pkgGenericPkg(p.Path()); gp != nil {
				add(p.Path(), gp)
			}
			for _, imp := range p.Imports() {
				walk(imp)
			}
		}
		for _, imp := range rawPkg.Imports() {
			walk(imp)
		}
	}

	if rawPkg != nil && len(files) > 0 && info != nil {
		if selfGP := extractGenericPackage(rawPkg, files, info, goVersion); selfGP != nil {
			add(rawPkg.Path(), selfGP)
		}
	}
	return out
}

func isGenericFuncAST(fn *gotypes.Func, decl *ast.FuncDecl) bool {
	if decl != nil && decl.Type != nil && decl.Type.TypeParams != nil && decl.Type.TypeParams.NumFields() > 0 {
		return true
	}
	if fn != nil {
		if sig, ok := fn.Type().(*gotypes.Signature); ok {
			if sig.TypeParams().Len() > 0 || sig.RecvTypeParams().Len() > 0 {
				return true
			}
		}
	}
	return false
}

func recvNamedTypeName(fn *gotypes.Func) *gotypes.TypeName {
	if fn == nil {
		return nil
	}
	sig, ok := fn.Type().(*gotypes.Signature)
	if !ok || sig.Recv() == nil {
		return nil
	}
	rt := gotypes.Unalias(sig.Recv().Type())
	if ptr, ok := rt.(*gotypes.Pointer); ok {
		rt = gotypes.Unalias(ptr.Elem())
	}
	if named, ok := rt.(*gotypes.Named); ok {
		return named.Obj()
	}
	return nil
}

func extractGenericPackage(rawPkg *gotypes.Package, files []*ast.File, info *gotypes.Info, goVersion string) *GenericPackage {
	type funcRec struct {
		decl      *ast.FuncDecl
		isGeneric bool
	}

	funcs := make(map[*gotypes.Func]funcRec)
	typeSpecs := make(map[*gotypes.TypeName]*ast.TypeSpec)
	consts := make(map[*gotypes.Const]*ast.GenDecl)
	vars := make(map[*gotypes.Var]*ast.ValueSpec)
	methodsByType := make(map[*gotypes.TypeName][]*gotypes.Func)

	var work []gotypes.Object
	for _, f := range files {
		if f == nil {
			continue
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name == nil || d.Name.Name == "_" || (d.Recv == nil && d.Name.Name == "init") {
					continue
				}
				fn, ok := info.Defs[d.Name].(*gotypes.Func)
				if !ok || fn == nil {
					continue
				}
				gen := isGenericFuncAST(fn, d)
				funcs[fn] = funcRec{decl: d, isGeneric: gen}
				if d.Recv != nil {
					if rtn := recvNamedTypeName(fn); rtn != nil {
						methodsByType[rtn] = append(methodsByType[rtn], fn)
						if gen && d.Body != nil && (token.IsExported(rtn.Name()) || token.IsExported(fn.Name())) {
							work = append(work, fn)
						}
					}
				} else if gen && d.Body != nil && token.IsExported(fn.Name()) {
					work = append(work, fn)
				}

			case *ast.GenDecl:
				for _, sp := range d.Specs {
					switch s := sp.(type) {
					case *ast.TypeSpec:
						if s.Name == nil || s.Name.Name == "_" {
							continue
						}
						if tn, ok := info.Defs[s.Name].(*gotypes.TypeName); ok && tn != nil {
							typeSpecs[tn] = s
						}
					case *ast.ValueSpec:
						for _, id := range s.Names {
							if id.Name == "_" {
								continue
							}
							switch obj := info.Defs[id].(type) {
							case *gotypes.Const:
								consts[obj] = d
							case *gotypes.Var:
								vars[obj] = s
							}
						}
					}
				}
			}
		}
	}

	if len(work) == 0 {
		return nil
	}

	visited := make(map[gotypes.Object]bool)
	keepFuncBody := make(map[*gotypes.Func]bool)
	keepFuncProto := make(map[*gotypes.Func]bool)
	keepType := make(map[*gotypes.TypeName]bool)
	keepConstDecl := make(map[*ast.GenDecl]bool)
	keepVar := make(map[*gotypes.Var]bool)

	enqueueObj := func(obj gotypes.Object) {
		if obj == nil {
			return
		}
		if fn, ok := obj.(*gotypes.Func); ok {
			obj = fn.Origin()
		}
		if obj.Pkg() == rawPkg && !visited[obj] {
			work = append(work, obj)
		}
	}

	var walkGoType func(t gotypes.Type, seen map[gotypes.Type]bool)
	walkGoType = func(t gotypes.Type, seen map[gotypes.Type]bool) {
		if t == nil || seen[t] {
			return
		}
		seen[t] = true
		switch x := t.(type) {
		case interface{ Elem() gotypes.Type }:
			if m, ok := x.(*gotypes.Map); ok {
				walkGoType(m.Key(), seen)
			}
			walkGoType(x.Elem(), seen)
		case *gotypes.Named:
			enqueueObj(x.Obj())
			if x.Origin() != x {
				enqueueObj(x.Origin().Obj())
			}
			for i := range x.TypeArgs().Len() {
				walkGoType(x.TypeArgs().At(i), seen)
			}
		case *gotypes.Alias:
			enqueueObj(x.Obj())
			for i := range x.TypeArgs().Len() {
				walkGoType(x.TypeArgs().At(i), seen)
			}
			walkGoType(x.Rhs(), seen)
		case *gotypes.Struct:
			for i := range x.NumFields() {
				walkGoType(x.Field(i).Type(), seen)
			}
		case *gotypes.Interface:
			for i := range x.NumExplicitMethods() {
				walkGoType(x.ExplicitMethod(i).Type(), seen)
			}
			for i := range x.NumEmbeddeds() {
				walkGoType(x.EmbeddedType(i), seen)
			}
		case *gotypes.Union:
			for i := range x.Len() {
				walkGoType(x.Term(i).Type(), seen)
			}
		case *gotypes.Signature:
			if x.Recv() != nil {
				walkGoType(x.Recv().Type(), seen)
			}
			for i := range x.Params().Len() {
				walkGoType(x.Params().At(i).Type(), seen)
			}
			for i := range x.Results().Len() {
				walkGoType(x.Results().At(i).Type(), seen)
			}
		case *gotypes.TypeParam:
			walkGoType(x.Constraint(), seen)
		}
	}

	scanNode := func(n ast.Node) {
		if n == nil {
			return
		}
		ast.Inspect(n, func(cur ast.Node) bool {
			switch x := cur.(type) {
			case *ast.Ident:
				if u := info.Uses[x]; u != nil {
					enqueueObj(u)
				}
			case *ast.SelectorExpr:
				if sel := info.Selections[x]; sel != nil {
					enqueueObj(sel.Obj())
					walkGoType(sel.Recv(), make(map[gotypes.Type]bool))
				}
			}
			return true
		})
	}

	for len(work) > 0 {
		obj := work[len(work)-1]
		work = work[:len(work)-1]
		if obj == nil || visited[obj] || obj.Pkg() != rawPkg {
			continue
		}
		visited[obj] = true

		switch o := obj.(type) {
		case *gotypes.Func:
			if orig := o.Origin(); orig != o {
				enqueueObj(orig)
				continue
			}
			fr, ok := funcs[o]
			if !ok {
				continue
			}
			if rtn := recvNamedTypeName(o); rtn != nil {
				enqueueObj(rtn)
			}
			if fr.isGeneric && fr.decl.Body != nil {
				keepFuncBody[o] = true
				scanNode(fr.decl)
			} else {
				keepFuncProto[o] = true
				if fr.decl.Recv != nil {
					scanNode(fr.decl.Recv)
				}
				if fr.decl.Type != nil {
					scanNode(fr.decl.Type)
				}
			}

		case *gotypes.TypeName:
			if spec := typeSpecs[o]; spec != nil {
				keepType[o] = true
				scanNode(spec)
				for _, m := range methodsByType[o] {
					enqueueObj(m)
				}
			}

		case *gotypes.Const:
			if gd := consts[o]; gd != nil && !keepConstDecl[gd] {
				keepConstDecl[gd] = true
				scanNode(gd)
			}

		case *gotypes.Var:
			if spec := vars[o]; spec != nil {
				keepVar[o] = true
				if spec.Type != nil {
					scanNode(spec.Type)
				} else if hasUnexportedExternalType(o.Type(), rawPkg, make(map[gotypes.Type]bool)) && len(spec.Values) > 0 {
					for _, val := range spec.Values {
						scanNode(val)
					}
				} else {
					walkGoType(o.Type(), make(map[gotypes.Type]bool))
				}
			}
		}
	}

	var rawSources []string
	var allImports []string
	seenAllImp := make(map[string]bool)
	maxFileLang := maxPackageFileLang(files, info)
	addGlobalImp := func(path string) {
		if path == "" || path == "unsafe" || path == rawPkg.Path() || seenAllImp[path] {
			return
		}
		seenAllImp[path] = true
		allImports = append(allImports, path)
	}

	for _, f := range files {
		if f == nil {
			continue
		}
		var keptDecls []ast.Decl
		hasKeptBody := false
		// Track existing imports in f by import path -> local identifier name.
		impLocalByPath := make(map[string]string, len(f.Imports))
		var extraImpSpecs []*ast.ImportSpec
		extraAliasByPath := make(map[string]string)
		for _, is := range f.Imports {
			if is.Path == nil {
				continue
			}
			p, err := strconv.Unquote(is.Path.Value)
			if err != nil {
				continue
			}
			if is.Name != nil {
				if is.Name.Name != "_" && is.Name.Name != "." {
					impLocalByPath[p] = is.Name.Name
				}
			} else if pn, ok := info.Implicits[is].(*gotypes.PkgName); ok && pn != nil {
				impLocalByPath[p] = pn.Name()
			}
		}

		// Collect used PkgNames, synthesized var-type imports, and dot-imported package paths.
		usedPkgNames := make(map[*gotypes.PkgName]bool)
		usedSynthImports := make(map[string]bool)
		usedDotImports := make(map[string]bool)
		recordRefs := func(n ast.Node) {
			if n == nil {
				return
			}
			selIdents := make(map[*ast.Ident]bool)
			ast.Inspect(n, func(cur ast.Node) bool {
				switch x := cur.(type) {
				case *ast.SelectorExpr:
					if x.Sel != nil {
						selIdents[x.Sel] = true
					}
				case *ast.Ident:
					u := info.Uses[x]
					if u == nil {
						return true
					}
					if pn, ok := u.(*gotypes.PkgName); ok {
						usedPkgNames[pn] = true
						return true
					}
					if !selIdents[x] && u.Pkg() != nil && u.Pkg() != rawPkg {
						usedDotImports[u.Pkg().Path()] = true
					}
				}
				return true
			})
		}

		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name == nil {
					continue
				}
				fn, ok := info.Defs[d.Name].(*gotypes.Func)
				if !ok || fn == nil {
					continue
				}
				if keepFuncBody[fn] {
					hasKeptBody = true
					cp := *d
					cp.Doc = nil
					keptDecls = append(keptDecls, &cp)
					recordRefs(&cp)
				} else if keepFuncProto[fn] {
					cp := *d
					cp.Doc = nil
					cp.Body = nil
					keptDecls = append(keptDecls, &cp)
					if cp.Recv != nil {
						recordRefs(cp.Recv)
					}
					if cp.Type != nil {
						recordRefs(cp.Type)
					}
				}

			case *ast.GenDecl:
				switch d.Tok {
				case token.TYPE:
					var specs []ast.Spec
					for _, sp := range d.Specs {
						ts, ok := sp.(*ast.TypeSpec)
						if !ok || ts.Name == nil {
							continue
						}
						if tn, ok := info.Defs[ts.Name].(*gotypes.TypeName); ok && keepType[tn] {
							cp := *ts
							cp.Doc = nil
							cp.Comment = nil
							specs = append(specs, &cp)
							recordRefs(&cp)
						}
					}
					if len(specs) > 0 {
						gd := &ast.GenDecl{Tok: token.TYPE, Specs: specs}
						if len(specs) > 1 {
							gd.Lparen = 1
						}
						keptDecls = append(keptDecls, gd)
					}

				case token.CONST:
					if !keepConstDecl[d] {
						continue
					}
					specs := make([]ast.Spec, 0, len(d.Specs))
					for _, sp := range d.Specs {
						if vs, ok := sp.(*ast.ValueSpec); ok {
							cp := *vs
							cp.Doc = nil
							cp.Comment = nil
							specs = append(specs, &cp)
							recordRefs(&cp)
						}
					}
					if len(specs) > 0 {
						gd := &ast.GenDecl{Tok: token.CONST, Specs: specs}
						if len(specs) > 1 || d.Lparen.IsValid() {
							gd.Lparen = 1
						}
						keptDecls = append(keptDecls, gd)
					}

				case token.VAR:
					var specs []ast.Spec
					for _, sp := range d.Specs {
						vs, ok := sp.(*ast.ValueSpec)
						if !ok {
							continue
						}
						var keptNames []*ast.Ident
						var keptVars []*gotypes.Var
						var keptIdx []int
						for idx, id := range vs.Names {
							if v, ok := info.Defs[id].(*gotypes.Var); ok && keepVar[v] {
								keptNames = append(keptNames, ast.NewIdent(id.Name))
								keptVars = append(keptVars, v)
								keptIdx = append(keptIdx, idx)
							}
						}
						if len(keptVars) == 0 {
							continue
						}
						if vs.Type != nil {
							specs = append(specs, &ast.ValueSpec{Names: keptNames, Type: vs.Type})
							recordRefs(vs.Type)
							continue
						}
						// If any kept variable's inferred type mentions an unexported external
						// named type (e.g. `var export = jsontext.Internal.Export(...)`), preserve
						// its initializer expression so re-typechecking remains valid Go.
						needInitMulti := false
						if len(vs.Values) == 1 && len(vs.Names) > 1 {
							for _, v := range keptVars {
								if hasUnexportedExternalType(v.Type(), rawPkg, make(map[gotypes.Type]bool)) {
									needInitMulti = true
									break
								}
							}
						}
						if needInitMulti {
							allNames := make([]*ast.Ident, len(vs.Names))
							for idx, id := range vs.Names {
								if v, ok := info.Defs[id].(*gotypes.Var); ok && keepVar[v] {
									allNames[idx] = ast.NewIdent(id.Name)
								} else {
									allNames[idx] = ast.NewIdent("_")
								}
							}
							specs = append(specs, &ast.ValueSpec{Names: allNames, Values: vs.Values})
							recordRefs(vs.Values[0])
							continue
						}
						for i, v := range keptVars {
							if len(vs.Values) == len(vs.Names) && hasUnexportedExternalType(v.Type(), rawPkg, make(map[gotypes.Type]bool)) {
								valExpr := vs.Values[keptIdx[i]]
								specs = append(specs, &ast.ValueSpec{Names: []*ast.Ident{keptNames[i]}, Values: []ast.Expr{valExpr}})
								recordRefs(valExpr)
								continue
							}
							qual := func(p *gotypes.Package) string {
								if p == nil || p == rawPkg {
									return ""
								}
								path := p.Path()
								addGlobalImp(path)
								if name, ok := impLocalByPath[path]; ok {
									usedSynthImports[path] = true
									return name
								}
								if alias, ok := extraAliasByPath[path]; ok {
									return alias
								}
								alias := "__llgo_gimp" + strconv.Itoa(len(extraImpSpecs))
								extraAliasByPath[path] = alias
								extraImpSpecs = append(extraImpSpecs, &ast.ImportSpec{
									Name: ast.NewIdent(alias),
									Path: &ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(path)},
								})
								return alias
							}
							tStr := gotypes.TypeString(v.Type(), qual)
							if expr, err := parser.ParseExpr(tStr); err == nil {
								specs = append(specs, &ast.ValueSpec{Names: []*ast.Ident{keptNames[i]}, Type: expr})
							}
						}
					}
					if len(specs) > 0 {
						gd := &ast.GenDecl{Tok: token.VAR, Specs: specs}
						if len(specs) > 1 {
							gd.Lparen = 1
						}
						keptDecls = append(keptDecls, gd)
					}
				}
			}
		}

		if len(keptDecls) == 0 {
			continue
		}

		var impSpecs []ast.Spec
		for _, is := range f.Imports {
			if is.Path == nil {
				continue
			}
			impPath, err := strconv.Unquote(is.Path.Value)
			if err != nil {
				continue
			}
			used := false
			var pn *gotypes.PkgName
			if is.Name != nil {
				if is.Name.Name == "." {
					used = usedDotImports[impPath]
				} else if is.Name.Name != "_" {
					pn, _ = info.Defs[is.Name].(*gotypes.PkgName)
				}
			} else {
				pn, _ = info.Implicits[is].(*gotypes.PkgName)
			}
			if pn != nil && (usedPkgNames[pn] || usedSynthImports[impPath]) {
				used = true
			}
			if !used {
				continue
			}
			addGlobalImp(impPath)
			var nameIdent *ast.Ident
			if is.Name != nil {
				nameIdent = ast.NewIdent(is.Name.Name)
			}
			impSpecs = append(impSpecs, &ast.ImportSpec{
				Name: nameIdent,
				Path: &ast.BasicLit{Kind: token.STRING, Value: is.Path.Value},
			})
		}
		for _, extra := range extraImpSpecs {
			impSpecs = append(impSpecs, extra)
		}

		var fileDecls []ast.Decl
		if len(impSpecs) > 0 {
			gd := &ast.GenDecl{Tok: token.IMPORT, Specs: impSpecs}
			if len(impSpecs) > 1 {
				gd.Lparen = 1
			}
			fileDecls = append(fileDecls, gd)
		}
		fileDecls = append(fileDecls, keptDecls...)

		synth := &ast.File{
			Name:  ast.NewIdent(rawPkg.Name()),
			Decls: fileDecls,
		}
		src, ok := formatCanonicalAST(synth)
		if !ok {
			continue
		}
		fileVer := info.FileVersions[f]
		if !hasKeptBody {
			fileVer = stubFileGoVersion(fileVer, maxFileLang)
		}
		src = prependFileGoVersion(src, fileVer, goVersion)
		rawSources = append(rawSources, src)
	}

	if len(rawSources) == 0 {
		return nil
	}
	slices.Sort(rawSources)
	slices.Sort(allImports)
	allImports = slices.Compact(allImports)

	gfiles := make([]GenericFile, len(rawSources))
	for i, src := range rawSources {
		gfiles[i] = GenericFile{Name: "g" + strconv.Itoa(i) + ".go", Source: src}
	}
	return &GenericPackage{
		PkgPath: rawPkg.Path(), PkgName: rawPkg.Name(), GoVersion: goVersion,
		Imports: allImports, Files: gfiles,
	}
}
