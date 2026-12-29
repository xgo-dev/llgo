//go:build !windows

package diskcache

import (
	"os"
	"time"
)

func isPlatformTransientAccessErr(err error) bool {
	_ = err
	return false
}

func platformRenameNoReplace(src, dst string) error {
	return os.Rename(src, dst)
}

func touchFileTime(path string, t time.Time) error {
	return os.Chtimes(path, t, t)
}

func renameAtomic(src, dst string) error {
	if transientAccessErrFn == nil {
		return callRenameReplace(src, dst)
	}
	return renameWithRetryFn(src, dst, callRenameReplace)
}

func renameIfAbsent(src, dst string) error {
	if transientAccessErrFn == nil {
		return callRenameNoReplace(src, dst)
	}
	return renameWithRetryFn(src, dst, callRenameNoReplace)
}

func readFileResilient(path string) ([]byte, error) {
	if transientAccessErrFn == nil {
		return readFileFn(path)
	}
	return readFileWithRetry(path)
}

func lstatResilient(path string) (os.FileInfo, error) {
	if transientAccessErrFn == nil {
		return lstatFn(path)
	}
	return lstatWithRetry(path)
}
