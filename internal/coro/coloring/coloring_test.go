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
			ctx := llvm.NewContext()
			defer ctx.Dispose()
			buf, err := llvm.NewMemoryBufferFromFile(path)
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
			g := callgraph.Build([]llvm.Module{mod})
			colors := coloring.Analyze(g)
			if len(colors) != len(g.Nodes) {
				t.Fatalf("got %d colors for %d nodes", len(colors), len(g.Nodes))
			}
			names := [...]string{"Unknown", "Uncolored", "Colored", "HalfColored"}
			var rows []string
			for fn, n := range g.Nodes {
				color, ok := colors[n]
				if !ok || int(color) >= len(names) {
					t.Fatalf("%s: missing or invalid color %d", fn.Name(), color)
				}
				rows = append(rows, fn.Name()+" "+names[color])
			}
			slices.Sort(rows)
			result := fmt.Sprintf("functions = %d\n%s\n", len(rows), strings.Join(rows, "\n"))
			if err := littest.Check(littest.Spec{Path: path}, result); err != nil {
				t.Fatal(err)
			}
		})
	}
}
