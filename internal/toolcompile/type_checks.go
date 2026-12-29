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
	done   map[gotypes.Type]bool
	visits int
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
	f.visits++
	typ := gotypes.Unalias(typ0)
	switch t := typ.(type) {
	case *gotypes.Basic, *gotypes.Named, *gotypes.TypeParam:
		return false
	case *gotypes.Interface:
		if t.NumExplicitMethods() == 0 && t.NumEmbeddeds() == 0 {
			return false
		}
		if x, ok := f.cyclic[t]; ok {
			return x
		}
		if f.cyclic == nil {
			f.cyclic = make(map[*gotypes.Interface]bool)
		}
		f.cyclic[t] = true
		if f.hasCycle(t) {
			return true
		}
		f.cyclic[t] = false
		return false
	}

	if f.done[typ] {
		return false
	}
	var cyclic bool
	switch t := typ.(type) {
	case *gotypes.Pointer:
		cyclic = f.visit(t.Elem())
	case *gotypes.Array:
		cyclic = f.visit(t.Elem())
	case *gotypes.Chan:
		cyclic = f.visit(t.Elem())
	case *gotypes.Map:
		cyclic = f.visit(t.Key()) || f.visit(t.Elem())
	case *gotypes.Slice:
		cyclic = f.visit(t.Elem())
	case *gotypes.Struct:
		for i := range t.NumFields() {
			if f.visit(t.Field(i).Type()) {
				cyclic = true
				break
			}
		}
	case *gotypes.Signature:
		cyclic = f.visit(t.Params()) || f.visit(t.Results())
	case *gotypes.Tuple:
		for i := range t.Len() {
			if f.visit(t.At(i).Type()) {
				cyclic = true
				break
			}
		}
	case *gotypes.Union:
		for i := range t.Len() {
			if f.visit(t.Term(i).Type()) {
				cyclic = true
				break
			}
		}
	default:
		return false
	}
	if !cyclic {
		if f.done == nil {
			f.done = make(map[gotypes.Type]bool)
		}
		f.done[typ] = true
	}
	return cyclic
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
	var checker notInHeapChecker
	var bad []instEntry
	for ident, inst := range info.Instances {
		if ident == nil || inst.TypeArgs == nil {
			continue
		}
		for i := range inst.TypeArgs.Len() {
			targ := inst.TypeArgs.At(i)
			if checker.isNotInHeap(targ) {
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

type notInHeapChecker struct {
	memo   map[gotypes.Type]bool
	visits int
}

func (c *notInHeapChecker) isNotInHeap(t gotypes.Type) bool {
	c.visits++
	if t == nil {
		return false
	}
	t = gotypes.Unalias(t)
	if res, ok := c.memo[t]; ok {
		return res
	}
	if c.memo == nil {
		c.memo = make(map[gotypes.Type]bool)
	}
	// Mark false while active to break cycles on malformed recursive types.
	c.memo[t] = false

	var res bool
	switch u := t.(type) {
	case *gotypes.Named:
		if obj := u.Obj(); obj != nil && obj.Pkg() != nil {
			pkgPath := obj.Pkg().Path()
			if (obj.Name() == "nih" && (pkgPath == "internal/runtime/sys" || pkgPath == "runtime/internal/sys")) ||
				(obj.Name() == "Incomplete" && pkgPath == "runtime/cgo") {
				res = true
				break
			}
		}
		res = c.isNotInHeap(u.Underlying())
	case *gotypes.Array:
		res = c.isNotInHeap(u.Elem())
	case *gotypes.Struct:
		for i := range u.NumFields() {
			if c.isNotInHeap(u.Field(i).Type()) {
				res = true
				break
			}
		}
	}
	c.memo[t] = res
	return res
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
		if blkPos, ok := findGotoTargetBlockPos(fset, files, diags[i].File, diags[i].Line, diags[i].Col, label); ok {
			p := fset.Position(blkPos)
			if p.IsValid() {
				diags[i].Message = fmt.Sprintf("%s starting at %s:%d", msg, p.Filename, p.Line)
			}
		}
	}
}

func findGotoTargetBlockPos(fset *token.FileSet, files []*ast.File, file string, line, col int, label string) (token.Pos, bool) {
	for _, af := range files {
		if af == nil {
			continue
		}
		var enclosing *ast.BlockStmt
		var bodyStack []*ast.BlockStmt
		var findGoto func(n ast.Node)
		findGoto = func(n ast.Node) {
			if n == nil || enclosing != nil {
				return
			}
			switch x := n.(type) {
			case *ast.FuncDecl:
				if x.Body != nil {
					bodyStack = append(bodyStack, x.Body)
					findGoto(x.Body)
					bodyStack = bodyStack[:len(bodyStack)-1]
				}
				return
			case *ast.FuncLit:
				if x.Body != nil {
					bodyStack = append(bodyStack, x.Body)
					findGoto(x.Body)
					bodyStack = bodyStack[:len(bodyStack)-1]
				}
				return
			case *ast.BranchStmt:
				if x.Tok == token.GOTO && x.Label != nil && x.Label.Name == label && len(bodyStack) > 0 {
					p := fset.Position(x.Pos())
					lp := fset.Position(x.Label.Pos())
					if p.Filename == file && p.Line == line && (col == 0 || p.Column == col || lp.Column == col) {
						top := bodyStack[len(bodyStack)-1]
						if top.Pos() <= x.Pos() && x.End() <= top.End() {
							enclosing = top
							return
						}
					}
				}
			}
			ast.Inspect(n, func(child ast.Node) bool {
				if child == nil || child == n {
					return true
				}
				findGoto(child)
				return false
			})
		}
		findGoto(af)
		if enclosing == nil {
			continue
		}
		if pos, ok := findLabelBlockPosInFunc(enclosing, label); ok {
			return pos, true
		}
	}
	return token.NoPos, false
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
// bare identifier of a single-variable type (such as a channel).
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
		exprIdent, stmtPos, scope, ok := findBadRangeExprInScope(fset, files, fileSrcs, info, diags[i].File, diags[i].Line, diags[i].Col)
		if !ok || exprIdent == "" || scope == nil {
			continue
		}
		_, obj := scope.LookupParent(exprIdent, stmtPos)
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
	col int,
) (string, token.Pos, *gotypes.Scope, bool) {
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
		var foundPos token.Pos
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
				start := fset.Position(bs.From)
				end := fset.Position(bs.To)
				if start.Filename == file && posInSpan(line, col, start, end) {
					if name := scanRangeTargetBareIdent(src, tf.Offset(bs.From), tf.Offset(bs.To)); name != "" {
						foundExpr = name
						foundPos = bs.From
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
			return foundExpr, foundPos, foundScope, true
		}
	}
	return "", token.NoPos, nil, false
}

func posInSpan(line, col int, start, end token.Position) bool {
	if line < start.Line || (end.Line > 0 && line > end.Line) {
		return false
	}
	if col > 0 {
		if line == start.Line && col < start.Column {
			return false
		}
		if end.Line > 0 && line == end.Line && end.Column > 0 && col > end.Column {
			return false
		}
	}
	return true
}

func scanRangeTargetBareIdent(src []byte, from, to int) string {
	if from < 0 || from >= len(src) {
		return ""
	}
	if to <= from || to > len(src) {
		_, to = lineBounds(src, from)
	}
	toks := scanLineTokens(src[from:to])
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].tok == token.RANGE && toks[i+1].tok == token.IDENT {
			if i+2 >= len(toks) || toks[i+2].tok == token.LBRACE || toks[i+2].tok == token.SEMICOLON {
				return toks[i+1].lit
			}
			return ""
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
