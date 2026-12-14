package coro_test

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/build"
	"github.com/xgo-dev/llgo/internal/filecheck"
	"github.com/xgo-dev/llgo/internal/littest"
	"github.com/xgo-dev/llvm"
)

func TestTestgoIR(t *testing.T) {
	const source = "../../cl/_testgo"
	cases, err := os.ReadDir(source)
	if err != nil {
		t.Fatal(err)
	}
	host := littest.Target{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
	for _, entry := range cases {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(source, entry.Name())
		spec, found, err := littest.FindSpec(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			continue
		}
		t.Run(entry.Name(), func(t *testing.T) {
			checks := littest.Spec{Path: filepath.Join("testdata", "littest", "go", entry.Name(), "check.txt")}
			targets := spec.Targets
			if !slices.Contains(targets, host) {
				targets = append(targets, host)
			}
			for _, target := range targets {
				t.Run(target.String(), func(t *testing.T) {
					conf := build.NewDefaultConf(build.ModeGen)
					conf.Goos, conf.Goarch, conf.Tags = target.GOOS, target.GOARCH, "coro"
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
					prefixes := filecheck.TargetPrefixes(target.GOOS, target.GOARCH, "")
					if err := littest.Check(checks, mod.String(), prefixes...); err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}
