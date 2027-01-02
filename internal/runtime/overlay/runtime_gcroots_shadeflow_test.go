package overlay_test

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lower"
)

type taintVal struct {
	params  uint64
	globals map[string]bool
	fields  map[string]bool
}

func (t *taintVal) merge(o taintVal) bool {
	changed := false
	if (t.params | o.params) != t.params {
		t.params |= o.params
		changed = true
	}
	if len(o.globals) > 0 {
		if t.globals == nil {
			t.globals = make(map[string]bool, len(o.globals))
		}
		for g := range o.globals {
			if !t.globals[g] {
				t.globals[g] = true
				changed = true
			}
		}
	}
	if len(o.fields) > 0 {
		if t.fields == nil {
			t.fields = make(map[string]bool, len(o.fields))
		}
		for f := range o.fields {
			if !t.fields[f] {
				t.fields[f] = true
				changed = true
			}
		}
	}
	return changed
}

type taintEnv struct {
	parent *taintEnv
	vars   map[string]*taintVal
}

func (e *taintEnv) lookup(name string) (*taintVal, bool) {
	for cur := e; cur != nil; cur = cur.parent {
		if v, ok := cur.vars[name]; ok {
			return v, true
		}
	}
	return nil, false
}

func cloneTaint(tv taintVal) *taintVal {
	cp := &taintVal{params: tv.params}
	if len(tv.globals) > 0 {
		cp.globals = make(map[string]bool, len(tv.globals))
		for g := range tv.globals {
			cp.globals[g] = true
		}
	}
	if len(tv.fields) > 0 {
		cp.fields = make(map[string]bool, len(tv.fields))
		for f := range tv.fields {
			cp.fields[f] = true
		}
	}
	return cp
}

func (e *taintEnv) declare(name string, tv taintVal) {
	if name == "" || name == "_" {
		return
	}
	if e.vars == nil {
		e.vars = make(map[string]*taintVal)
	}
	e.vars[name] = cloneTaint(tv)
}

func (e *taintEnv) assign(name string, tv taintVal, inLoop bool) {
	if name == "" || name == "_" {
		return
	}
	if v, ok := e.vars[name]; ok {
		if inLoop {
			v.merge(tv)
		} else {
			e.vars[name] = cloneTaint(tv)
		}
		return
	}
	for cur := e.parent; cur != nil; cur = cur.parent {
		if v, ok := cur.vars[name]; ok {
			v.merge(tv)
			return
		}
	}
	e.declare(name, tv)
}

func (p *gcRootsASTProgram) evalTaint(e ast.Expr, env *taintEnv) taintVal {
	if e == nil {
		return taintVal{}
	}
	switch x := e.(type) {
	case *ast.Ident:
		if lv, ok := env.lookup(x.Name); ok {
			return *lv
		}
		if _, ok := p.varsByName[x.Name]; ok {
			return taintVal{globals: map[string]bool{x.Name: true}}
		}
	case *ast.ParenExpr:
		return p.evalTaint(x.X, env)
	case *ast.StarExpr:
		return p.evalTaint(x.X, env)
	case *ast.UnaryExpr:
		return p.evalTaint(x.X, env)
	case *ast.SelectorExpr:
		base := p.evalTaint(x.X, env)
		if len(base.globals) == 0 {
			return base
		}
		out := *cloneTaint(base)
		newFields := make(map[string]bool, len(base.fields)+len(base.globals))
		hasFieldFor := make(map[string]bool, len(base.fields))
		for fp := range base.fields {
			newFields[fp+"."+x.Sel.Name] = true
			if g, _, ok := strings.Cut(fp, "."); ok {
				hasFieldFor[g] = true
			}
		}
		for g := range base.globals {
			if !hasFieldFor[g] {
				newFields[g+"."+x.Sel.Name] = true
			}
		}
		out.fields = newFields
		return out
	case *ast.IndexExpr:
		return p.evalTaint(x.X, env)
	case *ast.SliceExpr:
		return p.evalTaint(x.X, env)
	case *ast.TypeAssertExpr:
		return p.evalTaint(x.X, env)
	case *ast.CallExpr:
		if len(x.Args) == 1 && isPointerConversionCall(x) {
			return p.evalTaint(x.Args[0], env)
		}
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "unsafe" && len(x.Args) >= 1 {
				switch sel.Sel.Name {
				case "Pointer", "Add", "StringData", "SliceData", "Slice":
					return p.evalTaint(x.Args[0], env)
				}
			}
		}
		callee := callFuncIdent(x.Fun)
		if callee == "uintptr" && len(x.Args) == 1 {
			return p.evalTaint(x.Args[0], env)
		}
		if (callee == "rtAtomicLoadPtr" || callee == "rtAtomicLoadRelaxedPtr") && len(x.Args) >= 1 {
			return p.evalTaint(x.Args[0], env)
		}
		var out taintVal
		if gs := p.retFromGlobal[callee]; len(gs) > 0 {
			out.merge(taintVal{globals: gs})
		}
		if pm := p.retFromParam[callee]; pm != 0 {
			for i, a := range x.Args {
				if i < 64 && (pm&(uint64(1)<<uint(i))) != 0 {
					out.merge(p.evalTaint(a, env))
				}
			}
		}
		return out
	}
	return taintVal{}
}

func (p *gcRootsASTProgram) walkFuncTaint(
	fn *rtGCScanFunc,
	onCall func(call *ast.CallExpr, env *taintEnv),
	onReturn func(rs *ast.ReturnStmt, env *taintEnv),
	onExpr func(e ast.Expr, env *taintEnv),
) {
	rootEnv := &taintEnv{vars: make(map[string]*taintVal, len(fn.params)+4)}
	for i, name := range fn.params {
		if name != "" && name != "_" && i < 64 {
			rootEnv.declare(name, taintVal{params: uint64(1) << uint(i)})
		}
	}

	visitExpr := func(e ast.Expr, env *taintEnv) {
		if e == nil {
			return
		}
		ast.Inspect(e, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok && onCall != nil {
				onCall(ce, env)
			}
			if expr, ok := n.(ast.Expr); ok && onExpr != nil {
				onExpr(expr, env)
			}
			return true
		})
	}

	var walkStmt func(st ast.Stmt, env *taintEnv, inLoop bool)
	walkStmt = func(st ast.Stmt, env *taintEnv, inLoop bool) {
		if st == nil {
			return
		}
		switch s := st.(type) {
		case *ast.BlockStmt:
			child := &taintEnv{parent: env}
			for _, sub := range s.List {
				walkStmt(sub, child, inLoop)
			}
		case *ast.DeclStmt:
			gd, ok := s.Decl.(*ast.GenDecl)
			if !ok {
				return
			}
			for _, sp := range gd.Specs {
				vs, ok := sp.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, val := range vs.Values {
					visitExpr(val, env)
				}
				for i, id := range vs.Names {
					var tv taintVal
					if i < len(vs.Values) {
						tv = p.evalTaint(vs.Values[i], env)
					}
					env.declare(id.Name, tv)
				}
			}
		case *ast.AssignStmt:
			for _, rhs := range s.Rhs {
				visitExpr(rhs, env)
			}
			rhsVals := make([]taintVal, len(s.Rhs))
			for i, rhs := range s.Rhs {
				rhsVals[i] = p.evalTaint(rhs, env)
			}
			for i := 0; i < len(s.Lhs) && i < len(rhsVals); i++ {
				if id, ok := s.Lhs[i].(*ast.Ident); ok {
					if s.Tok == token.DEFINE {
						env.declare(id.Name, rhsVals[i])
					} else {
						env.assign(id.Name, rhsVals[i], inLoop)
					}
				} else {
					visitExpr(s.Lhs[i], env)
				}
			}
		case *ast.ExprStmt:
			visitExpr(s.X, env)
		case *ast.ReturnStmt:
			for _, res := range s.Results {
				visitExpr(res, env)
			}
			if onReturn != nil {
				onReturn(s, env)
			}
		case *ast.IfStmt:
			child := &taintEnv{parent: env}
			walkStmt(s.Init, child, inLoop)
			visitExpr(s.Cond, child)
			walkStmt(s.Body, child, inLoop)
			walkStmt(s.Else, child, inLoop)
		case *ast.ForStmt:
			child := &taintEnv{parent: env}
			walkStmt(s.Init, child, false)
			for range 2 {
				visitExpr(s.Cond, child)
				walkStmt(s.Body, child, true)
				walkStmt(s.Post, child, true)
			}
		case *ast.RangeStmt:
			child := &taintEnv{parent: env}
			visitExpr(s.X, child)
			rt := p.evalTaint(s.X, child)
			if id, ok := s.Value.(*ast.Ident); ok {
				if s.Tok == token.DEFINE {
					child.declare(id.Name, rt)
				} else {
					child.assign(id.Name, rt, true)
				}
			}
			for range 2 {
				walkStmt(s.Body, child, true)
			}
		case *ast.SwitchStmt:
			child := &taintEnv{parent: env}
			walkStmt(s.Init, child, inLoop)
			visitExpr(s.Tag, child)
			walkStmt(s.Body, child, inLoop)
		case *ast.TypeSwitchStmt:
			child := &taintEnv{parent: env}
			walkStmt(s.Init, child, inLoop)
			walkStmt(s.Assign, child, inLoop)
			walkStmt(s.Body, child, inLoop)
		case *ast.CaseClause:
			child := &taintEnv{parent: env}
			for _, e := range s.List {
				visitExpr(e, child)
			}
			for _, sub := range s.Body {
				walkStmt(sub, child, inLoop)
			}
		case *ast.LabeledStmt:
			walkStmt(s.Stmt, env, inLoop)
		case *ast.DeferStmt:
			visitExpr(s.Call, env)
		case *ast.GoStmt:
			visitExpr(s.Call, env)
		}
	}

	for _, st := range fn.decl.Body.List {
		walkStmt(st, rootEnv, false)
	}
}

func funcTouchesMarkBitsOrQueue(fn *rtGCScanFunc) bool {
	if fn == nil || fn.decl.Body == nil {
		return false
	}
	found := false
	ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if x.Sel.Name == "markBits" {
				found = true
				return false
			}
		case *ast.CallExpr:
			switch callFuncIdent(x.Fun) {
			case "gcMarkPush", "gcWBBufferPtr":
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func (p *gcRootsASTProgram) ensureShadeFlow() error {
	if p.flowReady {
		return p.flowErr
	}
	p.flowReady = true
	p.retFromParam = make(map[string]uint64)
	p.retFromGlobal = make(map[string]map[string]bool)
	p.shadeParams = make(map[string]uint64)

	if !funcTouchesMarkBitsOrQueue(p.funcs["gcShade"]) {
		p.flowErr = fmt.Errorf("gcShade missing or does not touch markBits/gcMarkPush/gcWBBufferPtr")
		return p.flowErr
	}
	// Only gcShade (and helpers whose bodies transitively reach gcShade) is a
	// valid full pointer-root shade sink; gcMarkOnly alone does not push child
	// pointers onto the mark worklist.
	p.shadeParams["gcShade"] = 1 << 0

	fnNames := make([]string, 0, len(p.funcs))
	for name := range p.funcs {
		fnNames = append(fnNames, name)
	}
	slices.Sort(fnNames)

	// 1. Fixed-point return-value taint (accessors like rtAllGAt, gcRootEntryAt,
	//    gcFinEntryAt, gcPinLiveAt, ehGetPanic, cbStackAt).
	for range 12 {
		changed := false
		for _, name := range fnNames {
			fn := p.funcs[name]
			p.walkFuncTaint(fn, nil, func(rs *ast.ReturnStmt, env *taintEnv) {
				for _, res := range rs.Results {
					tv := p.evalTaint(res, env)
					if (p.retFromParam[name] | tv.params) != p.retFromParam[name] {
						p.retFromParam[name] |= tv.params
						changed = true
					}
					if len(tv.globals) > 0 {
						if p.retFromGlobal[name] == nil {
							p.retFromGlobal[name] = make(map[string]bool)
						}
						for g := range tv.globals {
							if !p.retFromGlobal[name][g] {
								p.retFromGlobal[name][g] = true
								changed = true
							}
						}
					}
				}
			}, nil)
		}
		if !changed {
			break
		}
	}

	// 2. Fixed-point parameter-to-shade propagation (gcShadeRangeWords,
	//    gcScanMaskWords, gcScanShadowStack, gcScanCoroFrameChain, gcScanOneM,
	//    rtScanGRoots, ehScanPanicPtr, pclnShadeStr, gcScanDStackFrames, etc.).
	for range 12 {
		changed := false
		for _, name := range fnNames {
			fn := p.funcs[name]
			p.walkFuncTaint(fn, func(call *ast.CallExpr, env *taintEnv) {
				callee := callFuncIdent(call.Fun)
				mask := p.shadeParams[callee]
				if mask == 0 {
					return
				}
				for i, a := range call.Args {
					if i < 64 && (mask&(uint64(1)<<uint(i))) != 0 {
						tv := p.evalTaint(a, env)
						if (p.shadeParams[name] | tv.params) != p.shadeParams[name] {
							p.shadeParams[name] |= tv.params
							changed = true
						}
					}
				}
			}, nil, nil)
		}
		if !changed {
			break
		}
	}
	return nil
}

func (p *gcRootsASTProgram) scannerShadesGlobal(scannerShort, globalVar string) (bool, map[string]bool, error) {
	if err := p.ensureShadeFlow(); err != nil {
		return false, nil, err
	}
	fn := p.funcs[scannerShort]
	if fn == nil {
		return false, nil, fmt.Errorf("scanner function %q not found in resolved runtime AST", scannerShort)
	}
	shadedWhole := false
	shadedFields := make(map[string]bool)
	prefix := globalVar + "."
	p.walkFuncTaint(fn, func(call *ast.CallExpr, env *taintEnv) {
		callee := callFuncIdent(call.Fun)
		mask := p.shadeParams[callee]
		if mask == 0 {
			return
		}
		for i, a := range call.Args {
			if i < 64 && (mask&(uint64(1)<<uint(i))) != 0 {
				tv := p.evalTaint(a, env)
				if !tv.globals[globalVar] {
					continue
				}
				foundField := false
				for fp := range tv.fields {
					if rest, ok := strings.CutPrefix(fp, prefix); ok {
						shadedFields[rest] = true
						foundField = true
					}
				}
				if !foundField {
					shadedWhole = true
				}
			}
		}
	}, nil, nil)
	return shadedWhole, shadedFields, nil
}

// verifyAliasRegistration proves that backingVar's address is stored into
// aliasVar (directly, via a registration helper like rtRegisterM, or into a
// struct field such as mp.cbStack that scannerShort reads from aliasVar).
func (p *gcRootsASTProgram) verifyAliasRegistration(backingVar, aliasVar, scannerShort string) bool {
	exprTakesAddrOf := func(e ast.Expr, wantVar string) bool {
		found := false
		ast.Inspect(e, func(n ast.Node) bool {
			if found {
				return false
			}
			ue, ok := n.(*ast.UnaryExpr)
			if !ok || ue.Op != token.AND {
				return true
			}
			cur := ue.X
			for {
				switch x := cur.(type) {
				case *ast.ParenExpr:
					cur = x.X
				case *ast.IndexExpr:
					cur = x.X
				case *ast.SelectorExpr:
					cur = x.X
				case *ast.Ident:
					if x.Name == wantVar {
						found = true
					}
					return false
				default:
					return false
				}
			}
		})
		return found
	}

	helperStoresIntoAlias := make(map[string]uint64)
	for name, fn := range p.funcs {
		p.walkFuncTaint(fn, func(call *ast.CallExpr, env *taintEnv) {
			callee := callFuncIdent(call.Fun)
			if isRuntimeAtomicWriteHelper(callee) && len(call.Args) >= 2 && extractAddrIdent(call.Args[0]) == aliasVar {
				for _, a := range call.Args[1:] {
					helperStoresIntoAlias[name] |= p.evalTaint(a, env).params
				}
			}
		}, nil, nil)
		paramIdx := make(map[string]int, len(fn.params))
		for i, pn := range fn.params {
			if pn != "" && pn != "_" && i < 64 {
				paramIdx[pn] = i
			}
		}
		ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
				if lid, ok := as.Lhs[i].(*ast.Ident); ok && lid.Name == aliasVar {
					ast.Inspect(as.Rhs[i], func(sub ast.Node) bool {
						if id, ok := sub.(*ast.Ident); ok {
							if idx, isP := paramIdx[id.Name]; isP {
								helperStoresIntoAlias[name] |= uint64(1) << uint(idx)
							}
						}
						return true
					})
				}
			}
			return true
		})
	}

	assignedFields := make(map[string]bool)
	for _, fn := range p.funcs {
		foundDirect := false
		ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
			if foundDirect {
				return false
			}
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i := 0; i < len(x.Lhs) && i < len(x.Rhs); i++ {
					if !exprTakesAddrOf(x.Rhs[i], backingVar) {
						continue
					}
					if lid, ok := x.Lhs[i].(*ast.Ident); ok && lid.Name == aliasVar {
						foundDirect = true
						return false
					}
					if sel, ok := x.Lhs[i].(*ast.SelectorExpr); ok {
						assignedFields[sel.Sel.Name] = true
					}
				}
			case *ast.CallExpr:
				callee := callFuncIdent(x.Fun)
				mask := helperStoresIntoAlias[callee]
				for i, a := range x.Args {
					if i < 64 && (mask&(uint64(1)<<uint(i))) != 0 && exprTakesAddrOf(a, backingVar) {
						foundDirect = true
						return false
					}
				}
			}
			return true
		})
		if foundDirect {
			return true
		}
	}

	if len(assignedFields) > 0 {
		if fn := p.funcs[scannerShort]; fn != nil {
			matchedField := false
			p.walkFuncTaint(fn, nil, nil, func(e ast.Expr, env *taintEnv) {
				if matchedField {
					return
				}
				sel, ok := e.(*ast.SelectorExpr)
				if !ok || !assignedFields[sel.Sel.Name] {
					return
				}
				if p.evalTaint(sel.X, env).globals[aliasVar] {
					matchedField = true
				}
			})
			if matchedField {
				return true
			}
		}
	}
	return false
}

// verifyExplicitScannerEntry checks reachability from runtime.gcScanAllRoots
// and actual shade-action dataflow for one ExplicitScanner registry entry.
func (p *gcRootsASTProgram) verifyExplicitScannerEntry(globalSym string, entry lower.RuntimeGCRootEntry) error {
	if entry.Class != lower.RuntimeGCRootExplicitScanner {
		return nil
	}
	scannerShort := strings.TrimPrefix(entry.ScannerSym, "runtime.")
	if p.funcs[scannerShort] == nil {
		return fmt.Errorf("%s: ScannerSym %s not defined in resolved runtime AST", globalSym, entry.ScannerSym)
	}
	reachable := p.reachableFrom("gcScanAllRoots")
	if !reachable[scannerShort] {
		return fmt.Errorf("%s: ScannerSym %s is NOT reachable from runtime.gcScanAllRoots", globalSym, entry.ScannerSym)
	}
	varName := p.symToVarName[globalSym]
	if varName == "" {
		varName = strings.TrimPrefix(globalSym, "runtime.")
	}
	if entry.AliasOf == "" {
		whole, fields, err := p.scannerShadesGlobal(scannerShort, varName)
		if err != nil {
			return fmt.Errorf("%s: %w", globalSym, err)
		}
		if !whole && len(fields) == 0 {
			return fmt.Errorf("%s: scanner %s does not pass any pointer derived from %s into gcShade or an audited shade helper",
				globalSym, entry.ScannerSym, varName)
		}
		if !whole {
			for _, req := range p.structGoHeapPtrFields(varName) {
				if fields[req] {
					continue
				}
				covered := false
				for sf := range fields {
					if strings.HasPrefix(req, sf+".") || strings.HasPrefix(sf, req+".") {
						covered = true
						break
					}
				}
				if !covered {
					return fmt.Errorf("%s: scanner %s failed to shade struct pointer field %s.%s (shaded fields=%v)",
						globalSym, entry.ScannerSym, varName, req, fields)
				}
			}
		}
		return nil
	}
	aliasVar := p.symToVarName[entry.AliasOf]
	if aliasVar == "" {
		aliasVar = strings.TrimPrefix(entry.AliasOf, "runtime.")
	}
	whole, fields, err := p.scannerShadesGlobal(scannerShort, aliasVar)
	if err != nil {
		return fmt.Errorf("%s (alias of %s): %w", globalSym, entry.AliasOf, err)
	}
	if !whole && len(fields) == 0 {
		return fmt.Errorf("%s (alias of %s): scanner %s does not shade alias %s",
			globalSym, entry.AliasOf, entry.ScannerSym, aliasVar)
	}
	if !p.verifyAliasRegistration(varName, aliasVar, scannerShort) {
		return fmt.Errorf("%s (alias of %s): could not verify registration of &%s into %s in runtime AST",
			globalSym, entry.AliasOf, varName, aliasVar)
	}
	return nil
}
