package specialize

import (
	"go/ast"
	"go/token"
	"slices"
)

// rewriteFile performs a scope-aware, bottom-up rewrite pass over a cloned AST file.
func (c *pkgContext) rewriteFile(fileIdx int, f *ast.File) {
	c.curFileIdx = fileIdx
	sc := newFileScope(c, c.fileImports[fileIdx])
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			c.rewriteFuncDecl(d, sc)
		case *ast.GenDecl:
			c.rewriteGenDecl(d, sc, true)
		}
	}
}

func (c *pkgContext) rewriteFuncDecl(fn *ast.FuncDecl, sc *scope) {
	if fn.Body == nil {
		return
	}
	fsc := sc.push()
	bindTypeParamNames(fn.Recv, fsc)
	if fn.Type != nil && fn.Type.TypeParams != nil {
		for _, field := range fn.Type.TypeParams.List {
			for _, name := range field.Names {
				if name != nil && name.Name != "_" {
					fsc.defineShadow(name.Name)
				}
			}
		}
	}
	// Resolve receiver, parameter, and result types in the outer/type-param scope
	// before binding their local names so signatures like func(fmt int, s fmt.Stringer)
	// resolve consistently with Go scoping rules.
	var bindings []struct {
		name string
		et   exprType
	}
	collectFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			et := c.resolveTypeExpr(field.Type, fsc)
			for _, name := range field.Names {
				if name != nil && name.Name != "_" {
					bindings = append(bindings, struct {
						name string
						et   exprType
					}{name: name.Name, et: et})
				}
			}
		}
	}
	collectFields(fn.Recv)
	if fn.Type != nil {
		collectFields(fn.Type.Params)
		collectFields(fn.Type.Results)
	}
	for _, b := range bindings {
		fsc.defineVar(b.name, b.et)
	}
	c.rewriteBlockStmts(fn.Body, fsc)
}

func bindTypeParamNames(recv *ast.FieldList, sc *scope) {
	if recv == nil || len(recv.List) == 0 {
		return
	}
	expr := recv.List[0].Type
	for {
		switch t := expr.(type) {
		case *ast.ParenExpr:
			expr = t.X
		case *ast.StarExpr:
			expr = t.X
		case *ast.IndexExpr:
			if id, ok := t.Index.(*ast.Ident); ok && id.Name != "_" {
				sc.defineShadow(id.Name)
			}
			return
		case *ast.IndexListExpr:
			for _, idx := range t.Indices {
				if id, ok := idx.(*ast.Ident); ok && id.Name != "_" {
					sc.defineShadow(id.Name)
				}
			}
			return
		default:
			return
		}
	}
}

func (c *pkgContext) bindFieldList(fl *ast.FieldList, sc *scope) {
	if fl == nil {
		return
	}
	var bindings []struct {
		name string
		et   exprType
	}
	for _, field := range fl.List {
		et := c.resolveTypeExpr(field.Type, sc)
		for _, name := range field.Names {
			if name != nil && name.Name != "_" {
				bindings = append(bindings, struct {
					name string
					et   exprType
				}{name: name.Name, et: et})
			}
		}
	}
	for _, b := range bindings {
		sc.defineVar(b.name, b.et)
	}
}

func (c *pkgContext) rewriteGenDecl(gd *ast.GenDecl, sc *scope, topLevel bool) {
	switch gd.Tok {
	case token.VAR:
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, val := range vs.Values {
				vs.Values[i] = c.rewriteExpr(val, sc, callCtxExpr, false)
			}
			if !topLevel {
				if vs.Type != nil {
					et := c.resolveTypeExpr(vs.Type, sc)
					for _, name := range vs.Names {
						sc.defineVar(name.Name, et)
					}
				} else if len(vs.Names) == len(vs.Values) {
					for i, name := range vs.Names {
						et := c.inferExprType(vs.Values[i], sc)
						et.prim = et.prim.defaultTyped()
						sc.defineVar(name.Name, et)
					}
				} else if len(vs.Values) == 1 {
					rets := c.inferMultiReturnTypes(vs.Values[0], sc)
					for i, name := range vs.Names {
						et := unknownExprType()
						if i < len(rets) {
							et = rets[i]
							et.prim = et.prim.defaultTyped()
						}
						sc.defineVar(name.Name, et)
					}
				} else {
					for _, name := range vs.Names {
						sc.defineVar(name.Name, unknownExprType())
					}
				}
			}
		}
	case token.CONST:
		if topLevel {
			return
		}
		var prevType ast.Expr
		var prevVals []ast.Expr
		for idx, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			curType := vs.Type
			curVals := vs.Values
			if len(curVals) == 0 {
				curType = prevType
				curVals = prevVals
			} else {
				prevType = curType
				prevVals = curVals
			}
			for j, name := range vs.Names {
				if name == nil || name.Name == "_" {
					continue
				}
				if j < len(curVals) {
					if ci, ok := c.evalConstExpr(curVals[j], sc, int64(idx), nil); ok {
						if curType != nil {
							et := c.resolveTypeExpr(curType, sc)
							if et.prim.isFmtPrimitive() && constMatchesPrim(ci.val, et.prim) {
								ci.typ = et
								sc.defineConst(name.Name, ci)
								continue
							}
						} else {
							sc.defineConst(name.Name, ci)
							continue
						}
					}
				}
				sc.defineShadow(name.Name)
			}
		}
	case token.TYPE:
		if !topLevel {
			for _, spec := range gd.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil {
					sc.defineShadow(ts.Name.Name)
				}
			}
		}
	}
}

func (c *pkgContext) rewriteBlockStmts(block *ast.BlockStmt, sc *scope) {
	if block == nil {
		return
	}
	for _, stmt := range block.List {
		c.rewriteStmt(stmt, sc)
	}
}

func (c *pkgContext) rewriteStmt(stmt ast.Stmt, sc *scope) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		c.rewriteBlockStmts(s, sc.push())
	case *ast.DeclStmt:
		if gd, ok := s.Decl.(*ast.GenDecl); ok {
			c.rewriteGenDecl(gd, sc, false)
		}
	case *ast.ExprStmt:
		s.X = c.rewriteExpr(s.X, sc, callCtxExprStmt, false)
	case *ast.AssignStmt:
		for i, rhs := range s.Rhs {
			s.Rhs[i] = c.rewriteExpr(rhs, sc, callCtxExpr, false)
		}
		if s.Tok == token.DEFINE {
			if len(s.Lhs) == len(s.Rhs) {
				for i, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						if !sc.isDeclaredInCurrentBlock(id.Name) {
							et := c.inferExprType(s.Rhs[i], sc)
							et.prim = et.prim.defaultTyped()
							sc.defineVar(id.Name, et)
						}
					}
				}
			} else if len(s.Rhs) == 1 {
				rets := c.inferMultiReturnTypes(s.Rhs[0], sc)
				for i, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						if !sc.isDeclaredInCurrentBlock(id.Name) {
							et := unknownExprType()
							if i < len(rets) {
								et = rets[i]
								et.prim = et.prim.defaultTyped()
							}
							sc.defineVar(id.Name, et)
						}
					}
				}
			} else {
				for _, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						if !sc.isDeclaredInCurrentBlock(id.Name) {
							sc.defineVar(id.Name, unknownExprType())
						}
					}
				}
			}
		} else {
			for i, lhs := range s.Lhs {
				s.Lhs[i] = c.rewriteExpr(lhs, sc, callCtxExpr, false)
			}
		}
	case *ast.ReturnStmt:
		for i, r := range s.Results {
			s.Results[i] = c.rewriteExpr(r, sc, callCtxExpr, false)
		}
	case *ast.GoStmt:
		if s.Call != nil {
			if repl := c.rewriteExpr(s.Call, sc, callCtxGoDefer, false); repl != nil {
				if call, ok := repl.(*ast.CallExpr); ok {
					s.Call = call
				}
			}
		}
	case *ast.DeferStmt:
		if s.Call != nil {
			if repl := c.rewriteExpr(s.Call, sc, callCtxGoDefer, false); repl != nil {
				if call, ok := repl.(*ast.CallExpr); ok {
					s.Call = call
				}
			}
		}
	case *ast.SendStmt:
		s.Chan = c.rewriteExpr(s.Chan, sc, callCtxExpr, false)
		s.Value = c.rewriteExpr(s.Value, sc, callCtxExpr, false)
	case *ast.IncDecStmt:
		s.X = c.rewriteExpr(s.X, sc, callCtxExpr, false)
	case *ast.LabeledStmt:
		c.rewriteStmt(s.Stmt, sc)
	case *ast.IfStmt:
		isc := sc.push()
		c.rewriteStmt(s.Init, isc)
		s.Cond = c.rewriteExpr(s.Cond, isc, callCtxExpr, false)
		c.rewriteBlockStmts(s.Body, isc.push())
		if s.Else != nil {
			c.rewriteStmt(s.Else, isc)
		}
	case *ast.ForStmt:
		fsc := sc.push()
		c.rewriteStmt(s.Init, fsc)
		s.Cond = c.rewriteExpr(s.Cond, fsc, callCtxExpr, false)
		c.rewriteStmt(s.Post, fsc)
		c.rewriteBlockStmts(s.Body, fsc.push())
	case *ast.RangeStmt:
		rsc := sc.push()
		s.X = c.rewriteExpr(s.X, rsc, callCtxExpr, false)
		if s.Tok == token.DEFINE {
			keyType := unknownExprType()
			valType := unknownExprType()
			if xt := c.inferExprType(s.X, rsc); xt.isSlice && xt.structName != "" {
				keyType = primExprType(primInt)
				valType = structExprType(xt.structName)
			}
			if id, ok := s.Key.(*ast.Ident); ok && id.Name != "_" {
				rsc.defineVar(id.Name, keyType)
			}
			if id, ok := s.Value.(*ast.Ident); ok && id.Name != "_" {
				rsc.defineVar(id.Name, valType)
			}
		} else {
			s.Key = c.rewriteExpr(s.Key, rsc, callCtxExpr, false)
			s.Value = c.rewriteExpr(s.Value, rsc, callCtxExpr, false)
		}
		c.rewriteBlockStmts(s.Body, rsc.push())
	case *ast.SwitchStmt:
		ssc := sc.push()
		c.rewriteStmt(s.Init, ssc)
		s.Tag = c.rewriteExpr(s.Tag, ssc, callCtxExpr, false)
		if s.Body != nil {
			for _, clause := range s.Body.List {
				cc, ok := clause.(*ast.CaseClause)
				if !ok {
					continue
				}
				for i, e := range cc.List {
					cc.List[i] = c.rewriteExpr(e, ssc, callCtxExpr, false)
				}
				csc := ssc.push()
				for _, st := range cc.Body {
					c.rewriteStmt(st, csc)
				}
			}
		}
	case *ast.TypeSwitchStmt:
		tsc := sc.push()
		c.rewriteStmt(s.Init, tsc)
		switch a := s.Assign.(type) {
		case *ast.AssignStmt:
			for i, rhs := range a.Rhs {
				a.Rhs[i] = c.rewriteExpr(rhs, tsc, callCtxExpr, false)
			}
			if a.Tok == token.DEFINE {
				for _, lhs := range a.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						tsc.defineVar(id.Name, unknownExprType())
					}
				}
			}
		case *ast.ExprStmt:
			a.X = c.rewriteExpr(a.X, tsc, callCtxExpr, false)
		}
		if s.Body != nil {
			for _, clause := range s.Body.List {
				cc, ok := clause.(*ast.CaseClause)
				if !ok {
					continue
				}
				csc := tsc.push()
				for _, st := range cc.Body {
					c.rewriteStmt(st, csc)
				}
			}
		}
	case *ast.SelectStmt:
		if s.Body != nil {
			for _, clause := range s.Body.List {
				cc, ok := clause.(*ast.CommClause)
				if !ok {
					continue
				}
				csc := sc.push()
				c.rewriteStmt(cc.Comm, csc)
				for _, st := range cc.Body {
					c.rewriteStmt(st, csc)
				}
			}
		}
	}
}

type callSiteContext uint8

const (
	callCtxExpr callSiteContext = iota
	callCtxExprStmt
	callCtxGoDefer
)

// rewriteExpr rewrites child expressions bottom-up and then attempts to
// specialize CallExprs. When needsParen is true, a BinaryExpr replacement is
// parenthesized to preserve operator precedence.
func (c *pkgContext) rewriteExpr(expr ast.Expr, sc *scope, callCtx callSiteContext, needsParen bool) ast.Expr {
	if expr == nil {
		return nil
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, false)
		return e
	case *ast.UnaryExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		return e
	case *ast.BinaryExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		e.Y = c.rewriteExpr(e.Y, sc, callCtxExpr, true)
		return e
	case *ast.StarExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		return e
	case *ast.SelectorExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		return e
	case *ast.IndexExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		e.Index = c.rewriteExpr(e.Index, sc, callCtxExpr, false)
		return e
	case *ast.IndexListExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		for i, idx := range e.Indices {
			e.Indices[i] = c.rewriteExpr(idx, sc, callCtxExpr, false)
		}
		return e
	case *ast.SliceExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		e.Low = c.rewriteExpr(e.Low, sc, callCtxExpr, false)
		e.High = c.rewriteExpr(e.High, sc, callCtxExpr, false)
		e.Max = c.rewriteExpr(e.Max, sc, callCtxExpr, false)
		return e
	case *ast.TypeAssertExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		return e
	case *ast.KeyValueExpr:
		e.Key = c.rewriteExpr(e.Key, sc, callCtxExpr, false)
		e.Value = c.rewriteExpr(e.Value, sc, callCtxExpr, false)
		return e
	case *ast.CompositeLit:
		for i, elt := range e.Elts {
			e.Elts[i] = c.rewriteExpr(elt, sc, callCtxExpr, false)
		}
		return e
	case *ast.FuncLit:
		fsc := sc.push()
		if e.Type != nil {
			c.bindFieldList(e.Type.Params, fsc)
			c.bindFieldList(e.Type.Results, fsc)
		}
		c.rewriteBlockStmts(e.Body, fsc)
		return e
	case *ast.CallExpr:
		// First rewrite arguments bottom-up (supporting nested specialized calls).
		for i, arg := range e.Args {
			e.Args[i] = c.rewriteExpr(arg, sc, callCtxExpr, false)
		}
		// Try specializing this call before recursing into e.Fun.
		if c.canRewriteMore() {
			if repl, ok := c.tryRewriteCall(e, sc, callCtx); ok {
				finalRepl := repl
				if needsParen {
					if _, isBin := repl.(*ast.BinaryExpr); isBin {
						finalRepl = &ast.ParenExpr{X: repl}
					}
				}
				c.recordExprEdit(e, finalRepl)
				return finalRepl
			}
		}
		e.Fun = c.rewriteExpr(e.Fun, sc, callCtxExpr, true)
		return e
	default:
		return expr
	}
}

func (c *pkgContext) tryRewriteCall(call *ast.CallExpr, sc *scope, callCtx callSiteContext) (ast.Expr, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return nil, false
	}

	// Direct package call: pkg.Func(...)
	if pkgIdent, ok := sel.X.(*ast.Ident); ok {
		pkgPath, ok := sc.resolveImportPath(pkgIdent.Name)
		if !ok || c.blockedPkgs[pkgPath] {
			return nil, false
		}
		switch pkgPath {
		case pkgPathFmt:
			if c.opts.EnableFmt {
				if repl, ok := c.tryRewriteFmtCall(call, sc, sel.Sel.Name, callCtx); ok {
					c.stats.FmtCallsRewritten++
					return repl, true
				}
			}
		case pkgPathJSON:
			if c.opts.EnableJSON {
				if repl, ok := c.tryRewriteJSONCall(call, sc, sel.Sel.Name); ok {
					c.stats.JSONCallsRewritten++
					return repl, true
				}
			}
		}
		return nil, false
	}

	// Chained package selector call: binary.LittleEndian.Uint32(...)
	if outerSel, ok := sel.X.(*ast.SelectorExpr); ok && outerSel.Sel != nil {
		if pkgIdent, ok := outerSel.X.(*ast.Ident); ok {
			pkgPath, ok := sc.resolveImportPath(pkgIdent.Name)
			if !ok || c.blockedPkgs[pkgPath] {
				return nil, false
			}
			if pkgPath == pkgPathBinary && c.opts.EnableBinary {
				if repl, ok := c.tryRewriteBinaryCall(call, sc, outerSel.Sel.Name, sel.Sel.Name); ok {
					c.stats.BinaryCallsRewritten++
					return repl, true
				}
			}
		}
	}

	return nil, false
}

// helperEntry holds one synthesized Go helper function.
type helperEntry struct {
	name     string
	src      string
	retTypes []exprType
}

// helperImport holds one import required by the synthesized helper file.
type helperImport struct {
	alias string
	path  string
}

// helperSet stores synthesized helpers and imports in deterministic sorted order.
type helperSet struct {
	entries map[string]helperEntry
	imports map[string]helperImport
}

func newHelperSet() *helperSet {
	return &helperSet{
		entries: make(map[string]helperEntry),
		imports: make(map[string]helperImport),
	}
}

func (h *helperSet) add(name, src string, retTypes ...exprType) {
	if _, exists := h.entries[name]; !exists {
		h.entries[name] = helperEntry{name: name, src: src, retTypes: slices.Clone(retTypes)}
	}
}

func (h *helperSet) addImport(alias, path string) {
	key := path + "\x00" + alias
	if _, exists := h.imports[key]; !exists {
		h.imports[key] = helperImport{alias: alias, path: path}
	}
}

func (h *helperSet) sortedImports() []helperImport {
	keys := make([]string, 0, len(h.imports))
	for k := range h.imports {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]helperImport, len(keys))
	for i, k := range keys {
		out[i] = h.imports[k]
	}
	return out
}

func (h *helperSet) importPaths() []string {
	seen := make(map[string]bool, len(h.imports))
	out := make([]string, 0, len(h.imports))
	for _, imp := range h.imports {
		if !seen[imp.path] {
			seen[imp.path] = true
			out = append(out, imp.path)
		}
	}
	slices.Sort(out)
	return out
}

func (h *helperSet) hasAny() bool {
	return len(h.entries) > 0
}

func (h *helperSet) returnType(name string) (exprType, bool) {
	e, ok := h.entries[name]
	if !ok || len(e.retTypes) != 1 || !e.retTypes[0].isKnown() {
		return unknownExprType(), false
	}
	return e.retTypes[0], true
}

func (h *helperSet) returnTypes(name string) []exprType {
	e, ok := h.entries[name]
	if !ok {
		return nil
	}
	return e.retTypes
}

func (c *pkgContext) inferMultiReturnTypes(expr ast.Expr, sc *scope) []exprType {
	call, ok := expr.(*ast.CallExpr)
	if !ok || call.Ellipsis.IsValid() {
		return nil
	}
	if id, ok := call.Fun.(*ast.Ident); ok {
		if rets := c.helpers.returnTypes(id.Name); len(rets) > 0 {
			return rets
		}
		if sc != nil && !sc.isLocalShadowed(id.Name) && !c.pkgFuncDupes[id.Name] {
			if rets := c.pkgFuncs[id.Name]; len(rets) > 0 {
				return rets
			}
		}
		return nil
	}
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel != nil && sc != nil {
		if pkgIdent, ok := sel.X.(*ast.Ident); ok {
			if p, ok := sc.resolveImportPath(pkgIdent.Name); ok && p == pkgPathJSON && sel.Sel.Name == "Marshal" {
				return []exprType{byteSliceExprType(), unknownExprType()}
			}
		}
	}
	return nil
}

func (h *helperSet) sortedEntries() []helperEntry {
	keys := make([]string, 0, len(h.entries))
	for k := range h.entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]helperEntry, len(keys))
	for i, k := range keys {
		out[i] = h.entries[k]
	}
	return out
}
