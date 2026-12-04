package callgraph

import (
	"slices"

	"github.com/xgo-dev/llvm"
)

func (g *Graph) resolveIndirectCalls(functions []llvm.Value, sites map[llvm.Use]*Edge) {
	type merge struct {
		targets  [][]*Node
		followed map[*Node]bool
	}
	merges := make(map[llvm.Value]*merge)
	inputs := make(map[llvm.Use]Branch)
	parameters, unknown := g.parameterInputs(functions)
	roots := append(unknown, functions...)
	for _, fn := range functions {
		if fn.IsDeclaration() {
			continue
		}
		for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
			for v := bb.FirstInstruction(); !v.IsNil(); v = llvm.NextInstruction(v) {
				if v.Type().TypeKind() != llvm.PointerTypeKind {
					continue
				}
				first := 0
				switch v.InstructionOpcode() {
				case llvm.PHI:
				case llvm.Select:
					first = 1 // Operand zero is the condition.
				default:
					roots = append(roots, v)
					continue
				}
				n := v.OperandsCount() - first
				merges[v] = &merge{targets: make([][]*Node, n), followed: make(map[*Node]bool)}
				for i := range n {
					u := v.OperandUse(first + i)
					inputs[u] = Branch{Merge: v, Index: i}
				}
			}
		}
	}

	memory := findMemoryCopies(functions, inputs)
	type target struct {
		callee *Node
		merge  llvm.Value // Records the original phi/select even across relay(f).
	}
	type argument struct {
		param llvm.Value
		target
	}
	var current target
	var work []argument
	forwarded := make(map[argument]bool)
	reached := make(map[*Edge][]target)
	visit := func(u llvm.Use, follow *bool) bool {
		if branch, ok := inputs[u]; ok {
			m := merges[branch.Merge]
			targets := m.targets[branch.Index]
			if !slices.Contains(targets, current.callee) {
				m.targets[branch.Index] = append(targets, current.callee)
			}
			// Both inputs of select %cond, @f, @f keep their number.
			// Its downstream uses only need visiting once for @f.
			if !m.followed[current.callee] {
				m.followed[current.callee] = true
				*follow = true
			}
			return true
		}
		params, site := parameters[u], sites[u]
		if len(params) == 0 && site == nil {
			return true
		}
		t := current
		source := u.UsedValue()
		if origin, ok := memory.origin[source]; ok {
			source = origin
		}
		if merges[source] != nil {
			t.merge = source
		}
		for _, param := range params {
			arg := argument{param, t}
			if !forwarded[arg] {
				forwarded[arg] = true
				work = append(work, arg)
			}
		}
		if site != nil && !slices.Contains(reached[site], t) {
			reached[site] = append(reached[site], t)
		}
		return true
	}
	drain := func() {
		for len(work) != 0 {
			last := len(work) - 1
			arg := work[last]
			work = work[:last]
			current = arg.target
			checkForAllUses(arg.param, visit, memory.exactStoreCopies)
		}
	}
	for _, root := range roots {
		if origin, ok := memory.origin[root]; ok && !(origin.IsConstant() && g.Nodes[origin] == nil) {
			continue // A proven load inherits its source, e.g. load after store @f.
		}
		current = target{callee: g.Nodes[root]}
		checkForAllUses(root, visit, memory.exactStoreCopies)
	}
	drain()
	// LLVM gives ptr null no use list. An input still empty after propagation
	// (e.g. select %cond, @f, null) contributes an unknown target on its arm.
	current = target{}
	for u, branch := range inputs {
		if len(merges[branch.Merge].targets[branch.Index]) != 0 {
			continue
		}
		var follow bool
		visit(u, &follow)
		if follow {
			checkForAllUses(branch.Merge, visit, memory.exactStoreCopies)
		}
	}
	drain()

	callers := make(map[*Node]bool)
	for edge := range reached {
		callers[edge.Caller] = true
	}
	for caller := range callers {
		pending := caller.Unresolved
		caller.Unresolved = nil
		for _, site := range pending {
			targets := reached[site]
			if len(targets) == 0 {
				caller.Unresolved = append(caller.Unresolved, site)
				continue
			}
			for _, t := range targets {
				if t.merge.IsNil() {
					g.recordTarget(site, t.callee, Branch{})
					continue
				}
				for i, arm := range merges[t.merge].targets {
					if slices.Contains(arm, t.callee) {
						g.recordTarget(site, t.callee, Branch{Merge: t.merge, Index: i})
					}
				}
			}
		}
	}
}

func (g *Graph) recordTarget(site *Edge, callee *Node, branch Branch) {
	edge := &Edge{Caller: site.Caller, Site: site.Site, Callee: callee, Branch: branch}
	if callee == nil {
		edge.Caller.Unresolved = append(edge.Caller.Unresolved, edge)
		return
	}
	edge.Caller.Out = append(edge.Caller.Out, edge)
	callee.In = append(callee.In, edge)
}
