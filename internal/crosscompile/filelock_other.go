//go:build !(windows || darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package crosscompile

import (
	"os"
	"path/filepath"
	"sync"
)

var (
	fallbackLocksMu sync.Mutex
	fallbackLocks   = make(map[string]*sync.Mutex)
)

func fallbackLockForPath(name string) *sync.Mutex {
	key := filepath.Clean(name)
	fallbackLocksMu.Lock()
	defer fallbackLocksMu.Unlock()
	mu, ok := fallbackLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		fallbackLocks[key] = mu
	}
	return mu
}

func lockFileHandle(file *os.File) error {
	if _, err := file.Stat(); err != nil {
		return err
	}
	fallbackLockForPath(file.Name()).Lock()
	return nil
}

func unlockFileHandle(file *os.File) error {
	if _, err := file.Stat(); err != nil {
		return err
	}
	fallbackLockForPath(file.Name()).Unlock()
	return nil
}
