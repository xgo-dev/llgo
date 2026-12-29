//go:build !windows

package diskcache

import "os"

func isPlatformTransientAccessErr(err error) bool {
	_ = err
	return false
}

func renameAtomic(src, dst string) error {
	if transientAccessErrFn == nil {
		return renameFileFn(src, dst)
	}
	return renameWithRetry(src, dst)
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
