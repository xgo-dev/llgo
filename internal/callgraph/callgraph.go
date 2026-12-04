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
	Unresolved []*Edge // Alternatives whose callee is unknown.
}

// Branch identifies one input of a phi or select. A direct call has no Merge.
type Branch struct {
	Merge llvm.Value
	Index int
}

// An indirect call can have several edges at the same Site. For example,
// select %cond, @f, %arg has a known first edge and an unresolved second edge.
type Edge struct {
	Caller *Node
	Site   llvm.Value
	Callee *Node
	Branch Branch
}

// AddEdge records a known target. If the whole site's target is resolved later
// (e.g. a startup wrapper), its pending alternatives keep their branch numbers.
func (g *Graph) AddEdge(caller *Node, site llvm.Value, callee *Node) {
	if g.Nodes[site.CalledValue()] == nil {
		resolved := false
		caller.Unresolved = slices.DeleteFunc(caller.Unresolved, func(edge *Edge) bool {
			if edge.Site != site {
				return false
			}
			edge.Callee = callee
			caller.Out = append(caller.Out, edge)
			callee.In = append(callee.In, edge)
			resolved = true
			return true
		})
		if resolved {
			return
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
	var functions []llvm.Value
	for _, mod := range mods {
		for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
			if g.Nodes[fn] != nil {
				continue
			}
			functions = append(functions, fn)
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
	sites := make(map[llvm.Use]*Edge)
	for _, fn := range functions {
		if fn.IsDeclaration() {
			continue
		}
		caller := g.Nodes[fn]
		for block := fn.FirstBasicBlock(); !block.IsNil(); block = llvm.NextBasicBlock(block) {
			for site := block.FirstInstruction(); !site.IsNil(); site = llvm.NextInstruction(site) {
				switch site.InstructionOpcode() {
				case llvm.Call, llvm.Invoke, llvm.CallBr:
					code := site.CalledValue()
					if callee := g.Nodes[code]; callee != nil {
						g.AddEdge(caller, site, callee)
						continue
					}
					edge := &Edge{Caller: caller, Site: site}
					caller.Unresolved = append(caller.Unresolved, edge)
					if code.IsAInlineAsm().IsNil() {
						sites[site.OperandUse(site.OperandsCount()-1)] = edge
					}
				}
			}
		}
	}
	if len(sites) != 0 {
		g.resolveIndirectCalls(functions, sites)
	}
	return g
}
