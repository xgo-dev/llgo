//go:build llgo && darwin

package runtime

import "unsafe"

// macOS (darwin) edge-triggered kqueue netpoll backend using Apple
// libSystem.B.dylib kqueue/kevent directly (zero custom C glue).

const (
	darwinEvAdd     uint16 = 0x0001
	darwinEvDelete  uint16 = 0x0002
	darwinEvClear   uint16 = 0x0020
	darwinEvReceipt uint16 = 0x0040
	darwinEvError   uint16 = 0x4000
	darwinEvEOF     uint16 = 0x8000

	darwinEvfiltRead  int16 = -1
	darwinEvfiltWrite int16 = -2
	darwinEvfiltUser  int16 = -10

	darwinNoteTrigger uint32 = 0x01000000
	darwinFSetFD      int32  = 2
	darwinFDCloexec   int32  = 1
)

// darwinKeventT matches Darwin struct kevent on both arm64 and amd64 (32 bytes).
type darwinKeventT struct {
	ident  uint64
	filter int16
	flags  uint16
	fflags uint32
	data   int64
	udata  unsafe.Pointer
}

var (
	darwinKQ          int32 = -1
	darwinPollEvents  [64]darwinKeventT
	darwinScratchEv   [2]darwinKeventT
	darwinScratchOut  [2]darwinKeventT
	darwinScratchPoll darwinTimespec
)

//go:nosplit
func netpollInit() {
	if darwinKQ >= 0 {
		return
	}
	kq := darwinKqueue()
	if kq < 0 {
		return
	}
	_, _ = osFcntl(kq, darwinFSetFD, darwinFDCloexec)
	// Register an EVFILT_USER wake event for netpollBreak.
	darwinScratchEv[0] = darwinKeventT{
		ident:  0,
		filter: darwinEvfiltUser,
		flags:  darwinEvAdd | darwinEvClear,
	}
	darwinKevent(kq, unsafe.Pointer(&darwinScratchEv[0]), 1, nil, 0, nil)
	darwinKQ = kq
}

//go:nosplit
func netpollIsPollDescriptor(fd uintptr) bool {
	return darwinKQ >= 0 && fd == uintptr(darwinKQ)
}

//go:nosplit
func netpollOpen(fd uintptr, pd *pollDesc) int32 {
	if darwinKQ < 0 {
		netpollInit()
		if darwinKQ < 0 {
			return 1
		}
	}
	darwinScratchEv[0] = darwinKeventT{
		ident:  uint64(fd),
		filter: darwinEvfiltRead,
		flags:  darwinEvAdd | darwinEvClear | darwinEvReceipt,
		udata:  unsafe.Pointer(pd),
	}
	darwinScratchEv[1] = darwinKeventT{
		ident:  uint64(fd),
		filter: darwinEvfiltWrite,
		flags:  darwinEvAdd | darwinEvClear | darwinEvReceipt,
		udata:  unsafe.Pointer(pd),
	}
	n := darwinKevent(darwinKQ, unsafe.Pointer(&darwinScratchEv[0]), 2, unsafe.Pointer(&darwinScratchOut[0]), 2, nil)
	darwinScratchEv[0].udata = nil
	darwinScratchEv[1].udata = nil
	darwinScratchOut[0].udata = nil
	darwinScratchOut[1].udata = nil
	if n < 0 {
		return 1
	}
	// With EV_RECEIPT, macOS reports per-filter status in out[i].data (0 = OK).
	// Unidirectional pipes accept only EVFILT_READ (read end) or EVFILT_WRITE
	// (write end); succeed if at least one filter registered cleanly.
	readOK := n >= 1 && darwinScratchOut[0].data == 0
	writeOK := n >= 2 && darwinScratchOut[1].data == 0
	if !readOK && !writeOK {
		if n >= 1 && darwinScratchOut[0].data != 0 {
			return int32(darwinScratchOut[0].data)
		}
		return 1
	}
	return 0
}

//go:nosplit
func netpollClose(fd uintptr) int32 {
	if darwinKQ < 0 {
		return 0
	}
	darwinScratchEv[0] = darwinKeventT{
		ident:  uint64(fd),
		filter: darwinEvfiltRead,
		flags:  darwinEvDelete | darwinEvReceipt,
	}
	darwinScratchEv[1] = darwinKeventT{
		ident:  uint64(fd),
		filter: darwinEvfiltWrite,
		flags:  darwinEvDelete | darwinEvReceipt,
	}
	darwinKevent(darwinKQ, unsafe.Pointer(&darwinScratchEv[0]), 2, unsafe.Pointer(&darwinScratchOut[0]), 2, nil)
	darwinScratchOut[0].udata = nil
	darwinScratchOut[1].udata = nil
	return 0
}

//go:nosplit
func netpollArm(pd *pollDesc, mode int) {
	_, _ = pd, mode
}

//go:nosplit
func netpollBreak() {
	if darwinKQ < 0 {
		return
	}
	darwinScratchEv[0] = darwinKeventT{
		ident:  0,
		filter: darwinEvfiltUser,
		fflags: darwinNoteTrigger,
	}
	darwinKevent(darwinKQ, unsafe.Pointer(&darwinScratchEv[0]), 1, nil, 0, nil)
}

//go:nosplit
func netpollPoll(delayNs int64) int {
	if darwinKQ < 0 {
		return 0
	}
	var tsp *darwinTimespec
	if delayNs == 0 {
		darwinScratchPoll.sec = 0
		darwinScratchPoll.nsec = 0
		tsp = &darwinScratchPoll
	} else if delayNs > 0 {
		darwinScratchPoll.sec = delayNs / 1_000_000_000
		darwinScratchPoll.nsec = delayNs % 1_000_000_000
		tsp = &darwinScratchPoll
	}

	n := darwinKevent(darwinKQ, nil, 0, unsafe.Pointer(&darwinPollEvents[0]), int32(len(darwinPollEvents)), tsp)
	if n <= 0 {
		return 0
	}
	woken := 0
	for i := int32(0); i < n; i++ {
		ev := &darwinPollEvents[i]
		if ev.filter == darwinEvfiltUser || ev.udata == nil {
			continue
		}
		pd := (*pollDesc)(ev.udata)
		var mode int
		switch ev.filter {
		case darwinEvfiltRead:
			mode = 'r'
		case darwinEvfiltWrite:
			mode = 'w'
		}
		if (ev.flags & (darwinEvEOF | darwinEvError)) != 0 {
			mode = 'r' + 'w'
		}
		if mode != 0 {
			rtPollReady(pd, mode)
			woken++
		}
	}
	return woken
}
