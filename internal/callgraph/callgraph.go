// Package callgraph builds a static call graph for LLVM modules in one program.
package callgraph

import (
	"slices"

	"github.com/xgo-dev/llvm"
)

// Graph records call sites as they existed when Build was called.
type Graph struct {
	Nodes map[llvm.Value]*Node // Declarations and definitions of the same linker symbol share a node.
}

// Node represents a function. Func is a definition when one is available.
// Each edge retains its original site, including in imported inline bodies.
type Node struct {
	Func       llvm.Value
	In, Out    []*Edge
	Unresolved []llvm.Value // Call sites whose target has not been resolved.
}

// Edge connects a call site in Caller to its known Callee.
type Edge struct {
	Caller *Node
	Site   llvm.Value
	Callee *Node
}

// AddEdge records a known target in both directions. For example, resolving
// call %fn to worker also removes the site from caller.Unresolved.
func (g *Graph) AddEdge(caller *Node, site llvm.Value, callee *Node) {
	if g.Nodes[site.CalledValue()] == nil {
		if i := slices.Index(caller.Unresolved, site); i >= 0 {
			caller.Unresolved = slices.Delete(caller.Unresolved, i, i+1)
		}
	}
	edge := &Edge{Caller: caller, Site: site, Callee: callee}
	caller.Out = append(caller.Out, edge)
	callee.In = append(callee.In, edge)
}

// Build indexes every function before scanning calls. For example, q's
// declaration of p.F resolves even when p is the last module in mods.
func Build(mods []llvm.Module) *Graph {
	g := &Graph{Nodes: make(map[llvm.Value]*Node)}
	symbols := make(map[string]*Node)
	var bodies []llvm.Value
	for _, mod := range mods {
		for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
			if g.Nodes[fn] != nil {
				continue
			}
			if !fn.IsDeclaration() {
				bodies = append(bodies, fn)
			}
			name, linkage := fn.Name(), fn.Linkage()
			if name == "" || linkage == llvm.PrivateLinkage || linkage == llvm.InternalLinkage {
				g.Nodes[fn] = &Node{Func: fn}
				continue
			}
			node := symbols[name]
			if node == nil {
				node = &Node{Func: fn}
				symbols[name] = node
			} else if !fn.IsDeclaration() && (node.Func.IsDeclaration() || node.Func.Linkage() == llvm.AvailableExternallyLinkage) {
				node.Func = fn
			}
			g.Nodes[fn] = node
		}
	}
	for _, fn := range bodies {
		caller := g.Nodes[fn]
		for block := fn.FirstBasicBlock(); !block.IsNil(); block = llvm.NextBasicBlock(block) {
			for site := block.FirstInstruction(); !site.IsNil(); site = llvm.NextInstruction(site) {
				switch site.InstructionOpcode() {
				case llvm.Call, llvm.Invoke, llvm.CallBr:
					callee := g.Nodes[site.CalledValue()]
					if callee == nil {
						caller.Unresolved = append(caller.Unresolved, site)
						continue
					}
					g.AddEdge(caller, site, callee)
				}
			}
		}
	}
	return g
}
