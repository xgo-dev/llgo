package coro

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llgo/internal/littest"
	"github.com/xgo-dev/llvm"
)

func TestStartupEdge(t *testing.T) {
	mod, spec := compileGoFixture(t, "startup")
	before := mod.String()
	g := callgraph.Build([]llvm.Module{mod})
	roots := goroutineRoots(g)
	analysis := coloring.Analysis{Graph: g}
	pathsByNode := make(map[*callgraph.Node]coloring.Function)
	visitSCCs(g, func(node *callgraph.Node) {
		if node.Func.IsDeclaration() {
			return
		}
		pathsByNode[node] = analysis.Analyze(node, node.Func, needInits(node.Func))
	})
	var result strings.Builder
	fmt.Fprintf(&result, "roots = %d\n", len(roots))
	for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		if fn.IsDeclaration() {
			continue
		}
		node := g.Nodes[fn]
		paths := pathsByNode[node]
		fmt.Fprintf(&result, "@%s root=%t color=%02b\n", fn.Name(), slices.Contains(roots, node), paths.Blocks[fn.EntryBasicBlock()].Color)
		fmt.Fprintf(&result, "in=%d out=%d unresolved=%d\n", len(node.In), len(node.Out), len(node.Unresolved))
		for _, edge := range node.Out {
			if !slices.Contains(edge.Callee.In, edge) {
				t.Fatalf("missing incoming edge from %s to %s", fn.Name(), edge.Callee.Func.Name())
			}
			fmt.Fprintf(&result, "%s -> %s\n", edge.Site.CalledValue().Name(), edge.Callee.Func.Name())
		}
	}
	if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "roots.txt"), []byte(result.String()), 0644); err != nil {
		t.Fatal(err)
	}
	if err := littest.Check(spec, result.String(), "ROOTS"); err != nil {
		t.Fatalf("%v\n%s", err, result.String())
	}
	if mod.String() != before {
		t.Fatal("resolving the startup edge changed the LLVM IR")
	}
	t.Run("sideeffect", func(t *testing.T) {
		// invoke(f): code → asm → f(). Only the copy marked sideeffect
		// should remain among the graph's unresolved assembly calls.
		fn := mod.NamedFunction("main.invoke")
		for inst := fn.EntryBasicBlock().FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if inst.IsACallInst().IsNil() || inst.CalledValue().IsAInlineAsm().IsNil() {
				continue
			}
			asm := inst.CalledValue().InlineAsmInfo()
			if asm.HasSideEffects || closureCodeInput(inst) != inst.Operand(0) {
				t.Fatal("expected the closure code pointer from invoke(f)")
			}
			variant := llvm.InlineAsm(asm.Type, asm.Assembly, asm.Constraints, true, asm.IsAlignStack, asm.Dialect, asm.CanThrow)
			b := mod.Context().NewBuilder()
			defer b.Dispose()
			b.SetInsertPointBefore(inst)
			copy := b.CreateCall(asm.Type, variant, []llvm.Value{inst.Operand(0)}, "")
			graph := callgraph.Build([]llvm.Module{mod})
			goroutineRoots(graph)
			unresolved := graph.Nodes[fn].Unresolved
			for _, site := range []llvm.Value{inst, copy} {
				found := slices.ContainsFunc(unresolved, func(e *callgraph.Edge) bool { return e.Site == site })
				if found != (site == copy) {
					t.Fatalf("unresolved=%t for %s", found, site)
				}
			}
			return
		}
		t.Fatal("invoke(f) did not emit inline assembly")
	})
}
