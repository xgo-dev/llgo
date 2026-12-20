//go:build llgo && coro && darwin && !baremetal

package runtime

import (
	_ "unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	cliteos "github.com/xgo-dev/llgo/runtime/internal/clite/os"
	csyscall "github.com/xgo-dev/llgo/runtime/internal/clite/syscall"
	ctime "github.com/xgo-dev/llgo/runtime/internal/clite/time"
)

const (
	pollOverlapped = false
	evRead         = -1
	evWrite        = -2
	evUser         = -10
	evAdd          = 0x1
	evClear        = 0x20
	evEOF          = 0x8000
	noteTrigger    = 0x1000000
)

// Darwin's struct kevent. udata identifies the registration, not the fd.
type pollEvent struct {
	ident  uintptr
	filter int16
	flags  uint16
	fflags uint32
	data   int64
	key    uintptr
}

type netpollServer struct {
	kq     c.Int
	events [64]pollEvent
}

//go:linkname pollKqueue C.kqueue
func pollKqueue() c.Int

//go:linkname pollKevent C.kevent
func pollKevent(kq c.Int, changes *pollEvent, nchanges c.Int, events *pollEvent, n c.Int, timeout *ctime.Timespec) c.Int

//go:linkname pollClock C.clock_gettime_nsec_np
func pollClock(id int32) uint64

func pollNow() int64 { return int64(pollClock(8)) } // CLOCK_UPTIME_RAW

func (p *netpollServer) init() {
	p.kq = pollKqueue()
	cliteos.Fcntl(p.kq, csyscall.F_SETFD, uintptr(csyscall.FD_CLOEXEC))
	// Key zero is the scheduler wakeup, e.g. a newly earlier read deadline.
	ev := pollEvent{filter: evUser, flags: evAdd | evClear}
	if pollKevent(p.kq, &ev, 1, nil, 0, nil) < 0 {
		throw("runtime: kqueue initialization failed")
	}
}

func (p *netpollServer) open(fd, key uintptr) int {
	ev := [2]pollEvent{
		{ident: fd, filter: evRead, flags: evAdd | evClear, key: key},
		{ident: fd, filter: evWrite, flags: evAdd | evClear, key: key},
	}
	if pollKevent(p.kq, &ev[0], 2, nil, 0, nil) < 0 {
		return int(cliteos.Errno())
	}
	return 0
}

// Darwin removes both filters when the descriptor is closed.
func (p *netpollServer) close(fd uintptr) {}

func (p *netpollServer) isDescriptor(fd uintptr) bool { return fd == uintptr(p.kq) }

func netpollBreak() {
	ev := pollEvent{filter: evUser, fflags: noteTrigger}
	pollKevent(poller.server.kq, &ev, 1, nil, 0, nil)
}

func (p *netpollServer) wait(delay int64) int {
	var timeout *ctime.Timespec
	if delay >= 0 {
		timeout = &ctime.Timespec{Sec: ctime.TimeT(delay / 1e9), Nsec: c.Long(delay % 1e9)}
	}
	return int(pollKevent(p.kq, nil, 0, &p.events[0], c.Int(len(p.events)), timeout))
}

func (p *netpollServer) event(i int) (uintptr, int) {
	ev := &p.events[i]
	if ev.filter == evWrite {
		return ev.key, 'w'
	}
	if ev.flags&evEOF != 0 {
		return ev.key, 'r' + 'w'
	}
	return ev.key, 'r'
}
