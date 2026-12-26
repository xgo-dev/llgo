//go:build unix

package diskcache

import (
	"fmt"
	"os"
	"syscall"
)

func verifyCacheDirSecurity(dir string, info os.FileInfo) error {
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("diskcache: cache dir %q has insecure permissions %04o (group/other writable)", dir, perm)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return fmt.Errorf("diskcache: cannot inspect ownership of cache dir %q", dir)
	}
	if euid := os.Geteuid(); int(st.Uid) != euid {
		return fmt.Errorf("diskcache: cache dir %q is owned by uid %d, want current euid %d", dir, st.Uid, euid)
	}
	return nil
}
