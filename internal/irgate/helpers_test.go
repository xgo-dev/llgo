package irgate_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/testrun"
	"github.com/xgo-dev/llgo/target"
)

var (
	e2eSharedCacheDir string
	sharedDrvOnce     sync.Once
	sharedDrvInst     *dag.Driver
	sharedDrvBE       *llvm.Backend
	sharedDrvErr      error
)

func TestMain(m *testing.M) {
	var tempCacheDir string
	if envCache := strings.TrimSpace(os.Getenv("LLGO_CACHE")); envCache != "" {
		if absCache, err := filepath.Abs(envCache); err == nil {
			e2eSharedCacheDir = absCache
		} else {
			e2eSharedCacheDir = envCache
		}
		_ = os.MkdirAll(e2eSharedCacheDir, 0o700)
	} else if dir, err := os.MkdirTemp("", "llgo-irgate-cache-*"); err == nil {
		tempCacheDir = dir
		e2eSharedCacheDir = dir
	}
	code := m.Run()
	if sharedDrvInst != nil {
		_ = sharedDrvInst.Close()
	} else if sharedDrvBE != nil {
		_ = sharedDrvBE.Close()
	}
	if tempCacheDir != "" {
		_ = os.RemoveAll(tempCacheDir)
	}
	os.Exit(code)
}

// sharedTestDriver returns a process-wide dag.Driver backed by sharedE2ECache
// so parallel E2E tests and subtests share L1/L2/plan caches, singleflight
// deduplication, and one global worker pool without oversubscribing clang.
// Callers must NOT call Close on the returned driver.
func sharedTestDriver(t *testing.T) *dag.Driver {
	t.Helper()
	drv, _ := sharedTestDriverWithBackend(t)
	return drv
}

func sharedTestDriverWithBackend(t *testing.T) (*dag.Driver, *llvm.Backend) {
	t.Helper()
	sharedDrvOnce.Do(func() {
		be, err := llvm.New(llvm.Config{CacheDir: e2eSharedCacheDir})
		if err != nil {
			sharedDrvErr = err
			return
		}
		if be.ClangPath() == "" {
			_ = be.Close()
			return
		}
		drv, err := dag.NewDriver(dag.DriverConfig{
			Backend:   be,
			CacheDir:  e2eSharedCacheDir,
			ClangPath: be.ClangPath(),
		})
		if err != nil {
			_ = be.Close()
			sharedDrvErr = err
			return
		}
		sharedDrvBE = be
		sharedDrvInst = drv
	})
	if sharedDrvErr != nil {
		t.Fatalf("sharedTestDriver: %v", sharedDrvErr)
	}
	if sharedDrvInst == nil {
		t.Skip("clang not found on PATH; skipping native E2E compile-link-run tests")
	}
	return sharedDrvInst, sharedDrvBE
}

func sharedE2ECache(t *testing.T) string {
	t.Helper()
	if e2eSharedCacheDir != "" {
		return e2eSharedCacheDir
	}
	return filepath.Join(t.TempDir(), "cache")
}

func requireNativeToolchain(t *testing.T) (*target.Spec, *llvm.Backend) {
	t.Helper()
	if runtime.GOARCH == "wasm" {
		t.Skip("native compile-link-run tests skipped under wasm")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX native E2E harness skipped on windows")
	}
	spec, err := target.Resolve("", "", "")
	if err != nil {
		t.Fatalf("target.Resolve host: %v", err)
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	if be.ClangPath() == "" {
		_ = be.Close()
		t.Skip("clang not found on PATH; skipping native E2E compile-link-run tests")
	}
	t.Cleanup(func() { _ = be.Close() })
	return spec, be
}

func newTestDriver(t *testing.T, be *llvm.Backend, cacheDir string) *dag.Driver {
	t.Helper()
	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("dag.NewDriver: %v", err)
	}
	return drv
}

func writeTestFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func runBuiltBinaryCombinedOutput(ctx context.Context, binPath string, extraEnv ...string) ([]byte, error) {
	var out bytes.Buffer
	err := testrun.RunWithETXTBSYRetry(ctx, func() error {
		out.Reset()
		cmd := exec.CommandContext(ctx, binPath)
		if len(extraEnv) > 0 {
			cmd.Env = append(os.Environ(), extraEnv...)
		}
		cmd.Stdout = &out
		cmd.Stderr = &out
		return cmd.Run()
	})
	return out.Bytes(), err
}

func runNativeBinaryStreams(t *testing.T, binPath string) (string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := testrun.RunWithETXTBSYRetry(context.Background(), func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.Command(binPath)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err != nil {
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s", binPath, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String())
}

func runNativeBinary(t *testing.T, binPath string) string {
	t.Helper()
	stdout, stderr := runNativeBinaryStreams(t, binPath)
	if stdout != "" {
		t.Fatalf("expected empty stdout for builtin println binary %s, got stdout=%q stderr=%q", binPath, stdout, stderr)
	}
	return stderr
}
