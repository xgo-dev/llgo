package ipa

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

type reachParent struct {
	parent string
	edge   string
}

type reachProvenance struct {
	nodes map[string]reachParent
	queue []string
	head  int
}

func newReachProvenance(capHint int) *reachProvenance {
	return &reachProvenance{
		nodes: make(map[string]reachParent, capHint),
		queue: make([]string, 0, capHint),
	}
}

func (r *reachProvenance) visit(node, parent, edge string) {
	if node == "" {
		return
	}
	if _, seen := r.nodes[node]; seen {
		return
	}
	r.nodes[node] = reachParent{parent: parent, edge: edge}
	r.queue = append(r.queue, node)
}

func (r *reachProvenance) chain(target string) []string {
	if r == nil || target == "" {
		return nil
	}
	if _, ok := r.nodes[target]; !ok {
		return nil
	}
	type step struct {
		node string
		edge string
	}
	var rev []step
	seen := make(map[string]bool, 8)
	cur := target
	for len(rev) < 32 && cur != "" && !seen[cur] {
		seen[cur] = true
		p, ok := r.nodes[cur]
		if !ok {
			break
		}
		rev = append(rev, step{node: cur, edge: p.edge})
		cur = p.parent
	}
	slices.Reverse(rev)
	out := make([]string, 0, len(rev))
	for i, st := range rev {
		// Collapse redundant "sym:X -> fn:X" transitions into the fn hop.
		if strings.HasPrefix(st.node, "sym:") && i+1 < len(rev) && rev[i+1].node == "fn:"+st.node[4:] {
			rev[i+1].edge = st.edge
			continue
		}
		label := formatReachNode(st.node)
		if st.edge != "" {
			label += " [" + st.edge + "]"
		}
		out = append(out, label)
	}
	return out
}

func formatReachNode(node string) string {
	switch {
	case strings.HasPrefix(node, "fn:"):
		return node[3:]
	case strings.HasPrefix(node, "pkg:"):
		return node[4:]
	case strings.HasPrefix(node, "sym:"):
		return node[4:]
	case strings.HasPrefix(node, "root:"):
		return node[5:]
	default:
		return node
	}
}

func (a *analyzeState) buildReachAndCapsDiag() (*reachProvenance, CapsDiag) {
	caps := a.collectCapsDiag()
	rp := newReachProvenance(len(a.funcReachable) + len(a.pkgReachable) + len(a.slotCalled) + 16)

	drain := func() {
		for rp.head < len(rp.queue) {
			cur := rp.queue[rp.head]
			rp.head++
			switch {
			case strings.HasPrefix(cur, "fn:"):
				a.expandReachFunc(rp, cur, cur[3:])
			case strings.HasPrefix(cur, "slot:"):
				a.expandReachSlot(rp, cur, cur[5:])
			case strings.HasPrefix(cur, "sym:"):
				a.expandReachSym(rp, cur, cur[4:])
			case strings.HasPrefix(cur, "pkg:"):
				a.expandReachPkg(rp, cur, cur[4:])
			case strings.HasPrefix(cur, "method:"):
				a.expandReachMethod(rp, cur, cur[7:])
			}
		}
	}

	// Pass 1: seed entry roots and traverse the direct program call/import/iface graph.
	missingEntry := a.forEachEntryRoot(
		func(pkgPath string) {
			if a.pkgReachable[pkgPath] {
				rp.visit("pkg:"+pkgPath, "", "entry")
			}
		},
		func(sym string) {
			if a.funcReachable[sym] {
				rp.visit("fn:"+sym, "", "entry")
			}
		},
	)
	if missingEntry {
		for _, pkgPath := range a.sortedPkgPaths {
			if a.pkgReachable[pkgPath] {
				rp.visit("pkg:"+pkgPath, "", "entry-fallback")
			}
			s := a.pkgByPath[pkgPath]
			for i := range s.Funcs {
				if sym := s.Funcs[i].Sym; sym != "" && a.funcReachable[sym] {
					rp.visit("fn:"+sym, "pkg:"+pkgPath, "entry-fallback")
				}
			}
		}
	}
	drain()

	// Pass 2: reflect / dynamic interface method-table retention.
	if a.pf.caps.NeedsAllMethodTables() {
		trigParent := ""
		trigEdge := "reflect-method-table"
		switch {
		case len(caps.ReflectTriggers) > 0:
			trigParent = capsTriggerNode(caps.ReflectTriggers[0])
		case len(caps.DynamicIfaceTriggers) > 0:
			trigParent = capsTriggerNode(caps.DynamicIfaceTriggers[0])
			trigEdge = "dynamic-iface-method-table"
		case a.pf.caps.PluginHostOpenWorld:
			trigParent = "root:open-world"
			rp.visit(trigParent, "", "plugin-host")
		}
		for _, pkgPath := range a.sortedPkgPaths {
			if !a.pkgReachable[pkgPath] {
				continue
			}
			s := a.pkgByPath[pkgPath]
			for i := range s.Funcs {
				fs := &s.Funcs[i]
				if fs.Sym != "" && a.funcReachable[fs.Sym] && !fs.IsDecl && !fs.NoInterface && isMethodFuncSym(fs.Sym) {
					rp.visit("fn:"+fs.Sym, trigParent, trigEdge)
				}
			}
		}
		drain()
	}

	// Pass 3: demand-seeded compiler/runtime hooks.
	if a.diag != nil && len(a.diag.runtimeSeeds) > 0 {
		tags := make([]string, 0, len(a.diag.runtimeSeeds))
		for tag := range a.diag.runtimeSeeds {
			tags = append(tags, tag)
		}
		slices.Sort(tags)
		for _, tag := range tags {
			syms := a.diag.runtimeSeeds[tag]
			slices.Sort(syms)
			for _, sym := range syms {
				if a.funcReachable[sym] {
					rp.visit("fn:"+sym, "", "runtime-hook:"+tag)
				}
			}
		}
		drain()
	}

	// Pass 4: implicit runtime package and retain-all / shared-stdlib packages.
	if a.pkgReachable["runtime"] {
		rp.visit("pkg:runtime", "", "runtime")
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		rp.visit("pkg:"+pkgPath, "", "retained-pkg")
		s := a.pkgByPath[pkgPath]
		reason := "retained"
		switch {
		case a.effectiveSharedStd[pkgPath]:
			reason = "shared-stdlib"
		case a.pkgSeedAll[pkgPath]:
			reason = "seed-all-pkg"
		case pkgPath == "runtime" && a.retainAllRuntime():
			reason = "runtime-all"
		}
		for i := range s.Funcs {
			if sym := s.Funcs[i].Sym; sym != "" && a.funcReachable[sym] {
				rp.visit("fn:"+sym, "pkg:"+pkgPath, reason)
			}
		}
	}
	drain()

	return rp, caps
}

func capsTriggerNode(trigger string) string {
	if strings.HasPrefix(trigger, "pkg:") {
		return trigger
	}
	return "fn:" + trigger
}

func (a *analyzeState) expandReachFunc(rp *reachProvenance, cur, sym string) {
	rec, ok := a.funcBySym[sym]
	if !ok {
		return
	}
	if a.pkgReachable[rec.pkgPath] {
		rp.visit("pkg:"+rec.pkgPath, cur, "defined-in")
	}
	fs := rec.fs
	for _, callee := range fs.DirectCalls {
		if a.isPrunedPureInitCall(rec.pkgPath, sym, callee) {
			continue
		}
		a.visitReachSym(rp, cur, rec.pkgPath, callee, "calls")
	}
	for _, ref := range fs.DataRefs {
		a.visitReachSym(rp, cur, rec.pkgPath, ref, "refs")
	}
	for _, sl := range fs.IfaceCallSlots {
		if a.slotCalled[sl] {
			rp.visit("slot:"+sl, cur, "iface-call")
		}
	}
	for _, pic := range fs.ParamIfaceCalls {
		if a.slotCalled[pic.SlotKey] {
			rp.visit("slot:"+pic.SlotKey, cur, "iface-call")
		}
	}
	for _, gic := range fs.GlobalIfaceCalls {
		if a.slotCalled[gic.SlotKey] {
			rp.visit("slot:"+gic.SlotKey, cur, "iface-call")
		}
	}
	for _, fc := range fs.FactoryClosureCalls {
		a.visitReachSym(rp, cur, rec.pkgPath, fc.FactoryEdge.Callee, "factory")
		for _, sa := range fc.FactoryEdge.StaticArgs {
			a.visitReachSym(rp, cur, rec.pkgPath, sa.TargetSym, "callback-arg")
		}
		for _, sa := range fc.CallArgs.StaticArgs {
			a.visitReachSym(rp, cur, rec.pkgPath, sa.TargetSym, "callback-arg")
		}
	}
	for _, mk := range fs.IfaceMethodNames {
		if a.liveMethodNames[mk] {
			rp.visit("method:"+mk, cur, "iface-method")
		}
	}
}

func (a *analyzeState) visitReachSym(rp *reachProvenance, cur, pkgPath, sym, edge string) {
	if sym == "" {
		return
	}
	if _, ok := a.funcBySym[sym]; ok {
		if a.funcReachable[sym] {
			rp.visit("fn:"+sym, cur, edge)
		}
		return
	}
	if a.symReachable[sym] {
		rp.visit("sym:"+sym, cur, edge)
		return
	}
	// Resolve package-local fallback matching markSymReachableFrom.
	if pkgPath != "" && !strings.Contains(sym, ".") {
		qual := pkgPath + "." + sym
		if _, ok := a.funcBySym[qual]; ok && a.funcReachable[qual] {
			rp.visit("fn:"+qual, cur, edge)
		} else if a.symReachable[qual] {
			rp.visit("sym:"+qual, cur, edge)
		}
	}
}

func (a *analyzeState) expandReachSlot(rp *reachProvenance, cur, sl string) {
	for _, m := range a.sortedSlotTargets[sl] {
		if a.funcReachable[m] {
			rp.visit("fn:"+m, cur, "iface-impl")
		} else if a.symReachable[m] {
			rp.visit("sym:"+m, cur, "iface-impl")
		}
	}
	if dset := a.slotDelegations[sl]; len(dset) > 0 {
		delegs := make([]string, 0, len(dset))
		for emb := range dset {
			delegs = append(delegs, emb)
		}
		slices.Sort(delegs)
		for _, emb := range delegs {
			if a.slotCalled[emb] {
				rp.visit("slot:"+emb, cur, "iface-deleg")
			}
		}
	}
}

func (a *analyzeState) expandReachSym(rp *reachProvenance, cur, sym string) {
	if _, ok := a.funcBySym[sym]; ok && a.funcReachable[sym] {
		rp.visit("fn:"+sym, cur, "sym")
	}
	for _, st := range a.defToInitStmt[sym] {
		if live := a.initStmtLive[st.pkgPath]; st.idx >= 0 && st.idx < len(live) && live[st.idx] {
			if a.pkgReachable[st.pkgPath] {
				rp.visit("pkg:"+st.pkgPath, cur, "defined-by-init")
			}
			if s := a.pkgByPath[st.pkgPath]; s != nil && s.Reach != nil && st.idx < len(s.Reach.InitStmts) {
				for _, ref := range s.Reach.InitStmts[st.idx].Refs {
					a.visitReachSym(rp, cur, st.pkgPath, ref, "init-ref")
				}
			}
		}
	}
	for _, ownerPkg := range a.symRefsPkg[sym] {
		if a.pkgReachable[ownerPkg] {
			rp.visit("pkg:"+ownerPkg, cur, "global-owner")
		}
		if s := a.pkgByPath[ownerPkg]; s != nil && s.Reach != nil {
			for _, ref := range s.Reach.SymbolRefs[sym] {
				a.visitReachSym(rp, cur, ownerPkg, ref, "global-ref")
			}
		}
	}
	if dot := strings.LastIndexByte(sym, '.'); dot > 0 && !strings.HasPrefix(sym, "(") {
		if ownerPkg := sym[:dot]; a.pkgReachable[ownerPkg] {
			rp.visit("pkg:"+ownerPkg, cur, "global-owner")
		}
	}
}

func (a *analyzeState) expandReachPkg(rp *reachProvenance, cur, pkgPath string) {
	s := a.pkgByPath[pkgPath]
	if s == nil {
		return
	}
	if a.pkgInitReachable[pkgPath] {
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.Sym != "" && a.funcReachable[fs.Sym] && isInitFuncSym(pkgPath, fs.Sym) {
				rp.visit("fn:"+fs.Sym, cur, "pkg-init")
			}
		}
	}
	if r := s.Reach; r != nil {
		for _, imp := range r.Imports {
			if imp != "" && imp != pkgPath && a.pkgReachable[imp] {
				rp.visit("pkg:"+imp, cur, "imports")
			}
		}
		for _, asmSym := range r.AsmRefs {
			a.visitReachSym(rp, cur, pkgPath, asmSym, "asm-ref")
		}
		live := a.initStmtLive[pkgPath]
		for idx, stmt := range r.InitStmts {
			if idx < len(live) && live[idx] {
				for _, ref := range stmt.Refs {
					a.visitReachSym(rp, cur, pkgPath, ref, "init-stmt")
				}
			}
		}
	}
}

func (a *analyzeState) expandReachMethod(rp *reachProvenance, cur, mk string) {
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		for _, sym := range a.pkgMethodsByKey[pkgPath][mk] {
			if a.funcReachable[sym] {
				rp.visit("fn:"+sym, cur, "live-method")
			}
		}
	}
	if mset := a.liveBoxedByMethodKey[mk]; len(mset) > 0 {
		syms := make([]string, 0, len(mset))
		for sym := range mset {
			syms = append(syms, sym)
		}
		slices.Sort(syms)
		for _, sym := range syms {
			if a.funcReachable[sym] {
				rp.visit("fn:"+sym, cur, "live-method")
			}
		}
	}
}

func (a *analyzeState) collectCapsDiag() CapsDiag {
	cd := CapsDiag{
		ProgramCaps:              a.pf.caps,
		NeedsAllMethodTables:     a.pf.caps.NeedsAllMethodTables(),
		MethodMetadataObservable: a.pf.caps.MethodMetadataObservable(),
		ClosedTypeDomain:         a.pf.closedTypeDomain,
		LoopPreemptActive:        a.pf.loopPreemptActive,
		HasCCallback:             a.pf.hasCCallback,
		VisibleTypeCount:         len(a.pf.visibleTypes),
		LiveMethodNameCount:      len(a.pf.liveMethodNames),
	}
	addTrig := func(dst *[]string, label string) {
		if len(*dst) >= 8 || slices.Contains(*dst, label) {
			return
		}
		*dst = append(*dst, label)
	}
	recordUses := func(label string, u goir.ReachUses, hasBoundedMethods bool) {
		if u.UsesReflect {
			addTrig(&cd.ReflectTriggers, label)
		}
		if u.UsesMethodMetadata {
			addTrig(&cd.MethodMetadataTriggers, label)
		}
		if u.UsesDynamicIfaceMethod || (u.UsesDynamicIfaceAssert && !hasBoundedMethods) {
			addTrig(&cd.DynamicIfaceTriggers, label)
		}
		if u.UsesTypeLinks || u.UsesStructOf || u.UsesDirectTypeLinks {
			addTrig(&cd.TypeLinksTriggers, label)
		}
		if u.RuntimeInit&goir.UsesGoSpawn != 0 {
			addTrig(&cd.GoSpawnTriggers, label)
		}
		if u.RuntimeInit&goir.UsesConcurrency != 0 {
			addTrig(&cd.ConcurrencyTriggers, label)
		}
	}

	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		if s.Reach != nil {
			recordUses("pkg:"+pkgPath, s.Reach.ReachUses, false)
			live := a.initStmtLive[pkgPath]
			for idx, stmt := range s.Reach.InitStmts {
				if idx < len(live) && live[idx] {
					recordUses("pkg:"+pkgPath, stmt.ReachUses, false)
				}
			}
		}
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.Sym != "" && a.funcReachable[fs.Sym] {
				recordUses(fs.Sym, fs.ReachUses, len(fs.IfaceMethodNames) > 0)
			}
		}
	}
	return cd
}
