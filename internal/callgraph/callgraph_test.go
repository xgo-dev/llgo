package callgraph_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llvm"
)

func TestBuild(t *testing.T) {
	cases, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.Name(), func(t *testing.T) {
			dir := filepath.Join("testdata", tc.Name())
			ctx := llvm.NewContext()
			defer ctx.Dispose()
			buf, err := llvm.NewMemoryBufferFromFile(filepath.Join(dir, "in.txt"))
			if err != nil {
				t.Fatal(err)
			}
			mod, err := ctx.ParseIR(buf)
			if err != nil {
				t.Fatal(err)
			}
			defer mod.Dispose()
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}

			graph := callgraph.Build([]llvm.Module{mod})
			var edges []string
			functions := 0
			seen := make(map[callgraph.Edge]bool)
			for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
				functions++
				node := graph.Nodes[fn]
				if node == nil || node.Func != fn {
					t.Fatalf("missing node for %s", fn.Name())
				}
				for _, edge := range node.In {
					if edge.Callee != node || !slices.Contains(edge.Caller.Out, edge) {
						t.Fatalf("inconsistent incoming edge for %s", fn.Name())
					}
				}
				for _, list := range [][]*callgraph.Edge{node.Out, node.Unresolved} {
					for _, edge := range list {
						site := edge.Site
						if seen[*edge] || edge.Caller != node || site.InstructionParent().Parent() != fn {
							t.Fatalf("incorrect or duplicate edge: %s", site.String())
						}
						seen[*edge] = true
						target := "?"
						if edge.Callee != nil {
							if !slices.Contains(node.Out, edge) || !slices.Contains(edge.Callee.In, edge) {
								t.Fatalf("inconsistent outgoing edge: %s", site.String())
							}
							target = edge.Callee.Func.Name()
							if called := site.CalledValue(); called.IsAFunction().IsNil() {
								target = fmt.Sprintf("%%%s -> %s", called.Name(), target)
							} else if called != edge.Callee.Func {
								t.Fatalf("incorrect direct target: %s", site.String())
							}
						} else if !slices.Contains(node.Unresolved, edge) || !site.CalledValue().IsAFunction().IsNil() {
							t.Fatalf("incorrect unresolved edge: %s", site.String())
						}
						if b := edge.Branch; !b.Merge.IsNil() {
							target += fmt.Sprintf(" [%%%s.%d]", b.Merge.Name(), b.Index)
						}
						edges = append(edges, fn.Name()+" -> "+target)
					}
				}
			}
			if len(graph.Nodes) != functions {
				t.Fatalf("got %d nodes for %d functions", len(graph.Nodes), functions)
			}
			slices.Sort(edges)
			want, err := os.ReadFile(filepath.Join(dir, "out.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(edges, "\n"); got != strings.TrimSuffix(string(want), "\n") {
				t.Errorf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}
