//go:build (!unix && !windows) || aix || solaris

package diskcache

import (
	"os"
	"path/filepath"
	"sync"
)

const hasCrossProcessLock = false

// lockFile falls back to in-process per-path mutual exclusion on targets
// without syscall.Flock or Windows LockFileEx (Wasm, Plan 9, AIX, Solaris).
func lockFile(path string) (func() error, error) {
	clean := filepath.Clean(path)
	if err := os.MkdirAll(filepath.Dir(clean), 0o755); err != nil {
		return nil, err
	}
	releaseProc := acquireProcLock(clean)
	var once sync.Once
	return func() error {
		once.Do(releaseProc)
		return nil
	}, nil
}

func isTextFileBusy(err error) bool { return false }
