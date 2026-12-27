// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by an Apache 2.0 license.

package midway

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
)

type commentDirective struct {
	name string
	args string
	raw  string
	pos  token.Pos
}

func parseCommentDirectives(group *ast.CommentGroup) []commentDirective {
	if group == nil {
		return nil
	}
	var out []commentDirective
	for _, c := range group.List {
		if !strings.HasPrefix(c.Text, "//") {
			continue
		}
		body := c.Text[2:]
		if body == "" || body[0] == ' ' || body[0] == '\t' {
			continue
		}
		name, args, _ := strings.Cut(body, " ")
		name, tabArgs, hasTab := strings.Cut(name, "\t")
		if hasTab {
			if args != "" {
				args = tabArgs + " " + args
			} else {
				args = tabArgs
			}
		}
		out = append(out, commentDirective{
			name: name,
			args: strings.TrimSpace(args),
			raw:  c.Text,
			pos:  c.Pos(),
		})
	}
	return out
}

// validateGlobalBindings rejects external storage bindings (export, go:linkname,
// llgo:link) targeting SIMD-dependent globals whose concrete width varies at runtime.
func (a *analysis) validateGlobalBindings(fset *token.FileSet, files []*ast.File) error {
	var packages map[string]*types.Package
	var collect func(*types.Package)
	collect = func(pkg *types.Package) {
		if packages[pkg.Path()] != nil {
			return
		}
		packages[pkg.Path()] = pkg
		for _, imp := range pkg.Imports() {
			collect(imp)
		}
	}
	dependent := func(obj types.Object) bool {
		v, ok := obj.(*types.Var)
		return ok && (a.types[v.Type()] || exportedVariant(v))
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR || len(gd.Specs) != 1 {
				continue
			}
			vs := gd.Specs[0].(*ast.ValueSpec)
			if len(vs.Names) != 1 || !dependent(a.info.Defs[vs.Names[0]]) {
				continue
			}
			for _, d := range parseCommentDirectives(gd.Doc) {
				if d.name == "export" {
					return fmt.Errorf("%s: cannot specialize export binding for SIMD-dependent global %s", fset.Position(d.pos), vs.Names[0].Name)
				}
			}
		}
		for _, group := range file.Comments {
			for _, d := range parseCommentDirectives(group) {
				if d.name != "go:linkname" && d.name != "llgo:link" {
					continue
				}
				args := strings.Fields(d.args)
				if len(args) == 0 {
					continue
				}
				if dependent(a.pkg.Scope().Lookup(args[0])) {
					return fmt.Errorf("%s: cannot specialize %s binding for SIMD-dependent global %s", fset.Position(d.pos), d.name, args[0])
				}
				if len(args) == 2 {
					target := strings.TrimPrefix(args[1], "go:")
					if dot := strings.LastIndexByte(target, '.'); dot >= 0 {
						if packages == nil {
							packages = make(map[string]*types.Package)
							collect(a.pkg)
							if a.pkg.Name() == "main" {
								packages["main"] = a.pkg
							}
						}
						if pkg := packages[target[:dot]]; pkg != nil && dependent(pkg.Scope().Lookup(target[dot+1:])) {
							return fmt.Errorf("%s: cannot specialize %s target SIMD-dependent global %s", fset.Position(d.pos), d.name, args[1])
						}
					}
				}
			}
		}
	}
	return nil
}

// embedDoc copies go:embed directives onto specialized global declarations
// without copying unrelated external link/export directives.
func embedDoc(groups ...*ast.CommentGroup) *ast.CommentGroup {
	var comments []*ast.Comment
	for _, group := range groups {
		for _, d := range parseCommentDirectives(group) {
			if d.name == "go:embed" {
				comments = append(comments, &ast.Comment{Slash: d.pos, Text: d.raw})
			}
		}
	}
	if len(comments) == 0 {
		return nil
	}
	return &ast.CommentGroup{List: comments}
}

// globalDependencies collects package-level variables referenced directly or
// transitively through local functions/methods before bodies are rewritten.
func (a *analysis) globalDependencies(node ast.Node) []*types.Var {
	vars := make(map[*types.Var]bool)
	seen := make(map[*types.Func]bool)
	var visit func(ast.Node)
	visit = func(node ast.Node) {
		if node == nil {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			switch obj := a.info.Uses[id].(type) {
			case *types.Var:
				if obj.Pkg() == a.pkg && packageObject(obj) && obj.Name() != "_" {
					vars[obj] = true
				}
			case *types.Func:
				obj = obj.Origin()
				if !seen[obj] {
					seen[obj] = true
					if decl := a.funcs[obj]; decl != nil && decl.Body != nil {
						visit(decl.Body)
					}
				}
			}
			return true
		})
	}
	visit(node)
	result := make([]*types.Var, 0, len(vars))
	for v := range vars {
		result = append(result, v)
	}
	slices.SortFunc(result, func(x, y *types.Var) int { return int(x.Pos() - y.Pos()) })
	return result
}

func dependencyReads(vars []*types.Var, pos token.Pos) []ast.Stmt {
	var result []ast.Stmt
	for _, v := range vars {
		result = append(result, &ast.AssignStmt{
			TokPos: pos,
			Tok:    token.ASSIGN,
			Lhs:    []ast.Expr{ident("_", pos)},
			Rhs:    []ast.Expr{ident(v.Name(), pos)},
		})
	}
	return result
}

func (f *fileRewriter) global(decl *ast.GenDecl, spec *ast.ValueSpec) (extra []ast.Decl, changed bool) {
	dependent := false
	for _, id := range spec.Names {
		dependent = dependent || f.a.types[f.a.info.Defs[id].Type()]
	}
	if !dependent && !f.a.bodyDependent(spec) {
		return nil, false
	}
	pos := spec.Pos()
	for _, id := range spec.Names {
		obj := f.a.info.Defs[id]
		if !f.a.types[obj.Type()] || id.Name == "_" {
			continue
		}
		for _, width := range f.widths {
			doc := embedDoc(decl.Doc, spec.Doc)
			if doc != nil {
				f.file.Comments = append(f.file.Comments, doc)
			}
			extra = append(extra, &ast.GenDecl{
				Doc:    doc,
				TokPos: pos,
				Tok:    token.VAR,
				Specs: []ast.Spec{&ast.ValueSpec{
					Names: []*ast.Ident{ident(id.Name+suffix(width), pos)},
					Type:  f.typeExpr(obj.Type(), width, pos),
				}},
			})
		}
	}
	if len(spec.Values) == 0 {
		return extra, true
	}

	results := &ast.FieldList{Opening: pos, Closing: pos}
	for _, id := range spec.Names {
		results.List = append(results.List, &ast.Field{Type: f.typeExpr(f.a.info.Defs[id].Type(), -1, pos)})
	}
	branch := func(width int) []ast.Stmt {
		var stmts []ast.Stmt
		var lhs, values, returns []ast.Expr
		for i := range spec.Names {
			name := "__llgo_midway_val_" + strconv.Itoa(i)
			lhs = append(lhs, ident(name, pos))
			stmts = append(stmts, &ast.DeclStmt{Decl: &ast.GenDecl{
				TokPos: pos,
				Tok:    token.VAR,
				Specs: []ast.Spec{&ast.ValueSpec{
					Names: []*ast.Ident{ident(name, pos)},
					Type:  f.typeExpr(f.a.info.Defs[spec.Names[i]].Type(), width, pos),
				}},
			}})
		}
		for _, expr := range spec.Values {
			values = append(values, f.specialize(expr, width).(ast.Expr))
		}
		stmts = append(stmts, &ast.AssignStmt{TokPos: pos, Tok: token.ASSIGN, Lhs: lhs, Rhs: values})
		for i, id := range spec.Names {
			obj := f.a.info.Defs[id]
			value := ident("__llgo_midway_val_"+strconv.Itoa(i), pos)
			if f.a.types[obj.Type()] {
				if id.Name != "_" {
					stmts = append(stmts, &ast.AssignStmt{
						TokPos: pos,
						Tok:    token.ASSIGN,
						Lhs:    []ast.Expr{ident(id.Name+suffix(width), pos)},
						Rhs:    []ast.Expr{value},
					})
				} else {
					stmts = append(stmts, &ast.AssignStmt{
						TokPos: pos,
						Tok:    token.ASSIGN,
						Lhs:    []ast.Expr{ident("_", pos)},
						Rhs:    []ast.Expr{value},
					})
				}
				zero := ident("__llgo_midway_zero_"+strconv.Itoa(i), pos)
				stmts = append(stmts, &ast.DeclStmt{Decl: &ast.GenDecl{
					TokPos: pos,
					Tok:    token.VAR,
					Specs: []ast.Spec{&ast.ValueSpec{
						Names: []*ast.Ident{zero},
						Type:  f.typeExpr(obj.Type(), -1, pos),
					}},
				}})
				returns = append(returns, ident(zero.Name, pos))
			} else {
				returns = append(returns, value)
			}
		}
		return append(stmts, &ast.ReturnStmt{Return: pos, Results: returns})
	}
	reads := dependencyReads(f.dependencies[spec], pos)
	body := &ast.BlockStmt{Lbrace: pos, Rbrace: pos, List: append(reads, f.dispatchWidth(pos, branch)...)}
	spec.Values = []ast.Expr{&ast.CallExpr{
		Lparen: pos,
		Rparen: pos,
		Fun: &ast.FuncLit{
			Type: &ast.FuncType{
				Func:    pos,
				Params:  &ast.FieldList{Opening: pos, Closing: pos},
				Results: results,
			},
			Body: body,
		},
	}}
	return extra, true
}
