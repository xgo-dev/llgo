package packages_test

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/packages"
)

func TestTopologicalOrderUsesLexicalReadySet(t *testing.T) {
	tracker := &packages.GraphNode{ID: "example.com/initorder/tracker", PkgPath: "example.com/initorder/tracker"}
	z := &packages.GraphNode{ID: "example.com/initorder/z", PkgPath: "example.com/initorder/z", Imports: []string{tracker.ID}}
	a := &packages.GraphNode{ID: "example.com/initorder/a", PkgPath: "example.com/initorder/a", Imports: []string{tracker.ID, z.ID}}
	b := &packages.GraphNode{ID: "example.com/initorder/b", PkgPath: "example.com/initorder/b", Imports: []string{tracker.ID}}
	root := &packages.GraphNode{ID: "example.com/initorder/main", PkgPath: "example.com/initorder/main", Imports: []string{a.ID, b.ID, tracker.ID}}

	g := &packages.Graph{
		Roots: []*packages.GraphNode{root},
		Nodes: map[string]*packages.GraphNode{
			tracker.ID: tracker,
			z.ID:       z,
			a.ID:       a,
			b.ID:       b,
			root.ID:    root,
		},
	}

	got := make([]string, 0, len(g.Nodes))
	for _, n := range g.TopologicalOrder() {
		got = append(got, n.PkgPath)
	}
	want := []string{
		"example.com/initorder/tracker",
		"example.com/initorder/b",
		"example.com/initorder/z",
		"example.com/initorder/a",
		"example.com/initorder/main",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("TopologicalOrder = %v, want %v", got, want)
	}
}
