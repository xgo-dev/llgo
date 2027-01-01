package reduce

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"unicode"
)

func (r *compileReducer) reduceFuncBodies(fileIdx int, skipAuto map[string]bool) (bool, error) {
	changed := false
	for funcOrdinal := 0; ; funcOrdinal++ {
		sf := r.cur.Files[fileIdx]
		baseSrc := bytes.Clone(sf.Contents())
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, sf.Name, baseSrc, parser.ParseComments)
		if err != nil {
			return changed, nil
		}
		fn := nthFuncDecl(f, funcOrdinal)
		if fn == nil {
			break
		}
		if fn.Body == nil || isTrivialBody(fn.Body) {
			continue
		}

		// Step 3a: Try hollowing the entire function body.
		hollowed, herr := r.tryHollowFunc(fileIdx, funcOrdinal, skipAuto)
		if herr != nil {
			return changed, herr
		}
		if hollowed {
			changed = true
			continue
		}

		// Step 3b: Statement-level ddmin on the function body and nested blocks.
		c, serr := r.reduceFuncBodyStmts(fileIdx, funcOrdinal, skipAuto)
		if c {
			changed = true
		}
		if serr != nil {
			return changed, serr
		}
	}
	return changed, nil
}

func (r *compileReducer) tryHollowFunc(fileIdx, funcOrdinal int, skipAuto map[string]bool) (bool, error) {
	sf := r.cur.Files[fileIdx]
	baseSrc := bytes.Clone(sf.Contents())
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, sf.Name, baseSrc, parser.ParseComments)
	if err != nil {
		return false, nil
	}
	fn := nthFuncDecl(f, funcOrdinal)
	if fn == nil || fn.Body == nil {
		return false, nil
	}
	candidates := buildHollowBodies(fn)
	for _, bodyFn := range candidates {
		pfset := token.NewFileSet()
		pf, perr := parser.ParseFile(pfset, sf.Name, baseSrc, parser.ParseComments)
		if perr != nil {
			return false, nil
		}
		cmap := ast.NewCommentMap(pfset, pf, pf.Comments)
		pfn := nthFuncDecl(pf, funcOrdinal)
		if pfn == nil {
			return false, nil
		}
		pfn.Body = bodyFn(pfn)
		pruneUnusedImports(pf, skipAuto)
		out, ferr := formatASTFile(pfset, pf, cmap)
		if ferr != nil {
			continue
		}
		// Already hollowed to this (simpler) form; do not replace with a
		// heavier fallback such as panic("").
		if bytes.Equal(out, baseSrc) {
			return false, nil
		}
		ok, terr := r.testFileSource(fileIdx, out)
		if terr != nil {
			return false, terr
		}
		if ok {
			r.tracker.logf("reduce: hollowed %s in %s\n", fn.Name.Name, sf.Name)
			return true, nil
		}
	}
	return false, nil
}

func (r *compileReducer) reduceFuncBodyStmts(fileIdx, funcOrdinal int, skipAuto map[string]bool) (bool, error) {
	changed := false
	// Reduce statements in the function's top-level block, then any nested blocks.
	for blockOrdinal := 0; ; blockOrdinal++ {
		sf := r.cur.Files[fileIdx]
		baseSrc := bytes.Clone(sf.Contents())
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, sf.Name, baseSrc, parser.ParseComments)
		if err != nil {
			return changed, nil
		}
		fn := nthFuncDecl(f, funcOrdinal)
		if fn == nil || fn.Body == nil {
			break
		}
		blocks := collectBlocks(fn.Body)
		if blockOrdinal >= len(blocks) {
			break
		}
		target := blocks[blockOrdinal]
		if len(target.List) == 0 {
			continue
		}
		minKeep := 0
		if blockOrdinal == 0 && fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
			minKeep = 1
		}
		if len(target.List) <= minKeep {
			continue
		}

		stmtIndices := make([]int, len(target.List))
		for i := range stmtIndices {
			stmtIndices[i] = i
		}
		before := len(stmtIndices)
		kept, derr := DDMin(stmtIndices, minKeep, func(subset []int) (bool, error) {
			pfset := token.NewFileSet()
			pf, perr := parser.ParseFile(pfset, sf.Name, baseSrc, parser.ParseComments)
			if perr != nil {
				return false, nil
			}
			cmap := ast.NewCommentMap(pfset, pf, pf.Comments)
			pfn := nthFuncDecl(pf, funcOrdinal)
			if pfn == nil || pfn.Body == nil {
				return false, nil
			}
			pblocks := collectBlocks(pfn.Body)
			if blockOrdinal >= len(pblocks) {
				return false, nil
			}
			pblk := pblocks[blockOrdinal]
			newList := make([]ast.Stmt, 0, len(subset))
			for _, idx := range subset {
				newList = append(newList, pblk.List[idx])
			}
			pblk.Lbrace = token.NoPos
			pblk.Rbrace = token.NoPos
			pblk.List = newList
			cleanupUnusedLocalDefs(pfn, pblk)
			pruneUnusedImports(pf, skipAuto)
			out, ferr := formatASTFile(pfset, pf, cmap)
			if ferr != nil {
				return false, nil
			}
			return r.testFileSource(fileIdx, out)
		})
		if len(kept) < before {
			changed = true
		}
		if derr != nil {
			return changed, derr
		}
	}
	return changed, nil
}

func formatASTFile(fset *token.FileSet, f *ast.File, cmap ast.CommentMap) ([]byte, error) {
	f.Comments = cmap.Filter(f).Comments()
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, f); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func nthNonImportGenDecl(f *ast.File, ordinal int) int {
	n := 0
	for i, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok == token.IMPORT {
			continue
		}
		if n == ordinal {
			return i
		}
		n++
	}
	return -1
}

func nthFuncDecl(f *ast.File, ordinal int) *ast.FuncDecl {
	n := 0
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if n == ordinal {
			return fn
		}
		n++
	}
	return nil
}

func collectBlocks(root *ast.BlockStmt) []*ast.BlockStmt {
	var blocks []*ast.BlockStmt
	ast.Inspect(root, func(n ast.Node) bool {
		if b, ok := n.(*ast.BlockStmt); ok {
			blocks = append(blocks, b)
		}
		return true
	})
	return blocks
}

func isTrivialBody(body *ast.BlockStmt) bool {
	if body == nil || len(body.List) == 0 {
		return true
	}
	if len(body.List) > 1 {
		return false
	}
	switch s := body.List[0].(type) {
	case *ast.ReturnStmt:
		for _, expr := range s.Results {
			if !isZeroReturnExpr(expr) {
				return false
			}
		}
		return true
	case *ast.ExprStmt:
		call, ok := s.X.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return false
		}
		id, ok := call.Fun.(*ast.Ident)
		if !ok || id.Name != "panic" {
			return false
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		return ok && lit.Kind == token.STRING && lit.Value == `""`
	}
	return false
}

func isZeroReturnExpr(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "nil" || x.Name == "false"
	case *ast.BasicLit:
		return (x.Kind == token.INT && x.Value == "0") ||
			(x.Kind == token.STRING && x.Value == `""`)
	case *ast.StarExpr:
		call, ok := x.X.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return false
		}
		id, ok := call.Fun.(*ast.Ident)
		return ok && id.Name == "new"
	}
	return false
}

func hasNamedResults(fl *ast.FieldList) bool {
	if fl == nil {
		return false
	}
	for _, f := range fl.List {
		if len(f.Names) > 0 {
			return true
		}
	}
	return false
}

func buildHollowBodies(fn *ast.FuncDecl) []func(*ast.FuncDecl) *ast.BlockStmt {
	panicBody := func(*ast.FuncDecl) *ast.BlockStmt {
		return &ast.BlockStmt{
			List: []ast.Stmt{
				&ast.ExprStmt{
					X: &ast.CallExpr{
						Fun: ast.NewIdent("panic"),
						Args: []ast.Expr{
							&ast.BasicLit{Kind: token.STRING, Value: `""`},
						},
					},
				},
			},
		}
	}
	if fn.Type.Results == nil || len(fn.Type.Results.List) == 0 {
		return []func(*ast.FuncDecl) *ast.BlockStmt{
			func(*ast.FuncDecl) *ast.BlockStmt { return &ast.BlockStmt{} },
			panicBody,
		}
	}
	if hasNamedResults(fn.Type.Results) {
		return []func(*ast.FuncDecl) *ast.BlockStmt{
			func(*ast.FuncDecl) *ast.BlockStmt {
				return &ast.BlockStmt{List: []ast.Stmt{&ast.ReturnStmt{}}}
			},
			panicBody,
		}
	}
	return []func(*ast.FuncDecl) *ast.BlockStmt{
		func(target *ast.FuncDecl) *ast.BlockStmt {
			var rets []ast.Expr
			for _, field := range target.Type.Results.List {
				count := len(field.Names)
				if count == 0 {
					count = 1
				}
				for range count {
					rets = append(rets, zeroExprForType(field.Type))
				}
			}
			return &ast.BlockStmt{List: []ast.Stmt{&ast.ReturnStmt{Results: rets}}}
		},
		panicBody,
	}
}

func zeroExprForType(t ast.Expr) ast.Expr {
	switch x := t.(type) {
	case *ast.Ident:
		switch x.Name {
		case "bool":
			return ast.NewIdent("false")
		case "string":
			return &ast.BasicLit{Kind: token.STRING, Value: `""`}
		case "error", "any":
			return ast.NewIdent("nil")
		case "int", "int8", "int16", "int32", "int64",
			"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
			"byte", "rune", "float32", "float64", "complex64", "complex128":
			return &ast.BasicLit{Kind: token.INT, Value: "0"}
		}
	case *ast.StarExpr, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.InterfaceType:
		return ast.NewIdent("nil")
	case *ast.ArrayType:
		if x.Len == nil {
			return ast.NewIdent("nil")
		}
	}
	return &ast.StarExpr{
		X: &ast.CallExpr{
			Fun:  ast.NewIdent("new"),
			Args: []ast.Expr{t},
		},
	}
}

// cleanupUnusedLocalDefs rewrites any newly-unused short-variable declaration
// LHS inside blk to `_` (changing `:=` to `=` when all LHS become `_`) and
// drops unused zero-initialized `var` declarations so statement ddmin can
// remove uses of interleaved local variables without stalling on "declared and
// not used" errors.
func cleanupUnusedLocalDefs(fn *ast.FuncDecl, blk *ast.BlockStmt) {
	if fn == nil || fn.Body == nil || blk == nil {
		return
	}
	namedResults := make(map[string]bool)
	if fn.Type.Results != nil {
		for _, field := range fn.Type.Results.List {
			for _, id := range field.Names {
				namedResults[id.Name] = true
			}
		}
	}
	counts := make(map[string]int, 32)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			counts[id.Name]++
		}
		return true
	})

	kept := make([]ast.Stmt, 0, len(blk.List))
	for _, st := range blk.List {
		switch s := st.(type) {
		case *ast.AssignStmt:
			if s.Tok == token.DEFINE {
				allBlank := true
				for i, lhs := range s.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					if !namedResults[id.Name] && counts[id.Name] == 1 {
						s.Lhs[i] = ast.NewIdent("_")
						continue
					}
					allBlank = false
				}
				if allBlank {
					s.Tok = token.ASSIGN
				}
			}
			kept = append(kept, s)
		case *ast.DeclStmt:
			gd, ok := s.Decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				kept = append(kept, s)
				continue
			}
			newSpecs := make([]ast.Spec, 0, len(gd.Specs))
			for _, sp := range gd.Specs {
				vs, ok := sp.(*ast.ValueSpec)
				if !ok {
					newSpecs = append(newSpecs, sp)
					continue
				}
				if len(vs.Values) == 0 {
					allDead := true
					for _, id := range vs.Names {
						if id.Name == "_" || namedResults[id.Name] || counts[id.Name] > 1 {
							allDead = false
							break
						}
					}
					if allDead {
						continue
					}
				} else {
					for i, id := range vs.Names {
						if id.Name != "_" && !namedResults[id.Name] && counts[id.Name] == 1 {
							vs.Names[i] = ast.NewIdent("_")
						}
					}
				}
				newSpecs = append(newSpecs, vs)
			}
			if len(newSpecs) > 0 {
				gd.Specs = newSpecs
				kept = append(kept, s)
			}
		default:
			kept = append(kept, st)
		}
	}
	blk.List = kept
}

func computeSkipAutoPruneImports(f *ast.File) map[string]bool {
	used := collectUsedIdents(f)
	skip := make(map[string]bool)
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		local, ok := importLocalIdent(imp, path)
		if !ok || !used[local] {
			skip[path] = true
		}
	}
	return skip
}

func pruneUnusedImports(f *ast.File, skipAuto map[string]bool) {
	used := collectUsedIdents(f)
	newDecls := make([]ast.Decl, 0, len(f.Decls))
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			newDecls = append(newDecls, d)
			continue
		}
		newSpecs := make([]ast.Spec, 0, len(gd.Specs))
		for _, sp := range gd.Specs {
			imp, ok := sp.(*ast.ImportSpec)
			if !ok {
				newSpecs = append(newSpecs, sp)
				continue
			}
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil || skipAuto[path] {
				newSpecs = append(newSpecs, imp)
				continue
			}
			local, ok := importLocalIdent(imp, path)
			if !ok || used[local] {
				newSpecs = append(newSpecs, imp)
			}
		}
		if len(newSpecs) > 0 {
			gd.Specs = newSpecs
			newDecls = append(newDecls, gd)
		}
	}
	f.Decls = newDecls
}

func collectUsedIdents(f *ast.File) map[string]bool {
	used := make(map[string]bool, 64)
	for _, d := range f.Decls {
		if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
			continue
		}
		ast.Inspect(d, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				used[id.Name] = true
			}
			return true
		})
	}
	return used
}

func importLocalIdent(imp *ast.ImportSpec, path string) (string, bool) {
	if imp.Name != nil {
		name := imp.Name.Name
		if name == "_" || name == "." || name == "" {
			return "", false
		}
		return name, true
	}
	seg := path
	if idx := strings.LastIndexByte(seg, '/'); idx >= 0 {
		seg = seg[idx+1:]
	}
	if !isSimpleGoIdent(seg) || isMajorVersionSuffix(seg) {
		return "", false
	}
	return seg, true
}

func isSimpleGoIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if r != '_' && !unicode.IsLetter(r) {
				return false
			}
		} else if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func isMajorVersionSuffix(s string) bool {
	if len(s) < 2 || s[0] != 'v' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
