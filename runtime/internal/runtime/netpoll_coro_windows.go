//go:build llgo && coro && windows && !baremetal

package runtime

import "unsafe"

const pollOverlapped = true

// Keep the prefix shared with internal/poll.operation. CancelIoEx leaves
// this operation live until the matching IOCP packet has been consumed.
type windowsPollOperation struct {
	internal, internalHigh uintptr
	offset, offsetHigh     uint32
	event                  uintptr
	runtimeCtx             uintptr
	mode                   int32
}

type netpollServer struct {
	port uintptr
	key  uintptr
	op   *windowsPollOperation
}

//go:linkname pollNow C.llgo_nanotime
func pollNow() int64

//go:linkname pollIOCPCreate C.llgo_iocp_create
func pollIOCPCreate(errno *uint32) uintptr

//go:linkname pollIOCPAssociate C.llgo_iocp_associate
func pollIOCPAssociate(port, handle, key uintptr, errno *uint32) int32

//go:linkname pollIOCPGet C.GetQueuedCompletionStatus
func pollIOCPGet(port uintptr, bytes *uint32, key *uintptr, op **windowsPollOperation, timeout uint32) int32

//go:linkname pollIOCPPost C.PostQueuedCompletionStatus
func pollIOCPPost(port uintptr, bytes uint32, key uintptr, op unsafe.Pointer) int32

func (p *netpollServer) init() {
	var errno uint32
	p.port = pollIOCPCreate(&errno)
	if p.port == 0 {
		throw("runtime: netpollinit failed")
	}
}

func (p *netpollServer) open(fd, key uintptr) int {
	var errno uint32
	pollIOCPAssociate(p.port, fd, key, &errno)
	return int(errno)
}

func (p *netpollServer) close(fd uintptr) {}

func (p *netpollServer) isDescriptor(fd uintptr) bool { return fd == p.port }

func netpollBreak() { pollIOCPPost(poller.server.port, 0, 0, nil) }

func (p *netpollServer) wait(delay int64) int {
	var bytes uint32
	pollIOCPGet(p.port, &bytes, &p.key, &p.op, uint32(pollMillis(delay)))
	// Failed I/O also has an overlapped result. A timeout or wake has none.
	if p.op == nil {
		return 0
	}
	return 1
}

func (p *netpollServer) event(i int) (uintptr, int) {
	op := p.op
	p.op = nil
	if op.runtimeCtx != p.key {
		return 0, 0
	}
	return p.key, int(op.mode)
}
