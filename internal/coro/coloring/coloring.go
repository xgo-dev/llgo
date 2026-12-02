// Package coloring classifies functions by the callees in their call graph.
package coloring

import (
	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llgo/internal/env"
)

// Color records which kinds of callees are present. A plain call and a park
// contribute both bits whether they are sequential or on separate branches.
type Color uint8

const (
	Unknown     Color = 0b00
	Uncolored   Color = 0b01
	Colored     Color = 0b10
	HalfColored Color = Uncolored | Colored
)

// Analyze visits callees before callers and solves each recursive group to a
// fixed point before propagating its colors to callers.
func Analyze(g *callgraph.Graph) map[*callgraph.Node]Color {
	colors := make(map[*callgraph.Node]Color, len(g.Nodes))
	visitSCCs(g, func(nodes []*callgraph.Node) {
		for {
			changed := false
			for _, n := range nodes {
				next := functionColor(n, colors)
				if next != colors[n] {
					changed = true
				}
				colors[n] = next
			}
			if !changed {
				// A → B → A with no colored or opaque callee is ordinary.
				// Adding this bit before convergence would turn a group
				// that only reaches park into HalfColored.
				for _, n := range nodes {
					if colors[n] == Unknown && !n.Func.IsDeclaration() {
						colors[n] = Uncolored
					}
				}
				return
			}
		}
	})
	return colors
}

const runtimePrefix = env.LLGoRuntimePkg + "/internal/runtime."

func functionColor(n *callgraph.Node, colors map[*callgraph.Node]Color) Color {
	fn := n.Func
	switch fn.Name() {
	case "llgo.park", "llgo.await", runtimePrefix + "gopark", runtimePrefix + "Panic",
		runtimePrefix + "PanicIndex", runtimePrefix + "PanicIndexU",
		runtimePrefix + "PanicExtendIndex", runtimePrefix + "PanicExtendIndexU":
		return Colored
	case "llgo.ready":
		return Uncolored
	}
	if fn.IsDeclaration() {
		return Unknown
	}

	if len(n.Unresolved) != 0 {
		return HalfColored
	}
	var result Color
	for _, e := range n.Out {
		c := colors[e.Callee]
		// An opaque target may do either. A recursive definition at bottom
		// gains bits only from evidence found in this SCC.
		if c == Unknown && e.Callee.Func.IsDeclaration() {
			return HalfColored
		}
		result |= c
	}
	return result
}
