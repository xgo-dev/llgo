package coro

import (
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
	roots := goroutineRoots(g)
	if len(roots) != 1 || roots[0] != entry {
		t.Fatalf("goroutine roots = %v, want entry", roots)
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
	if mod.String() != before {
		t.Fatal("resolving the startup edge changed the LLVM IR")
	}
}
