package overlay_test

import (
	"fmt"
	"go/ast"
	"go/token"
	"sort"
	"strings"
)

type compilerQuiescenceReport struct {
	atomicWritten      map[string][]string
	unmanagedTyped     map[string][]string
	nonQuiescentWrites map[string][]string
	violations         []string
}

func (p *gcRootsASTProgram) inspectVarUnmanagedTypes(name string) []string {
	var directUnmanagedTarget func(e ast.Expr) string
	directUnmanagedTarget = func(e ast.Expr) string {
		for {
			switch x := e.(type) {
			case *ast.ParenExpr:
				e = x.X
			case *ast.StarExpr:
				e = x.X
			case *ast.ArrayType:
				e = x.Elt
			case *ast.Ident:
				if unmanagedRuntimeStructNames[x.Name] {
					return x.Name
				}
				return ""
			default:
				return ""
			}
		}
	}
	var inspect func(e ast.Expr, seen map[string]bool) []string
	inspect = func(e ast.Expr, seen map[string]bool) []string {
		if e == nil {
			return nil
		}
		switch x := e.(type) {
		case *ast.StarExpr:
			if um := directUnmanagedTarget(x.X); um != "" {
				return []string{um}
			}
		case *ast.ArrayType:
			return inspect(x.Elt, seen)
		case *ast.StructType:
			if x.Fields == nil {
				return nil
			}
			var out []string
			for _, fld := range x.Fields.List {
				out = append(out, inspect(fld.Type, seen)...)
			}
			return out
		case *ast.Ident:
			var out []string
			if unmanagedRuntimeStructNames[x.Name] {
				out = append(out, x.Name)
			}
			if seen[x.Name] {
				return out
			}
			seen[x.Name] = true
			for _, td := range p.typeDefs[x.Name] {
				out = append(out, inspect(td, seen)...)
			}
			return out
		case *ast.CompositeLit:
			return inspect(x.Type, seen)
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				if um := directUnmanagedTarget(x.X); um != "" {
					return []string{um}
				}
			}
		}
		return nil
	}

	umSet := make(map[string]bool)
	for _, d := range p.varsByName[name] {
		for _, u := range inspect(d.typeExpr, make(map[string]bool)) {
			umSet[u] = true
		}
	}
	var out []string
	for u := range umSet {
		out = append(out, u)
	}
	sort.Strings(out)
	return out
}

func (p *gcRootsASTProgram) nonQuiescentFuncs() map[string]bool {
	nq := make(map[string]bool)
	var queue []string
	for name, fn := range p.funcs {
		if fn.noRace || fn.writesNonGoCState || isNonQuiescentRootName(name) {
			nq[name] = true
			queue = append(queue, name)
		}
	}
	for head := 0; head < len(queue); head++ {
		fn := p.funcs[queue[head]]
		if fn == nil {
			continue
		}
		for callee := range fn.directCalls {
			if p.funcs[callee] != nil && !nq[callee] {
				nq[callee] = true
				queue = append(queue, callee)
			}
		}
	}
	return nq
}

func (p *gcRootsASTProgram) auditCompilerQuiescence(compilerSyms map[string]bool) *compilerQuiescenceReport {
	addrRetGlobals := make(map[string]map[string]bool)

	var storageRootGlobals func(e ast.Expr, addrAliases map[string]map[string]bool) map[string]bool
	storageRootGlobals = func(e ast.Expr, addrAliases map[string]map[string]bool) map[string]bool {
		switch x := e.(type) {
		case *ast.ParenExpr:
			return storageRootGlobals(x.X, addrAliases)
		case *ast.SelectorExpr:
			return storageRootGlobals(x.X, addrAliases)
		case *ast.IndexExpr:
			return storageRootGlobals(x.X, addrAliases)
		case *ast.StarExpr:
			return addrExprGlobals(x.X, addrAliases, storageRootGlobals, addrRetGlobals)
		case *ast.Ident:
			if al, ok := addrAliases[x.Name]; ok {
				return al
			}
			if _, ok := p.varsByName[x.Name]; ok {
				return map[string]bool{x.Name: true}
			}
		}
		return nil
	}

	collectAddrAliases := func(body *ast.BlockStmt) map[string]map[string]bool {
		addrAliases := make(map[string]map[string]bool)
		for range 3 {
			ast.Inspect(body, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for i := 0; i < len(as.Lhs) && i < len(as.Rhs); i++ {
					id, ok := as.Lhs[i].(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					gs := addrExprGlobals(as.Rhs[i], addrAliases, storageRootGlobals, addrRetGlobals)
					if len(gs) > 0 {
						if addrAliases[id.Name] == nil {
							addrAliases[id.Name] = make(map[string]bool)
						}
						for g := range gs {
							addrAliases[id.Name][g] = true
						}
					}
				}
				return true
			})
		}
		return addrAliases
	}

	// Precompute pointer-returning global accessor functions (e.g. rtTraceQueueSlot)
	// so writes like *rtTraceQueueSlot(0) = nil resolve to their backing global.
	for range 3 {
		changed := false
		for fnName, fn := range p.funcs {
			aliases := collectAddrAliases(fn.decl.Body)
			ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
				rs, ok := n.(*ast.ReturnStmt)
				if !ok {
					return true
				}
				for _, res := range rs.Results {
					for g := range addrExprGlobals(res, aliases, storageRootGlobals, addrRetGlobals) {
						if addrRetGlobals[fnName] == nil {
							addrRetGlobals[fnName] = make(map[string]bool)
						}
						if !addrRetGlobals[fnName][g] {
							addrRetGlobals[fnName][g] = true
							changed = true
						}
					}
				}
				return true
			})
		}
		if !changed {
			break
		}
	}

	atomicWrites := make(map[string]map[string]bool)
	nqWrites := make(map[string]map[string]bool)
	nonQuiescent := p.nonQuiescentFuncs()

	record := func(m map[string]map[string]bool, gname, detail string) {
		if m[gname] == nil {
			m[gname] = make(map[string]bool)
		}
		m[gname][detail] = true
	}

	for fnName, fn := range p.funcs {
		addrAliases := collectAddrAliases(fn.decl.Body)
		isNQ := nonQuiescent[fnName]
		ast.Inspect(fn.decl.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				if !isNQ {
					return true
				}
				for _, lhs := range x.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name == "_" {
						continue
					}
					// Only record plain writes targeting a global's own BSS storage
					// (not a local variable whose value happens to be a pointer).
					if id, ok := lhs.(*ast.Ident); ok {
						if _, isGlob := p.varsByName[id.Name]; isGlob {
							record(nqWrites, id.Name, fnName+" (plain assign)")
						}
						continue
					}
					for g := range storageRootGlobals(lhs, addrAliases) {
						record(nqWrites, g, fnName+" (plain assign)")
					}
				}
			case *ast.IncDecStmt:
				if !isNQ {
					return true
				}
				for g := range storageRootGlobals(x.X, addrAliases) {
					record(nqWrites, g, fnName+" (inc/dec)")
				}
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "lock", "lockWithM", "unlock", "unlockWithM":
						for g := range storageRootGlobals(sel.X, addrAliases) {
							record(atomicWrites, g, "rtMutex."+sel.Sel.Name)
						}
					}
					return true
				}
				if len(x.Args) == 0 {
					return true
				}
				callee := callFuncIdent(x.Fun)
				if isRuntimeAtomicWriteHelper(callee) {
					for g := range addrExprGlobals(x.Args[0], addrAliases, storageRootGlobals, addrRetGlobals) {
						record(atomicWrites, g, callee+" in "+fnName)
					}
				}
				if isNQ {
					switch callee {
					case "memmove", "memclrNoHeapPointers", "rtMemclrHasPointers",
						"gcWriteBarrier", "gcWriteBarrierRange", "rtGCWriteBarrier", "rtGCWriteBarrierRange":
						for g := range addrExprGlobals(x.Args[0], addrAliases, storageRootGlobals, addrRetGlobals) {
							record(nqWrites, g, fnName+" via "+callee)
						}
					}
				}
			}
			return true
		})
	}

	rep := &compilerQuiescenceReport{
		atomicWritten:      make(map[string][]string),
		unmanagedTyped:     make(map[string][]string),
		nonQuiescentWrites: make(map[string][]string),
	}

	syms := make([]string, 0, len(compilerSyms))
	for sym := range compilerSyms {
		syms = append(syms, sym)
	}
	sort.Strings(syms)

	for _, sym := range syms {
		decls := p.varsBySym[sym]
		if len(decls) == 0 {
			continue
		}
		varName := decls[0].name
		var aw []string
		for op := range atomicWrites[varName] {
			aw = append(aw, op)
		}
		sort.Strings(aw)
		if len(aw) > 0 {
			rep.atomicWritten[sym] = aw
		}
		um := p.inspectVarUnmanagedTypes(varName)
		if len(um) > 0 {
			rep.unmanagedTyped[sym] = um
		}
		var nqw []string
		for op := range nqWrites[varName] {
			nqw = append(nqw, op)
		}
		sort.Strings(nqw)
		if len(nqw) > 0 {
			rep.nonQuiescentWrites[sym] = nqw
		}
		var reasons []string
		if len(aw) > 0 {
			reasons = append(reasons, fmt.Sprintf("atomic writes %v", aw))
		}
		if len(um) > 0 {
			reasons = append(reasons, fmt.Sprintf("unmanaged runtime type(s) %v", um))
		}
		if len(nqw) > 0 {
			reasons = append(reasons, fmt.Sprintf("non-quiescent/idle/signal writes %v", nqw))
		}
		if len(reasons) > 0 {
			rep.violations = append(rep.violations, fmt.Sprintf(
				"%s (%s:%d) is classified RuntimeGCRootCompiler despite %s; move to RuntimeGCRootExplicitScanner or RuntimeGCRootUnmanaged",
				sym, decls[0].file, decls[0].line, strings.Join(reasons, " + "),
			))
		}
	}
	return rep
}

func addrExprGlobals(
	e ast.Expr,
	addrAliases map[string]map[string]bool,
	storageRootGlobals func(ast.Expr, map[string]map[string]bool) map[string]bool,
	addrRetGlobals map[string]map[string]bool,
) map[string]bool {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return addrExprGlobals(x.X, addrAliases, storageRootGlobals, addrRetGlobals)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			return storageRootGlobals(x.X, addrAliases)
		}
	case *ast.CallExpr:
		if len(x.Args) == 1 && isPointerConversionCall(x) {
			return addrExprGlobals(x.Args[0], addrAliases, storageRootGlobals, addrRetGlobals)
		}
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok && len(x.Args) >= 1 {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "unsafe" && sel.Sel.Name == "Add" {
				return addrExprGlobals(x.Args[0], addrAliases, storageRootGlobals, addrRetGlobals)
			}
		}
		if callee := callFuncIdent(x.Fun); len(addrRetGlobals[callee]) > 0 {
			return addrRetGlobals[callee]
		}
	case *ast.Ident:
		if al, ok := addrAliases[x.Name]; ok {
			return al
		}
	}
	return nil
}
