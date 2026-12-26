//go:build !unix

package diskcache

import "os"

func verifyCacheDirSecurity(dir string, info os.FileInfo) error {
	_, _ = dir, info
	return nil
}
