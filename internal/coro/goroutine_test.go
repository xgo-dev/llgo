package coro

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llvm"
)

func TestStartupEdge(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	buf, err := llvm.NewMemoryBufferFromFile("testdata/startup/in.ll")
	if err != nil {
		t.Fatal(err)
	}
	mod, err := ctx.ParseIR(buf)
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Dispose()
	before := mod.String()
	g := callgraph.Build([]llvm.Module{mod})
	entry := g.Nodes[mod.NamedFunction("entry")]
	ordinary := g.Nodes[mod.NamedFunction("ordinary")]
	optimized := g.Nodes[mod.NamedFunction("optimized")]
	overlap := g.Nodes[mod.NamedFunction("overlap")]
	roots := goroutineRoots(g)
	if len(roots) != 3 || !slices.Contains(roots, entry) || !slices.Contains(roots, optimized) || !slices.Contains(roots, overlap) {
		t.Fatal("expected all three NewProc entries as roots")
	}
	if len(entry.Out) != 1 || len(ordinary.In) != 1 || entry.Out[0] != ordinary.In[0] ||
		entry.Out[0].Callee != ordinary || entry.Out[0].Site.CalledValue().Name() != "fn" {
		t.Fatal("expected entry's indirect call to resolve to ordinary in both directions")
	}
	if len(entry.Unresolved) != 0 || coloring.Analyze(g)[entry] != coloring.Uncolored {
		t.Fatal("the register barrier still contributes an unknown callee")
	}
	if len(g.Nodes[mod.NamedFunction("otherAsm")].Unresolved) != 1 {
		t.Fatal("side-effecting inline asm was treated as a closure code pointer")
	}
	sleeper := g.Nodes[mod.NamedFunction("sleeper")]
	if len(optimized.Unresolved) != 0 || len(optimized.Out) != 1 || len(sleeper.In) != 1 ||
		optimized.Out[0] != sleeper.In[0] || optimized.Out[0].Site.CalledValue().Name() != "code" {
		t.Fatal("expected only the unmodified code word to reach sleeper")
	}
	if len(overlap.Out) != 0 || len(overlap.Unresolved) != 1 {
		t.Fatal("a partial overwrite must leave the startup call unresolved")
	}
	if mod.String() != before {
		t.Fatal("resolving the startup edge changed the LLVM IR")
	}
}
