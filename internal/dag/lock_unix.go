//go:build unix

package dag

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

type refMutex struct {
	mu   sync.Mutex
	refs int
}

var (
	procLockMu  sync.Mutex
	procLockMap = make(map[string]*refMutex)
)

func acquireProcLock(cleanPath string) func() {
	procLockMu.Lock()
	rm := procLockMap[cleanPath]
	if rm == nil {
		rm = &refMutex{}
		procLockMap[cleanPath] = rm
	}
	rm.refs++
	procLockMu.Unlock()

	rm.mu.Lock()
	return func() {
		rm.mu.Unlock()
		procLockMu.Lock()
		rm.refs--
		if rm.refs == 0 {
			delete(procLockMap, cleanPath)
		}
		procLockMu.Unlock()
	}
}

// lockFile acquires both an in-process mutex and an exclusive kernel flock on
// path (creating parent directories and the lock file as needed). Kernel locks
// are released automatically if the owning process crashes or receives SIGKILL.
func lockFile(path string) (func() error, error) {
	clean := filepath.Clean(path)
	if err := os.MkdirAll(filepath.Dir(clean), 0o755); err != nil {
		return nil, err
	}
	releaseProc := acquireProcLock(clean)
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		releaseProc()
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		releaseProc()
		return nil, err
	}
	var once sync.Once
	return func() error {
		var retErr error
		once.Do(func() {
			unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			closeErr := f.Close()
			releaseProc()
			if unlockErr != nil {
				retErr = unlockErr
			} else {
				retErr = closeErr
			}
		})
		return retErr
	}, nil
}

func isTextFileBusy(err error) bool {
	return errors.Is(err, syscall.ETXTBSY)
}
