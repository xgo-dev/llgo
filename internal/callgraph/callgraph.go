// Package callgraph builds a static call graph for an LLVM module.
package callgraph

import "github.com/xgo-dev/llvm"

// Graph records call sites in a module as it existed when Build was called.
type Graph struct {
	Nodes map[llvm.Value]*Node // Includes declarations referenced by calls from other functions.
}

// Node represents one function. Two calls to the same function have distinct edges.
type Node struct {
	Func       llvm.Value
	In, Out    []*Edge
	Unresolved []llvm.Value // Call sites whose callee operand is not an LLVM function.
}

// Edge connects a call site in Caller to its statically named Callee.
type Edge struct {
	Caller *Node
	Site   llvm.Value
	Callee *Node
}

// Build indexes every function before linking sites so forward calls and recursion share nodes.
func Build(mod llvm.Module) *Graph {
	g := &Graph{Nodes: make(map[llvm.Value]*Node)}
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		g.Nodes[fn] = &Node{Func: fn}
	}
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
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
					edge := &Edge{Caller: caller, Site: site, Callee: callee}
					caller.Out = append(caller.Out, edge)
					callee.In = append(callee.In, edge)
				}
			}
		}
	}
	return g
}
