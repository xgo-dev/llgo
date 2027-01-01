package dag

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/packages"
)

func TestBuildCacheNonMainPackages(t *testing.T) {
	drv, _, err := SharedTestDriver()
	if err != nil {
		t.Skipf("shared driver unavailable: %v", err)
	}

	t.Run("RelativeOutputAndWarmCache", func(t *testing.T) {
		modDir := t.TempDir()
		writeUnitFile(t, modDir, "go.mod", "module example.com/nonmain\n\ngo 1.24\n")
		writeUnitFile(t, modDir, "libpkg/lib.go", `package libpkg

//go:noinline
func Add(a, b int) int {
	return a + b
}
`)
		cacheDir := sharedPkgCache(t)
		cfg := build.Config{
			Dir:        modDir,
			OptLevel:   build.OptO0,
			CacheDir:   cacheDir,
			OutputPath: "pkg.a",
		}

		// Cold build resolves relative OutputPath against cfg.Dir (not caller cwd).
		mCold, err := drv.BuildNonMainPackages(t.Context(), cfg, nil, "./libpkg")
		if err != nil {
			t.Fatalf("cold BuildNonMainPackages: %v", err)
		}
		wantOut := filepath.Join(modDir, "pkg.a")
		if _, err := os.Stat(wantOut); err != nil {
			t.Fatalf("expected archive at %s: %v", wantOut, err)
		}
		if _, err := os.Stat("pkg.a"); err == nil {
			_ = os.Remove("pkg.a")
			t.Fatal("relative OutputPath leaked into caller cwd instead of cfg.Dir")
		}
		members, err := linker.InspectArchiveMembers(wantOut)
		if err != nil || len(members) == 0 {
			t.Fatalf("InspectArchiveMembers(%s) = %v, %v", wantOut, members, err)
		}
		if mCold.CGUsRebuilt == 0 || !mCold.Relinked {
			t.Fatalf("cold metrics unexpected: rebuilt=%d relinked=%v", mCold.CGUsRebuilt, mCold.Relinked)
		}

		// Warm rebuild hits L1/L2/Plan/L3/L4 caches with zero recompilation.
		mWarm, err := drv.BuildNonMainPackages(t.Context(), cfg, nil, "./libpkg")
		if err != nil {
			t.Fatalf("warm BuildNonMainPackages: %v", err)
		}
		if !mWarm.PlanCacheHit || mWarm.PackagesCompiledStage2 != 0 ||
			mWarm.CGUsRebuilt != 0 || mWarm.CGUsCacheHit == 0 || mWarm.Relinked {
			t.Fatalf("warm rebuild missed cache: plan=%v front=%d rebuilt=%d hit=%d relinked=%v",
				mWarm.PlanCacheHit, mWarm.PackagesCompiledStage2, mWarm.CGUsRebuilt, mWarm.CGUsCacheHit, mWarm.Relinked)
		}
	})

	t.Run("OutputDirectoryAndMultiRoot", func(t *testing.T) {
		modDir := t.TempDir()
		writeUnitFile(t, modDir, "go.mod", "module example.com/multilib\n\ngo 1.24\n")
		writeUnitFile(t, modDir, "alpha/a.go", "package alpha\nfunc A() int { return 1 }\n")
		writeUnitFile(t, modDir, "beta/b.go", "package beta\nfunc B() int { return 2 }\n")

		outDir := t.TempDir()
		cfgDir := build.Config{
			Dir:        modDir,
			OptLevel:   build.OptO0,
			CacheDir:   sharedPkgCache(t),
			OutputPath: outDir,
		}
		if _, err := drv.BuildNonMainPackages(t.Context(), cfgDir, nil, "./alpha", "./beta"); err != nil {
			t.Fatalf("BuildNonMainPackages(-o dir): %v", err)
		}
		for _, name := range []string{"alpha.a", "beta.a"} {
			p := filepath.Join(outDir, name)
			members, err := linker.InspectArchiveMembers(p)
			if err != nil || len(members) == 0 {
				t.Fatalf("archive %s invalid: members=%v err=%v", p, members, err)
			}
		}

		// Multiple non-main roots with a non-directory -o must fail cleanly.
		cfgFile := cfgDir
		cfgFile.OutputPath = filepath.Join(t.TempDir(), "single.a")
		if _, err := drv.BuildNonMainPackages(t.Context(), cfgFile, nil, "./alpha", "./beta"); err == nil {
			t.Fatal("expected error for multiple non-main packages with non-directory -o, got nil")
		} else if !strings.Contains(err.Error(), "multiple non-main packages") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("CGoPreambleAndSiblingC", func(t *testing.T) {
		modDir := t.TempDir()
		writeUnitFile(t, modDir, "go.mod", "module example.com/cgolib\n\ngo 1.24\n")
		writeUnitFile(t, modDir, "cgolib/helper.c", "int sibling_mul(int x) { return x * 3; }\n")
		writeUnitFile(t, modDir, "cgolib/cgolib.go", `package cgolib

/*
extern int sibling_mul(int x);
int preamble_inc(int x) { return x + 1; }
*/
import "C"

func Compute(x int) int {
	return int(C.sibling_mul(C.preamble_inc(C.int(x))))
}
`)
		cfg := build.Config{
			Dir:        modDir,
			OptLevel:   build.OptO0,
			CacheDir:   sharedPkgCache(t),
			OutputPath: "cgolib.a",
		}
		if _, err := drv.BuildNonMainPackages(t.Context(), cfg, nil, "./cgolib"); err != nil {
			t.Fatalf("BuildNonMainPackages(cgo): %v", err)
		}
		outPath := filepath.Join(modDir, "cgolib.a")
		members, err := linker.InspectArchiveMembers(outPath)
		if err != nil {
			t.Fatalf("InspectArchiveMembers(%s): %v", outPath, err)
		}
		// Expect at least 3 object members: Go CGU + CGo preamble + sibling helper.c.
		if len(members) < 3 {
			t.Fatalf("expected >=3 archive members (Go + preamble + sibling .c), got %d: %v", len(members), members)
		}

		// Warm rebuild hits cache including CGo & archive L4 cache.
		mWarm, err := drv.BuildNonMainPackages(t.Context(), cfg, nil, "./cgolib")
		if err != nil {
			t.Fatalf("warm BuildNonMainPackages(cgo): %v", err)
		}
		if !mWarm.PlanCacheHit || mWarm.CGUsRebuilt != 0 || mWarm.Relinked {
			t.Fatalf("warm cgo non-main rebuild missed cache: plan=%v rebuilt=%d relinked=%v",
				mWarm.PlanCacheHit, mWarm.CGUsRebuilt, mWarm.Relinked)
		}
	})

	t.Run("LTOBitcodeArchive", func(t *testing.T) {
		modDir := t.TempDir()
		writeUnitFile(t, modDir, "go.mod", "module example.com/ltolib\n\ngo 1.24\n")
		writeUnitFile(t, modDir, "ltolib/lib.go", `package ltolib

//go:noinline
func Square(x int) int {
	return x * x
}
`)
		cfg := build.Config{
			Dir:        modDir,
			OptLevel:   build.OptO2,
			LTO:        "thin",
			CacheDir:   sharedPkgCache(t),
			OutputPath: "lto.a",
		}
		if _, err := drv.BuildNonMainPackages(t.Context(), cfg, nil, "./ltolib"); err != nil {
			t.Fatalf("BuildNonMainPackages(lto): %v", err)
		}
		outPath := filepath.Join(modDir, "lto.a")
		members, err := linker.InspectArchiveMembers(outPath)
		if err != nil || len(members) == 0 {
			t.Fatalf("LTO archive %s invalid: members=%v err=%v", outPath, members, err)
		}
	})

	t.Run("FilteredPreloadedSubgraphAndMultiCGoPreamble", func(t *testing.T) {
		modDir := t.TempDir()
		writeUnitFile(t, modDir, "go.mod", "module example.com/mixedgraph\n\ngo 1.24\n")
		writeUnitFile(t, modDir, "cmd/app/main.go", `package main

import "fmt"

func main() {
	fmt.Println("app")
}
`)
		writeUnitFile(t, modDir, "lib/a.go", `package lib

/*
int lib_add_a(int x) { return x + 10; }
*/
import "C"

func AddA(x int) int { return int(C.lib_add_a(C.int(x))) }
`)
		writeUnitFile(t, modDir, "lib/b.go", `package lib

/*
int lib_add_b(int x) { return x + 20; }
*/
import "C"

func AddB(x int) int { return int(C.lib_add_b(C.int(x))) }
`)
		cfg := build.Config{
			Dir:      modDir,
			OptLevel: build.OptO0,
			CacheDir: sharedPkgCache(t),
		}
		fullGraph, err := drv.LoadPackageGraph(cfg, "./...")
		if err != nil {
			t.Fatalf("LoadPackageGraph: %v", err)
		}
		libGraph, err := drv.LoadPackageGraph(cfg, "./lib")
		if err != nil {
			t.Fatalf("LoadPackageGraph(./lib): %v", err)
		}
		wantLoaded := 0
		for _, n := range libGraph.Nodes {
			if n != nil && n.PkgPath != "unsafe" {
				wantLoaded++
			}
		}
		if wantLoaded == 0 || wantLoaded >= len(fullGraph.Nodes)/2 {
			t.Fatalf("unexpected fixture graph sizes: lib=%d full=%d", wantLoaded, len(fullGraph.Nodes))
		}
		var libRoot *packages.GraphNode
		for _, r := range fullGraph.Roots {
			if r != nil && r.Name == "lib" {
				libRoot = r
				break
			}
		}
		if libRoot == nil {
			t.Fatalf("expected lib root in %+v", fullGraph.Roots)
		}
		// Pass a filtered single-root view sharing fullGraph.Nodes (which also
		// holds cmd/app and fmt); BuildNonMainPackages must prune to lib's subgraph.
		filtered := &packages.Graph{
			Roots: []*packages.GraphNode{libRoot},
			Nodes: fullGraph.Nodes,
		}
		outCfg := cfg
		outCfg.OutputPath = "lib.a"
		m, err := drv.BuildNonMainPackages(t.Context(), outCfg, filtered, "./...")
		if err != nil {
			t.Fatalf("BuildNonMainPackages(filtered): %v", err)
		}
		if m.PackagesLoaded != wantLoaded {
			t.Fatalf("filtered single-root build loaded %d packages, want %d (lib-only; full graph has %d nodes)",
				m.PackagesLoaded, wantLoaded, len(fullGraph.Nodes))
		}
		members, err := linker.InspectArchiveMembers(filepath.Join(modDir, "lib.a"))
		if err != nil {
			t.Fatalf("InspectArchiveMembers(lib.a): %v", err)
		}
		// Expect at least 3 members: Go CGU + 2 separate CGo preamble units.
		if len(members) < 3 {
			t.Fatalf("expected >=3 archive members (Go + 2 CGo preambles), got %d: %v", len(members), members)
		}
	})
}
