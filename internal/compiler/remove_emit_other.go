//go:build !windows

package compiler

import "os"

func removeEmitDir(dir string) {
	_ = os.RemoveAll(dir)
}
