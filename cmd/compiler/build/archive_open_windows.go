package build

import (
	"errors"
	"os"
	"syscall"
	"time"
)

const sharingViolation = syscall.Errno(32)

func openPCLNArchive(path string) (*os.File, error) {
	return openPCLNArchiveWithOpener(path, os.Open)
}

func openPCLNArchiveWithOpener(path string, open func(string) (*os.File, error)) (*os.File, error) {
	// Another compiler can briefly hold a conflicting handle while publishing
	// the same cache entry. Retry only ERROR_SHARING_VIOLATION, before reading
	// any bytes; malformed archives and permanent filesystem errors still fail.
	deadline := time.Now().Add(2 * time.Second)
	for {
		f, err := open(path)
		if !errors.Is(err, sharingViolation) || !time.Now().Before(deadline) {
			return f, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Retry a conflicting reader without unlinking the existing output.
func replaceFile(src, dst string) error {
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		err := os.Rename(src, dst)
		if delay > 80*time.Millisecond || !(errors.Is(err, sharingViolation) || errors.Is(err, syscall.ERROR_ACCESS_DENIED)) {
			return err
		}
		time.Sleep(delay)
	}
}
