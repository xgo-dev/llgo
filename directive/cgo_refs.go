package directive

import (
	"go/ast"
	"go/token"
)

// hasUnshadowedCReference scans file for any unshadowed selector `cIdent.<ident>`.
// For dot-imported `import . "C"`, conservatively returns true so the file is
// never misclassified as flag-only.
func hasUnshadowedCReference(file *ast.File, cIdent string) bool {
	if file == nil || cIdent == "" || cIdent == "_" {
		return false
	}
	if cIdent == "." {
		return true
	}
	topShadowed := make(map[string]bool)
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name != nil {
				topShadowed[d.Name.Name] = true
			}
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, s := range d.Specs {
				switch sp := s.(type) {
				case *ast.TypeSpec:
					if sp.Name != nil {
						topShadowed[sp.Name.Name] = true
					}
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						topShadowed[n.Name] = true
					}
				}
			}
		}
	}
	if topShadowed[cIdent] {
		return false
	}

	scopes := []map[string]bool{topShadowed}
	isShadowed := func(name string) bool {
		for i := len(scopes) - 1; i >= 0; i-- {
			if scopes[i][name] {
				return true
			}
		}
		return false
	}
	pushScope := func() { scopes = append(scopes, make(map[string]bool)) }
	popScope := func() { scopes = scopes[:len(scopes)-1] }
	declare := func(name string) {
		if name != "" && name != "_" {
			scopes[len(scopes)-1][name] = true
		}
	}
	declareFieldList := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, n := range f.Names {
				declare(n.Name)
			}
		}
	}

	found := false
	var walkExpr func(ast.Expr)
	var walkStmt func(ast.Stmt)
	var walkBlock func(*ast.BlockStmt)

	walkFieldTypes := func(fl *ast.FieldList) {
		if fl == nil || found {
			return
		}
		for _, f := range fl.List {
			walkExpr(f.Type)
		}
	}

	walkExpr = func(e ast.Expr) {
		if e == nil || found {
			return
		}
		switch x := e.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == cIdent && !isShadowed(cIdent) {
				found = true
				return
			}
			walkExpr(x.X)
		case *ast.ParenExpr:
			walkExpr(x.X)
		case *ast.StarExpr:
			walkExpr(x.X)
		case *ast.UnaryExpr:
			walkExpr(x.X)
		case *ast.BinaryExpr:
			walkExpr(x.X)
			walkExpr(x.Y)
		case *ast.IndexExpr:
			walkExpr(x.X)
			walkExpr(x.Index)
		case *ast.IndexListExpr:
			walkExpr(x.X)
			for _, idx := range x.Indices {
				walkExpr(idx)
			}
		case *ast.SliceExpr:
			walkExpr(x.X)
			walkExpr(x.Low)
			walkExpr(x.High)
			walkExpr(x.Max)
		case *ast.TypeAssertExpr:
			walkExpr(x.X)
			walkExpr(x.Type)
		case *ast.CallExpr:
			walkExpr(x.Fun)
			for _, a := range x.Args {
				walkExpr(a)
			}
		case *ast.CompositeLit:
			walkExpr(x.Type)
			for _, elt := range x.Elts {
				walkExpr(elt)
			}
		case *ast.KeyValueExpr:
			walkExpr(x.Key)
			walkExpr(x.Value)
		case *ast.ArrayType:
			walkExpr(x.Len)
			walkExpr(x.Elt)
		case *ast.StructType:
			walkFieldTypes(x.Fields)
		case *ast.InterfaceType:
			walkFieldTypes(x.Methods)
		case *ast.MapType:
			walkExpr(x.Key)
			walkExpr(x.Value)
		case *ast.ChanType:
			walkExpr(x.Value)
		case *ast.Ellipsis:
			walkExpr(x.Elt)
		case *ast.FuncType:
			walkFieldTypes(x.TypeParams)
			walkFieldTypes(x.Params)
			walkFieldTypes(x.Results)
		case *ast.FuncLit:
			pushScope()
			walkFieldTypes(x.Type.TypeParams)
			declareFieldList(x.Type.TypeParams)
			walkFieldTypes(x.Type.Params)
			declareFieldList(x.Type.Params)
			walkFieldTypes(x.Type.Results)
			declareFieldList(x.Type.Results)
			walkBlock(x.Body)
			popScope()
		}
	}

	walkBlock = func(b *ast.BlockStmt) {
		if b == nil || found {
			return
		}
		pushScope()
		for _, st := range b.List {
			walkStmt(st)
		}
		popScope()
	}

	walkStmt = func(s ast.Stmt) {
		if s == nil || found {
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
						walkExpr(v.Type)
						for _, val := range v.Values {
							walkExpr(val)
						}
						for _, n := range v.Names {
							declare(n.Name)
						}
					case *ast.TypeSpec:
						if v.Name != nil {
							declare(v.Name.Name)
						}
						walkExpr(v.Type)
					}
				}
			}
		case *ast.ExprStmt:
			walkExpr(st.X)
		case *ast.SendStmt:
			walkExpr(st.Chan)
			walkExpr(st.Value)
		case *ast.IncDecStmt:
			walkExpr(st.X)
		case *ast.AssignStmt:
			for _, rhs := range st.Rhs {
				walkExpr(rhs)
			}
			if st.Tok == token.DEFINE {
				for _, lhs := range st.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						declare(id.Name)
					} else {
						walkExpr(lhs)
					}
				}
			} else {
				for _, lhs := range st.Lhs {
					walkExpr(lhs)
				}
			}
		case *ast.GoStmt:
			walkExpr(st.Call)
		case *ast.DeferStmt:
			walkExpr(st.Call)
		case *ast.ReturnStmt:
			for _, r := range st.Results {
				walkExpr(r)
			}
		case *ast.LabeledStmt:
			walkStmt(st.Stmt)
		case *ast.IfStmt:
			pushScope()
			walkStmt(st.Init)
			walkExpr(st.Cond)
			walkBlock(st.Body)
			walkStmt(st.Else)
			popScope()
		case *ast.SwitchStmt:
			pushScope()
			walkStmt(st.Init)
			walkExpr(st.Tag)
			walkBlock(st.Body)
			popScope()
		case *ast.TypeSwitchStmt:
			pushScope()
			walkStmt(st.Init)
			walkStmt(st.Assign)
			walkBlock(st.Body)
			popScope()
		case *ast.CaseClause:
			for _, e := range st.List {
				walkExpr(e)
			}
			pushScope()
			for _, b := range st.Body {
				walkStmt(b)
			}
			popScope()
		case *ast.SelectStmt:
			walkBlock(st.Body)
		case *ast.CommClause:
			pushScope()
			walkStmt(st.Comm)
			for _, b := range st.Body {
				walkStmt(b)
			}
			popScope()
		case *ast.ForStmt:
			pushScope()
			walkStmt(st.Init)
			walkExpr(st.Cond)
			walkStmt(st.Post)
			walkBlock(st.Body)
			popScope()
		case *ast.RangeStmt:
			pushScope()
			walkExpr(st.X)
			if st.Tok == token.DEFINE {
				if id, ok := st.Key.(*ast.Ident); ok {
					declare(id.Name)
				}
				if id, ok := st.Value.(*ast.Ident); ok {
					declare(id.Name)
				}
			} else {
				walkExpr(st.Key)
				walkExpr(st.Value)
			}
			walkBlock(st.Body)
			popScope()
		}
	}

	for _, decl := range file.Decls {
		if found {
			break
		}
		switch d := decl.(type) {
		case *ast.FuncDecl:
			pushScope()
			walkFieldTypes(d.Recv)
			declareFieldList(d.Recv)
			walkFieldTypes(d.Type.TypeParams)
			declareFieldList(d.Type.TypeParams)
			walkFieldTypes(d.Type.Params)
			declareFieldList(d.Type.Params)
			walkFieldTypes(d.Type.Results)
			declareFieldList(d.Type.Results)
			walkBlock(d.Body)
			popScope()
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			for _, sp := range d.Specs {
				switch v := sp.(type) {
				case *ast.TypeSpec:
					pushScope()
					walkFieldTypes(v.TypeParams)
					declareFieldList(v.TypeParams)
					walkExpr(v.Type)
					popScope()
				case *ast.ValueSpec:
					walkExpr(v.Type)
					for _, val := range v.Values {
						walkExpr(val)
					}
				}
			}
		}
	}
	return found
}
