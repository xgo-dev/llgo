package coloring_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llvm"
)

func TestAnalyze(t *testing.T) {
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
			want, err := os.ReadFile(filepath.Join(dir, "out.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(rows, "\n"); got != strings.TrimSuffix(string(want), "\n") {
				t.Errorf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}
