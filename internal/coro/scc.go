package coro

import "github.com/xgo-dev/llgo/internal/callgraph"

// visitSCCs visits each node once as its component is popped.
// A -> B <-> C: visit B and C in stack order before their caller A.
func visitSCCs(g *callgraph.Graph, visit func(*callgraph.Node)) {
	// Positive indices identify active nodes, zero is unseen, and -1 is done.
	index := make(map[*callgraph.Node]int, len(g.Nodes))
	var stack []*callgraph.Node
	var walk func(*callgraph.Node) int
	walk = func(n *callgraph.Node) int {
		id := len(index) + 1
		index[n] = id
		start := len(stack)
		stack = append(stack, n)
		low := id
		for _, edge := range n.Out {
			next := edge.Callee
			switch i := index[next]; {
			case i == 0:
				low = min(low, walk(next))
			case i > 0:
				low = min(low, i)
			}
		}
		if low == id {
			for _, member := range stack[start:] {
				index[member] = -1
				visit(member)
			}
			stack = stack[:start]
		}
		return low
	}
	for _, n := range g.Nodes {
		if index[n] == 0 {
			walk(n)
		}
	}
}
