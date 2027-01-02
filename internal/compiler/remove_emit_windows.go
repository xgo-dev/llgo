package compiler

import (
	"errors"
	"os"
	"syscall"
	"time"
)

func transientEmitError(err error) bool {
	// Neither constant is exported by the standard syscall package.
	const (
		sharingViolation syscall.Errno = 32
		lockViolation    syscall.Errno = 33
	)
	return errors.Is(err, sharingViolation) || errors.Is(err, lockViolation)
}

// A canceled clang may still hold its output open briefly after the worker
// exits. Retry sharing or lock violations for at most 630 ms.
func removeEmitDir(dir string) {
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		if err := os.RemoveAll(dir); delay > 320*time.Millisecond || !transientEmitError(err) {
			return
		}
		time.Sleep(delay)
	}
}
