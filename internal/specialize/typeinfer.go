package specialize

import (
	"go/ast"
	"go/constant"
	"go/token"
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
	primFloat32
	primFloat64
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

func (k primKind) isFloat() bool {
	return k == primFloat32 || k == primFloat64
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

func (k primKind) goTypeName() string {
	switch k {
	case primString:
		return "string"
	case primBool:
		return "bool"
	case primInt:
		return "int"
	case primInt8:
		return "int8"
	case primInt16:
		return "int16"
	case primInt32:
		return "int32"
	case primInt64:
		return "int64"
	case primUint:
		return "uint"
	case primUint8:
		return "uint8"
	case primUint16:
		return "uint16"
	case primUint32:
		return "uint32"
	case primUint64:
		return "uint64"
	case primUintptr:
		return "uintptr"
	case primFloat32:
		return "float32"
	case primFloat64:
		return "float64"
	default:
		return ""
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
	"float32": primFloat32,
	"float64": primFloat64,
}

func lookupPredeclaredPrim(name string) primKind {
	return predeclaredPrims[name]
}

// exprType represents a conservative statically proven type for an expression.
type exprType struct {
	prim        primKind
	structName  string // Non-empty for a package-local struct T, *T, or []T
	isPtr       bool   // True when *structName
	isSlice     bool   // True when []structName
	isByteSlice bool   // True when provably []byte / []uint8
}

func unknownExprType() exprType { return exprType{} }

func primExprType(k primKind) exprType { return exprType{prim: k} }

func structExprType(name string) exprType { return exprType{structName: name} }

func ptrStructExprType(name string) exprType { return exprType{structName: name, isPtr: true} }

func sliceStructExprType(name string) exprType { return exprType{structName: name, isSlice: true} }

func byteSliceExprType() exprType { return exprType{isByteSlice: true} }

func (t exprType) isKnown() bool {
	return t.prim != primUnknown || t.structName != "" || t.isByteSlice
}

type constInfo struct {
	typ exprType
	val constant.Value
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
		pkgDecls: c.schema.pkgDecls,
	}
}

func newFileScope(c *pkgContext, fi *fileImportInfo) *scope {
	return &scope{
		parent:   newRootScope(c),
		fileImp:  fi,
		pkgDecls: c.schema.pkgDecls,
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

func (s *scope) isLocalShadowed(name string) bool {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.shadowed != nil && cur.shadowed[name] {
			return true
		}
	}
	return false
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

func unwrapParens(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}

func (c *pkgContext) resolveTypeExpr(expr ast.Expr, sc *scope) exprType {
	switch t := unwrapParens(expr).(type) {
	case *ast.Ident:
		if pk := lookupPredeclaredPrim(t.Name); pk != primUnknown {
			if sc.isShadowed(t.Name) {
				return unknownExprType()
			}
			return primExprType(pk)
		}
		// Check if id names an unshadowed package-local struct type.
		if !c.schema.structDupes[t.Name] {
			if _, ok := c.schema.structTypes[t.Name]; ok {
				if sc.isLocalShadowed(t.Name) {
					return unknownExprType()
				}
				return structExprType(t.Name)
			}
		}
		return unknownExprType()
	case *ast.StarExpr:
		inner := c.resolveTypeExpr(t.X, sc)
		if inner.structName != "" && !inner.isPtr && !inner.isSlice {
			return ptrStructExprType(inner.structName)
		}
		return unknownExprType()
	case *ast.ArrayType:
		if t.Len != nil {
			return unknownExprType()
		}
		elt := c.resolveTypeExpr(t.Elt, sc)
		if elt.prim == primUint8 {
			return byteSliceExprType()
		}
		if elt.structName != "" && !elt.isPtr && !elt.isSlice {
			return sliceStructExprType(elt.structName)
		}
		return unknownExprType()
	default:
		return unknownExprType()
	}
}

// inferExprType conservatively proves the Go type of expr if it is a
// predeclared primitive, []byte, or package-local struct (or pointer to one).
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
			if (et.structName != "" && !et.isPtr) || et.isByteSlice {
				return et
			}
		}
		return unknownExprType()
	case *ast.SelectorExpr:
		// Allow accessing a field on a provably local struct or *struct.
		base := c.inferExprType(e.X, sc)
		if base.structName != "" && !base.isSlice && !c.schema.structDupes[base.structName] {
			if st := c.schema.structTypes[base.structName]; st != nil && st.Fields != nil {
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
	case *ast.StarExpr:
		sub := c.inferExprType(e.X, sc)
		if sub.structName != "" && sub.isPtr {
			return structExprType(sub.structName)
		}
		return unknownExprType()
	case *ast.UnaryExpr:
		switch e.Op {
		case token.AND:
			sub := c.inferExprType(e.X, sc)
			if sub.structName != "" && !sub.isPtr && !sub.isSlice {
				return ptrStructExprType(sub.structName)
			}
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
		sub := c.inferExprType(e.X, sc)
		if sub.prim.isString() || sub.isByteSlice {
			return primExprType(primUint8)
		}
		if sub.isSlice && sub.structName != "" {
			return structExprType(sub.structName)
		}
		return unknownExprType()
	case *ast.SliceExpr:
		sub := c.inferExprType(e.X, sc)
		if sub.prim.isString() {
			return primExprType(primString)
		}
		if sub.isByteSlice || sub.isSlice {
			return sub
		}
		return unknownExprType()
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "append" && len(e.Args) >= 1 && !sc.isShadowed(id.Name) {
			arg0 := c.inferExprType(e.Args[0], sc)
			if arg0.isByteSlice || arg0.isSlice {
				return arg0
			}
			return unknownExprType()
		}
		if e.Ellipsis.IsValid() {
			return unknownExprType()
		}
		// Recognize []byte(expr) type conversion.
		if at, ok := e.Fun.(*ast.ArrayType); ok && len(e.Args) == 1 {
			if c.resolveTypeExpr(at, sc).isByteSlice {
				return byteSliceExprType()
			}
			return unknownExprType()
		}
		if id, ok := e.Fun.(*ast.Ident); ok {
			if (id.Name == "len" || id.Name == "cap") && len(e.Args) == 1 && !sc.isShadowed(id.Name) {
				return primExprType(primInt)
			}
			if id.Name == "make" && (len(e.Args) == 2 || len(e.Args) == 3) && !sc.isShadowed(id.Name) {
				if et := c.resolveTypeExpr(e.Args[0], sc); et.isByteSlice || et.isSlice {
					return et
				}
			}
			if id.Name == "new" && len(e.Args) == 1 && !sc.isShadowed(id.Name) {
				if et := c.resolveTypeExpr(e.Args[0], sc); et.structName != "" && !et.isPtr && !et.isSlice {
					return ptrStructExprType(et.structName)
				}
			}
			if pk := lookupPredeclaredPrim(id.Name); pk != primUnknown && len(e.Args) == 1 && !sc.isShadowed(id.Name) {
				return primExprType(pk)
			}
			// Recognize previously synthesized binary/fmt/json helpers for nested calls.
			if rt, ok := c.helpers.returnType(id.Name); ok {
				return rt
			}
			// Recognize package-local non-generic single-return functions.
			if !sc.isLocalShadowed(id.Name) && !c.pkgFuncDupes[id.Name] {
				if rets := c.pkgFuncs[id.Name]; len(rets) == 1 && rets[0].isKnown() {
					return rets[0]
				}
			}
		}
		return unknownExprType()
	default:
		return unknownExprType()
	}
}

// bindInferredValues infers default-typed expression types for count LHS targets
// from rhs expressions (handling 1-to-1, single multi-return call, or mismatch).
func (c *pkgContext) bindInferredValues(sc *scope, rhs []ast.Expr, count int, assign func(i int, et exprType)) {
	switch {
	case count == len(rhs):
		for i := range count {
			et := c.inferExprType(rhs[i], sc)
			et.prim = et.prim.defaultTyped()
			assign(i, et)
		}
	case len(rhs) == 1:
		rets := c.inferMultiReturnTypes(rhs[0], sc)
		for i := range count {
			et := unknownExprType()
			if i < len(rets) {
				et = rets[i]
				et.prim = et.prim.defaultTyped()
			}
			assign(i, et)
		}
	default:
		for i := range count {
			assign(i, unknownExprType())
		}
	}
}

func (c *pkgContext) resolvePkgFuncsAndVars(pkgFuncDecls map[string]*ast.FuncType) {
	rootScope := newRootScope(c)
	for name, ft := range pkgFuncDecls {
		if c.pkgFuncDupes[name] || ft == nil || ft.Results == nil {
			continue
		}
		var rets []exprType
		for _, fld := range ft.Results.List {
			et := c.resolveTypeExpr(fld.Type, rootScope)
			n := len(fld.Names)
			if n == 0 {
				n = 1
			}
			for j := 0; j < n; j++ {
				rets = append(rets, et)
			}
		}
		c.pkgFuncs[name] = rets
	}
	for _, f := range c.files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if vs.Type != nil {
					et := c.resolveTypeExpr(vs.Type, rootScope)
					for _, name := range vs.Names {
						if name != nil && name.Name != "_" {
							c.pkgVars[name.Name] = et
						}
					}
					continue
				}
				if len(vs.Names) == len(vs.Values) || len(vs.Values) == 1 {
					c.bindInferredValues(rootScope, vs.Values, len(vs.Names), func(i int, et exprType) {
						if name := vs.Names[i]; name != nil && name.Name != "_" && et.isKnown() {
							c.pkgVars[name.Name] = et
						}
					})
				}
			}
		}
	}
}
