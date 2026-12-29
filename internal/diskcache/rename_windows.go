//go:build windows

package diskcache

import (
	"errors"
	"os"
	"syscall"
)

// errSharingViolation is Windows ERROR_SHARING_VIOLATION (32), which is not
// exported by the standard syscall package.
const errSharingViolation syscall.Errno = 32

func isPlatformTransientAccessErr(err error) bool {
	if err == nil {
		return false
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.ERROR_ACCESS_DENIED, errSharingViolation:
			return true
		}
	}
	return errors.Is(err, os.ErrPermission)
}

func renameAtomic(src, dst string) error {
	return renameWithRetry(src, dst)
}

func readFileResilient(path string) ([]byte, error) {
	return readFileWithRetry(path)
}

func lstatResilient(path string) (os.FileInfo, error) {
	return lstatWithRetry(path)
}
