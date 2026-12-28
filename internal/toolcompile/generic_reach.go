package toolcompile

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/types"
)

const (
	maxGenericReachDepth = 256
	maxSameFuncPolyDepth = 8
)

type funcReachKey struct {
	pkgPath  string
	recvName string
	name     string
}

type genericChainNode struct {
	key  funcReachKey
	prev *genericChainNode
}

func (c *genericChainNode) count(k funcReachKey) int {
	n := 0
	for cur := c; cur != nil; cur = cur.prev {
		if cur.key == k {
			n++
		}
	}
	return n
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
	onNode      func(n ast.Node, info *gotypes.Info, subst map[*gotypes.TypeParam]gotypes.Type, reportPos token.Pos, isLocal bool)
}

type genericWorkItem struct {
	entry   genericFuncEntry
	subst   map[*gotypes.TypeParam]gotypes.Type
	depth   int
	chain   *genericChainNode
	callPos token.Pos
	isLocal bool
}

func makeGenericReachWalker(
	fset *token.FileSet,
	files []*ast.File,
	tpkg *types.Package,
	info *gotypes.Info,
	fallbackImp gotypes.Importer,
	pkgMatch func(gp *types.GenericPackage) bool,
	onNode func(n ast.Node, info *gotypes.Info, subst map[*gotypes.TypeParam]gotypes.Type, reportPos token.Pos, isLocal bool),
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

func computeRelevantGenericPkgs(tpkg *types.Package, match func(*types.GenericPackage) bool) map[string]bool {
	gps := tpkg.GenericPackages()
	if len(gps) == 0 {
		return nil
	}
	if match == nil {
		out := make(map[string]bool, len(gps))
		for p := range gps {
			out[p] = true
		}
		return out
	}
	rel := make(map[string]bool)
	for p, gp := range gps {
		if match(gp) {
			rel[p] = true
		}
	}
	if len(rel) == 0 {
		return nil
	}
	for changed := true; changed; {
		changed = false
		for p, gp := range gps {
			if rel[p] || gp == nil {
				continue
			}
			for _, imp := range gp.Imports {
				if rel[imp] {
					rel[p] = true
					changed = true
					break
				}
			}
		}
	}
	return rel
}

func (w *genericReachWalker) run() {
	for _, af := range w.files {
		w.walkNode(af, w.info, nil, 0, nil, token.NoPos, true, nil)
	}
	for i := 0; i < len(w.queue); i++ {
		item := w.queue[i]
		w.walkFuncBody(item.entry.decl.Body, item.entry.info, item.subst, item.depth, item.chain, item.callPos, item.isLocal)
	}
}

func (w *genericReachWalker) walkFuncBody(
	body *ast.BlockStmt,
	info *gotypes.Info,
	subst map[*gotypes.TypeParam]gotypes.Type,
	depth int,
	chain *genericChainNode,
	callPos token.Pos,
	isLocal bool,
) {
	if body == nil {
		return
	}
	flow := &funcFlowState{}
	w.walkStmtList(body.List, info, subst, depth, chain, callPos, isLocal, flow)
	for i := 0; i < len(flow.activeQueue); i++ {
		tail := flow.activeQueue[i]
		w.walkStmtList(tail.stmts, info, subst, depth, chain, callPos, isLocal, flow)
	}
}

func (w *genericReachWalker) resolveEntry(origin *gotypes.Func) (genericFuncEntry, bool, bool) {
	if origin == nil {
		return genericFuncEntry{}, false, false
	}
	pkgPath := ""
	if origin.Pkg() != nil {
		pkgPath = origin.Pkg().Path()
	}
	k := makeFuncReachKey(origin, pkgPath)
	if ent, ok := w.localFuncs[k]; ok {
		return ent, true, true
	}
	if w.tpkg == nil || pkgPath == "" || !w.pkgRelevant[pkgPath] {
		return genericFuncEntry{}, false, false
	}
	cache := w.loadImportedGenericPkg(pkgPath)
	if cache == nil {
		return genericFuncEntry{}, false, false
	}
	ent, ok := cache.funcs[k]
	return ent, false, ok
}

func (w *genericReachWalker) loadImportedGenericPkg(pkgPath string) *importedGenericCache {
	if c, ok := w.imported[pkgPath]; ok {
		return c
	}
	c := &importedGenericCache{loaded: true, funcs: make(map[funcReachKey]genericFuncEntry)}
	w.imported[pkgPath] = c

	gp, ok := w.tpkg.GenericPackage(pkgPath)
	if !ok || gp == nil || len(gp.Files) == 0 {
		return c
	}
	if w.importByPth == nil {
		w.importByPth = collectTransitiveImports(w.tpkg.GoPackage())
	}
	gpFset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(gp.Files))
	for _, gf := range gp.Files {
		af, err := goparser.ParseFile(gpFset, gf.Name, gf.Source, 0)
		if err != nil || af == nil {
			return c
		}
		astFiles = append(astFiles, af)
	}
	gpInfo := newTypesInfo(len(astFiles))
	conf := gotypes.Config{
		Importer:  &pkgMapImporter{byPath: w.importByPth, fallback: w.fallbackImp},
		Sizes:     w.tpkg.Sizes(),
		GoVersion: gp.GoVersion,
		Error:     func(error) {},
	}
	if _, err := conf.Check(pkgPath, gpFset, astFiles, gpInfo); err != nil {
		return c
	}
	for _, af := range astFiles {
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Body == nil || !isGenericFuncDecl(fn) {
				continue
			}
			if obj, ok := gpInfo.Defs[fn.Name].(*gotypes.Func); ok && obj != nil {
				k := makeFuncReachKey(obj, pkgPath)
				c.funcs[k] = genericFuncEntry{
					origin: obj,
					decl:   fn,
					info:   gpInfo,
					fset:   gpFset,
				}
			}
		}
	}
	return c
}

func (w *genericReachWalker) enqueueFunc(origin *gotypes.Func, args []gotypes.Type, depth int, chain *genericChainNode, callPos token.Pos) {
	if origin == nil || len(args) == 0 || depth > maxGenericReachDepth {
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
	if chain.count(k) >= maxSameFuncPolyDepth {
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
		entry:   entry,
		subst:   subst,
		depth:   depth,
		chain:   &genericChainNode{key: k, prev: chain},
		callPos: callPos,
		isLocal: isLocal,
	})
}

func (w *genericReachWalker) enqueueNamedMethods(named *gotypes.Named, depth int, chain *genericChainNode, callPos token.Pos, visited map[gotypes.Type]bool) {
	if named == nil || named.TypeArgs() == nil || named.TypeArgs().Len() == 0 || depth > maxGenericReachDepth {
		return
	}
	if visited[named] {
		return
	}
	visited[named] = true
	targs := typeListToSlice(named.TypeArgs())
	orig := named.Origin()
	for i := range orig.NumMethods() {
		w.enqueueFunc(orig.Method(i), targs, depth, chain, callPos)
	}
	if st, ok := named.Underlying().(*gotypes.Struct); ok {
		for i := range st.NumFields() {
			ft := gotypes.Unalias(st.Field(i).Type())
			if ptr, ok := ft.(*gotypes.Pointer); ok {
				ft = gotypes.Unalias(ptr.Elem())
			}
			if emb, ok := ft.(*gotypes.Named); ok && emb.TypeArgs() != nil && emb.TypeArgs().Len() > 0 {
				w.enqueueNamedMethods(emb, depth, chain, callPos, visited)
			}
		}
	}
}

func (w *genericReachWalker) walkNode(
	n ast.Node,
	info *gotypes.Info,
	subst map[*gotypes.TypeParam]gotypes.Type,
	depth int,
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
			w.walkNode(x.Recv, info, subst, depth, chain, callPos, isLocal, nil)
		}
		if x.Type != nil {
			w.walkNode(x.Type, info, subst, depth, chain, callPos, isLocal, nil)
		}
		if x.Body != nil {
			w.walkFuncBody(x.Body, info, subst, depth, chain, callPos, isLocal)
		}
		return
	case *ast.FuncLit:
		if x.Type != nil {
			w.walkNode(x.Type, info, subst, depth, chain, callPos, isLocal, nil)
		}
		if x.Body != nil {
			w.walkFuncBody(x.Body, info, subst, depth, chain, callPos, isLocal)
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
		if x.Label != nil && !flow.markLabelWalked(x.Label.Name) {
			return
		}
		w.walkNode(x.Stmt, info, subst, depth, chain, callPos, isLocal, flow)
		return
	case *ast.BlockStmt:
		w.walkStmtList(x.List, info, subst, depth, chain, callPos, isLocal, flow)
		return
	case *ast.CaseClause:
		for _, e := range x.List {
			w.walkNode(e, info, subst, depth, chain, callPos, isLocal, flow)
		}
		w.walkStmtList(x.Body, info, subst, depth, chain, callPos, isLocal, flow)
		return
	case *ast.CommClause:
		w.walkNode(x.Comm, info, subst, depth, chain, callPos, isLocal, flow)
		w.walkStmtList(x.Body, info, subst, depth, chain, callPos, isLocal, flow)
		return
	case *ast.IfStmt:
		w.walkNode(x.Init, info, subst, depth, chain, callPos, isLocal, flow)
		w.walkNode(x.Cond, info, subst, depth, chain, callPos, isLocal, flow)
		if b, ok := constBool(info, x.Cond); ok {
			if b {
				w.walkNode(x.Body, info, subst, depth, chain, callPos, isLocal, flow)
				w.parkDeadLabels(x.Else, flow)
			} else {
				w.parkDeadLabels(x.Body, flow)
				w.walkNode(x.Else, info, subst, depth, chain, callPos, isLocal, flow)
			}
			return
		}
		w.walkNode(x.Body, info, subst, depth, chain, callPos, isLocal, flow)
		w.walkNode(x.Else, info, subst, depth, chain, callPos, isLocal, flow)
		return
	case *ast.ForStmt:
		w.walkNode(x.Init, info, subst, depth, chain, callPos, isLocal, flow)
		w.walkNode(x.Cond, info, subst, depth, chain, callPos, isLocal, flow)
		if b, ok := constBool(info, x.Cond); ok && !b {
			w.parkDeadLabels(x.Body, flow)
			return
		}
		w.walkNode(x.Body, info, subst, depth, chain, callPos, isLocal, flow)
		w.walkNode(x.Post, info, subst, depth, chain, callPos, isLocal, flow)
		return
	case *ast.Ident:
		if inst, ok := info.Instances[x]; ok {
			nextDepth := depth
			if subst != nil {
				nextDepth = depth + 1
			}
			cp := effectivePos(x.Pos())
			switch obj := info.Uses[x].(type) {
			case *gotypes.Func:
				if inst.TypeArgs != nil && inst.TypeArgs.Len() > 0 {
					args := substituteTypeList(w.ctxt, inst.TypeArgs, subst)
					w.enqueueFunc(obj.Origin(), args, nextDepth, chain, cp)
				}
			case *gotypes.TypeName:
				if inst.Type != nil {
					sub := substituteType(w.ctxt, inst.Type, subst, nil)
					if named, ok := gotypes.Unalias(sub).(*gotypes.Named); ok && named.TypeArgs() != nil && named.TypeArgs().Len() > 0 {
						w.enqueueNamedMethods(named, nextDepth, chain, cp, make(map[gotypes.Type]bool))
					}
				}
			}
		}
	case *ast.SelectorExpr:
		if sel := info.Selections[x]; sel != nil {
			if fn, ok := sel.Obj().(*gotypes.Func); ok && fn.Origin() != fn {
				if recvArgs := instantiatedMethodRecvTypeArgs(fn); len(recvArgs) > 0 {
					nextDepth := depth
					if subst != nil {
						nextDepth = depth + 1
					}
					args := make([]gotypes.Type, len(recvArgs))
					for i, arg := range recvArgs {
						args[i] = substituteType(w.ctxt, arg, subst, nil)
					}
					w.enqueueFunc(fn.Origin(), args, nextDepth, chain, effectivePos(x.Pos()))
				}
			}
		}
	}

	if w.onNode != nil {
		w.onNode(n, info, subst, effectivePos(n.Pos()), isLocal)
	}

	ast.Inspect(n, func(child ast.Node) bool {
		if child == nil || child == n {
			return true
		}
		w.walkNode(child, info, subst, depth, chain, callPos, isLocal, flow)
		return false
	})
}

func (w *genericReachWalker) walkStmtList(
	stmts []ast.Stmt,
	info *gotypes.Info,
	subst map[*gotypes.TypeParam]gotypes.Type,
	depth int,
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
			if ls, ok := st.(*ast.LabeledStmt); ok && ls.Label != nil {
				lbl := ls.Label.Name
				if flow.isGotoTarget(lbl) {
					if !flow.markLabelWalked(lbl) {
						return
					}
					terminated = false
					w.walkNode(ls.Stmt, info, subst, depth, chain, callPos, isLocal, flow)
					if flow != nil {
						gotoTargets = flow.gotoTargets
					}
					terminated = stmtTerminates(ls, info, gotoTargets)
				} else {
					flow.parkLabel(lbl, stmts[i:])
					if stmtContainsLabel(ls.Stmt) {
						w.parkDeadLabels(ls.Stmt, flow)
					}
				}
			} else if stmtContainsLabel(st) {
				w.parkDeadLabels(st, flow)
			}
			continue
		}
		w.walkNode(st, info, subst, depth, chain, callPos, isLocal, flow)
		if flow != nil {
			gotoTargets = flow.gotoTargets
		}
		if stmtTerminates(st, info, gotoTargets) {
			terminated = true
		}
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
		if x.Label != nil {
			flow.parkLabel(x.Label.Name, []ast.Stmt{x})
		}
		w.parkDeadLabels(x.Stmt, flow)
		return
	case *ast.BlockStmt:
		for i, st := range x.List {
			if ls, ok := st.(*ast.LabeledStmt); ok && ls.Label != nil {
				flow.parkLabel(ls.Label.Name, x.List[i:])
				w.parkDeadLabels(ls.Stmt, flow)
				continue
			}
			w.parkDeadLabels(st, flow)
		}
		return
	case *ast.CaseClause:
		for i, st := range x.Body {
			if ls, ok := st.(*ast.LabeledStmt); ok && ls.Label != nil {
				flow.parkLabel(ls.Label.Name, x.Body[i:])
				w.parkDeadLabels(ls.Stmt, flow)
				continue
			}
			w.parkDeadLabels(st, flow)
		}
		return
	case *ast.CommClause:
		for i, st := range x.Body {
			if ls, ok := st.(*ast.LabeledStmt); ok && ls.Label != nil {
				flow.parkLabel(ls.Label.Name, x.Body[i:])
				w.parkDeadLabels(ls.Stmt, flow)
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

func makeFuncReachKey(fn *gotypes.Func, fallbackPkgPath string) funcReachKey {
	pkgPath := fallbackPkgPath
	if fn.Pkg() != nil && fn.Pkg().Path() != "" {
		pkgPath = fn.Pkg().Path()
	}
	recvName := ""
	if sig, ok := fn.Type().(*gotypes.Signature); ok && sig.Recv() != nil {
		rt := gotypes.Unalias(sig.Recv().Type())
		if ptr, ok := rt.(*gotypes.Pointer); ok {
			rt = gotypes.Unalias(ptr.Elem())
		}
		if named, ok := rt.(*gotypes.Named); ok && named.Obj() != nil {
			recvName = named.Obj().Name()
		}
	}
	return funcReachKey{pkgPath: pkgPath, recvName: recvName, name: fn.Name()}
}

func collectTransitiveImports(root *gotypes.Package) map[string]*gotypes.Package {
	out := map[string]*gotypes.Package{"unsafe": gotypes.Unsafe}
	if root == nil {
		return out
	}
	var walk func(p *gotypes.Package)
	walk = func(p *gotypes.Package) {
		if p == nil {
			return
		}
		if _, seen := out[p.Path()]; seen {
			return
		}
		out[p.Path()] = p
		for _, imp := range p.Imports() {
			walk(imp)
		}
	}
	for _, imp := range root.Imports() {
		walk(imp)
	}
	return out
}

type pkgMapImporter struct {
	byPath   map[string]*gotypes.Package
	fallback gotypes.Importer
}

func (p *pkgMapImporter) Import(path string) (*gotypes.Package, error) {
	if pkg, ok := p.byPath[path]; ok {
		return pkg, nil
	}
	if p.fallback != nil {
		pkg, err := p.fallback.Import(path)
		if err == nil && pkg != nil {
			p.byPath[path] = pkg
		}
		return pkg, err
	}
	return nil, gotypes.Error{Msg: "cannot import " + path}
}
