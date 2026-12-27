package audit_test

import (
	"fmt"
	"go/ast"
	"go/token"
	"maps"
)

type auditBodyCtx struct {
	idx              *auditGraphIndex
	pf               parsedAuditFile
	callerSym        string
	isRuntimeNoSplit bool
	localTypes       map[string][2]string
	localKind        map[string]string
	localUintWidth   map[string]int
	localArrLen      map[string]int64
	localNames       map[string]bool
	localNonZero     map[string]bool
	localConsts      map[string]int64
	localFuncLit     map[string]string
	litCounter       *int
}

func newAuditBodyCtx(
	idx *auditGraphIndex,
	pf parsedAuditFile,
	callerSym string,
	isRuntimeNoSplit bool,
	parent *auditBodyCtx,
	litCounter *int,
) *auditBodyCtx {
	c := &auditBodyCtx{
		idx:              idx,
		pf:               pf,
		callerSym:        callerSym,
		isRuntimeNoSplit: isRuntimeNoSplit,
		localTypes:       make(map[string][2]string),
		localKind:        make(map[string]string),
		localUintWidth:   make(map[string]int),
		localArrLen:      make(map[string]int64),
		localNames:       make(map[string]bool),
		localNonZero:     make(map[string]bool),
		localConsts:      make(map[string]int64, len(idx.pkgConsts[pf.pkgPath])),
		localFuncLit:     make(map[string]string),
		litCounter:       litCounter,
	}
	maps.Copy(c.localConsts, idx.pkgConsts[pf.pkgPath])
	if parent != nil {
		maps.Copy(c.localTypes, parent.localTypes)
		maps.Copy(c.localKind, parent.localKind)
		maps.Copy(c.localUintWidth, parent.localUintWidth)
		maps.Copy(c.localArrLen, parent.localArrLen)
		maps.Copy(c.localNames, parent.localNames)
		maps.Copy(c.localNonZero, parent.localNonZero)
		maps.Copy(c.localConsts, parent.localConsts)
		maps.Copy(c.localFuncLit, parent.localFuncLit)
	}
	return c
}

func (c *auditBodyCtx) recordFieldList(fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, field := range fl.List {
		tp, tn := receiverTypeKey(field.Type, c.pf.imports, c.pf.pkgPath)
		tk := classifyASTTypeKind(field.Type)
		if tk == "" && tn != "" {
			tk = c.idx.pkgTypeKind[tp+"."+tn]
		}
		uw := classifyUnsignedBitWidth(field.Type)
		if uw == 0 && tn != "" {
			uw = c.idx.pkgTypeUintWidth[tp+"."+tn]
		}
		arrLen, hasArrLen := c.idx.evalArrayLen(field.Type, c.localConsts, c.pf.imports)
		for _, id := range field.Names {
			c.localNames[id.Name] = true
			delete(c.localNonZero, id.Name)
			delete(c.localFuncLit, id.Name)
			if tn != "" {
				c.localTypes[id.Name] = [2]string{tp, tn}
			}
			if tk != "" {
				c.localKind[id.Name] = tk
			}
			if uw != 0 {
				c.localUintWidth[id.Name] = uw
			}
			if hasArrLen {
				c.localArrLen[id.Name] = arrLen
			}
		}
	}
}

func (c *auditBodyCtx) resolveExprType(e ast.Expr) (string, string) {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return c.resolveExprType(x.X)
	case *ast.UnaryExpr:
		return c.resolveExprType(x.X)
	case *ast.StarExpr:
		return c.resolveExprType(x.X)
	case *ast.Ident:
		if t, ok := c.localTypes[x.Name]; ok {
			return t[0], t[1]
		}
		if t, ok := c.idx.globalVarType[c.pf.pkgPath+"."+x.Name]; ok {
			return t[0], t[1]
		}
	case *ast.CompositeLit:
		if x.Type != nil {
			return receiverTypeKey(x.Type, c.pf.imports, c.pf.pkgPath)
		}
	case *ast.SelectorExpr:
		if bp, bt := c.resolveExprType(x.X); bt != "" {
			if t, ok := c.idx.structFieldType[bp+"."+bt+"."+x.Sel.Name]; ok {
				return t[0], t[1]
			}
		}
	case *ast.CallExpr:
		if len(x.Args) == 1 {
			tp, tn := receiverTypeKey(x.Fun, c.pf.imports, c.pf.pkgPath)
			if tn != "" && (tp != c.pf.pkgPath || !c.idx.pkgFuncs[c.pf.pkgPath][tn]) {
				return tp, tn
			}
		}
		switch fun := x.Fun.(type) {
		case *ast.Ident:
			if t, ok := c.idx.funcRetType[c.pf.pkgPath+"."+fun.Name]; ok {
				return t[0], t[1]
			}
		case *ast.SelectorExpr:
			if id, ok := fun.X.(*ast.Ident); ok {
				if ip, found := c.pf.imports[id.Name]; found {
					if t, ok := c.idx.funcRetType[ip+"."+fun.Sel.Name]; ok {
						return t[0], t[1]
					}
				}
			}
			if bp, bt := c.resolveExprType(fun.X); bt != "" {
				if t, ok := c.idx.funcRetType[fmt.Sprintf("%s.(%s).%s", bp, bt, fun.Sel.Name)]; ok {
					return t[0], t[1]
				}
			}
		}
	}
	return "", ""
}

func (c *auditBodyCtx) resolveExprKind(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return c.resolveExprKind(x.X)
	case *ast.BasicLit:
		switch x.Kind {
		case token.STRING:
			return "string"
		case token.FLOAT, token.IMAG:
			return "float"
		}
	case *ast.Ident:
		if k, ok := c.localKind[x.Name]; ok {
			return k
		}
		if k, ok := c.idx.pkgVarKind[c.pf.pkgPath+"."+x.Name]; ok {
			return k
		}
		if t, ok := c.localTypes[x.Name]; ok {
			if k := c.idx.pkgTypeKind[t[0]+"."+t[1]]; k != "" {
				return k
			}
		}
	case *ast.SelectorExpr:
		if bp, bt := c.resolveExprType(x.X); bt != "" {
			key := bp + "." + bt + "." + x.Sel.Name
			if k, ok := c.idx.structFieldKind[key]; ok {
				return k
			}
			if t, ok := c.idx.structFieldType[key]; ok {
				if k := c.idx.pkgTypeKind[t[0]+"."+t[1]]; k != "" {
					return k
				}
			}
		}
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			if c.resolveExprKind(x.X) == "array" {
				return "ptr-array"
			}
			return "ptr"
		}
		return c.resolveExprKind(x.X)
	case *ast.BinaryExpr:
		lk := c.resolveExprKind(x.X)
		rk := c.resolveExprKind(x.Y)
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
			if fun.Name == "make" && len(x.Args) >= 1 {
				return classifyASTTypeKind(x.Args[0])
			}
			if k, ok := c.idx.funcRetKind[c.pf.pkgPath+"."+fun.Name]; ok {
				return k
			}
		case *ast.SelectorExpr:
			if id, ok := fun.X.(*ast.Ident); ok {
				if ip, found := c.pf.imports[id.Name]; found {
					if ip == "unsafe" && (fun.Sel.Name == "Sizeof" || fun.Sel.Name == "Offsetof" || fun.Sel.Name == "Alignof") {
						return "unsigned"
					}
					if k, ok := c.idx.funcRetKind[ip+"."+fun.Sel.Name]; ok {
						return k
					}
				}
			}
			if bp, bt := c.resolveExprType(fun.X); bt != "" {
				if k, ok := c.idx.funcRetKind[fmt.Sprintf("%s.(%s).%s", bp, bt, fun.Sel.Name)]; ok {
					return k
				}
			}
		}
	}
	return ""
}

func (c *auditBodyCtx) resolveExprArrayLen(e ast.Expr) (int64, bool) {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return c.resolveExprArrayLen(x.X)
	case *ast.Ident:
		if n, ok := c.localArrLen[x.Name]; ok {
			return n, true
		}
		if n, ok := c.idx.pkgArrayLen[c.pf.pkgPath+"."+x.Name]; ok {
			return n, true
		}
	case *ast.SelectorExpr:
		if bp, bt := c.resolveExprType(x.X); bt != "" {
			if n, ok := c.idx.structFieldArrayLen[bp+"."+bt+"."+x.Sel.Name]; ok {
				return n, true
			}
		}
	case *ast.CallExpr:
		switch fun := x.Fun.(type) {
		case *ast.Ident:
			if n, ok := c.idx.funcRetArrayLen[c.pf.pkgPath+"."+fun.Name]; ok {
				return n, true
			}
		case *ast.SelectorExpr:
			if id, ok := fun.X.(*ast.Ident); ok {
				if ip, found := c.pf.imports[id.Name]; found {
					if n, ok := c.idx.funcRetArrayLen[ip+"."+fun.Sel.Name]; ok {
						return n, true
					}
				}
			}
			if bp, bt := c.resolveExprType(fun.X); bt != "" {
				if n, ok := c.idx.funcRetArrayLen[fmt.Sprintf("%s.(%s).%s", bp, bt, fun.Sel.Name)]; ok {
					return n, true
				}
			}
		}
	}
	return 0, false
}

func (c *auditBodyCtx) resolveExprUintWidth(e ast.Expr) int {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return c.resolveExprUintWidth(x.X)
	case *ast.Ident:
		if w, ok := c.localUintWidth[x.Name]; ok {
			return w
		}
		if w, ok := c.idx.pkgVarUintWidth[c.pf.pkgPath+"."+x.Name]; ok {
			return w
		}
		if t, ok := c.localTypes[x.Name]; ok {
			return c.idx.pkgTypeUintWidth[t[0]+"."+t[1]]
		}
	case *ast.UnaryExpr:
		if x.Op == token.SUB || x.Op == token.XOR || x.Op == token.ADD {
			return c.resolveExprUintWidth(x.X)
		}
	case *ast.BinaryExpr:
		switch x.Op {
		case token.ADD, token.SUB, token.MUL, token.AND, token.OR, token.XOR, token.AND_NOT:
			lw := c.resolveExprUintWidth(x.X)
			rw := c.resolveExprUintWidth(x.Y)
			if lw != 0 && rw == lw {
				return lw
			}
			if lw != 0 && rw == 0 {
				if _, isConst := c.idx.evalSimpleIntConst(x.Y, c.localConsts, c.pf.imports); isConst {
					return lw
				}
			}
			if rw != 0 && lw == 0 {
				if _, isConst := c.idx.evalSimpleIntConst(x.X, c.localConsts, c.pf.imports); isConst {
					return rw
				}
			}
		case token.SHR, token.SHL:
			return c.resolveExprUintWidth(x.X)
		}
	case *ast.CallExpr:
		if len(x.Args) == 1 {
			return classifyUnsignedBitWidth(x.Fun)
		}
	}
	return 0
}

// evalUnsignedUpperBound returns a strict upper bound B such that
// 0 <= e < B is mathematically guaranteed by Go's unsigned integer width
// and constant shift/bitmask operations (e.g. `uint64 >> 58` -> B=64).
func (c *auditBodyCtx) evalUnsignedUpperBound(e ast.Expr) (int64, bool) {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			break
		}
		e = p.X
	}
	if c.resolveExprUintWidth(e) == 8 {
		return 256, true
	}
	bin, ok := e.(*ast.BinaryExpr)
	if !ok {
		return 0, false
	}
	switch bin.Op {
	case token.SHR:
		w := c.resolveExprUintWidth(bin.X)
		shift, hasShift := c.idx.evalSimpleIntConst(bin.Y, c.localConsts, c.pf.imports)
		if w > 0 && hasShift && shift >= 0 && shift <= int64(w) && int64(w)-shift <= 62 {
			return int64(1) << uint(int64(w)-shift), true
		}
	case token.AND:
		if c.resolveExprKind(bin.X) == "unsigned" || c.resolveExprUintWidth(bin.X) > 0 {
			if mask, ok := c.idx.evalSimpleIntConst(bin.Y, c.localConsts, c.pf.imports); ok && mask >= 0 && mask < (1<<62) {
				return mask + 1, true
			}
		}
		if c.resolveExprKind(bin.Y) == "unsigned" || c.resolveExprUintWidth(bin.Y) > 0 {
			if mask, ok := c.idx.evalSimpleIntConst(bin.X, c.localConsts, c.pf.imports); ok && mask >= 0 && mask < (1<<62) {
				return mask + 1, true
			}
		}
	}
	return 0, false
}

func (c *auditBodyCtx) isTypeConvFun(e ast.Expr, underStar bool) bool {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return c.isTypeConvFun(x.X, underStar)
	case *ast.StarExpr:
		if id, ok := x.X.(*ast.Ident); ok && c.localNames[id.Name] {
			return false
		}
		return c.isTypeConvFun(x.X, true)
	case *ast.ArrayType, *ast.StructType, *ast.FuncType, *ast.InterfaceType, *ast.MapType, *ast.ChanType:
		return true
	case *ast.Ident:
		if c.localNames[x.Name] {
			return false
		}
		return predeclaredTypes[x.Name] || c.idx.pkgTypes[c.pf.pkgPath][x.Name]
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok && !c.localNames[id.Name] {
			if ip, found := c.pf.imports[id.Name]; found {
				if ip == "unsafe" {
					return x.Sel.Name == "Pointer"
				}
				if c.idx.pkgTypes[ip][x.Sel.Name] {
					return true
				}
				// Only allow unloaded-package type conversions under a pointer
				// cast `(*pkg.Type)(x)`; direct `pkg.Func(x)` must fail closed!
				if underStar && !c.idx.loadedPkgs[ip] {
					return true
				}
			}
		}
	}
	return false
}
