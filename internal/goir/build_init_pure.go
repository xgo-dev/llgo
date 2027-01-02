package goir

import (
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
	"math"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/types"
)

// isPureInitHelperSym reports whether sym names a compiler-outlined pure
// single-var initializer helper (<pkgPath>.init$v<digits>), excluding nested
// closures or thunks such as <pkgPath>.init$v0$func1.
func isPureInitHelperSym(pkgPath, sym string) bool {
	if pkgPath == "" {
		return false
	}
	rest, ok := strings.CutPrefix(sym, pkgPath+".init$v")
	if !ok || len(rest) == 0 {
		return false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

// canOutlinePureVarInit reports whether a non-static single-variable package
// initializer can be safely outlined into a prunable <pkg>.init$v<idx> helper.
func (b *pkgBuilder) canOutlinePureVarInit(v *gotypes.Var, rhs ast.Expr) bool {
	if v == nil || v.Name() == "_" || b.staticInitVars[v] ||
		b.pkg.Policy().IsRuntimePkg() || b.varBuiltin(v) != directive.BuiltinNone {
		return false
	}
	if obj := b.tpkg.Object(v); obj != nil {
		if obj.IsWeak() || obj.StorageClass() != types.StorageDefault {
			return false
		}
		if ls, ok := obj.LinkSpec(); ok && ls.IsForeign() {
			return false
		}
	}
	sym := b.globalSym(v)
	if !strings.HasPrefix(sym, b.pkg.PkgPath()+".") {
		return false
	}
	return b.isPurePrunableInitRhs(rhs)
}

// typeContainsInterface reports whether t statically contains an interface
// type (or type parameter) in any directly comparable component (value,
// struct field, or array element) whose equality/hashing could panic at
// runtime on an uncomparable dynamic value.
func typeContainsInterface(t gotypes.Type, seen map[gotypes.Type]bool) bool {
	if t == nil {
		return true
	}
	t = gotypes.Unalias(t)
	if seen[t] {
		return false
	}
	switch x := t.(type) {
	case *gotypes.Interface, *gotypes.TypeParam, *gotypes.Union:
		return true
	case *gotypes.Named:
		if seen == nil {
			seen = make(map[gotypes.Type]bool, 4)
		}
		seen[t] = true
		return typeContainsInterface(x.Underlying(), seen)
	case *gotypes.Struct:
		if seen == nil {
			seen = make(map[gotypes.Type]bool, 4)
		}
		seen[t] = true
		for i := range x.NumFields() {
			if typeContainsInterface(x.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	case *gotypes.Array:
		return typeContainsInterface(x.Elem(), seen)
	case *gotypes.Basic, *gotypes.Pointer, *gotypes.Chan, *gotypes.Slice, *gotypes.Map, *gotypes.Signature:
		return false
	default:
		return true
	}
}

// isPanickingConversion reports whether a single-argument type conversion
// dstType(arg) can panic at runtime (specifically Go slice-to-array [N]T(s)
// or slice-to-array-pointer (*[N]T)(s) conversions).
func (b *pkgBuilder) isPanickingConversion(dstType gotypes.Type, arg ast.Expr) bool {
	if dstType == nil || arg == nil {
		return true
	}
	argTV, ok := b.info.Types[arg]
	if !ok || argTV.Type == nil {
		return true
	}
	srcU := gotypes.Unalias(argTV.Type).Underlying()
	if _, isSlice := srcU.(*gotypes.Slice); !isSlice {
		return false
	}
	dstU := gotypes.Unalias(dstType).Underlying()
	if _, isArr := dstU.(*gotypes.Array); isArr {
		return true
	}
	if pt, isPtr := dstU.(*gotypes.Pointer); isPtr {
		if _, isArr := gotypes.Unalias(pt.Elem()).Underlying().(*gotypes.Array); isArr {
			return true
		}
	}
	return false
}

// isPurePrunableInitRhs is a strict fail-closed purity whitelist verifying
// that evaluating expr during package initialization has zero observable side
// effects and cannot panic (except OOM), so skipping it when its target var is
// unreferenced preserves exact program semantics.
func (b *pkgBuilder) isPurePrunableInitRhs(expr ast.Expr) bool {
	if expr == nil {
		return true
	}
	expr = ast.Unparen(expr)
	if tv, ok := b.info.Types[expr]; ok && tv.Value != nil {
		return true
	}

	switch x := expr.(type) {
	case *ast.BasicLit:
		return true
	case *ast.Ident:
		if tv, ok := b.info.Types[x]; ok && tv.IsNil() {
			return true
		}
		switch b.info.Uses[x].(type) {
		case *gotypes.Const, *gotypes.Nil, *gotypes.Func, *gotypes.Var, *gotypes.TypeName, *gotypes.PkgName:
			return true
		}
		return false
	case *ast.FuncLit:
		// Constructing a closure value does not execute its body.
		return true
	case *ast.CompositeLit:
		tv, ok := b.info.Types[x]
		if !ok || tv.Type == nil {
			return false
		}
		u := gotypes.Unalias(tv.Type).Underlying()
		if pt, isPtr := u.(*gotypes.Pointer); isPtr {
			u = gotypes.Unalias(pt.Elem()).Underlying()
		}
		_, isStruct := u.(*gotypes.Struct)
		if mt, isMap := u.(*gotypes.Map); isMap {
			if typeContainsInterface(mt.Key(), nil) {
				return false
			}
		}
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if !isStruct && !b.isPurePrunableInitRhs(kv.Key) {
					return false
				}
				if !b.isPurePrunableInitRhs(kv.Value) {
					return false
				}
			} else if !b.isPurePrunableInitRhs(elt) {
				return false
			}
		}
		return true
	case *ast.UnaryExpr:
		switch x.Op {
		case token.ADD, token.SUB, token.NOT, token.XOR, token.AND:
			return b.isPurePrunableInitRhs(x.X)
		default:
			return false
		}
	case *ast.BinaryExpr:
		if !b.isPurePrunableInitRhs(x.X) || !b.isPurePrunableInitRhs(x.Y) {
			return false
		}
		switch x.Op {
		case token.ADD, token.SUB, token.MUL, token.AND, token.OR, token.XOR, token.AND_NOT,
			token.LSS, token.LEQ, token.GTR, token.GEQ, token.LAND, token.LOR:
			return true
		case token.QUO, token.REM:
			if xtv, ok := b.info.Types[x.X]; ok && xtv.Type != nil {
				if basic, ok := gotypes.Unalias(xtv.Type).Underlying().(*gotypes.Basic); ok &&
					basic.Info()&(gotypes.IsFloat|gotypes.IsComplex) != 0 {
					return true
				}
			}
			ytv, ok := b.info.Types[x.Y]
			return ok && ytv.Value != nil && constant.Sign(ytv.Value) != 0
		case token.SHL, token.SHR:
			ytv, ok := b.info.Types[x.Y]
			if !ok || ytv.Type == nil {
				return false
			}
			if ytv.Value != nil && constant.Sign(ytv.Value) >= 0 {
				return true
			}
			basic, ok := gotypes.Unalias(ytv.Type).Underlying().(*gotypes.Basic)
			return ok && basic.Info()&gotypes.IsUnsigned != 0
		case token.EQL, token.NEQ:
			xtv, xok := b.info.Types[x.X]
			ytv, yok := b.info.Types[x.Y]
			if !xok || !yok || xtv.Type == nil || ytv.Type == nil {
				return false
			}
			if xtv.IsNil() || ytv.IsNil() {
				return true
			}
			return !typeContainsInterface(xtv.Type, nil) && !typeContainsInterface(ytv.Type, nil)
		default:
			return false
		}
	case *ast.SelectorExpr:
		sel, ok := b.info.Selections[x]
		if !ok || sel == nil {
			// Qualified package identifier pkg.Sym.
			return b.isPurePrunableInitRhs(x.Sel)
		}
		if sel.Indirect() {
			return false
		}
		switch sel.Kind() {
		case gotypes.MethodExpr:
			return true
		case gotypes.FieldVal:
			return b.isPurePrunableInitRhs(x.X)
		case gotypes.MethodVal:
			if _, isIface := gotypes.Unalias(sel.Recv()).Underlying().(*gotypes.Interface); isIface {
				return false
			}
			return b.isPurePrunableInitRhs(x.X)
		default:
			return false
		}
	case *ast.IndexExpr:
		// Generic function instantiation f[T] is a pure function value; reject runtime indexing.
		if itv, ok := b.info.Types[x.Index]; ok && itv.IsType() {
			return b.isPurePrunableInitRhs(x.X)
		}
		return false
	case *ast.IndexListExpr:
		for _, idx := range x.Indices {
			if itv, ok := b.info.Types[idx]; !ok || !itv.IsType() {
				return false
			}
		}
		return b.isPurePrunableInitRhs(x.X)
	case *ast.CallExpr:
		funExpr := ast.Unparen(x.Fun)
		if ftv, ok := b.info.Types[funExpr]; ok && ftv.IsType() {
			if len(x.Args) != 1 || x.Ellipsis.IsValid() {
				return false
			}
			if b.isPanickingConversion(ftv.Type, x.Args[0]) {
				return false
			}
			return b.isPurePrunableInitRhs(x.Args[0])
		}
		id, ok := funExpr.(*ast.Ident)
		if !ok || x.Ellipsis.IsValid() {
			return false
		}
		bi, ok := b.info.Uses[id].(*gotypes.Builtin)
		if !ok || bi == nil {
			return false
		}
		switch bi.Name() {
		case "len", "cap", "complex", "real", "imag", "min", "max":
			for _, arg := range x.Args {
				if !b.isPurePrunableInitRhs(arg) {
					return false
				}
			}
			return true
		case "new":
			if len(x.Args) != 1 {
				return false
			}
			if atv, ok := b.info.Types[x.Args[0]]; ok && atv.IsType() {
				return true
			}
			return b.isPurePrunableInitRhs(x.Args[0])
		case "make":
			return b.isPureMakeCall(x)
		default:
			return false
		}
	default:
		return false
	}
}

func (b *pkgBuilder) isPureMakeCall(x *ast.CallExpr) bool {
	if len(x.Args) < 1 || len(x.Args) > 3 {
		return false
	}
	ttv, ok := b.info.Types[x.Args[0]]
	if !ok || !ttv.IsType() || ttv.Type == nil {
		return false
	}
	maxInt := int64(math.MaxInt64)
	maxAlloc := uint64(1) << 47
	maxMapHint := int64(1) << 30
	if b.pkg.WordSize() == 4 {
		maxInt = math.MaxInt32
		maxAlloc = uint64(1) << 30
		maxMapHint = int64(1) << 24
	}
	constNonNegInt := func(e ast.Expr) (int64, bool) {
		tv, ok := b.info.Types[e]
		if !ok || tv.Value == nil {
			return 0, false
		}
		iv := constant.ToInt(tv.Value)
		if iv.Kind() != constant.Int || constant.Sign(iv) < 0 {
			return 0, false
		}
		v, exact := constant.Int64Val(iv)
		if !exact || v < 0 || v > maxInt {
			return 0, false
		}
		return v, true
	}
	fitsAlloc := func(count int64, elemT gotypes.Type) bool {
		if count == 0 {
			return true
		}
		elemSz := b.tpkg.Type(elemT).Size()
		if elemSz <= 0 {
			return true
		}
		return uint64(count) <= maxAlloc/uint64(elemSz)
	}

	switch ut := gotypes.Unalias(ttv.Type).Underlying().(type) {
	case *gotypes.Slice:
		if len(x.Args) != 2 && len(x.Args) != 3 {
			return false
		}
		n, ok := constNonNegInt(x.Args[1])
		if !ok {
			return false
		}
		c := n
		if len(x.Args) == 3 {
			c, ok = constNonNegInt(x.Args[2])
			if !ok || c < n {
				return false
			}
		}
		return fitsAlloc(c, ut.Elem())
	case *gotypes.Map:
		if len(x.Args) == 1 {
			return true
		}
		if len(x.Args) == 2 {
			hint, ok := constNonNegInt(x.Args[1])
			return ok && hint <= maxMapHint
		}
		return false
	case *gotypes.Chan:
		if len(x.Args) == 1 {
			return true
		}
		if len(x.Args) == 2 {
			sz, ok := constNonNegInt(x.Args[1])
			return ok && fitsAlloc(sz, ut.Elem())
		}
		return false
	default:
		return false
	}
}
