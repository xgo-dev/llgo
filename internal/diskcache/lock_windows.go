//go:build windows

package diskcache

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"
)

const (
	hasCrossProcessLock   = true
	lockfileExclusiveLock = 0x00000002
)

var (
	modKernel32      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = modKernel32.NewProc("LockFileEx")
	procUnlockFileEx = modKernel32.NewProc("UnlockFileEx")
)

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
