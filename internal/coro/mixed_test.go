package coro

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/littest"
	"github.com/xgo-dev/llvm"
)

// CoroSplit can fold an empty A.first block. Check the edges emitted by LLGo
// before running LLVM so a redundant block in "if a { park() }" is visible.
func TestMixedInitialEdges(t *testing.T) {
	const dir = "testdata/modules"
	spec, err := littest.LoadSpec(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	input, err := llvm.NewMemoryBufferFromFile(filepath.Join(dir, "worker.ll"))
	if err != nil {
		t.Fatal(err)
	}
	mod, err := ctx.ParseIR(input)
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Dispose()

	for _, name := range []string{"q.mixed", "q.distinct"} {
		rewriteHalfColoredBody(mod, mod.NamedFunction(name))
	}
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	ir := mod.String()
	if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "worker-body.ll"), []byte(ir), 0644); err != nil {
		t.Fatal(err)
	}
	if err := littest.Check(spec, ir, "BODY"); err != nil {
		t.Fatal(err)
	}
}
