package audit_test

import (
	"fmt"
	"go/ast"
	"go/token"
	"maps"
)

func (idx *auditGraphIndex) auditFuncBody(pf parsedAuditFile, fn *ast.FuncDecl) {
	callerSym := canonicalFuncSym(pf.pkgPath, fn, pf.imports)
	isRuntimeNoSplit := pf.pkgPath == "runtime" && hasGoNoSplitDirective(fn)
	litCounter := 0
	idx.auditBody(pf, callerSym, isRuntimeNoSplit, fn.Recv, fn.Type, fn.Body, nil, &litCounter)
}

func (idx *auditGraphIndex) auditBody(
	pf parsedAuditFile,
	callerSym string,
	isRuntimeNoSplit bool,
	recv *ast.FieldList,
	ft *ast.FuncType,
	body *ast.BlockStmt,
	parent *auditBodyCtx,
	litCounter *int,
) {
	c := newAuditBodyCtx(idx, pf, callerSym, isRuntimeNoSplit, parent, litCounter)
	c.recordFieldList(recv)
	if ft != nil {
		c.recordFieldList(ft.Params)
		c.recordFieldList(ft.Results)
	}

	commaOKAsserts := make(map[*ast.TypeAssertExpr]bool)
	genericCallIndex := make(map[ast.Expr]bool)
	typePosIndex := make(map[ast.Expr]bool)
	mapWriteIndex := make(map[*ast.IndexExpr]bool)
	directLitCalls := make(map[*ast.FuncLit]bool)

	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			if len(x.Lhs) == 2 && len(x.Rhs) == 1 {
				if ta, ok := x.Rhs[0].(*ast.TypeAssertExpr); ok {
					commaOKAsserts[ta] = true
				}
			}
		case *ast.CallExpr:
			if ie, ok := x.Fun.(*ast.IndexExpr); ok {
				genericCallIndex[ie] = true
			}
			if fl, ok := x.Fun.(*ast.FuncLit); ok {
				directLitCalls[fl] = true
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

	stmtsToWalk := body.List
	for i, st := range body.List {
		if catchSym := isGuaranteedCatchBoundaryDefer(st); catchSym != "" {
			idx.g.addEdge(callerSym, catchSym)
			stmtsToWalk = body.List[:i]
			break
		}
	}

	auditFuncLit := func(fl *ast.FuncLit) string {
		if sym, ok := idx.auditedLits[fl]; ok {
			return sym
		}
		*litCounter++
		litSym := fmt.Sprintf("%s$lit%d", callerSym, *litCounter)
		idx.auditedLits[fl] = litSym
		idx.g.declared[litSym] = true
		idx.g.defined[litSym] = true
		if fl.Body != nil {
			idx.auditBody(pf, litSym, isRuntimeNoSplit, nil, fl.Type, fl.Body, c, litCounter)
		}
		return litSym
	}

	checkBinOp := func(op token.Token, lhs, rhs ast.Expr, nz map[string]bool) {
		switch op {
		case token.ADD, token.ADD_ASSIGN:
			_, xLit := lhs.(*ast.BasicLit)
			_, yLit := rhs.(*ast.BasicLit)
			if !(xLit && yLit) && (c.resolveExprKind(lhs) == "string" || c.resolveExprKind(rhs) == "string") {
				idx.g.addEdge(callerSym, implicitStringConcatSink)
			}
		case token.QUO, token.REM, token.QUO_ASSIGN, token.REM_ASSIGN:
			if c.resolveExprKind(lhs) != "float" && c.resolveExprKind(rhs) != "float" {
				if !idx.isKnownNonZeroDivExpr(rhs, c.localConsts, nz, pf.imports) {
					idx.g.addEdge(callerSym, implicitIntDivSink)
				}
			}
		case token.SHL, token.SHR, token.SHL_ASSIGN, token.SHR_ASSIGN:
			if c.resolveExprKind(rhs) != "unsigned" {
				if v, ok := idx.evalSimpleIntConst(rhs, c.localConsts, pf.imports); !ok || v < 0 {
					idx.g.addEdge(callerSym, implicitSignedShiftSink)
				}
			}
		}
	}

	inspectCall := func(x *ast.CallExpr) {
		funExpr := x.Fun
		if ie, ok := funExpr.(*ast.IndexExpr); ok {
			isGenFn := false
			switch base := ie.X.(type) {
			case *ast.Ident:
				isGenFn = !c.localNames[base.Name] && idx.pkgFuncs[pf.pkgPath][base.Name]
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

		if fl, ok := funExpr.(*ast.FuncLit); ok {
			litSym := auditFuncLit(fl)
			idx.g.addEdge(callerSym, litSym)
			return
		}

		if sel, ok := funExpr.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && !c.localNames[id.Name] && pf.imports[id.Name] == "unsafe" {
				switch sel.Sel.Name {
				case "Slice":
					idx.g.addEdge(callerSym, implicitUnsafeSliceSink)
				case "String":
					idx.g.addEdge(callerSym, implicitUnsafeStringSink)
				}
				return
			}
		}

		if c.isTypeConvFun(funExpr, false) {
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
					if id, ok := t.Elt.(*ast.Ident); ok && (id.Name == "rune" || id.Name == "int32") &&
						len(x.Args) == 1 && c.resolveExprKind(x.Args[0]) == "string" {
						idx.g.addEdge(callerSym, implicitStringToRuneSink)
					}
				} else if len(x.Args) == 1 && (c.resolveExprKind(x.Args[0]) == "slice" || c.resolveExprKind(x.Args[0]) == "[]rune") {
					idx.g.addEdge(callerSym, implicitSliceToArraySink)
				}
			case *ast.StarExpr:
				if at, ok := t.X.(*ast.ArrayType); ok && at.Len != nil && len(x.Args) == 1 &&
					(c.resolveExprKind(x.Args[0]) == "slice" || c.resolveExprKind(x.Args[0]) == "[]rune") {
					idx.g.addEdge(callerSym, implicitSliceToArraySink)
				}
			case *ast.Ident:
				if t.Name == "string" && len(x.Args) == 1 && c.resolveExprKind(x.Args[0]) == "[]rune" {
					idx.g.addEdge(callerSym, implicitRuneToStringSink)
				}
			}
			return
		}

		switch fun := funExpr.(type) {
		case *ast.Ident:
			if !c.localNames[fun.Name] {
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
					case "delete":
						idx.g.addEdge(callerSym, implicitMapDeleteSink)
						return
					case "clear":
						if len(x.Args) == 1 {
							ak := c.resolveExprKind(x.Args[0])
							if ak == "slice" || ak == "[]rune" || ak == "array" {
								return
							}
						}
						idx.g.addEdge(callerSym, implicitMapClearSink)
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
			if litSym, ok := c.localFuncLit[fun.Name]; ok && litSym != "" {
				idx.g.addEdge(callerSym, litSym)
				return
			}
			if isVerifiedNonPanicIndirectCall(callerSym, fun.Name) {
				return
			}
			idx.g.addEdge(callerSym, indirectCallSink)
		case *ast.SelectorExpr:
			if id, ok := fun.X.(*ast.Ident); ok && !c.localNames[id.Name] {
				if ip, found := pf.imports[id.Name]; found {
					targetSym := ip + "." + fun.Sel.Name
					if ip == "C" {
						idx.g.addEdge(callerSym, targetSym)
						return
					}
					if idx.pkgVarIsFunc[targetSym] {
						if !isVerifiedNonPanicIndirectCall(callerSym, fun.Sel.Name) {
							idx.g.addEdge(callerSym, indirectCallSink)
						}
						return
					}
					if idx.loadedPkgs[ip] {
						idx.g.addEdge(callerSym, targetSym)
						return
					}
					if isVerifiedNonPanicImportedCall(callerSym, targetSym) {
						return
					}
					idx.g.addEdge(callerSym, unresolvedImportCallSink)
					return
				}
			}
			rp, rt := c.resolveExprType(fun.X)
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
			if c.resolveExprKind(fun.X) == "iface" {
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

	var walkNode func(ast.Node, map[string]bool)
	walkNode = func(root ast.Node, curNZ map[string]bool) {
		ast.Inspect(root, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				// Do NOT attribute closure body directly to callerSym unless invoked.
				if !directLitCalls[x] {
					_ = auditFuncLit(x)
				}
				return false
			case *ast.IfStmt:
				if x.Init != nil {
					walkNode(x.Init, curNZ)
				}
				walkNode(x.Cond, curNZ)
				thenProofs, falseProofs := extractCondNonZeroProofs(x.Cond)
				thenNZ := make(map[string]bool, len(curNZ)+len(thenProofs))
				maps.Copy(thenNZ, curNZ)
				for _, v := range thenProofs {
					thenNZ[v] = true
				}
				walkNode(x.Body, thenNZ)

				if x.Else != nil {
					elseNZ := make(map[string]bool, len(curNZ)+len(falseProofs))
					maps.Copy(elseNZ, curNZ)
					for _, v := range falseProofs {
						elseNZ[v] = true
					}
					walkNode(x.Else, elseNZ)
				} else {
					if blockAlwaysExits(x.Body.List) {
						for _, v := range falseProofs {
							curNZ[v] = true
						}
					} else {
						for _, v := range falseProofs {
							if idx.blockAssignsNonZeroConst(x.Body.List, v, c.localConsts, pf.imports) {
								curNZ[v] = true
							}
						}
					}
				}
				return false
			case *ast.ForStmt:
				loopNZ := make(map[string]bool, len(curNZ))
				maps.Copy(loopNZ, curNZ)
				if x.Init != nil {
					walkNode(x.Init, loopNZ)
				}
				if x.Cond != nil {
					walkNode(x.Cond, loopNZ)
				}
				bodyNZ := make(map[string]bool, len(loopNZ))
				maps.Copy(bodyNZ, loopNZ)
				if x.Cond != nil {
					thenProofs, _ := extractCondNonZeroProofs(x.Cond)
					for _, v := range thenProofs {
						bodyNZ[v] = true
					}
				}
				// Invalidate variables mutated inside the loop before auditing
				// loop body/post on an isolated copy so break/continue proofs
				// never escape the loop into curNZ.
				invalidateAssignedVars(x.Body, curNZ)
				invalidateAssignedVars(x.Post, curNZ)
				if x.Body != nil {
					walkNode(x.Body, bodyNZ)
				}
				if x.Post != nil {
					walkNode(x.Post, bodyNZ)
				}
				return false
			case *ast.RangeStmt:
				if x.X != nil {
					walkNode(x.X, curNZ)
				}
				loopNZ := make(map[string]bool, len(curNZ))
				maps.Copy(loopNZ, curNZ)
				if x.Tok == token.DEFINE {
					if id, ok := x.Key.(*ast.Ident); ok && id.Name != "_" {
						c.localNames[id.Name] = true
						c.localKind[id.Name] = "signed"
						delete(loopNZ, id.Name)
						delete(curNZ, id.Name)
					}
					if id, ok := x.Value.(*ast.Ident); ok && id.Name != "_" {
						c.localNames[id.Name] = true
						delete(loopNZ, id.Name)
						delete(curNZ, id.Name)
					}
				} else {
					if id, ok := x.Key.(*ast.Ident); ok {
						delete(loopNZ, id.Name)
						delete(curNZ, id.Name)
					}
					if id, ok := x.Value.(*ast.Ident); ok {
						delete(loopNZ, id.Name)
						delete(curNZ, id.Name)
					}
				}
				invalidateAssignedVars(x.Body, curNZ)
				if x.Body != nil {
					walkNode(x.Body, loopNZ)
				}
				return false
			case *ast.CaseClause:
				for _, expr := range x.List {
					walkNode(expr, curNZ)
				}
				caseNZ := make(map[string]bool, len(curNZ))
				maps.Copy(caseNZ, curNZ)
				for _, st := range x.Body {
					walkNode(st, caseNZ)
				}
				return false
			case *ast.IncDecStmt:
				if ie, ok := x.X.(*ast.IndexExpr); ok && c.resolveExprKind(ie.X) == "map" {
					mapWriteIndex[ie] = true
				}
				walkNode(x.X, curNZ)
				if id, ok := x.X.(*ast.Ident); ok {
					delete(curNZ, id.Name)
				}
				return false
			case *ast.AssignStmt:
				for _, rhs := range x.Rhs {
					walkNode(rhs, curNZ)
				}
				for _, lhs := range x.Lhs {
					if ie, ok := lhs.(*ast.IndexExpr); ok && c.resolveExprKind(ie.X) == "map" {
						mapWriteIndex[ie] = true
					}
					walkNode(lhs, curNZ)
				}
				if len(x.Lhs) == 1 && len(x.Rhs) == 1 {
					checkBinOp(x.Tok, x.Lhs[0], x.Rhs[0], curNZ)
				}
				if (x.Tok == token.DEFINE || x.Tok == token.ASSIGN) && len(x.Lhs) == len(x.Rhs) {
					for i := range x.Lhs {
						id, ok := x.Lhs[i].(*ast.Ident)
						if !ok || id.Name == "_" {
							continue
						}
						if x.Tok == token.DEFINE {
							c.localNames[id.Name] = true
							if tp, tn := c.resolveExprType(x.Rhs[i]); tn != "" {
								c.localTypes[id.Name] = [2]string{tp, tn}
							}
							if k := c.resolveExprKind(x.Rhs[i]); k != "" {
								c.localKind[id.Name] = k
							}
							if uw := c.resolveExprUintWidth(x.Rhs[i]); uw != 0 {
								c.localUintWidth[id.Name] = uw
							}
							if cl, ok := x.Rhs[i].(*ast.CompositeLit); ok && cl.Type != nil {
								if n, ok := idx.evalArrayLen(cl.Type, c.localConsts, pf.imports); ok {
									c.localArrLen[id.Name] = n
									c.localKind[id.Name] = "array"
								}
							} else if n, ok := c.resolveExprArrayLen(x.Rhs[i]); ok {
								c.localArrLen[id.Name] = n
								c.localKind[id.Name] = "array"
							}
						}
						if fl, ok := x.Rhs[i].(*ast.FuncLit); ok {
							c.localFuncLit[id.Name] = auditFuncLit(fl)
						} else {
							delete(c.localFuncLit, id.Name)
						}
						isNZ := idx.isKnownNonZeroDivExpr(x.Rhs[i], c.localConsts, curNZ, pf.imports)
						if !isNZ {
							if call, ok := x.Rhs[i].(*ast.CallExpr); ok {
								if cid, ok := call.Fun.(*ast.Ident); ok && cid.Name == "gcClassSize" {
									isNZ = true
								}
							}
						}
						if isNZ {
							curNZ[id.Name] = true
						} else {
							delete(curNZ, id.Name)
						}
					}
				} else {
					for _, lhs := range x.Lhs {
						if id, ok := lhs.(*ast.Ident); ok {
							delete(curNZ, id.Name)
							delete(c.localFuncLit, id.Name)
						}
					}
				}
				return false
			case *ast.ValueSpec:
				tp, tn, tk := "", "", ""
				var arrLen int64
				var hasArrLen bool
				var uw int
				if x.Type != nil {
					tp, tn = receiverTypeKey(x.Type, pf.imports, pf.pkgPath)
					tk = classifyASTTypeKind(x.Type)
					uw = classifyUnsignedBitWidth(x.Type)
					arrLen, hasArrLen = idx.evalArrayLen(x.Type, c.localConsts, pf.imports)
				}
				for i, id := range x.Names {
					if id.Name == "_" {
						continue
					}
					c.localNames[id.Name] = true
					if tn != "" {
						c.localTypes[id.Name] = [2]string{tp, tn}
					} else if i < len(x.Values) {
						if vp, vn := c.resolveExprType(x.Values[i]); vn != "" {
							c.localTypes[id.Name] = [2]string{vp, vn}
						}
					}
					if tk != "" {
						c.localKind[id.Name] = tk
					} else if i < len(x.Values) {
						if vk := c.resolveExprKind(x.Values[i]); vk != "" {
							c.localKind[id.Name] = vk
						}
					}
					if uw != 0 {
						c.localUintWidth[id.Name] = uw
					} else if i < len(x.Values) {
						if vuw := c.resolveExprUintWidth(x.Values[i]); vuw != 0 {
							c.localUintWidth[id.Name] = vuw
						}
					}
					if hasArrLen {
						c.localArrLen[id.Name] = arrLen
					} else if i < len(x.Values) {
						if vn, ok := c.resolveExprArrayLen(x.Values[i]); ok {
							c.localArrLen[id.Name] = vn
						}
					}
					if i < len(x.Values) {
						if cv, ok := idx.evalSimpleIntConst(x.Values[i], c.localConsts, pf.imports); ok {
							c.localConsts[id.Name] = cv
						}
						if idx.isKnownNonZeroDivExpr(x.Values[i], c.localConsts, curNZ, pf.imports) {
							curNZ[id.Name] = true
						}
					}
				}
			case *ast.CallExpr:
				inspectCall(x)
			case *ast.BinaryExpr:
				checkBinOp(x.Op, x.X, x.Y, curNZ)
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
					xk := c.resolveExprKind(x.X)
					switch xk {
					case "slice", "[]rune", "string", "ptr-array":
						idx.g.addEdge(callerSym, implicitBoundsCheckSink)
					case "array":
						// Only exempt compile-time constant `0 <= k < N` or unsigned
						// shift/bitmask expressions with proven strict upper bound <= N
						// on a non-pointer fixed-size array `[N]T`.
						n, hasLen := c.resolveExprArrayLen(x.X)
						cv, hasConst := idx.evalSimpleIntConst(x.Index, c.localConsts, pf.imports)
						inBoundsConst := hasLen && hasConst && cv >= 0 && cv < n
						ub, hasUB := c.evalUnsignedUpperBound(x.Index)
						inBoundsUnsigned := hasLen && hasUB && ub <= n
						if !inBoundsConst && !inBoundsUnsigned {
							idx.g.addEdge(callerSym, implicitBoundsCheckSink)
						}
					}
				}
			case *ast.SliceExpr:
				if !isRuntimeNoSplit {
					xk := c.resolveExprKind(x.X)
					// Exact-length `q[:]` in GOROOT readUnaligned{32,64} has nil-check
					// elided by internal/lower's IsNoAllocMapsLookupSym contract.
					if (callerSym == "internal/runtime/maps.readUnaligned32" ||
						callerSym == "internal/runtime/maps.readUnaligned64") &&
						xk == "ptr-array" && x.Low == nil && x.High == nil && x.Max == nil {
						return true
					}
					switch xk {
					case "slice", "[]rune", "string", "ptr-array":
						idx.g.addEdge(callerSym, implicitBoundsCheckSink)
					case "array":
						if x.Low != nil || x.High != nil || x.Max != nil {
							idx.g.addEdge(callerSym, implicitBoundsCheckSink)
						}
					}
				}
			}
			return true
		})
	}

	for _, st := range stmtsToWalk {
		walkNode(st, c.localNonZero)
	}
}
