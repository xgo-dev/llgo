//go:build windows

package dag

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"
)

var (
	modKernel32      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = modKernel32.NewProc("LockFileEx")
	procUnlockFileEx = modKernel32.NewProc("UnlockFileEx")
)

const lockfileExclusiveLock = 0x00000002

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
	var ol syscall.Overlapped
	r1, _, callErr := procLockFileEx.Call(
		f.Fd(),
		uintptr(lockfileExclusiveLock),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		_ = f.Close()
		releaseProc()
		return nil, callErr
	}
	var once sync.Once
	return func() error {
		var retErr error
		once.Do(func() {
			var uol syscall.Overlapped
			r1, _, uerr := procUnlockFileEx.Call(
				f.Fd(),
				0,
				1,
				0,
				uintptr(unsafe.Pointer(&uol)),
			)
			closeErr := f.Close()
			releaseProc()
			if r1 == 0 {
				retErr = uerr
			} else {
				retErr = closeErr
			}
		})
		return retErr
	}, nil
}

func isTextFileBusy(err error) bool { return false }
