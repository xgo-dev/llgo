package coro_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/build"
	"github.com/xgo-dev/llgo/internal/littest"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llvm"
)

func TestPark(t *testing.T) {
	testGoCoroIR(t, "park")
}

func TestFastDeferPanic(t *testing.T) {
	for _, tc := range []struct {
		name string
		opt  optlevel.Level
	}{
		{"O0", optlevel.O0},
		{"O2", optlevel.O2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := build.NewDefaultConf(build.ModeBuild)
			conf.Tags = "coro"
			conf.OptLevel = tc.opt
			conf.OutFile = filepath.Join(t.TempDir(), "fast-defer-panic")
			if _, err := build.Do([]string{"./testdata/littest/go/fast-defer-panic"}, conf); err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), conf.OutFile).CombinedOutput()
			if err != nil {
				t.Fatalf("run fast-defer-panic: %v\n%s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != "1 73 false" {
				t.Fatalf("deferred calls, recovered value, continued after call: got %q, want %q", got, "1 73 false")
			}
		})
	}
}

func TestFinalIR(t *testing.T) {
	for _, name := range []string{"deferpanic", "returns", "mixed-panic", "parkpaths", "coro-split", "handoff"} {
		t.Run(name, func(t *testing.T) { testGoCoroIR(t, name) })
	}
}

func TestHandoff(t *testing.T) {
	for _, opt := range []optlevel.Level{optlevel.O0, optlevel.O2} {
		conf := build.NewDefaultConf(build.ModeBuild)
		conf.Tags = "coro"
		conf.OptLevel = opt
		conf.OutFile = filepath.Join(t.TempDir(), "handoff")
		if _, err := build.Do([]string{"./testdata/littest/go/handoff"}, conf); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"1", "2"} {
			cmd := exec.CommandContext(t.Context(), conf.OutFile)
			cmd.Env = append(os.Environ(), "GOMAXPROCS="+p)
			out, err := cmd.CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != "420\n420\n7\n13\n86\n86" {
				t.Fatalf("opt=%v GOMAXPROCS=%s: worker, block_on, select, recover: got %q, err=%v", opt, p, out, err)
			}
		}
	}
}

func testGoCoroIR(t *testing.T, name string) {
	t.Helper()
	dir := filepath.Join("testdata", "littest", "go", name)
	spec, err := littest.LoadSpec(dir)
	if err != nil {
		t.Fatal(err)
	}
	conf := build.NewDefaultConf(build.ModeGen)
	conf.Goos, conf.Goarch = spec.Targets[0].GOOS, spec.Targets[0].GOARCH
	conf.Tags = "coro"
	var frontend string
	conf.ModuleHook = func(pkg build.Package) {
		if pkg.PkgPath == "github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/"+name {
			frontend = pkg.LPkg.String()
		}
	}
	pkgs, err := build.Do([]string{"./" + dir}, conf)
	if err != nil {
		t.Fatal(err)
	}
	pkg := pkgs[0].LPkg
	defer pkg.Prog.Dispose()
	mod := pkg.Module()
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []struct{ prefix, ir string }{{"FRONTEND", frontend}, {"CHECK", mod.String()}} {
		if err := os.WriteFile(filepath.Join(t.ArtifactDir(), stage.prefix+".ll"), []byte(stage.ir), 0644); err != nil {
			t.Fatal(err)
		}
		if err := littest.Check(spec, stage.ir, stage.prefix); err != nil {
			t.Error(err)
		}
	}
}

func TestCallMetadata(t *testing.T) {
	const dir = "./testdata/littest/go/calls"
	spec, err := littest.LoadSpec(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, tags, prefix string
	}{
		{"default", "", "DEFAULT"},
		{"unrelated", "coro_debug", "DEFAULT"},
		{"coro", "coro", "CHECK"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := build.NewDefaultConf(build.ModeGen)
			conf.Goos, conf.Goarch = spec.Targets[0].GOOS, spec.Targets[0].GOARCH
			conf.Tags = tc.tags
			conf.ForceRebuild = true
			var other build.Package
			conf.ModuleHook = func(pkg build.Package) {
				if pkg.PkgPath == "github.com/xgo-dev/llgo/internal/coro/testdata/littest/go/calls/other" {
					other = pkg
				}
			}
			pkgs, err := build.Do([]string{dir}, conf)
			if err != nil {
				t.Fatal(err)
			}
			pkg := pkgs[0].LPkg
			defer pkg.Prog.Dispose()
			mod := pkg.Module()
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			ir := mod.String()
			if err := os.WriteFile(filepath.Join(t.ArtifactDir(), "calls.ll"), []byte(ir), 0644); err != nil {
				t.Fatal(err)
			}
			if other == nil {
				t.Fatal("missing dependency module")
			}
			if err := littest.Check(spec, other.LPkg.String(), "DEP-"+tc.prefix); err != nil {
				t.Fatal(err)
			}
			if err := littest.Check(spec, ir, tc.prefix); err != nil {
				t.Fatal(err)
			}
		})
	}
}
