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

// checkAnonymousInterfaceCycles detects unnamed recursive interfaces that
// cannot be represented as finite runtime type descriptors (go.dev/issue/56103).
func checkAnonymousInterfaceCycles(
	fset *token.FileSet,
	files []*ast.File,
	info *gotypes.Info,
) []Diagnostic {
	if info == nil {
		return nil
	}
	var diags []Diagnostic
	var finder anonInterfaceCycleFinder
	for _, af := range files {
		if af == nil {
			continue
		}
		ast.Inspect(af, func(n ast.Node) bool {
			if ifaceNode, ok := n.(*ast.InterfaceType); ok {
				if tv, ok := info.Types[ifaceNode]; ok && tv.Type != nil {
					if iface, ok := gotypes.Unalias(tv.Type).(*gotypes.Interface); ok && finder.hasCycle(iface) {
						pos := fset.Position(ifaceNode.Pos())
						diags = append(diags, Diagnostic{
							File:    pos.Filename,
							Line:    pos.Line,
							Col:     pos.Column,
							Message: "invalid recursive type: anonymous interface refers to itself",
						})
						for typ := range finder.cyclic {
							finder.cyclic[typ] = false
						}
					}
				}
				return false
			}
			return true
		})
	}
	return diags
}

type anonInterfaceCycleFinder struct {
	cyclic map[*gotypes.Interface]bool
}

func (f *anonInterfaceCycleFinder) hasCycle(typ *gotypes.Interface) bool {
	for i := range typ.NumMethods() {
		if f.visit(typ.Method(i).Type()) {
			return true
		}
	}
	return false
}

func (f *anonInterfaceCycleFinder) visit(typ0 gotypes.Type) bool {
	for {
		switch typ := gotypes.Unalias(typ0).(type) {
		case *gotypes.Basic, *gotypes.Named, *gotypes.TypeParam:
			return false
		case *gotypes.Pointer:
			typ0 = typ.Elem()
		case *gotypes.Array:
			typ0 = typ.Elem()
		case *gotypes.Chan:
			typ0 = typ.Elem()
		case *gotypes.Map:
			if f.visit(typ.Key()) {
				return true
			}
			typ0 = typ.Elem()
		case *gotypes.Slice:
			typ0 = typ.Elem()
		case *gotypes.Struct:
			for i := range typ.NumFields() {
				if f.visit(typ.Field(i).Type()) {
					return true
				}
			}
			return false
		case *gotypes.Interface:
			if typ.NumExplicitMethods() == 0 && typ.NumEmbeddeds() == 0 {
				return false
			}
			if x, ok := f.cyclic[typ]; ok {
				return x
			}
			if f.cyclic == nil {
				f.cyclic = make(map[*gotypes.Interface]bool)
			}
			f.cyclic[typ] = true
			if f.hasCycle(typ) {
				return true
			}
			f.cyclic[typ] = false
			return false
		case *gotypes.Signature:
			return f.visit(typ.Params()) || f.visit(typ.Results())
		case *gotypes.Tuple:
			for i := range typ.Len() {
				if f.visit(typ.At(i).Type()) {
					return true
				}
			}
			return false
		case *gotypes.Union:
			for i := range typ.Len() {
				if f.visit(typ.Term(i).Type()) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
}

// checkNotInHeapTypeArgs enforces Go's restriction against instantiating generic
// functions or types with not-in-heap types such as runtime/cgo.Incomplete.
func checkNotInHeapTypeArgs(
	fset *token.FileSet,
	tpkg *types.Package,
	info *gotypes.Info,
) []Diagnostic {
	if info == nil || len(info.Instances) == 0 {
		return nil
	}
	type instEntry struct {
		pos token.Pos
		typ gotypes.Type
	}
	var bad []instEntry
	for ident, inst := range info.Instances {
		if ident == nil || inst.TypeArgs == nil {
			continue
		}
		for i := range inst.TypeArgs.Len() {
			targ := inst.TypeArgs.At(i)
			if isNotInHeapType(targ, nil) {
				bad = append(bad, instEntry{pos: ident.Pos(), typ: targ})
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	slices.SortFunc(bad, func(a, b instEntry) int {
		if a.pos < b.pos {
			return -1
		}
		if a.pos > b.pos {
			return 1
		}
		return 0
	})
	var qf gotypes.Qualifier
	if tpkg != nil && tpkg.GoPackage() != nil {
		qf = gotypes.RelativeTo(tpkg.GoPackage())
	}
	diags := make([]Diagnostic, 0, len(bad))
	for _, entry := range bad {
		pos := fset.Position(entry.pos)
		diags = append(diags, Diagnostic{
			File:    pos.Filename,
			Line:    pos.Line,
			Col:     pos.Column,
			Message: fmt.Sprintf("cannot use incomplete (or unallocatable) type as a type argument: %s", gotypes.TypeString(entry.typ, qf)),
		})
	}
	return diags
}

func isNotInHeapType(t gotypes.Type, seen map[gotypes.Type]bool) bool {
	if t == nil {
		return false
	}
	t = gotypes.Unalias(t)
	if seen != nil && seen[t] {
		return false
	}
	if named, ok := t.(*gotypes.Named); ok {
		if obj := named.Obj(); obj != nil && obj.Pkg() != nil {
			pkgPath := obj.Pkg().Path()
			if (obj.Name() == "nih" && (pkgPath == "internal/runtime/sys" || pkgPath == "runtime/internal/sys")) ||
				(obj.Name() == "Incomplete" && pkgPath == "runtime/cgo") {
				return true
			}
		}
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[t] = true
		t = named.Underlying()
	}
	switch u := t.(type) {
	case *gotypes.Array:
		return isNotInHeapType(u.Elem(), seen)
	case *gotypes.Struct:
		for i := range u.NumFields() {
			if isNotInHeapType(u.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// checkPrintBuiltinArgs rejects aggregate types (arrays and structs) passed to
// the predeclared print and println builtins, matching Go compiler restrictions.
func checkPrintBuiltinArgs(
	fset *token.FileSet,
	files []*ast.File,
	info *gotypes.Info,
) []Diagnostic {
	if info == nil {
		return nil
	}
	var diags []Diagnostic
	for _, af := range files {
		if af == nil {
			continue
		}
		ast.Inspect(af, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			ident, ok := call.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			bi, ok := info.Uses[ident].(*gotypes.Builtin)
			if !ok || (bi.Name() != "print" && bi.Name() != "println") {
				return true
			}
			for _, arg := range call.Args {
				tv, ok := info.Types[arg]
				if !ok || tv.Type == nil {
					continue
				}
				switch gotypes.Unalias(tv.Type).Underlying().(type) {
				case *gotypes.Array, *gotypes.Struct:
					pos := fset.Position(call.Pos())
					diags = append(diags, Diagnostic{
						File:    pos.Filename,
						Line:    pos.Line,
						Col:     pos.Column,
						Message: fmt.Sprintf("illegal types for operand: %s", bi.Name()),
					})
				}
			}
			return true
		})
	}
	return diags
}

// annotateGotoBlockStart enriches go/types "goto <L> jumps into block" messages
// with the target block's starting file:line location, matching Go's compiler.
func annotateGotoBlockStart(fset *token.FileSet, files []*ast.File, diags []Diagnostic) {
	if fset == nil || len(diags) == 0 {
		return
	}
	for i := range diags {
		msg := diags[i].Message
		if !strings.HasPrefix(msg, "goto ") || !strings.HasSuffix(msg, " jumps into block") {
			continue
		}
		label := strings.TrimSuffix(strings.TrimPrefix(msg, "goto "), " jumps into block")
		if label == "" || strings.ContainsAny(label, " \t") {
			continue
		}
		if blkPos, ok := findGotoTargetBlockPos(fset, files, diags[i].File, diags[i].Line, label); ok {
			p := fset.Position(blkPos)
			if p.IsValid() {
				diags[i].Message = fmt.Sprintf("%s starting at %s:%d", msg, p.Filename, p.Line)
			}
		}
	}
}

func findGotoTargetBlockPos(fset *token.FileSet, files []*ast.File, file string, line int, label string) (token.Pos, bool) {
	for _, af := range files {
		if af == nil {
			continue
		}
		var enclosing *ast.BlockStmt
		var findBody func(n ast.Node)
		findBody = func(n ast.Node) {
			if n == nil {
				return
			}
			switch x := n.(type) {
			case *ast.FuncDecl:
				if x.Body != nil && blockContainsLine(fset, x.Body, file, line) {
					enclosing = x.Body
				}
			case *ast.FuncLit:
				if x.Body != nil && blockContainsLine(fset, x.Body, file, line) {
					enclosing = x.Body
				}
			}
			ast.Inspect(n, func(child ast.Node) bool {
				if child == nil || child == n {
					return true
				}
				findBody(child)
				return false
			})
		}
		findBody(af)
		if enclosing == nil {
			continue
		}
		if pos, ok := findLabelBlockPosInFunc(enclosing, label); ok {
			return pos, true
		}
	}
	return token.NoPos, false
}

func blockContainsLine(fset *token.FileSet, body *ast.BlockStmt, file string, line int) bool {
	if body == nil {
		return false
	}
	start := fset.Position(body.Pos())
	end := fset.Position(body.End())
	return start.Filename == file && line >= start.Line && line <= end.Line
}

func findLabelBlockPosInFunc(root *ast.BlockStmt, label string) (token.Pos, bool) {
	var found token.Pos
	var walk func(n ast.Node, curBlock token.Pos)
	walk = func(n ast.Node, curBlock token.Pos) {
		if n == nil || found.IsValid() {
			return
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			// Labels are scoped to the enclosing function, not nested closures.
			return
		case *ast.LabeledStmt:
			if x.Label != nil && x.Label.Name == label {
				found = curBlock
				return
			}
			walk(x.Stmt, curBlock)
			return
		case *ast.BlockStmt:
			nextBlock := x.Lbrace
			for _, st := range x.List {
				walk(st, nextBlock)
			}
			return
		case *ast.CaseClause:
			nextBlock := x.Pos()
			for _, st := range x.Body {
				walk(st, nextBlock)
			}
			return
		case *ast.CommClause:
			nextBlock := x.Pos()
			for _, st := range x.Body {
				walk(st, nextBlock)
			}
			return
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			walk(child, curBlock)
			return false
		})
	}
	walk(root, root.Lbrace)
	return found, found.IsValid()
}

// refineMultiVarRangeDiagnostics refines "range clause permits at most two
// iteration variables" on go/parser's BadStmt when the ranged expression is a
// single-variable type (such as a channel), matching go/types' priority.
func refineMultiVarRangeDiagnostics(
	fset *token.FileSet,
	files []*ast.File,
	fileSrcs [][]byte,
	info *gotypes.Info,
	tpkg *types.Package,
	diags []Diagnostic,
) {
	if fset == nil || info == nil || len(diags) == 0 {
		return
	}
	var qf gotypes.Qualifier
	if tpkg != nil && tpkg.GoPackage() != nil {
		qf = gotypes.RelativeTo(tpkg.GoPackage())
	}
	for i := range diags {
		if diags[i].Message != "range clause permits at most two iteration variables" {
			continue
		}
		exprIdent, scope, ok := findBadRangeExprInScope(fset, files, fileSrcs, info, diags[i].File, diags[i].Line)
		if !ok || exprIdent == "" || scope == nil {
			continue
		}
		_, obj := scope.LookupParent(exprIdent, token.NoPos)
		if obj == nil || obj.Type() == nil {
			continue
		}
		if isSingleVarRangeType(obj.Type()) {
			diags[i].Message = fmt.Sprintf("range over %s (variable of type %s) permits only one iteration variable",
				exprIdent, gotypes.TypeString(obj.Type(), qf))
		}
	}
}

func findBadRangeExprInScope(
	fset *token.FileSet,
	files []*ast.File,
	fileSrcs [][]byte,
	info *gotypes.Info,
	file string,
	line int,
) (string, *gotypes.Scope, bool) {
	for i, af := range files {
		if af == nil || i >= len(fileSrcs) {
			continue
		}
		tf := fset.File(af.Pos())
		if tf == nil {
			continue
		}
		src := fileSrcs[i]
		var foundExpr string
		var foundScope *gotypes.Scope
		var walk func(n ast.Node, cur *gotypes.Scope)
		walk = func(n ast.Node, cur *gotypes.Scope) {
			if n == nil || foundExpr != "" {
				return
			}
			switch x := n.(type) {
			case *ast.FuncDecl:
				if sc := info.Scopes[x.Type]; sc != nil {
					cur = sc
				}
			case *ast.FuncLit:
				if sc := info.Scopes[x.Type]; sc != nil {
					cur = sc
				}
			default:
				if sc := info.Scopes[n]; sc != nil {
					cur = sc
				}
			}
			if bs, ok := n.(*ast.BadStmt); ok {
				p := fset.Position(bs.From)
				if p.Filename == file && p.Line == line {
					if name := scanRangeTargetIdent(src, tf.Offset(bs.From), tf.Offset(bs.To)); name != "" {
						foundExpr = name
						foundScope = cur
						return
					}
				}
			}
			ast.Inspect(n, func(child ast.Node) bool {
				if child == nil || child == n {
					return true
				}
				walk(child, cur)
				return false
			})
		}
		walk(af, info.Scopes[af])
		if foundExpr != "" {
			return foundExpr, foundScope, true
		}
	}
	return "", nil, false
}

func scanRangeTargetIdent(src []byte, from, to int) string {
	if from < 0 || from >= len(src) {
		return ""
	}
	if to <= from || to > len(src) {
		_, to = lineBounds(src, from)
	}
	toks := scanLineTokens(src[from:to])
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].tok == token.RANGE && toks[i+1].tok == token.IDENT {
			return toks[i+1].lit
		}
	}
	return ""
}

func isSingleVarRangeType(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	switch u := gotypes.Unalias(t).Underlying().(type) {
	case *gotypes.Chan:
		return true
	case *gotypes.Basic:
		return u.Info()&gotypes.IsInteger != 0
	default:
		return false
	}
}
