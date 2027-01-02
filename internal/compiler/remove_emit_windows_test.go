package compiler

import (
	"os"
	"syscall"
	"testing"
)

func TestTransientEmitError(t *testing.T) {
	for _, code := range []syscall.Errno{32, 33} {
		if !transientEmitError(&os.PathError{Op: "remove", Err: code}) {
			t.Errorf("missing retry for Windows error %d", code)
		}
	}
	for _, err := range []error{nil, os.ErrPermission, syscall.ERROR_ACCESS_DENIED, syscall.ERROR_PATH_NOT_FOUND} {
		if transientEmitError(err) {
			t.Errorf("unexpected retry for %v", err)
		}
	}
}
