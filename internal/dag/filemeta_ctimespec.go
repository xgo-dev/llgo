//go:build darwin || freebsd || netbsd

package dag

import (
	"os"
	"syscall"
	"time"
)

const statHasCtime = true

func readFileMeta(info os.FileInfo) fileMeta {
	m := fileMeta{
		mtimeNS: info.ModTime().UnixNano(),
		size:    info.Size(),
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		m.dev = uint64(st.Dev)
		m.ino = uint64(st.Ino)
		m.ctimeNS = time.Unix(int64(st.Ctimespec.Sec), int64(st.Ctimespec.Nsec)).UnixNano()
		m.hasCtime = true
	}
	return m
}
