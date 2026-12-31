package crosscompile

import (
	"archive/tar"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/crosscompile/compile/rtlib"
)

func repoRootDir(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func repoTargetsDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRootDir(t), "targets")
}

// safeTempDir returns a temporary directory whose path never contains subtest
// names or cmd.exe metacharacters such as parentheses, preventing Windows
// .cmd wrapper execution failures.
func safeTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "llgo-xcompile-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// writeTestLLGORoot creates a temporary valid LLGO_ROOT containing targets/wasi.json
// (required by target.IsValidLLGORoot) and optionally a named target JSON.
func writeTestLLGORoot(t *testing.T, targetName, targetJSON string) string {
	t.Helper()
	root := t.TempDir()
	targetsDir := filepath.Join(root, "targets")
	if err := os.MkdirAll(targetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetsDir, "wasi.json"), []byte(`{
		"llvm-target": "wasm32-unknown-wasip1",
		"cpu": "generic",
		"build-tags": ["llgo.wasm.wasi"],
		"goos": "wasip1",
		"goarch": "wasm",
		"wasm-profile": "w32",
		"wasm-provider": "wasi"
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if targetName != "" {
		if err := os.WriteFile(filepath.Join(targetsDir, targetName+".json"), []byte(targetJSON), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LLGO_ROOT", root)
	return root
}

// writeFakeESPClangFixture creates a fake bundled crosscompile/clang directory
// under root whose clang++ binary prints a deterministic Espressif clang version
// string so embedded target tests never require network access or real binaries.
func writeFakeESPClangFixture(t *testing.T, root string) string {
	t.Helper()
	clangRoot := filepath.Join(root, filepath.FromSlash(CrosscompileClangRelPath))
	binDir := filepath.Join(clangRoot, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		script := "@echo off\r\necho Espressif clang version 23.1.6 (test)\r\n"
		for _, name := range []string{"clang++.cmd", "clang.cmd", "ld.lld.cmd"} {
			if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		script := "#!/bin/sh\necho 'Espressif clang version 23.1.6 (test)'\n"
		for _, name := range []string{"clang++", "clang", "ld.lld"} {
			if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	return clangRoot
}

// writeVendoredRTFixture mirrors the repo-vendored rtlib sources into root so
// a fake LLGO root resolves them exactly like a real checkout.
func writeVendoredRTFixture(t *testing.T, root string) {
	t.Helper()
	for _, rel := range []string{
		rtlib.EspAtomicRiscv32RelPath,
		"internal/crosscompile/rtlib/divdi3_riscv32.c",
	} {
		rel = filepath.FromSlash(rel)
		data, err := os.ReadFile(filepath.Join(repoRootDir(t), rel))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFakeWasiSDKDir(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "crosscompile", "wasi-libc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func createTestTarGz(t *testing.T, files map[string]string) string {
	t.Helper()
	tempFile, err := os.CreateTemp(t.TempDir(), "test*.tar.gz")
	if err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}
	gzw := gzip.NewWriter(tempFile)
	tw := tar.NewWriter(gzw)

	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("Failed to write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("Failed to write tar content: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Failed to close tar writer: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("Failed to close gzip writer: %v", err)
	}
	if err := tempFile.Close(); err != nil {
		t.Fatalf("Failed to close temp file: %v", err)
	}
	return tempFile.Name()
}

func createTestTarXz(t *testing.T, files map[string]string) string {
	t.Helper()
	_, xzErr := exec.LookPath("xz")
	if runtime.GOOS == "windows" && xzErr != nil {
		sourceDir := t.TempDir()
		for name, content := range files {
			file := filepath.Join(sourceDir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		xzFile := filepath.Join(t.TempDir(), "test.tar.xz")
		tarCommand := filepath.Join(os.Getenv("SystemRoot"), "System32", "tar.exe")
		if output, err := exec.Command(tarCommand, "-cJf", xzFile, "-C", sourceDir, ".").CombinedOutput(); err != nil {
			t.Skipf("neither xz nor tar -cJf available to create test tar.xz: %v: %s", err, strings.TrimSpace(string(output)))
		}
		return xzFile
	}
	if xzErr != nil {
		t.Skip("xz is required to create .tar.xz fixture")
	}

	tarFile, err := os.CreateTemp(t.TempDir(), "test*.tar")
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(tarFile)
	for name, content := range files {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tarFile.Close(); err != nil {
		t.Fatal(err)
	}

	compressed, err := exec.Command("xz", "-c", tarFile.Name()).Output()
	if err != nil {
		t.Fatalf("compress test tar.xz: %v", err)
	}
	xzFile := tarFile.Name() + ".xz"
	if err := os.WriteFile(xzFile, compressed, 0o644); err != nil {
		t.Fatal(err)
	}
	return xzFile
}

func createTestServer(t *testing.T, files map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if content, exists := files[p]; exists {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte(content))
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}
