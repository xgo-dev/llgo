package coro

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/littest"
	"github.com/xgo-dev/llvm"
)

func TestDeferPanicEdges(t *testing.T) {
	mod, spec := compileGoFixture(t, "deferpanic")
	for _, name := range []string{"local", "leaf", "lazy"} {
		fn := mod.NamedFunction("main." + name)
		pass := deferPanicPass{fn: fn}
		pass.runPass()
		if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(t.ArtifactDir(), name+".ll"), []byte(fn.String()), 0644); err != nil {
			t.Fatal(err)
		}
		if err := littest.Check(spec, fn.String(), strings.ToUpper(name)); err != nil {
			t.Error(err)
		}
	}
}
