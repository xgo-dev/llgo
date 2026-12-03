package coro_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/littest"
	"github.com/xgo-dev/llvm"
)

func TestCollectModules(t *testing.T) {
	const dir = "testdata/modules"
	spec, err := littest.LoadSpec(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, order := range [][]string{
		{"defs", "ordinary", "worker", "inline"},
		{"worker", "ordinary", "inline", "defs"},
	} {
		t.Run(strings.Join(order, "-"), func(t *testing.T) {
			c := coro.New()
			var mods []llvm.Module
			for _, name := range order {
				ctx := llvm.NewContext()
				defer ctx.Dispose()
				input, err := llvm.NewMemoryBufferFromFile(filepath.Join(dir, name+".ll"))
				if err != nil {
					t.Fatal(err)
				}
				mod, err := ctx.ParseIR(input)
				if err != nil {
					t.Fatal(err)
				}
				defer mod.Dispose()
				c.Collect(mod)
				mods = append(mods, mod)
			}

			c.Mark()
			if err := c.Transform(); err != nil {
				t.Fatal(err)
			}
			for i, mod := range mods {
				name := order[i]
				ir := mod.String()
				if err := os.WriteFile(filepath.Join(t.ArtifactDir(), name+".ll"), []byte(ir), 0644); err != nil {
					t.Fatal(err)
				}
				if err := littest.Check(spec, ir, strings.ToUpper(name)); err != nil {
					t.Fatalf("%s after Transform: %v", name, err)
				}
				if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
					t.Fatalf("%s after Transform: %v", name, err)
				}
			}
		})
	}
}
