//go:build windows

package diskcache

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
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

func winLongPath(path string) string {
	if len(path) < 248 || strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) {
		return path
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + abs[2:]
	}
	return `\\?\` + abs
}

// platformRenameNoReplace moves src to dst using MoveFileW (no replace flag).
// When dst already exists, Windows fails immediately with ERROR_ALREADY_EXISTS
// without opening or locking dst, so concurrent readers of an immutable cache
// payload never hit ERROR_SHARING_VIOLATION.
func platformRenameNoReplace(src, dst string) error {
	from, err := syscall.UTF16PtrFromString(winLongPath(src))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	to, err := syscall.UTF16PtrFromString(winLongPath(dst))
	if err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	if err := syscall.MoveFile(from, to); err != nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	return nil
}

// touchFileTime updates access and modification times using full sharing flags
// (FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE). Unlike os.Chtimes,
// which omits FILE_SHARE_READ on Windows, this never conflicts with concurrent
// readers of cached artifacts.
func touchFileTime(path string, t time.Time) error {
	p, err := syscall.UTF16PtrFromString(winLongPath(path))
	if err != nil {
		return err
	}
	h, err := syscall.CreateFile(
		p,
		syscall.FILE_WRITE_ATTRIBUTES,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	ft := syscall.NsecToFiletime(t.UnixNano())
	return syscall.SetFileTime(h, nil, &ft, &ft)
}

func renameAtomic(src, dst string) error {
	return renameWithRetryFn(src, dst, callRenameReplace)
}

func renameIfAbsent(src, dst string) error {
	return renameWithRetryFn(src, dst, callRenameNoReplace)
}

func readFileResilient(path string) ([]byte, error) {
	return readFileWithRetry(path)
}

func lstatResilient(path string) (os.FileInfo, error) {
	return lstatWithRetry(path)
}
