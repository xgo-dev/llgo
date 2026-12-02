package cl

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/cabi"
	"github.com/xgo-dev/llgo/internal/heap2stack"
	"github.com/xgo-dev/llgo/internal/littest"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
)

func TestCoroDeferBlocks(t *testing.T) {
	spec, err := littest.LoadSpec("_testcoro/defer")
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(spec.Path)
	if err != nil {
		t.Fatal(err)
	}
	target := &llssa.Target{GOOS: "linux", GOARCH: "amd64", CoroDeferBlocks: true}
	prog := newLLSSAProgForTarget(t, target)
	defer prog.Dispose()
	gopkg, _, files := buildGoSSAPkg(t, string(source))
	pkg, err := NewPackage(prog, gopkg, files)
	if err != nil {
		t.Fatal(err)
	}
	mod := pkg.Module()
	check := func(t *testing.T) {
		ir := mod.String()
		if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "defer.ll"), []byte(ir), 0644); err != nil {
			t.Fatal(err)
		}
		if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
			t.Fatal(err)
		}
		for _, prefix := range []string{"CHECK", "SITES"} {
			if err := littest.Check(spec, ir, prefix); err != nil {
				t.Error(err)
			}
		}
	}
	t.Run("frontend", check)
	if err := heap2stack.Run(mod, prog.TargetMachine()); err != nil {
		t.Fatal(err)
	}
	cabi.NewTransformer(prog, target.Spec().Triple, "", true).LowerGoABI(pkg.Path(), mod)
	t.Run("after-heap2stack-and-cabi", check)
}
