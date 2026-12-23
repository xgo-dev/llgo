//go:build !unix && !windows

package dag

import (
	"os"
	"path/filepath"
	"sync"
)

type refMutex struct {
	mu   sync.Mutex
	refs int
}

var (
	procLockMu  sync.Mutex
	procLockMap = make(map[string]*refMutex)
)

func lockFile(path string) (func() error, error) {
	clean := filepath.Clean(path)
	if err := os.MkdirAll(filepath.Dir(clean), 0o755); err != nil {
		return nil, err
	}
	procLockMu.Lock()
	rm := procLockMap[clean]
	if rm == nil {
		rm = &refMutex{}
		procLockMap[clean] = rm
	}
	rm.refs++
	procLockMu.Unlock()

	rm.mu.Lock()
	var once sync.Once
	return func() error {
		once.Do(func() {
			rm.mu.Unlock()
			procLockMu.Lock()
			rm.refs--
			if rm.refs == 0 {
				delete(procLockMap, clean)
			}
			procLockMu.Unlock()
		})
		return nil
	}, nil
}

func isTextFileBusy(err error) bool { return false }
