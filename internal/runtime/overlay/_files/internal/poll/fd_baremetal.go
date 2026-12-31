//go:build llgo && baremetal

// Bare-metal internal/poll has no poller: GOROOT selects only fd.go,
// fd_mutex.go and sendfile.go for GOOS=none, which leaves the FD type (and
// its destroy method) to platform files that do not exist for GOOS=none.
// os's bare-metal file layer keeps only the descriptor number; raw-conn
// operations are not supported.

package poll

import "errors"

type FD struct {
	fdmu   fdMutex
	isFile bool

	// Sysfd is the bare descriptor number (0, 1 or 2 for the standard
	// streams; other values never refer to an open file).
	Sysfd int
}

func (fd *FD) destroy() error { return nil }

var errNoRawConn = errors.New("internal/poll: raw connection not supported on bare metal")

func (fd *FD) RawControl(f func(uintptr)) error { return errNoRawConn }

func (fd *FD) RawRead(f func(uintptr) bool) error { return errNoRawConn }

func (fd *FD) RawWrite(f func(uintptr) bool) error { return errNoRawConn }
