package types

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
)

func builtinTargetName(op directive.BuiltinOp) string {
	switch op {
	case directive.BuiltinFile:
		return "llgo.file"
	case directive.BuiltinLine:
		return "llgo.line"
	default:
		return "llgo"
	}
}

func isValidFileBuiltinType(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	ptr, ok := gotypes.Unalias(t).Underlying().(*gotypes.Pointer)
	if !ok {
		return false
	}
	b, ok := gotypes.Unalias(ptr.Elem()).Underlying().(*gotypes.Basic)
	if !ok {
		return false
	}
	return b.Kind() == gotypes.Int8 || b.Kind() == gotypes.Uint8
}

func isValidLineBuiltinType(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	b, ok := gotypes.Unalias(t).Underlying().(*gotypes.Basic)
	if !ok {
		return false
	}
	return b.Info()&gotypes.IsInteger != 0 && b.Info()&gotypes.IsUntyped == 0
}

func validateFuncBuiltinLink(fset *token.FileSet, d directive.Directive, bag *diag.Bag) bool {
	if d.LinkOrigin != directive.LinkOriginLLGo && d.LinkOrigin != directive.LinkOriginLLGoInternal {
		return true
	}
	if d.Builtin == directive.BuiltinNone {
		// Unknown builtin target already reported by directive.ParseFile (LLGO0106/LLGO0104).
		return false
	}
	if d.Builtin.IsVarBuiltin() {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("builtin %q can only be linked to a package-level var declaration, not function %q", d.LinkTarget, d.LocalName),
		})
		return false
	}
	return true
}

func validateVarBuiltinLink(
	fset *token.FileSet,
	d directive.Directive,
	v *gotypes.Var,
	varSpec *ast.ValueSpec,
	bag *diag.Bag,
) bool {
	if d.LinkOrigin != directive.LinkOriginLLGo && d.LinkOrigin != directive.LinkOriginLLGoInternal {
		return true
	}
	if d.Builtin == directive.BuiltinNone {
		// Unknown builtin target already reported by directive.ParseFile (LLGO0106/LLGO0104).
		return false
	}
	if !d.Builtin.IsVarBuiltin() {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("builtin %q can only be linked to a function declaration, not variable %q", d.LinkTarget, d.LocalName),
		})
		return false
	}
	if varSpec != nil && len(varSpec.Values) > 0 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("compile-time builtin variable %q (%s) cannot have a Go initializer", d.LocalName, d.LinkTarget),
		})
		return false
	}
	switch d.Builtin {
	case directive.BuiltinFile:
		if !isValidFileBuiltinType(v.Type()) {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0205",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("llgo.file variable %q must have pointer-to-byte/int8/uint8 type (e.g. *int8, *uint8, *c.Char), got %s", d.LocalName, v.Type()),
			})
			return false
		}
	case directive.BuiltinLine:
		if !isValidLineBuiltinType(v.Type()) {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0205",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, d.Pos),
				Message:  fmt.Sprintf("llgo.line variable %q must have integer type (e.g. int, int32, c.Int), got %s", d.LocalName, v.Type()),
			})
			return false
		}
	}
	return true
}

func validateVarBuiltinAttrs(
	fset *token.FileSet,
	rawPkg *gotypes.Package,
	objState map[gotypes.Object]*Object,
	bag *diag.Bag,
) {
	var bad []*gotypes.Var
	for raw, o := range objState {
		v, ok := raw.(*gotypes.Var)
		if !ok || v == nil || v.Pkg() != rawPkg || o == nil || !o.hasLink || !o.link.Builtin.IsVarBuiltin() {
			continue
		}
		if o.storage != StorageDefault || o.weak {
			bad = append(bad, v)
		}
	}
	slices.SortFunc(bad, func(a, b *gotypes.Var) int {
		if a.Pos() < b.Pos() {
			return -1
		}
		if a.Pos() > b.Pos() {
			return 1
		}
		return strings.Compare(a.Name(), b.Name())
	})
	for _, v := range bad {
		o := objState[v]
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, v.Pos()),
			Message:  fmt.Sprintf("compile-time builtin variable %q (%s) emits no storage and cannot be combined with weak, tls, or gls directives", v.Name(), builtinTargetName(o.link.Builtin)),
		})
	}
}

func lookupVarBuiltinExpr(
	expr ast.Expr,
	info *gotypes.Info,
	objState map[gotypes.Object]*Object,
) (*gotypes.Var, directive.BuiltinOp) {
	if expr == nil || info == nil {
		return nil, directive.BuiltinNone
	}
	e := ast.Unparen(expr)
	var v *gotypes.Var
	switch x := e.(type) {
	case *ast.Ident:
		v, _ = info.Uses[x].(*gotypes.Var)
	case *ast.SelectorExpr:
		if _, isSel := info.Selections[x]; !isSel && x.Sel != nil {
			v, _ = info.Uses[x.Sel].(*gotypes.Var)
		}
	}
	if v == nil {
		return nil, directive.BuiltinNone
	}
	o := objState[v]
	if o == nil || !o.hasLink || o.link.Origin != directive.LinkOriginLLGo || !o.link.Builtin.IsVarBuiltin() {
		return nil, directive.BuiltinNone
	}
	return v, o.link.Builtin
}

// checkVarBuiltinUsage rejects assigning to or taking the address of any
// compile-time builtin variable (llgo.file, llgo.line), whether declared in
// the current package or imported from another package.
func checkVarBuiltinUsage(
	fset *token.FileSet,
	files []*ast.File,
	info *gotypes.Info,
	objState map[gotypes.Object]*Object,
	bag *diag.Bag,
) {
	if len(objState) == 0 || info == nil {
		return
	}
	hasAny := false
	for _, o := range objState {
		if o != nil && o.hasLink && o.link.Origin == directive.LinkOriginLLGo && o.link.Builtin.IsVarBuiltin() {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return
	}

	reportAssign := func(pos token.Pos, v *gotypes.Var, op directive.BuiltinOp) {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("cannot assign to compile-time builtin variable %q (%s)", v.Name(), builtinTargetName(op)),
		})
	}
	reportAddr := func(pos token.Pos, v *gotypes.Var, op directive.BuiltinOp) {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0205",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, pos),
			Message:  fmt.Sprintf("cannot take the address of compile-time builtin variable %q (%s)", v.Name(), builtinTargetName(op)),
		})
	}

	for _, f := range files {
		if f == nil {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			switch x := n.(type) {
			case *ast.AssignStmt:
				for _, lhs := range x.Lhs {
					if v, op := lookupVarBuiltinExpr(lhs, info, objState); op != directive.BuiltinNone {
						reportAssign(lhs.Pos(), v, op)
					}
				}
			case *ast.IncDecStmt:
				if v, op := lookupVarBuiltinExpr(x.X, info, objState); op != directive.BuiltinNone {
					reportAssign(x.X.Pos(), v, op)
				}
			case *ast.RangeStmt:
				if v, op := lookupVarBuiltinExpr(x.Key, info, objState); op != directive.BuiltinNone {
					reportAssign(x.Key.Pos(), v, op)
				}
				if v, op := lookupVarBuiltinExpr(x.Value, info, objState); op != directive.BuiltinNone {
					reportAssign(x.Value.Pos(), v, op)
				}
			case *ast.UnaryExpr:
				if x.Op == token.AND {
					if v, op := lookupVarBuiltinExpr(x.X, info, objState); op != directive.BuiltinNone {
						reportAddr(x.Pos(), v, op)
					}
				}
			case *ast.SelectorExpr:
				if sel, ok := info.Selections[x]; ok && sel.Kind() == gotypes.MethodVal {
					if v, op := lookupVarBuiltinExpr(x.X, info, objState); op != directive.BuiltinNone {
						if fn, ok := sel.Obj().(*gotypes.Func); ok {
							if sig, ok := fn.Type().(*gotypes.Signature); ok && sig.Recv() != nil {
								if _, wantPtr := gotypes.Unalias(sig.Recv().Type()).(*gotypes.Pointer); wantPtr {
									if _, havePtr := gotypes.Unalias(v.Type()).(*gotypes.Pointer); !havePtr {
										reportAddr(x.Pos(), v, op)
									}
								}
							}
						}
					}
				}
			}
			return true
		})
	}
}
