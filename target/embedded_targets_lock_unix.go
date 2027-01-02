//go:build unix && !aix && !solaris

package target

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

func lockTargetsCacheFile(path string, dirMode os.FileMode) (func() error, error) {
	clean := filepath.Clean(path)
	if err := os.MkdirAll(filepath.Dir(clean), dirMode); err != nil {
		return nil, err
	}
	releaseProc := acquireEmbeddedProcLock(clean)
	if st, err := os.Lstat(clean); err == nil && st.Mode()&os.ModeSymlink != 0 {
		releaseProc()
		return nil, fmt.Errorf("target: refusing symlink lock file %s", clean)
	}
	fileMode := os.FileMode(0o644)
	if dirMode&0o077 == 0 {
		fileMode = 0o600
	}
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_RDWR, fileMode)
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
