package specialize

import (
	"go/ast"
	"go/constant"
	"go/token"
	"slices"
	"strconv"
)

// iterConstDecl walks a token.CONST GenDecl, tracking Go's inherited type/value
// expressions and iota index across specs.
func iterConstDecl(
	gd *ast.GenDecl,
	visit func(name string, typeExpr, valExpr ast.Expr, iotaVal int64, matchedLen bool),
) {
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
		matchedLen := len(vs.Names) == len(curVals)
		for j, name := range vs.Names {
			if name == nil || name.Name == "_" {
				continue
			}
			var valExpr ast.Expr
			if j < len(curVals) {
				valExpr = curVals[j]
			}
			visit(name.Name, curType, valExpr, int64(idx), matchedLen)
		}
	}
}

// collectPkgConsts resolves package-level constant specs with cycle detection.
func (c *pkgContext) collectPkgConsts() {
	type rawConst struct {
		typeExpr ast.Expr
		valExpr  ast.Expr
		iotaVal  int64
	}
	raw := make(map[string]rawConst)
	for _, f := range c.files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			iterConstDecl(gd, func(name string, typeExpr, valExpr ast.Expr, iotaVal int64, matchedLen bool) {
				if !matchedLen || valExpr == nil {
					return
				}
				raw[name] = rawConst{
					typeExpr: typeExpr,
					valExpr:  valExpr,
					iotaVal:  iotaVal,
				}
			})
		}
	}

	visiting := make(map[string]bool)
	resolved := make(map[string]bool)
	rootSc := newRootScope(c)

	var resolve func(name string) (constInfo, bool)
	resolve = func(name string) (constInfo, bool) {
		if resolved[name] {
			ci, ok := c.pkgConsts[name]
			return ci, ok && ci.val != nil
		}
		if visiting[name] {
			return constInfo{}, false
		}
		rc, ok := raw[name]
		if !ok {
			return constInfo{}, false
		}
		visiting[name] = true
		defer func() {
			delete(visiting, name)
			resolved[name] = true
		}()

		ci, ok := c.evalConstExpr(rc.valExpr, rootSc, rc.iotaVal, resolve)
		if !ok {
			return constInfo{}, false
		}
		if rc.typeExpr != nil {
			et := c.resolveTypeExpr(rc.typeExpr, rootSc)
			if !et.prim.isFmtPrimitive() {
				// Named or non-fmt constant type: do not treat as fmt primitive.
				return constInfo{}, false
			}
			if !constMatchesPrim(ci.val, et.prim) {
				return constInfo{}, false
			}
			ci.typ = et
		}
		c.pkgConsts[name] = ci
		return ci, true
	}

	// Deterministic resolution order.
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		resolve(name)
	}
}

func constMatchesPrim(val constant.Value, pk primKind) bool {
	if val == nil {
		return false
	}
	switch {
	case pk.isString():
		return val.Kind() == constant.String
	case pk.isBool():
		return val.Kind() == constant.Bool
	case pk.isSignedInt():
		if val.Kind() != constant.Int {
			return false
		}
		_, ok := constant.Int64Val(val)
		return ok
	case pk.isUnsignedInt():
		if val.Kind() != constant.Int {
			return false
		}
		_, ok := constant.Uint64Val(val)
		return ok
	default:
		return false
	}
}

func (c *pkgContext) evalConstExpr(
	expr ast.Expr,
	sc *scope,
	iotaVal int64,
	pkgConstLookup func(string) (constInfo, bool),
) (constInfo, bool) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return c.evalConstExpr(e.X, sc, iotaVal, pkgConstLookup)
	case *ast.BasicLit:
		switch e.Kind {
		case token.STRING:
			s, err := strconv.Unquote(e.Value)
			if err != nil {
				return constInfo{}, false
			}
			return constInfo{typ: primExprType(primUntypedString), val: constant.MakeString(s)}, true
		case token.INT:
			v := constant.MakeFromLiteral(e.Value, token.INT, 0)
			if v.Kind() != constant.Int {
				return constInfo{}, false
			}
			return constInfo{typ: primExprType(primUntypedInt), val: v}, true
		case token.CHAR:
			v := constant.MakeFromLiteral(e.Value, token.CHAR, 0)
			if v.Kind() != constant.Int {
				return constInfo{}, false
			}
			return constInfo{typ: primExprType(primInt32), val: v}, true
		default:
			return constInfo{}, false
		}
	case *ast.Ident:
		if e.Name == "true" && !sc.isShadowed("true") {
			return constInfo{typ: primExprType(primUntypedBool), val: constant.MakeBool(true)}, true
		}
		if e.Name == "false" && !sc.isShadowed("false") {
			return constInfo{typ: primExprType(primUntypedBool), val: constant.MakeBool(false)}, true
		}
		if e.Name == "iota" && iotaVal >= 0 && !sc.isShadowed("iota") {
			return constInfo{typ: primExprType(primUntypedInt), val: constant.MakeInt64(iotaVal)}, true
		}
		if ci, ok := sc.lookupConst(c, e.Name); ok {
			return ci, true
		}
		if pkgConstLookup != nil && !sc.isLocalShadowed(e.Name) {
			if ci, ok := pkgConstLookup(e.Name); ok {
				return ci, true
			}
		}
		return constInfo{}, false
	case *ast.UnaryExpr:
		sub, ok := c.evalConstExpr(e.X, sc, iotaVal, pkgConstLookup)
		if !ok {
			return constInfo{}, false
		}
		switch e.Op {
		case token.ADD, token.SUB:
			if sub.val.Kind() != constant.Int {
				return constInfo{}, false
			}
			res := constant.UnaryOp(e.Op, sub.val, 0)
			if res.Kind() != constant.Int {
				return constInfo{}, false
			}
			if sub.typ.prim != primUntypedInt && !constMatchesPrim(res, sub.typ.prim) {
				return constInfo{}, false
			}
			return constInfo{typ: sub.typ, val: res}, true
		case token.NOT:
			if sub.val.Kind() != constant.Bool {
				return constInfo{}, false
			}
			return constInfo{typ: sub.typ, val: constant.UnaryOp(token.NOT, sub.val, 0)}, true
		default:
			return constInfo{}, false
		}
	case *ast.BinaryExpr:
		lhs, okL := c.evalConstExpr(e.X, sc, iotaVal, pkgConstLookup)
		rhs, okR := c.evalConstExpr(e.Y, sc, iotaVal, pkgConstLookup)
		if !okL || !okR {
			return constInfo{}, false
		}
		if e.Op == token.ADD && lhs.val.Kind() == constant.String && rhs.val.Kind() == constant.String {
			res := constant.BinaryOp(lhs.val, token.ADD, rhs.val)
			typ := primExprType(primUntypedString)
			if lhs.typ.prim == primString || rhs.typ.prim == primString {
				typ = primExprType(primString)
			}
			return constInfo{typ: typ, val: res}, true
		}
		if lhs.val.Kind() == constant.Int && rhs.val.Kind() == constant.Int {
			switch e.Op {
			case token.ADD, token.SUB, token.MUL:
				res := constant.BinaryOp(lhs.val, e.Op, rhs.val)
				typ, ok := combineIntConstTypes(lhs.typ.prim, rhs.typ.prim)
				if !ok {
					return constInfo{}, false
				}
				if typ != primUntypedInt && !constMatchesPrim(res, typ) {
					return constInfo{}, false
				}
				return constInfo{typ: primExprType(typ), val: res}, true
			case token.QUO, token.REM:
				if constant.Sign(rhs.val) == 0 {
					return constInfo{}, false
				}
				if e.Op == token.QUO {
					// Go integer division truncates toward zero.
					l64, ok1 := constant.Int64Val(lhs.val)
					r64, ok2 := constant.Int64Val(rhs.val)
					if !ok1 || !ok2 || (l64 == -1<<63 && r64 == -1) {
						return constInfo{}, false
					}
					typ, ok := combineIntConstTypes(lhs.typ.prim, rhs.typ.prim)
					if !ok {
						return constInfo{}, false
					}
					return constInfo{typ: primExprType(typ), val: constant.MakeInt64(l64 / r64)}, true
				}
				res := constant.BinaryOp(lhs.val, token.REM, rhs.val)
				typ, ok := combineIntConstTypes(lhs.typ.prim, rhs.typ.prim)
				if !ok {
					return constInfo{}, false
				}
				return constInfo{typ: primExprType(typ), val: res}, true
			case token.SHL, token.SHR:
				shift, ok := constant.Uint64Val(rhs.val)
				if !ok || shift > 63 {
					return constInfo{}, false
				}
				res := constant.Shift(lhs.val, e.Op, uint(shift))
				if lhs.typ.prim != primUntypedInt && !constMatchesPrim(res, lhs.typ.prim) {
					return constInfo{}, false
				}
				return constInfo{typ: lhs.typ, val: res}, true
			}
		}
		return constInfo{}, false
	case *ast.CallExpr:
		// Recognize constant predeclared primitive conversions such as uint64(42) or string("a").
		if len(e.Args) == 1 && !e.Ellipsis.IsValid() {
			if id, ok := e.Fun.(*ast.Ident); ok {
				pk := lookupPredeclaredPrim(id.Name)
				if pk != primUnknown && !sc.isShadowed(id.Name) {
					arg, ok := c.evalConstExpr(e.Args[0], sc, iotaVal, pkgConstLookup)
					if ok && constMatchesPrim(arg.val, pk) {
						return constInfo{typ: primExprType(pk), val: arg.val}, true
					}
				}
			}
		}
		return constInfo{}, false
	default:
		return constInfo{}, false
	}
}

func combineIntConstTypes(a, b primKind) (primKind, bool) {
	if a == primUntypedInt {
		return b, b.isInt()
	}
	if b == primUntypedInt {
		return a, a.isInt()
	}
	if a == b && a.isInt() {
		return a, true
	}
	return primUnknown, false
}
