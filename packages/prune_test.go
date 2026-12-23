package packages

import "testing"

func TestPruneInvalidRoots(t *testing.T) {
	for _, g := range []*Graph{nil, {Roots: []*GraphNode{nil}}, {Roots: []*GraphNode{{}}}} {
		if out, err := g.Prune(); err == nil || out != nil {
			t.Errorf("Prune(%v) = (%v, %v), want an error and no graph", g, out, err)
		}
	}
}

func TestPruneEntryClosure(t *testing.T) {
	app := &GraphNode{ID: "app", Imports: []string{"fmt", "side"}}
	test := &GraphNode{ID: "app.test", Imports: []string{"side"}}
	side := &GraphNode{ID: "side"}
	g := &Graph{Roots: []*GraphNode{app, test}, Nodes: map[string]*GraphNode{
		"app": app, "app.test": test, "fmt": {ID: "fmt"}, "side": side,
	}}
	entry := *app
	entry.Imports = []string{"helper", "side"}
	entry.GoFiles = []string{"entry.go"}
	entry.SourceOverlay = map[string][]byte{"entry.go": []byte("package main")}
	out, err := g.Prune(&entry, &GraphNode{ID: "helper"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Node("fmt") != nil || out.Node("side") != side || out.Roots[0] != out.Node("app") || out.Roots[1] != test || string(out.Node("app").SourceOverlay["entry.go"]) != "package main" || g.Node("app").Imports[0] != "fmt" {
		t.Fatal("unexpected rewritten closure or source snapshot")
	}
	if _, err := g.Prune(&entry); err == nil {
		t.Fatal("accepted missing helper")
	}
	if _, err := g.Prune(&entry, &GraphNode{ID: "helper", Imports: []string{"app"}}); err == nil {
		t.Fatal("accepted generated cycle")
	}
}
