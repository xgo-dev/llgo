//go:build llgo && baremetal

// GOROOT's time package gates its zoneinfo file hooks (initLocal,
// platformZoneSources, open/read/closefd from sys_unix.go) behind the unix
// GOOS tag, so GOOS=none leaves them undefined. A bare-metal image has no
// filesystem and no TZ database: Local is UTC and the zoneinfo file loader
// reports ENOENT.

package time

import "syscall"

// platformZoneSources is empty: there is no on-disk zoneinfo tree.
var platformZoneSources []string

func initLocal() {
	localLoc.name = "UTC"
}

func open(name string) (uintptr, error) {
	return 0, syscall.ENOENT
}

func read(fd uintptr, buf []byte) (int, error) {
	return 0, syscall.EINVAL
}

func closefd(fd uintptr) {}

func preadn(fd uintptr, buf []byte, off int) error {
	return syscall.EINVAL
}
