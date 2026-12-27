package crosscompile

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestResolveLinuxSysrootPrecedence(t *testing.T) {
	spec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	triple := spec.EffectiveTriple()

	llgoRoot := t.TempDir()
	cacheDir := t.TempDir()
	explicitDir := filepath.Join(t.TempDir(), "explicit-sysroot")
	envLLGODir := filepath.Join(t.TempDir(), "env-llgo-sysroot")
	envSysrootDir := filepath.Join(t.TempDir(), "env-sysroot")
	bundledDir := filepath.Join(llgoRoot, "crosscompile", "sysroot-"+triple)
	cachedDir := filepath.Join(cacheDir, "crosscompile", "sysroot-"+triple)

	for _, dir := range []string{explicitDir, envLLGODir, envSysrootDir, bundledDir, cachedDir} {
		if err := os.MkdirAll(filepath.Join(dir, "usr", "include"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	canonical := func(p string) string {
		resolved, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}

	envMap := map[string]string{
		"LLGO_LINUX_SYSROOT": envLLGODir,
		"SYSROOT":            envSysrootDir,
	}
	cfg := EnvConfig{
		CacheDir: cacheDir,
		LLGORoot: llgoRoot,
		Getenv:   func(k string) string { return envMap[k] },
	}

	// 1. Explicit wins over all.
	got, err := ResolveLinuxSysroot(cfg, spec, explicitDir)
	if err != nil || got.Path != canonical(explicitDir) || got.Triple != triple || got.Cached {
		t.Fatalf("explicit sysroot = %+v, %v; want %q", got, err, canonical(explicitDir))
	}

	// 2. LLGO_LINUX_SYSROOT wins over SYSROOT, bundled, cached.
	got, err = ResolveLinuxSysroot(cfg, spec, "")
	if err != nil || got.Path != canonical(envLLGODir) {
		t.Fatalf("LLGO_LINUX_SYSROOT = %+v, %v; want %q", got, err, canonical(envLLGODir))
	}

	// 3. SYSROOT wins over bundled and cached.
	delete(envMap, "LLGO_LINUX_SYSROOT")
	got, err = ResolveLinuxSysroot(cfg, spec, "")
	if err != nil || got.Path != canonical(envSysrootDir) {
		t.Fatalf("SYSROOT = %+v, %v; want %q", got, err, canonical(envSysrootDir))
	}

	// 4. Bundled wins over cached.
	delete(envMap, "SYSROOT")
	got, err = ResolveLinuxSysroot(cfg, spec, "")
	if err != nil || got.Path != canonical(bundledDir) || got.Cached {
		t.Fatalf("bundled sysroot = %+v, %v; want %q", got, err, canonical(bundledDir))
	}

	// 5. Cached used when bundled missing.
	if err := os.RemoveAll(bundledDir); err != nil {
		t.Fatal(err)
	}
	got, err = ResolveLinuxSysroot(cfg, spec, "")
	if err != nil || got.Path != canonical(cachedDir) || !got.Cached {
		t.Fatalf("cached sysroot = %+v, %v; want %q (cached=true)", got, err, canonical(cachedDir))
	}

	// 6. None present returns zero value and nil error.
	if err := os.RemoveAll(cachedDir); err != nil {
		t.Fatal(err)
	}
	got, err = ResolveLinuxSysroot(cfg, spec, "")
	if err != nil || got.Path != "" {
		t.Fatalf("missing sysroot = %+v, %v; want empty, nil", got, err)
	}
}

func TestResolveLinuxSysrootValidationErrors(t *testing.T) {
	spec, _ := target.Resolve("linux", "amd64", "")
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "missing")

	if _, err := ResolveLinuxSysroot(EnvConfig{}, spec, notDir); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("file as explicit sysroot error = %v", err)
	}
	if _, err := ResolveLinuxSysroot(EnvConfig{}, spec, missing); err == nil {
		t.Fatal("missing explicit sysroot should fail")
	}
	cfg := EnvConfig{Getenv: func(k string) string {
		if k == "LLGO_LINUX_SYSROOT" {
			return missing
		}
		return ""
	}}
	if _, err := ResolveLinuxSysroot(cfg, spec, ""); err == nil || !strings.Contains(err.Error(), "LLGO_LINUX_SYSROOT") {
		t.Fatalf("missing env sysroot error = %v", err)
	}
}

func TestEnsureLinuxSysrootDownloadCacheAndVerify(t *testing.T) {
	archivePath := createTestTarGz(t, map[string]string{
		"sysroot/usr/include/stdio.h": "#define LINUX_SYSROOT 1\n",
		"sysroot/usr/lib/libc.so":     "fake libc",
	})
	archiveBytes, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	checksum, err := FileSHA256(archivePath)
	if err != nil {
		t.Fatal(err)
	}

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/linux-arm64-sysroot.tar.gz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archiveBytes)
	}))
	defer server.Close()

	cfg := EnvConfig{CacheDir: t.TempDir()}
	dl := LinuxSysrootSpec{
		Triple:        "aarch64-unknown-linux-gnu",
		URL:           server.URL + "/linux-arm64-sysroot.tar.gz",
		SHA256:        checksum,
		ArchiveSubDir: "sysroot",
	}

	// Concurrent installs must download once and publish atomically.
	var wg sync.WaitGroup
	var firstPath string
	var mu sync.Mutex
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := EnsureLinuxSysroot(cfg, dl)
			if err != nil {
				t.Errorf("EnsureLinuxSysroot error: %v", err)
				return
			}
			if !got.Cached || got.Triple != dl.Triple {
				t.Errorf("unexpected sysroot metadata: %+v", got)
			}
			mu.Lock()
			if firstPath == "" {
				firstPath = got.Path
			} else if firstPath != got.Path {
				t.Errorf("inconsistent sysroot path: %q vs %q", got.Path, firstPath)
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if n := requests.Load(); n != 1 {
		t.Fatalf("download requests = %d, want 1", n)
	}
	header, err := os.ReadFile(filepath.Join(firstPath, "usr", "include", "stdio.h"))
	if err != nil || !strings.Contains(string(header), "LINUX_SYSROOT") {
		t.Fatalf("extracted header = %q, %v", header, err)
	}

	// Subsequent calls reuse cache offline.
	server.Close()
	cached, err := EnsureLinuxSysroot(cfg, dl)
	if err != nil || cached.Path != firstPath {
		t.Fatalf("cached EnsureLinuxSysroot = %+v, %v", cached, err)
	}
}

func TestEnsureLinuxSysrootRejectsBadChecksum(t *testing.T) {
	archivePath := createTestTarGz(t, map[string]string{"sysroot/usr/include/stdio.h": "x"})
	archiveBytes, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	server := createTestServer(t, map[string]string{"sysroot.tar.gz": string(archiveBytes)})
	defer server.Close()

	cfg := EnvConfig{CacheDir: t.TempDir()}
	dl := LinuxSysrootSpec{
		Triple:        "x86_64-unknown-linux-gnu",
		URL:           server.URL + "/sysroot.tar.gz",
		SHA256:        strings.Repeat("0", 64),
		ArchiveSubDir: "sysroot",
	}
	if _, err := EnsureLinuxSysroot(cfg, dl); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("bad checksum error = %v", err)
	}
	if _, err := os.Stat(LinuxSysrootCacheDir(cfg, dl.Triple)); !os.IsNotExist(err) {
		t.Fatalf("corrupt sysroot left cache dir behind: %v", err)
	}
}

func TestUseWithConfigLinuxCrossSysroot(t *testing.T) {
	sysrootDir := filepath.Join(t.TempDir(), "arm64-sysroot")
	if err := os.MkdirAll(filepath.Join(sysrootDir, "usr", "include"), 0o755); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(sysrootDir)
	if err != nil {
		t.Fatal(err)
	}
	export, err := UseWithConfig(UseOptions{
		GOOS:     "linux",
		GOARCH:   "arm64",
		OptLevel: OptO2,
		LTO:      LTOThin,
		Sysroot:  sysrootDir,
		Env:      EnvConfig{CacheDir: t.TempDir(), LLGORoot: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantFlag := "--sysroot=" + canonical
	if !slices.Contains(export.CCFLAGS, wantFlag) || !slices.Contains(export.LDFLAGS, wantFlag) {
		t.Fatalf("missing %s: CCFLAGS=%v LDFLAGS=%v", wantFlag, export.CCFLAGS, export.LDFLAGS)
	}
	if export.Sysroot != canonical || export.SDKPath != canonical {
		t.Fatalf("Sysroot=%q SDKPath=%q, want %q", export.Sysroot, export.SDKPath, canonical)
	}
	if export.Toolchain.ObjectFormat != ObjectFormatELF || export.LLVMTarget != "aarch64-unknown-linux-gnu" {
		t.Fatalf("unexpected Linux cross toolchain: %+v triple=%q", export.Toolchain, export.LLVMTarget)
	}
	nt := export.NativeToolchainHint()
	if nt.SDKPath != canonical {
		t.Fatalf("NativeToolchainHint().SDKPath = %q, want %q", nt.SDKPath, canonical)
	}
}
