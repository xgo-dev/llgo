// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"golang.org/x/mod/modfile"
)

func installPkgGraphHitCounter(t *testing.T) (appHits, altHits *atomic.Int64) {
	t.Helper()
	appHits = new(atomic.Int64)
	altHits = new(atomic.Int64)
	old := preloadPkgGraphHitHook
	preloadPkgGraphHitHook = func(kind string) {
		switch kind {
		case "pkggraph":
			appHits.Add(1)
		case "altgraph":
			altHits.Add(1)
		}
	}
	t.Cleanup(func() { preloadPkgGraphHitHook = old })
	return appHits, altHits
}

func TestPreLoadPkgGraphEntryAndBusinessEditsZeroGoSubprocesses(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin incremental build cache test")
	}
	_, goCount, resetGo := setupCountingGoWrapper(t)
	_, llvmCount, preloadExeHits := isolatePreloadTestEnv(t)
	appHits, altHits := installPkgGraphHitCounter(t)

	dir := t.TempDir()
	bizDir := filepath.Join(dir, "biz")
	if err := os.MkdirAll(bizDir, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "app")
	outForce := filepath.Join(t.TempDir(), "app-force")
	mainPath := filepath.Join(dir, "main.go")
	bizPath := filepath.Join(bizDir, "biz.go")

	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/graphedit\n\ngo 1.24\n")
	writeFile(t, bizPath, "package biz\nfunc Compute(x int) int { return x + 1 }\n")
	writeFile(t, mainPath, "package main\nimport \"example.org/graphedit/biz\"\nfunc main(){ print(\"entry1:\", biz.Compute(10)) }\n")

	runBuild := func(stage, outPath string, force bool) {
		t.Helper()
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = outPath
		conf.ForceRebuild = force
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true}); err != nil {
			t.Fatalf("%s: build failed: %v", stage, err)
		}
	}

	// 1. Cold build populates Commit A + Commit B caches.
	resetGo()
	appHits.Store(0)
	altHits.Store(0)
	runBuild("cold", out, false)
	if goCount() == 0 {
		t.Fatal("cold build should invoke go")
	}
	runAndCheckOutput(t, out, "cold", "entry1:11")

	// 2. Entry edit (main.go body): Commit A misses, Commit B hits BOTH app & runtime graphs with 0 go subprocesses!
	writeFile(t, mainPath, "package main\nimport \"example.org/graphedit/biz\"\nfunc main(){ print(\"entry2:\", biz.Compute(10)) }\n")
	resetGo()
	llvmCount.Store(0)
	preloadExeHits.Store(0)
	appHits.Store(0)
	altHits.Store(0)
	runBuild("entry-edit", out, false)
	if got := goCount(); got != 0 {
		t.Fatalf("entry-edit invoked go %d times, want 0", got)
	}
	if preloadExeHits.Load() != 0 {
		t.Fatalf("entry-edit should miss Commit A executable reuse, got %d", preloadExeHits.Load())
	}
	if appHits.Load() != 1 || altHits.Load() != 1 {
		t.Fatalf("entry-edit graph hits: app=%d alt=%d, want 1/1", appHits.Load(), altHits.Load())
	}
	if llvmCount.Load() != 1 {
		t.Fatalf("entry-edit llvmCount = %d, want 1", llvmCount.Load())
	}
	runAndCheckOutput(t, out, "entry-edit", "entry2:11")

	runBuild("entry-edit-force", outForce, true)
	runAndCheckOutput(t, outForce, "entry-edit-force", "entry2:11")

	// 3. Business-function edit (biz/biz.go body): Commit A misses, Commit B hits BOTH graphs with 0 go subprocesses!
	writeFile(t, bizPath, "package biz\nfunc Compute(x int) int { return x + 20 }\n")
	resetGo()
	llvmCount.Store(0)
	preloadExeHits.Store(0)
	appHits.Store(0)
	altHits.Store(0)
	runBuild("biz-edit", out, false)
	if got := goCount(); got != 0 {
		t.Fatalf("biz-edit invoked go %d times, want 0", got)
	}
	if preloadExeHits.Load() != 0 {
		t.Fatalf("biz-edit should miss Commit A executable reuse, got %d", preloadExeHits.Load())
	}
	if appHits.Load() != 1 || altHits.Load() != 1 {
		t.Fatalf("biz-edit graph hits: app=%d alt=%d, want 1/1", appHits.Load(), altHits.Load())
	}
	runAndCheckOutput(t, out, "biz-edit", "entry2:30")

	// 4. -a forced rebuild bypasses BOTH Commit A and Commit B and matches output.
	resetGo()
	appHits.Store(0)
	altHits.Store(0)
	preloadExeHits.Store(0)
	runBuild("biz-edit-force", outForce, true)
	if goCount() == 0 || appHits.Load() != 0 || altHits.Load() != 0 || preloadExeHits.Load() != 0 {
		t.Fatalf("-a force rebuild should bypass all caches: go=%d app=%d alt=%d exe=%d", goCount(), appHits.Load(), altHits.Load(), preloadExeHits.Load())
	}
	runAndCheckOutput(t, outForce, "biz-edit-force", "entry2:30")
}

func TestPreLoadPkgGraphDependencyGraphInvalidations(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin incremental build cache test")
	}
	_, goCount, resetGo := setupCountingGoWrapper(t)
	_, _, _ = isolatePreloadTestEnv(t)
	appHits, altHits := installPkgGraphHitCounter(t)

	dir := t.TempDir()
	bizDir := filepath.Join(dir, "biz")
	extraDir := filepath.Join(dir, "extra")
	for _, d := range []string{bizDir, extraDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(dir, "app")
	outForce := filepath.Join(t.TempDir(), "app-force")
	mainPath := filepath.Join(dir, "main.go")
	bizPath := filepath.Join(bizDir, "biz.go")
	extraPath := filepath.Join(extraDir, "extra.go")

	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/graphinval\n\ngo 1.24\n")
	writeFile(t, extraPath, "package extra\nfunc Tag() string { return \"+extra\" }\n")
	writeFile(t, bizPath, "package biz\nvar Suffix = \"\"\nfunc Msg() string { return \"v1\" + Suffix }\n")
	writeFile(t, mainPath, "package main\nimport \"example.org/graphinval/biz\"\nfunc main(){ print(biz.Msg()) }\n")

	run := func(stage, outPath string, force bool) error {
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = outPath
		conf.ForceRebuild = force
		_, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true})
		return err
	}
	mustBuildAndMatchForce := func(stage, want string, wantAppHit bool) {
		t.Helper()
		resetGo()
		appHits.Store(0)
		altHits.Store(0)
		if err := run(stage, out, false); err != nil {
			t.Fatalf("%s: incremental build failed: %v", stage, err)
		}
		if wantAppHit {
			if appHits.Load() < 1 || goCount() != 0 {
				t.Fatalf("%s: expected app graph hit with 0 go calls, got app=%d go=%d", stage, appHits.Load(), goCount())
			}
		} else {
			// On a miss, go list must run (note: an errFrontendSourceRequired retry
			// within the same Build may legitimately hit the freshly saved graph).
			if goCount() == 0 {
				t.Fatalf("%s: expected app graph miss and go list, got app=%d go=%d", stage, appHits.Load(), goCount())
			}
		}
		runAndCheckOutput(t, out, stage, want)
		if err := run(stage+"-force", outForce, true); err != nil {
			t.Fatalf("%s-force: build failed: %v", stage, err)
		}
		runAndCheckOutput(t, outForce, stage+"-force", want)
	}

	// Cold baseline.
	if err := run("cold", out, false); err != nil {
		t.Fatalf("cold: %v", err)
	}
	runAndCheckOutput(t, out, "cold", "v1")

	// 1. Add a new import in biz.go -> MUST invalidate app graph (runtime graph still hits!).
	writeFile(t, bizPath, "package biz\nimport \"example.org/graphinval/extra\"\nvar Suffix = \"\"\nfunc Msg() string { return \"v2\" + extra.Tag() + Suffix }\n")
	mustBuildAndMatchForce("add-import", "v2+extra", false)
	if altHits.Load() != 1 {
		t.Fatalf("add-import: expected runtime altgraph to still hit (got %d)", altHits.Load())
	}

	// 2. Add a new .go file in biz/ -> MUST invalidate via WatchedDirs.
	addedGo := filepath.Join(bizDir, "added.go")
	writeFile(t, addedGo, "package biz\nfunc init() { Suffix = \"+added\" }\n")
	mustBuildAndMatchForce("add-file", "v2+extra+added", false)

	// 3. Flip build tag in added.go to !darwin -> MUST invalidate via HeaderSig/MatchFile.
	writeFile(t, addedGo, "//go:build !darwin\n\npackage biz\nfunc init() { Suffix = \"+added\" }\n")
	mustBuildAndMatchForce("flip-tag-off", "v2+extra", false)

	// 4. Delete added.go -> MUST invalidate via WatchedDirs.
	if err := os.Remove(addedGo); err != nil {
		t.Fatal(err)
	}
	mustBuildAndMatchForce("delete-file", "v2+extra", false)

	// 5. Introduce //go:embed into biz.go -> MUST invalidate via isGraphSensitiveGoSource.
	writeFile(t, filepath.Join(bizDir, "msg.txt"), "embedded!")
	writeFile(t, bizPath, "package biz\nimport _ \"embed\"\n//go:embed msg.txt\nvar embedded string\nfunc Msg() string { return embedded }\n")
	mustBuildAndMatchForce("add-embed", "embedded!", false)

	// 6. Introduce cgo (import "C") into biz.go -> MUST invalidate via isGraphSensitiveGoSource/HeaderSig.
	writeFile(t, bizPath, "package biz\n/*\nstatic int cval(void) { return 42; }\n*/\nimport \"C\"\nfunc Msg() string { if C.cval() == 42 { return \"cgo42\" }; return \"bad\" }\n")
	mustBuildAndMatchForce("add-cgo", "cgo42", false)

	// 7. Ordinary body edit in main.go while biz is an UNCHANGED cgo package -> MUST hit BOTH app & runtime graphs with 0 go calls!
	writeFile(t, mainPath, "package main\nimport \"example.org/graphinval/biz\"\nfunc main(){ print(\"main:\" + biz.Msg()) }\n")
	mustBuildAndMatchForce("main-edit-with-unchanged-cgo-dep", "main:cgo42", true)
}

func TestPreLoadPkgGraphHeaderSigHelpers(t *testing.T) {
	// Body edits preserve HeaderSig.
	s1, ok1 := computeGoFileHeaderSig("a.go", []byte("//go:build darwin\n\npackage a\nimport \"fmt\"\nfunc F() { fmt.Println(1) }\n"))
	s2, ok2 := computeGoFileHeaderSig("a.go", []byte("//go:build darwin\n\npackage a\nimport \"fmt\"\nfunc F() { fmt.Println(2) }\n"))
	if !ok1 || !ok2 || s1 != s2 {
		t.Fatalf("body edit changed HeaderSig: (%q,%v) vs (%q,%v)", s1, ok1, s2, ok2)
	}
	// Import change alters HeaderSig.
	s3, ok3 := computeGoFileHeaderSig("a.go", []byte("//go:build darwin\n\npackage a\nimport (\"fmt\"; \"os\")\nfunc F() {}\n"))
	if !ok3 || s3 == s1 {
		t.Fatalf("import change did not alter HeaderSig: %q vs %q", s1, s3)
	}
	// Build tag change alters HeaderSig.
	s4, ok4 := computeGoFileHeaderSig("a.go", []byte("//go:build !darwin\n\npackage a\nimport \"fmt\"\nfunc F() {}\n"))
	if !ok4 || s4 == s1 {
		t.Fatalf("build tag change did not alter HeaderSig: %q vs %q", s1, s4)
	}
	// import "C" is rejected.
	if _, ok := computeGoFileHeaderSig("c.go", []byte("package a\nimport \"C\"\n")); ok {
		t.Fatal("import \"C\" should return ok=false")
	}
	// Graph-sensitive directives are detected.
	for _, src := range []string{
		"//go:embed foo.txt",
		"//go:debug panicnil=1",
		"const LLGoFiles = \"foo.c\"",
		"const LLGoPackage = \"link\"",
		"// #cgo LDFLAGS: -lm",
		"//go:cgo_import_dynamic sym sym",
	} {
		if !isGraphSensitiveGoSource([]byte("package p\n" + src + "\n")) {
			t.Fatalf("expected %q to be flagged graph-sensitive", src)
		}
	}
	if isGraphSensitiveGoSource([]byte("package p\nfunc Add(a, b int) int { return a + b }\n")) {
		t.Fatal("ordinary pure-Go file should not be flagged graph-sensitive")
	}
}

func TestPreLoadMidBuildNewGoFileAbandonsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin incremental build cache test")
	}
	_, goCount, resetGo := setupCountingGoWrapper(t)
	_, llvmCount, preloadExeHits := isolatePreloadTestEnv(t)
	appHits, _ := installPkgGraphHitCounter(t)

	for _, bypassA := range []bool{false, true} {
		name := "A+B"
		if bypassA {
			name = "B-only"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "app")
			outForce := filepath.Join(t.TempDir(), "app-force")
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/midnewgo\n\ngo 1.24\n")
			writeFile(t, filepath.Join(dir, "main.go"), "package main\nvar msg = \"one\"\nfunc main(){ print(msg) }\n")

			// Create extra.go AFTER go list returns and BEFORE saveCachedPkgGraph
			// and capturePreLoadExecutable snapshot p.Dir.
			var created atomic.Bool
			oldHook := preloadPkgGraphBeforeSaveHook
			preloadPkgGraphBeforeSaveHook = func(prefix string) {
				if prefix == "pkggraph" && created.CompareAndSwap(false, true) {
					writeFile(t, filepath.Join(dir, "extra.go"), "package main\nfunc init() { msg = \"two\" }\n")
				}
			}
			t.Cleanup(func() { preloadPkgGraphBeforeSaveHook = oldHook })

			buildOnce := func(outPath string, force bool) {
				t.Helper()
				conf := NewDefaultConf(ModeBuild)
				conf.OutFile = outPath
				conf.ForceRebuild = force
				if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true}); err != nil {
					t.Fatalf("build failed: %v", err)
				}
			}

			buildOnce(out, false)
			if !created.Load() {
				t.Fatal("before-save hook did not run")
			}
			runAndCheckOutput(t, out, "build1", "one")

			if bypassA {
				// Remove output so Commit A cannot hit and Commit B is tested directly.
				_ = os.Remove(out)
			}

			resetGo()
			llvmCount.Store(0)
			preloadExeHits.Store(0)
			appHits.Store(0)
			buildOnce(out, false)
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 || goCount() == 0 {
				t.Fatalf("build2 (%s): expected miss on both A and B, got exe=%d app=%d go=%d", name, preloadExeHits.Load(), appHits.Load(), goCount())
			}
			runAndCheckOutput(t, out, "build2", "two")

			buildOnce(outForce, true)
			runAndCheckOutput(t, outForce, "force", "two")
		})
	}
}

func TestPreLoadGoWorkUnusedMemberReplaceChangeAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin incremental build cache test")
	}
	_, goCount, resetGo := setupCountingGoWrapper(t)
	_, _, preloadExeHits := isolatePreloadTestEnv(t)
	appHits, _ := installPkgGraphHitCounter(t)

	root := t.TempDir()
	appDir := filepath.Join(root, "app")
	policyDir := filepath.Join(root, "policy")
	d1Dir := filepath.Join(root, "d1")
	d2Dir := filepath.Join(root, "d2")
	d3Dir := filepath.Join(root, "d3")
	for _, d := range []string{appDir, policyDir, d1Dir, d2Dir, d3Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	workPath := filepath.Join(root, "go.work")
	writeFile(t, workPath, "go 1.24\n\nuse (\n\t./app\n\t./policy\n)\n")
	writeFile(t, filepath.Join(d1Dir, "go.mod"), "module example.org/dep\n\ngo 1.24\n")
	writeFile(t, filepath.Join(d1Dir, "dep.go"), "package dep\nfunc Val() string { return \"d1\" }\n")
	writeFile(t, filepath.Join(d2Dir, "go.mod"), "module example.org/dep\n\ngo 1.24\n")
	writeFile(t, filepath.Join(d2Dir, "dep.go"), "package dep\nfunc Val() string { return \"d2\" }\n")
	writeFile(t, filepath.Join(d3Dir, "go.mod"), "module example.org/dep\n\ngo 1.24\n")
	writeFile(t, filepath.Join(d3Dir, "dep.go"), "package dep\nfunc Val() string { return \"d3\" }\n")
	writeFile(t, filepath.Join(appDir, "go.mod"), "module example.org/app\n\ngo 1.24\n\nrequire example.org/dep v0.0.0\n")
	writeFile(t, filepath.Join(appDir, "main.go"), "package main\nimport \"example.org/dep\"\nfunc main(){ print(dep.Val()) }\n")
	policyGoMod := filepath.Join(policyDir, "go.mod")
	writeFile(t, filepath.Join(policyDir, "policy.go"), "package policy\n")
	writeFile(t, policyGoMod, "module example.org/policy\n\ngo 1.24\n\nreplace example.org/dep => ../d1\n")

	t.Setenv("GOWORK", workPath)
	out := filepath.Join(appDir, "appbin")
	outForce := filepath.Join(t.TempDir(), "appbin-force")

	buildOnce := func(outPath string, force bool) {
		t.Helper()
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = outPath
		conf.ForceRebuild = force
		if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf, artifactOnly: true}); err != nil {
			t.Fatalf("build failed: %v", err)
		}
	}

	// 1. Cold build outputs d1; warm build hits Commit A.
	buildOnce(out, false)
	runAndCheckOutput(t, out, "cold-d1", "d1")
	preloadExeHits.Store(0)
	buildOnce(out, false)
	if preloadExeHits.Load() != 1 {
		t.Fatalf("warm-d1: expected Commit A hit, got %d", preloadExeHits.Load())
	}

	// 2. Change replace ONLY in unused workspace member policy/go.mod -> A+B MUST miss and output d2.
	writeFile(t, policyGoMod, "module example.org/policy\n\ngo 1.24\n\nreplace example.org/dep => ../d2\n")
	resetGo()
	preloadExeHits.Store(0)
	appHits.Store(0)
	buildOnce(out, false)
	if preloadExeHits.Load() != 0 || appHits.Load() != 0 || goCount() == 0 {
		t.Fatalf("policy replace change (A+B): expected miss, got exe=%d app=%d go=%d", preloadExeHits.Load(), appHits.Load(), goCount())
	}
	runAndCheckOutput(t, out, "after-policy-d2", "d2")
	buildOnce(outForce, true)
	runAndCheckOutput(t, outForce, "force-d2", "d2")

	// 3. Bypass Commit A (delete out) and switch policy/go.mod to fresh d3 -> Commit B alone MUST miss and output d3.
	_ = os.Remove(out)
	writeFile(t, policyGoMod, "module example.org/policy\n\ngo 1.24\n\nreplace example.org/dep => ../d3\n")
	resetGo()
	preloadExeHits.Store(0)
	appHits.Store(0)
	buildOnce(out, false)
	if preloadExeHits.Load() != 0 || appHits.Load() != 0 || goCount() == 0 {
		t.Fatalf("policy replace change (B-only): expected miss, got exe=%d app=%d go=%d", preloadExeHits.Load(), appHits.Load(), goCount())
	}
	runAndCheckOutput(t, out, "after-policy-d3-B-only", "d3")
	buildOnce(outForce, true)
	runAndCheckOutput(t, outForce, "force-d3", "d3")
}

// TestPreLoadSharedDigestMidBuildParseDivergenceNoPoisoning verifies that when
// a file mutates between pkggraph validation (which seeds sourceDigests) and
// cfg.ParseFile, no lower-layer cache (executable receipt, archive, frontend
// export/types) is published under the stale pre-parse digest.
func TestPreLoadSharedDigestMidBuildParseDivergenceNoPoisoning(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	_, _, preloadExeHits := isolatePreloadTestEnv(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	depDir := filepath.Join(dir, "dep")
	if err := os.MkdirAll(depDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/sharedseed\n\ngo 1.24\n")
	depPath := filepath.Join(depDir, "dep.go")
	mainPath := filepath.Join(dir, "main.go")
	writeFile(t, depPath, "package dep\nfunc Value() string { return \"dep-one\" }\n")
	writeFile(t, mainPath, "package main\nimport \"example.org/sharedseed/dep\"\nfunc main() { print(\"one:\" + dep.Value()) }\n")

	out := filepath.Join(dir, "appbin")
	buildOnce := func(stage string) {
		t.Helper()
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = out
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true}); err != nil {
			t.Fatalf("%s: build failed: %v", stage, err)
		}
	}

	// 1. Cold build populates pkggraph cache with main="one", dep="dep-one".
	buildOnce("cold")
	runAndCheckOutput(t, out, "cold", "one:dep-one")

	// 2. Remove out so Commit A misses and Commit B hits; mutate main.go from
	//    "one" -> "two" right after pkggraph validation and before ParseFile.
	_ = os.Remove(out)
	var mutatedMain atomic.Bool
	oldHook := preloadPkgGraphHitHook
	preloadPkgGraphHitHook = func(kind string) {
		if oldHook != nil {
			oldHook(kind)
		}
		if kind == "pkggraph" && mutatedMain.CompareAndSwap(false, true) {
			writeFile(t, mainPath, "package main\nimport \"example.org/sharedseed/dep\"\nfunc main() { print(\"two:\" + dep.Value()) }\n")
		}
	}
	t.Cleanup(func() { preloadPkgGraphHitHook = oldHook })

	preloadExeHits.Store(0)
	buildOnce("mid-build-main-mutated")
	if !mutatedMain.Load() {
		t.Fatal("expected pkggraph hit hook to fire and mutate main.go")
	}
	runAndCheckOutput(t, out, "mid-build-main-mutated", "two:dep-one")

	// 3. Restore main.go back to "one" and rebuild normally (not -a).
	//    Lower-layer executableAction receipt must NOT have been poisoned with "two".
	writeFile(t, mainPath, "package main\nimport \"example.org/sharedseed/dep\"\nfunc main() { print(\"one:\" + dep.Value()) }\n")
	preloadExeHits.Store(0)
	buildOnce("restored-main-one")
	if preloadExeHits.Load() != 0 {
		t.Fatalf("restored-main-one: expected preload miss, got %d", preloadExeHits.Load())
	}
	runAndCheckOutput(t, out, "restored-main-one", "one:dep-one")

	// 4. Repeat the exact same divergence on a non-main imported dependency
	//    (fresh dep value "dep-three" not in cache -> mutated to "dep-four"
	//    after pkggraph hit, before ParseFile) to prove .a / .llgotypes / .llgoex
	//    caches are not poisoned under H("dep-three") either.
	writeFile(t, depPath, "package dep\nfunc Value() string { return \"dep-three\" }\n")
	_ = os.Remove(out)
	var mutatedDep atomic.Bool
	preloadPkgGraphHitHook = func(kind string) {
		if oldHook != nil {
			oldHook(kind)
		}
		if kind == "pkggraph" && mutatedDep.CompareAndSwap(false, true) {
			writeFile(t, depPath, "package dep\nfunc Value() string { return \"dep-four\" }\n")
		}
	}
	buildOnce("mid-build-dep-mutated")
	if !mutatedDep.Load() {
		t.Fatal("expected pkggraph hit hook to fire and mutate dep.go")
	}
	runAndCheckOutput(t, out, "mid-build-dep-mutated", "one:dep-four")

	// Restore dep.go to "dep-three" -> must build cleanly and output "one:dep-three".
	writeFile(t, depPath, "package dep\nfunc Value() string { return \"dep-three\" }\n")
	buildOnce("restored-dep-three")
	runAndCheckOutput(t, out, "restored-dep-three", "one:dep-three")
}

// TestPreLoadNestedGoModInvalidatesAAndB verifies that adding a nested go.mod
// between an imported local package and its owning module root invalidates
// both Commit A and standalone Commit B (matching -a).
func TestPreLoadNestedGoModInvalidatesAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	for _, tc := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			appHits, _ := installPkgGraphHitCounter(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			leafDir := filepath.Join(dir, "sub", "leaf")
			if err := os.MkdirAll(leafDir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/nestedmod\n\ngo 1.24\n")
			writeFile(t, filepath.Join(leafDir, "leaf.go"), "package leaf\nfunc Msg() string { return \"leaf\" }\n")
			writeFile(t, filepath.Join(dir, "main.go"), "package main\nimport \"example.org/nestedmod/sub/leaf\"\nfunc main() { print(leaf.Msg()) }\n")

			out := filepath.Join(dir, "appbin")
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("cold build failed: %v", err)
			}
			runAndCheckOutput(t, out, "cold", "leaf")

			if tc.bypassA {
				_ = os.Remove(out)
			}

			// Create nested sub/go.mod without any concurrent build activity.
			// sub/leaf is now owned by a different module, so example.org/nestedmod/sub/leaf
			// is no longer resolvable.
			writeFile(t, filepath.Join(dir, "sub", "go.mod"), "module example.org/other\n\ngo 1.24\n")

			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			_, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true})
			if err == nil {
				t.Fatalf("%s: expected build error after adding nested sub/go.mod, but build succeeded (exeHits=%d appHits=%d)",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected both Commit A and Commit B to miss, got exeHits=%d appHits=%d",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}

			// Confirm -a also fails for the same reason.
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a build to fail after adding nested sub/go.mod", tc.name)
			}
		})
	}
}

// TestPreLoadMidBuildEmbedFileAddedTracksActualEmbeds verifies that when a file
// matching //go:embed is added after go list returns and gets compiled into the
// binary, neither Commit A nor Commit B certifies an incomplete EmbedFiles set
// that would miss subsequent edits to that file.
func TestPreLoadMidBuildEmbedFileAddedTracksActualEmbeds(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	for _, tc := range []struct {
		name           string
		hookBeforeSave bool
	}{
		{name: "after-go-list-before-save", hookBeforeSave: true},
		{name: "before-capture", hookBeforeSave: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			dataDir := filepath.Join(dir, "data")
			if err := os.MkdirAll(dataDir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/embedrace\n\ngo 1.24\n")
			writeFile(t, filepath.Join(dataDir, "a.txt"), "A")
			writeFile(t, filepath.Join(dir, "main.go"), `package main
import (
	"embed"
	"sort"
)
//go:embed data/*.txt
var fs embed.FS
func main() {
	entries, _ := fs.ReadDir("data")
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	var out string
	for _, n := range names {
		b, _ := fs.ReadFile("data/" + n)
		out += n + "=" + string(b) + ";"
	}
	print(out)
}
`)
			bPath := filepath.Join(dataDir, "b.txt")
			var added atomic.Bool
			if tc.hookBeforeSave {
				oldHook := preloadPkgGraphBeforeSaveHook
				preloadPkgGraphBeforeSaveHook = func(prefix string) {
					if oldHook != nil {
						oldHook(prefix)
					}
					if prefix == "pkggraph" && added.CompareAndSwap(false, true) {
						writeFile(t, bPath, "one")
					}
				}
				t.Cleanup(func() { preloadPkgGraphBeforeSaveHook = oldHook })
			} else {
				oldHook := preloadExecutableBeforeCaptureHook
				preloadExecutableBeforeCaptureHook = func() {
					if oldHook != nil {
						oldHook()
					}
					if added.CompareAndSwap(false, true) {
						writeFile(t, bPath, "one")
					}
				}
				t.Cleanup(func() { preloadExecutableBeforeCaptureHook = oldHook })
			}

			out := filepath.Join(dir, "appbin")
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			if !added.Load() {
				t.Fatal("expected mid-build embed hook to fire")
			}
			runAndCheckOutput(t, out, "build1", "a.txt=A;b.txt=one;")

			// Edit ONLY data/b.txt content from "one" -> "two". Directory entries
			// of data/ do not change; build 2 must NOT reuse the stale binary.
			writeFile(t, bPath, "two")
			preloadExeHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("build 2 failed: %v", err)
			}
			if preloadExeHits.Load() != 0 {
				t.Fatalf("build 2: expected preload miss after editing mid-build embedded file, got %d", preloadExeHits.Load())
			}
			runAndCheckOutput(t, out, "build2", "a.txt=A;b.txt=two;")

			// Subsequent clean warm build should now hit Commit A cleanly.
			preloadExeHits.Store(0)
			conf3 := NewDefaultConf(ModeBuild)
			conf3.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf3, artifactOnly: true}); err != nil {
				t.Fatalf("build 3 failed: %v", err)
			}
			if preloadExeHits.Load() != 1 {
				t.Fatalf("build 3: expected preload hit after clean rebuild, got %d", preloadExeHits.Load())
			}
			runAndCheckOutput(t, out, "build3", "a.txt=A;b.txt=two;")
		})
	}
}

// TestPreLoadMidBuildEmbedFileDeletedNoArchivePoisoning verifies that when
// go list discovers two //go:embed files and one is deleted before codegen
// calls goembed.LoadDirectives, neither a normal single-module package nor a
// multi-CGU sharded package publishes a poisoned archive/frontend/executable
// cache under the stale two-file fingerprint.
func TestPreLoadMidBuildEmbedFileDeletedNoArchivePoisoning(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	for _, tc := range []struct {
		name    string
		sharded bool
	}{
		{name: "single-module", sharded: false},
		{name: "sharded-cgu", sharded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			libDir := filepath.Join(dir, "embpkg")
			dataDir := filepath.Join(libDir, "data")
			if err := os.MkdirAll(dataDir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/embeddel\n\ngo 1.24\n")
			writeFile(t, filepath.Join(dataDir, "a.txt"), "A")
			bPath := filepath.Join(dataDir, "b.txt")
			writeFile(t, bPath, "B")

			if tc.sharded {
				for name, src := range buildLargePureGoMultiFileSource("embpkg", false) {
					writeFile(t, filepath.Join(libDir, name), src)
				}
			}
			writeFile(t, filepath.Join(libDir, "emb.go"), `package embpkg
import "embed"

//go:embed data/*.txt
var fs embed.FS

func Status() string {
	if _, err := fs.ReadFile("data/b.txt"); err == nil {
		return "present"
	}
	return "missing"
}
`)
			mainSrc := "package main\nimport \"example.org/embeddel/embpkg\"\nfunc main() { print(embpkg.Status()) }\n"
			if tc.sharded {
				mainSrc = "package main\nimport \"example.org/embeddel/embpkg\"\nfunc main() { s, _, _ := embpkg.RunAll(); if s == -999999 { print(s) }; print(embpkg.Status()) }\n"
			}
			writeFile(t, filepath.Join(dir, "main.go"), mainSrc)

			// Delete data/b.txt AFTER go list discovered both a.txt and b.txt
			// (and after f.precomputeLocals hashed both into sourceDigests),
			// right before codegen runs goembed.LoadDirectives.
			var deleted atomic.Bool
			oldHook := preloadExecutableBeforeCaptureHook
			preloadExecutableBeforeCaptureHook = func() {
				if oldHook != nil {
					oldHook()
				}
				if deleted.CompareAndSwap(false, true) {
					_ = os.Remove(bPath)
				}
			}
			t.Cleanup(func() { preloadExecutableBeforeCaptureHook = oldHook })

			out := filepath.Join(dir, "appbin")
			tracePath := filepath.Join(t.TempDir(), "trace.json")
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if tc.sharded {
				conf1.BuildParallelism = 4
				conf1.BuildTrace = tracePath
			}
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			if !deleted.Load() {
				t.Fatal("expected mid-build embed delete hook to fire")
			}
			if tc.sharded {
				shards := readTraceCGUShards(t, tracePath, "example.org/embeddel/embpkg")
				if shards <= 1 {
					t.Fatalf("expected sharded embpkg cgu_shards > 1, got %d", shards)
				}
			}
			runAndCheckOutput(t, out, "build1", "missing")

			// Restore data/b.txt identically to its original bytes.
			// Next normal warm build must NOT reuse a poisoned archive/executable
			// and must match -a ("present").
			writeFile(t, bPath, "B")
			preloadExeHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if tc.sharded {
				conf2.BuildParallelism = 4
			}
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("build 2 failed: %v", err)
			}
			if preloadExeHits.Load() != 0 {
				t.Fatalf("build 2: expected preload miss, got %d", preloadExeHits.Load())
			}
			runAndCheckOutput(t, out, "build2", "present")

			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("-a build failed: %v", err)
			}
			runAndCheckOutput(t, outForce, "force", "present")
		})
	}
}

// TestPreLoadGoWorkOverlappingModulePathsAmbiguousImportAAndB verifies that
// when two go.work use members have overlapping module paths (example.org/root
// and example.org/root/sub), adding a conflicting package in the second member
// without modifying go.work or go.mod causes both A+B and standalone B to fall
// back and report the same ambiguous import error as -a.
func TestPreLoadGoWorkOverlappingModulePathsAmbiguousImportAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	for _, tc := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			appHits, _ := installPkgGraphHitCounter(t)

			wsDir := t.TempDir()
			rootMod := filepath.Join(wsDir, "root")
			subMod := filepath.Join(wsDir, "sub")
			rootDep := filepath.Join(rootMod, "sub", "dep")
			rootApp := filepath.Join(rootMod, "app")
			for _, d := range []string{rootDep, rootApp, subMod} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			workPath := filepath.Join(wsDir, "go.work")
			writeFile(t, workPath, "go 1.24\n\nuse (\n\t./root\n\t./sub\n)\n")
			writeFile(t, filepath.Join(rootMod, "go.mod"), "module example.org/root\n\ngo 1.24\n")
			writeFile(t, filepath.Join(subMod, "go.mod"), "module example.org/root/sub\n\ngo 1.24\n")
			writeFile(t, filepath.Join(rootDep, "dep.go"), "package dep\nfunc Msg() string { return \"old\" }\n")
			writeFile(t, filepath.Join(rootApp, "main.go"), "package main\nimport \"example.org/root/sub/dep\"\nfunc main() { print(dep.Msg()) }\n")

			t.Setenv("GOWORK", workPath)
			out := filepath.Join(rootApp, "appbin")
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: rootApp, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "old")

			if tc.bypassA {
				_ = os.Remove(out)
			}

			// Create conflicting package in ./sub/dep without changing go.work or either go.mod.
			subDep := filepath.Join(subMod, "dep")
			if err := os.MkdirAll(subDep, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(subDep, "dep.go"), "package dep\nfunc Msg() string { return \"dup\" }\n")

			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			_, err := Build(Invocation{Args: []string{"."}, Dir: rootApp, Config: conf2, artifactOnly: true})
			if err == nil {
				t.Fatalf("%s: expected ambiguous import error, got nil (exeHits=%d appHits=%d)",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}

			// Confirm -a also fails with ambiguous import.
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: rootApp, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a build to fail with ambiguous import", tc.name)
			}
		})
	}
}

// TestPreLoadOutputMatchingEmbedPatternNotExcludedAAndB verifies that when -o
// targets a path matching //go:embed (e.g. -o assets/app.bin with
// //go:embed assets/*.bin), Commit A and Commit B do not exclude the output
// file from WatchedDirs, so the second build embeds the first build's binary
// and outputs "present" matching -a.
func TestPreLoadOutputMatchingEmbedPatternNotExcludedAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	for _, tc := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			appHits, _ := installPkgGraphHitCounter(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			assetsDir := filepath.Join(dir, "assets")
			if err := os.MkdirAll(assetsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/embedout\n\ngo 1.24\n")
			writeFile(t, filepath.Join(assetsDir, "init.bin"), "init")
			mainPath := filepath.Join(dir, "main.go")
			mainSrc := `package main
import "embed"

//go:embed assets/*.bin
var fs embed.FS

func main() {
	if _, err := fs.ReadFile("assets/app.bin"); err == nil {
		print("present")
		return
	}
	print("absent")
}
`
			writeFile(t, mainPath, mainSrc)

			out := filepath.Join(assetsDir, "app.bin")
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "absent")

			if tc.bypassA {
				// Edit comment in main.go so Commit A misses on source hash
				// while Commit B would otherwise allow body edits.
				writeFile(t, mainPath, mainSrc+"\n// body comment\n")
			}

			// Build 2: assets/app.bin now exists on disk and matches assets/*.bin.
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("build 2 failed: %v", err)
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected Commit A and Commit B to miss when -o matches //go:embed, got exe=%d app=%d",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}
			runAndCheckOutput(t, out, "build2", "present")

			// Verify -a agrees ("present").
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = out
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("-a build failed: %v", err)
			}
			runAndCheckOutput(t, out, "force", "present")
		})
	}
}

// TestPreLoadLocalReplaceOverlappingModuleAmbiguousImportAAndB verifies that
// under GOWORK=off, when the main module (example.org/root) has a local replace
// for an overlapping module path (example.org/root/sub => ../sub), adding a
// conflicting package in ../sub/dep causes both A+B and B-only to fall back to
// package discovery and report the same ambiguous import error as -a.
func TestPreLoadLocalReplaceOverlappingModuleAmbiguousImportAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	for _, tc := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			appHits, _ := installPkgGraphHitCounter(t)
			t.Setenv("GOWORK", "off")

			wsDir := t.TempDir()
			rootMod := filepath.Join(wsDir, "root")
			subMod := filepath.Join(wsDir, "sub")
			rootDep := filepath.Join(rootMod, "sub", "dep")
			rootApp := filepath.Join(rootMod, "app")
			for _, d := range []string{rootDep, rootApp, subMod} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, filepath.Join(rootMod, "go.mod"), "module example.org/root\n\ngo 1.24\n\nrequire example.org/root/sub v0.0.0\n\nreplace example.org/root/sub => ../sub\n")
			writeFile(t, filepath.Join(subMod, "go.mod"), "module example.org/root/sub\n\ngo 1.24\n")
			writeFile(t, filepath.Join(rootDep, "dep.go"), "package dep\nfunc Msg() string { return \"old\" }\n")
			writeFile(t, filepath.Join(rootApp, "main.go"), "package main\nimport \"example.org/root/sub/dep\"\nfunc main() { print(dep.Msg()) }\n")

			out := filepath.Join(rootApp, "appbin")
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: rootApp, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "old")

			if tc.bypassA {
				_ = os.Remove(out)
			}

			// Add conflicting package in local replace target ../sub/dep without modifying go.mod.
			subDep := filepath.Join(subMod, "dep")
			if err := os.MkdirAll(subDep, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(subDep, "dep.go"), "package dep\nfunc Msg() string { return \"dup\" }\n")

			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			_, err := Build(Invocation{Args: []string{"."}, Dir: rootApp, Config: conf2, artifactOnly: true})
			if err == nil {
				t.Fatalf("%s: expected ambiguous import error, got nil (exeHits=%d appHits=%d)",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}

			// Confirm -a also fails with ambiguous import.
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: rootApp, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a build to fail with ambiguous import", tc.name)
			}
		})
	}
}

// TestPreLoadEmbedFileReplacedBySymlinkSameContentAAndB verifies that replacing
// an embedded regular file with a symlink pointing to identical bytes invalidates
// directory hashes (both full and output-excluding paths) so A+B and B-only match
// -a for both explicit file embeds and recursive directory embeds.
func TestPreLoadEmbedFileReplacedBySymlinkSameContentAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	// Unit check: hashDirEntries and hashDirEntriesExcluding distinguish regular file vs symlink.
	tmp := t.TempDir()
	target := filepath.Join(t.TempDir(), "target.txt")
	writeFile(t, target, "same-bytes")
	entryFile := filepath.Join(tmp, "b.txt")
	writeFile(t, filepath.Join(tmp, "other.bin"), "bin")
	writeFile(t, entryFile, "same-bytes")
	entriesBefore, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	hFullBefore := hashDirEntries(entriesBefore)
	hExclBefore := hashDirEntriesExcluding(entriesBefore, "other.bin")
	if err := os.Remove(entryFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, entryFile); err != nil {
		t.Fatal(err)
	}
	entriesAfter, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if hashDirEntries(entriesAfter) == hFullBefore {
		t.Fatal("hashDirEntries did not change when regular file was replaced with symlink")
	}
	if hashDirEntriesExcluding(entriesAfter, "other.bin") == hExclBefore {
		t.Fatal("hashDirEntriesExcluding did not change when regular file was replaced with symlink")
	}

	for _, mode := range []struct {
		name      string
		mainSrc   string
		expectErr bool
		wantAfter string
	}{
		{
			name: "explicit-file",
			mainSrc: `package main
import _ "embed"

//go:embed assets/b.txt
var content string

func main() { print(content) }
`,
			expectErr: true,
		},
		{
			name: "recursive-dir",
			mainSrc: `package main
import "embed"

//go:embed assets
var fs embed.FS

func main() {
	if _, err := fs.ReadFile("assets/b.txt"); err == nil {
		print("present")
		return
	}
	print("absent")
}
`,
			expectErr: false,
			wantAfter: "absent",
		},
	} {
		for _, arm := range []struct {
			name    string
			bypassA bool
		}{
			{name: "A+B", bypassA: false},
			{name: "B-only", bypassA: true},
		} {
			t.Run(mode.name+"/"+arm.name, func(t *testing.T) {
				_, _, preloadExeHits := isolatePreloadTestEnv(t)
				appHits, _ := installPkgGraphHitCounter(t)
				t.Setenv("GOWORK", "off")

				dir := t.TempDir()
				assetsDir := filepath.Join(dir, "assets")
				if err := os.MkdirAll(assetsDir, 0o755); err != nil {
					t.Fatal(err)
				}
				extTarget := filepath.Join(t.TempDir(), "b-real.txt")
				writeFile(t, extTarget, "present")
				writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/embedsym\n\ngo 1.24\n")
				writeFile(t, filepath.Join(assetsDir, "a.txt"), "A")
				bPath := filepath.Join(assetsDir, "b.txt")
				writeFile(t, bPath, "present")
				writeFile(t, filepath.Join(dir, "main.go"), mode.mainSrc)

				out := filepath.Join(dir, "appbin")
				conf1 := NewDefaultConf(ModeBuild)
				conf1.OutFile = out
				if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
					t.Fatalf("build 1 failed: %v", err)
				}
				runAndCheckOutput(t, out, "build1", "present")

				if arm.bypassA {
					_ = os.Remove(out)
				}

				// Replace assets/b.txt with a symlink to identical content.
				if err := os.Remove(bPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(extTarget, bPath); err != nil {
					t.Fatal(err)
				}

				preloadExeHits.Store(0)
				appHits.Store(0)
				conf2 := NewDefaultConf(ModeBuild)
				conf2.OutFile = out
				_, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true})
				if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
					t.Fatalf("expected zero preload/pkggraph hits after regular->symlink swap, got exe=%d app=%d",
						preloadExeHits.Load(), appHits.Load())
				}
				if mode.expectErr {
					if err == nil {
						t.Fatal("expected build error when explicit //go:embed target becomes a symlink, got nil")
					}
					confForce := NewDefaultConf(ModeBuild)
					confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
					confForce.ForceRebuild = true
					if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); forceErr == nil {
						t.Fatal("expected -a build to fail on explicit symlink embed")
					}
				} else {
					if err != nil {
						t.Fatalf("build 2 failed: %v", err)
					}
					runAndCheckOutput(t, out, "build2", mode.wantAfter)
					outForce := filepath.Join(t.TempDir(), "appbin-force")
					confForce := NewDefaultConf(ModeBuild)
					confForce.OutFile = outForce
					confForce.ForceRebuild = true
					if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); forceErr != nil {
						t.Fatalf("-a build failed: %v", forceErr)
					}
					runAndCheckOutput(t, outForce, "force", mode.wantAfter)
				}
			})
		}
	}
}

// TestPreLoadOutputWithToolchainExtNotExcludedAAndB verifies that isGoBuildCandidateFile
// covers all Go toolchain source extensions (including Fortran .f/.F/.for/.f90,
// .hxx, .swig/.swigcxx) for both package discovery and output exclusion, so
// building a pure Go package with -o app.f90 fails on the second build just like -a.
func TestPreLoadOutputWithToolchainExtNotExcludedAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	// Unit check: every Go toolchain recognized extension is flagged for both
	// package discovery (isGoBuildCandidateFile) and output exclusion.
	pkgDir := t.TempDir()
	fakePkg := []*packages.Package{{Dir: pkgDir}}
	for _, ext := range []string{
		".go", ".c", ".cc", ".cpp", ".cxx", ".h", ".hh", ".hpp", ".hxx",
		".m", ".mm", ".f", ".F", ".for", ".f90", ".s", ".S", ".sx",
		".swig", ".swigcxx", ".syso",
	} {
		name := "app" + ext
		if !isGoBuildCandidateFile(name) {
			t.Fatalf("isGoBuildCandidateFile(%q) = false, want true", name)
		}
		if !outputPathMayAffectPackageInputs(filepath.Join(pkgDir, name), fakePkg) {
			t.Fatalf("outputPathMayAffectPackageInputs(%q) = false, want true", name)
		}
	}
	if isGoBuildCandidateFile("app") || outputPathMayAffectPackageInputs(filepath.Join(pkgDir, "app"), fakePkg) {
		t.Fatal("ordinary extensionless executable should remain eligible for output exclusion")
	}

	for _, tc := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			appHits, _ := installPkgGraphHitCounter(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/fortranout\n\ngo 1.24\n")
			mainPath := filepath.Join(dir, "main.go")
			mainSrc := "package main\nfunc main() { print(\"1\") }\n"
			writeFile(t, mainPath, mainSrc)

			out := filepath.Join(dir, "app.f90")
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "1")

			if tc.bypassA {
				writeFile(t, mainPath, mainSrc+"\n// body comment\n")
			}

			// Build 2: app.f90 now exists in package dir -> Go rejects Fortran source in pure Go package.
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			_, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true})
			if err == nil {
				t.Fatalf("%s: expected build error when app.f90 exists in package dir, got nil (exe=%d app=%d)",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}

			// Confirm -a also fails for the same reason.
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a build to fail with app.f90 in package dir", tc.name)
			}
		})
	}
}

// TestPreLoadTwoLocalReplacesOverlappingAmbiguousImportAAndB verifies that when
// a non-overlapping main module (example.org/app) replaces two overlapping
// dependencies (example.org/lib and example.org/lib/sub), adding a conflicting
// package in the second replace target causes A+B and B-only to fall back and
// match -a under both GOWORK=off and single-member go.work. It also verifies
// that nonexistent sentinel replaces (e.g. etcdctl's ./FORBIDDEN_DEPENDENCY) do
// not falsely disable caching while still changing the key if created.
func TestPreLoadTwoLocalReplacesOverlappingAmbiguousImportAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	// Unit check: etcdctl-style sentinel replace (nonexistent ./FORBIDDEN_DEPENDENCY)
	// must remain eligible for fast-path caching, and creating that directory must
	// invalidate the key.
	etcdDir := t.TempDir()
	for _, sub := range []string{"etcdctl", "api", "client/pkg", "client/v3", "pkg"} {
		if err := os.MkdirAll(filepath.Join(etcdDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	etcdGoMod := filepath.Join(etcdDir, "etcdctl", "go.mod")
	writeFile(t, etcdGoMod, `module go.etcd.io/etcd/etcdctl/v3

go 1.24

require (
	go.etcd.io/etcd/api/v3 v3.6.14
	go.etcd.io/etcd/client/pkg/v3 v3.6.14
	go.etcd.io/etcd/client/v3 v3.6.14
	go.etcd.io/etcd/pkg/v3 v3.6.14
)

replace (
	go.etcd.io/etcd/api/v3 => ../api
	go.etcd.io/etcd/client/pkg/v3 => ../client/pkg
	go.etcd.io/etcd/client/v3 => ../client/v3
	go.etcd.io/etcd/pkg/v3 => ../pkg
	go.etcd.io/etcd => ./FORBIDDEN_DEPENDENCY
	go.etcd.io/etcd/v3 => ./FORBIDDEN_DEPENDENCY
)
`)
	var keyBuf1 bytes.Buffer
	etcdModRoot := filepath.Join(etcdDir, "etcdctl")
	if !checkEffectiveGoModNoOverlap(&keyBuf1, etcdModRoot, etcdGoMod, nil) {
		t.Fatal("expected etcdctl-style go.mod with nonexistent sentinel replace to stay eligible for preload caching")
	}
	if !strings.Contains(keyBuf1.String(), "FORBIDDEN_DEPENDENCY") {
		t.Fatalf("expected missing sentinel replace path to be hashed into key, got %q", keyBuf1.String())
	}
	if err := os.MkdirAll(filepath.Join(etcdDir, "etcdctl", "FORBIDDEN_DEPENDENCY"), 0o755); err != nil {
		t.Fatal(err)
	}
	var keyBuf2 bytes.Buffer
	if checkEffectiveGoModNoOverlap(&keyBuf2, etcdModRoot, etcdGoMod, nil) {
		t.Fatal("expected creating sentinel overlapping replace dir to disable preload caching")
	}

	for _, mode := range []struct {
		name    string
		useWork bool
	}{
		{name: "gowork-off", useWork: false},
		{name: "single-member-work", useWork: true},
	} {
		for _, arm := range []struct {
			name    string
			bypassA bool
		}{
			{name: "A+B", bypassA: false},
			{name: "B-only", bypassA: true},
		} {
			t.Run(mode.name+"/"+arm.name, func(t *testing.T) {
				_, _, preloadExeHits := isolatePreloadTestEnv(t)
				appHits, _ := installPkgGraphHitCounter(t)

				wsDir := t.TempDir()
				appDir := filepath.Join(wsDir, "app")
				libDir := filepath.Join(wsDir, "lib")
				libSubDir := filepath.Join(wsDir, "libsub")
				libDepDir := filepath.Join(libDir, "sub", "dep")
				for _, d := range []string{appDir, libDepDir, libSubDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				writeFile(t, filepath.Join(appDir, "go.mod"), `module example.org/app

go 1.24

require (
	example.org/lib v0.0.0
	example.org/lib/sub v0.0.0
)

replace (
	example.org/lib => ../lib
	example.org/lib/sub => ../libsub
)
`)
				writeFile(t, filepath.Join(libDir, "go.mod"), "module example.org/lib\n\ngo 1.24\n")
				writeFile(t, filepath.Join(libSubDir, "go.mod"), "module example.org/lib/sub\n\ngo 1.24\n")
				writeFile(t, filepath.Join(libDepDir, "dep.go"), "package dep\nfunc Msg() string { return \"old\" }\n")
				writeFile(t, filepath.Join(appDir, "main.go"), "package main\nimport \"example.org/lib/sub/dep\"\nfunc main() { print(dep.Msg()) }\n")

				if mode.useWork {
					workPath := filepath.Join(wsDir, "go.work")
					writeFile(t, workPath, "go 1.24\n\nuse ./app\n")
					t.Setenv("GOWORK", workPath)
				} else {
					t.Setenv("GOWORK", "off")
				}

				out := filepath.Join(appDir, "appbin")
				conf1 := NewDefaultConf(ModeBuild)
				conf1.OutFile = out
				if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
					t.Fatalf("build 1 failed: %v", err)
				}
				runAndCheckOutput(t, out, "build1", "old")

				if arm.bypassA {
					_ = os.Remove(out)
				}

				// Create conflicting package in ../libsub/dep without changing go.mod or go.work.
				subDepDir := filepath.Join(libSubDir, "dep")
				if err := os.MkdirAll(subDepDir, 0o755); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(subDepDir, "dep.go"), "package dep\nfunc Msg() string { return \"dup\" }\n")

				preloadExeHits.Store(0)
				appHits.Store(0)
				conf2 := NewDefaultConf(ModeBuild)
				conf2.OutFile = out
				_, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true})
				if err == nil {
					t.Fatalf("expected ambiguous import error, got nil (exe=%d app=%d)", preloadExeHits.Load(), appHits.Load())
				}
				if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
					t.Fatalf("expected zero preload/pkggraph hits, got exe=%d app=%d", preloadExeHits.Load(), appHits.Load())
				}

				// Confirm -a also fails with ambiguous import.
				confForce := NewDefaultConf(ModeBuild)
				confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
				confForce.ForceRebuild = true
				if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); forceErr == nil {
					t.Fatal("expected -a build to fail with ambiguous import")
				}
			})
		}
	}
}

// TestPreLoadTestFileHeaderChangeInvalidatesButBodyEditReusesAAndB verifies
// that editing only a *_test.go function body preserves Commit A and Commit B
// reuse on ordinary builds, while changing its package declaration or flipping
// its build constraint invalidates both A and B to match -a.
func TestPreLoadTestFileHeaderChangeInvalidatesButBodyEditReusesAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	for _, tc := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, goCount, resetGo := setupCountingGoWrapper(t)
			_, llvmCount, preloadExeHits := isolatePreloadTestEnv(t)
			appHits, _ := installPkgGraphHitCounter(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/testheader\n\ngo 1.24\n")
			writeFile(t, filepath.Join(dir, "main.go"), "package main\nfunc main() { print(\"1\") }\n")
			testPath := filepath.Join(dir, "main_test.go")
			writeFile(t, testPath, "package main_test\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { _ = 1 }\n")

			out := filepath.Join(dir, "appbin")
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "1")

			// 1. Body-only edit in main_test.go must preserve A (or B-only) cache reuse.
			writeFile(t, testPath, "package main_test\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { _ = 2 }\n")
			if tc.bypassA {
				_ = os.Remove(out)
			}
			resetGo()
			llvmCount.Store(0)
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("body-only test edit failed: %v", err)
			}
			if tc.bypassA {
				if appHits.Load() != 1 || goCount() != 0 {
					t.Fatalf("B-only body edit: expected app pkggraph hit with 0 go calls, got appHits=%d go=%d", appHits.Load(), goCount())
				}
			} else {
				if preloadExeHits.Load() != 1 || llvmCount.Load() != 0 || goCount() != 0 {
					t.Fatalf("A+B body edit: expected preload exe hit with 0 llvm and 0 go calls, got exe=%d llvm=%d go=%d",
						preloadExeHits.Load(), llvmCount.Load(), goCount())
				}
			}
			runAndCheckOutput(t, out, "body-edit", "1")

			// 2. Changing package main_test -> package unrelated must invalidate A and B and fail like -a.
			writeFile(t, testPath, "package unrelated\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { _ = 2 }\n")
			if tc.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf3 := NewDefaultConf(ModeBuild)
			conf3.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf3, artifactOnly: true}); err == nil {
				t.Fatalf("%s: expected build error after changing main_test.go to package unrelated (exe=%d app=%d)",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}

			// Confirm -a also fails.
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a build to fail on package unrelated in main_test.go", tc.name)
			}

			// 3. Equal-length + restored-mtime build-tag flip (!darwin -> darwin)
			//    on an ignored main_test.go with package unrelated must also invalidate.
			ignoredSrc := "//go:build !darwin\n\npackage unrelated\n"
			activeSrc := "//go:build  darwin\n\npackage unrelated\n"
			writeFile(t, testPath, ignoredSrc)
			conf4 := NewDefaultConf(ModeBuild)
			conf4.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf4, artifactOnly: true}); err != nil {
				t.Fatalf("ignored unrelated test build failed: %v", err)
			}
			runAndCheckOutput(t, out, "ignored-unrelated", "1")
			st, err := os.Stat(testPath)
			if err != nil {
				t.Fatal(err)
			}
			origMod := st.ModTime()
			writeFile(t, testPath, activeSrc)
			if err := os.Chtimes(testPath, origMod, origMod); err != nil {
				t.Fatal(err)
			}
			if tc.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf5 := NewDefaultConf(ModeBuild)
			conf5.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf5, artifactOnly: true}); err == nil {
				t.Fatalf("%s: expected build error after equal-length mtime-preserved build-tag flip on main_test.go (exe=%d app=%d)",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits after tag flip, got exe=%d app=%d",
					tc.name, preloadExeHits.Load(), appHits.Load())
			}
		})
	}
}

func TestPreLoadModfileSubdirRelativeReplaceOverlappingAmbiguousImportAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	// Unit check: with -modfile=config/dev.mod, relative replace => ../lib must
	// resolve against the main module root (where go.mod lives), not config/.
	unitRoot := t.TempDir()
	unitApp := filepath.Join(unitRoot, "app")
	unitLib := filepath.Join(unitRoot, "lib")
	unitLibSub := filepath.Join(unitRoot, "libsub")
	for _, d := range []string{filepath.Join(unitApp, "config"), unitLib, unitLibSub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(unitApp, "go.mod"), "module example.org/app\n\ngo 1.24\n")
	unitDevMod := filepath.Join(unitApp, "config", "dev.mod")
	writeFile(t, unitDevMod, `module example.org/app

go 1.24

require (
	example.org/lib v0.0.0
	example.org/lib/sub v0.0.0
)

replace (
	example.org/lib => ../lib
	example.org/lib/sub => ../libsub
)
`)
	var unitKey bytes.Buffer
	if checkEffectiveGoModNoOverlap(&unitKey, unitApp, unitDevMod, nil) {
		t.Fatalf("expected overlapping relative replaces in config/dev.mod resolved from main module root to disable caching (buf=%q)", unitKey.String())
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			libDir := filepath.Join(root, "lib")
			libSubDir := filepath.Join(root, "libsub")
			for _, d := range []string{
				filepath.Join(appDir, "config"),
				filepath.Join(libDir, "sub", "dep"),
				libSubDir,
			} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			writeFile(t, filepath.Join(libDir, "go.mod"), "module example.org/lib\n\ngo 1.24\n")
			writeFile(t, filepath.Join(libDir, "sub", "dep", "dep.go"), "package dep\n\nconst Value = \"old\"\n")

			writeFile(t, filepath.Join(libSubDir, "go.mod"), "module example.org/lib/sub\n\ngo 1.24\n")
			writeFile(t, filepath.Join(libSubDir, "placeholder.go"), "package sub\n")

			writeFile(t, filepath.Join(appDir, "go.mod"), "module example.org/app\n\ngo 1.24\n")
			writeFile(t, filepath.Join(appDir, "config", "dev.mod"), `module example.org/app

go 1.24

require (
	example.org/lib v0.0.0
	example.org/lib/sub v0.0.0
)

replace (
	example.org/lib => ../lib
	example.org/lib/sub => ../libsub
)
`)
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/lib/sub/dep"

func main() {
	print(dep.Value)
}
`)

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			conf1.GoBuildFlags = []string{"-modfile=config/dev.mod"}
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "old")

			// Add the overlapping package in libsub so example.org/lib/sub/dep is ambiguous.
			if err := os.MkdirAll(filepath.Join(libSubDir, "dep"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(libSubDir, "dep", "dep.go"), "package dep\n\nconst Value = \"new\"\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			conf2.GoBuildFlags = []string{"-modfile=config/dev.mod"}
			_, err2 := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true})
			if err2 == nil {
				t.Fatalf("%s: expected ambiguous import error under -modfile=config/dev.mod (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.GoBuildFlags = []string{"-modfile=config/dev.mod"}
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a to fail with ambiguous import", arm.name)
			}
		})
	}
}

func createFileGoProxyModule(t *testing.T, proxyDir, modPath, version string, files map[string]string) {
	t.Helper()
	vDir := filepath.Join(proxyDir, filepath.FromSlash(modPath), "@v")
	if err := os.MkdirAll(vDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(vDir, "list"), version+"\n")
	writeFile(t, filepath.Join(vDir, version+".info"), `{"Version":"`+version+`","Time":"2026-01-01T00:00:00Z"}`)
	goModContent, ok := files["go.mod"]
	if !ok {
		goModContent = "module " + modPath + "\n\ngo 1.24\n"
		files["go.mod"] = goModContent
	}
	writeFile(t, filepath.Join(vDir, version+".mod"), goModContent)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for rel, content := range files {
		w, err := zw.Create(modPath + "@" + version + "/" + rel)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vDir, version+".zip"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPreLoadModfileDerivedSumFileInvalidatesAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	// Unit check: derived .sum path and missing vs empty vs populated distinction.
	unitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(unitDir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(unitDir, "go.mod"), "module example.org/app\n\ngo 1.24\n")
	devMod := filepath.Join(unitDir, "config", "dev.mod")
	devSum := filepath.Join(unitDir, "config", "dev.sum")
	writeFile(t, devMod, "module example.org/app\n\ngo 1.24\n")
	if got := modSumFilePath(devMod); got != devSum {
		t.Fatalf("modSumFilePath(%q) = %q, want %q", devMod, got, devSum)
	}
	cmdEnv := commandEnv{dir: unitDir, environ: []string{"GOWORK=off"}}
	flags := []string{"-modfile=config/dev.mod"}
	var kMissing, kEmpty, kPopulated bytes.Buffer
	if !recordModuleAndWorkspaceContext(&kMissing, unitDir, cmdEnv, flags, flags, sourceGoConfig{}, nil) {
		t.Fatal("expected missing dev.sum context to succeed")
	}
	writeFile(t, devSum, "")
	if !recordModuleAndWorkspaceContext(&kEmpty, unitDir, cmdEnv, flags, flags, sourceGoConfig{}, nil) {
		t.Fatal("expected empty dev.sum context to succeed")
	}
	writeFile(t, devSum, "example.org/extmod v1.2.3 h1:abc=\n")
	if !recordModuleAndWorkspaceContext(&kPopulated, unitDir, cmdEnv, flags, flags, sourceGoConfig{}, nil) {
		t.Fatal("expected populated dev.sum context to succeed")
	}
	if kMissing.String() == kEmpty.String() || kEmpty.String() == kPopulated.String() || kMissing.String() == kPopulated.String() {
		t.Fatalf("expected missing/empty/populated dev.sum keys to all differ:\nmissing=%q\nempty=%q\npopulated=%q",
			kMissing.String(), kEmpty.String(), kPopulated.String())
	}

	proxyDir := t.TempDir()
	createFileGoProxyModule(t, proxyDir, "example.org/extmod", "v1.2.3", map[string]string{
		"go.mod": "module example.org/extmod\n\ngo 1.24\n",
		"ext.go": "package extmod\n\nconst Version = \"v1.2.3\"\n",
	})
	proxyURL := "file://" + filepath.ToSlash(proxyDir)

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			modCache := t.TempDir()
			t.Cleanup(func() {
				_ = filepath.WalkDir(modCache, func(p string, d os.DirEntry, err error) error {
					if err == nil {
						_ = os.Chmod(p, 0o700)
					}
					return nil
				})
			})
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")
			t.Setenv("GOPROXY", proxyURL)
			t.Setenv("GOSUMDB", "off")
			t.Setenv("GOMODCACHE", modCache)

			appDir := t.TempDir()
			writeFile(t, filepath.Join(appDir, "go.mod"), "module example.org/app\n\ngo 1.24\n")
			writeFile(t, filepath.Join(appDir, "dev.mod"), "module example.org/app\n\ngo 1.24\n\nrequire example.org/extmod v1.2.3\n")
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/extmod"

func main() {
	print(extmod.Version)
}
`)
			// Populate dev.sum using the real go toolchain against the local file proxy.
			tidyCmd := exec.Command("go", "mod", "tidy", "-modfile=dev.mod")
			tidyCmd.Dir = appDir
			tidyCmd.Env = os.Environ()
			if tidyOut, err := tidyCmd.CombinedOutput(); err != nil {
				t.Fatalf("go mod tidy -modfile=dev.mod failed: %v\n%s", err, tidyOut)
			}
			devSumPath := filepath.Join(appDir, "dev.sum")
			origSum, err := os.ReadFile(devSumPath)
			if err != nil || len(bytes.TrimSpace(origSum)) == 0 {
				t.Fatalf("expected non-empty dev.sum after tidy, err=%v content=%q", err, string(origSum))
			}

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")
			buildFlags := []string{"-mod=readonly", "-modfile=dev.mod"}

			// Build 1: warm caches.
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			conf1.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "v1.2.3")

			// Build 2: unchanged dev.sum hits A or B cleanly.
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			conf2.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("build 2 warm hit failed: %v", err)
			}
			runAndCheckOutput(t, out, "build2", "v1.2.3")
			if arm.bypassA {
				if appHits.Load() != 1 {
					t.Fatalf("B-only: expected 1 pkggraph hit before emptying dev.sum, got %d", appHits.Load())
				}
			} else if preloadExeHits.Load() != 1 {
				t.Fatalf("A+B: expected 1 preload exe hit before emptying dev.sum, got %d", preloadExeHits.Load())
			}

			// Empty dev.sum: both A and B must miss and fail like -a.
			writeFile(t, devSumPath, "")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf3 := NewDefaultConf(ModeBuild)
			conf3.OutFile = out
			conf3.GoBuildFlags = buildFlags
			_, err3 := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf3, artifactOnly: true})
			if err3 == nil {
				t.Fatalf("%s: expected missing go.sum entry error after emptying dev.sum (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero hits after emptying dev.sum, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			// Confirm -a also fails with missing go.sum entry.
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.GoBuildFlags = buildFlags
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a to fail with missing go.sum entry", arm.name)
			}

			// Delete dev.sum completely: must also invalidate and fail like -a.
			if err := os.Remove(devSumPath); err != nil {
				t.Fatal(err)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf4 := NewDefaultConf(ModeBuild)
			conf4.OutFile = out
			conf4.GoBuildFlags = buildFlags
			if _, err4 := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf4, artifactOnly: true}); err4 == nil {
				t.Fatalf("%s: expected missing go.sum entry error after deleting dev.sum (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero hits after deleting dev.sum, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
		})
	}
}

func TestPreLoadMidBuildTestFileImportCAbandonsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/testcgo\n\ngo 1.24\n")
			mainPath := filepath.Join(dir, "main.go")
			testPath := filepath.Join(dir, "main_test.go")
			writeFile(t, mainPath, "package main\n\nfunc main() {\n\tprint(42)\n}\n")
			writeFile(t, testPath, "package main\n\nfunc TestValue() {\n\t_ = 1\n}\n")

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			// 1. Warm up project.
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "42")

			// 2. Verify normal test function body edit still reuses cache fast path.
			writeFile(t, testPath, "package main\n\nfunc TestValue() {\n\t_ = 2\n}\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			confBody := NewDefaultConf(ModeBuild)
			confBody.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confBody, artifactOnly: true}); err != nil {
				t.Fatalf("body-edit warm build failed: %v", err)
			}
			runAndCheckOutput(t, out, "body-edit", "42")
			if arm.bypassA {
				if appHits.Load() != 1 {
					t.Fatalf("B-only: expected 1 pkggraph hit on test body edit, got %d", appHits.Load())
				}
			} else if preloadExeHits.Load() != 1 {
				t.Fatalf("A+B: expected 1 preload exe hit on test body edit, got %d", preloadExeHits.Load())
			}

			// 3. Trigger a package-graph rebuild (header change in main.go) and
			//    inject `import "C"` into main_test.go AFTER package discovery
			//    finishes and BEFORE saveCachedPkgGraph / capturePreLoadExecutable.
			writeFile(t, mainPath, "package main\n\nimport _ \"runtime\"\n\nfunc main() {\n\tprint(42)\n}\n")
			var injected atomic.Bool
			oldSaveHook := preloadPkgGraphBeforeSaveHook
			preloadPkgGraphBeforeSaveHook = func(prefix string) {
				if prefix == "pkggraph" && injected.CompareAndSwap(false, true) {
					writeFile(t, testPath, "package main\n\nimport \"C\"\n\nfunc TestValue() {\n\t_ = 2\n}\n")
				}
			}
			t.Cleanup(func() { preloadPkgGraphBeforeSaveHook = oldSaveHook })

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("build 2 failed: %v", err)
			}
			preloadPkgGraphBeforeSaveHook = oldSaveHook
			if !injected.Load() {
				t.Fatal("expected preloadPkgGraphBeforeSaveHook to fire during pkggraph rebuild")
			}

			// 4. Without further edits, both A and B must fail with cgo-in-test error, matching -a.
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf3 := NewDefaultConf(ModeBuild)
			conf3.OutFile = out
			_, err3 := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf3, artifactOnly: true})
			if err3 == nil {
				t.Fatalf("%s: expected cgo-in-test error after mid-build import \"C\" in main_test.go (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if !strings.Contains(err3.Error(), "use of cgo in test") {
				t.Fatalf("%s: expected 'use of cgo in test' error, got: %v", arm.name, err3)
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			// Confirm -a also fails with use of cgo in test.
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); forceErr == nil || !strings.Contains(forceErr.Error(), "use of cgo in test") {
				t.Fatalf("%s: expected -a to fail with 'use of cgo in test', got: %v", arm.name, forceErr)
			}
		})
	}
}

func TestPreLoadUnusedLocalReplaceGoModChangeAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	proxyDir := t.TempDir()
	createFileGoProxyModule(t, proxyDir, "example.org/value", "v1.0.0", map[string]string{
		"go.mod":   "module example.org/value\n\ngo 1.16\n",
		"value.go": "package value\n\nconst Version = \"v1.0.0\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/value", "v1.1.0", map[string]string{
		"go.mod":   "module example.org/value\n\ngo 1.16\n",
		"value.go": "package value\n\nconst Version = \"v1.1.0\"\n",
	})
	writeFile(t, filepath.Join(proxyDir, "example.org", "value", "@v", "list"), "v1.0.0\nv1.1.0\n")
	proxyURL := "file://" + filepath.ToSlash(proxyDir)

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			modCache := t.TempDir()
			t.Cleanup(func() {
				_ = filepath.WalkDir(modCache, func(p string, d os.DirEntry, err error) error {
					if err == nil {
						_ = os.Chmod(p, 0o700)
					}
					return nil
				})
			})
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")
			t.Setenv("GOPROXY", proxyURL)
			t.Setenv("GOSUMDB", "off")
			t.Setenv("GOMODCACHE", modCache)

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			pinDir := filepath.Join(root, "pin")
			for _, d := range []string{appDir, pinDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			// example.org/pin is never imported by app, but its go.mod participates
			// in MVS under go 1.16 + -mod=mod via local replace.
			pinGoMod := filepath.Join(pinDir, "go.mod")
			writeFile(t, pinGoMod, "module example.org/pin\n\ngo 1.16\n\nrequire example.org/value v1.0.0\n")
			writeFile(t, filepath.Join(pinDir, "pin.go"), "package pin\n")

			writeFile(t, filepath.Join(appDir, "go.mod"), `module example.org/app

go 1.16

require (
	example.org/pin v0.0.0
	example.org/value v1.0.0
)

replace example.org/pin => ../pin
`)
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/value"

func main() {
	print(value.Version)
}
`)
			// Stabilize app/go.mod and app/go.sum before warming caches so build 1's
			// -mod=mod does not rewrite go.mod/go.sum mid-build.
			prepCmd := exec.Command("go", "list", "-mod=mod", ".")
			prepCmd.Dir = appDir
			prepCmd.Env = os.Environ()
			if prepOut, err := prepCmd.CombinedOutput(); err != nil {
				t.Fatalf("go list -mod=mod failed: %v\n%s", err, prepOut)
			}

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")
			buildFlags := []string{"-mod=mod"}

			// 1. Warm build produces v1.0.0.
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			conf1.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "v1.0.0")

			// 2. Unchanged warm build hits A or B cleanly.
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			conf2.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("build 2 warm hit failed: %v", err)
			}
			runAndCheckOutput(t, out, "build2", "v1.0.0")
			if arm.bypassA {
				if appHits.Load() != 1 {
					t.Fatalf("B-only: expected 1 pkggraph hit before pin/go.mod edit, got %d", appHits.Load())
				}
			} else if preloadExeHits.Load() != 1 {
				t.Fatalf("A+B: expected 1 preload exe hit before pin/go.mod edit, got %d", preloadExeHits.Load())
			}

			// 3. Edit ONLY pin/go.mod to bump example.org/value from v1.0.0 to v1.1.0.
			writeFile(t, pinGoMod, "module example.org/pin\n\ngo 1.16\n\nrequire example.org/value v1.1.0\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf3 := NewDefaultConf(ModeBuild)
			conf3.OutFile = out
			conf3.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf3, artifactOnly: true}); err != nil {
				t.Fatalf("%s: build after pin/go.mod edit failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "after-pin-bump", "v1.1.0")
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits after pin/go.mod edit, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			// 4. Confirm -a also outputs v1.1.0.
			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.GoBuildFlags = buildFlags
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("%s: -a build failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, outForce, "force", "v1.1.0")
		})
	}
}

func TestPreLoadUserOverlayGoModOverlappingReplaceAmbiguousImportAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			libDir := filepath.Join(root, "lib")
			libSubDir := filepath.Join(root, "libsub")
			ovDir := filepath.Join(root, "overlay")
			for _, d := range []string{
				appDir,
				filepath.Join(libDir, "sub", "dep"),
				libSubDir,
				ovDir,
			} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			writeFile(t, filepath.Join(libDir, "go.mod"), "module example.org/lib\n\ngo 1.24\n")
			writeFile(t, filepath.Join(libDir, "sub", "dep", "dep.go"), "package dep\n\nconst Value = \"old\"\n")

			writeFile(t, filepath.Join(libSubDir, "go.mod"), "module example.org/lib/sub\n\ngo 1.24\n")
			writeFile(t, filepath.Join(libSubDir, "placeholder.go"), "package sub\n")

			// On-disk go.mod has NO replaces; the overlapping local replaces exist
			// only in the user -overlay replacement for go.mod.
			diskGoMod := filepath.Join(appDir, "go.mod")
			writeFile(t, diskGoMod, "module example.org/app\n\ngo 1.24\n")
			ovGoMod := filepath.Join(ovDir, "go.mod")
			writeFile(t, ovGoMod, `module example.org/app

go 1.24

require (
	example.org/lib v0.0.0
	example.org/lib/sub v0.0.0
)

replace (
	example.org/lib => ../lib
	example.org/lib/sub => ../libsub
)
`)
			ovJSONBytes, err := json.Marshal(struct {
				Replace map[string]string
			}{
				Replace: map[string]string{diskGoMod: ovGoMod},
			})
			if err != nil {
				t.Fatal(err)
			}
			ovJSONPath := filepath.Join(ovDir, "overlay.json")
			writeFile(t, ovJSONPath, string(ovJSONBytes))

			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/lib/sub/dep"

func main() {
	print(dep.Value)
}
`)

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")
			buildFlags := []string{"-overlay=" + ovJSONPath}

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			conf1.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "old")

			// Introduce the ambiguous package in ../libsub/dep without changing diskGoMod or overlay.
			if err := os.MkdirAll(filepath.Join(libSubDir, "dep"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(libSubDir, "dep", "dep.go"), "package dep\n\nconst Value = \"new\"\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			conf2.GoBuildFlags = buildFlags
			if _, err2 := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err2 == nil {
				t.Fatalf("%s: expected ambiguous import error with user -overlay go.mod (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.GoBuildFlags = buildFlags
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a to fail with ambiguous import", arm.name)
			}
		})
	}
}

func TestPreLoadMidBuildTestFileInvalidImportPathAbandonsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	// Unit check on isValidGoImportPath matching cmd/go/internal/modindex.isValidImport.
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"fmt", true},
		{"example.org/foo/bar", true},
		{"./rel", true},
		{"", false},
		{"bad path", false},
		{"bad!path", false},
		{"a\tb", false},
	} {
		if got := isValidGoImportPath(tc.path); got != tc.want {
			t.Fatalf("isValidGoImportPath(%q) = %t, want %t", tc.path, got, tc.want)
		}
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/testbadimp\n\ngo 1.24\n")
			mainPath := filepath.Join(dir, "main.go")
			testPath := filepath.Join(dir, "main_test.go")
			writeFile(t, mainPath, "package main\n\nfunc main() {\n\tprint(42)\n}\n")
			writeFile(t, testPath, "package main\n\nfunc TestValue() {\n\t_ = 1\n}\n")

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			// 1. Warm up project.
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "42")

			// 2. Verify test body edit continues reusing cache fast path.
			writeFile(t, testPath, "package main\n\nfunc TestValue() {\n\t_ = 2\n}\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			confBody := NewDefaultConf(ModeBuild)
			confBody.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confBody, artifactOnly: true}); err != nil {
				t.Fatalf("body-edit warm build failed: %v", err)
			}
			runAndCheckOutput(t, out, "body-edit", "42")
			if arm.bypassA {
				if appHits.Load() != 1 {
					t.Fatalf("B-only: expected 1 pkggraph hit on test body edit, got %d", appHits.Load())
				}
			} else if preloadExeHits.Load() != 1 {
				t.Fatalf("A+B: expected 1 preload exe hit on test body edit, got %d", preloadExeHits.Load())
			}

			// 3. Trigger pkg-graph rebuild and inject `import "bad path"` into
			//    main_test.go after go list returns and before saveCachedPkgGraph.
			writeFile(t, mainPath, "package main\n\nimport _ \"runtime\"\n\nfunc main() {\n\tprint(42)\n}\n")
			var injected atomic.Bool
			oldSaveHook := preloadPkgGraphBeforeSaveHook
			preloadPkgGraphBeforeSaveHook = func(prefix string) {
				if prefix == "pkggraph" && injected.CompareAndSwap(false, true) {
					writeFile(t, testPath, "package main\n\nimport \"bad path\"\n\nfunc TestValue() {\n\t_ = 2\n}\n")
				}
			}
			t.Cleanup(func() { preloadPkgGraphBeforeSaveHook = oldSaveHook })

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("build 2 failed: %v", err)
			}
			preloadPkgGraphBeforeSaveHook = oldSaveHook
			if !injected.Load() {
				t.Fatal("expected preloadPkgGraphBeforeSaveHook to fire during pkggraph rebuild")
			}

			// 4. Subsequent build (no further edits) must fail like -a with invalid import path.
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf3 := NewDefaultConf(ModeBuild)
			conf3.OutFile = out
			_, err3 := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf3, artifactOnly: true})
			if err3 == nil {
				t.Fatalf("%s: expected invalid import path error after mid-build bad test import (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if !strings.Contains(err3.Error(), "invalid import path") {
				t.Fatalf("%s: expected 'invalid import path' error, got: %v", arm.name, err3)
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); forceErr == nil || !strings.Contains(forceErr.Error(), "invalid import path") {
				t.Fatalf("%s: expected -a to fail with 'invalid import path', got: %v", arm.name, forceErr)
			}
		})
	}
}

func TestPreLoadLocalReplaceOverlapsTransitiveDepAmbiguousImportAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	proxyDir := t.TempDir()
	createFileGoProxyModule(t, proxyDir, "example.org/base/sub", "v1.0.0", map[string]string{
		"go.mod":     "module example.org/base/sub\n\ngo 1.16\n",
		"dep/dep.go": "package dep\n\nconst Value = \"old\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/bridge", "v1.0.0", map[string]string{
		"go.mod":    "module example.org/bridge\n\ngo 1.16\n\nrequire example.org/base/sub v1.0.0\n",
		"bridge.go": "package bridge\n\nimport \"example.org/base/sub/dep\"\n\nfunc Value() string { return dep.Value }\n",
	})
	proxyURL := "file://" + filepath.ToSlash(proxyDir)

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			modCache := t.TempDir()
			t.Cleanup(func() {
				_ = filepath.WalkDir(modCache, func(p string, d os.DirEntry, err error) error {
					if err == nil {
						_ = os.Chmod(p, 0o700)
					}
					return nil
				})
			})
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")
			t.Setenv("GOPROXY", proxyURL)
			t.Setenv("GOSUMDB", "off")
			t.Setenv("GOMODCACHE", modCache)

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			baseDir := filepath.Join(root, "base")
			for _, d := range []string{appDir, baseDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			writeFile(t, filepath.Join(baseDir, "go.mod"), "module example.org/base\n\ngo 1.16\n")
			writeFile(t, filepath.Join(baseDir, "placeholder.go"), "package base\n")

			// In go 1.16, app/go.mod requires only example.org/bridge (not transitive
			// example.org/base/sub), while locally replacing example.org/base.
			appGoMod := filepath.Join(appDir, "go.mod")
			writeFile(t, appGoMod, `module example.org/app

go 1.16

require (
	example.org/base v0.0.0
	example.org/bridge v1.0.0
)

replace example.org/base => ../base
`)
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/bridge"

func main() {
	print(bridge.Value())
}
`)
			// Populate go.sum while keeping example.org/base/sub absent from app/go.mod.
			prepCmd := exec.Command("go", "list", "-mod=mod", ".")
			prepCmd.Dir = appDir
			prepCmd.Env = os.Environ()
			if prepOut, err := prepCmd.CombinedOutput(); err != nil {
				t.Fatalf("go list -mod=mod failed: %v\n%s", err, prepOut)
			}
			modBytes, err := os.ReadFile(appGoMod)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(modBytes), "example.org/base/sub") {
				t.Fatalf("expected example.org/base/sub to remain a transitive dep absent from app/go.mod, got:\n%s", string(modBytes))
			}

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")
			buildFlags := []string{"-mod=readonly"}

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			conf1.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "old")

			// Add sub/dep inside local ../base without touching any go.mod.
			if err := os.MkdirAll(filepath.Join(baseDir, "sub", "dep"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(baseDir, "sub", "dep", "dep.go"), "package dep\n\nconst Value = \"new\"\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			conf2.GoBuildFlags = buildFlags
			if _, err2 := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err2 == nil {
				t.Fatalf("%s: expected ambiguous import error when local replace overlaps transitive dep (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.GoBuildFlags = buildFlags
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a to fail with ambiguous import", arm.name)
			}
		})
	}
}

func TestPreLoadGoEnvWorkspaceOverlappingAmbiguousImportAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			subDir := filepath.Join(root, "sub")
			workDir := filepath.Join(root, "ws")
			for _, d := range []string{
				filepath.Join(appDir, "sub", "dep"),
				subDir,
				workDir,
			} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			writeFile(t, filepath.Join(appDir, "go.mod"), "module example.org/root\n\ngo 1.24\n")
			writeFile(t, filepath.Join(appDir, "sub", "dep", "dep.go"), "package dep\n\nconst Value = \"old\"\n")
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/root/sub/dep"

func main() {
	print(dep.Value)
}
`)

			writeFile(t, filepath.Join(subDir, "go.mod"), "module example.org/root/sub\n\ngo 1.24\n")
			writeFile(t, filepath.Join(subDir, "placeholder.go"), "package sub\n")

			workFile := filepath.Join(workDir, "go.work")
			writeFile(t, workFile, "go 1.24\n\nuse (\n\t../app\n\t../sub\n)\n")

			// Configure GOWORK solely via GOENV (not process GOWORK or upward go.work).
			goEnvFile := filepath.Join(root, "go.env")
			writeFile(t, goEnvFile, "GOWORK="+workFile+"\n")
			t.Setenv("GOWORK", "")
			t.Setenv("GOENV", goEnvFile)

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "old")

			// Add conflicting dep package in second workspace member.
			if err := os.MkdirAll(filepath.Join(subDir, "dep"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(subDir, "dep", "dep.go"), "package dep\n\nconst Value = \"new\"\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err2 := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err2 == nil {
				t.Fatalf("%s: expected ambiguous import error with GOWORK from GOENV (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a to fail with ambiguous import", arm.name)
			}
		})
	}
}

func TestPreLoadUserOverlayCustomNamedGoWorkAmbiguousImportAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			subDir := filepath.Join(root, "sub")
			ovDir := filepath.Join(root, "overlay")
			for _, d := range []string{
				filepath.Join(appDir, "sub", "dep"),
				subDir,
				ovDir,
			} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			writeFile(t, filepath.Join(appDir, "go.mod"), "module example.org/root\n\ngo 1.24\n")
			writeFile(t, filepath.Join(appDir, "sub", "dep", "dep.go"), "package dep\n\nconst Value = \"old\"\n")
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/root/sub/dep"

func main() {
	print(dep.Value)
}
`)

			writeFile(t, filepath.Join(subDir, "go.mod"), "module example.org/root/sub\n\ngo 1.24\n")
			writeFile(t, filepath.Join(subDir, "placeholder.go"), "package sub\n")

			// Active workspace file has a custom name without a .work extension.
			workConfig := filepath.Join(root, "workspace-config")
			writeFile(t, workConfig, "go 1.24\n\nuse ./app\n")
			ovWorkConfig := filepath.Join(ovDir, "workspace-config-overlaid")
			writeFile(t, ovWorkConfig, "go 1.24\n\nuse (\n\t./app\n\t./sub\n)\n")

			ovJSONBytes, err := json.Marshal(struct {
				Replace map[string]string
			}{
				Replace: map[string]string{workConfig: ovWorkConfig},
			})
			if err != nil {
				t.Fatal(err)
			}
			ovJSONPath := filepath.Join(ovDir, "overlay.json")
			writeFile(t, ovJSONPath, string(ovJSONBytes))

			t.Setenv("GOWORK", workConfig)

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")
			buildFlags := []string{"-overlay=" + ovJSONPath}

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			conf1.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "old")

			if err := os.MkdirAll(filepath.Join(subDir, "dep"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(subDir, "dep", "dep.go"), "package dep\n\nconst Value = \"new\"\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			conf2.GoBuildFlags = buildFlags
			if _, err2 := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err2 == nil {
				t.Fatalf("%s: expected ambiguous import error when user -overlay replaces custom-named GOWORK (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.GoBuildFlags = buildFlags
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a to fail with ambiguous import", arm.name)
			}
		})
	}
}

func TestPreLoadUserOverlayDuplicateNormalizedPathsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/ovdup\n\ngo 1.24\n")
			writeFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() {\n\tprint(42)\n}\n")
			backing := filepath.Join(dir, "backing.txt")
			writeFile(t, backing, "hello\n")

			ovJSONPath := filepath.Join(dir, "overlay.json")
			writeOverlay := func(m map[string]string) {
				b, err := json.Marshal(struct{ Replace map[string]string }{Replace: m})
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, ovJSONPath, string(b))
			}
			writeOverlay(map[string]string{"noop.txt": backing})

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")
			buildFlags := []string{"-overlay=" + ovJSONPath}

			// 1. Warm up with valid single-entry overlay.
			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			conf1.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "42")

			// 2. Confirm warm hit on unchanged valid overlay.
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			conf2.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("build 2 warm hit failed: %v", err)
			}
			runAndCheckOutput(t, out, "build2", "42")
			if arm.bypassA {
				if appHits.Load() != 1 {
					t.Fatalf("B-only: expected 1 pkggraph hit before duplicate overlay entry, got %d", appHits.Load())
				}
			} else if preloadExeHits.Load() != 1 {
				t.Fatalf("A+B: expected 1 preload exe hit before duplicate overlay entry, got %d", preloadExeHits.Load())
			}

			// 3. Add duplicate normalized logical path ./noop.txt pointing to the same file.
			writeOverlay(map[string]string{
				"noop.txt":   backing,
				"./noop.txt": backing,
			})
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf3 := NewDefaultConf(ModeBuild)
			conf3.OutFile = out
			conf3.GoBuildFlags = buildFlags
			_, err3 := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf3, artifactOnly: true})
			if err3 == nil {
				t.Fatalf("%s: expected duplicate overlay paths error (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if !strings.Contains(err3.Error(), "duplicate paths") {
				t.Fatalf("%s: expected 'duplicate paths' error, got: %v", arm.name, err3)
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits on duplicate overlay, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			// Confirm -a also fails with duplicate paths.
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.GoBuildFlags = buildFlags
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); forceErr == nil || !strings.Contains(forceErr.Error(), "duplicate paths") {
				t.Fatalf("%s: expected -a to fail with 'duplicate paths', got: %v", arm.name, forceErr)
			}
		})
	}
}

func TestPreLoadGoPathMultiDirShadowingBypassesAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)

			root := t.TempDir()
			first := filepath.Join(root, "first")
			second := filepath.Join(root, "second")
			appDir := filepath.Join(first, "src", "app")
			secondDepDir := filepath.Join(second, "src", "dep")
			for _, d := range []string{appDir, secondDepDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			writeFile(t, filepath.Join(secondDepDir, "dep.go"), "package dep\n\nconst Value = \"old\"\n")
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "dep"

func main() {
	print(dep.Value)
}
`)

			t.Setenv("GO111MODULE", "off")
			t.Setenv("GOWORK", "off")
			t.Setenv("GOPATH", first+string(os.PathListSeparator)+second)

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "old")

			// Add higher-priority shadowing package in first/src/dep.
			firstDepDir := filepath.Join(first, "src", "dep")
			if err := os.MkdirAll(firstDepDir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(firstDepDir, "dep.go"), "package dep\n\nconst Value = \"new\"\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("%s: build 2 failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "build2", "new")
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits in GOPATH mode, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("%s: -a build failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, outForce, "force", "new")
		})
	}
}

func TestPreLoadLocalModuleOverlapsStdlibPackageAmbiguousImportAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "go.mod"), "module text\n\ngo 1.24\n")
			writeFile(t, filepath.Join(dir, "main.go"), `package main

import (
	"strings"
	"text/scanner"
)

func main() {
	var s scanner.Scanner
	s.Init(strings.NewReader("42"))
	s.Scan()
	print(s.TokenText())
}
`)

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "42")

			// Create local scanner/local.go colliding with stdlib text/scanner.
			if err := os.MkdirAll(filepath.Join(dir, "scanner"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "scanner", "local.go"), "package scanner\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err2 := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err2 == nil {
				t.Fatalf("%s: expected ambiguous import error when module text adds local scanner package (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a to fail with ambiguous import", arm.name)
			}
		})
	}
}

func TestPreLoadOverlayFileChildDeleteAndNonAdjacentConflictAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	// Unit checks on cgoGoOverlay matching Go's cmd/go/internal/fsys semantics.
	unitDir := t.TempDir()
	unitBacking := filepath.Join(unitDir, "backing.txt")
	writeFile(t, unitBacking, "ok\n")
	writeOv := func(name string, m map[string]string) string {
		b, err := json.Marshal(struct{ Replace map[string]string }{Replace: m})
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(unitDir, name)
		writeFile(t, p, string(b))
		return p
	}
	// 1. Parent mapped to file + child mapped to "" (deleted) is valid in Go.
	ovDeleteChild := writeOv("delete-child.json", map[string]string{
		"a":       unitBacking,
		"a/child": "",
	})
	if _, err := cgoGoOverlay(&packages.Config{Dir: unitDir, BuildFlags: []string{"-overlay=" + ovDeleteChild}}); err != nil {
		t.Fatalf("expected parent file + deleted child overlay to succeed, got: %v", err)
	}
	// 2. Deleted parent + child file is also valid in Go.
	ovDeleteParent := writeOv("delete-parent.json", map[string]string{
		"a":       "",
		"a/child": unitBacking,
	})
	if _, err := cgoGoOverlay(&packages.Config{Dir: unitDir, BuildFlags: []string{"-overlay=" + ovDeleteParent}}); err != nil {
		t.Fatalf("expected deleted parent + child file overlay to succeed, got: %v", err)
	}
	// 3. Non-adjacent sort conflict: a-other sorts between a and a/child, yet a and a/child still conflict.
	ovNonAdj := writeOv("non-adjacent.json", map[string]string{
		"a":       unitBacking,
		"a-other": unitBacking,
		"a/child": unitBacking,
	})
	if _, err := cgoGoOverlay(&packages.Config{Dir: unitDir, BuildFlags: []string{"-overlay=" + ovNonAdj}}); err == nil || !strings.Contains(err.Error(), "inconsistent files") {
		t.Fatalf("expected inconsistent files error with non-adjacent a-other entry, got: %v", err)
	}

	// End-to-end cgo build verifying both valid delete-child overlay and invalid non-adjacent conflict.
	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")

			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/cgoov\n\ngo 1.24\n")
			writeFile(t, filepath.Join(dir, "main.go"), `package main

/*
static int answer(void) { return 42; }
*/
import "C"

func main() {
	print(int(C.answer()))
}
`)
			backing := filepath.Join(dir, "backing.txt")
			writeFile(t, backing, "ok\n")
			ovJSONPath := filepath.Join(dir, "overlay.json")
			writeOverlay := func(m map[string]string) {
				b, err := json.Marshal(struct{ Replace map[string]string }{Replace: m})
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, ovJSONPath, string(b))
			}

			// Valid cgo build with parent file + deleted child.
			writeOverlay(map[string]string{
				"a":       backing,
				"a/child": "",
			})

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")
			buildFlags := []string{"-overlay=" + ovJSONPath}

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			conf1.GoBuildFlags = buildFlags
			if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("%s: expected valid cgo build with deleted child overlay to succeed, got: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "delete-child", "42")

			// Replace overlay with non-adjacent file conflict (a, a-other, a/child all non-deleted).
			writeOverlay(map[string]string{
				"a":       backing,
				"a-other": backing,
				"a/child": backing,
			})
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			conf2.GoBuildFlags = buildFlags
			if _, err2 := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err2 == nil {
				t.Fatalf("%s: expected inconsistent overlay conflict error (exe=%d app=%d)",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits on inconsistent overlay, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = filepath.Join(t.TempDir(), "appbin-force")
			confForce.GoBuildFlags = buildFlags
			confForce.ForceRebuild = true
			if _, forceErr := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); forceErr == nil {
				t.Fatalf("%s: expected -a to fail on inconsistent overlay", arm.name)
			}
		})
	}
}

func TestPreLoadMidBuildGoWorkReplaceSwitchAbandonsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			oneDir := filepath.Join(root, "one")
			twoDir := filepath.Join(root, "two")
			for _, d := range []string{appDir, oneDir, twoDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			writeFile(t, filepath.Join(oneDir, "go.mod"), "module example.org/dep\n\ngo 1.24\n")
			writeFile(t, filepath.Join(oneDir, "dep.go"), "package dep\n\nconst Value = \"one\"\n")

			writeFile(t, filepath.Join(twoDir, "go.mod"), "module example.org/dep\n\ngo 1.24\n")
			writeFile(t, filepath.Join(twoDir, "dep.go"), "package dep\n\nconst Value = \"two\"\n")

			writeFile(t, filepath.Join(appDir, "go.mod"), "module example.org/app\n\ngo 1.24\n\nrequire example.org/dep v0.0.0\n")
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/dep"

func main() {
	print(dep.Value)
}
`)

			workFile := filepath.Join(root, "go.work")
			workOne := "go 1.24\n\nuse ./app\n\nreplace example.org/dep => ./one\n"
			workTwo := "go 1.24\n\nuse ./app\n\nreplace example.org/dep => ./two\n"
			writeFile(t, workFile, workOne)
			t.Setenv("GOWORK", workFile)

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			// Switch go.work from ./one to ./two AFTER pre-discovery cache keys
			// are computed and BEFORE go list reads go.work.
			var switched atomic.Bool
			oldLoadHook := preloadPkgGraphBeforeLoadHook
			preloadPkgGraphBeforeLoadHook = func() {
				if switched.CompareAndSwap(false, true) {
					writeFile(t, workFile, workTwo)
				}
			}
			t.Cleanup(func() { preloadPkgGraphBeforeLoadHook = oldLoadHook })

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			preloadPkgGraphBeforeLoadHook = oldLoadHook
			if !switched.Load() {
				t.Fatal("expected preloadPkgGraphBeforeLoadHook to fire before go list")
			}
			// Build 1 ran go list with ./two, so outputting "two" is expected for build 1.
			runAndCheckOutput(t, out, "build1", "two")

			// Restore go.work to ./one. Neither A nor B may serve "two" under ./one's key.
			writeFile(t, workFile, workOne)
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("%s: build 2 after restoring go.work failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "restored-one", "one")
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits after mid-build go.work mutation, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("%s: -a build failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, outForce, "force", "one")
		})
	}
}

func TestPreLoadAutoModeTempRootGoModIgnoresToGoPathAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)

			// Place a go.mod directly in the active TMPDIR root so Go ignores it
			// under GO111MODULE=auto and resolves dependencies via GOPATH.
			fakeTemp := t.TempDir()
			writeFile(t, filepath.Join(fakeTemp, "go.mod"), "module example.org/ignoredtmp\n\ngo 1.24\n")

			first := filepath.Join(fakeTemp, "first")
			second := filepath.Join(fakeTemp, "second")
			appDir := filepath.Join(first, "src", "app")
			secondDepDir := filepath.Join(second, "src", "dep")
			for _, d := range []string{appDir, secondDepDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			writeFile(t, filepath.Join(secondDepDir, "dep.go"), "package dep\n\nconst Value = \"old\"\n")
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "dep"

func main() {
	print(dep.Value)
}
`)

			t.Setenv("TMPDIR", fakeTemp)
			t.Setenv("GO111MODULE", "auto")
			t.Setenv("GOWORK", "off")
			t.Setenv("GOPATH", first+string(os.PathListSeparator)+second)

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			runAndCheckOutput(t, out, "build1", "old")

			// Add higher-priority shadowing dep package in first/src/dep.
			firstDepDir := filepath.Join(first, "src", "dep")
			if err := os.MkdirAll(firstDepDir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(firstDepDir, "dep.go"), "package dep\n\nconst Value = \"new\"\n")
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("%s: build 2 failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "build2", "new")
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits when GO111MODULE=auto ignores TMPDIR go.mod, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("%s: -a build failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, outForce, "force", "new")
		})
	}
}

func TestPreLoadMidBuildGoWorkReplaceToggleBackBeforeSaveAbandonsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			_, _, preloadExeHits := isolatePreloadTestEnv(t)

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			oneDir := filepath.Join(root, "one")
			twoDir := filepath.Join(root, "two")
			for _, d := range []string{appDir, oneDir, twoDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			writeFile(t, filepath.Join(oneDir, "go.mod"), "module example.org/lib\n\ngo 1.24\n")
			writeFile(t, filepath.Join(oneDir, "lib.go"), "package lib\n\nconst Value = \"one\"\n")

			writeFile(t, filepath.Join(twoDir, "go.mod"), "module example.org/lib\n\ngo 1.24\n")
			writeFile(t, filepath.Join(twoDir, "lib.go"), "package lib\n\nconst Value = \"two\"\n")

			writeFile(t, filepath.Join(appDir, "go.mod"), "module example.org/app\n\ngo 1.24\n\nrequire example.org/lib v0.0.0\n")
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/lib"

func main() {
	print(lib.Value)
}
`)

			workFile := filepath.Join(root, "go.work")
			workOne := "go 1.24\n\nuse ./app\n\nreplace example.org/lib => ./one\n"
			workTwo := "go 1.24\n\nuse ./app\n\nreplace example.org/lib => ./two\n"
			writeFile(t, workFile, workOne)
			t.Setenv("GOWORK", workFile)

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			// A -> B -> A toggle inside build 1:
			//   - pre-discovery keys see ./one
			//   - right before go list, switch go.work to ./two
			//   - right before saveCachedPkgGraph, restore go.work to ./one
			// Both pre-discovery and post-discovery file digests equal ./one, yet
			// the loaded package graph actually resolved example.org/lib to ./two.
			var switched, restored atomic.Bool
			oldLoadHook := preloadPkgGraphBeforeLoadHook
			oldSaveHook := preloadPkgGraphBeforeSaveHook
			preloadPkgGraphBeforeLoadHook = func() {
				if switched.CompareAndSwap(false, true) {
					writeFile(t, workFile, workTwo)
				}
			}
			preloadPkgGraphBeforeSaveHook = func(prefix string) {
				if prefix == "pkggraph" && switched.Load() && restored.CompareAndSwap(false, true) {
					writeFile(t, workFile, workOne)
				}
			}
			t.Cleanup(func() {
				preloadPkgGraphBeforeLoadHook = oldLoadHook
				preloadPkgGraphBeforeSaveHook = oldSaveHook
			})

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			preloadPkgGraphBeforeLoadHook = oldLoadHook
			preloadPkgGraphBeforeSaveHook = oldSaveHook
			if !switched.Load() || !restored.Load() {
				t.Fatalf("expected both hooks to fire, got switched=%t restored=%t", switched.Load(), restored.Load())
			}
			runAndCheckOutput(t, out, "build1", "two")

			// Keep go.work at ./one. Neither A nor B (when bypassing A by deleting out)
			// may serve "two"; both must miss and rebuild "one", matching -a.
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("%s: build 2 failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "after-aba-toggle", "one")
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits after A->B->A go.work toggle, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("%s: -a build failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, outForce, "force", "one")
		})
	}
}

func TestLoadedPackagesMatchLocalProviders(t *testing.T) {
	root := t.TempDir()
	appDir := filepath.Join(root, "app")
	oneDir := filepath.Join(root, "one")
	twoDir := filepath.Join(root, "two")
	bridgeDir := filepath.Join(root, "bridge")
	for _, d := range []string{appDir, oneDir, twoDir, bridgeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	canonApp := canonicalOverlayPath(appDir)

	appMod := &packages.Module{Path: "example.org/app", Main: true, Dir: appDir}
	appPkg := &packages.Package{PkgPath: "example.org/app", Module: appMod}

	// Local replace matching ./one succeeds, including -mod=vendor (Dir=="" on Module, Dir set on Replace).
	onePkg := &packages.Package{
		PkgPath: "example.org/lib",
		Module: &packages.Module{
			Path:    "example.org/lib",
			Version: "v0.0.0",
			Replace: &packages.Module{Path: "../one", Dir: oneDir},
		},
	}
	appWithOne := &packages.Package{
		PkgPath: "example.org/app",
		Module:  appMod,
		Imports: map[string]*packages.Package{"example.org/lib": onePkg},
	}
	provsOne := preloadModuleProviders{
		prunedSingleModule: true,
		mainModules:        map[string]string{"example.org/app": canonApp},
		local: []localModProvider{
			{modPath: "example.org/app", dir: appDir},
			{modPath: "example.org/lib", dir: oneDir},
		},
		memberReplaces: []map[modReplaceKey]modReplaceRule{
			{
				{oldPath: "example.org/lib"}: {oldPath: "example.org/lib", isLocal: true, dir: oneDir},
			},
		},
		mainRequiredVersions: map[string]string{"example.org/lib": "v0.0.0"},
	}
	if !loadedPackagesMatchLocalProviders(provsOne, []*packages.Package{appWithOne}) {
		t.Fatalf("expected matching local replace (including vendored empty Module.Dir) to pass")
	}

	// Local replace mismatch (loaded ./two while active provider points to ./one).
	twoPkg := &packages.Package{
		PkgPath: "example.org/lib",
		Module: &packages.Module{
			Path:    "example.org/lib",
			Version: "v0.0.0",
			Dir:     twoDir,
			Replace: &packages.Module{Path: "../two", Dir: twoDir},
		},
	}
	if loadedPackagesMatchLocalProviders(provsOne, []*packages.Package{twoPkg}) {
		t.Fatalf("expected ./two loaded against ./one provider to fail")
	}

	// Local replace added during discovery and removed before save.
	provsAppOnly := preloadModuleProviders{
		prunedSingleModule:   true,
		mainModules:          map[string]string{"example.org/app": canonApp},
		local:                []localModProvider{{modPath: "example.org/app", dir: appDir}},
		mainRequiredVersions: map[string]string{"example.org/lib": "v1.0.0"},
	}
	if loadedPackagesMatchLocalProviders(provsAppOnly, []*packages.Package{twoPkg}) {
		t.Fatalf("expected unrecorded local replace to fail")
	}

	// go.work `use ./two` added during discovery and removed before save (Main=true, Replace=nil).
	mainLibPkg := &packages.Package{
		PkgPath: "example.org/lib",
		Module:  &packages.Module{Path: "example.org/lib", Main: true, Dir: twoDir},
	}
	if loadedPackagesMatchLocalProviders(provsAppOnly, []*packages.Package{mainLibPkg}) {
		t.Fatalf("expected unrecorded Main module (temporary go.work use member) to fail")
	}

	// Mixed wildcard local replace + exact versioned replace:
	// exact versioned rule takes precedence for v1.0.0, so loading ./one MUST fail
	// while loading the exact versioned replacement v1.1.0 MUST pass.
	mixedProvs := preloadModuleProviders{
		prunedSingleModule: true,
		mainModules:        map[string]string{"example.org/app": canonApp},
		local: []localModProvider{
			{modPath: "example.org/app", dir: appDir},
			{modPath: "example.org/lib", dir: oneDir},
		},
		memberReplaces: []map[modReplaceKey]modReplaceRule{
			{
				{oldPath: "example.org/lib"}:                       {oldPath: "example.org/lib", isLocal: true, dir: oneDir},
				{oldPath: "example.org/lib", oldVersion: "v1.0.0"}: {oldPath: "example.org/lib", oldVersion: "v1.0.0", isLocal: false, newPath: "example.org/lib", newVersion: "v1.1.0"},
			},
		},
		mainRequiredVersions: map[string]string{"example.org/lib": "v1.0.0"},
	}
	localForV1 := &packages.Package{
		PkgPath: "example.org/lib",
		Module: &packages.Module{
			Path:    "example.org/lib",
			Version: "v1.0.0",
			Dir:     oneDir,
			Replace: &packages.Module{Path: "../one", Dir: oneDir},
		},
	}
	if loadedPackagesMatchLocalProviders(mixedProvs, []*packages.Package{appPkg, localForV1}) {
		t.Fatalf("expected wildcard local replace to be rejected when exact versioned replace wins")
	}
	verExactOK := &packages.Package{
		PkgPath: "example.org/lib",
		Module: &packages.Module{
			Path:    "example.org/lib",
			Version: "v1.0.0",
			Replace: &packages.Module{Path: "example.org/lib", Version: "v1.1.0"},
		},
	}
	if !loadedPackagesMatchLocalProviders(mixedProvs, []*packages.Package{appPkg, verExactOK}) {
		t.Fatalf("expected exact versioned replace winning over wildcard local replace to pass")
	}

	// Pruned single-module MVS: require v1.0.0 rejects unrequested v1.1.0,
	// including when an unrelated `exclude v1.9.0` is present; excluding the
	// required version itself (v1.0.0) conservatively abandons publication.
	twoGoMod := filepath.Join(twoDir, "go.mod")
	writeFile(t, twoGoMod, "module example.org/lib\n\ngo 1.16\n")
	depV10 := &packages.Package{
		PkgPath: "example.org/lib",
		Module:  &packages.Module{Path: "example.org/lib", Version: "v1.0.0", Dir: oneDir},
	}
	depV11 := &packages.Package{
		PkgPath: "example.org/lib",
		Module:  &packages.Module{Path: "example.org/lib", Version: "v1.1.0", Dir: twoDir, GoMod: twoGoMod},
	}
	if !loadedPackagesMatchLocalProviders(provsAppOnly, []*packages.Package{appPkg, depV10}) {
		t.Fatalf("expected matching required version v1.0.0 to pass")
	}
	if loadedPackagesMatchLocalProviders(provsAppOnly, []*packages.Package{appPkg, depV11}) {
		t.Fatalf("expected unrequested version v1.1.0 against require v1.0.0 to fail")
	}
	provsUnrelatedExclude := provsAppOnly
	provsUnrelatedExclude.excludedVersions = map[string]map[string]bool{
		"example.org/lib": {"v1.9.0": true},
	}
	if !loadedPackagesMatchLocalProviders(provsUnrelatedExclude, []*packages.Package{appPkg, depV10}) {
		t.Fatalf("expected require v1.0.0 with unrelated exclude v1.9.0 to pass for v1.0.0")
	}
	if loadedPackagesMatchLocalProviders(provsUnrelatedExclude, []*packages.Package{appPkg, depV11}) {
		t.Fatalf("expected unrelated exclude v1.9.0 not to bypass v1.0.0 vs v1.1.0 check")
	}
	provsActiveExclude := provsAppOnly
	provsActiveExclude.excludedVersions = map[string]map[string]bool{
		"example.org/lib": {"v1.0.0": true},
	}
	if loadedPackagesMatchLocalProviders(provsActiveExclude, []*packages.Package{appPkg, depV11}) {
		t.Fatalf("expected active exclude on required version v1.0.0 to conservatively abandon publication")
	}

	// Unpruned (go 1.16) MVS: legitimate transitive upgrade from bridge@v1.0.0
	// requiring lib v1.1.0 passes, while an unexplained v1.2.0 fails; also verify
	// multi-version reachability where bridge@v1.0.0 (lower version) contributes
	// leaf@v1.1.0 even though bridge@v1.1.0 is finally selected.
	unitModCache := t.TempDir()
	writeCachedMod := func(modPath, ver, content string) string {
		p := filepath.Join(unitModCache, "cache", "download", filepath.FromSlash(modPath), "@v", ver+".mod")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, p, content)
		return p
	}
	writeCachedMod("example.org/lib", "v1.0.0", "module example.org/lib\n\ngo 1.16\n")
	libV11Mod := writeCachedMod("example.org/lib", "v1.1.0", "module example.org/lib\n\ngo 1.16\n")
	bridgeGoMod := writeCachedMod("example.org/bridge", "v1.0.0", "module example.org/bridge\n\ngo 1.16\n\nrequire example.org/lib v1.1.0\n")
	unprunedProvs := preloadModuleProviders{
		prunedSingleModule: false,
		modCacheDir:        unitModCache,
		mainModules:        map[string]string{"example.org/app": canonApp},
		local:              []localModProvider{{modPath: "example.org/app", dir: appDir}},
		rootLowerBounds:    map[string]string{"example.org/lib": "v1.0.0", "example.org/bridge": "v1.0.0"},
	}
	depV11Cached := &packages.Package{
		PkgPath: "example.org/lib",
		Module:  &packages.Module{Path: "example.org/lib", Version: "v1.1.0", Dir: twoDir, GoMod: libV11Mod},
	}
	bridgePkg := &packages.Package{
		PkgPath: "example.org/bridge",
		Module:  &packages.Module{Path: "example.org/bridge", Version: "v1.0.0", Dir: bridgeDir, GoMod: bridgeGoMod},
		Imports: map[string]*packages.Package{"example.org/lib": depV11Cached},
	}
	if !loadedPackagesMatchLocalProviders(unprunedProvs, []*packages.Package{appPkg, bridgePkg}) {
		t.Fatalf("expected legitimate transitive MVS upgrade to v1.1.0 via bridge@v1.0.0 to pass")
	}
	depV12 := &packages.Package{
		PkgPath: "example.org/lib",
		Module:  &packages.Module{Path: "example.org/lib", Version: "v1.2.0", Dir: twoDir, GoMod: twoGoMod},
	}
	bridgeWithUnexplained := &packages.Package{
		PkgPath: "example.org/bridge",
		Module:  &packages.Module{Path: "example.org/bridge", Version: "v1.0.0", Dir: bridgeDir, GoMod: bridgeGoMod},
		Imports: map[string]*packages.Package{"example.org/lib": depV12},
	}
	if loadedPackagesMatchLocalProviders(unprunedProvs, []*packages.Package{appPkg, bridgeWithUnexplained}) {
		t.Fatalf("expected unexplained v1.2.0 in unpruned MVS to fail")
	}

	// Multi-version diamond: core@v1.0.0 -> bridge@v1.0.0 -> leaf@v1.1.0,
	// pin@v1.0.0 -> bridge@v1.1.0 (no leaf require). Selected must be
	// bridge@v1.1.0 AND leaf@v1.1.0 in both unpruned single-module and workspace modes.
	writeCachedMod("example.org/leaf", "v1.0.0", "module example.org/leaf\n\ngo 1.16\n")
	leafV11Mod := writeCachedMod("example.org/leaf", "v1.1.0", "module example.org/leaf\n\ngo 1.16\n")
	coreV10Mod := writeCachedMod("example.org/core", "v1.0.0", "module example.org/core\n\ngo 1.16\n\nrequire (\n\texample.org/bridge v1.0.0\n\texample.org/leaf v1.0.0\n)\n")
	writeCachedMod("example.org/pin", "v1.0.0", "module example.org/pin\n\ngo 1.16\n\nrequire example.org/bridge v1.1.0\n")
	writeCachedMod("example.org/mvsbridge", "v1.0.0", "module example.org/mvsbridge\n\ngo 1.16\n")
	writeCachedMod("example.org/bridge", "v1.1.0", "module example.org/bridge\n\ngo 1.16\n")
	// Overwrite bridge@v1.0.0 to require leaf v1.1.0 for this diamond check.
	writeCachedMod("example.org/bridge", "v1.0.0", "module example.org/bridge\n\ngo 1.16\n\nrequire example.org/leaf v1.1.0\n")
	leafV10Pkg := &packages.Package{
		PkgPath: "example.org/leaf",
		Module:  &packages.Module{Path: "example.org/leaf", Version: "v1.0.0", Dir: oneDir},
	}
	leafV11Pkg := &packages.Package{
		PkgPath: "example.org/leaf",
		Module:  &packages.Module{Path: "example.org/leaf", Version: "v1.1.0", Dir: twoDir, GoMod: leafV11Mod},
	}
	coreWithLeafV10 := &packages.Package{
		PkgPath: "example.org/core",
		Module:  &packages.Module{Path: "example.org/core", Version: "v1.0.0", Dir: bridgeDir, GoMod: coreV10Mod},
		Imports: map[string]*packages.Package{"example.org/leaf": leafV10Pkg},
	}
	coreWithLeafV11 := &packages.Package{
		PkgPath: "example.org/core",
		Module:  &packages.Module{Path: "example.org/core", Version: "v1.0.0", Dir: bridgeDir, GoMod: coreV10Mod},
		Imports: map[string]*packages.Package{"example.org/leaf": leafV11Pkg},
	}
	for _, inWork := range []bool{false, true} {
		diamondProvs := preloadModuleProviders{
			inWorkspace:        inWork,
			prunedSingleModule: false,
			modCacheDir:        unitModCache,
			mainModules:        map[string]string{"example.org/app": canonApp},
			local:              []localModProvider{{modPath: "example.org/app", dir: appDir}},
			rootSummaries: []rootModSummary{{
				modPath: "example.org/app",
				pruned:  false,
				requires: []modVersion{
					{path: "example.org/core", version: "v1.0.0"},
					{path: "example.org/pin", version: "v1.0.0"},
				},
			}},
			rootLowerBounds: map[string]string{"example.org/core": "v1.0.0", "example.org/pin": "v1.0.0"},
		}
		if loadedPackagesMatchLocalProviders(diamondProvs, []*packages.Package{appPkg, coreWithLeafV10}) {
			t.Fatalf("inWorkspace=%t: expected leaf@v1.0.0 to be rejected when lower reachable bridge@v1.0.0 requires leaf@v1.1.0", inWork)
		}
		if !loadedPackagesMatchLocalProviders(diamondProvs, []*packages.Package{appPkg, coreWithLeafV11}) {
			t.Fatalf("inWorkspace=%t: expected leaf@v1.1.0 from lower reachable bridge@v1.0.0 to pass", inWork)
		}
	}

	// Versioned dependency referencing a workspace main module must conservatively
	// abandon publication instead of skipping that edge.
	workWithBridgeMember := preloadModuleProviders{
		inWorkspace:        true,
		prunedSingleModule: false,
		modCacheDir:        unitModCache,
		mainModules: map[string]string{
			"example.org/app":    canonApp,
			"example.org/bridge": canonicalOverlayPath(bridgeDir),
		},
		local: []localModProvider{
			{modPath: "example.org/app", dir: appDir},
			{modPath: "example.org/bridge", dir: bridgeDir},
		},
		rootSummaries: []rootModSummary{
			{modPath: "example.org/app", pruned: false, requires: []modVersion{{path: "example.org/core", version: "v1.0.0"}}},
			{modPath: "example.org/bridge", pruned: false},
		},
		rootLowerBounds: map[string]string{"example.org/core": "v1.0.0"},
	}
	if loadedPackagesMatchLocalProviders(workWithBridgeMember, []*packages.Package{appPkg, coreWithLeafV10}) {
		t.Fatalf("expected versioned dependency on workspace member bridge@v1.0.0 to abandon publication")
	}

	// Go prerelease version parsing (e.g. go 1.24rc1) must recognize pruning support.
	for _, tc := range []struct {
		goVer string
		want  bool
	}{
		{"1.24rc1", true},
		{"1.24", true},
		{"1.17", true},
		{"1.17rc1", false},
		{"1.16", false},
		{"", false},
	} {
		mf := &modfile.File{}
		if tc.goVer != "" {
			mf.Go = &modfile.Go{Version: tc.goVer}
		}
		if got := isGoModPrunedVersion(mf); got != tc.want {
			t.Fatalf("isGoModPrunedVersion(go %q) = %t, want %t", tc.goVer, got, tc.want)
		}
	}
}

func TestPreLoadMidBuildRequireVersionToggleBackBeforeSaveAbandonsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	proxyDir := t.TempDir()
	createFileGoProxyModule(t, proxyDir, "example.org/dep", "v1.0.0", map[string]string{
		"go.mod": "module example.org/dep\n\ngo 1.24\n",
		"dep.go": "package dep\n\nconst Value = \"one\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/dep", "v1.1.0", map[string]string{
		"go.mod": "module example.org/dep\n\ngo 1.24\n",
		"dep.go": "package dep\n\nconst Value = \"two\"\n",
	})
	proxyURL := "file://" + filepath.ToSlash(proxyDir)

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			modCache := t.TempDir()
			t.Cleanup(func() {
				_ = filepath.WalkDir(modCache, func(p string, d os.DirEntry, err error) error {
					if err == nil {
						_ = os.Chmod(p, 0o700)
					}
					return nil
				})
			})
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")
			t.Setenv("GOPROXY", proxyURL)
			t.Setenv("GOSUMDB", "off")
			t.Setenv("GOMODCACHE", modCache)

			appDir := t.TempDir()
			goModPath := filepath.Join(appDir, "go.mod")
			modV1 := "module example.org/app\n\ngo 1.24\n\nrequire example.org/dep v1.0.0\n"
			modV2 := "module example.org/app\n\ngo 1.24\n\nrequire example.org/dep v1.1.0\n"
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/dep"

func main() {
	print(dep.Value)
}
`)
			// Populate go.sum entries for both v1.0.0 and v1.1.0 so -mod=readonly
			// succeeds for either version without modifying go.mod/go.sum.
			for _, content := range []string{modV2, modV1} {
				writeFile(t, goModPath, content)
				cmd := exec.Command("go", "list", "-mod=mod", ".")
				cmd.Dir = appDir
				cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("go list -mod=mod failed: %v\n%s", err, out)
				}
			}
			origInfo, err := os.Stat(goModPath)
			if err != nil {
				t.Fatal(err)
			}

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			var switched, restored atomic.Bool
			oldLoadHook := preloadPkgGraphBeforeLoadHook
			oldSaveHook := preloadPkgGraphBeforeSaveHook
			preloadPkgGraphBeforeLoadHook = func() {
				if switched.CompareAndSwap(false, true) {
					writeFile(t, goModPath, modV2)
				}
			}
			preloadPkgGraphBeforeSaveHook = func(prefix string) {
				if prefix == "pkggraph" && switched.Load() && restored.CompareAndSwap(false, true) {
					writeFile(t, goModPath, modV1)
					// Even if mtime is forged back, ctime and MVS verification must catch it.
					_ = os.Chtimes(goModPath, origInfo.ModTime(), origInfo.ModTime())
				}
			}
			t.Cleanup(func() {
				preloadPkgGraphBeforeLoadHook = oldLoadHook
				preloadPkgGraphBeforeSaveHook = oldSaveHook
			})

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			preloadPkgGraphBeforeLoadHook = oldLoadHook
			preloadPkgGraphBeforeSaveHook = oldSaveHook
			if !switched.Load() || !restored.Load() {
				t.Fatalf("expected both hooks to fire, got switched=%t restored=%t", switched.Load(), restored.Load())
			}
			runAndCheckOutput(t, out, "build1", "two")

			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("%s: build 2 failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "after-aba-require", "one")
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits after A->B->A require toggle, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("%s: -a build failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, outForce, "force", "one")
		})
	}
}

func TestPreLoadMidBuildMixedWildcardLocalAndExactVersionReplaceToggleBackAbandonsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	proxyDir := t.TempDir()
	createFileGoProxyModule(t, proxyDir, "example.org/lib", "v1.0.0", map[string]string{
		"go.mod": "module example.org/lib\n\ngo 1.24\n",
		"lib.go": "package lib\n\nconst Value = \"one\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/lib", "v1.1.0", map[string]string{
		"go.mod": "module example.org/lib\n\ngo 1.24\n",
		"lib.go": "package lib\n\nconst Value = \"two\"\n",
	})
	proxyURL := "file://" + filepath.ToSlash(proxyDir)

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			modCache := t.TempDir()
			t.Cleanup(func() {
				_ = filepath.WalkDir(modCache, func(p string, d os.DirEntry, err error) error {
					if err == nil {
						_ = os.Chmod(p, 0o700)
					}
					return nil
				})
			})
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")
			t.Setenv("GOPROXY", proxyURL)
			t.Setenv("GOSUMDB", "off")
			t.Setenv("GOMODCACHE", modCache)

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			localDir := filepath.Join(root, "local")
			for _, d := range []string{appDir, localDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, filepath.Join(localDir, "go.mod"), "module example.org/lib\n\ngo 1.24\n")
			writeFile(t, filepath.Join(localDir, "lib.go"), "package lib\n\nconst Value = \"local\"\n")
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/lib"

func main() {
	print(lib.Value)
}
`)

			goModPath := filepath.Join(appDir, "go.mod")
			modMixed := "module example.org/app\n\ngo 1.24\n\nrequire example.org/lib v1.0.0\n\nreplace (\n\texample.org/lib => ../local\n\texample.org/lib v1.0.0 => example.org/lib v1.1.0\n)\n"
			modLocalOnly := "module example.org/app\n\ngo 1.24\n\nrequire example.org/lib v1.0.0\n\nreplace example.org/lib => ../local\n"
			writeFile(t, goModPath, modMixed)
			cmd := exec.Command("go", "list", "-mod=mod", ".")
			cmd.Dir = appDir
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go list -mod=mod failed: %v\n%s", err, out)
			}
			origInfo, err := os.Stat(goModPath)
			if err != nil {
				t.Fatal(err)
			}

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			var switched, restored atomic.Bool
			oldLoadHook := preloadPkgGraphBeforeLoadHook
			oldSaveHook := preloadPkgGraphBeforeSaveHook
			preloadPkgGraphBeforeLoadHook = func() {
				if switched.CompareAndSwap(false, true) {
					writeFile(t, goModPath, modLocalOnly)
				}
			}
			preloadPkgGraphBeforeSaveHook = func(prefix string) {
				if prefix == "pkggraph" && switched.Load() && restored.CompareAndSwap(false, true) {
					writeFile(t, goModPath, modMixed)
					_ = os.Chtimes(goModPath, origInfo.ModTime(), origInfo.ModTime())
				}
			}
			t.Cleanup(func() {
				preloadPkgGraphBeforeLoadHook = oldLoadHook
				preloadPkgGraphBeforeSaveHook = oldSaveHook
			})

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			preloadPkgGraphBeforeLoadHook = oldLoadHook
			preloadPkgGraphBeforeSaveHook = oldSaveHook
			if !switched.Load() || !restored.Load() {
				t.Fatalf("expected both hooks to fire, got switched=%t restored=%t", switched.Load(), restored.Load())
			}
			runAndCheckOutput(t, out, "build1", "local")

			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("%s: build 2 failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "after-aba-mixed-replace", "two")
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits after A->B->A mixed replace toggle, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			// Next warm build with stable mixed replaces MUST hit cache cleanly (no false miss).
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf3 := NewDefaultConf(ModeBuild)
			conf3.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf3, artifactOnly: true}); err != nil {
				t.Fatalf("%s: build 3 failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "warm-mixed-replace", "two")
			if arm.bypassA {
				if appHits.Load() != 1 {
					t.Fatalf("%s: expected stable mixed replace warm build to hit B, got app=%d", arm.name, appHits.Load())
				}
			} else {
				if preloadExeHits.Load() != 1 {
					t.Fatalf("%s: expected stable mixed replace warm build to hit A, got exe=%d", arm.name, preloadExeHits.Load())
				}
			}

			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("%s: -a build failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, outForce, "force", "two")
		})
	}
}

func TestPreLoadMidBuildModfileSymlinkDirExcludeToggleBackAbandonsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	proxyDir := t.TempDir()
	createFileGoProxyModule(t, proxyDir, "example.org/dep", "v1.0.0", map[string]string{
		"go.mod": "module example.org/dep\n\ngo 1.24\n",
		"dep.go": "package dep\n\nconst Value = \"one\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/dep", "v1.1.0", map[string]string{
		"go.mod": "module example.org/dep\n\ngo 1.24\n",
		"dep.go": "package dep\n\nconst Value = \"two\"\n",
	})
	proxyURL := "file://" + filepath.ToSlash(proxyDir)

	repointSymlink := func(t *testing.T, linkPath, target string) {
		t.Helper()
		_ = os.Remove(linkPath)
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatalf("symlink %s -> %s: %v", linkPath, target, err)
		}
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			modCache := t.TempDir()
			t.Cleanup(func() {
				_ = filepath.WalkDir(modCache, func(p string, d os.DirEntry, err error) error {
					if err == nil {
						_ = os.Chmod(p, 0o700)
					}
					return nil
				})
			})
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOWORK", "off")
			t.Setenv("GOPROXY", proxyURL)
			t.Setenv("GOSUMDB", "off")
			t.Setenv("GOMODCACHE", modCache)

			appDir := t.TempDir()
			cfgA := filepath.Join(appDir, "cfgA")
			cfgB := filepath.Join(appDir, "cfgB")
			for _, d := range []string{cfgA, cfgB} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, filepath.Join(appDir, "go.mod"), "module example.org/app\n\ngo 1.24\n")
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/dep"

func main() {
	print(dep.Value)
}
`)
			// cfgA requires v1.0.0 with an unrelated exclude v1.9.0; cfgB requires v1.1.0.
			writeFile(t, filepath.Join(cfgA, "dev.mod"), "module example.org/app\n\ngo 1.24\n\nrequire example.org/dep v1.0.0\n\nexclude example.org/dep v1.9.0\n")
			writeFile(t, filepath.Join(cfgB, "dev.mod"), "module example.org/app\n\ngo 1.24\n\nrequire example.org/dep v1.1.0\n")

			configLink := filepath.Join(appDir, "config")
			for _, target := range []string{cfgB, cfgA} {
				repointSymlink(t, configLink, target)
				cmd := exec.Command("go", "list", "-mod=mod", "-modfile=config/dev.mod", ".")
				cmd.Dir = appDir
				cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("go list -mod=mod -modfile=config/dev.mod failed: %v\n%s", err, out)
				}
			}

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			var switched, restored atomic.Bool
			oldLoadHook := preloadPkgGraphBeforeLoadHook
			oldSaveHook := preloadPkgGraphBeforeSaveHook
			preloadPkgGraphBeforeLoadHook = func() {
				if switched.CompareAndSwap(false, true) {
					repointSymlink(t, configLink, cfgB)
				}
			}
			preloadPkgGraphBeforeSaveHook = func(prefix string) {
				if prefix == "pkggraph" && switched.Load() && restored.CompareAndSwap(false, true) {
					repointSymlink(t, configLink, cfgA)
				}
			}
			t.Cleanup(func() {
				preloadPkgGraphBeforeLoadHook = oldLoadHook
				preloadPkgGraphBeforeSaveHook = oldSaveHook
			})

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			conf1.GoBuildFlags = []string{"-modfile=config/dev.mod"}
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			preloadPkgGraphBeforeLoadHook = oldLoadHook
			preloadPkgGraphBeforeSaveHook = oldSaveHook
			if !switched.Load() || !restored.Load() {
				t.Fatalf("expected both hooks to fire, got switched=%t restored=%t", switched.Load(), restored.Load())
			}
			runAndCheckOutput(t, out, "build1", "two")

			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)

			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			conf2.GoBuildFlags = []string{"-modfile=config/dev.mod"}
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("%s: build 2 failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "after-symlink-exclude-toggle", "one")
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("%s: expected zero preload/pkggraph hits after config symlink toggle, got exe=%d app=%d",
					arm.name, preloadExeHits.Load(), appHits.Load())
			}

			// Subsequent stable build with cfgA (including unrelated exclude v1.9.0) must hit cache.
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf3 := NewDefaultConf(ModeBuild)
			conf3.OutFile = out
			conf3.GoBuildFlags = []string{"-modfile=config/dev.mod"}
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf3, artifactOnly: true}); err != nil {
				t.Fatalf("%s: build 3 failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, out, "warm-unrelated-exclude", "one")
			if arm.bypassA {
				if appHits.Load() != 1 {
					t.Fatalf("%s: expected stable unrelated-exclude build to hit B, got app=%d", arm.name, appHits.Load())
				}
			} else {
				if preloadExeHits.Load() != 1 {
					t.Fatalf("%s: expected stable unrelated-exclude build to hit A, got exe=%d", arm.name, preloadExeHits.Load())
				}
			}

			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.GoBuildFlags = []string{"-modfile=config/dev.mod"}
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("%s: -a build failed: %v", arm.name, err)
			}
			runAndCheckOutput(t, outForce, "force", "one")
		})
	}
}

func TestPreLoadGo116UnimportedPinTransitiveMVSUpgradeWarmHitsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	proxyDir := t.TempDir()
	createFileGoProxyModule(t, proxyDir, "example.org/leaf", "v1.0.0", map[string]string{
		"go.mod":  "module example.org/leaf\n\ngo 1.16\n",
		"leaf.go": "package leaf\n\nconst Value = \"one\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/leaf", "v1.1.0", map[string]string{
		"go.mod":  "module example.org/leaf\n\ngo 1.16\n",
		"leaf.go": "package leaf\n\nconst Value = \"two\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/core", "v1.0.0", map[string]string{
		"go.mod":  "module example.org/core\n\ngo 1.16\n\nrequire example.org/leaf v1.0.0\n",
		"core.go": "package core\n\nimport \"example.org/leaf\"\n\nconst Value = leaf.Value\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/pin", "v1.0.0", map[string]string{
		"go.mod": "module example.org/pin\n\ngo 1.16\n\nrequire example.org/leaf v1.1.0\n",
		"pin.go": "package pin\n",
	})
	proxyURL := "file://" + filepath.ToSlash(proxyDir)

	modCache := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(modCache, func(p string, d os.DirEntry, err error) error {
			if err == nil {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	_, _, preloadExeHits := isolatePreloadTestEnv(t)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", proxyURL)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOMODCACHE", modCache)

	appDir := t.TempDir()
	// App (go 1.16) imports example.org/core only; unimported example.org/pin@v1.0.0
	// raises core's transitive dependency example.org/leaf from v1.0.0 to v1.1.0.
	writeFile(t, filepath.Join(appDir, "go.mod"), "module example.org/app\n\ngo 1.16\n\nrequire (\n\texample.org/core v1.0.0\n\texample.org/pin v1.0.0\n)\n")
	writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/core"

func main() {
	print(core.Value)
}
`)
	cmd := exec.Command("go", "list", "-mod=mod", ".")
	cmd.Dir = appDir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go list -mod=mod failed: %v\n%s", err, out)
	}

	appHits, _ := installPkgGraphHitCounter(t)
	out := filepath.Join(t.TempDir(), "appbin")

	// Build 1 (cold): publishes A and B with MVS-selected leaf v1.1.0 ("two").
	conf1 := NewDefaultConf(ModeBuild)
	conf1.OutFile = out
	if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
		t.Fatalf("build 1 failed: %v", err)
	}
	runAndCheckOutput(t, out, "build1", "two")

	// Builds 2 & 3 (warm): must hit A cleanly.
	for i := 2; i <= 3; i++ {
		preloadExeHits.Store(0)
		appHits.Store(0)
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = out
		if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf, artifactOnly: true}); err != nil {
			t.Fatalf("build %d failed: %v", i, err)
		}
		runAndCheckOutput(t, out, "warm", "two")
		if preloadExeHits.Load() != 1 {
			t.Fatalf("build %d: expected A hit=1 for Go 1.16 unimported pin MVS upgrade, got exe=%d app=%d",
				i, preloadExeHits.Load(), appHits.Load())
		}
	}

	// Deleting output bypasses A and must hit B cleanly.
	_ = os.Remove(out)
	preloadExeHits.Store(0)
	appHits.Store(0)
	confB := NewDefaultConf(ModeBuild)
	confB.OutFile = out
	if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confB, artifactOnly: true}); err != nil {
		t.Fatalf("B-only build failed: %v", err)
	}
	runAndCheckOutput(t, out, "B-only", "two")
	if appHits.Load() != 1 {
		t.Fatalf("expected B-only hit=1 for Go 1.16 unimported pin MVS upgrade, got exe=%d app=%d",
			preloadExeHits.Load(), appHits.Load())
	}

	outForce := filepath.Join(t.TempDir(), "appbin-force")
	confForce := NewDefaultConf(ModeBuild)
	confForce.OutFile = outForce
	confForce.ForceRebuild = true
	if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
		t.Fatalf("-a build failed: %v", err)
	}
	runAndCheckOutput(t, outForce, "force", "two")
}

func TestPreLoadGo116LowerReachableBridgeTransitiveMVSModfileAndGoWork(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	proxyDir := t.TempDir()
	createFileGoProxyModule(t, proxyDir, "example.org/leaf", "v1.0.0", map[string]string{
		"go.mod":  "module example.org/leaf\n\ngo 1.16\n",
		"leaf.go": "package leaf\n\nconst Value = \"one\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/leaf", "v1.1.0", map[string]string{
		"go.mod":  "module example.org/leaf\n\ngo 1.16\n",
		"leaf.go": "package leaf\n\nconst Value = \"two\"\n",
	})
	// Only bridge@v1.0.0 requires leaf@v1.1.0; bridge@v1.1.0 drops that requirement.
	createFileGoProxyModule(t, proxyDir, "example.org/bridge", "v1.0.0", map[string]string{
		"go.mod":    "module example.org/bridge\n\ngo 1.16\n\nrequire example.org/leaf v1.1.0\n",
		"bridge.go": "package bridge\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/bridge", "v1.1.0", map[string]string{
		"go.mod":    "module example.org/bridge\n\ngo 1.16\n",
		"bridge.go": "package bridge\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/core", "v1.0.0", map[string]string{
		"go.mod":  "module example.org/core\n\ngo 1.16\n\nrequire (\n\texample.org/bridge v1.0.0\n\texample.org/leaf v1.0.0\n)\n",
		"core.go": "package core\n\nimport \"example.org/leaf\"\n\nconst Value = leaf.Value\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/pin", "v1.0.0", map[string]string{
		"go.mod": "module example.org/pin\n\ngo 1.16\n\nrequire example.org/bridge v1.1.0\n",
		"pin.go": "package pin\n",
	})
	proxyURL := "file://" + filepath.ToSlash(proxyDir)

	swapDir := func(t *testing.T, active, alt, backup string) {
		t.Helper()
		if err := os.Rename(active, backup); err != nil {
			t.Fatalf("rename %s -> %s: %v", active, backup, err)
		}
		if err := os.Rename(alt, active); err != nil {
			t.Fatalf("rename %s -> %s: %v", alt, active, err)
		}
	}

	for _, mode := range []string{"modfile", "gowork"} {
		for _, arm := range []struct {
			name    string
			bypassA bool
		}{
			{name: "A+B", bypassA: false},
			{name: "B-only", bypassA: true},
		} {
			t.Run(mode+"/"+arm.name, func(t *testing.T) {
				modCache := t.TempDir()
				t.Cleanup(func() {
					_ = filepath.WalkDir(modCache, func(p string, d os.DirEntry, err error) error {
						if err == nil {
							_ = os.Chmod(p, 0o700)
						}
						return nil
					})
				})
				_, _, preloadExeHits := isolatePreloadTestEnv(t)
				t.Setenv("GOPROXY", proxyURL)
				t.Setenv("GOSUMDB", "off")
				t.Setenv("GOMODCACHE", modCache)

				root := t.TempDir()
				appDir := filepath.Join(root, "app")
				cfgActive := filepath.Join(root, "config")
				cfgAlt := filepath.Join(root, "config_alt")
				cfgBackup := filepath.Join(root, "config_bak")
				for _, d := range []string{appDir, cfgActive, cfgAlt} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/core"

func main() {
	print(core.Value)
}
`)

				baseMod := "module example.org/app\n\ngo 1.16\n\nrequire (\n\texample.org/core v1.0.0\n\texample.org/pin v1.0.0\n)\n"
				altMod := baseMod + "\nreplace example.org/bridge v1.0.0 => example.org/bridge v1.1.0\n"

				var buildFlags []string
				var goWorkEnv string
				if mode == "modfile" {
					t.Setenv("GOWORK", "off")
					goWorkEnv = "off"
					writeFile(t, filepath.Join(appDir, "go.mod"), "module example.org/app\n\ngo 1.16\n")
					writeFile(t, filepath.Join(cfgActive, "dev.mod"), baseMod)
					writeFile(t, filepath.Join(cfgAlt, "dev.mod"), altMod)
					modFileArg := filepath.Join(cfgActive, "dev.mod")
					buildFlags = []string{"-modfile=" + modFileArg}

					// Populate .sum files in both config directories cleanly.
					for _, dir := range []string{cfgActive, cfgAlt} {
						cmd := exec.Command("go", "list", "-mod=mod", "-modfile="+filepath.Join(dir, "dev.mod"), ".")
						cmd.Dir = appDir
						cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
						if out, err := cmd.CombinedOutput(); err != nil {
							t.Fatalf("go list -mod=mod failed: %v\n%s", err, out)
						}
					}
				} else {
					workPath := filepath.Join(cfgActive, "go.work")
					t.Setenv("GOWORK", workPath)
					goWorkEnv = workPath
					writeFile(t, filepath.Join(appDir, "go.mod"), baseMod)
					writeFile(t, filepath.Join(cfgActive, "go.work"), "go 1.16\n\nuse "+appDir+"\n")
					writeFile(t, filepath.Join(cfgAlt, "go.work"), "go 1.16\n\nuse "+appDir+"\n\nreplace example.org/bridge v1.0.0 => example.org/bridge v1.1.0\n")

					// Populate go.sum covering both leaf@v1.0.0 and leaf@v1.1.0.
					cmd := exec.Command("go", "list", "-mod=mod", ".")
					cmd.Dir = appDir
					cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("go list -mod=mod (base) failed: %v\n%s", err, out)
					}
					sumBase, err := os.ReadFile(filepath.Join(appDir, "go.sum"))
					if err != nil {
						t.Fatal(err)
					}
					writeFile(t, filepath.Join(appDir, "go.mod"), altMod)
					cmd = exec.Command("go", "list", "-mod=mod", ".")
					cmd.Dir = appDir
					cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("go list -mod=mod (alt) failed: %v\n%s", err, out)
					}
					sumAlt, err := os.ReadFile(filepath.Join(appDir, "go.sum"))
					if err != nil {
						t.Fatal(err)
					}
					writeFile(t, filepath.Join(appDir, "go.mod"), baseMod)
					writeFile(t, filepath.Join(appDir, "go.sum"), string(sumBase)+string(sumAlt))
				}
				_ = goWorkEnv

				appHits, _ := installPkgGraphHitCounter(t)
				out := filepath.Join(t.TempDir(), "appbin")

				// Build 1: swap plain config directory before go list (so bridge@v1.0.0
				// is replaced by bridge@v1.1.0 and leaf@v1.0.0 "one" is loaded), then
				// swap back before saveCachedPkgGraph (preserving file inode/ctime).
				var switched, restored atomic.Bool
				oldLoadHook := preloadPkgGraphBeforeLoadHook
				oldSaveHook := preloadPkgGraphBeforeSaveHook
				preloadPkgGraphBeforeLoadHook = func() {
					if switched.CompareAndSwap(false, true) {
						swapDir(t, cfgActive, cfgAlt, cfgBackup)
					}
				}
				preloadPkgGraphBeforeSaveHook = func(prefix string) {
					if prefix == "pkggraph" && switched.Load() && restored.CompareAndSwap(false, true) {
						swapDir(t, cfgActive, cfgBackup, cfgAlt)
					}
				}
				t.Cleanup(func() {
					preloadPkgGraphBeforeLoadHook = oldLoadHook
					preloadPkgGraphBeforeSaveHook = oldSaveHook
				})

				conf1 := NewDefaultConf(ModeBuild)
				conf1.OutFile = out
				conf1.GoBuildFlags = append([]string(nil), buildFlags...)
				if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
					t.Fatalf("build 1 failed: %v", err)
				}
				preloadPkgGraphBeforeLoadHook = oldLoadHook
				preloadPkgGraphBeforeSaveHook = oldSaveHook
				if !switched.Load() || !restored.Load() {
					t.Fatalf("expected both hooks to fire, got switched=%t restored=%t", switched.Load(), restored.Load())
				}
				runAndCheckOutput(t, out, "build1", "one")

				// Build 2 (config restored): neither A nor B may serve "one"; both must
				// miss and rebuild "two" (leaf@v1.1.0 via lower reachable bridge@v1.0.0).
				if arm.bypassA {
					_ = os.Remove(out)
				}
				preloadExeHits.Store(0)
				appHits.Store(0)
				conf2 := NewDefaultConf(ModeBuild)
				conf2.OutFile = out
				conf2.GoBuildFlags = append([]string(nil), buildFlags...)
				if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
					t.Fatalf("build 2 failed: %v", err)
				}
				runAndCheckOutput(t, out, "after-restore", "two")
				if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
					t.Fatalf("expected zero preload/pkggraph hits after mid-build config swap, got exe=%d app=%d",
						preloadExeHits.Load(), appHits.Load())
				}

				// Builds 3 & 4 (stable unchanged config): must hit cache cleanly and output "two".
				for i := 3; i <= 4; i++ {
					if arm.bypassA {
						_ = os.Remove(out)
					}
					preloadExeHits.Store(0)
					appHits.Store(0)
					conf := NewDefaultConf(ModeBuild)
					conf.OutFile = out
					conf.GoBuildFlags = append([]string(nil), buildFlags...)
					if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf, artifactOnly: true}); err != nil {
						t.Fatalf("build %d failed: %v", i, err)
					}
					runAndCheckOutput(t, out, "warm", "two")
					if arm.bypassA {
						if appHits.Load() != 1 {
							t.Fatalf("build %d: expected B hit=1 on stable multi-version MVS graph, got exe=%d app=%d",
								i, preloadExeHits.Load(), appHits.Load())
						}
					} else {
						if preloadExeHits.Load() != 1 {
							t.Fatalf("build %d: expected A hit=1 on stable multi-version MVS graph, got exe=%d app=%d",
								i, preloadExeHits.Load(), appHits.Load())
						}
					}
				}

				outForce := filepath.Join(t.TempDir(), "appbin-force")
				confForce := NewDefaultConf(ModeBuild)
				confForce.OutFile = outForce
				confForce.GoBuildFlags = append([]string(nil), buildFlags...)
				confForce.ForceRebuild = true
				if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
					t.Fatalf("-a build failed: %v", err)
				}
				runAndCheckOutput(t, outForce, "force", "two")
			})
		}
	}
}

func TestPreLoadGoWorkVersionedMemberDependencyToggleBackAbandonsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	proxyDir := t.TempDir()
	createFileGoProxyModule(t, proxyDir, "example.org/leaf", "v1.0.0", map[string]string{
		"go.mod":  "module example.org/leaf\n\ngo 1.16\n",
		"leaf.go": "package leaf\n\nconst Value = \"one\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/leaf", "v1.1.0", map[string]string{
		"go.mod":  "module example.org/leaf\n\ngo 1.16\n",
		"leaf.go": "package leaf\n\nconst Value = \"two\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/bridge", "v1.0.0", map[string]string{
		"go.mod":    "module example.org/bridge\n\ngo 1.16\n\nrequire example.org/leaf v1.1.0\n",
		"bridge.go": "package bridge\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/core", "v1.0.0", map[string]string{
		"go.mod":  "module example.org/core\n\ngo 1.16\n\nrequire (\n\texample.org/bridge v1.0.0\n\texample.org/leaf v1.0.0\n)\n",
		"core.go": "package core\n\nimport \"example.org/leaf\"\n\nconst Value = leaf.Value\n",
	})
	proxyURL := "file://" + filepath.ToSlash(proxyDir)

	swapDir := func(t *testing.T, active, alt, backup string) {
		t.Helper()
		if err := os.Rename(active, backup); err != nil {
			t.Fatalf("rename %s -> %s: %v", active, backup, err)
		}
		if err := os.Rename(alt, active); err != nil {
			t.Fatalf("rename %s -> %s: %v", alt, active, err)
		}
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			modCache := t.TempDir()
			t.Cleanup(func() {
				_ = filepath.WalkDir(modCache, func(p string, d os.DirEntry, err error) error {
					if err == nil {
						_ = os.Chmod(p, 0o700)
					}
					return nil
				})
			})
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOPROXY", proxyURL)
			t.Setenv("GOSUMDB", "off")
			t.Setenv("GOMODCACHE", modCache)

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			bridgeDir := filepath.Join(root, "bridge")
			cfgActive := filepath.Join(root, "config")
			cfgAlt := filepath.Join(root, "config_alt")
			cfgBackup := filepath.Join(root, "config_bak")
			for _, d := range []string{appDir, bridgeDir, cfgActive, cfgAlt} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// bridge is a go.work use member whose local go.mod does NOT require leaf@v1.1.0,
			// while published bridge@v1.0.0 required by core@v1.0.0 DOES require leaf@v1.1.0.
			writeFile(t, filepath.Join(bridgeDir, "go.mod"), "module example.org/bridge\n\ngo 1.16\n")
			writeFile(t, filepath.Join(bridgeDir, "bridge.go"), "package bridge\n")
			baseMod := "module example.org/app\n\ngo 1.16\n\nrequire example.org/core v1.0.0\n"
			altMod := baseMod + "\nreplace example.org/bridge v1.0.0 => " + bridgeDir + "\n"
			writeFile(t, filepath.Join(appDir, "go.mod"), baseMod)
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/core"

func main() {
	print(core.Value)
}
`)

			workBase := "go 1.16\n\nuse (\n\t" + appDir + "\n\t" + bridgeDir + "\n)\n"
			workAlt := workBase + "\nreplace example.org/bridge v1.0.0 => " + bridgeDir + "\n"
			writeFile(t, filepath.Join(cfgActive, "go.work"), workBase)
			writeFile(t, filepath.Join(cfgAlt, "go.work"), workAlt)

			// Populate go.sum covering both leaf@v1.0.0 and leaf@v1.1.0.
			cmd := exec.Command("go", "list", "-mod=mod", ".")
			cmd.Dir = appDir
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go list -mod=mod (base) failed: %v\n%s", err, out)
			}
			sumBase, err := os.ReadFile(filepath.Join(appDir, "go.sum"))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(appDir, "go.mod"), altMod)
			cmd = exec.Command("go", "list", "-mod=mod", ".")
			cmd.Dir = appDir
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go list -mod=mod (alt) failed: %v\n%s", err, out)
			}
			sumAlt, err := os.ReadFile(filepath.Join(appDir, "go.sum"))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(appDir, "go.mod"), baseMod)
			writeFile(t, filepath.Join(appDir, "go.sum"), string(sumBase)+string(sumAlt))

			workPath := filepath.Join(cfgActive, "go.work")
			t.Setenv("GOWORK", workPath)

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			var switched, restored atomic.Bool
			oldLoadHook := preloadPkgGraphBeforeLoadHook
			oldSaveHook := preloadPkgGraphBeforeSaveHook
			preloadPkgGraphBeforeLoadHook = func() {
				if switched.CompareAndSwap(false, true) {
					swapDir(t, cfgActive, cfgAlt, cfgBackup)
				}
			}
			preloadPkgGraphBeforeSaveHook = func(prefix string) {
				if prefix == "pkggraph" && switched.Load() && restored.CompareAndSwap(false, true) {
					swapDir(t, cfgActive, cfgBackup, cfgAlt)
				}
			}
			t.Cleanup(func() {
				preloadPkgGraphBeforeLoadHook = oldLoadHook
				preloadPkgGraphBeforeSaveHook = oldSaveHook
			})

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			preloadPkgGraphBeforeLoadHook = oldLoadHook
			preloadPkgGraphBeforeSaveHook = oldSaveHook
			if !switched.Load() || !restored.Load() {
				t.Fatalf("expected both hooks to fire, got switched=%t restored=%t", switched.Load(), restored.Load())
			}
			runAndCheckOutput(t, out, "build1", "one")

			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("build 2 failed: %v", err)
			}
			runAndCheckOutput(t, out, "after-restore", "two")
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("expected zero preload/pkggraph hits when dependency references workspace member version, got exe=%d app=%d",
					preloadExeHits.Load(), appHits.Load())
			}

			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("-a build failed: %v", err)
			}
			runAndCheckOutput(t, outForce, "force", "two")
		})
	}
}

func TestPreLoadGoWorkPrereleaseGoVersionPrunedToggleBackAbandonsAAndB(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}

	proxyDir := t.TempDir()
	createFileGoProxyModule(t, proxyDir, "example.org/leaf", "v1.0.0", map[string]string{
		"go.mod":  "module example.org/leaf\n\ngo 1.24\n",
		"leaf.go": "package leaf\n\nconst Value = \"one\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/leaf", "v1.1.0", map[string]string{
		"go.mod":  "module example.org/leaf\n\ngo 1.24\n",
		"leaf.go": "package leaf\n\nconst Value = \"two\"\n",
	})
	createFileGoProxyModule(t, proxyDir, "example.org/helper", "v1.0.0", map[string]string{
		"go.mod":    "module example.org/helper\n\ngo 1.24\n\nrequire example.org/leaf v1.1.0\n",
		"helper.go": "package helper\n",
	})
	// mid@v1.0.0 declares prerelease `go 1.24rc1` (pruned!). Its dependency
	// helper@v1.0.0 requires leaf@v1.1.0, which must stay pruned out.
	createFileGoProxyModule(t, proxyDir, "example.org/mid", "v1.0.0", map[string]string{
		"go.mod": "module example.org/mid\n\ngo 1.24rc1\n\nrequire example.org/helper v1.0.0\n",
		"mid.go": "package mid\n",
	})
	proxyURL := "file://" + filepath.ToSlash(proxyDir)

	swapDir := func(t *testing.T, active, alt, backup string) {
		t.Helper()
		if err := os.Rename(active, backup); err != nil {
			t.Fatalf("rename %s -> %s: %v", active, backup, err)
		}
		if err := os.Rename(alt, active); err != nil {
			t.Fatalf("rename %s -> %s: %v", alt, active, err)
		}
	}

	for _, arm := range []struct {
		name    string
		bypassA bool
	}{
		{name: "A+B", bypassA: false},
		{name: "B-only", bypassA: true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			modCache := t.TempDir()
			t.Cleanup(func() {
				_ = filepath.WalkDir(modCache, func(p string, d os.DirEntry, err error) error {
					if err == nil {
						_ = os.Chmod(p, 0o700)
					}
					return nil
				})
			})
			_, _, preloadExeHits := isolatePreloadTestEnv(t)
			t.Setenv("GOPROXY", proxyURL)
			t.Setenv("GOSUMDB", "off")
			t.Setenv("GOMODCACHE", modCache)

			root := t.TempDir()
			appDir := filepath.Join(root, "app")
			bumpDir := filepath.Join(root, "bump")
			cfgActive := filepath.Join(root, "config")
			cfgAlt := filepath.Join(root, "config_alt")
			cfgBackup := filepath.Join(root, "config_bak")
			for _, d := range []string{appDir, bumpDir, cfgActive, cfgAlt} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, filepath.Join(bumpDir, "go.mod"), "module example.org/bump\n\ngo 1.24\n\nrequire example.org/leaf v1.1.0\n")
			writeFile(t, filepath.Join(bumpDir, "bump.go"), "package bump\n")
			appMod := "module example.org/app\n\ngo 1.24\n\nrequire (\n\texample.org/leaf v1.0.0\n\texample.org/mid v1.0.0\n)\n"
			writeFile(t, filepath.Join(appDir, "go.mod"), appMod)
			writeFile(t, filepath.Join(appDir, "main.go"), `package main

import "example.org/leaf"

func main() {
	print(leaf.Value)
}
`)

			// Populate go.sum entries for app (leaf@v1.0.0, mid@v1.0.0, helper@v1.0.0) and bump (leaf@v1.1.0).
			cmd := exec.Command("go", "list", "-mod=mod", ".")
			cmd.Dir = appDir
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go list -mod=mod (app) failed: %v\n%s", err, out)
			}
			cmd = exec.Command("go", "list", "-mod=mod", ".")
			cmd.Dir = bumpDir
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go list -mod=mod (bump) failed: %v\n%s", err, out)
			}
			// Download helper@v1.0.0.mod as well so mod cache has helper if unpruned would read it.
			cmd = exec.Command("go", "mod", "download", "example.org/helper@v1.0.0")
			cmd.Dir = appDir
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY="+proxyURL, "GOSUMDB=off", "GOMODCACHE="+modCache)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go mod download helper failed: %v\n%s", err, out)
			}

			workBase := "go 1.24\n\nuse " + appDir + "\n"
			workAlt := "go 1.24\n\nuse (\n\t" + appDir + "\n\t" + bumpDir + "\n)\n"
			writeFile(t, filepath.Join(cfgActive, "go.work"), workBase)
			writeFile(t, filepath.Join(cfgAlt, "go.work"), workAlt)
			t.Setenv("GOWORK", filepath.Join(cfgActive, "go.work"))

			appHits, _ := installPkgGraphHitCounter(t)
			out := filepath.Join(t.TempDir(), "appbin")

			var switched, restored atomic.Bool
			oldLoadHook := preloadPkgGraphBeforeLoadHook
			oldSaveHook := preloadPkgGraphBeforeSaveHook
			preloadPkgGraphBeforeLoadHook = func() {
				if switched.CompareAndSwap(false, true) {
					swapDir(t, cfgActive, cfgAlt, cfgBackup)
				}
			}
			preloadPkgGraphBeforeSaveHook = func(prefix string) {
				if prefix == "pkggraph" && switched.Load() && restored.CompareAndSwap(false, true) {
					swapDir(t, cfgActive, cfgBackup, cfgAlt)
				}
			}
			t.Cleanup(func() {
				preloadPkgGraphBeforeLoadHook = oldLoadHook
				preloadPkgGraphBeforeSaveHook = oldSaveHook
			})

			conf1 := NewDefaultConf(ModeBuild)
			conf1.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf1, artifactOnly: true}); err != nil {
				t.Fatalf("build 1 failed: %v", err)
			}
			preloadPkgGraphBeforeLoadHook = oldLoadHook
			preloadPkgGraphBeforeSaveHook = oldSaveHook
			if !switched.Load() || !restored.Load() {
				t.Fatalf("expected both hooks to fire, got switched=%t restored=%t", switched.Load(), restored.Load())
			}
			runAndCheckOutput(t, out, "build1", "two")

			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf2 := NewDefaultConf(ModeBuild)
			conf2.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf2, artifactOnly: true}); err != nil {
				t.Fatalf("build 2 failed: %v", err)
			}
			runAndCheckOutput(t, out, "after-restore", "one")
			if preloadExeHits.Load() != 0 || appHits.Load() != 0 {
				t.Fatalf("expected zero preload/pkggraph hits after go 1.24rc1 pruned workspace toggle, got exe=%d app=%d",
					preloadExeHits.Load(), appHits.Load())
			}

			// Subsequent stable warm build with go 1.24rc1 dependency must hit cache cleanly.
			if arm.bypassA {
				_ = os.Remove(out)
			}
			preloadExeHits.Store(0)
			appHits.Store(0)
			conf3 := NewDefaultConf(ModeBuild)
			conf3.OutFile = out
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: conf3, artifactOnly: true}); err != nil {
				t.Fatalf("build 3 failed: %v", err)
			}
			runAndCheckOutput(t, out, "warm", "one")
			if arm.bypassA {
				if appHits.Load() != 1 {
					t.Fatalf("expected B hit=1 on stable go 1.24rc1 workspace build, got exe=%d app=%d",
						preloadExeHits.Load(), appHits.Load())
				}
			} else {
				if preloadExeHits.Load() != 1 {
					t.Fatalf("expected A hit=1 on stable go 1.24rc1 workspace build, got exe=%d app=%d",
						preloadExeHits.Load(), appHits.Load())
				}
			}

			outForce := filepath.Join(t.TempDir(), "appbin-force")
			confForce := NewDefaultConf(ModeBuild)
			confForce.OutFile = outForce
			confForce.ForceRebuild = true
			if _, err := Build(Invocation{Args: []string{"."}, Dir: appDir, Config: confForce, artifactOnly: true}); err != nil {
				t.Fatalf("-a build failed: %v", err)
			}
			runAndCheckOutput(t, outForce, "force", "one")
		})
	}
}
