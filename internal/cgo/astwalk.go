package cgo

import (
	"go/ast"
	"go/token"
)

// astWalkHook customizes walkScopedFile. Returning (repl, descend) lets callers
// either inspect read-only (return e, true) or rewrite subtrees in place.
type astWalkHook func(e ast.Expr, inCall bool, assignArity int, sc *scopeTracker) (ast.Expr, bool)

// walkScopedFile performs a single lexically-scoped walk of file, tracking
// variable shadowing and assignment/return arity for both read-only analysis
// (mutate=false) and AST rewriting (mutate=true).
func walkScopedFile(file *ast.File, mutate bool, hook astWalkHook) {
	if file == nil {
		return
	}
	sc := newScopeTracker(file)
	var retCounts []int
	curRet := func() int {
		if len(retCounts) == 0 {
			return 0
		}
		return retCounts[len(retCounts)-1]
	}

	var walkExpr func(ast.Expr, bool, int) ast.Expr
	var walkStmt func(ast.Stmt)
	var walkBlock func(*ast.BlockStmt)

	walkFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			r := walkExpr(f.Type, false, 0)
			if mutate {
				f.Type = r
			}
		}
	}

	setExpr := func(dst *ast.Expr, inCall bool, arity int) {
		r := walkExpr(*dst, inCall, arity)
		if mutate {
			*dst = r
		}
	}

	walkExpr = func(e ast.Expr, inCall bool, arity int) ast.Expr {
		if e == nil {
			return nil
		}
		repl, descend := hook(e, inCall, arity, sc)
		if mutate {
			e = repl
		}
		if !descend || e == nil {
			return e
		}
		switch x := e.(type) {
		case *ast.CallExpr:
			setExpr(&x.Fun, true, arity)
			for i := range x.Args {
				setExpr(&x.Args[i], false, 0)
			}
		case *ast.ParenExpr:
			setExpr(&x.X, inCall, arity)
		case *ast.StarExpr:
			setExpr(&x.X, false, 0)
		case *ast.SelectorExpr:
			setExpr(&x.X, false, 0)
		case *ast.UnaryExpr:
			setExpr(&x.X, false, 0)
		case *ast.BinaryExpr:
			setExpr(&x.X, false, 0)
			setExpr(&x.Y, false, 0)
		case *ast.IndexExpr:
			setExpr(&x.X, false, 0)
			setExpr(&x.Index, false, 0)
		case *ast.IndexListExpr:
			setExpr(&x.X, false, 0)
			for i := range x.Indices {
				setExpr(&x.Indices[i], false, 0)
			}
		case *ast.SliceExpr:
			setExpr(&x.X, false, 0)
			setExpr(&x.Low, false, 0)
			setExpr(&x.High, false, 0)
			setExpr(&x.Max, false, 0)
		case *ast.TypeAssertExpr:
			setExpr(&x.X, false, 0)
			setExpr(&x.Type, false, 0)
		case *ast.CompositeLit:
			setExpr(&x.Type, false, 0)
			for i := range x.Elts {
				setExpr(&x.Elts[i], false, 0)
			}
		case *ast.KeyValueExpr:
			setExpr(&x.Key, false, 0)
			setExpr(&x.Value, false, 0)
		case *ast.ArrayType:
			setExpr(&x.Len, false, 0)
			setExpr(&x.Elt, false, 0)
		case *ast.StructType:
			walkFields(x.Fields)
		case *ast.InterfaceType:
			walkFields(x.Methods)
		case *ast.MapType:
			setExpr(&x.Key, false, 0)
			setExpr(&x.Value, false, 0)
		case *ast.ChanType:
			setExpr(&x.Value, false, 0)
		case *ast.Ellipsis:
			setExpr(&x.Elt, false, 0)
		case *ast.FuncType:
			walkFields(x.TypeParams)
			walkFields(x.Params)
			walkFields(x.Results)
		case *ast.FuncLit:
			sc.push()
			walkFields(x.Type.TypeParams)
			sc.declareFieldList(x.Type.TypeParams)
			walkFields(x.Type.Params)
			sc.declareFieldList(x.Type.Params)
			walkFields(x.Type.Results)
			sc.declareFieldList(x.Type.Results)
			retCounts = append(retCounts, countFieldListResults(x.Type.Results))
			walkBlock(x.Body)
			retCounts = retCounts[:len(retCounts)-1]
			sc.pop()
		}
		return e
	}

	walkBlock = func(b *ast.BlockStmt) {
		if b == nil {
			return
		}
		sc.push()
		for _, st := range b.List {
			walkStmt(st)
		}
		sc.pop()
	}

	walkStmt = func(s ast.Stmt) {
		if s == nil {
			return
		}
		switch st := s.(type) {
		case *ast.BlockStmt:
			walkBlock(st)
		case *ast.DeclStmt:
			if gd, ok := st.Decl.(*ast.GenDecl); ok {
				for _, sp := range gd.Specs {
					switch v := sp.(type) {
					case *ast.ValueSpec:
						setExpr(&v.Type, false, 0)
						arity := 0
						if len(v.Values) == 1 && (len(v.Names) == 1 || len(v.Names) == 2) {
							arity = len(v.Names)
						}
						for i := range v.Values {
							setExpr(&v.Values[i], false, arity)
						}
						for _, n := range v.Names {
							sc.declare(n.Name)
						}
					case *ast.TypeSpec:
						if v.Name != nil {
							sc.declare(v.Name.Name)
						}
						setExpr(&v.Type, false, 0)
					}
				}
			}
		case *ast.ExprStmt:
			setExpr(&st.X, false, 0)
		case *ast.SendStmt:
			setExpr(&st.Chan, false, 0)
			setExpr(&st.Value, false, 0)
		case *ast.IncDecStmt:
			setExpr(&st.X, false, 0)
		case *ast.AssignStmt:
			arity := 0
			if len(st.Rhs) == 1 && (len(st.Lhs) == 1 || len(st.Lhs) == 2) {
				arity = len(st.Lhs)
			}
			for i := range st.Rhs {
				setExpr(&st.Rhs[i], false, arity)
			}
			for i, lhs := range st.Lhs {
				if st.Tok == token.DEFINE {
					if id, ok := lhs.(*ast.Ident); ok {
						sc.declare(id.Name)
						continue
					}
				}
				setExpr(&st.Lhs[i], false, 0)
			}
		case *ast.GoStmt:
			if r, ok := walkExpr(st.Call, false, 0).(*ast.CallExpr); ok && mutate {
				st.Call = r
			}
		case *ast.DeferStmt:
			if r, ok := walkExpr(st.Call, false, 0).(*ast.CallExpr); ok && mutate {
				st.Call = r
			}
		case *ast.ReturnStmt:
			arity := 0
			if len(st.Results) == 1 {
				if rc := curRet(); rc == 1 || rc == 2 {
					arity = rc
				}
			}
			for i := range st.Results {
				setExpr(&st.Results[i], false, arity)
			}
		case *ast.LabeledStmt:
			walkStmt(st.Stmt)
		case *ast.IfStmt:
			sc.push()
			walkStmt(st.Init)
			setExpr(&st.Cond, false, 0)
			walkBlock(st.Body)
			walkStmt(st.Else)
			sc.pop()
		case *ast.SwitchStmt:
			sc.push()
			walkStmt(st.Init)
			setExpr(&st.Tag, false, 0)
			walkBlock(st.Body)
			sc.pop()
		case *ast.TypeSwitchStmt:
			sc.push()
			walkStmt(st.Init)
			walkStmt(st.Assign)
			walkBlock(st.Body)
			sc.pop()
		case *ast.CaseClause:
			for i := range st.List {
				setExpr(&st.List[i], false, 0)
			}
			sc.push()
			for _, b := range st.Body {
				walkStmt(b)
			}
			sc.pop()
		case *ast.SelectStmt:
			walkBlock(st.Body)
		case *ast.CommClause:
			sc.push()
			walkStmt(st.Comm)
			for _, b := range st.Body {
				walkStmt(b)
			}
			sc.pop()
		case *ast.ForStmt:
			sc.push()
			walkStmt(st.Init)
			setExpr(&st.Cond, false, 0)
			walkStmt(st.Post)
			walkBlock(st.Body)
			sc.pop()
		case *ast.RangeStmt:
			sc.push()
			setExpr(&st.X, false, 0)
			if st.Tok == token.DEFINE {
				if id, ok := st.Key.(*ast.Ident); ok {
					sc.declare(id.Name)
				}
				if id, ok := st.Value.(*ast.Ident); ok {
					sc.declare(id.Name)
				}
			} else {
				setExpr(&st.Key, false, 0)
				setExpr(&st.Value, false, 0)
			}
			walkBlock(st.Body)
			sc.pop()
		}
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			sc.push()
			walkFields(d.Recv)
			sc.declareFieldList(d.Recv)
			walkFields(d.Type.TypeParams)
			sc.declareFieldList(d.Type.TypeParams)
			walkFields(d.Type.Params)
			sc.declareFieldList(d.Type.Params)
			walkFields(d.Type.Results)
			sc.declareFieldList(d.Type.Results)
			retCounts = append(retCounts, countFieldListResults(d.Type.Results))
			walkBlock(d.Body)
			retCounts = retCounts[:len(retCounts)-1]
			sc.pop()
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, sp := range d.Specs {
				switch v := sp.(type) {
				case *ast.TypeSpec:
					sc.push()
					walkFields(v.TypeParams)
					sc.declareFieldList(v.TypeParams)
					setExpr(&v.Type, false, 0)
					sc.pop()
				case *ast.ValueSpec:
					setExpr(&v.Type, false, 0)
					for i := range v.Values {
						setExpr(&v.Values[i], false, 0)
					}
				}
			}
		}
	}
}

func collectCRefs(filename string, file *ast.File) []CRef {
	var refs []CRef
	walkScopedFile(file, false, func(e ast.Expr, inCall bool, arity int, sc *scopeTracker) (ast.Expr, bool) {
		if sc.isLocallyShadowed("C") {
			return e, true
		}
		switch x := e.(type) {
		case *ast.StarExpr:
			if sel, ok := x.X.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "C" && sel.Sel.Name == "void" {
					refs = append(refs, CRef{File: filename, Name: "void", Pos: sel.Pos(), IsPtrVoid: true})
					return e, false
				}
			}
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "C" {
				refs = append(refs, CRef{
					File: filename, Name: x.Sel.Name, Pos: x.Pos(), InCall: inCall,
					UsesErrno: arity == 2 && inCall, InSingleAssign: arity == 1 && inCall,
				})
				return e, false
			}
		}
		return e, true
	})
	return refs
}

func countFieldListResults(fl *ast.FieldList) int {
	if fl == nil {
		return 0
	}
	n := 0
	for _, f := range fl.List {
		n += max(len(f.Names), 1)
	}
	return n
}

type scopeTracker struct{ scopes []map[string]bool }

func newScopeTracker(file *ast.File) *scopeTracker {
	top := make(map[string]bool)
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name != nil {
				top[d.Name.Name] = true
			}
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, s := range d.Specs {
				switch sp := s.(type) {
				case *ast.TypeSpec:
					if sp.Name != nil {
						top[sp.Name.Name] = true
					}
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						top[n.Name] = true
					}
				}
			}
		}
	}
	return &scopeTracker{scopes: []map[string]bool{top}}
}

func (s *scopeTracker) push() { s.scopes = append(s.scopes, make(map[string]bool)) }
func (s *scopeTracker) pop()  { s.scopes = s.scopes[:len(s.scopes)-1] }
func (s *scopeTracker) declare(name string) {
	if name != "" && name != "_" {
		s.scopes[len(s.scopes)-1][name] = true
	}
}
func (s *scopeTracker) declareFieldList(fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		for _, n := range f.Names {
			s.declare(n.Name)
		}
	}
}
func (s *scopeTracker) isShadowed(name string) bool {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if s.scopes[i][name] {
			return true
		}
	}
	return false
}

// isLocallyShadowed reports whether name is declared in any inner lexical scope
// (excluding package-level declarations in scopes[0]). In Go/cgo, `import "C"`
// lives in file scope and is stripped before Go typechecking, so a package-level
// `type C struct{...}` in the same file does not shadow `C.<sym>` references.
func (s *scopeTracker) isLocallyShadowed(name string) bool {
	for i := len(s.scopes) - 1; i >= 1; i-- {
		if s.scopes[i][name] {
			return true
		}
	}
	return false
}
