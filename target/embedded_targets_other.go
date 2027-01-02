//go:build !unix

package target

import (
	"os"
	"path/filepath"
	"sync"
)

var (
	privateTempOnce sync.Once
	privateTempDir  string
)

func isTrustedDir(path string, _ bool) bool {
	st, err := os.Lstat(path)
	return err == nil && st.Mode()&os.ModeSymlink == 0 && st.IsDir()
}

func isTrustedFile(path string, wantSize int64, _ bool) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	if wantSize >= 0 && st.Size() != wantSize {
		return false
	}
	return true
}

func embeddedPrivateTempBase() string {
	privateTempOnce.Do(func() {
		if dir, err := os.MkdirTemp("", "llgo-targets-*"); err == nil {
			privateTempDir = filepath.Clean(dir)
		}
	})
	return privateTempDir
}
