package target_test

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

const espClangLicenseRel = "LICENSES/XGo-LLVM-Apache-2.0-WITH-LLVM-exception.txt"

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

func normalizeLF(data []byte) []byte {
	return bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
}

func TestEmbeddedTargetsArchiveParityWithRepo(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	repoTargets := filepath.Join(repoRoot, "targets")
	if _, err := os.Stat(filepath.Join(repoTargets, "wasi.json")); err != nil {
		t.Skipf("repo targets/ directory not available at %s: %v", repoTargets, err)
	}

	cacheDir := filepath.Join(t.TempDir(), "cache")
	embRoot := target.ResolveEmbeddedLLGORootInCache(cacheDir)
	if !target.IsValidLLGORoot(embRoot) {
		t.Fatalf("ResolveEmbeddedLLGORootInCache() = %q, want valid root", embRoot)
	}

	wantFiles := make(map[string][]byte)
	if err := filepath.WalkDir(repoTargets, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, rerr := filepath.Rel(repoTargets, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if !shouldBeInEmbeddedTargets(rel) {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		wantFiles["targets/"+rel] = normalizeLF(raw)
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", repoTargets, err)
	}

	licRaw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(espClangLicenseRel)))
	if err != nil {
		t.Fatalf("read %s: %v", espClangLicenseRel, err)
	}
	wantFiles[espClangLicenseRel] = normalizeLF(licRaw)

	gotFiles := make(map[string][]byte)
	if err := filepath.WalkDir(embRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, rerr := filepath.Rel(embRoot, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if rel == ".ready" {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		gotFiles[rel] = raw
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", embRoot, err)
	}

	for rel, want := range wantFiles {
		got, ok := gotFiles[rel]
		if !ok {
			t.Errorf("embedded archive missing %q (run \"go generate ./target\")", rel)
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("embedded archive out of sync for %q (run \"go generate ./target\")", rel)
		}
	}
	for rel := range gotFiles {
		if _, ok := wantFiles[rel]; !ok {
			t.Errorf("embedded archive contains stale file %q (run \"go generate ./target\")", rel)
		}
	}
}

func TestEmbeddedTargetsConcurrentMaterializationAndRecovery(t *testing.T) {
	if cacheDir := os.Getenv("LLGO_TEST_EMBED_RECOVER_CACHE"); cacheDir != "" {
		root := target.ResolveEmbeddedLLGORootInCache(cacheDir)
		if !target.IsValidLLGORoot(root) {
			t.Fatalf("helper failed to resolve valid root: %q", root)
		}
		if _, err := os.Stat(filepath.Join(root, "targets", "riscv-qemu.s")); err != nil {
			t.Fatalf("helper missing targets/riscv-qemu.s: %v", err)
		}
		return
	}

	cacheDir := filepath.Join(t.TempDir(), "cache")
	const workers = 8
	roots := make([]string, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			roots[idx] = target.ResolveEmbeddedLLGORootInCache(cacheDir)
		}(i)
	}
	wg.Wait()

	want := roots[0]
	if !target.IsValidLLGORoot(want) {
		t.Fatalf("concurrent ResolveEmbeddedLLGORootInCache() = %q, want valid root", want)
	}
	for i, got := range roots {
		if got != want {
			t.Fatalf("worker %d got root %q, want %q", i, got, want)
		}
	}

	// 1. Recover when a single asset is missing from an otherwise marked-ready tree.
	missingAsset := filepath.Join(want, "targets", "riscv-qemu.s")
	if err := os.Remove(missingAsset); err != nil {
		t.Fatal(err)
	}
	recovered := target.ResolveEmbeddedLLGORootInCache(cacheDir)
	if recovered != want {
		t.Fatalf("missing-asset recovery returned %q, want %q", recovered, want)
	}
	if _, err := os.Stat(missingAsset); err != nil {
		t.Fatalf("missing asset targets/riscv-qemu.s was not restored: %v", err)
	}

	// 2. Recover across racing OS processes when an incomplete destination directory exists.
	if err := os.RemoveAll(want); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(want, "targets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(want, "targets", "partial.txt"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const procs = 4
	errCh := make(chan error, procs)
	var procWG sync.WaitGroup
	for range procs {
		procWG.Add(1)
		go func() {
			defer procWG.Done()
			cmd := exec.Command(exe, "-test.run=^TestEmbeddedTargetsConcurrentMaterializationAndRecovery$")
			cmd.Env = append(os.Environ(), "LLGO_TEST_EMBED_RECOVER_CACHE="+cacheDir)
			out, cerr := cmd.CombinedOutput()
			if cerr != nil {
				errCh <- os.NewSyscallError("subprocess "+string(out), cerr)
			}
		}()
	}
	procWG.Wait()
	close(errCh)
	for perr := range errCh {
		t.Fatalf("cross-process recovery failed: %v", perr)
	}
	if _, err := os.Stat(filepath.Join(want, "targets", "partial.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected stale partial.txt to be replaced on cross-process recovery, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(want, filepath.FromSlash(espClangLicenseRel))); err != nil {
		t.Fatalf("expected ESP Clang license in recovered root: %v", err)
	}
}

func TestEmbeddedTargetsCachePriorityAndPrivateFallback(t *testing.T) {
	// Make configured cache and user cache unusable so extraction falls back to
	// the private temp cache first.
	blockerFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockerFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_CACHE", blockerFile)
	t.Setenv("HOME", blockerFile)
	t.Setenv("XDG_CACHE_HOME", blockerFile)
	t.Setenv("LocalAppData", blockerFile)

	fallbackRoot := target.ResolveEmbeddedLLGORoot()
	if !target.IsValidLLGORoot(fallbackRoot) {
		t.Fatalf("fallback ResolveEmbeddedLLGORoot() = %q, want valid root", fallbackRoot)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Lstat(fallbackRoot)
		if err != nil {
			t.Fatalf("lstat fallback root: %v", err)
		}
		if st.Mode().Perm()&0o077 != 0 {
			t.Fatalf("private fallback root perms = %04o, want owner-only (0700)", st.Mode().Perm())
		}
		parentSt, err := os.Lstat(filepath.Dir(filepath.Dir(fallbackRoot)))
		if err != nil {
			t.Fatalf("lstat private fallback base: %v", err)
		}
		if parentSt.Mode().Perm()&0o077 != 0 {
			t.Fatalf("private fallback base perms = %04o, want owner-only (0700)", parentSt.Mode().Perm())
		}
	}

	// Now provide a fresh writable configured LLGO_CACHE. Priority order must
	// materialize into the configured cache rather than reusing the warmed fallback.
	freshCache := filepath.Join(t.TempDir(), "fresh-cache")
	t.Setenv("LLGO_CACHE", freshCache)
	gotRoot := target.ResolveEmbeddedLLGORoot()
	if !target.IsValidLLGORoot(gotRoot) {
		t.Fatalf("configured cache ResolveEmbeddedLLGORoot() = %q, want valid root", gotRoot)
	}
	wantPrefix := filepath.Join(freshCache, "targets") + string(filepath.Separator)
	if !strings.HasPrefix(gotRoot, wantPrefix) {
		t.Fatalf("configured cache root = %q, want under %q (must not reuse warmed fallback %q)", gotRoot, wantPrefix, fallbackRoot)
	}

	// On Unix, reject a world-writable cached root and re-materialize cleanly.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(gotRoot, 0o777); err != nil {
			t.Fatal(err)
		}
		repaired := target.ResolveEmbeddedLLGORootInCache(freshCache)
		if repaired != gotRoot {
			t.Fatalf("repaired root = %q, want %q", repaired, gotRoot)
		}
		st, err := os.Lstat(repaired)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0o022 != 0 {
			t.Fatalf("repaired root perms = %04o, still group/world writable", st.Mode().Perm())
		}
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

	// 1. Explicit custom JSON outside any repo checkout inherits named
	//    built-in targets from the embedded fallback and records RootDir().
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
	if !target.IsValidLLGORoot(spec.RootDir()) {
		t.Fatalf("custom JSON spec.RootDir() = %q, want valid root", spec.RootDir())
	}

	// 2. Explicit targetsDir resolves named parent for an out-of-tree custom JSON
	//    without consulting process LLGO_ROOT or cwd.
	altRoot := filepath.Join(t.TempDir(), "alt-root")
	altTargets := filepath.Join(altRoot, "targets")
	if err := os.MkdirAll(altTargets, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(altTargets, "wasi.json"), []byte(`{"goos":"wasip1","goarch":"wasm","llvm-target":"wasm32-unknown-wasip1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(altTargets, "custom-parent.json"), []byte(`{"goos":"none","goarch":"riscv32","llvm-target":"riscv32-unknown-none","build-tags":["baremetal","from_alt_root"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	childJSON := filepath.Join(t.TempDir(), "child.json")
	if err := os.WriteFile(childJSON, []byte(`{"inherits":["custom-parent"],"build-tags":["child_tag"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	altSpec, err := target.ResolveWithTargetsDir("", "", childJSON, altTargets)
	if err != nil {
		t.Fatalf("ResolveWithTargetsDir(child.json, altTargets): %v", err)
	}
	if !slices.Contains(altSpec.BuildTags, "from_alt_root") || !slices.Contains(altSpec.BuildTags, "child_tag") {
		t.Fatalf("altSpec tags = %v, want from_alt_root and child_tag", altSpec.BuildTags)
	}
	if altSpec.RootDir() != altRoot {
		t.Fatalf("altSpec.RootDir() = %q, want %q", altSpec.RootDir(), altRoot)
	}

	// 3. ListNamedTargets works without an on-disk LLGO_ROOT via embedded fallback.
	names, err := target.ListNamedTargets("")
	if err != nil {
		t.Fatalf("ListNamedTargets via embedded fallback: %v", err)
	}
	for _, want := range []string{"cortex-m-mps2", "cortex-m-qemu", "riscv-qemu", "wasi", "emscripten"} {
		if !slices.Contains(names, want) {
			t.Errorf("ListNamedTargets missing %q", want)
		}
	}

	// 4. Explicit LLGO_ROOT overrides embedded fallback.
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
