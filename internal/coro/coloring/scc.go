package coloring

import "github.com/xgo-dev/llgo/internal/callgraph"

// visitSCCs uses Tarjan's postorder over caller → callee edges. Popping B's
// group before visiting A → B's caller lets A use B's finished colors.
func visitSCCs(g *callgraph.Graph, visit func([]*callgraph.Node)) {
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
			members := stack[start:]
			for _, member := range members {
				index[member] = -1
			}
			visit(members)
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
