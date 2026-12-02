//go:build linux || openbsd || dragonfly

package build

import (
	"os"
	"syscall"
)

func statFileIdentity(fi os.FileInfo) (dev, ino uint64, ctimeSec, ctimeNsec int64, ok bool) {
	if fi == nil {
		return 0, 0, 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), int64(st.Ctim.Sec), int64(st.Ctim.Nsec), true
}
