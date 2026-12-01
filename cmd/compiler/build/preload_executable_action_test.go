// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
)

var (
	countingGoRootOnce sync.Once
	countingGoRootDir  string
	countingGoRootErr  error
)

// setupCountingGoWrapper builds a shared temporary GOROOT whose bin/go logs
// every Go subprocess invocation to LLGO_TEST_GO_WRAPPER_LOG before exec-ing
// the real go binary. Sharing the wrapper GOROOT lets tests reuse cached
// runtime archives while isolating each test's log file.
func setupCountingGoWrapper(t *testing.T) (logPath string, countFn func() int, resetFn func()) {
	t.Helper()
	countingGoRootOnce.Do(func() {
		realGo, err := exec.LookPath("go")
		if err != nil {
			countingGoRootErr = fmt.Errorf("lookpath go: %w", err)
			return
		}
		out, err := exec.Command(realGo, "env", "GOROOT").Output()
		if err != nil {
			countingGoRootErr = fmt.Errorf("go env GOROOT: %w", err)
			return
		}
		realGOROOT := strings.TrimSpace(string(out))
		fakeGOROOT := filepath.Join(newCacheManager().root, "test-counting-goroot")
		_ = os.RemoveAll(fakeGOROOT)
		if err := os.MkdirAll(fakeGOROOT, 0o755); err != nil {
			countingGoRootErr = err
			return
		}
		entries, err := os.ReadDir(realGOROOT)
		if err != nil {
			countingGoRootErr = fmt.Errorf("readdir GOROOT: %w", err)
			return
		}
		for _, e := range entries {
			if e.Name() == "bin" {
				continue
			}
			if err := os.Symlink(filepath.Join(realGOROOT, e.Name()), filepath.Join(fakeGOROOT, e.Name())); err != nil {
				countingGoRootErr = fmt.Errorf("symlink %s: %w", e.Name(), err)
				return
			}
		}
		binDir := filepath.Join(fakeGOROOT, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			countingGoRootErr = err
			return
		}
		realBinEntries, err := os.ReadDir(filepath.Join(realGOROOT, "bin"))
		if err != nil {
			countingGoRootErr = err
			return
		}
		for _, e := range realBinEntries {
			if e.Name() == "go" {
				continue
			}
			if err := os.Symlink(filepath.Join(realGOROOT, "bin", e.Name()), filepath.Join(binDir, e.Name())); err != nil {
				countingGoRootErr = fmt.Errorf("symlink bin/%s: %w", e.Name(), err)
				return
			}
		}
		wrapper := fmt.Sprintf("#!/bin/sh\nif [ -n \"$LLGO_TEST_GO_WRAPPER_LOG\" ]; then\n  printf '%%s\\n' \"$*\" >> \"$LLGO_TEST_GO_WRAPPER_LOG\"\nfi\nexec %q \"$@\"\n", filepath.Join(realGOROOT, "bin", "go"))
		if err := os.WriteFile(filepath.Join(binDir, "go"), []byte(wrapper), 0o755); err != nil {
			countingGoRootErr = err
			return
		}
		countingGoRootDir = fakeGOROOT
	})
	if countingGoRootErr != nil {
		t.Fatalf("setupCountingGoWrapper: %v", countingGoRootErr)
	}

	logPath = filepath.Join(t.TempDir(), "go-invocations.log")
	t.Setenv("LLGO_TEST_GO_WRAPPER_LOG", logPath)
	t.Setenv("GOROOT", countingGoRootDir)
	t.Setenv("PATH", filepath.Join(countingGoRootDir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOWORK", "off")

	countFn = func() int {
		raw, err := os.ReadFile(logPath)
		if err != nil {
			return 0
		}
		n := 0
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.TrimSpace(line) != "" {
				n++
			}
		}
		return n
	}
	resetFn = func() {
		_ = os.Remove(logPath)
	}
	return logPath, countFn, resetFn
}

func isolatePreloadTestEnv(t *testing.T) (cacheDir string, llvmCount *atomic.Int64, preloadHits *atomic.Int64) {
	t.Helper()
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	cacheDir = newCacheManager().root

	llvmCount = new(atomic.Int64)
	oldNewProg := newLLVMProgramFunc
	newLLVMProgramFunc = func(target *llvmgen.Target) llvmgen.Program {
		llvmCount.Add(1)
		return oldNewProg(target)
	}
	t.Cleanup(func() { newLLVMProgramFunc = oldNewProg })

	preloadHits = new(atomic.Int64)
	oldHitHook := preloadExecutableHitHook
	preloadExecutableHitHook = func(output string) {
		preloadHits.Add(1)
	}
	t.Cleanup(func() { preloadExecutableHitHook = oldHitHook })

	return cacheDir, llvmCount, preloadHits
}

func runAndCheckOutput(t *testing.T, bin, stage, want string) {
	t.Helper()
	got, err := exec.Command(bin).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: run %s failed: %v\n%s", stage, bin, err, got)
	}
	if string(got) != want {
		t.Fatalf("%s: output = %q, want %q", stage, string(got), want)
	}
}

func TestPreLoadExecutableZeroGoListAndZeroLLVMProgram(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	_, goCount, resetGo := setupCountingGoWrapper(t)
	_, llvmCount, preloadHits := isolatePreloadTestEnv(t)

	dir := t.TempDir()
	traceDir := t.TempDir()
	out := filepath.Join(dir, "app")
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/preloadzero\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "main.go"), "package main\nfunc main(){ print(\"hello-preload\") }\n")

	buildOnce := func(stage string, force bool) []byte {
		t.Helper()
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = out
		conf.ForceRebuild = force
		conf.BuildTrace = filepath.Join(traceDir, stage+".trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true}); err != nil {
			t.Fatalf("%s: build failed: %v", stage, err)
		}
		raw, err := os.ReadFile(conf.BuildTrace)
		if err != nil {
			t.Fatalf("%s: read trace: %v", stage, err)
		}
		return raw
	}

	// 1. Cold build populates output and preload receipt.
	resetGo()
	llvmCount.Store(0)
	preloadHits.Store(0)
	coldTrace := buildOnce("cold", false)
	if goCount() == 0 {
		t.Fatal("cold build should invoke go")
	}
	if llvmCount.Load() != 1 {
		t.Fatalf("cold build llvmProgramCount = %d, want 1", llvmCount.Load())
	}
	if preloadHits.Load() != 0 {
		t.Fatalf("cold build preloadHits = %d, want 0", preloadHits.Load())
	}
	if !bytes.Contains(coldTrace, []byte(`"linker driver"`)) {
		t.Fatal("cold build should run linker driver")
	}
	runAndCheckOutput(t, out, "cold", "hello-preload")

	// 2. Unchanged warm build hits pre-load fast path: 0 go subprocesses, 0 LLVM programs, 0 links.
	resetGo()
	llvmCount.Store(0)
	preloadHits.Store(0)
	warmTrace := buildOnce("warm", false)
	if got := goCount(); got != 0 {
		t.Fatalf("warm nochange build invoked go %d times, want 0", got)
	}
	if got := llvmCount.Load(); got != 0 {
		t.Fatalf("warm nochange build created %d LLVM programs, want 0", got)
	}
	if got := preloadHits.Load(); got != 1 {
		t.Fatalf("warm nochange build preloadHits = %d, want 1", got)
	}
	if !bytes.Contains(warmTrace, []byte(`"reuse executable"`)) || !bytes.Contains(warmTrace, []byte(`"preload":true`)) {
		t.Fatalf("warm trace missing preload reuse span: %s", warmTrace)
	}
	if bytes.Contains(warmTrace, []byte(`"load packages"`)) || bytes.Contains(warmTrace, []byte(`"linker driver"`)) {
		t.Fatalf("warm preload hit must skip package load and link: %s", warmTrace)
	}
	runAndCheckOutput(t, out, "warm", "hello-preload")

	// 3. -a (ForceRebuild) must bypass pre-load hit and perform a full rebuild.
	resetGo()
	llvmCount.Store(0)
	preloadHits.Store(0)
	forceTrace := buildOnce("force", true)
	if goCount() == 0 {
		t.Fatal("-a forced rebuild should invoke go")
	}
	if llvmCount.Load() != 1 {
		t.Fatalf("-a forced rebuild llvmProgramCount = %d, want 1", llvmCount.Load())
	}
	if preloadHits.Load() != 0 {
		t.Fatalf("-a forced rebuild preloadHits = %d, want 0", preloadHits.Load())
	}
	if bytes.Contains(forceTrace, []byte(`"reuse executable"`)) || !bytes.Contains(forceTrace, []byte(`"linker driver"`)) {
		t.Fatalf("-a forced rebuild should link and not reuse executable: %s", forceTrace)
	}
	runAndCheckOutput(t, out, "force", "hello-preload")
}

func TestPreLoadExecutableIgnoredFileEqualLengthMtimeFlip(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	_, goCount, resetGo := setupCountingGoWrapper(t)
	_, llvmCount, preloadHits := isolatePreloadTestEnv(t)

	dir := t.TempDir()
	out := filepath.Join(dir, "app")
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/ignoredflip\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "main.go"), "package main\nvar msg = \"base\"\nfunc main(){ print(msg) }\n")
	extraPath := filepath.Join(dir, "extra.go")
	origExtra := "//go:build !darwin\n\npackage main\nfunc init() { msg = \"from-extra\" }\n"
	flippedExtra := "//go:build  darwin\n\npackage main\nfunc init() { msg = \"from-extra\" }\n"
	if len(origExtra) != len(flippedExtra) {
		t.Fatalf("test fixture lengths differ: %d vs %d", len(origExtra), len(flippedExtra))
	}
	writeFile(t, extraPath, origExtra)

	buildOnce := func(stage string, force bool) {
		t.Helper()
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = out
		conf.ForceRebuild = force
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true}); err != nil {
			t.Fatalf("%s: build failed: %v", stage, err)
		}
	}

	buildOnce("cold", false)
	runAndCheckOutput(t, out, "cold", "base")

	// Confirm warm hit before flipping IgnoredFile.
	resetGo()
	llvmCount.Store(0)
	preloadHits.Store(0)
	buildOnce("warm-before", false)
	if goCount() != 0 || llvmCount.Load() != 0 || preloadHits.Load() != 1 {
		t.Fatalf("warm-before: go=%d llvm=%d preload=%d, want 0/0/1", goCount(), llvmCount.Load(), preloadHits.Load())
	}

	// Flip //go:build !darwin -> //go:build  darwin with identical byte length,
	// and restore both file mtime and directory mtime.
	fileInfo, err := os.Stat(extraPath)
	if err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, extraPath, flippedExtra)
	if err := os.Chtimes(extraPath, fileInfo.ModTime(), fileInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dir, dirInfo.ModTime(), dirInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	afterFile, err := os.Stat(extraPath)
	if err != nil {
		t.Fatal(err)
	}
	if afterFile.Size() != fileInfo.Size() || !afterFile.ModTime().Equal(fileInfo.ModTime()) {
		t.Fatalf("failed to preserve file size/mtime: size %d->%d mtime %v->%v", fileInfo.Size(), afterFile.Size(), fileInfo.ModTime(), afterFile.ModTime())
	}

	// Next incremental build MUST miss pre-load and include extra.go.
	resetGo()
	llvmCount.Store(0)
	preloadHits.Store(0)
	buildOnce("after-flip", false)
	if preloadHits.Load() != 0 || llvmCount.Load() != 1 || goCount() == 0 {
		t.Fatalf("after-flip: go=%d llvm=%d preload=%d, expected miss and rebuild", goCount(), llvmCount.Load(), preloadHits.Load())
	}
	runAndCheckOutput(t, out, "after-flip", "from-extra")

	// Verify output matches -a forced rebuild.
	buildOnce("force-check", true)
	runAndCheckOutput(t, out, "force-check", "from-extra")
}

func TestPreLoadExecutableMidBuildSourceMutationAbandonsReceipt(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	cacheDir, llvmCount, preloadHits := isolatePreloadTestEnv(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	out := filepath.Join(dir, "app")
	mainPath := filepath.Join(dir, "main.go")
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/midbuild\n\ngo 1.24\n")
	writeFile(t, mainPath, "package main\nfunc main(){ print(\"v1\") }\n")

	// Mutate main.go right before publish() verifies watched inputs.
	var mutatedOnce atomic.Bool
	oldHook := preloadExecutableBeforePublishHook
	preloadExecutableBeforePublishHook = func(output string) {
		if mutatedOnce.CompareAndSwap(false, true) {
			writeFile(t, mainPath, "package main\nfunc main(){ print(\"v2\") }\n")
		}
	}
	t.Cleanup(func() { preloadExecutableBeforePublishHook = oldHook })

	conf := NewDefaultConf(ModeBuild)
	conf.OutFile = out
	if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true}); err != nil {
		t.Fatalf("first build failed: %v", err)
	}
	if !mutatedOnce.Load() {
		t.Fatal("before-publish hook did not run")
	}
	runAndCheckOutput(t, out, "first", "v1")

	// Preload receipt for this output must have been abandoned.
	matches, err := filepath.Glob(filepath.Join(cacheDir, "executables", "preload-*.bin"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range matches {
		raw, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var pr preloadExecutableReceipt
		if unmarshalPreloadExecutableReceipt(raw, &pr) == nil && pr.OutputPath == out {
			t.Fatalf("expected preload receipt for %s to be abandoned on mid-build edit, found %s", out, m)
		}
	}

	// Next build must miss pre-load and compile v2.
	llvmCount.Store(0)
	preloadHits.Store(0)
	conf2 := NewDefaultConf(ModeBuild)
	conf2.OutFile = out
	if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err != nil {
		t.Fatalf("second build failed: %v", err)
	}
	if preloadHits.Load() != 0 || llvmCount.Load() != 1 {
		t.Fatalf("second build: preloadHits=%d llvmCount=%d, want 0/1", preloadHits.Load(), llvmCount.Load())
	}
	runAndCheckOutput(t, out, "second", "v2")

	// Subsequent unchanged build now hits pre-load cleanly.
	llvmCount.Store(0)
	preloadHits.Store(0)
	conf3 := NewDefaultConf(ModeBuild)
	conf3.OutFile = out
	if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf3, artifactOnly: true}); err != nil {
		t.Fatalf("third build failed: %v", err)
	}
	if preloadHits.Load() != 1 || llvmCount.Load() != 0 {
		t.Fatalf("third build: preloadHits=%d llvmCount=%d, want 1/0", preloadHits.Load(), llvmCount.Load())
	}
	runAndCheckOutput(t, out, "third", "v2")
}

func TestPreLoadExecutableConcurrentDifferentFlagsSameOutput(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	_, llvmCount, preloadHits := isolatePreloadTestEnv(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	out := filepath.Join(dir, "shared-app")
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/concurrentout\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "main.go"), "package main\nfunc main(){ print(variant) }\n")
	writeFile(t, filepath.Join(dir, "alpha.go"), "//go:build alpha\n\npackage main\nconst variant = \"alpha\"\n")
	writeFile(t, filepath.Join(dir, "beta.go"), "//go:build !alpha\n\npackage main\nconst variant = \"beta\"\n")

	buildWithTag := func(tag string) error {
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = out
		conf.Tags = tag
		_, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true})
		return err
	}

	// Warm both receipts sequentially first so both preload files exist.
	if err := buildWithTag("alpha"); err != nil {
		t.Fatalf("warm alpha: %v", err)
	}
	runAndCheckOutput(t, out, "warm-alpha", "alpha")
	if err := buildWithTag("beta"); err != nil {
		t.Fatalf("warm beta: %v", err)
	}
	runAndCheckOutput(t, out, "warm-beta", "beta")

	// Run concurrent builds with different tags writing to the exact same -o.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for _, tag := range []string{"alpha", "beta", "alpha", "beta"} {
		wg.Add(1)
		go func(tag string) {
			defer wg.Done()
			if err := buildWithTag(tag); err != nil {
				errs <- fmt.Errorf("tag %s: %w", tag, err)
			}
		}(tag)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	got, err := exec.Command(out).CombinedOutput()
	if err != nil {
		t.Fatalf("concurrent output unreadable/corrupt: %v (%q)", err, got)
	}
	winner := string(got)
	if winner != "alpha" && winner != "beta" {
		t.Fatalf("unexpected concurrent output %q", winner)
	}
	other := "alpha"
	if winner == "alpha" {
		other = "beta"
	}

	// Winner repeats cleanly via pre-load hit (0 LLVM programs).
	llvmCount.Store(0)
	preloadHits.Store(0)
	if err := buildWithTag(winner); err != nil {
		t.Fatalf("repeat winner %s: %v", winner, err)
	}
	if preloadHits.Load() != 1 || llvmCount.Load() != 0 {
		t.Fatalf("repeat winner %s: preloadHits=%d llvmCount=%d, want 1/0", winner, preloadHits.Load(), llvmCount.Load())
	}
	runAndCheckOutput(t, out, "repeat-winner", winner)

	// Switching to the OTHER tag MUST miss pre-load (per-output receipt cross-check)
	// and rebuild the other variant.
	llvmCount.Store(0)
	preloadHits.Store(0)
	if err := buildWithTag(other); err != nil {
		t.Fatalf("switch to %s: %v", other, err)
	}
	if preloadHits.Load() != 0 || llvmCount.Load() != 1 {
		t.Fatalf("switch to %s: preloadHits=%d llvmCount=%d, want 0/1", other, preloadHits.Load(), llvmCount.Load())
	}
	runAndCheckOutput(t, out, "switch-other", other)
}

func TestPreLoadExecutableInvalidationMatrix(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	_, llvmCount, preloadHits := isolatePreloadTestEnv(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	out := filepath.Join(dir, "app")
	assetsDir := filepath.Join(dir, "assets")
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/matrix\n\ngo 1.24\n")
	writeFile(t, filepath.Join(assetsDir, "a.txt"), "A")
	writeFile(t, filepath.Join(dir, "main.go"), `package main
import (
	"embed"
	"sort"
)
//go:embed assets/*.txt
var fs embed.FS
var extra = ""
func main() {
	entries, _ := fs.ReadDir("assets")
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	out := extra
	for _, n := range names {
		b, _ := fs.ReadFile("assets/" + n)
		out += n + "=" + string(b) + ";"
	}
	print(out)
}
`)

	runBuild := func(stage, want string, wantPreloadHit bool) {
		t.Helper()
		llvmCount.Store(0)
		preloadHits.Store(0)
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = out
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true}); err != nil {
			t.Fatalf("%s: build failed: %v", stage, err)
		}
		if wantPreloadHit {
			if preloadHits.Load() != 1 || llvmCount.Load() != 0 {
				t.Fatalf("%s: expected preload hit (got preload=%d llvm=%d)", stage, preloadHits.Load(), llvmCount.Load())
			}
		} else {
			if preloadHits.Load() != 0 || llvmCount.Load() == 0 {
				t.Fatalf("%s: expected preload miss (got preload=%d llvm=%d)", stage, preloadHits.Load(), llvmCount.Load())
			}
		}
		runAndCheckOutput(t, out, stage, want)
	}

	runBuild("cold", "a.txt=A;", false)
	runBuild("warm", "a.txt=A;", true)

	// 1. Tamper output binary -> miss & rebuild.
	writeFile(t, out, "corrupt-binary")
	_ = os.Chmod(out, 0o755)
	runBuild("tamper-output", "a.txt=A;", false)
	runBuild("warm-after-tamper", "a.txt=A;", true)

	// 2. Add new file matching //go:embed assets/*.txt -> WatchedDirs invalidates!
	writeFile(t, filepath.Join(assetsDir, "b.txt"), "B")
	runBuild("embed-add", "a.txt=A;b.txt=B;", false)
	runBuild("warm-after-embed-add", "a.txt=A;b.txt=B;", true)

	// 3. Edit embedded file content -> WatchedFiles invalidates!
	writeFile(t, filepath.Join(assetsDir, "b.txt"), "B2")
	runBuild("embed-edit", "a.txt=A;b.txt=B2;", false)

	// 4. Add a new .go file in package dir -> WatchedDirs invalidates!
	writeFile(t, filepath.Join(dir, "extra_init.go"), "package main\nfunc init() { extra = \"X:\" }\n")
	runBuild("add-go-file", "X:a.txt=A;b.txt=B2;", false)
	runBuild("warm-after-add-go", "X:a.txt=A;b.txt=B2;", true)

	// Verify preload receipt JSON round-trip sanity.
	if raw, err := json.Marshal(preloadExecutableReceipt{Version: preloadExecutableReceiptVersion}); err != nil || len(raw) == 0 {
		t.Fatalf("marshal preload receipt failed: %v", err)
	}
}

func TestPreLoadExecutableHelpersAndOverlay(t *testing.T) {
	// 1. sourceDigests.recordParsed detects mid-build content mutation.
	sd := new(sourceDigests)
	sd.recordParsed("/tmp/a.go", []byte("package a\n"))
	if sd.mutated() {
		t.Fatal("mutated() should be false after first record")
	}
	sd.recordParsed("/tmp/a.go", []byte("package a\n"))
	if sd.mutated() {
		t.Fatal("mutated() should stay false on identical bytes")
	}
	sd.recordParsed("/tmp/a.go", []byte("package a\n// changed\n"))
	if !sd.mutated() {
		t.Fatal("mutated() should be true after conflicting bytes for same path")
	}

	// 2. collectEmbedWatchedDirs watches matched dirs without walking unrelated .git.
	root := t.TempDir()
	gitDir := filepath.Join(root, ".git", "objects")
	subDir := filepath.Join(root, "assets", "nested")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "top.txt"), "top")
	writeFile(t, filepath.Join(subDir, "item.txt"), "item")
	dirs, ok := collectEmbedWatchedDirs(root, []string{"*.txt", "assets"}, []string{filepath.Join(root, "top.txt"), filepath.Join(subDir, "item.txt")})
	if !ok {
		t.Fatal("collectEmbedWatchedDirs failed")
	}
	hasNested := false
	for _, d := range dirs {
		if strings.Contains(d, ".git") {
			t.Fatalf("collectEmbedWatchedDirs walked unrelated .git dir: %s", d)
		}
		if d == filepath.Clean(subDir) {
			hasNested = true
		}
	}
	if !hasNested {
		t.Fatalf("collectEmbedWatchedDirs missed nested embed dir %s in %v", subDir, dirs)
	}

	// 3. preloadExecutableEligible rejects ForceRebuild, unsupported modes, wildcards, and external drivers.
	baseConf := NewDefaultConf(ModeBuild)
	baseConf.Goos = "darwin"
	baseConf.Goarch = runtime.GOARCH
	inv := Invocation{artifactOnly: true}
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	cleanEnv := commandEnv{environ: []string{"GOPACKAGESDRIVER=off"}}
	if runtime.GOOS == "darwin" {
		if !preloadExecutableEligible(inv, baseConf, cleanEnv, []string{"."}) {
			t.Fatal("expected base Darwin exe config to be eligible")
		}
		forceConf := *baseConf
		forceConf.ForceRebuild = true
		if preloadExecutableEligible(inv, &forceConf, cleanEnv, []string{"."}) {
			t.Fatal("ForceRebuild must not be eligible")
		}
		multiInv := Invocation{artifactOnly: true, multipleInitials: true}
		if preloadExecutableEligible(multiInv, baseConf, cleanEnv, []string{"."}) {
			t.Fatal("multipleInitials must not be eligible")
		}
		testConf := *baseConf
		testConf.Mode = ModeTest
		if preloadExecutableEligible(inv, &testConf, cleanEnv, []string{"."}) {
			t.Fatal("ModeTest must not be eligible")
		}
		for _, pat := range [][]string{{"./cmd/..."}, {"all"}, {"std"}, {"cmd"}, {"main.go"}, {"./a", "./b"}} {
			if preloadExecutableEligible(inv, baseConf, cleanEnv, pat) {
				t.Fatalf("dynamic/multi pattern %v must not be eligible", pat)
			}
		}
		extDriverEnv := commandEnv{environ: []string{"GOPACKAGESDRIVER=/tmp/fake-driver"}}
		if preloadExecutableEligible(inv, baseConf, extDriverEnv, []string{"."}) {
			t.Fatal("external GOPACKAGESDRIVER must not be eligible")
		}
	}

	// 3b. collectEmbedWatchedDirs handles go/packages absolute EmbedPatterns (incl. empty candidate dirs & all: prefix).
	absEmbedRoot := t.TempDir()
	emptyB := filepath.Join(absEmbedRoot, "data", "b")
	dirA := filepath.Join(absEmbedRoot, "data", "a")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(emptyB, 0o755); err != nil {
		t.Fatal(err)
	}
	oneTxt := filepath.Join(dirA, "one.txt")
	writeFile(t, oneTxt, "one")
	absDirs, ok := collectEmbedWatchedDirs(absEmbedRoot, []string{filepath.Join(absEmbedRoot, "data/*/*.txt"), filepath.Join(absEmbedRoot, "all:data/*/*.txt")}, []string{oneTxt})
	if !ok {
		t.Fatal("collectEmbedWatchedDirs failed on absolute patterns")
	}
	hasEmptyB := false
	for _, d := range absDirs {
		if d == filepath.Clean(emptyB) {
			hasEmptyB = true
		}
	}
	if !hasEmptyB {
		t.Fatalf("collectEmbedWatchedDirs missed empty candidate dir %s in %v", emptyB, absDirs)
	}

	// 4. preLoadExecutableKey reacts to user -overlay target file edits and ignores random sourceOverlayFile path.
	ovDir := t.TempDir()
	targetPath := filepath.Join(ovDir, "repl.go")
	writeFile(t, targetPath, "package main\nfunc f(){}\n")
	ovJSON := filepath.Join(ovDir, "overlay.json")
	writeFile(t, ovJSON, fmt.Sprintf(`{"Replace":{%q:%q}}`, filepath.Join(ovDir, "orig.go"), targetPath))

	c1 := NewDefaultConf(ModeBuild)
	c1.sourceOverlayFile = filepath.Join(ovDir, "tmp-1.json")
	ctx1 := &context{buildConf: c1, commands: commandEnv{dir: ovDir}, llvmVersion: "test"}
	cfg1 := &packages.Config{Dir: ovDir, BuildFlags: []string{"-overlay=" + c1.sourceOverlayFile, "-overlay=" + ovJSON}}
	k1 := preLoadExecutableKey(ctx1, cfg1, sourceGoConfig{}, nil, []string{"."})

	c2 := NewDefaultConf(ModeBuild)
	c2.sourceOverlayFile = filepath.Join(ovDir, "tmp-2.json")
	ctx2 := &context{buildConf: c2, commands: commandEnv{dir: ovDir}, llvmVersion: "test"}
	cfg2 := &packages.Config{Dir: ovDir, BuildFlags: []string{"-overlay=" + c2.sourceOverlayFile, "-overlay=" + ovJSON}}
	k2 := preLoadExecutableKey(ctx2, cfg2, sourceGoConfig{}, nil, []string{"."})
	if k1 == "" || k1 != k2 {
		t.Fatalf("random sourceOverlayFile should not perturb key: %q vs %q", k1, k2)
	}

	writeFile(t, targetPath, "package main\nfunc f(){ println(1) }\n")
	k3 := preLoadExecutableKey(ctx2, cfg2, sourceGoConfig{}, nil, []string{"."})
	if k3 == "" || k3 == k1 {
		t.Fatalf("user -overlay replacement edit must change key: %q vs %q", k1, k3)
	}
}

func TestPreLoadExecutableMidBuildIgnoredFileSelectionFlip(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	cacheDir, llvmCount, preloadHits := isolatePreloadTestEnv(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	out := filepath.Join(dir, "app")
	extraPath := filepath.Join(dir, "extra.go")
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/midbuildflip\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "main.go"), "package main\nvar msg = \"one\"\nfunc main(){ print(msg) }\n")
	writeFile(t, extraPath, "//go:build !darwin\n\npackage main\nfunc init() { msg = \"two\" }\n")

	// Flip extra.go from !darwin -> darwin AFTER go list returns and BEFORE
	// capturePreLoadExecutable hashes IgnoredFiles.
	var flipped atomic.Bool
	oldHook := preloadExecutableBeforeCaptureHook
	preloadExecutableBeforeCaptureHook = func() {
		if flipped.CompareAndSwap(false, true) {
			writeFile(t, extraPath, "//go:build darwin\n\npackage main\nfunc init() { msg = \"two\" }\n")
		}
	}
	t.Cleanup(func() { preloadExecutableBeforeCaptureHook = oldHook })

	conf1 := NewDefaultConf(ModeBuild)
	conf1.OutFile = out
	if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf1, artifactOnly: true}); err != nil {
		t.Fatalf("build 1 failed: %v", err)
	}
	if !flipped.Load() {
		t.Fatal("before-capture hook did not run")
	}
	runAndCheckOutput(t, out, "build1", "one")

	// Receipt must have been abandoned because extra.go no longer matches IgnoredFiles.
	matches, err := filepath.Glob(filepath.Join(cacheDir, "executables", "preload-*.bin"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range matches {
		raw, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var pr preloadExecutableReceipt
		if unmarshalPreloadExecutableReceipt(raw, &pr) == nil && pr.OutputPath == out {
			t.Fatalf("expected preload receipt for %s to be abandoned after mid-build selection flip, found %s", out, m)
		}
	}

	// Next ordinary build MUST miss pre-load and output "two".
	llvmCount.Store(0)
	preloadHits.Store(0)
	conf2 := NewDefaultConf(ModeBuild)
	conf2.OutFile = out
	if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf2, artifactOnly: true}); err != nil {
		t.Fatalf("build 2 failed: %v", err)
	}
	if preloadHits.Load() != 0 || llvmCount.Load() != 1 {
		t.Fatalf("build 2: preloadHits=%d llvmCount=%d, want 0/1", preloadHits.Load(), llvmCount.Load())
	}
	runAndCheckOutput(t, out, "build2", "two")

	// Compare against -a forced rebuild into a separate output path so we can
	// also verify that build 2 certified a reusable preload receipt for out.
	outForce := filepath.Join(t.TempDir(), "app-force")
	confForce := NewDefaultConf(ModeBuild)
	confForce.OutFile = outForce
	confForce.ForceRebuild = true
	if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: confForce, artifactOnly: true}); err != nil {
		t.Fatalf("force build failed: %v", err)
	}
	runAndCheckOutput(t, outForce, "force", "two")

	// Subsequent unchanged build now hits pre-load cleanly.
	llvmCount.Store(0)
	preloadHits.Store(0)
	conf3 := NewDefaultConf(ModeBuild)
	conf3.OutFile = out
	if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf3, artifactOnly: true}); err != nil {
		t.Fatalf("build 3 failed: %v", err)
	}
	if preloadHits.Load() != 1 || llvmCount.Load() != 0 {
		t.Fatalf("build 3: preloadHits=%d llvmCount=%d, want 1/0", preloadHits.Load(), llvmCount.Load())
	}
	runAndCheckOutput(t, out, "build3", "two")
}

func TestPreLoadExecutableEmbedEmptyDirFirstMatch(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	_, llvmCount, preloadHits := isolatePreloadTestEnv(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	out := filepath.Join(dir, "app")
	dirA := filepath.Join(dir, "data", "a")
	dirB := filepath.Join(dir, "data", "b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/embedempty\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dirA, "one.txt"), "one")
	writeFile(t, filepath.Join(dir, "main.go"), `package main
import (
	"embed"
	"io/fs"
	"sort"
	"strings"
)
//go:embed data/*/*.txt
var assets embed.FS
func main() {
	var vals []string
	_ = fs.WalkDir(assets, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, _ := assets.ReadFile(path)
		vals = append(vals, string(b))
		return nil
	})
	sort.Strings(vals)
	print(strings.Join(vals, ","))
}
`)

	run := func(stage string, force bool) {
		t.Helper()
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = out
		conf.ForceRebuild = force
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true}); err != nil {
			t.Fatalf("%s: build failed: %v", stage, err)
		}
	}

	run("cold", false)
	runAndCheckOutput(t, out, "cold", "one")

	llvmCount.Store(0)
	preloadHits.Store(0)
	run("warm", false)
	if preloadHits.Load() != 1 || llvmCount.Load() != 0 {
		t.Fatalf("warm: preloadHits=%d llvmCount=%d, want 1/0", preloadHits.Load(), llvmCount.Load())
	}

	// Add first match into pre-existing empty directory data/b.
	writeFile(t, filepath.Join(dirB, "two.txt"), "two")

	llvmCount.Store(0)
	preloadHits.Store(0)
	run("after-add", false)
	if preloadHits.Load() != 0 || llvmCount.Load() != 1 {
		t.Fatalf("after-add: preloadHits=%d llvmCount=%d, want 0/1", preloadHits.Load(), llvmCount.Load())
	}
	runAndCheckOutput(t, out, "after-add", "one,two")

	run("force", true)
	runAndCheckOutput(t, out, "force", "one,two")
}

func TestPreLoadExecutableWildcardPatternAddsSecondMain(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	_, _, preloadHits := isolatePreloadTestEnv(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	out := filepath.Join(dir, "app")
	cmdA := filepath.Join(dir, "cmd", "a")
	cmdB := filepath.Join(dir, "cmd", "b")
	if err := os.MkdirAll(cmdA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cmdB, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/wildcard\n\ngo 1.24\n")
	writeFile(t, filepath.Join(cmdA, "main.go"), "package main\nfunc main(){ print(\"a\") }\n")

	buildWildcard := func(force bool) error {
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = out
		conf.ForceRebuild = force
		_, err := Build(Invocation{Args: []string{"./cmd/..."}, Dir: dir, Config: conf, artifactOnly: true})
		return err
	}

	if err := buildWildcard(false); err != nil {
		t.Fatalf("initial ./cmd/... build failed: %v", err)
	}
	runAndCheckOutput(t, out, "initial", "a")

	// Add second main package in existing empty cmd/b directory.
	writeFile(t, filepath.Join(cmdB, "main.go"), "package main\nfunc main(){ print(\"b\") }\n")

	preloadHits.Store(0)
	errInc := buildWildcard(false)
	errForce := buildWildcard(true)
	if preloadHits.Load() != 0 {
		t.Fatalf("wildcard pattern should not hit pre-load (got %d)", preloadHits.Load())
	}
	if errForce == nil {
		t.Fatal("expected -a build to reject multiple main packages written to one file")
	}
	if errInc == nil {
		t.Fatalf("ordinary build succeeded while -a failed with: %v", errForce)
	}
}

func TestPreLoadExecutableVendorModulesTxtChange(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	_, llvmCount, preloadHits := isolatePreloadTestEnv(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	out := filepath.Join(dir, "app")
	vendorDep := filepath.Join(dir, "vendor", "example.org", "vdep")
	if err := os.MkdirAll(vendorDep, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/vendortest\n\ngo 1.24\n\nrequire example.org/vdep v1.0.0\n")
	writeFile(t, filepath.Join(vendorDep, "vdep.go"), "package vdep\nfunc Value() string { return \"vendored\" }\n")
	modulesTxt := filepath.Join(dir, "vendor", "modules.txt")
	writeFile(t, modulesTxt, "# example.org/vdep v1.0.0\n## explicit; go 1.24\nexample.org/vdep\n")
	writeFile(t, filepath.Join(dir, "main.go"), "package main\nimport \"example.org/vdep\"\nfunc main(){ print(vdep.Value()) }\n")

	buildVendor := func(force bool) error {
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = out
		conf.ForceRebuild = force
		_, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true})
		return err
	}

	if err := buildVendor(false); err != nil {
		t.Fatalf("cold vendor build failed: %v", err)
	}
	runAndCheckOutput(t, out, "cold-vendor", "vendored")

	llvmCount.Store(0)
	preloadHits.Store(0)
	if err := buildVendor(false); err != nil {
		t.Fatalf("warm vendor build failed: %v", err)
	}
	if preloadHits.Load() != 1 || llvmCount.Load() != 0 {
		t.Fatalf("warm vendor: preloadHits=%d llvmCount=%d, want 1/0", preloadHits.Load(), llvmCount.Load())
	}

	// Remove the explicit dependency marker from vendor/modules.txt.
	writeFile(t, modulesTxt, "# example.org/vdep v1.0.0\nexample.org/vdep\n")

	preloadHits.Store(0)
	errInc := buildVendor(false)
	errForce := buildVendor(true)
	if preloadHits.Load() != 0 {
		t.Fatalf("modified vendor/modules.txt should miss pre-load (got %d)", preloadHits.Load())
	}
	if errForce == nil {
		t.Fatal("expected -a build to fail on inconsistent vendoring")
	}
	if errInc == nil {
		t.Fatalf("ordinary build succeeded while -a failed with: %v", errForce)
	}
}

func TestPreLoadExecutableExternalPackagesDriverReplaced(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin native executable pre-load cache")
	}
	_, _, preloadHits := isolatePreloadTestEnv(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	out := filepath.Join(dir, "app")
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/extdriver\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "main.go"), "package main\nfunc main(){ print(\"driver-ok\") }\n")

	driverPath := filepath.Join(t.TempDir(), "fake-packages-driver")
	if err := os.WriteFile(driverPath, []byte("#!/bin/sh\necho '{\"NotHandled\":true}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOPACKAGESDRIVER", driverPath)

	buildWithDriver := func(force bool) error {
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = out
		conf.ForceRebuild = force
		_, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf, artifactOnly: true})
		return err
	}

	if err := buildWithDriver(false); err != nil {
		t.Fatalf("initial build with NotHandled external driver failed: %v", err)
	}
	runAndCheckOutput(t, out, "initial-driver", "driver-ok")

	// Replace external driver in place with one that returns an error.
	if err := os.WriteFile(driverPath, []byte("#!/bin/sh\necho 'driver boom' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	preloadHits.Store(0)
	errInc := buildWithDriver(false)
	errForce := buildWithDriver(true)
	if preloadHits.Load() != 0 {
		t.Fatalf("external GOPACKAGESDRIVER should not hit pre-load (got %d)", preloadHits.Load())
	}
	if errForce == nil {
		t.Fatal("expected -a build to fail when external driver fails")
	}
	if errInc == nil {
		t.Fatalf("ordinary build succeeded while -a failed with: %v", errForce)
	}
}
