// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by an Apache 2.0 license.

package midway

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Rewrite replaces portable SIMD operations in dependent declarations with the
// official bridge's emulated and target-supported hardware vector variants.
// Original types and signatures remain available for the initial type check of
// importing packages.
//
// imports reports additional package paths (such as "simd/internal/bridge")
// that the caller must expose to the second type check. Rewriting mutates files
// in place.
func Rewrite(fset *token.FileSet, pkg *types.Package, info *types.Info, files []*ast.File, arch string) (changed bool, imports []string, err error) {
	if !importsSIMD(pkg, make(map[*types.Package]bool)) || pkg.Path() == bridgePath || pkg.Path() == "simd/archsimd" {
		return false, nil, nil
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			var specs []ast.Spec
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				if len(vs.Names) > 1 && len(vs.Values) == len(vs.Names) {
					for i, name := range vs.Names {
						cp := *vs
						cp.Names = []*ast.Ident{name}
						cp.Values = []ast.Expr{vs.Values[i]}
						specs = append(specs, &cp)
					}
				} else {
					specs = append(specs, spec)
				}
			}
			gd.Specs = specs
		}
	}
	a := analyze(pkg, info, files)
	if err := a.validateGlobalBindings(fset, files); err != nil {
		return false, nil, err
	}
	r := &rewriter{
		widths:       targetWidths(arch),
		fset:         fset,
		a:            a,
		imports:      make(map[string]bool),
		dependencies: make(map[ast.Node][]*types.Var),
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name.Name != "_" && a.dependent(info.Defs[d.Name]) && d.Body != nil {
					r.dependencies[d] = a.globalDependencies(d.Body)
				}
			case *ast.GenDecl:
				if d.Tok != token.VAR {
					continue
				}
				for _, spec := range d.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						r.dependencies[vs] = a.globalDependencies(vs)
					}
				}
			}
		}
	}
	for _, file := range files {
		fr := r.file(file)
		fileChanged := false
		var decls []ast.Decl
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				obj, _ := info.Defs[d.Name].(*types.Func)
				if d.Name.Name == "_" || !a.dependent(obj) {
					decls = append(decls, d)
					continue
				}
				if pkg.Path() == simdPath {
					if d.Recv == nil && strings.HasPrefix(filepath.Base(fset.Position(d.Pos()).Filename), "tofrom_") {
						for _, width := range r.widths {
							decls = append(decls, fr.specialize(d, width).(*ast.FuncDecl))
						}
					}
					d.Body = fr.panicBody(d)
					decls = append(decls, d)
					changed = true
					fileChanged = true
					continue
				}
				if d.Body == nil {
					return false, nil, fmt.Errorf("%s: cannot specialize bodyless SIMD-dependent function %s", fset.Position(d.Pos()), d.Name.Name)
				}
				variants := make(map[int]*ast.FuncDecl, len(r.widths))
				for _, width := range r.widths {
					vDecl := fr.specialize(d, width).(*ast.FuncDecl)
					variants[width] = vDecl
					decls = append(decls, vDecl)
				}
				if a.types[obj.Type()] {
					d.Body = fr.panicBody(d)
				} else if fr.callsDirectRecover(d.Body) {
					// Preserve Go's direct-deferred-call recover() rule by
					// dispatching the specialized variant blocks inline in the
					// entry function frame rather than via a helper frame.
					d.Body = fr.dispatchInlineRecover(d, variants)
				} else {
					d.Body = fr.dispatch(d)
				}
				if vars := r.dependencies[d]; len(vars) != 0 {
					name := "__llgo_midway_deps_" + strconv.Itoa(int(d.Pos()))
					decls = append(decls, &ast.FuncDecl{
						Name: ident(name, d.Pos()),
						Type: &ast.FuncType{
							Func:   d.Pos(),
							Params: &ast.FieldList{Opening: d.Pos(), Closing: d.Pos()},
						},
						Body: &ast.BlockStmt{
							Lbrace: d.Pos(),
							Rbrace: d.Pos(),
							List:   dependencyReads(vars, d.Pos()),
						},
					})
					d.Body.List = append([]ast.Stmt{&ast.AssignStmt{
						TokPos: d.Pos(),
						Tok:    token.ASSIGN,
						Lhs:    []ast.Expr{ident("_", d.Pos())},
						Rhs:    []ast.Expr{ident(name, d.Pos())},
					}}, d.Body.List...)
				}
				decls = append(decls, d)
				changed = true
				fileChanged = true
			case *ast.GenDecl:
				decls = append(decls, d)
				if pkg.Path() == simdPath {
					continue
				}
				if d.Tok == token.CONST && a.bodyDependent(d) {
					for _, width := range r.widths {
						decls = append(decls, fr.specialize(d, width).(*ast.GenDecl))
					}
					changed, fileChanged = true, true
					continue
				}
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if !a.dependent(info.Defs[s.Name]) {
							continue
						}
						for _, width := range r.widths {
							cp := fr.specialize(s, width).(*ast.TypeSpec)
							decls = append(decls, &ast.GenDecl{TokPos: d.TokPos, Tok: token.TYPE, Specs: []ast.Spec{cp}, Doc: d.Doc})
						}
						changed = true
						fileChanged = true
					case *ast.ValueSpec:
						if d.Tok == token.VAR {
							extra, rewritten := fr.global(d, s)
							decls = append(decls, extra...)
							changed = changed || rewritten
							fileChanged = fileChanged || rewritten
						}
					}
				}
			default:
				decls = append(decls, d)
			}
			if r.err != nil {
				return false, nil, r.err
			}
		}
		file.Decls = decls
		if fileChanged {
			fr.finish()
		}
	}
	for path := range r.imports {
		imports = append(imports, path)
	}
	slices.Sort(imports)
	return changed, imports, nil
}

func importsSIMD(pkg *types.Package, seen map[*types.Package]bool) bool {
	if pkg == nil || seen[pkg] {
		return false
	}
	seen[pkg] = true
	if pkg.Path() == simdPath {
		return true
	}
	for _, imp := range pkg.Imports() {
		if importsSIMD(imp, seen) {
			return true
		}
	}
	return false
}

type rewriter struct {
	widths       []int
	fset         *token.FileSet
	a            *analysis
	imports      map[string]bool
	dependencies map[ast.Node][]*types.Var
	err          error
}

type fileRewriter struct {
	*rewriter
	file    *ast.File
	aliases map[string]string
	added   []*ast.ImportSpec
	used    map[string]bool
}

func (r *rewriter) file(file *ast.File) *fileRewriter {
	f := &fileRewriter{
		rewriter: r,
		file:     file,
		aliases:  make(map[string]string),
		used:     make(map[string]bool),
	}
	defined := make(map[string]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			f.used[id.Name] = true
			if obj, ok := r.a.info.Defs[id]; ok {
				if _, imported := obj.(*types.PkgName); !imported {
					defined[id.Name] = true
				}
			}
		}
		return true
	})
	for _, imp := range file.Imports {
		obj, _ := r.a.info.Implicits[imp].(*types.PkgName)
		if imp.Name != nil {
			obj, _ = r.a.info.Defs[imp.Name].(*types.PkgName)
		}
		if obj == nil || obj.Name() == "_" || obj.Name() == "." {
			continue
		}
		if !defined[obj.Name()] {
			f.aliases[obj.Imported().Path()] = obj.Name()
		}
	}
	return f
}

func (f *fileRewriter) qualify(path, name string, pos token.Pos) ast.Expr {
	if path == f.a.pkg.Path() {
		return ident(name, pos)
	}
	alias := f.aliases[path]
	if alias == "" {
		alias = "llgoMidway" + strconv.Itoa(len(f.aliases))
		for f.used[alias] || f.a.pkg.Scope().Lookup(alias) != nil {
			alias += "_"
		}
		f.used[alias] = true
		f.aliases[path] = alias
		f.added = append(f.added, &ast.ImportSpec{
			Name: ident(alias, pos),
			Path: &ast.BasicLit{ValuePos: pos, Kind: token.STRING, Value: strconv.Quote(path)},
		})
		f.imports[path] = true
	}
	return &ast.SelectorExpr{X: ident(alias, pos), Sel: ident(name, pos)}
}

func (f *fileRewriter) finish() {
	if len(f.added) != 0 {
		specs := make([]ast.Spec, len(f.added))
		for i, spec := range f.added {
			specs[i] = spec
		}
		f.file.Decls = append([]ast.Decl{&ast.GenDecl{TokPos: f.file.Package, Tok: token.IMPORT, Specs: specs}}, f.file.Decls...)
		f.file.Imports = append(f.file.Imports, f.added...)
	}
	for _, imp := range f.file.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		if path != simdPath || imp.Name != nil && imp.Name.Name == "_" {
			continue
		}
		alias := "simd"
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		var expr ast.Expr = ident("VectorBitSize", imp.Pos())
		if alias != "." {
			expr = &ast.SelectorExpr{X: ident(alias, imp.Pos()), Sel: ident("VectorBitSize", imp.Pos())}
		}
		f.file.Decls = append(f.file.Decls, &ast.GenDecl{
			TokPos: imp.Pos(),
			Tok:    token.VAR,
			Specs: []ast.Spec{&ast.ValueSpec{
				Names:  []*ast.Ident{ident("_", imp.Pos())},
				Values: []ast.Expr{expr},
			}},
		})
	}
}

func bridgeName(name string, width int) (string, bool) {
	prefix, tail := "", ""
	if strings.HasPrefix(name, "Load") {
		prefix, name = "Load", strings.TrimPrefix(name, "Load")
		if strings.HasSuffix(name, "Part") {
			tail, name = "Part", strings.TrimSuffix(name, "Part")
		}
	} else if strings.HasPrefix(name, "Broadcast") {
		prefix, name = "Broadcast", strings.TrimPrefix(name, "Broadcast")
	}
	bits := elementBits(name)
	if bits == 0 {
		return "", false
	}
	if width != 0 {
		name = strings.TrimSuffix(name, "s") + "x" + strconv.Itoa(width/bits)
	}
	return prefix + name + tail, true
}

func (f *fileRewriter) specialize(node ast.Node, width int) ast.Node {
	cp, originals := cloneSyntax(node)
	result := rewriteAST(cp, func(cur ast.Node) (ast.Node, bool) {
		old := originals[cur]
		switch n := cur.(type) {
		case *ast.SelectorExpr:
			oldSel, ok := old.(*ast.SelectorExpr)
			if !ok {
				break
			}
			if obj := f.a.info.Uses[oldSel.Sel]; obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == simdPath && packageObject(obj) {
				if name, ok := bridgeName(obj.Name(), width); ok {
					return f.qualify(bridgePath, name, n.Pos()), false
				}
			}
		case *ast.Ident:
			oldID, ok := old.(*ast.Ident)
			if !ok {
				break
			}
			obj := f.a.info.Uses[oldID]
			if obj == nil {
				obj = f.a.info.Defs[oldID]
			}
			if obj == nil {
				break
			}
			if obj.Pkg() != nil && obj.Pkg().Path() == simdPath && packageObject(obj) {
				if name, ok := bridgeName(obj.Name(), width); ok {
					return f.qualify(bridgePath, name, n.Pos()), false
				}
			}
			if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
				break
			}
			if field, ok := obj.(*types.Var); ok && field.Embedded() {
				t := field.Type()
				if ptr, ok := t.(*types.Pointer); ok {
					t = ptr.Elem()
				}
				var name *types.TypeName
				switch t := t.(type) {
				case *types.Named:
					name = t.Obj()
				case *types.Alias:
					name = t.Obj()
				}
				if name != nil {
					if baseType(name) {
						n.Name, _ = bridgeName(name.Name(), width)
					} else if f.a.dependent(name) {
						n.Name += suffix(width)
					}
				}
			}
			if packageObject(obj) && f.a.dependent(obj) {
				n.Name += suffix(width)
			}
		}
		return cur, true
	})
	if fn, ok := result.(*ast.FuncDecl); ok && fn.Recv == nil {
		fn.Name.Name = functionVariant(node.(*ast.FuncDecl), width)
	}
	if fn, ok := result.(*ast.FuncDecl); ok && fn.Doc != nil {
		comments := fn.Doc.List[:0]
		for _, comment := range fn.Doc.List {
			text := strings.TrimSpace(strings.TrimPrefix(comment.Text, "//"))
			fields := strings.Fields(text)
			if len(fields) != 0 && (fields[0] == "export" || fields[0] == "go:linkname" || fields[0] == "llgo:link") {
				continue
			}
			comments = append(comments, comment)
		}
		fn.Doc.List = comments
		if len(comments) > 0 {
			f.file.Comments = append(f.file.Comments, fn.Doc)
		} else {
			fn.Doc = nil
		}
	}
	return result
}

func functionVariant(decl *ast.FuncDecl, width int) string {
	name := decl.Name.Name
	if name == "init" {
		name += "__llgo_midway_" + strconv.Itoa(int(decl.Pos()))
	}
	return name + suffix(width)
}

func ident(name string, pos token.Pos) *ast.Ident {
	return &ast.Ident{NamePos: pos, Name: name}
}

func (f *fileRewriter) isPanicShadowed(decl *ast.FuncDecl) bool {
	if f.a.pkg.Scope().Lookup("panic") != nil {
		return true
	}
	if scope := f.a.info.Scopes[f.file]; scope != nil && scope.Lookup("panic") != nil {
		return true
	}
	checkList := func(fl *ast.FieldList) bool {
		if fl == nil {
			return false
		}
		for _, fld := range fl.List {
			for _, id := range fld.Names {
				if id.Name == "panic" {
					return true
				}
			}
		}
		return false
	}
	return decl != nil && (checkList(decl.Recv) || checkList(decl.Type.Params) || checkList(decl.Type.Results))
}

func (f *fileRewriter) panicBody(decl *ast.FuncDecl) *ast.BlockStmt {
	pos := decl.Pos()
	if !f.isPanicShadowed(decl) {
		return &ast.BlockStmt{
			Lbrace: pos,
			Rbrace: pos,
			List: []ast.Stmt{
				&ast.ExprStmt{X: &ast.CallExpr{
					Fun:    ident("panic", pos),
					Lparen: pos,
					Args:   []ast.Expr{&ast.BasicLit{ValuePos: pos, Kind: token.STRING, Value: strconv.Quote("unexpected use of unspecialized portable SIMD")}},
					Rparen: pos,
				}},
				&ast.ForStmt{For: pos, Body: &ast.BlockStmt{Lbrace: pos, Rbrace: pos}},
			},
		}
	}
	// Fallback when predeclared panic is shadowed: deterministic nil deref trap.
	return &ast.BlockStmt{
		Lbrace: pos,
		Rbrace: pos,
		List: []ast.Stmt{
			&ast.DeclStmt{Decl: &ast.GenDecl{
				TokPos: pos,
				Tok:    token.VAR,
				Specs: []ast.Spec{&ast.ValueSpec{
					Names: []*ast.Ident{ident("__llgo_midway_nil", pos)},
					Type:  &ast.StarExpr{Star: pos, X: ident("int", pos)},
				}},
			}},
			&ast.AssignStmt{
				TokPos: pos,
				Tok:    token.ASSIGN,
				Lhs:    []ast.Expr{ident("_", pos)},
				Rhs:    []ast.Expr{&ast.StarExpr{Star: pos, X: ident("__llgo_midway_nil", pos)}},
			},
			&ast.ForStmt{For: pos, Body: &ast.BlockStmt{Lbrace: pos, Rbrace: pos}},
		},
	}
}

// callsDirectRecover reports whether body contains a direct call to predeclared
// recover() outside nested function literals.
func (f *fileRewriter) callsDirectRecover(body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok {
				if b, ok := f.a.info.Uses[id].(*types.Builtin); ok && b.Name() == "recover" {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}

func renameLabels(body *ast.BlockStmt, suf string) {
	ast.Inspect(body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		switch s := n.(type) {
		case *ast.LabeledStmt:
			if s.Label != nil && s.Label.Name != "_" {
				s.Label.Name += suf
			}
		case *ast.BranchStmt:
			if s.Label != nil && s.Label.Name != "_" {
				s.Label.Name += suf
			}
		}
		return true
	})
}

func (f *fileRewriter) dispatchInlineRecover(decl *ast.FuncDecl, variants map[int]*ast.FuncDecl) *ast.BlockStmt {
	pos := decl.Pos()
	hasResults := decl.Type.Results != nil && len(decl.Type.Results.List) != 0
	invoke := func(width int) []ast.Stmt {
		bodyClone, _ := cloneSyntax(variants[width].Body)
		blk := bodyClone.(*ast.BlockStmt)
		renameLabels(blk, suffix(width))
		if width == fallbackWidth || hasResults {
			return []ast.Stmt{blk}
		}
		return []ast.Stmt{blk, &ast.ReturnStmt{Return: pos}}
	}
	return &ast.BlockStmt{Lbrace: pos, Rbrace: pos, List: f.dispatchWidth(pos, invoke)}
}

func (f *fileRewriter) dispatch(decl *ast.FuncDecl) *ast.BlockStmt {
	pos := decl.Pos()
	var args []ast.Expr
	for _, field := range decl.Type.Params.List {
		if len(field.Names) == 0 {
			field.Names = []*ast.Ident{ident("__llgo_midway_arg_"+strconv.Itoa(len(args)), pos)}
		}
		for i, name := range field.Names {
			if name.Name == "_" {
				name = ident("__llgo_midway_arg_"+strconv.Itoa(len(args)), pos)
				field.Names[i] = name
			}
			args = append(args, ident(name.Name, pos))
		}
	}
	if decl.Type.TypeParams != nil {
		n := 0
		for _, field := range decl.Type.TypeParams.List {
			for i, name := range field.Names {
				if name.Name == "_" {
					field.Names[i] = ident("__llgo_midway_targ_"+strconv.Itoa(n), name.Pos())
				}
				n++
			}
		}
	}
	invoke := func(width int) []ast.Stmt {
		var fun ast.Expr = ident(functionVariant(decl, width), pos)
		if decl.Type.TypeParams != nil {
			var params []ast.Expr
			for _, field := range decl.Type.TypeParams.List {
				for _, name := range field.Names {
					params = append(params, ident(name.Name, pos))
				}
			}
			fun = &ast.IndexListExpr{X: fun, Lbrack: pos, Rbrack: pos, Indices: params}
		}
		call := &ast.CallExpr{Fun: fun, Lparen: pos, Rparen: pos, Args: args}
		if n := len(decl.Type.Params.List); n != 0 {
			if _, ok := decl.Type.Params.List[n-1].Type.(*ast.Ellipsis); ok {
				call.Ellipsis = pos
			}
		}
		if decl.Type.Results != nil && len(decl.Type.Results.List) != 0 {
			return []ast.Stmt{&ast.ReturnStmt{Return: pos, Results: []ast.Expr{call}}}
		}
		return []ast.Stmt{&ast.ExprStmt{X: call}, &ast.ReturnStmt{Return: pos}}
	}
	return &ast.BlockStmt{Lbrace: pos, Rbrace: pos, List: f.dispatchWidth(pos, invoke)}
}

func (f *fileRewriter) dispatchWidth(pos token.Pos, invoke func(int) []ast.Stmt) []ast.Stmt {
	var stmts []ast.Stmt
	for _, width := range f.widths {
		var cond ast.Expr
		switch width {
		case 0:
			cond = &ast.CallExpr{Fun: f.qualify(simdPath, "Emulated", pos), Lparen: pos, Rparen: pos}
		case fallbackWidth:
			continue
		default:
			cond = &ast.BinaryExpr{
				X:     &ast.CallExpr{Fun: f.qualify(simdPath, "VectorBitSize", pos), Lparen: pos, Rparen: pos},
				OpPos: pos,
				Op:    token.EQL,
				Y:     &ast.BasicLit{ValuePos: pos, Kind: token.INT, Value: strconv.Itoa(width)},
			}
		}
		stmts = append(stmts, &ast.IfStmt{
			If:   pos,
			Cond: cond,
			Body: &ast.BlockStmt{Lbrace: pos, Rbrace: pos, List: invoke(width)},
		})
	}
	return append(stmts, invoke(fallbackWidth)...)
}
