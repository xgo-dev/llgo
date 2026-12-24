package specialize

import (
	"go/ast"
	"go/constant"
	"go/token"
	"slices"
	"strconv"
)

// primKind identifies provably predeclared primitive Go types.
type primKind uint8

const (
	primUnknown primKind = iota
	primString
	primBool
	primInt
	primInt8
	primInt16
	primInt32
	primInt64
	primUint
	primUint8
	primUint16
	primUint32
	primUint64
	primUintptr
	primUntypedString
	primUntypedBool
	primUntypedInt
)

func (k primKind) isString() bool {
	return k == primString || k == primUntypedString
}

func (k primKind) isBool() bool {
	return k == primBool || k == primUntypedBool
}

func (k primKind) isSignedInt() bool {
	switch k {
	case primInt, primInt8, primInt16, primInt32, primInt64, primUntypedInt:
		return true
	}
	return false
}

func (k primKind) isUnsignedInt() bool {
	switch k {
	case primUint, primUint8, primUint16, primUint32, primUint64, primUintptr:
		return true
	}
	return false
}

func (k primKind) isInt() bool {
	return k.isSignedInt() || k.isUnsignedInt()
}

func (k primKind) isFmtPrimitive() bool {
	return k.isString() || k.isBool() || k.isInt()
}

func (k primKind) defaultTyped() primKind {
	switch k {
	case primUntypedString:
		return primString
	case primUntypedBool:
		return primBool
	case primUntypedInt:
		return primInt
	default:
		return k
	}
}

var predeclaredPrims = map[string]primKind{
	"string":  primString,
	"bool":    primBool,
	"int":     primInt,
	"int8":    primInt8,
	"int16":   primInt16,
	"int32":   primInt32,
	"rune":    primInt32,
	"int64":   primInt64,
	"uint":    primUint,
	"uint8":   primUint8,
	"byte":    primUint8,
	"uint16":  primUint16,
	"uint32":  primUint32,
	"uint64":  primUint64,
	"uintptr": primUintptr,
}

func lookupPredeclaredPrim(name string) primKind {
	return predeclaredPrims[name]
}

// exprType represents a conservative statically proven type for an expression.
type exprType struct {
	prim       primKind
	structName string // Non-empty only for value of a package-local struct type
}

func unknownExprType() exprType { return exprType{} }

func primExprType(k primKind) exprType { return exprType{prim: k} }

func structExprType(name string) exprType { return exprType{structName: name} }

func (t exprType) isKnown() bool {
	return t.prim != primUnknown || t.structName != ""
}

type constInfo struct {
	typ exprType
	val constant.Value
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
				if len(vs.Names) != len(curVals) {
					continue
				}
				for j, name := range vs.Names {
					if name == nil || name.Name == "_" {
						continue
					}
					raw[name.Name] = rawConst{
						typeExpr: curType,
						valExpr:  curVals[j],
						iotaVal:  int64(idx),
					}
				}
			}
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
				// Named constant type (e.g. `const x MyInt = 1`): do not treat as primitive.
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

// scope tracks lexical shadowing, local variables, and local constants.
type scope struct {
	parent   *scope
	fileImp  *fileImportInfo
	pkgDecls map[string]bool
	vars     map[string]exprType
	consts   map[string]constInfo
	shadowed map[string]bool
}

func newRootScope(c *pkgContext) *scope {
	return &scope{
		pkgDecls: c.pkgDecls,
	}
}

func newFileScope(c *pkgContext, fi *fileImportInfo) *scope {
	return &scope{
		parent:   newRootScope(c),
		fileImp:  fi,
		pkgDecls: c.pkgDecls,
	}
}

func (s *scope) push() *scope {
	return &scope{
		parent:   s,
		fileImp:  s.fileImp,
		pkgDecls: s.pkgDecls,
	}
}

func (s *scope) defineVar(name string, et exprType) {
	if name == "" || name == "_" {
		return
	}
	if s.vars == nil {
		s.vars = make(map[string]exprType)
	}
	if s.shadowed == nil {
		s.shadowed = make(map[string]bool)
	}
	s.vars[name] = et
	s.shadowed[name] = true
	if s.consts != nil {
		delete(s.consts, name)
	}
}

func (s *scope) defineConst(name string, ci constInfo) {
	if name == "" || name == "_" {
		return
	}
	if s.consts == nil {
		s.consts = make(map[string]constInfo)
	}
	if s.shadowed == nil {
		s.shadowed = make(map[string]bool)
	}
	s.consts[name] = ci
	s.shadowed[name] = true
	if s.vars != nil {
		delete(s.vars, name)
	}
}

func (s *scope) defineShadow(name string) {
	if name == "" || name == "_" {
		return
	}
	if s.shadowed == nil {
		s.shadowed = make(map[string]bool)
	}
	s.shadowed[name] = true
	if s.vars != nil {
		delete(s.vars, name)
	}
	if s.consts != nil {
		delete(s.consts, name)
	}
}

func (s *scope) isDeclaredInCurrentBlock(name string) bool {
	return s.shadowed != nil && s.shadowed[name]
}

// isShadowed reports whether name is bound in any local or package scope.
func (s *scope) isShadowed(name string) bool {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.shadowed != nil && cur.shadowed[name] {
			return true
		}
	}
	return s.pkgDecls != nil && s.pkgDecls[name]
}

// resolveImportPath returns the imported package path if ident refers to an
// unshadowed file-scope import.
func (s *scope) resolveImportPath(ident string) (string, bool) {
	if s.fileImp == nil || s.isShadowed(ident) {
		return "", false
	}
	p, ok := s.fileImp.byLocal[ident]
	return p, ok
}

// lookupVar returns the statically known type of a local or package variable.
func (s *scope) lookupVar(c *pkgContext, name string) (exprType, bool) {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.shadowed != nil && cur.shadowed[name] {
			if cur.vars != nil {
				if et, ok := cur.vars[name]; ok {
					return et, true
				}
			}
			// Shadowed by a const, type, or unknown local binding.
			return unknownExprType(), true
		}
	}
	if et, ok := c.pkgVars[name]; ok {
		return et, true
	}
	return unknownExprType(), false
}

// lookupConst returns the statically known constant value of a local or package const.
func (s *scope) lookupConst(c *pkgContext, name string) (constInfo, bool) {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.shadowed != nil && cur.shadowed[name] {
			if cur.consts != nil {
				if ci, ok := cur.consts[name]; ok && ci.val != nil {
					return ci, true
				}
			}
			return constInfo{}, false
		}
	}
	if ci, ok := c.pkgConsts[name]; ok && ci.val != nil {
		return ci, true
	}
	return constInfo{}, false
}

func (c *pkgContext) resolveTypeExpr(expr ast.Expr, sc *scope) exprType {
	id, ok := expr.(*ast.Ident)
	if !ok || id == nil {
		return unknownExprType()
	}
	if pk := lookupPredeclaredPrim(id.Name); pk != primUnknown {
		if sc.isShadowed(id.Name) {
			return unknownExprType()
		}
		return primExprType(pk)
	}
	// Check if id names an unshadowed package-local struct type.
	if !c.structDupes[id.Name] {
		if _, ok := c.structTypes[id.Name]; ok {
			// Verify no inner local declaration shadows the package-level struct name.
			for cur := sc; cur != nil; cur = cur.parent {
				if cur.shadowed != nil && cur.shadowed[id.Name] {
					return unknownExprType()
				}
			}
			return structExprType(id.Name)
		}
	}
	return unknownExprType()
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

func (s *scope) isLocalShadowed(name string) bool {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.shadowed != nil && cur.shadowed[name] {
			return true
		}
	}
	return false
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

// inferExprType conservatively proves the Go type of expr if it is a
// predeclared primitive or package-local struct value.
func (c *pkgContext) inferExprType(expr ast.Expr, sc *scope) exprType {
	if ci, ok := c.evalConstExpr(expr, sc, -1, nil); ok {
		return ci.typ
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return c.inferExprType(e.X, sc)
	case *ast.Ident:
		if et, ok := sc.lookupVar(c, e.Name); ok {
			return et
		}
		return unknownExprType()
	case *ast.CompositeLit:
		if e.Type != nil {
			et := c.resolveTypeExpr(e.Type, sc)
			if et.structName != "" {
				return et
			}
		}
		return unknownExprType()
	case *ast.SelectorExpr:
		// Allow accessing a primitive field on a provably local struct value.
		base := c.inferExprType(e.X, sc)
		if base.structName != "" && !c.structDupes[base.structName] {
			if st := c.structTypes[base.structName]; st != nil && st.Fields != nil {
				for _, fld := range st.Fields.List {
					for _, n := range fld.Names {
						if n != nil && n.Name == e.Sel.Name {
							return c.resolveTypeExpr(fld.Type, newRootScope(c))
						}
					}
				}
			}
		}
		return unknownExprType()
	case *ast.UnaryExpr:
		switch e.Op {
		case token.NOT:
			if c.inferExprType(e.X, sc).prim.isBool() {
				return primExprType(primBool)
			}
		case token.ADD, token.SUB, token.XOR:
			sub := c.inferExprType(e.X, sc)
			if sub.prim.isInt() {
				return primExprType(sub.prim.defaultTyped())
			}
		}
		return unknownExprType()
	case *ast.BinaryExpr:
		switch e.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
			return primExprType(primBool)
		case token.LAND, token.LOR:
			if c.inferExprType(e.X, sc).prim.isBool() && c.inferExprType(e.Y, sc).prim.isBool() {
				return primExprType(primBool)
			}
		case token.ADD:
			lt := c.inferExprType(e.X, sc)
			rt := c.inferExprType(e.Y, sc)
			if lt.prim.isString() && rt.prim.isString() {
				return primExprType(primString)
			}
			if typ, ok := combineIntConstTypes(lt.prim, rt.prim); ok {
				return primExprType(typ.defaultTyped())
			}
		case token.SUB, token.MUL, token.QUO, token.REM, token.AND, token.OR, token.XOR, token.AND_NOT:
			lt := c.inferExprType(e.X, sc)
			rt := c.inferExprType(e.Y, sc)
			if typ, ok := combineIntConstTypes(lt.prim, rt.prim); ok {
				return primExprType(typ.defaultTyped())
			}
		case token.SHL, token.SHR:
			lt := c.inferExprType(e.X, sc)
			if lt.prim.isInt() {
				return primExprType(lt.prim.defaultTyped())
			}
		}
		return unknownExprType()
	case *ast.IndexExpr:
		if c.inferExprType(e.X, sc).prim.isString() {
			return primExprType(primUint8)
		}
		return unknownExprType()
	case *ast.SliceExpr:
		if c.inferExprType(e.X, sc).prim.isString() {
			return primExprType(primString)
		}
		return unknownExprType()
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && !e.Ellipsis.IsValid() {
			if (id.Name == "len" || id.Name == "cap") && len(e.Args) == 1 && !sc.isShadowed(id.Name) {
				return primExprType(primInt)
			}
			if pk := lookupPredeclaredPrim(id.Name); pk != primUnknown && len(e.Args) == 1 && !sc.isShadowed(id.Name) {
				return primExprType(pk)
			}
			// Recognize previously synthesized binary/fmt helpers for nested calls.
			if rt, ok := c.helpers.returnType(id.Name); ok {
				return rt
			}
		}
		return unknownExprType()
	default:
		return unknownExprType()
	}
}
