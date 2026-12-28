package toolcompile

import (
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/types"
)

// maxPolyGrowthSteps bounds strictly increasing type-nesting depth for the same
// recursive generic function along an active instantiation chain (catching
// unbounded polymorphic recursion such as f[T] -> f[[]T] while allowing
// arbitrarily deep non-recursive chains and finite same-depth permutations).
const maxPolyGrowthSteps = 4

type funcReachKey struct {
	pkgPath  string
	recvName string
	name     string
}

type genericChainNode struct {
	key      funcReachKey
	maxDepth int
	prev     *genericChainNode
}

// polyGrowthCount returns how many strictly growing depth transitions of key k
// precede curDepth along this active instantiation chain.
func (c *genericChainNode) polyGrowthCount(k funcReachKey, curDepth int) int {
	// Walk from newest to oldest, tracking monotonic strict growth steps.
	nextDepth := curDepth
	growths := 0
	for cur := c; cur != nil; cur = cur.prev {
		if cur.key != k {
			continue
		}
		if cur.maxDepth < nextDepth {
			growths++
			nextDepth = cur.maxDepth
		}
	}
	return growths
}

type genericFuncEntry struct {
	origin *gotypes.Func
	decl   *ast.FuncDecl
	info   *gotypes.Info
	fset   *token.FileSet
}

type importedGenericCache struct {
	loaded bool
	funcs  map[funcReachKey]genericFuncEntry
}

type pendingLabelTail struct {
	label string
	stmts []ast.Stmt
}

type funcFlowState struct {
	gotoTargets  map[string]bool
	walkedLabels map[string]bool
	pending      map[string][]pendingLabelTail
	activeQueue  []pendingLabelTail
}

func (f *funcFlowState) markGoto(label string) {
	if f == nil || label == "" {
		return
	}
	if f.gotoTargets == nil {
		f.gotoTargets = make(map[string]bool)
	}
	if f.gotoTargets[label] {
		return
	}
	f.gotoTargets[label] = true
	if tails := f.pending[label]; len(tails) > 0 {
		delete(f.pending, label)
		f.activeQueue = append(f.activeQueue, tails...)
	}
}

func (f *funcFlowState) isGotoTarget(label string) bool {
	return f != nil && f.gotoTargets[label]
}

func (f *funcFlowState) markLabelWalked(label string) bool {
	if f == nil || label == "" {
		return true
	}
	if f.walkedLabels == nil {
		f.walkedLabels = make(map[string]bool)
	}
	if f.walkedLabels[label] {
		return false
	}
	f.walkedLabels[label] = true
	return true
}

func (f *funcFlowState) parkLabel(label string, stmts []ast.Stmt) {
	if f == nil || label == "" || len(stmts) == 0 {
		return
	}
	if f.walkedLabels[label] {
		return
	}
	if f.gotoTargets[label] {
		f.activeQueue = append(f.activeQueue, pendingLabelTail{label: label, stmts: stmts})
		return
	}
	if f.pending == nil {
		f.pending = make(map[string][]pendingLabelTail)
	}
	f.pending[label] = append(f.pending[label], pendingLabelTail{label: label, stmts: stmts})
}

// genericReachWalker traverses reachable non-generic AST code and transitively
// instantiated generic functions and methods (both local and imported via
// types.Package.GenericPackage), carrying concrete type-parameter substitutions
// and skipping statically unreachable code.
type genericReachWalker struct {
	fset        *token.FileSet
	files       []*ast.File
	tpkg        *types.Package
	info        *gotypes.Info
	fallbackImp gotypes.Importer
	pkgRelevant map[string]bool
	ctxt        *gotypes.Context

	localFuncs  map[funcReachKey]genericFuncEntry
	imported    map[string]*importedGenericCache
	importByPth map[string]*gotypes.Package
	seen        map[funcReachKey]map[uint64][][]gotypes.Type
	queue       []genericWorkItem
	onNode      func(n ast.Node, info *gotypes.Info, subst map[*gotypes.TypeParam]gotypes.Type, localNamed map[*gotypes.Named]*gotypes.Named, reportPos token.Pos, isLocal bool)
}

type genericWorkItem struct {
	entry      genericFuncEntry
	subst      map[*gotypes.TypeParam]gotypes.Type
	localNamed map[*gotypes.Named]*gotypes.Named
	chain      *genericChainNode
	callPos    token.Pos
	isLocal    bool
}

func makeGenericReachWalker(
	fset *token.FileSet,
	files []*ast.File,
	tpkg *types.Package,
	info *gotypes.Info,
	fallbackImp gotypes.Importer,
	pkgMatch func(gp *types.GenericPackage) bool,
	onNode func(n ast.Node, info *gotypes.Info, subst map[*gotypes.TypeParam]gotypes.Type, localNamed map[*gotypes.Named]*gotypes.Named, reportPos token.Pos, isLocal bool),
) *genericReachWalker {
	w := &genericReachWalker{
		fset:        fset,
		files:       files,
		tpkg:        tpkg,
		info:        info,
		fallbackImp: fallbackImp,
		ctxt:        gotypes.NewContext(),
		localFuncs:  make(map[funcReachKey]genericFuncEntry),
		imported:    make(map[string]*importedGenericCache),
		seen:        make(map[funcReachKey]map[uint64][][]gotypes.Type),
		onNode:      onNode,
	}
	localPkgPath := ""
	if tpkg != nil && tpkg.GoPackage() != nil {
		localPkgPath = tpkg.GoPackage().Path()
	}
	for _, af := range files {
		if af == nil {
			continue
		}
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || !isGenericFuncDecl(fn) {
				continue
			}
			if obj, ok := info.Defs[fn.Name].(*gotypes.Func); ok && obj != nil {
				k := makeFuncReachKey(obj, localPkgPath)
				w.localFuncs[k] = genericFuncEntry{
					origin: obj,
					decl:   fn,
					info:   info,
					fset:   fset,
				}
			}
		}
	}
	if tpkg != nil {
		w.pkgRelevant = computeRelevantGenericPkgs(tpkg, pkgMatch)
	}
	return w
}

func (w *genericReachWalker) run() {
	for _, af := range w.files {
		w.walkNode(af, w.info, nil, nil, nil, token.NoPos, true, nil)
	}
	for i := 0; i < len(w.queue); i++ {
		item := w.queue[i]
		w.walkFuncBody(item.entry.decl.Body, item.entry.info, item.subst, item.localNamed, item.chain, item.callPos, item.isLocal)
	}
}

func (w *genericReachWalker) walkFuncBody(
	body *ast.BlockStmt,
	info *gotypes.Info,
	subst map[*gotypes.TypeParam]gotypes.Type,
	localNamed map[*gotypes.Named]*gotypes.Named,
	chain *genericChainNode,
	callPos token.Pos,
	isLocal bool,
) {
	if body == nil {
		return
	}
	flow := &funcFlowState{}
	w.walkStmtList(body.List, info, subst, localNamed, chain, callPos, isLocal, flow)
	for i := 0; i < len(flow.activeQueue); i++ {
		tail := flow.activeQueue[i]
		w.walkStmtList(tail.stmts, info, subst, localNamed, chain, callPos, isLocal, flow)
	}
}

func (w *genericReachWalker) enqueueFunc(origin *gotypes.Func, args []gotypes.Type, chain *genericChainNode, callPos token.Pos) {
	if origin == nil || len(args) == 0 {
		return
	}
	entry, isLocal, ok := w.resolveEntry(origin)
	if !ok || entry.decl == nil || entry.decl.Body == nil {
		return
	}
	tps := funcTypeParams(entry.origin)
	if len(tps) == 0 || len(args) != len(tps) {
		return
	}
	for _, arg := range args {
		if arg == nil || containsTypeParam(arg, nil) {
			return
		}
	}
	pkgPath := ""
	if entry.origin.Pkg() != nil {
		pkgPath = entry.origin.Pkg().Path()
	}
	k := makeFuncReachKey(entry.origin, pkgPath)
	argDepth := typeArgsMaxDepth(args)
	if chain.polyGrowthCount(k, argDepth) >= maxPolyGrowthSteps {
		return
	}
	sigHash := hashTypeArgsDAG(args)
	buckets := w.seen[k]
	if buckets == nil {
		buckets = make(map[uint64][][]gotypes.Type)
		w.seen[k] = buckets
	}
	for _, prev := range buckets[sigHash] {
		if identicalTypeArgsDAG(prev, args) {
			return
		}
	}
	buckets[sigHash] = append(buckets[sigHash], args)
	subst := make(map[*gotypes.TypeParam]gotypes.Type, len(tps))
	for i, tp := range tps {
		subst[tp] = args[i]
	}
	w.queue = append(w.queue, genericWorkItem{
		entry:      entry,
		subst:      subst,
		localNamed: make(map[*gotypes.Named]*gotypes.Named),
		chain:      &genericChainNode{key: k, maxDepth: argDepth, prev: chain},
		callPos:    callPos,
		isLocal:    isLocal,
	})
}

func (w *genericReachWalker) enqueueNamedMethods(named *gotypes.Named, chain *genericChainNode, callPos token.Pos, visited map[gotypes.Type]bool) {
	if named == nil || named.TypeArgs() == nil || named.TypeArgs().Len() == 0 {
		return
	}
	if visited[named] {
		return
	}
	visited[named] = true
	targs := typeListToSlice(named.TypeArgs())
	orig := named.Origin()
	for i := range orig.NumMethods() {
		w.enqueueFunc(orig.Method(i), targs, chain, callPos)
	}
	if st, ok := named.Underlying().(*gotypes.Struct); ok {
		for i := range st.NumFields() {
			ft := gotypes.Unalias(st.Field(i).Type())
			if ptr, ok := ft.(*gotypes.Pointer); ok {
				ft = gotypes.Unalias(ptr.Elem())
			}
			if emb, ok := ft.(*gotypes.Named); ok && emb.TypeArgs() != nil && emb.TypeArgs().Len() > 0 {
				w.enqueueNamedMethods(emb, chain, callPos, visited)
			}
		}
	}
}

func (w *genericReachWalker) walkForStmt(
	x *ast.ForStmt,
	loopLabel string,
	info *gotypes.Info,
	subst map[*gotypes.TypeParam]gotypes.Type,
	localNamed map[*gotypes.Named]*gotypes.Named,
	chain *genericChainNode,
	callPos token.Pos,
	isLocal bool,
	flow *funcFlowState,
) {
	w.walkNode(x.Init, info, subst, localNamed, chain, callPos, isLocal, flow)
	w.walkNode(x.Cond, info, subst, localNamed, chain, callPos, isLocal, flow)
	if b, ok := constBool(info, x.Cond); ok && !b {
		w.parkDeadLabels(x.Body, flow)
		return
	}
	w.walkNode(x.Body, info, subst, localNamed, chain, callPos, isLocal, flow)
	if x.Post != nil {
		var gotoTargets map[string]bool
		if flow != nil {
			gotoTargets = flow.gotoTargets
		}
		if !stmtTerminates(x.Body, info, gotoTargets) ||
			hasReachableBranchTargeting(x.Body, token.CONTINUE, loopLabel, info, gotoTargets) {
			w.walkNode(x.Post, info, subst, localNamed, chain, callPos, isLocal, flow)
		}
	}
}

func (w *genericReachWalker) walkNode(
	n ast.Node,
	info *gotypes.Info,
	subst map[*gotypes.TypeParam]gotypes.Type,
	localNamed map[*gotypes.Named]*gotypes.Named,
	chain *genericChainNode,
	callPos token.Pos,
	isLocal bool,
	flow *funcFlowState,
) {
	if n == nil {
		return
	}
	effectivePos := func(nodePos token.Pos) token.Pos {
		if isLocal {
			return nodePos
		}
		return callPos
	}

	switch x := n.(type) {
	case *ast.FuncDecl:
		if subst == nil && isGenericFuncDecl(x) {
			return
		}
		if x.Recv != nil {
			w.walkNode(x.Recv, info, subst, localNamed, chain, callPos, isLocal, nil)
		}
		if x.Type != nil {
			w.walkNode(x.Type, info, subst, localNamed, chain, callPos, isLocal, nil)
		}
		if x.Body != nil {
			w.walkFuncBody(x.Body, info, subst, localNamed, chain, callPos, isLocal)
		}
		return
	case *ast.FuncLit:
		if x.Type != nil {
			w.walkNode(x.Type, info, subst, localNamed, chain, callPos, isLocal, nil)
		}
		if x.Body != nil {
			w.walkFuncBody(x.Body, info, subst, localNamed, chain, callPos, isLocal)
		}
		return
	case *ast.TypeSpec:
		if subst == nil && x.TypeParams != nil && x.TypeParams.NumFields() > 0 {
			return
		}
	case *ast.BranchStmt:
		if x.Tok == token.GOTO && x.Label != nil {
			flow.markGoto(x.Label.Name)
		}
	case *ast.LabeledStmt:
		lbl := ""
		if x.Label != nil {
			lbl = x.Label.Name
			if !flow.markLabelWalked(lbl) {
				return
			}
		}
		if fs, ok := x.Stmt.(*ast.ForStmt); ok {
			w.walkForStmt(fs, lbl, info, subst, localNamed, chain, callPos, isLocal, flow)
			return
		}
		w.walkNode(x.Stmt, info, subst, localNamed, chain, callPos, isLocal, flow)
		return
	case *ast.BlockStmt:
		w.walkStmtList(x.List, info, subst, localNamed, chain, callPos, isLocal, flow)
		return
	case *ast.CaseClause:
		for _, e := range x.List {
			w.walkNode(e, info, subst, localNamed, chain, callPos, isLocal, flow)
		}
		w.walkStmtList(x.Body, info, subst, localNamed, chain, callPos, isLocal, flow)
		return
	case *ast.CommClause:
		w.walkNode(x.Comm, info, subst, localNamed, chain, callPos, isLocal, flow)
		w.walkStmtList(x.Body, info, subst, localNamed, chain, callPos, isLocal, flow)
		return
	case *ast.IfStmt:
		w.walkNode(x.Init, info, subst, localNamed, chain, callPos, isLocal, flow)
		w.walkNode(x.Cond, info, subst, localNamed, chain, callPos, isLocal, flow)
		if b, ok := constBool(info, x.Cond); ok {
			if b {
				w.walkNode(x.Body, info, subst, localNamed, chain, callPos, isLocal, flow)
				w.parkDeadLabels(x.Else, flow)
			} else {
				w.parkDeadLabels(x.Body, flow)
				w.walkNode(x.Else, info, subst, localNamed, chain, callPos, isLocal, flow)
			}
			return
		}
		w.walkNode(x.Body, info, subst, localNamed, chain, callPos, isLocal, flow)
		w.walkNode(x.Else, info, subst, localNamed, chain, callPos, isLocal, flow)
		return
	case *ast.ForStmt:
		w.walkForStmt(x, "", info, subst, localNamed, chain, callPos, isLocal, flow)
		return
	case *ast.Ident:
		if inst, ok := info.Instances[x]; ok {
			cp := effectivePos(x.Pos())
			switch obj := info.Uses[x].(type) {
			case *gotypes.Func:
				if inst.TypeArgs != nil && inst.TypeArgs.Len() > 0 {
					args := substituteTypeList(w.ctxt, inst.TypeArgs, subst, localNamed)
					w.enqueueFunc(obj.Origin(), args, chain, cp)
				}
			case *gotypes.TypeName:
				if inst.Type != nil {
					sub := substituteType(w.ctxt, inst.Type, subst, nil, localNamed)
					if named, ok := gotypes.Unalias(sub).(*gotypes.Named); ok && named.TypeArgs() != nil && named.TypeArgs().Len() > 0 {
						w.enqueueNamedMethods(named, chain, cp, make(map[gotypes.Type]bool))
					}
				}
			}
		}
	case *ast.SelectorExpr:
		if sel := info.Selections[x]; sel != nil {
			if fn, ok := sel.Obj().(*gotypes.Func); ok && fn.Origin() != fn {
				if recvArgs := instantiatedMethodRecvTypeArgs(fn); len(recvArgs) > 0 {
					args := make([]gotypes.Type, len(recvArgs))
					for i, arg := range recvArgs {
						args[i] = substituteType(w.ctxt, arg, subst, nil, localNamed)
					}
					w.enqueueFunc(fn.Origin(), args, chain, effectivePos(x.Pos()))
				}
			}
		}
	}

	if w.onNode != nil {
		w.onNode(n, info, subst, localNamed, effectivePos(n.Pos()), isLocal)
	}

	ast.Inspect(n, func(child ast.Node) bool {
		if child == nil || child == n {
			return true
		}
		w.walkNode(child, info, subst, localNamed, chain, callPos, isLocal, flow)
		return false
	})
}

func (w *genericReachWalker) walkStmtList(
	stmts []ast.Stmt,
	info *gotypes.Info,
	subst map[*gotypes.TypeParam]gotypes.Type,
	localNamed map[*gotypes.Named]*gotypes.Named,
	chain *genericChainNode,
	callPos token.Pos,
	isLocal bool,
	flow *funcFlowState,
) {
	terminated := false
	var gotoTargets map[string]bool
	if flow != nil {
		gotoTargets = flow.gotoTargets
	}
	for i, st := range stmts {
		if st == nil {
			continue
		}
		if terminated {
			if _, isLbl := st.(*ast.LabeledStmt); isLbl {
				// Unwrap stacked labels (A: B: stmt) so every label retains the
				// full remaining statement tail stmts[i+1:] when parked or resumed.
				cur := st
				resumed := false
				for {
					ls, ok := cur.(*ast.LabeledStmt)
					if !ok {
						break
					}
					lbl := ""
					if ls.Label != nil {
						lbl = ls.Label.Name
					}
					if lbl != "" && flow.isGotoTarget(lbl) {
						if !flow.markLabelWalked(lbl) {
							return
						}
						terminated = false
						resumed = true
						if fs, ok := ls.Stmt.(*ast.ForStmt); ok {
							w.walkForStmt(fs, lbl, info, subst, localNamed, chain, callPos, isLocal, flow)
						} else {
							w.walkNode(ls.Stmt, info, subst, localNamed, chain, callPos, isLocal, flow)
						}
						if flow != nil {
							gotoTargets = flow.gotoTargets
						}
						terminated = stmtTerminates(ls, info, gotoTargets)
						break
					}
					if lbl != "" {
						tail := make([]ast.Stmt, 0, 1+len(stmts)-i-1)
						tail = append(tail, ls)
						tail = append(tail, stmts[i+1:]...)
						flow.parkLabel(lbl, tail)
					}
					cur = ls.Stmt
				}
				if !resumed && stmtContainsLabel(cur) {
					w.parkDeadLabels(cur, flow)
				}
			} else if stmtContainsLabel(st) {
				w.parkDeadLabels(st, flow)
			}
			continue
		}
		w.walkNode(st, info, subst, localNamed, chain, callPos, isLocal, flow)
		if flow != nil {
			gotoTargets = flow.gotoTargets
		}
		if stmtTerminates(st, info, gotoTargets) {
			terminated = true
		}
	}
}

func (w *genericReachWalker) parkDeadLabelStack(stmts []ast.Stmt, idx int, flow *funcFlowState) {
	cur := stmts[idx]
	for {
		ls, ok := cur.(*ast.LabeledStmt)
		if !ok {
			w.parkDeadLabels(cur, flow)
			return
		}
		if ls.Label != nil {
			tail := make([]ast.Stmt, 0, 1+len(stmts)-idx-1)
			tail = append(tail, ls)
			tail = append(tail, stmts[idx+1:]...)
			flow.parkLabel(ls.Label.Name, tail)
		}
		cur = ls.Stmt
	}
}

func (w *genericReachWalker) parkDeadLabels(n ast.Node, flow *funcFlowState) {
	if n == nil || flow == nil {
		return
	}
	switch x := n.(type) {
	case *ast.FuncLit:
		return
	case *ast.LabeledStmt:
		w.parkDeadLabelStack([]ast.Stmt{x}, 0, flow)
		return
	case *ast.BlockStmt:
		for i, st := range x.List {
			if _, ok := st.(*ast.LabeledStmt); ok {
				w.parkDeadLabelStack(x.List, i, flow)
				continue
			}
			w.parkDeadLabels(st, flow)
		}
		return
	case *ast.CaseClause:
		for i, st := range x.Body {
			if _, ok := st.(*ast.LabeledStmt); ok {
				w.parkDeadLabelStack(x.Body, i, flow)
				continue
			}
			w.parkDeadLabels(st, flow)
		}
		return
	case *ast.CommClause:
		for i, st := range x.Body {
			if _, ok := st.(*ast.LabeledStmt); ok {
				w.parkDeadLabelStack(x.Body, i, flow)
				continue
			}
			w.parkDeadLabels(st, flow)
		}
		return
	}
	ast.Inspect(n, func(child ast.Node) bool {
		if child == nil || child == n {
			return true
		}
		if _, isLit := child.(*ast.FuncLit); isLit {
			return false
		}
		w.parkDeadLabels(child, flow)
		return false
	})
}
