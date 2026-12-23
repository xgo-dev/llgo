//go:build !darwin && !freebsd && !netbsd && !openbsd && !dragonfly && !linux

package dag

import "os"

type fileMeta struct {
	dev      uint64
	ino      uint64
	ctimeNS  int64
	mtimeNS  int64
	size     int64
	hasCtime bool
}

func readFileMeta(info os.FileInfo) fileMeta {
	return fileMeta{
		mtimeNS:  info.ModTime().UnixNano(),
		size:     info.Size(),
		hasCtime: false,
	}
}
