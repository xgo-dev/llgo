//go:build !darwin && !freebsd && !netbsd && !linux && !openbsd && !dragonfly

package dag

import "os"

const statHasCtime = false

func readFileMeta(info os.FileInfo) fileMeta {
	return fileMeta{
		mtimeNS:  info.ModTime().UnixNano(),
		size:     info.Size(),
		hasCtime: false,
	}
}
