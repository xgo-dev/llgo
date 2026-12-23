package packages

import "fmt"

// Prune returns the closure of all original roots after Stage 1.5 rewrites.
// Each replacement is either a complete replacement for an entry node or a
// newly resolved dependency (including generated helpers). IDs distinguish
// test variants. Imports are resolved IDs, including side-effect imports.
// The caller must establish that any removed initializer has no observable
// effects. Nodes and source overlays are shared read-only with the result.
func (g *Graph) Prune(replacements ...*GraphNode) (*Graph, error) {
	if g == nil {
		return nil, fmt.Errorf("packages: nil graph")
	}
	roots := make(map[string]bool, len(g.Roots))
	for i, root := range g.Roots {
		if root == nil || root.ID == "" {
			return nil, fmt.Errorf("packages: missing ID for root %d", i)
		}
		roots[root.ID] = true
	}
	edits := make(map[string]*GraphNode, len(replacements))
	for _, n := range replacements {
		if n == nil || n.ID == "" {
			return nil, fmt.Errorf("packages: missing replacement ID")
		}
		if edits[n.ID] != nil || (g.Nodes[n.ID] != nil && !roots[n.ID]) {
			return nil, fmt.Errorf("packages: conflicting replacement for %q", n.ID)
		}
		edits[n.ID] = n
	}
	out := &Graph{Nodes: make(map[string]*GraphNode)}
	active := make(map[string]bool)
	var visit func(string) error
	visit = func(id string) error {
		if active[id] {
			return fmt.Errorf("packages: import cycle at %q", id)
		}
		if out.Nodes[id] != nil {
			return nil
		}
		n := edits[id]
		if n == nil {
			n = g.Nodes[id]
		}
		if n == nil || n.ID != id {
			return fmt.Errorf("packages: unresolved dependency %q", id)
		}
		active[id] = true
		for _, dep := range n.Imports {
			if err := visit(dep); err != nil {
				return err
			}
		}
		delete(active, id)
		out.Nodes[id] = n
		return nil
	}
	for _, root := range g.Roots {
		if err := visit(root.ID); err != nil {
			return nil, err
		}
		out.Roots = append(out.Roots, out.Nodes[root.ID])
	}
	return out, nil
}
