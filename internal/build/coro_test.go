package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestCoroutinePipelineTag(t *testing.T) {
	dir := filepath.Join("testdata", "coro-split")
	for _, tc := range []struct {
		name, tags string
		enabled    bool
	}{
		{"default", "", false},
		{"unrelated", "coro_debug", false},
		{"coro", "llgo,coro", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()
			input, err := llvm.NewMemoryBufferFromFile(filepath.Join(dir, "in.txt"))
			if err != nil {
				t.Fatal(err)
			}
			mod, err := ctx.ParseIR(input)
			if err != nil {
				t.Fatal(err)
			}
			defer mod.Dispose()
			before := mod.String()
			if err := transformCoroutines(tc.tags, mod); err != nil {
				t.Fatal(err)
			}
			if !tc.enabled {
				if mod.String() != before {
					t.Fatalf("tags %q changed coroutine IR", tc.tags)
				}
				return
			}
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join(dir, "out.txt"))
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range strings.Fields(string(want)) {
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
		})
	}
}
