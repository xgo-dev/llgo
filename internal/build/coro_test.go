package build

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llvm"
)

func TestCoroutineSplit(t *testing.T) {
	dir := filepath.Join("testdata", "littest", "ir", "coro-split")
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	input, err := llvm.NewMemoryBufferFromFile(filepath.Join(dir, "in.ll"))
	if err != nil {
		t.Fatal(err)
	}
	mod, err := ctx.ParseIR(input)
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Dispose()
	c := coro.New()
	c.Collect(mod)
	if err := c.Transform(); err != nil {
		t.Fatal(err)
	}
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	ir := mod.String()
	actual := filepath.Join(t.ArtifactDir(), "out.ll")
	if err := os.WriteFile(actual, []byte(ir), 0644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pause.resume", "pause.destroy"} {
		if fn := mod.NamedFunction(name); fn.IsNil() || fn.IsDeclaration() {
			t.Errorf("missing split definition %s", name)
		}
	}
	// drive receives an arbitrary handle. Cleanup must lower its resume
	// dispatch even when the callee cannot be resolved statically.
	for _, name := range []string{"llvm.coro.resume", "llvm.coro.subfn.addr"} {
		if fn := mod.NamedFunction(name); !fn.IsNil() && !fn.FirstUse().IsNil() {
			t.Errorf("remaining call to %s after cleanup", name)
		}
	}
}
