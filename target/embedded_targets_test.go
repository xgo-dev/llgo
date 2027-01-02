package target_test

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func shouldBeInEmbeddedTargets(rel string) bool {
	if strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.") {
		return false
	}
	switch filepath.Ext(rel) {
	case ".json", ".ld", ".s", ".S", ".c", ".js", ".mjs":
		return true
	default:
		return false
	}
}

func TestEmbeddedTargetsArchiveParityWithRepo(t *testing.T) {
	repoTargets, err := filepath.Abs(filepath.Join("..", "targets"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repoTargets, "wasi.json")); err != nil {
		t.Skipf("repo targets/ directory not available at %s: %v", repoTargets, err)
	}

	cacheDir := filepath.Join(t.TempDir(), "cache")
	t.Setenv("LLGO_CACHE", cacheDir)
	embRoot := target.ResolveEmbeddedLLGORoot()
	if !target.IsValidLLGORoot(embRoot) {
		t.Fatalf("ResolveEmbeddedLLGORoot() = %q, want valid root", embRoot)
	}
	embTargets := filepath.Join(embRoot, "targets")

	collect := func(root string, filter func(string) bool) map[string][]byte {
		t.Helper()
		files := make(map[string][]byte)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return rerr
			}
			rel = filepath.ToSlash(rel)
			if filter != nil && !filter(rel) {
				return nil
			}
			raw, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			files[rel] = raw
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
		return files
	}

	wantFiles := collect(repoTargets, shouldBeInEmbeddedTargets)
	gotFiles := collect(embTargets, nil)

	for rel, want := range wantFiles {
		got, ok := gotFiles[rel]
		if !ok {
			t.Errorf("embedded targets archive missing %q (run \"go generate ./target\")", rel)
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("embedded targets archive out of sync for %q (run \"go generate ./target\")", rel)
		}
	}
	for rel := range gotFiles {
		if _, ok := wantFiles[rel]; !ok {
			t.Errorf("embedded targets archive contains stale file %q (run \"go generate ./target\")", rel)
		}
	}
}

func TestEmbeddedTargetsConcurrentMaterializationAndRecovery(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "cache")
	t.Setenv("LLGO_CACHE", cacheDir)

	const workers = 8
	roots := make([]string, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			roots[idx] = target.ResolveEmbeddedLLGORoot()
		}(i)
	}
	wg.Wait()

	want := roots[0]
	if !target.IsValidLLGORoot(want) {
		t.Fatalf("concurrent ResolveEmbeddedLLGORoot() = %q, want valid root", want)
	}
	for i, got := range roots {
		if got != want {
			t.Fatalf("worker %d got root %q, want %q", i, got, want)
		}
	}

	// Simulate an interrupted prior extraction (directory exists without .ready marker)
	// and verify materialization recovers cleanly.
	if err := os.RemoveAll(want); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(want, "targets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(want, "targets", "partial.txt"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	recovered := target.ResolveEmbeddedLLGORoot()
	if recovered != want || !target.IsValidLLGORoot(recovered) {
		t.Fatalf("recovered root = %q, want valid %q", recovered, want)
	}
	if _, err := os.Stat(filepath.Join(recovered, "targets", "partial.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected stale partial.txt to be replaced on recovery, stat err=%v", err)
	}
}

func TestEmbeddedTargetsPrecedenceAndCustomJSONInheritance(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "cache")
	t.Setenv("LLGO_CACHE", cacheDir)
	t.Setenv("LLGO_ROOT", "")
	t.Chdir(t.TempDir())
	restoreExe := target.SetExecutablePathForTest(func() (string, error) {
		return "", os.ErrNotExist
	})
	defer restoreExe()

	// 1. Explicit custom JSON outside any repo checkout can inherit named
	//    built-in targets from the embedded fallback.
	customDir := t.TempDir()
	customJSON := filepath.Join(customDir, "my-rv32.json")
	if err := os.WriteFile(customJSON, []byte(`{
		"inherits": ["riscv-qemu"],
		"build-tags": ["custom_overlay"],
		"default-stack-size": 32768
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err := target.Resolve("", "", customJSON)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", customJSON, err)
	}
	if spec.EffectiveTriple() != "riscv32-unknown-none" || spec.DefaultStackSize != 32768 {
		t.Fatalf("custom JSON resolved to triple=%q stack=%d", spec.EffectiveTriple(), spec.DefaultStackSize)
	}
	if !slices.Contains(spec.BuildTags, "custom_overlay") || !slices.Contains(spec.BuildTags, "virt") {
		t.Fatalf("custom JSON tags = %v, want custom_overlay and virt", spec.BuildTags)
	}

	// 2. ListNamedTargets works without an on-disk LLGO_ROOT via embedded fallback.
	names, err := target.ListNamedTargets("")
	if err != nil {
		t.Fatalf("ListNamedTargets via embedded fallback: %v", err)
	}
	for _, want := range []string{"cortex-m-mps2", "cortex-m-qemu", "riscv-qemu", "wasi", "emscripten"} {
		if !slices.Contains(names, want) {
			t.Errorf("ListNamedTargets missing %q", want)
		}
	}

	// 3. Explicit LLGO_ROOT overrides embedded fallback.
	envRoot := filepath.Join(t.TempDir(), "override-root")
	envTargets := filepath.Join(envRoot, "targets")
	if err := os.MkdirAll(envTargets, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envTargets, "wasi.json"), []byte(`{"goos":"wasip1","goarch":"wasm","llvm-target":"wasm32-unknown-wasip1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envTargets, "riscv-qemu.json"), []byte(`{"goos":"none","goarch":"riscv32","llvm-target":"riscv32-unknown-none","build-tags":["baremetal","override_winner"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_ROOT", envRoot)
	overrideSpec, err := target.Resolve("", "", "riscv-qemu")
	if err != nil {
		t.Fatalf("Resolve(riscv-qemu) with LLGO_ROOT override: %v", err)
	}
	if !slices.Contains(overrideSpec.BuildTags, "override_winner") {
		t.Fatalf("LLGO_ROOT override did not take precedence over embedded fallback: tags=%v", overrideSpec.BuildTags)
	}
}

func TestRISCVQEMUTargetMetadata(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")
	spec, err := target.ResolveWithTargetsDir("", "", "riscv-qemu", targetsDir)
	if err != nil {
		t.Fatalf("Resolve(riscv-qemu): %v", err)
	}
	if spec.EffectiveTriple() != "riscv32-unknown-none" {
		t.Fatalf("Triple = %q, want riscv32-unknown-none", spec.EffectiveTriple())
	}
	if spec.CPU != "generic-rv32" || spec.TargetABI != "ilp32" {
		t.Fatalf("CPU/TargetABI = %q/%q, want generic-rv32/ilp32", spec.CPU, spec.TargetABI)
	}
	if spec.LinkerScript != "targets/riscv-qemu.ld" {
		t.Fatalf("LinkerScript = %q, want targets/riscv-qemu.ld", spec.LinkerScript)
	}
	if !slices.Equal(spec.ExtraFiles, []string{"targets/riscv-qemu.s", "targets/riscv-qemu.c"}) {
		t.Fatalf("ExtraFiles = %v, want [targets/riscv-qemu.s targets/riscv-qemu.c]", spec.ExtraFiles)
	}
	for _, wantTag := range []string{"virt", "qemu", "baremetal", "llgo.baremetal.stdio", "llgo.baremetal.cstdio", "llgo.singlecontext"} {
		if !slices.Contains(spec.BuildTags, wantTag) {
			t.Errorf("BuildTags = %v, missing %q", spec.BuildTags, wantTag)
		}
	}
	if !strings.Contains(spec.Emulator, "qemu-system-riscv32") || !strings.Contains(spec.Emulator, "-machine virt") || !strings.Contains(spec.Emulator, "{}") {
		t.Fatalf("Emulator = %q, want qemu-system-riscv32 -machine virt ... {}", spec.Emulator)
	}
	if spec.DebugServer == "" || spec.DefaultStackSize < 16384 {
		t.Fatalf("DebugServer=%q DefaultStackSize=%d", spec.DebugServer, spec.DefaultStackSize)
	}
}
