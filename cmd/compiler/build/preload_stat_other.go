//go:build !darwin && !freebsd && !netbsd && !linux && !openbsd && !dragonfly

package build

import "os"

func statFileIdentity(fi os.FileInfo) (dev, ino uint64, ctimeSec, ctimeNsec int64, ok bool) {
	return 0, 0, 0, 0, false
}
