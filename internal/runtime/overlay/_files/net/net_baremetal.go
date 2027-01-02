//go:build llgo && baremetal

package net

// Bare-metal lwIP backend for the Go standard library net package.
//
// Replaces only the OS/syscall touchpoints (ipStackCapabilities.probe,
// internetSocket, netFD I/O & lifecycle, sockopt helpers, TCPConn splice
// shortcuts, and Resolver lookups) so callers and stdlib packages such as
// net/http get genuine *net.TCPConn, *net.UDPConn, *net.TCPListener, and
// standard net.Conn / net.PacketConn / net.Listener semantics over lwIP
// without POSIX syscalls or /etc/resolv.conf.

import (
	"context"
	"internal/poll"
	"io"
	"net/netip"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"
	_ "unsafe"

	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
)

//go:linkname llgoNetSocket C.llgo_net_socket
func llgoNetSocket(fd *int32) int32

//go:linkname llgoNetDgramSocket C.llgo_net_dgram_socket
func llgoNetDgramSocket(fd *int32) int32

//go:linkname llgoNetConnect C.llgo_net_connect
func llgoNetConnect(fd int32, ip uint32, port int32) int32

//go:linkname llgoNetBind C.llgo_net_bind
func llgoNetBind(fd int32, ip uint32, port int32) int32

//go:linkname llgoNetBindListenIP C.llgo_net_bind_listen_ip
func llgoNetBindListenIP(fd int32, ipWord uint32, port int32, backlog int32) int32

//go:linkname llgoNetAcceptPeer C.llgo_net_accept_peer
func llgoNetAcceptPeer(fd int32, connFd *int32, ipWord *uint32, port *int32) int32

//go:linkname llgoNetPoll C.llgo_net_poll
func llgoNetPoll(fd int32, wantWrite int32, timeoutMs int32, ready *int32) int32

//go:linkname llgoNetSockError C.llgo_net_sock_error
func llgoNetSockError(fd int32, err *int32) int32

//go:linkname llgoNetRecv C.llgo_net_recv
func llgoNetRecv(fd int32, buf *uint8, length int32, n *int32) int32

//go:linkname llgoNetSend C.llgo_net_send
func llgoNetSend(fd int32, buf *uint8, length int32, n *int32) int32

//go:linkname llgoNetRecvFrom C.llgo_net_recvfrom
func llgoNetRecvFrom(fd int32, buf *uint8, length int32, ip *uint32, port *int32, n *int32) int32

//go:linkname llgoNetSendTo C.llgo_net_sendto
func llgoNetSendTo(fd int32, buf *uint8, length int32, ip uint32, port int32, n *int32) int32

//go:linkname llgoNetShutdown C.llgo_net_shutdown
func llgoNetShutdown(fd int32, how int32) int32

//go:linkname llgoNetClose C.llgo_net_close
func llgoNetClose(fd int32) int32

//go:linkname llgoNetResolve C.llgo_net_resolve
func llgoNetResolve(host *uint8, hostLen int32, ip *uint32) int32

// netFD is the bare-metal counterpart of GOROOT's fd_posix.go netFD.
type netFD struct {
	// mu serializes lwIP socket operations and deadline state on this fd.
	// lwIP's netconn/socket API is not safe for concurrent calls without
	// LWIP_NETCONN_FULLDUPLEX, while net.Conn allows concurrent Read, Write,
	// Close and SetDeadline.
	mu          sync.Mutex
	pfd         poll.FD
	family      int
	sotype      int
	isConnected bool
	net         string
	laddr       Addr
	raddr       Addr
}

func (fd *netFD) name() string {
	var ls, rs string
	if fd.laddr != nil {
		ls = fd.laddr.String()
	}
	if fd.raddr != nil {
		rs = fd.raddr.String()
	}
	return fd.net + ":" + ls + "->" + rs
}

func (fd *netFD) setAddr(laddr, raddr Addr) {
	fd.laddr = laddr
	fd.raddr = raddr
}

func (fd *netFD) closeRead() error  { return fd.shutdown(syscall.SHUT_RD) }
func (fd *netFD) closeWrite() error { return fd.shutdown(syscall.SHUT_WR) }

type sockaddr interface {
	Addr
	family() int
	isWildcard() bool
	sockaddr(family int) (syscall.Sockaddr, error)
	toLocal(net string) sockaddr
}

func ipToSockaddrInet4(ip IP, port int) (syscall.SockaddrInet4, error) {
	if len(ip) == 0 {
		ip = IPv4zero
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return syscall.SockaddrInet4{}, &OpError{Op: "sockaddr", Net: "", Err: syscall.EINVAL}
	}
	sa := syscall.SockaddrInet4{Port: port}
	copy(sa.Addr[:], ip4)
	return sa, nil
}

func ipToSockaddr(family int, ip IP, port int, zone string) (syscall.Sockaddr, error) {
	if family == syscall.AF_INET6 {
		return nil, syscall.EAFNOSUPPORT
	}
	sa, err := ipToSockaddrInet4(ip, port)
	if err != nil {
		return nil, err
	}
	return &sa, nil
}

func (a *TCPAddr) family() int { return syscall.AF_INET }
func (a *TCPAddr) sockaddr(family int) (syscall.Sockaddr, error) {
	if a == nil {
		return nil, nil
	}
	return ipToSockaddr(family, a.IP, a.Port, a.Zone)
}
func (a *TCPAddr) toLocal(net string) sockaddr {
	return &TCPAddr{IP: IPv4(127, 0, 0, 1), Port: a.Port, Zone: a.Zone}
}

func (a *UDPAddr) family() int { return syscall.AF_INET }
func (a *UDPAddr) sockaddr(family int) (syscall.Sockaddr, error) {
	if a == nil {
		return nil, nil
	}
	return ipToSockaddr(family, a.IP, a.Port, a.Zone)
}
func (a *UDPAddr) toLocal(net string) sockaddr {
	return &UDPAddr{IP: IPv4(127, 0, 0, 1), Port: a.Port, Zone: a.Zone}
}

func (a *IPAddr) family() int { return syscall.AF_INET }
func (a *IPAddr) sockaddr(family int) (syscall.Sockaddr, error) {
	if a == nil {
		return nil, nil
	}
	return ipToSockaddr(family, a.IP, 0, a.Zone)
}
func (a *IPAddr) toLocal(net string) sockaddr {
	return &IPAddr{IP: IPv4(127, 0, 0, 1), Zone: a.Zone}
}

func (a *UnixAddr) family() int { return syscall.AF_UNIX }
func (a *UnixAddr) sockaddr(family int) (syscall.Sockaddr, error) {
	if a == nil {
		return nil, nil
	}
	return &syscall.SockaddrUnix{Name: a.Name}, nil
}
func (a *UnixAddr) toLocal(net string) sockaddr { return &UnixAddr{Name: a.Name, Net: a.Net} }

func sockaddrToTCP(sa syscall.Sockaddr) Addr {
	if x, ok := sa.(*syscall.SockaddrInet4); ok {
		return &TCPAddr{IP: x.Addr[:], Port: x.Port}
	}
	return nil
}
func sockaddrToUDP(sa syscall.Sockaddr) Addr {
	if x, ok := sa.(*syscall.SockaddrInet4); ok {
		return &UDPAddr{IP: x.Addr[:], Port: x.Port}
	}
	return nil
}
func sockaddrToIP(sa syscall.Sockaddr) Addr {
	if x, ok := sa.(*syscall.SockaddrInet4); ok {
		return &IPAddr{IP: x.Addr[:]}
	}
	return nil
}
func sockaddrToUnix(sa syscall.Sockaddr) Addr {
	if x, ok := sa.(*syscall.SockaddrUnix); ok {
		return &UnixAddr{Name: x.Name, Net: "unix"}
	}
	return nil
}
func sockaddrToUnixgram(sa syscall.Sockaddr) Addr {
	if x, ok := sa.(*syscall.SockaddrUnix); ok {
		return &UnixAddr{Name: x.Name, Net: "unixgram"}
	}
	return nil
}
func sockaddrToUnixpacket(sa syscall.Sockaddr) Addr {
	if x, ok := sa.(*syscall.SockaddrUnix); ok {
		return &UnixAddr{Name: x.Name, Net: "unixpacket"}
	}
	return nil
}

func (fd *netFD) addrFunc() func(syscall.Sockaddr) Addr {
	switch fd.family {
	case syscall.AF_INET:
		switch fd.sotype {
		case syscall.SOCK_STREAM:
			return sockaddrToTCP
		case syscall.SOCK_DGRAM:
			return sockaddrToUDP
		case syscall.SOCK_RAW:
			return sockaddrToIP
		}
	case syscall.AF_UNIX:
		switch fd.sotype {
		case syscall.SOCK_STREAM:
			return sockaddrToUnix
		case syscall.SOCK_DGRAM:
			return sockaddrToUnixgram
		case syscall.SOCK_SEQPACKET:
			return sockaddrToUnixpacket
		}
	}
	return func(syscall.Sockaddr) Addr { return nil }
}

const cgoAvailable = false

func cgoLookupHost(ctx context.Context, name string) (addrs []string, err error) {
	return nil, syscall.EINVAL
}
func cgoLookupPort(ctx context.Context, network, service string) (port int, err error) {
	return 0, syscall.EINVAL
}
func cgoLookupIP(ctx context.Context, network, name string) (addrs []IPAddr, err error) {
	return nil, syscall.EINVAL
}
func cgoLookupCNAME(ctx context.Context, name string) (cname string, err error) {
	return "", syscall.EINVAL
}
func cgoLookupPTR(ctx context.Context, addr string) (ptrs []string, err error) {
	return nil, syscall.EINVAL
}

// lwIP / newlib-esp32 errno values (picolibc numbering).
const (
	lwipEBADF        = 9
	lwipEAGAIN       = 11
	lwipEINVAL       = 22
	lwipECONNRESET   = 104
	lwipENOBUFS      = 105
	lwipECONNREFUSED = 111
	lwipEADDRINUSE   = 112
	lwipECONNABORTED = 113
	lwipENETUNREACH  = 114
	lwipETIMEDOUT    = 116
	lwipEHOSTUNREACH = 118
	lwipEINPROGRESS  = 119
	lwipEALREADY     = 120
	lwipEISCONN      = 127
	lwipENOTCONN     = 128

	lwipPollQuantumMs = 20
	// The C side's socket table caps out at MEMP_NUM_NETCONN (12, lwipopts.h),
	// so 12 slots cover every descriptor; the array is static .bss and the
	// ESP32-C3 net/http image's GC heap window is the scarce resource.
	lwipMaxFDs = 12
)

type lwipFDState struct {
	readDeadline  time.Time
	writeDeadline time.Time
	open          bool
}

var lwipFDStates [lwipMaxFDs]lwipFDState

func lwipSlot(sfd int) *lwipFDState {
	if sfd < 0 || sfd >= lwipMaxFDs {
		return nil
	}
	return &lwipFDStates[sfd]
}

func lwipErrno(code int32) error {
	switch code {
	case 0:
		return nil
	case lwipEBADF:
		return ErrClosed
	case lwipEAGAIN:
		return syscall.EAGAIN
	case lwipEINVAL:
		return syscall.EINVAL
	case lwipECONNRESET:
		return syscall.ECONNRESET
	case lwipENOBUFS:
		return syscall.ENOBUFS
	case lwipECONNREFUSED:
		return syscall.ECONNREFUSED
	case lwipEADDRINUSE:
		return syscall.EADDRINUSE
	case lwipECONNABORTED:
		return syscall.ECONNABORTED
	case lwipENETUNREACH:
		return syscall.ENETUNREACH
	case lwipETIMEDOUT:
		return syscall.ETIMEDOUT
	case lwipEHOSTUNREACH:
		return syscall.EHOSTUNREACH
	case lwipEINPROGRESS:
		return syscall.EINPROGRESS
	case lwipEALREADY:
		return syscall.EALREADY
	case lwipEISCONN:
		return syscall.EISCONN
	case lwipENOTCONN:
		return syscall.ENOTCONN
	default:
		return syscall.Errno(code)
	}
}

func lwipIPv4Word(ip IP) uint32 {
	if ip == nil {
		return 0
	}
	v4 := ip.To4()
	if v4 == nil {
		return 0
	}
	return uint32(v4[0]) | uint32(v4[1])<<8 | uint32(v4[2])<<16 | uint32(v4[3])<<24
}

func lwipWordToIPv4(w uint32) [4]byte {
	return [4]byte{byte(w), byte(w >> 8), byte(w >> 16), byte(w >> 24)}
}

func lwipPollOnce(sfd int32, wantWrite int32, dl time.Time) (bool, error) {
	q := int32(lwipPollQuantumMs)
	if !dl.IsZero() {
		rem := time.Until(dl)
		if rem <= 0 {
			return false, os.ErrDeadlineExceeded
		}
		if ms64 := int64(rem / time.Millisecond); ms64 < int64(q) {
			if ms64 < 1 {
				ms64 = 1
			}
			q = int32(ms64)
		}
	}
	var ready int32
	if e := llgoNetPoll(sfd, wantWrite, q, &ready); e != 0 {
		return false, lwipErrno(e)
	}
	runtime.Gosched()
	if ready == 0 && !dl.IsZero() && !time.Now().Before(dl) {
		return false, os.ErrDeadlineExceeded
	}
	return ready != 0, nil
}

func (p *ipStackCapabilities) probe() {
	p.ipv4Enabled = true
	p.ipv6Enabled = false
	p.ipv4MappedIPv6Enabled = false
}

func internetSocket(ctx context.Context, network string, laddr, raddr sockaddr, sotype, proto int, mode string, ctrlCtxFn func(context.Context, string, string, syscall.RawConn) error) (*netFD, error) {
	_ = proto
	_ = ctrlCtxFn

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, mapErr(err)
		}
	}

	var sfd int32
	var e int32
	switch sotype {
	case syscall.SOCK_STREAM:
		e = llgoNetSocket(&sfd)
	case syscall.SOCK_DGRAM:
		e = llgoNetDgramSocket(&sfd)
	default:
		return nil, syscall.EPROTONOSUPPORT
	}
	if e != 0 {
		return nil, lwipErrno(e)
	}

	if st := lwipSlot(int(sfd)); st != nil {
		*st = lwipFDState{open: true}
	}

	closeOnErr := func(err error) (*netFD, error) {
		llgoNetClose(sfd)
		if st := lwipSlot(int(sfd)); st != nil {
			st.open = false
		}
		return nil, err
	}

	extractAddr := func(sa sockaddr) (uint32, int, Addr) {
		switch a := sa.(type) {
		case *TCPAddr:
			if a == nil {
				return 0, 0, nil
			}
			ip := a.IP
			if len(ip) == 0 {
				ip = IPv4zero
			}
			return lwipIPv4Word(ip), a.Port, &TCPAddr{IP: ip, Port: a.Port}
		case *UDPAddr:
			if a == nil {
				return 0, 0, nil
			}
			ip := a.IP
			if len(ip) == 0 {
				ip = IPv4zero
			}
			return lwipIPv4Word(ip), a.Port, &UDPAddr{IP: ip, Port: a.Port}
		default:
			return 0, 0, sa
		}
	}

	lip, lport, lOut := extractAddr(laddr)
	rip, rport, rOut := extractAddr(raddr)

	switch mode {
	case "listen":
		if sotype == syscall.SOCK_STREAM {
			if e = llgoNetBindListenIP(sfd, lip, int32(lport), 4); e != 0 {
				return closeOnErr(lwipErrno(e))
			}
			if lOut == nil {
				lOut = &TCPAddr{IP: IPv4zero, Port: lport}
			}
		} else {
			if e = llgoNetBind(sfd, lip, int32(lport)); e != 0 {
				return closeOnErr(lwipErrno(e))
			}
			if lOut == nil {
				lOut = &UDPAddr{IP: IPv4zero, Port: lport}
			}
		}
		return &netFD{
			pfd:         poll.FD{Sysfd: int(sfd)},
			family:      syscall.AF_INET,
			sotype:      sotype,
			isConnected: false,
			net:         network,
			laddr:       lOut,
		}, nil

	case "dial":
		if laddr != nil && (lip != 0 || lport != 0) {
			if e = llgoNetBind(sfd, lip, int32(lport)); e != 0 {
				return closeOnErr(lwipErrno(e))
			}
		}
		if rip == 0 && raddr != nil {
			// Treat unspecified remote IP as loopback (matches Go stdlib Dial).
			rip = lwipIPv4Word(IPv4(127, 0, 0, 1))
		}
		if sotype == syscall.SOCK_DGRAM {
			if raddr != nil {
				if e = llgoNetConnect(sfd, rip, int32(rport)); e != 0 {
					return closeOnErr(lwipErrno(e))
				}
			}
			if lOut == nil {
				lOut = &UDPAddr{IP: IPv4zero, Port: 0}
			}
			return &netFD{
				pfd:         poll.FD{Sysfd: int(sfd)},
				family:      syscall.AF_INET,
				sotype:      sotype,
				isConnected: raddr != nil,
				net:         network,
				laddr:       lOut,
				raddr:       rOut,
			}, nil
		}

		// Non-blocking TCP connect with context deadline / cancellation support.
		var dl time.Time
		if ctx != nil {
			if d, ok := ctx.Deadline(); ok {
				dl = d
			}
		}
		e = llgoNetConnect(sfd, rip, int32(rport))
		if e == lwipEINPROGRESS || e == lwipEALREADY {
			for {
				if ctx != nil {
					if err := ctx.Err(); err != nil {
						return closeOnErr(mapErr(err))
					}
				}
				ready, err := lwipPollOnce(sfd, 1, dl)
				if err != nil {
					return closeOnErr(err)
				}
				if !ready {
					continue
				}
				var soErr int32
				if se := llgoNetSockError(sfd, &soErr); se != 0 {
					return closeOnErr(lwipErrno(se))
				}
				if soErr == lwipEINPROGRESS || soErr == lwipEALREADY {
					continue
				}
				e = soErr
				break
			}
		}
		if e != 0 {
			return closeOnErr(lwipErrno(e))
		}
		if lOut == nil {
			// Non-nil laddr with Port 0 avoids false positive in selfConnect().
			lOut = &TCPAddr{IP: IPv4zero, Port: 0}
		}
		return &netFD{
			pfd:         poll.FD{Sysfd: int(sfd)},
			family:      syscall.AF_INET,
			sotype:      sotype,
			isConnected: true,
			net:         network,
			laddr:       lOut,
			raddr:       rOut,
		}, nil
	}

	return closeOnErr(syscall.EINVAL)
}

func (fd *netFD) Close() error {
	if fd == nil {
		return ErrClosed
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	sfd := fd.pfd.Sysfd
	if sfd < 0 {
		return ErrClosed
	}
	st := lwipSlot(sfd)
	if st != nil && !st.open {
		fd.pfd.Sysfd = -1
		return ErrClosed
	}
	fd.pfd.Sysfd = -1
	if st != nil {
		st.open = false
		st.readDeadline = time.Time{}
		st.writeDeadline = time.Time{}
	}
	if fd.sotype == syscall.SOCK_STREAM {
		_ = llgoNetShutdown(int32(sfd), 2)
	}
	if e := llgoNetClose(int32(sfd)); e != 0 {
		return lwipErrno(e)
	}
	return nil
}

func (fd *netFD) shutdown(how int) error {
	if fd == nil {
		return ErrClosed
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if fd.pfd.Sysfd < 0 {
		return ErrClosed
	}
	if e := llgoNetShutdown(int32(fd.pfd.Sysfd), int32(how)); e != 0 {
		return lwipErrno(e)
	}
	return nil
}

func (fd *netFD) SetDeadline(t time.Time) error {
	if fd == nil {
		return ErrClosed
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if fd.pfd.Sysfd < 0 {
		return ErrClosed
	}
	if st := lwipSlot(fd.pfd.Sysfd); st != nil {
		st.readDeadline = t
		st.writeDeadline = t
	}
	return nil
}

func (fd *netFD) SetReadDeadline(t time.Time) error {
	if fd == nil {
		return ErrClosed
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if fd.pfd.Sysfd < 0 {
		return ErrClosed
	}
	if st := lwipSlot(fd.pfd.Sysfd); st != nil {
		st.readDeadline = t
	}
	return nil
}

func (fd *netFD) SetWriteDeadline(t time.Time) error {
	if fd == nil {
		return ErrClosed
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if fd.pfd.Sysfd < 0 {
		return ErrClosed
	}
	if st := lwipSlot(fd.pfd.Sysfd); st != nil {
		st.writeDeadline = t
	}
	return nil
}

func (fd *netFD) Read(p []byte) (int, error) {
	if fd == nil {
		return 0, ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	for {
		fd.mu.Lock()
		if fd.pfd.Sysfd < 0 {
			fd.mu.Unlock()
			return 0, ErrClosed
		}
		sfd := int32(fd.pfd.Sysfd)
		var dl time.Time
		if st := lwipSlot(int(sfd)); st != nil {
			if !st.open {
				fd.mu.Unlock()
				return 0, ErrClosed
			}
			dl = st.readDeadline
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			fd.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		var n int32
		e := llgoNetRecv(sfd, &p[0], int32(len(p)), &n)
		if e == 0 {
			fd.mu.Unlock()
			if n == 0 && fd.sotype == syscall.SOCK_STREAM {
				return 0, io.EOF
			}
			return int(n), nil
		}
		if e != lwipEAGAIN {
			fd.mu.Unlock()
			return 0, lwipErrno(e)
		}
		_, perr := lwipPollOnce(sfd, 0, dl)
		fd.mu.Unlock()
		if perr != nil {
			return 0, perr
		}
	}
}

func (fd *netFD) Write(p []byte) (int, error) {
	if fd == nil {
		return 0, ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	total := 0
	for total < len(p) {
		fd.mu.Lock()
		if fd.pfd.Sysfd < 0 {
			fd.mu.Unlock()
			return total, ErrClosed
		}
		sfd := int32(fd.pfd.Sysfd)
		var dl time.Time
		if st := lwipSlot(int(sfd)); st != nil {
			if !st.open {
				fd.mu.Unlock()
				return total, ErrClosed
			}
			dl = st.writeDeadline
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			fd.mu.Unlock()
			return total, os.ErrDeadlineExceeded
		}
		var n int32
		e := llgoNetSend(sfd, &p[total], int32(len(p)-total), &n)
		if e == 0 {
			total += int(n)
			if fd.sotype == syscall.SOCK_DGRAM {
				fd.mu.Unlock()
				return total, nil
			}
			if n == 0 {
				runtime.Gosched()
			}
			fd.mu.Unlock()
			continue
		}
		if e != lwipEAGAIN {
			fd.mu.Unlock()
			return total, lwipErrno(e)
		}
		_, perr := lwipPollOnce(sfd, 1, dl)
		fd.mu.Unlock()
		if perr != nil {
			return total, perr
		}
	}
	return total, nil
}

func (fd *netFD) readFromInet4(p []byte, from *syscall.SockaddrInet4) (int, error) {
	if fd == nil {
		return 0, ErrClosed
	}
	var bufPtr *uint8
	if len(p) > 0 {
		bufPtr = &p[0]
	}
	for {
		fd.mu.Lock()
		if fd.pfd.Sysfd < 0 {
			fd.mu.Unlock()
			return 0, ErrClosed
		}
		sfd := int32(fd.pfd.Sysfd)
		var dl time.Time
		if st := lwipSlot(int(sfd)); st != nil {
			if !st.open {
				fd.mu.Unlock()
				return 0, ErrClosed
			}
			dl = st.readDeadline
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			fd.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		var ip uint32
		var port, n int32
		e := llgoNetRecvFrom(sfd, bufPtr, int32(len(p)), &ip, &port, &n)
		if e == 0 {
			fd.mu.Unlock()
			if from != nil {
				from.Addr = lwipWordToIPv4(ip)
				from.Port = int(port)
			}
			return int(n), nil
		}
		if e != lwipEAGAIN {
			fd.mu.Unlock()
			return 0, lwipErrno(e)
		}
		_, perr := lwipPollOnce(sfd, 0, dl)
		fd.mu.Unlock()
		if perr != nil {
			return 0, perr
		}
	}
}

func (fd *netFD) readFrom(p []byte) (int, syscall.Sockaddr, error) {
	var from syscall.SockaddrInet4
	n, err := fd.readFromInet4(p, &from)
	if err != nil {
		return 0, nil, err
	}
	return n, &from, nil
}

func (fd *netFD) writeToInet4(p []byte, sa *syscall.SockaddrInet4) (int, error) {
	if fd == nil {
		return 0, ErrClosed
	}
	if sa == nil {
		return 0, syscall.EINVAL
	}
	ip := uint32(sa.Addr[0]) | uint32(sa.Addr[1])<<8 | uint32(sa.Addr[2])<<16 | uint32(sa.Addr[3])<<24
	var bufPtr *uint8
	if len(p) > 0 {
		bufPtr = &p[0]
	}
	for {
		fd.mu.Lock()
		if fd.pfd.Sysfd < 0 {
			fd.mu.Unlock()
			return 0, ErrClosed
		}
		sfd := int32(fd.pfd.Sysfd)
		var dl time.Time
		if st := lwipSlot(int(sfd)); st != nil {
			if !st.open {
				fd.mu.Unlock()
				return 0, ErrClosed
			}
			dl = st.writeDeadline
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			fd.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		var n int32
		e := llgoNetSendTo(sfd, bufPtr, int32(len(p)), ip, int32(sa.Port), &n)
		if e == 0 {
			fd.mu.Unlock()
			return int(n), nil
		}
		if e != lwipEAGAIN {
			fd.mu.Unlock()
			return 0, lwipErrno(e)
		}
		_, perr := lwipPollOnce(sfd, 1, dl)
		fd.mu.Unlock()
		if perr != nil {
			return 0, perr
		}
	}
}

func (fd *netFD) writeTo(p []byte, sa syscall.Sockaddr) (int, error) {
	sa4, ok := sa.(*syscall.SockaddrInet4)
	if !ok {
		return 0, syscall.EAFNOSUPPORT
	}
	return fd.writeToInet4(p, sa4)
}

func (fd *netFD) accept() (*netFD, error) {
	if fd == nil {
		return nil, ErrClosed
	}
	for {
		fd.mu.Lock()
		if fd.pfd.Sysfd < 0 {
			fd.mu.Unlock()
			return nil, ErrClosed
		}
		sfd := int32(fd.pfd.Sysfd)
		var dl time.Time
		if st := lwipSlot(int(sfd)); st != nil {
			if !st.open {
				fd.mu.Unlock()
				return nil, ErrClosed
			}
			dl = st.readDeadline
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			fd.mu.Unlock()
			return nil, os.ErrDeadlineExceeded
		}
		var connFD int32
		var peerIP uint32
		var peerPort int32
		e := llgoNetAcceptPeer(sfd, &connFD, &peerIP, &peerPort)
		if e == 0 {
			if st := lwipSlot(int(connFD)); st != nil {
				*st = lwipFDState{open: true}
			}
			fd.mu.Unlock()
			b := lwipWordToIPv4(peerIP)
			return &netFD{
				pfd:         poll.FD{Sysfd: int(connFD)},
				family:      syscall.AF_INET,
				sotype:      syscall.SOCK_STREAM,
				isConnected: true,
				net:         fd.net,
				laddr:       fd.laddr,
				raddr:       &TCPAddr{IP: IPv4(b[0], b[1], b[2], b[3]), Port: int(peerPort)},
			}, nil
		}
		if e != lwipEAGAIN {
			fd.mu.Unlock()
			return nil, lwipErrno(e)
		}
		_, perr := lwipPollOnce(sfd, 0, dl)
		fd.mu.Unlock()
		if perr != nil {
			return nil, perr
		}
	}
}

func (c *TCPConn) readFrom(r io.Reader) (int64, error) {
	return genericReadFrom(c, r)
}

func (c *TCPConn) writeTo(w io.Writer) (int64, error) {
	return genericWriteTo(c, w)
}

func setNoDelay(fd *netFD, noDelay bool) error              { return nil }
func setKeepAlive(fd *netFD, keepalive bool) error          { return nil }
func setKeepAliveIdle(fd *netFD, d time.Duration) error     { return nil }
func setKeepAliveInterval(fd *netFD, d time.Duration) error { return nil }
func setKeepAliveCount(fd *netFD, n int) error              { return nil }
func setReadBuffer(fd *netFD, bytes int) error              { return nil }
func setWriteBuffer(fd *netFD, bytes int) error             { return nil }
func setLinger(fd *netFD, sec int) error                    { return nil }

func (r *Resolver) lookupIP(ctx context.Context, network, host string) ([]IPAddr, error) {
	_ = network
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, &DNSError{Err: err.Error(), Name: host, IsTimeout: err == context.DeadlineExceeded}
		}
	}
	if host == "" {
		return nil, &DNSError{Err: errNoSuchHost.Error(), Name: host, IsNotFound: true}
	}
	if ip := ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return []IPAddr{{IP: v4}}, nil
		}
	}
	if host == "localhost" {
		return []IPAddr{{IP: IPv4(127, 0, 0, 1)}}, nil
	}
	hb := []byte(host)
	var ipWord uint32
	if e := llgoNetResolve(&hb[0], int32(len(hb)), &ipWord); e != 0 {
		return nil, &DNSError{Err: errNoSuchHost.Error(), Name: host, IsNotFound: true}
	}
	b := lwipWordToIPv4(ipWord)
	return []IPAddr{{IP: IPv4(b[0], b[1], b[2], b[3])}}, nil
}

func (r *Resolver) lookupHost(ctx context.Context, host string) ([]string, error) {
	ips, err := r.lookupIP(ctx, "ip4", host)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(ips))
	for i, ip := range ips {
		out[i] = ip.IP.String()
	}
	return out, nil
}

func (r *Resolver) lookupPort(ctx context.Context, network, service string) (int, error) {
	_ = ctx
	return lookupPortMap(network, service)
}

func lookupProtocol(_ context.Context, name string) (int, error) {
	return lookupProtocolMap(name)
}

// --- high-level TCP/UDP/Unix adapters for the GOOS=none net build ---

func (sd *sysDialer) dialTCP(ctx context.Context, laddr, raddr *TCPAddr) (*TCPConn, error) {
	fd, err := internetSocket(ctx, sd.network, laddr, raddr, syscall.SOCK_STREAM, 0, "dial", nil)
	if err != nil {
		return nil, err
	}
	return newTCPConn(fd, sd.Dialer.KeepAlive, sd.Dialer.KeepAliveConfig, nil, nil), nil
}

func (sd *sysDialer) dialUDP(ctx context.Context, laddr, raddr *UDPAddr) (*UDPConn, error) {
	fd, err := internetSocket(ctx, sd.network, laddr, raddr, syscall.SOCK_DGRAM, 0, "dial", nil)
	if err != nil {
		return nil, err
	}
	return newUDPConn(fd), nil
}

func (sd *sysDialer) dialIP(ctx context.Context, laddr, raddr *IPAddr) (*IPConn, error) {
	return nil, syscall.EPROTONOSUPPORT
}

func (sd *sysDialer) dialUnix(ctx context.Context, laddr, raddr *UnixAddr) (*UnixConn, error) {
	return nil, syscall.EPROTONOSUPPORT
}

func (sl *sysListener) listenTCP(ctx context.Context, laddr *TCPAddr) (*TCPListener, error) {
	fd, err := internetSocket(ctx, sl.network, laddr, nil, syscall.SOCK_STREAM, 0, "listen", nil)
	if err != nil {
		return nil, err
	}
	return &TCPListener{fd: fd, lc: sl.ListenConfig}, nil
}

func (sl *sysListener) listenUDP(ctx context.Context, laddr *UDPAddr) (*UDPConn, error) {
	fd, err := internetSocket(ctx, sl.network, laddr, nil, syscall.SOCK_DGRAM, 0, "listen", nil)
	if err != nil {
		return nil, err
	}
	return newUDPConn(fd), nil
}

func (sl *sysListener) listenMulticastUDP(ctx context.Context, ifi *Interface, gaddr *UDPAddr) (*UDPConn, error) {
	return nil, syscall.EOPNOTSUPP
}

func (sl *sysListener) listenIP(ctx context.Context, laddr *IPAddr) (*IPConn, error) {
	return nil, syscall.EPROTONOSUPPORT
}

func (sl *sysListener) listenUnix(ctx context.Context, laddr *UnixAddr) (*UnixListener, error) {
	return nil, syscall.EPROTONOSUPPORT
}

func (sl *sysListener) listenUnixgram(ctx context.Context, laddr *UnixAddr) (*UnixConn, error) {
	return nil, syscall.EPROTONOSUPPORT
}

func (ln *TCPListener) ok() bool { return ln != nil && ln.fd != nil }
func (ln *TCPListener) accept() (*TCPConn, error) {
	fd, err := ln.fd.accept()
	if err != nil {
		return nil, err
	}
	return newTCPConn(fd, ln.lc.KeepAlive, ln.lc.KeepAliveConfig, nil, nil), nil
}
func (ln *TCPListener) close() error { return ln.fd.Close() }
func (ln *TCPListener) file() (*os.File, error) {
	return nil, syscall.EOPNOTSUPP
}

func (c *UDPConn) readFrom(b []byte, addr *UDPAddr) (int, *UDPAddr, error) {
	var from syscall.SockaddrInet4
	n, err := c.fd.readFromInet4(b, &from)
	if err != nil {
		return 0, nil, err
	}
	ip := from.Addr
	*addr = UDPAddr{IP: ip[:], Port: from.Port}
	return n, addr, nil
}

func (c *UDPConn) readFromAddrPort(b []byte) (int, netip.AddrPort, error) {
	var from syscall.SockaddrInet4
	n, err := c.fd.readFromInet4(b, &from)
	if err != nil {
		return 0, netip.AddrPort{}, err
	}
	return n, netip.AddrPortFrom(netip.AddrFrom4(from.Addr), uint16(from.Port)), nil
}

func (c *UDPConn) readMsg(b, oob []byte) (n, oobn, flags int, addr netip.AddrPort, err error) {
	n, addr, err = c.readFromAddrPort(b)
	return n, 0, 0, addr, err
}

func (c *UDPConn) writeTo(b []byte, addr *UDPAddr) (int, error) {
	if c.fd.isConnected {
		return 0, ErrWriteToConnected
	}
	if addr == nil {
		return 0, errMissingAddress
	}
	sa, err := ipToSockaddrInet4(addr.IP, addr.Port)
	if err != nil {
		return 0, err
	}
	return c.fd.writeToInet4(b, &sa)
}

func (c *UDPConn) writeToAddrPort(b []byte, addr netip.AddrPort) (int, error) {
	if c.fd.isConnected {
		return 0, ErrWriteToConnected
	}
	if !addr.Addr().Is4() && !addr.Addr().Is4In6() {
		return 0, syscall.EAFNOSUPPORT
	}
	a4 := addr.Addr().As4()
	sa := syscall.SockaddrInet4{Port: int(addr.Port())}
	copy(sa.Addr[:], a4[:])
	return c.fd.writeToInet4(b, &sa)
}

func (c *UDPConn) writeMsg(b, oob []byte, addr *UDPAddr) (n, oobn int, err error) {
	n, err = c.writeTo(b, addr)
	return n, 0, err
}

func (c *UDPConn) writeMsgAddrPort(b, oob []byte, addr netip.AddrPort) (n, oobn int, err error) {
	n, err = c.writeToAddrPort(b, addr)
	return n, 0, err
}

func sotypeToNet(sotype int) string {
	switch sotype {
	case syscall.SOCK_STREAM:
		return "unix"
	case syscall.SOCK_DGRAM:
		return "unixgram"
	case syscall.SOCK_SEQPACKET:
		return "unixpacket"
	default:
		return "unix"
	}
}

func (c *UnixConn) readFrom(b []byte) (int, *UnixAddr, error) {
	return 0, nil, syscall.EOPNOTSUPP
}
func (c *UnixConn) readMsg(b, oob []byte) (int, int, int, *UnixAddr, error) {
	return 0, 0, 0, nil, syscall.EOPNOTSUPP
}
func (c *UnixConn) writeTo(b []byte, addr *UnixAddr) (int, error) {
	return 0, syscall.EOPNOTSUPP
}
func (c *UnixConn) writeMsg(b, oob []byte, addr *UnixAddr) (int, int, error) {
	return 0, 0, syscall.EOPNOTSUPP
}

func (ln *UnixListener) accept() (*UnixConn, error) {
	return nil, syscall.EOPNOTSUPP
}
func (ln *UnixListener) close() error { return ln.fd.Close() }
func (ln *UnixListener) file() (*os.File, error) {
	return nil, syscall.EOPNOTSUPP
}

const hostsFilePath = "/etc/hosts"

func fileConn(f *os.File) (Conn, error)             { return nil, syscall.EOPNOTSUPP }
func fileListener(f *os.File) (Listener, error)     { return nil, syscall.EOPNOTSUPP }
func filePacketConn(f *os.File) (PacketConn, error) { return nil, syscall.EOPNOTSUPP }

func interfaceTable(ifindex int) ([]Interface, error)            { return nil, nil }
func interfaceAddrTable(ifi *Interface) ([]Addr, error)          { return nil, nil }
func interfaceMulticastAddrTable(ifi *Interface) ([]Addr, error) { return nil, nil }

func (c *IPConn) readFrom(b []byte) (int, *IPAddr, error) { return 0, nil, syscall.EOPNOTSUPP }
func (c *IPConn) readMsg(b, oob []byte) (int, int, int, *IPAddr, error) {
	return 0, 0, 0, nil, syscall.EOPNOTSUPP
}
func (c *IPConn) writeTo(b []byte, addr *IPAddr) (int, error) { return 0, syscall.EOPNOTSUPP }
func (c *IPConn) writeMsg(b, oob []byte, addr *IPAddr) (int, int, error) {
	return 0, 0, syscall.EOPNOTSUPP
}

func (r *Resolver) lookupCNAME(ctx context.Context, name string) (string, error) {
	return "", syscall.EOPNOTSUPP
}
func (r *Resolver) lookupSRV(ctx context.Context, service, proto, name string) (string, []*SRV, error) {
	return "", nil, syscall.EOPNOTSUPP
}
func (r *Resolver) lookupMX(ctx context.Context, name string) ([]*MX, error) {
	return nil, syscall.EOPNOTSUPP
}
func (r *Resolver) lookupNS(ctx context.Context, name string) ([]*NS, error) {
	return nil, syscall.EOPNOTSUPP
}
func (r *Resolver) lookupTXT(ctx context.Context, name string) ([]string, error) {
	return nil, syscall.EOPNOTSUPP
}
func (r *Resolver) lookupAddr(ctx context.Context, addr string) ([]string, error) {
	return nil, syscall.EOPNOTSUPP
}

func (fd *netFD) dup() (*os.File, error) { return nil, syscall.EOPNOTSUPP }

func maxListenerBacklog() int { return 128 }

func isConnError(err error) bool { return false }
func wrapSyscallError(name string, err error) error {
	if err == nil {
		return nil
	}
	return &os.SyscallError{Syscall: name, Err: err}
}

func concurrentThreadsLimit() int { return 4 }
