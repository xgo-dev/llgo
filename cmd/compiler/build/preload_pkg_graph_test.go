// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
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
