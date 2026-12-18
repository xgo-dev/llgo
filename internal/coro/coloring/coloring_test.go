package coloring_test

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

func TestAnalyze(t *testing.T) {
	const root = "testdata/littest/ir"
	cases, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.Name(), func(t *testing.T) {
			path := filepath.Join(root, tc.Name(), "in.ll")
			mod := loadModule(t, path)
			g := callgraph.Build([]llvm.Module{mod})
			localSites := make(map[llvm.Value]bool)
			for _, node := range g.Nodes {
				for _, edge := range node.Unresolved {
					localSites[edge.Site] = true
				}
				for _, edge := range node.Out {
					target := edge.Callee.Func
					if target.Name() == "llgo.park" || (target.IsDeclaration() && target.Name() != "llgo.ready") {
						localSites[edge.Site] = true
					}
				}
			}
			needInits := func(inst llvm.Value) bool {
				return localSites[inst] || inst.Name() == "test.init"
			}
			analysis := coloring.Analysis{Graph: g}
			var functions []coloring.Function
			for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
				functions = append(functions, analysis.Analyze(g.Nodes[fn], fn, needInits))
			}
			var out strings.Builder
			fmt.Fprintf(&out, "functions = %d\n", len(functions))
			names := [...]string{"unreachable", "before", "after", "mixed"}
			for _, fn := range functions {
				out.WriteString(fn.Value.Name())
				if len(fn.Blocks) == 0 {
					out.WriteString(" declaration")
				}
				preds := make(map[*coloring.Block][]*coloring.Block)
				for bb := fn.Value.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
					block := fn.Blocks[bb]
					name := block.Value.Name()
					if name == "" {
						name = "entry"
					}
					fmt.Fprintf(&out, " %s=%s", name, names[block.Color])
					term := bb.LastInstruction()
					if len(block.Succs) != term.SuccessorsCount() {
						t.Fatalf("%s: missing successor edge", name)
					}
					for i, succ := range block.Succs {
						if succ.Value != term.Successor(i).AsValue() {
							t.Fatalf("%s: incorrect successor %d", name, i)
						}
						preds[succ] = append(preds[succ], block)
					}
				}
				for _, block := range fn.Blocks {
					if !slices.Equal(block.Preds, preds[block]) {
						t.Fatalf("%s: incorrect predecessors for %s", fn.Value.Name(), block.Value.Name())
					}
				}
				out.WriteByte('\n')
			}
			result := out.String()
			if err := littest.Check(littest.Spec{Path: path}, result); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFramePlacement(t *testing.T) {
	mod := loadModule(t, "testdata/littest/ir/park_paths/in.ll")
	fn := mod.NamedFunction("publish")
	loop := llvm.NextBasicBlock(fn.FirstBasicBlock())
	store := loop.FirstInstruction()
	park := llvm.NextInstruction(store)

	// entry -> loop(store &n, park) -> loop or exit
	// firstOp[loop] = store, even on the backedge. The later park is not queried.
	var matches []llvm.Value
	paths := coloring.Analyze(fn, func(inst llvm.Value) bool {
		if inst == store || inst == park {
			matches = append(matches, inst)
			return true
		}
		return false
	})
	if len(matches) != 1 || matches[0] != store {
		t.Fatalf("expected only the store to match, found %v", matches)
	}
	if paths.Blocks[loop].Value != loop.AsValue() || paths.Blocks[loop].Color != coloring.AfterInit {
		t.Fatal("expected the store's block to exit AfterInit")
	}
}

func loadModule(t *testing.T, path string) llvm.Module {
	t.Helper()
	ctx := llvm.NewContext()
	t.Cleanup(ctx.Dispose)
	buf, err := llvm.NewMemoryBufferFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	mod, err := ctx.ParseIR(buf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mod.Dispose)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	return mod
}
