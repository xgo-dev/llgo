//go:build windows

package target

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"
)

const embeddedLockfileExclusive = 0x00000002

var (
	embeddedModKernel32 = syscall.NewLazyDLL("kernel32.dll")
	embeddedLockFileEx  = embeddedModKernel32.NewProc("LockFileEx")
	embeddedUnlockFile  = embeddedModKernel32.NewProc("UnlockFileEx")
)

func lockTargetsCacheFile(path string, dirMode os.FileMode) (func() error, error) {
	clean := filepath.Clean(path)
	if err := os.MkdirAll(filepath.Dir(clean), dirMode); err != nil {
		return nil, err
	}
	releaseProc := acquireEmbeddedProcLock(clean)
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		releaseProc()
		return nil, err
	}
	var ol syscall.Overlapped
	r1, _, callErr := embeddedLockFileEx.Call(
		f.Fd(),
		uintptr(embeddedLockfileExclusive),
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
			r1, _, uerr := embeddedUnlockFile.Call(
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
