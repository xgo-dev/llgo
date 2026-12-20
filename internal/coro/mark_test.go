package coro_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/build"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/littest"
	"github.com/xgo-dev/llvm"
)

func TestCollectModules(t *testing.T) {
	const dir = "./testdata/littest/go/modules"
	const depPath = "github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/modules/dep"
	spec, err := littest.LoadSpec(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, first := range []string{"main", "dep"} {
		t.Run(first+"-first", func(t *testing.T) {
			// Compile fresh, post-CABI modules so each collection order starts
			// with the two original Go packages.
			conf := build.NewDefaultConf(build.ModeGen)
			conf.Goos, conf.Goarch = spec.Targets[0].GOOS, spec.Targets[0].GOARCH
			conf.ForceRebuild = true
			var dep build.Package
			conf.ModuleHook = func(p build.Package) {
				if p.PkgPath == depPath {
					dep = p
				}
			}
			pkgs, err := build.Do([]string{dir}, conf)
			if err != nil {
				t.Fatal(err)
			}
			defer pkgs[0].LPkg.Prog.Dispose()
			if dep == nil {
				t.Fatal("missing dependency module")
			}
			main, library := pkgs[0].LPkg.Module(), dep.LPkg.Module()
			c := coro.New()
			if first == "dep" {
				c.Collect(library)
				c.Collect(main)
			} else {
				c.Collect(main)
				c.Collect(library)
			}
			if err := c.Transform(); err != nil {
				t.Fatal(err)
			}
			for _, m := range []struct {
				prefix string
				mod    llvm.Module
			}{{"MAIN", main}, {"DEP", library}} {
				if err := llvm.VerifyModule(m.mod, llvm.ReturnStatusAction); err != nil {
					t.Fatal(err)
				}
				ir := m.mod.String()
				if err := os.WriteFile(filepath.Join(t.ArtifactDir(), m.prefix+".ll"), []byte(ir), 0644); err != nil {
					t.Fatal(err)
				}
				if err := littest.Check(spec, ir, m.prefix); err != nil {
					t.Error(err)
				}
			}
		})
	}
}
