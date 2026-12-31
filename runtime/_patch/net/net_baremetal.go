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
	"os"
	"runtime"
	"syscall"
	"time"
	_ "unsafe"
)

//llgo:skip (*ipStackCapabilities).probe internetSocket
//llgo:skip (*netFD).Close (*netFD).shutdown (*netFD).Read (*netFD).Write
//llgo:skip (*netFD).readFrom (*netFD).readFromInet4 (*netFD).writeTo (*netFD).writeToInet4
//llgo:skip (*netFD).accept (*netFD).SetDeadline (*netFD).SetReadDeadline (*netFD).SetWriteDeadline
//llgo:skip (*TCPConn).readFrom (*TCPConn).writeTo
//llgo:skip setNoDelay setKeepAlive setKeepAliveIdle setKeepAliveInterval setKeepAliveCount
//llgo:skip setReadBuffer setWriteBuffer setLinger
//llgo:skip (*Resolver).lookupIP (*Resolver).lookupHost (*Resolver).lookupPort lookupProtocol

//go:linkname llgoNetSocket C.llgo_net_socket
func llgoNetSocket(fd *int32) int32

//go:linkname llgoNetDgramSocket C.llgo_net_dgram_socket
func llgoNetDgramSocket(fd *int32) int32

//go:linkname llgoNetConnect C.llgo_net_connect
func llgoNetConnect(fd int32, ip uint32, port int32) int32

//go:linkname llgoNetBind C.llgo_net_bind
func llgoNetBind(fd int32, ip uint32, port int32) int32

//go:linkname llgoNetBindListen C.llgo_net_bind_listen
func llgoNetBindListen(fd int32, port int32, backlog int32) int32

//go:linkname llgoNetAccept C.llgo_net_accept
func llgoNetAccept(fd int32, connFd *int32) int32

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
		return os.ErrDeadlineExceeded
	case lwipEHOSTUNREACH:
		return syscall.EHOSTUNREACH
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
			if e = llgoNetBindListen(sfd, int32(lport), 4); e != 0 {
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
	if fd == nil || fd.pfd.Sysfd < 0 {
		return ErrClosed
	}
	if e := llgoNetShutdown(int32(fd.pfd.Sysfd), int32(how)); e != 0 {
		return lwipErrno(e)
	}
	return nil
}

func (fd *netFD) SetDeadline(t time.Time) error {
	if fd == nil || fd.pfd.Sysfd < 0 {
		return ErrClosed
	}
	if st := lwipSlot(fd.pfd.Sysfd); st != nil {
		st.readDeadline = t
		st.writeDeadline = t
	}
	return nil
}

func (fd *netFD) SetReadDeadline(t time.Time) error {
	if fd == nil || fd.pfd.Sysfd < 0 {
		return ErrClosed
	}
	if st := lwipSlot(fd.pfd.Sysfd); st != nil {
		st.readDeadline = t
	}
	return nil
}

func (fd *netFD) SetWriteDeadline(t time.Time) error {
	if fd == nil || fd.pfd.Sysfd < 0 {
		return ErrClosed
	}
	if st := lwipSlot(fd.pfd.Sysfd); st != nil {
		st.writeDeadline = t
	}
	return nil
}

func (fd *netFD) Read(p []byte) (int, error) {
	if fd == nil || fd.pfd.Sysfd < 0 {
		return 0, ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	sfd := int32(fd.pfd.Sysfd)
	for {
		var dl time.Time
		if st := lwipSlot(int(sfd)); st != nil {
			if !st.open {
				return 0, ErrClosed
			}
			dl = st.readDeadline
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			return 0, os.ErrDeadlineExceeded
		}
		var n int32
		e := llgoNetRecv(sfd, &p[0], int32(len(p)), &n)
		if e == 0 {
			if n == 0 && fd.sotype == syscall.SOCK_STREAM {
				return 0, io.EOF
			}
			return int(n), nil
		}
		if e != lwipEAGAIN {
			return 0, lwipErrno(e)
		}
		if _, err := lwipPollOnce(sfd, 0, dl); err != nil {
			return 0, err
		}
	}
}

func (fd *netFD) Write(p []byte) (int, error) {
	if fd == nil || fd.pfd.Sysfd < 0 {
		return 0, ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	sfd := int32(fd.pfd.Sysfd)
	total := 0
	for total < len(p) {
		var dl time.Time
		if st := lwipSlot(int(sfd)); st != nil {
			if !st.open {
				return total, ErrClosed
			}
			dl = st.writeDeadline
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			return total, os.ErrDeadlineExceeded
		}
		var n int32
		e := llgoNetSend(sfd, &p[total], int32(len(p)-total), &n)
		if e == 0 {
			total += int(n)
			if fd.sotype == syscall.SOCK_DGRAM {
				return total, nil
			}
			if n == 0 {
				runtime.Gosched()
			}
			continue
		}
		if e != lwipEAGAIN {
			return total, lwipErrno(e)
		}
		if _, err := lwipPollOnce(sfd, 1, dl); err != nil {
			return total, err
		}
	}
	return total, nil
}

func (fd *netFD) readFromInet4(p []byte, from *syscall.SockaddrInet4) (int, error) {
	if fd == nil || fd.pfd.Sysfd < 0 {
		return 0, ErrClosed
	}
	sfd := int32(fd.pfd.Sysfd)
	var bufPtr *uint8
	if len(p) > 0 {
		bufPtr = &p[0]
	}
	for {
		var dl time.Time
		if st := lwipSlot(int(sfd)); st != nil {
			if !st.open {
				return 0, ErrClosed
			}
			dl = st.readDeadline
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			return 0, os.ErrDeadlineExceeded
		}
		var ip uint32
		var port, n int32
		e := llgoNetRecvFrom(sfd, bufPtr, int32(len(p)), &ip, &port, &n)
		if e == 0 {
			if from != nil {
				from.Addr = lwipWordToIPv4(ip)
				from.Port = int(port)
			}
			return int(n), nil
		}
		if e != lwipEAGAIN {
			return 0, lwipErrno(e)
		}
		if _, err := lwipPollOnce(sfd, 0, dl); err != nil {
			return 0, err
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
	if fd == nil || fd.pfd.Sysfd < 0 {
		return 0, ErrClosed
	}
	if sa == nil {
		return 0, syscall.EINVAL
	}
	sfd := int32(fd.pfd.Sysfd)
	ip := uint32(sa.Addr[0]) | uint32(sa.Addr[1])<<8 | uint32(sa.Addr[2])<<16 | uint32(sa.Addr[3])<<24
	var bufPtr *uint8
	if len(p) > 0 {
		bufPtr = &p[0]
	}
	for {
		var dl time.Time
		if st := lwipSlot(int(sfd)); st != nil {
			if !st.open {
				return 0, ErrClosed
			}
			dl = st.writeDeadline
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			return 0, os.ErrDeadlineExceeded
		}
		var n int32
		e := llgoNetSendTo(sfd, bufPtr, int32(len(p)), ip, int32(sa.Port), &n)
		if e == 0 {
			return int(n), nil
		}
		if e != lwipEAGAIN {
			return 0, lwipErrno(e)
		}
		if _, err := lwipPollOnce(sfd, 1, dl); err != nil {
			return 0, err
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
	if fd == nil || fd.pfd.Sysfd < 0 {
		return nil, ErrClosed
	}
	sfd := int32(fd.pfd.Sysfd)
	for {
		var dl time.Time
		if st := lwipSlot(int(sfd)); st != nil {
			if !st.open {
				return nil, ErrClosed
			}
			dl = st.readDeadline
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			return nil, os.ErrDeadlineExceeded
		}
		var connFD int32
		e := llgoNetAccept(sfd, &connFD)
		if e == 0 {
			if st := lwipSlot(int(connFD)); st != nil {
				*st = lwipFDState{open: true}
			}
			return &netFD{
				pfd:         poll.FD{Sysfd: int(connFD)},
				family:      syscall.AF_INET,
				sotype:      syscall.SOCK_STREAM,
				isConnected: true,
				net:         fd.net,
				laddr:       fd.laddr,
				raddr:       &TCPAddr{IP: IPv4zero, Port: 0},
			}, nil
		}
		if e != lwipEAGAIN {
			return nil, lwipErrno(e)
		}
		if _, err := lwipPollOnce(sfd, 0, dl); err != nil {
			return nil, err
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
