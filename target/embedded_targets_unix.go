//go:build unix

package target

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

var (
	privateTempOnce sync.Once
	privateTempDir  string
)

func isTrustedDir(path string, requirePrivate bool) bool {
	st, err := os.Lstat(path)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != uint32(os.Getuid()) {
		return false
	}
	perm := st.Mode().Perm()
	if requirePrivate {
		return perm&0o077 == 0
	}
	return perm&0o022 == 0
}

func isTrustedFile(path string, wantSize int64, requirePrivate bool) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	if wantSize >= 0 && st.Size() != wantSize {
		return false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != uint32(os.Getuid()) {
		return false
	}
	perm := st.Mode().Perm()
	if requirePrivate {
		return perm&0o077 == 0
	}
	return perm&0o022 == 0
}

func ensurePrivateDir(dir string) bool {
	if isTrustedDir(dir, true) {
		return true
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return isTrustedDir(dir, true)
	}
	_ = os.Chmod(dir, 0o700)
	return isTrustedDir(dir, true)
}

func embeddedPrivateTempBase() string {
	tmp := os.TempDir()
	if tmp != "" {
		uidDir := filepath.Join(tmp, fmt.Sprintf("llgo-targets-%d", os.Getuid()))
		if ensurePrivateDir(uidDir) {
			return uidDir
		}
	}
	privateTempOnce.Do(func() {
		if dir, err := os.MkdirTemp("", "llgo-targets-*"); err == nil {
			_ = os.Chmod(dir, 0o700)
			if isTrustedDir(dir, true) {
				privateTempDir = dir
			}
		}
	})
	return privateTempDir
}
