//go:build llgo && coro && linux && !baremetal

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	cliteos "github.com/xgo-dev/llgo/runtime/internal/clite/os"
	csyscall "github.com/xgo-dev/llgo/runtime/internal/clite/syscall"
	ctime "github.com/xgo-dev/llgo/runtime/internal/clite/time"
)

const (
	pollOverlapped = false
	epollIn        = 0x1
	epollOut       = 0x4
	epollErr       = 0x8
	epollHup       = 0x10
	epollRDHup     = 0x2000
	epollET        = 1 << 31
	epollAdd       = 1
	epollDel       = 2
)

type netpollServer struct {
	epfd, wake c.Int
	events     [64]pollEvent
}

//go:linkname pollEpollCreate C.epoll_create1
func pollEpollCreate(flags c.Int) c.Int

//go:linkname pollEventfd C.eventfd
func pollEventfd(value uint32, flags c.Int) c.Int

//go:linkname pollEpollCtl C.epoll_ctl
func pollEpollCtl(epfd, op, fd c.Int, event *pollEvent) c.Int

//go:linkname pollEpollWait C.epoll_wait
func pollEpollWait(epfd c.Int, events *pollEvent, n, ms c.Int) c.Int

func pollNow() int64 {
	var t ctime.Timespec
	ctime.ClockGettime(1, &t) // CLOCK_MONOTONIC
	return int64(t.Sec)*1e9 + int64(t.Nsec)
}

func (p *netpollServer) init() {
	p.epfd = pollEpollCreate(csyscall.O_CLOEXEC)
	p.wake = pollEventfd(0, csyscall.O_CLOEXEC|csyscall.O_NONBLOCK)
	ev := pollEvent{events: epollIn}
	if pollEpollCtl(p.epfd, epollAdd, p.wake, &ev) < 0 {
		throw("runtime: epoll initialization failed")
	}
}

func (p *netpollServer) open(fd, key uintptr) int {
	ev := pollEvent{
		events: epollIn | epollOut | epollRDHup | epollET,
		key:    [2]uint32{uint32(key), uint32(uint64(key) >> 32)},
	}
	if pollEpollCtl(p.epfd, epollAdd, c.Int(fd), &ev) < 0 {
		return int(cliteos.Errno())
	}
	return 0
}

func (p *netpollServer) close(fd uintptr) {
	pollEpollCtl(p.epfd, epollDel, c.Int(fd), nil)
}

func (p *netpollServer) isDescriptor(fd uintptr) bool {
	return fd == uintptr(p.epfd) || fd == uintptr(p.wake)
}

func netpollBreak() {
	one := uint64(1)
	for cliteos.Write(poller.server.wake, unsafe.Pointer(&one), 8) < 0 && cliteos.Errno() == c.Int(csyscall.EINTR) {
	}
}

func (p *netpollServer) wait(delay int64) int {
	return int(pollEpollWait(p.epfd, &p.events[0], c.Int(len(p.events)), c.Int(pollMillis(delay))))
}

func (p *netpollServer) event(i int) (uintptr, int) {
	ev := &p.events[i]
	key := uintptr(uint64(ev.key[0]) | uint64(ev.key[1])<<32)
	if key == 0 {
		var count uint64
		cliteos.Read(p.wake, unsafe.Pointer(&count), 8)
		return 0, 0
	}
	var mode int
	if ev.events&(epollIn|epollRDHup|epollErr|epollHup) != 0 {
		mode += 'r'
	}
	if ev.events&(epollOut|epollErr|epollHup) != 0 {
		mode += 'w'
	}
	return key, mode
}
