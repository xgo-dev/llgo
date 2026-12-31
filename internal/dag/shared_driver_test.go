package dag

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

var (
	pkgSharedCacheDir string
	pkgSharedDrvOnce  sync.Once
	pkgSharedDrv      *Driver
	pkgSharedBE       *llvm.Backend
	pkgSharedGoTC     *toolchain.GoToolchain
	pkgSharedSpec     *target.Spec
	pkgSharedErr      error
)

func TestMain(m *testing.M) {
	var tempCacheDir string
	if envCache := strings.TrimSpace(os.Getenv("LLGO_CACHE")); envCache != "" {
		if absCache, err := filepath.Abs(envCache); err == nil {
			pkgSharedCacheDir = absCache
		} else {
			pkgSharedCacheDir = envCache
		}
		_ = os.MkdirAll(pkgSharedCacheDir, 0o700)
	} else if dir, err := os.MkdirTemp("", "llgo-dag-pkg-cache-*"); err == nil {
		tempCacheDir = dir
		pkgSharedCacheDir = dir
	}
	code := m.Run()
	if pkgSharedDrv != nil {
		_ = pkgSharedDrv.Close()
	} else if pkgSharedBE != nil {
		_ = pkgSharedBE.Close()
	}
	if tempCacheDir != "" {
		_ = os.RemoveAll(tempCacheDir)
	}
	os.Exit(code)
}

func sharedPkgCache(t *testing.T) string {
	t.Helper()
	if pkgSharedCacheDir != "" {
		return pkgSharedCacheDir
	}
	return filepath.Join(t.TempDir(), "cache")
}

// SharedTestCacheDir exposes the unified package-wide test cache directory to
// external dag_test files.
func SharedTestCacheDir() string {
	return pkgSharedCacheDir
}

// SharedTestDriver exposes the unified package-wide dag.Driver and llvm.Backend
// to external dag_test files so both internal and external tests share L1/L2/L3
// caches, singleflight deduplication, and one CPU semaphore pool.
func SharedTestDriver() (*Driver, *llvm.Backend, error) {
	pkgSharedDrvOnce.Do(initSharedPkgDriver)
	return pkgSharedDrv, pkgSharedBE, pkgSharedErr
}

func initSharedPkgDriver() {
	spec, err := target.Resolve("", "", "")
	if err != nil {
		pkgSharedErr = err
		return
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		pkgSharedErr = err
		return
	}
	be, err := llvm.New(llvm.Config{CacheDir: pkgSharedCacheDir})
	if err != nil {
		pkgSharedErr = err
		return
	}
	drv, err := NewDriver(DriverConfig{
		Backend:     be,
		CacheDir:    pkgSharedCacheDir,
		GoToolchain: goTC,
		ClangPath:   be.ClangPath(),
	})
	if err != nil {
		_ = be.Close()
		pkgSharedErr = err
		return
	}
	pkgSharedSpec = spec
	pkgSharedGoTC = goTC
	pkgSharedBE = be
	pkgSharedDrv = drv
}

// sharedPkgDriver returns a process-wide dag.Driver backed by sharedPkgCache so
// parallel internal dag tests share L1/L2/Plan/L3 caches, singleflight
// deduplication, and one unified CPU pool. Callers must NOT Close the returned
// driver or backend.
func sharedPkgDriver(t *testing.T, needClang bool) (*Driver, *target.Spec, *toolchain.GoToolchain, *llvm.Backend) {
	t.Helper()
	if runtime.GOARCH == "wasm" || (needClang && runtime.GOOS == "windows") {
		t.Skip("native unix execution required")
	}
	pkgSharedDrvOnce.Do(initSharedPkgDriver)
	if pkgSharedErr != nil {
		t.Fatalf("sharedPkgDriver: %v", pkgSharedErr)
	}
	if needClang && pkgSharedBE.ClangPath() == "" {
		t.Skip("clang not found on PATH")
	}
	return pkgSharedDrv, pkgSharedSpec, pkgSharedGoTC, pkgSharedBE
}
