package dag_test

import (
	"fmt"
	"go/ast"
	"go/token"
)

func (idx *auditGraphIndex) auditFuncBody(pf parsedAuditFile, fn *ast.FuncDecl) {
	callerSym := canonicalFuncSym(pf.pkgPath, fn, pf.imports)
	isRuntimeNoSplit := pf.pkgPath == "runtime" && hasGoNoSplitDirective(fn)
	localTypes := make(map[string][2]string)
	localKind := make(map[string]string)
	localNames := make(map[string]bool)
	localNonZero := make(map[string]bool)
	localConsts := make(map[string]int64, len(idx.pkgConsts[pf.pkgPath]))
	for k, v := range idx.pkgConsts[pf.pkgPath] {
		localConsts[k] = v
	}

	recordFieldList := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			tp, tn := receiverTypeKey(field.Type, pf.imports, pf.pkgPath)
			tk := classifyASTTypeKind(field.Type)
			if tk == "" && tn != "" {
				tk = idx.pkgTypeKind[tp+"."+tn]
			}
			for _, id := range field.Names {
				localNames[id.Name] = true
				if tn != "" {
					localTypes[id.Name] = [2]string{tp, tn}
				}
				if tk != "" {
					localKind[id.Name] = tk
				}
			}
		}
	}
	recordFieldList(fn.Recv)
	recordFieldList(fn.Type.Params)
	recordFieldList(fn.Type.Results)

	var resolveExprType func(ast.Expr) (string, string)
	var resolveExprKind func(ast.Expr) string

	resolveExprType = func(e ast.Expr) (string, string) {
		switch x := e.(type) {
		case *ast.ParenExpr:
			return resolveExprType(x.X)
		case *ast.UnaryExpr:
			return resolveExprType(x.X)
		case *ast.StarExpr:
			return resolveExprType(x.X)
		case *ast.Ident:
			if t, ok := localTypes[x.Name]; ok {
				return t[0], t[1]
			}
			if t, ok := idx.globalVarType[pf.pkgPath+"."+x.Name]; ok {
				return t[0], t[1]
			}
		case *ast.CompositeLit:
			if x.Type != nil {
				return receiverTypeKey(x.Type, pf.imports, pf.pkgPath)
			}
		case *ast.SelectorExpr:
			if bp, bt := resolveExprType(x.X); bt != "" {
				if t, ok := idx.structFieldType[bp+"."+bt+"."+x.Sel.Name]; ok {
					return t[0], t[1]
				}
			}
		case *ast.CallExpr:
			if len(x.Args) == 1 {
				tp, tn := receiverTypeKey(x.Fun, pf.imports, pf.pkgPath)
				if tn != "" && (tp != pf.pkgPath || !idx.pkgFuncs[pf.pkgPath][tn]) {
					return tp, tn
				}
			}
			switch fun := x.Fun.(type) {
			case *ast.Ident:
				if t, ok := idx.funcRetType[pf.pkgPath+"."+fun.Name]; ok {
					return t[0], t[1]
				}
			case *ast.SelectorExpr:
				if id, ok := fun.X.(*ast.Ident); ok {
					if ip, found := pf.imports[id.Name]; found {
						if t, ok := idx.funcRetType[ip+"."+fun.Sel.Name]; ok {
							return t[0], t[1]
						}
					}
				}
				if bp, bt := resolveExprType(fun.X); bt != "" {
					if t, ok := idx.funcRetType[fmt.Sprintf("%s.(%s).%s", bp, bt, fun.Sel.Name)]; ok {
						return t[0], t[1]
					}
				}
			}
		}
		return "", ""
	}

	resolveExprKind = func(e ast.Expr) string {
		switch x := e.(type) {
		case *ast.ParenExpr:
			return resolveExprKind(x.X)
		case *ast.BasicLit:
			switch x.Kind {
			case token.STRING:
				return "string"
			case token.FLOAT, token.IMAG:
				return "float"
			}
		case *ast.Ident:
			if k, ok := localKind[x.Name]; ok {
				return k
			}
			if k, ok := idx.pkgVarKind[pf.pkgPath+"."+x.Name]; ok {
				return k
			}
			if t, ok := localTypes[x.Name]; ok {
				if k := idx.pkgTypeKind[t[0]+"."+t[1]]; k != "" {
					return k
				}
			}
		case *ast.SelectorExpr:
			if bp, bt := resolveExprType(x.X); bt != "" {
				key := bp + "." + bt + "." + x.Sel.Name
				if k, ok := idx.structFieldKind[key]; ok {
					return k
				}
				if t, ok := idx.structFieldType[key]; ok {
					if k := idx.pkgTypeKind[t[0]+"."+t[1]]; k != "" {
						return k
					}
				}
			}
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				return "ptr"
			}
			return resolveExprKind(x.X)
		case *ast.BinaryExpr:
			lk := resolveExprKind(x.X)
			rk := resolveExprKind(x.Y)
			if lk == "string" || rk == "string" {
				return "string"
			}
			if lk == "float" || rk == "float" {
				return "float"
			}
			if lk != "" {
				return lk
			}
			return rk
		case *ast.CompositeLit:
			if x.Type != nil {
				return classifyASTTypeKind(x.Type)
			}
		case *ast.CallExpr:
			if k := classifyASTTypeKind(x.Fun); k != "" {
				return k
			}
			switch fun := x.Fun.(type) {
			case *ast.Ident:
				if fun.Name == "len" || fun.Name == "cap" {
					return "signed"
				}
				if k, ok := idx.funcRetKind[pf.pkgPath+"."+fun.Name]; ok {
					return k
				}
			case *ast.SelectorExpr:
				if id, ok := fun.X.(*ast.Ident); ok {
					if ip, found := pf.imports[id.Name]; found {
						if ip == "unsafe" && (fun.Sel.Name == "Sizeof" || fun.Sel.Name == "Offsetof" || fun.Sel.Name == "Alignof") {
							return "unsigned"
						}
						if k, ok := idx.funcRetKind[ip+"."+fun.Sel.Name]; ok {
							return k
						}
					}
				}
				if bp, bt := resolveExprType(fun.X); bt != "" {
					if k, ok := idx.funcRetKind[fmt.Sprintf("%s.(%s).%s", bp, bt, fun.Sel.Name)]; ok {
						return k
					}
				}
			}
		}
		return ""
	}

	var isTypeConvFun func(ast.Expr) bool
	isTypeConvFun = func(e ast.Expr) bool {
		switch x := e.(type) {
		case *ast.ParenExpr:
			return isTypeConvFun(x.X)
		case *ast.StarExpr:
			if id, ok := x.X.(*ast.Ident); ok && localNames[id.Name] {
				return false
			}
			return isTypeConvFun(x.X)
		case *ast.ArrayType, *ast.StructType, *ast.FuncType, *ast.InterfaceType, *ast.MapType, *ast.ChanType:
			return true
		case *ast.Ident:
			if localNames[x.Name] {
				return false
			}
			return predeclaredTypes[x.Name] || idx.pkgTypes[pf.pkgPath][x.Name]
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && !localNames[id.Name] {
				if ip, found := pf.imports[id.Name]; found {
					if ip == "unsafe" {
						return x.Sel.Name == "Pointer"
					}
					if idx.pkgTypes[ip][x.Sel.Name] {
						return true
					}
					if !idx.pkgFuncs[ip][x.Sel.Name] && !idx.pkgVarIsFunc[ip+"."+x.Sel.Name] &&
						len(x.Sel.Name) > 0 && x.Sel.Name[0] >= 'A' && x.Sel.Name[0] <= 'Z' &&
						idx.pkgFuncs[ip] == nil {
						return true
					}
				}
			}
		}
		return false
	}

	commaOKAsserts := make(map[*ast.TypeAssertExpr]bool)
	genericCallIndex := make(map[ast.Expr]bool)
	typePosIndex := make(map[ast.Expr]bool)
	mapWriteIndex := make(map[*ast.IndexExpr]bool)

	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Lhs) == 2 && len(x.Rhs) == 1 {
				if ta, ok := x.Rhs[0].(*ast.TypeAssertExpr); ok {
					commaOKAsserts[ta] = true
				}
			}
			for _, lhs := range x.Lhs {
				if ie, ok := lhs.(*ast.IndexExpr); ok && resolveExprKind(ie.X) == "map" {
					mapWriteIndex[ie] = true
				}
			}
		case *ast.CallExpr:
			if ie, ok := x.Fun.(*ast.IndexExpr); ok {
				genericCallIndex[ie] = true
			}
		case *ast.CompositeLit:
			if x.Type != nil {
				typePosIndex[x.Type] = true
			}
		case *ast.ValueSpec:
			if x.Type != nil {
				typePosIndex[x.Type] = true
			}
		}
		return true
	})

	stmtsToWalk := fn.Body.List
	for i, st := range fn.Body.List {
		if catchSym := isGuaranteedCatchBoundaryDefer(st); catchSym != "" {
			idx.g.addEdge(callerSym, catchSym)
			stmtsToWalk = fn.Body.List[:i]
			break
		}
	}

	inspectCall := func(x *ast.CallExpr) {
		funExpr := x.Fun
		if ie, ok := funExpr.(*ast.IndexExpr); ok {
			isGenFn := false
			switch base := ie.X.(type) {
			case *ast.Ident:
				isGenFn = !localNames[base.Name] && idx.pkgFuncs[pf.pkgPath][base.Name]
			case *ast.SelectorExpr:
				isGenFn = true
			}
			if !isGenFn {
				idx.g.addEdge(callerSym, indirectCallSink)
				return
			}
			funExpr = ie.X
		} else if ile, ok := funExpr.(*ast.IndexListExpr); ok {
			funExpr = ile.X
		}

		if _, ok := funExpr.(*ast.FuncLit); ok {
			return
		}

		if sel, ok := funExpr.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && !localNames[id.Name] && pf.imports[id.Name] == "unsafe" {
				switch sel.Sel.Name {
				case "Slice":
					idx.g.addEdge(callerSym, implicitUnsafeSliceSink)
				case "String":
					idx.g.addEdge(callerSym, implicitUnsafeStringSink)
				}
				return
			}
		}

		if isTypeConvFun(funExpr) {
			unwrapped := funExpr
			for {
				p, ok := unwrapped.(*ast.ParenExpr)
				if !ok {
					break
				}
				unwrapped = p.X
			}
			switch t := unwrapped.(type) {
			case *ast.ArrayType:
				if t.Len == nil {
					if id, ok := t.Elt.(*ast.Ident); ok && id.Name == "rune" && len(x.Args) == 1 {
						idx.g.addEdge(callerSym, implicitStringToRuneSink)
					}
				} else if len(x.Args) == 1 && resolveExprKind(x.Args[0]) == "slice" {
					idx.g.addEdge(callerSym, implicitSliceToArraySink)
				}
			case *ast.StarExpr:
				if at, ok := t.X.(*ast.ArrayType); ok && at.Len != nil && len(x.Args) == 1 && resolveExprKind(x.Args[0]) == "slice" {
					idx.g.addEdge(callerSym, implicitSliceToArraySink)
				}
			case *ast.Ident:
				if t.Name == "string" && len(x.Args) == 1 && resolveExprKind(x.Args[0]) == "[]rune" {
					idx.g.addEdge(callerSym, implicitRuneToStringSink)
				}
			}
			return
		}

		switch fun := funExpr.(type) {
		case *ast.Ident:
			if !localNames[fun.Name] {
				if fun.Name == "panic" && !idx.pkgFuncs[pf.pkgPath]["panic"] {
					idx.g.addEdge(callerSym, builtinPanicSink)
					return
				}
				if !idx.pkgFuncs[pf.pkgPath][fun.Name] {
					switch fun.Name {
					case "make":
						idx.g.addEdge(callerSym, implicitMakeSink)
						return
					case "append":
						idx.g.addEdge(callerSym, implicitAppendSink)
						return
					case "close":
						idx.g.addEdge(callerSym, implicitCloseSink)
						return
					}
					if predeclaredNonPanicBuiltins[fun.Name] {
						return
					}
				}
				cand := pf.pkgPath + "." + fun.Name
				if idx.pkgFuncs[pf.pkgPath][fun.Name] || unwindSinks[cand] {
					idx.g.addEdge(callerSym, cand)
					return
				}
			}
			if isVerifiedNonPanicIndirectCall(callerSym, fun.Name) {
				return
			}
			idx.g.addEdge(callerSym, indirectCallSink)
		case *ast.SelectorExpr:
			if id, ok := fun.X.(*ast.Ident); ok && !localNames[id.Name] {
				if ip, found := pf.imports[id.Name]; found {
					if idx.pkgVarIsFunc[ip+"."+fun.Sel.Name] {
						if !isVerifiedNonPanicIndirectCall(callerSym, fun.Sel.Name) {
							idx.g.addEdge(callerSym, indirectCallSink)
						}
						return
					}
					idx.g.addEdge(callerSym, ip+"."+fun.Sel.Name)
					return
				}
			}
			rp, rt := resolveExprType(fun.X)
			if rt != "" {
				if idx.structFieldIsFunc[rp+"."+rt+"."+fun.Sel.Name] || idx.ifaceTypes[rp+"."+rt] {
					if !isVerifiedNonPanicIndirectCall(callerSym, fun.Sel.Name) {
						idx.g.addEdge(callerSym, indirectCallSink)
					}
					return
				}
				msym := fmt.Sprintf("%s.(%s).%s", rp, rt, fun.Sel.Name)
				if idx.g.declared[msym] {
					idx.g.addEdge(callerSym, msym)
					return
				}
			}
			if resolveExprKind(fun.X) == "iface" {
				if !isVerifiedNonPanicIndirectCall(callerSym, fun.Sel.Name) {
					idx.g.addEdge(callerSym, indirectCallSink)
				}
				return
			}
			matched := false
			for _, cand := range idx.g.methodsByNm[pf.pkgPath+":"+fun.Sel.Name] {
				idx.g.addEdge(callerSym, cand)
				matched = true
			}
			for _, ip := range pf.imports {
				for _, cand := range idx.g.methodsByNm[ip+":"+fun.Sel.Name] {
					idx.g.addEdge(callerSym, cand)
					matched = true
				}
			}
			if !matched && !isVerifiedNonPanicIndirectCall(callerSym, fun.Sel.Name) {
				idx.g.addEdge(callerSym, indirectCallSink)
			}
		default:
			idx.g.addEdge(callerSym, indirectCallSink)
		}
	}

	var walkNode func(ast.Node)
	walkNode = func(root ast.Node) {
		ast.Inspect(root, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.IfStmt:
				if x.Init != nil {
					walkNode(x.Init)
				}
				walkNode(x.Cond)
				recordNonZeroGuardsInCond(x.Cond, localNonZero)
				walkNode(x.Body)
				if x.Else != nil {
					walkNode(x.Else)
				}
				return false
			case *ast.FuncLit:
				recordFieldList(x.Type.Params)
				recordFieldList(x.Type.Results)
			case *ast.RangeStmt:
				if x.Tok == token.DEFINE {
					if id, ok := x.Key.(*ast.Ident); ok && id.Name != "_" {
						localNames[id.Name] = true
						localKind[id.Name] = "signed"
					}
					if id, ok := x.Value.(*ast.Ident); ok && id.Name != "_" {
						localNames[id.Name] = true
					}
				}
			case *ast.AssignStmt:
				for _, rhs := range x.Rhs {
					walkNode(rhs)
				}
				for _, lhs := range x.Lhs {
					walkNode(lhs)
				}
				if (x.Tok == token.DEFINE || x.Tok == token.ASSIGN) && len(x.Lhs) == len(x.Rhs) {
					for i := range x.Lhs {
						id, ok := x.Lhs[i].(*ast.Ident)
						if !ok || id.Name == "_" {
							continue
						}
						if x.Tok == token.DEFINE {
							localNames[id.Name] = true
							if tp, tn := resolveExprType(x.Rhs[i]); tn != "" {
								localTypes[id.Name] = [2]string{tp, tn}
							}
							if k := resolveExprKind(x.Rhs[i]); k != "" {
								localKind[id.Name] = k
							}
						}
						if isKnownNonZeroDivExpr(x.Rhs[i], localConsts, localNonZero, pf.imports) {
							localNonZero[id.Name] = true
						}
						if call, ok := x.Rhs[i].(*ast.CallExpr); ok {
							if cid, ok := call.Fun.(*ast.Ident); ok && cid.Name == "gcClassSize" {
								localNonZero[id.Name] = true
							}
						}
					}
				}
				return false
			case *ast.ValueSpec:
				tp, tn, tk := "", "", ""
				if x.Type != nil {
					tp, tn = receiverTypeKey(x.Type, pf.imports, pf.pkgPath)
					tk = classifyASTTypeKind(x.Type)
				}
				for i, id := range x.Names {
					if id.Name == "_" {
						continue
					}
					localNames[id.Name] = true
					if tn != "" {
						localTypes[id.Name] = [2]string{tp, tn}
					} else if i < len(x.Values) {
						if vp, vn := resolveExprType(x.Values[i]); vn != "" {
							localTypes[id.Name] = [2]string{vp, vn}
						}
					}
					if tk != "" {
						localKind[id.Name] = tk
					} else if i < len(x.Values) {
						if vk := resolveExprKind(x.Values[i]); vk != "" {
							localKind[id.Name] = vk
						}
					}
					if i < len(x.Values) {
						if cv, ok := evalSimpleIntConst(x.Values[i], localConsts, pf.imports); ok {
							localConsts[id.Name] = cv
						}
						if isKnownNonZeroDivExpr(x.Values[i], localConsts, localNonZero, pf.imports) {
							localNonZero[id.Name] = true
						}
					}
				}
			case *ast.CallExpr:
				inspectCall(x)
			case *ast.BinaryExpr:
				switch x.Op {
				case token.ADD:
					_, xLit := x.X.(*ast.BasicLit)
					_, yLit := x.Y.(*ast.BasicLit)
					if !(xLit && yLit) && (resolveExprKind(x.X) == "string" || resolveExprKind(x.Y) == "string") {
						idx.g.addEdge(callerSym, implicitStringConcatSink)
					}
				case token.QUO, token.REM:
					if resolveExprKind(x.X) != "float" && resolveExprKind(x.Y) != "float" {
						if !isKnownNonZeroDivExpr(x.Y, localConsts, localNonZero, pf.imports) {
							idx.g.addEdge(callerSym, implicitIntDivSink)
						}
					}
				case token.SHL, token.SHR:
					if resolveExprKind(x.Y) != "unsigned" {
						if v, ok := evalSimpleIntConst(x.Y, localConsts, pf.imports); !ok || v < 0 {
							idx.g.addEdge(callerSym, implicitSignedShiftSink)
						}
					}
				}
			case *ast.TypeAssertExpr:
				if x.Type != nil && !commaOKAsserts[x] {
					idx.g.addEdge(callerSym, implicitTypeAssertSink)
				}
			case *ast.SendStmt:
				idx.g.addEdge(callerSym, implicitChanSendSink)
			case *ast.IndexExpr:
				if genericCallIndex[x] || typePosIndex[x] {
					return true
				}
				if mapWriteIndex[x] {
					idx.g.addEdge(callerSym, implicitMapAssignSink)
					return true
				}
				if !isRuntimeNoSplit {
					xk := resolveExprKind(x.X)
					if xk == "slice" || xk == "string" {
						idx.g.addEdge(callerSym, implicitBoundsCheckSink)
					}
				}
			case *ast.SliceExpr:
				if !isRuntimeNoSplit {
					xk := resolveExprKind(x.X)
					if xk == "slice" || xk == "string" {
						idx.g.addEdge(callerSym, implicitBoundsCheckSink)
					}
				}
			}
			return true
		})
	}

	for _, st := range stmtsToWalk {
		walkNode(st)
	}
}
