//go:build !windows && (!unix || aix || solaris)

package target

import (
	"os"
	"path/filepath"
	"sync"
)

func lockTargetsCacheFile(path string, dirMode os.FileMode) (func() error, error) {
	clean := filepath.Clean(path)
	if err := os.MkdirAll(filepath.Dir(clean), dirMode); err != nil {
		return nil, err
	}
	releaseProc := acquireEmbeddedProcLock(clean)
	var once sync.Once
	return func() error {
		once.Do(releaseProc)
		return nil
	}, nil
}
