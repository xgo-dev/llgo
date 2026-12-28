package toolcompile

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/types"
)

// hasGoExperiment reports whether expName is enabled in a comma-separated
// GOEXPERIMENT setting.
func hasGoExperiment(goExperiment, expName string) bool {
	enabled := false
	for _, part := range strings.Split(goExperiment, ",") {
		part = strings.TrimSpace(part)
		switch {
		case part == "":
		case part == "none":
			enabled = false
		case part == expName:
			enabled = true
		case part == "no"+expName:
			enabled = false
		}
	}
	return enabled
}

// checkNoInterfaceFieldtrack enforces //go:nointerface method restrictions on
// interface conversions and generic constraints when GOEXPERIMENT=fieldtrack is set.
func checkNoInterfaceFieldtrack(
	fset *token.FileSet,
	files []*ast.File,
	tpkg *types.Package,
	info *gotypes.Info,
) []Diagnostic {
	if tpkg == nil || info == nil {
		return nil
	}
	var qf gotypes.Qualifier
	if tpkg.GoPackage() != nil {
		qf = gotypes.RelativeTo(tpkg.GoPackage())
	}

	var diags []Diagnostic
	reported := make(map[token.Pos]bool)
	emit := func(pos token.Pos, msg string) {
		if !pos.IsValid() || reported[pos] {
			return
		}
		reported[pos] = true
		p := fset.Position(pos)
		diags = append(diags, Diagnostic{
			File:    p.Filename,
			Line:    p.Line,
			Col:     p.Column,
			Message: msg,
		})
	}

	checkConv := func(pos token.Pos, src, dst gotypes.Type) {
		if src == nil || dst == nil {
			return
		}
		iface, ok := gotypes.Unalias(dst).Underlying().(*gotypes.Interface)
		if !ok || iface.Empty() {
			return
		}
		if mName := findNoInterfaceMethod(tpkg, src, iface); mName != "" {
			srcStr := gotypes.TypeString(src, qf)
			dstStr := gotypes.TypeString(dst, qf)
			emit(pos, fmt.Sprintf("cannot use %s as %s value: %s does not implement %s (%s method is marked 'nointerface')", srcStr, dstStr, srcStr, dstStr, mName))
		}
	}

	// 1. Check generic type-parameter constraints (go.dev/issue/74626).
	type instItem struct {
		ident *ast.Ident
		inst  gotypes.Instance
	}
	var insts []instItem
	for id, inst := range info.Instances {
		if id != nil && inst.TypeArgs != nil {
			insts = append(insts, instItem{ident: id, inst: inst})
		}
	}
	slices.SortFunc(insts, func(a, b instItem) int {
		if a.ident.Pos() < b.ident.Pos() {
			return -1
		}
		if a.ident.Pos() > b.ident.Pos() {
			return 1
		}
		return 0
	})
	for _, item := range insts {
		tparams := instanceTypeParams(info.Uses[item.ident])
		if tparams == nil {
			continue
		}
		for i := 0; i < tparams.Len() && i < item.inst.TypeArgs.Len(); i++ {
			constraint := tparams.At(i).Constraint()
			iface, ok := gotypes.Unalias(constraint).Underlying().(*gotypes.Interface)
			if !ok || iface.Empty() {
				continue
			}
			targ := item.inst.TypeArgs.At(i)
			if mName := findNoInterfaceMethod(tpkg, targ, iface); mName != "" {
				emit(item.ident.Pos(), fmt.Sprintf("%s does not satisfy %s (%s method is marked 'nointerface')",
					gotypes.TypeString(targ, qf), gotypes.TypeString(constraint, qf), mName))
			}
		}
	}

	// 2. Check concrete-to-interface conversions in expressions and statements (go.dev/issue/63333).
	var resultStack []*gotypes.Tuple
	for _, af := range files {
		if af == nil {
			continue
		}
		var walk func(n ast.Node)
		walk = func(n ast.Node) {
			if n == nil {
				return
			}
			switch x := n.(type) {
			case *ast.FuncDecl:
				var res *gotypes.Tuple
				if fn, ok := info.Defs[x.Name].(*gotypes.Func); ok && fn != nil {
					if sig, ok := fn.Type().(*gotypes.Signature); ok {
						res = sig.Results()
					}
				}
				resultStack = append(resultStack, res)
				if x.Body != nil {
					walk(x.Body)
				}
				resultStack = resultStack[:len(resultStack)-1]
				return
			case *ast.FuncLit:
				var res *gotypes.Tuple
				if tv, ok := info.Types[x]; ok {
					if sig, ok := tv.Type.(*gotypes.Signature); ok {
						res = sig.Results()
					}
				}
				resultStack = append(resultStack, res)
				if x.Body != nil {
					walk(x.Body)
				}
				resultStack = resultStack[:len(resultStack)-1]
				return
			case *ast.CallExpr:
				if funTV, ok := info.Types[x.Fun]; ok && funTV.Type != nil {
					if funTV.IsType() && len(x.Args) == 1 {
						if argTV, ok := info.Types[x.Args[0]]; ok {
							checkConv(x.Args[0].Pos(), argTV.Type, funTV.Type)
						}
					} else if sig, ok := gotypes.Unalias(funTV.Type).Underlying().(*gotypes.Signature); ok {
						checkCallArgsNoInterface(x, sig, info, checkConv)
					}
				}
			case *ast.AssignStmt:
				if x.Tok == token.ASSIGN && len(x.Lhs) == len(x.Rhs) {
					for i := range x.Lhs {
						ltv, lok := info.Types[x.Lhs[i]]
						rtv, rok := info.Types[x.Rhs[i]]
						if lok && rok {
							checkConv(x.Rhs[i].Pos(), rtv.Type, ltv.Type)
						}
					}
				}
			case *ast.ValueSpec:
				if x.Type != nil {
					if dstTV, ok := info.Types[x.Type]; ok && len(x.Values) == len(x.Names) {
						for _, val := range x.Values {
							if vtv, ok := info.Types[val]; ok {
								checkConv(val.Pos(), vtv.Type, dstTV.Type)
							}
						}
					}
				}
			case *ast.ReturnStmt:
				if len(resultStack) > 0 {
					if res := resultStack[len(resultStack)-1]; res != nil && len(x.Results) == res.Len() {
						for i, expr := range x.Results {
							if tv, ok := info.Types[expr]; ok {
								checkConv(expr.Pos(), tv.Type, res.At(i).Type())
							}
						}
					}
				}
			case *ast.SendStmt:
				if chTV, ok := info.Types[x.Chan]; ok && chTV.Type != nil {
					if ch, ok := gotypes.Unalias(chTV.Type).Underlying().(*gotypes.Chan); ok {
						if vtv, ok := info.Types[x.Value]; ok {
							checkConv(x.Value.Pos(), vtv.Type, ch.Elem())
						}
					}
				}
			}
			ast.Inspect(n, func(child ast.Node) bool {
				if child == nil || child == n {
					return true
				}
				walk(child)
				return false
			})
		}
		walk(af)
	}
	return diags
}

func checkCallArgsNoInterface(
	call *ast.CallExpr,
	sig *gotypes.Signature,
	info *gotypes.Info,
	checkConv func(pos token.Pos, src, dst gotypes.Type),
) {
	params := sig.Params()
	if params == nil || params.Len() == 0 {
		return
	}
	if len(call.Args) == 1 && params.Len() > 1 {
		if tv, ok := info.Types[call.Args[0]]; ok {
			if tup, ok := tv.Type.(*gotypes.Tuple); ok && tup.Len() == params.Len() {
				for i := range tup.Len() {
					checkConv(call.Args[0].Pos(), tup.At(i).Type(), params.At(i).Type())
				}
			}
		}
		return
	}
	for i, arg := range call.Args {
		tv, ok := info.Types[arg]
		if !ok || tv.Type == nil {
			continue
		}
		var paramType gotypes.Type
		if sig.Variadic() && i >= params.Len()-1 {
			last := params.At(params.Len() - 1).Type()
			if call.Ellipsis.IsValid() {
				paramType = last
			} else if sl, ok := gotypes.Unalias(last).Underlying().(*gotypes.Slice); ok {
				paramType = sl.Elem()
			}
		} else if i < params.Len() {
			paramType = params.At(i).Type()
		}
		if paramType != nil {
			checkConv(arg.Pos(), tv.Type, paramType)
		}
	}
}

func instanceTypeParams(obj gotypes.Object) *gotypes.TypeParamList {
	if obj == nil {
		return nil
	}
	switch o := obj.(type) {
	case *gotypes.Func:
		if sig, ok := o.Type().(*gotypes.Signature); ok {
			return sig.TypeParams()
		}
	case *gotypes.TypeName:
		if named, ok := gotypes.Unalias(o.Type()).(*gotypes.Named); ok {
			return named.TypeParams()
		}
	}
	return nil
}

func findNoInterfaceMethod(tpkg *types.Package, concrete gotypes.Type, iface *gotypes.Interface) string {
	if concrete == nil || iface == nil || iface.Empty() {
		return ""
	}
	un := gotypes.Unalias(concrete)
	if _, ok := un.(*gotypes.TypeParam); ok {
		return ""
	}
	if _, ok := un.Underlying().(*gotypes.Interface); ok {
		return ""
	}
	mset := gotypes.NewMethodSet(concrete)
	for i := range iface.NumMethods() {
		m := iface.Method(i)
		sel := mset.Lookup(m.Pkg(), m.Name())
		if sel == nil {
			continue
		}
		if obj := tpkg.Object(sel.Obj()); obj != nil && obj.IsNoInterface() {
			return m.Name()
		}
	}
	return ""
}
