// Host-build state-machine tests for net: the stub bindings are function
// values, so each test replaces the ones it needs with a scripted fake
// driver and exercises the real retry/deadline/error paths.
package net

import (
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func unsafeAdd(p *uint8, i int) *uint8 {
	return (*uint8)(unsafe.Add(unsafe.Pointer(p), i))
}

// override replaces a package-level binding for the duration of the test.
func override[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func errCode(err error) int32 {
	if err == nil {
		return 0
	}
	return esperr.Code(err)
}

// TestDialRejectsNonPositiveTimeout: the bounded model requires an explicit
// deadline, so <= 0 is EINVAL and no socket is created.
func TestDialRejectsNonPositiveTimeout(t *testing.T) {
	sockets := 0
	override(t, &netSocket, func(fd *int32) int32 { sockets++; *fd = 3; return 0 })
	for _, ms := range []int32{0, -1, -100} {
		c, err := Dial(IPv4(1, 2, 3, 4), 80, ms)
		if c != nil || errCode(err) != einval {
			t.Fatalf("Dial(timeout=%d) = %v, %v; want nil, EINVAL", ms, c, err)
		}
	}
	if sockets != 0 {
		t.Fatalf("Dial with bad timeout opened %d sockets, want 0", sockets)
	}
}

func TestDialSocketError(t *testing.T) {
	override(t, &netSocket, func(fd *int32) int32 { return enobufs })
	c, err := Dial(IPv4(1, 2, 3, 4), 80, 100)
	if c != nil || errCode(err) != enobufs {
		t.Fatalf("Dial = %v, %v; want nil, ENOBUFS", c, err)
	}
}

func TestDialImmediateConnect(t *testing.T) {
	var gotFD, gotIP, gotPort int32
	override(t, &netSocket, func(fd *int32) int32 { *fd = 7; return 0 })
	override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 {
		gotFD, gotIP, gotPort = fd, int32(ip), port
		return 0
	})
	ip := IPv4(10, 0, 0, 5)
	c, err := Dial(ip, 9000, 100)
	if err != nil {
		t.Fatalf("Dial = %v", err)
	}
	if c.fd != 7 || gotFD != 7 || uint32(gotIP) != ip || gotPort != 9000 {
		t.Fatalf("connect args fd=%d ip=%d port=%d, conn fd=%d", gotFD, gotIP, gotPort, c.fd)
	}
}

func TestDialConnectFailureClosesSocket(t *testing.T) {
	var closed int32 = -1
	override(t, &netSocket, func(fd *int32) int32 { *fd = 7; return 0 })
	override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return econnrefused })
	override(t, &netClose, func(fd int32) int32 { closed = fd; return 0 })
	c, err := Dial(IPv4(1, 2, 3, 4), 80, 100)
	if c != nil || errCode(err) != econnrefused {
		t.Fatalf("Dial = %v, %v; want nil, ECONNREFUSED", c, err)
	}
	if closed != 7 {
		t.Fatalf("failed Dial closed fd %d, want 7", closed)
	}
}

// TestDialInProgress drives the EINPROGRESS/EALREADY poll loop: poll errors,
// sock_error errors, a real SO_ERROR, and the timeout path all close the
// socket exactly once.
func TestDialInProgress(t *testing.T) {
	for _, inFlight := range []int32{einprogress, ealready} {
		t.Run("inFlight="+ErrName(inFlight), func(t *testing.T) {
			base := func(t *testing.T, closed *int32) {
				override(t, &netSocket, func(fd *int32) int32 { *fd = 7; return 0 })
				override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return inFlight })
				override(t, &netClose, func(fd int32) int32 { *closed = fd; return 0 })
			}

			t.Run("poll error", func(t *testing.T) {
				var closed int32 = -1
				base(t, &closed)
				override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
					*ready = 0
					return enetunreach
				})
				c, err := Dial(IPv4(1, 2, 3, 4), 80, 100)
				if c != nil || errCode(err) != enetunreach || closed != 7 {
					t.Fatalf("Dial = %v, %v, closed=%d; want ENETUNREACH, closed", c, err, closed)
				}
			})

			t.Run("sock_error call error", func(t *testing.T) {
				var closed int32 = -1
				base(t, &closed)
				override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
					*ready = 1
					return 0
				})
				override(t, &netSockError, func(fd int32, e *int32) int32 { return ebadf })
				c, err := Dial(IPv4(1, 2, 3, 4), 80, 100)
				if c != nil || errCode(err) != ebadf || closed != 7 {
					t.Fatalf("Dial = %v, %v, closed=%d; want EBADF, closed", c, err, closed)
				}
			})

			t.Run("SO_ERROR set", func(t *testing.T) {
				var closed int32 = -1
				base(t, &closed)
				override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
					*ready = 1
					return 0
				})
				override(t, &netSockError, func(fd int32, e *int32) int32 { *e = econnrefused; return 0 })
				c, err := Dial(IPv4(1, 2, 3, 4), 80, 100)
				if c != nil || errCode(err) != econnrefused || closed != 7 {
					t.Fatalf("Dial = %v, %v, closed=%d; want ECONNREFUSED, closed", c, err, closed)
				}
			})

			t.Run("connected", func(t *testing.T) {
				var closed int32 = -1
				base(t, &closed)
				var pollWant int32 = -1
				override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
					pollWant = wantWrite
					*ready = 1
					return 0
				})
				override(t, &netSockError, func(fd int32, e *int32) int32 { *e = 0; return 0 })
				c, err := Dial(IPv4(1, 2, 3, 4), 80, 100)
				if err != nil || c == nil || c.fd != 7 {
					t.Fatalf("Dial = %v, %v; want conn fd 7", c, err)
				}
				if closed != -1 {
					t.Fatalf("successful Dial closed fd %d", closed)
				}
				if pollWant != 1 {
					t.Fatalf("connect poll waited for wantWrite=%d, want 1", pollWant)
				}
			})
		})
	}
}

func TestDialTimeout(t *testing.T) {
	clock := uint32(1000)
	override(t, &nowMs, func() uint32 { return clock })
	override(t, &netSocket, func(fd *int32) int32 { *fd = 7; return 0 })
	override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return einprogress })
	var closed int32 = -1
	override(t, &netClose, func(fd int32) int32 { closed = fd; return 0 })
	polls := 0
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		polls++
		*ready = 0
		clock += uint32(timeoutMs) // each quantum advances the clock
		return 0
	})
	c, err := Dial(IPv4(1, 2, 3, 4), 80, 50)
	if c != nil || err != ErrTimeout {
		t.Fatalf("Dial = %v, %v; want nil, ErrTimeout", c, err)
	}
	if closed != 7 {
		t.Fatalf("timed-out Dial closed fd %d, want 7", closed)
	}
	if polls == 0 {
		t.Fatal("Dial never polled")
	}
}

func TestDialRetriesUntilReady(t *testing.T) {
	clock := uint32(0)
	override(t, &nowMs, func() uint32 { return clock })
	override(t, &netSocket, func(fd *int32) int32 { *fd = 9; return 0 })
	override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return einprogress })
	polls := 0
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		polls++
		clock += 10
		if polls < 3 {
			*ready = 0
		} else {
			*ready = 1
		}
		return 0
	})
	override(t, &netSockError, func(fd int32, e *int32) int32 { *e = 0; return 0 })
	c, err := Dial(IPv4(1, 2, 3, 4), 80, 1000)
	if err != nil || c == nil || c.fd != 9 {
		t.Fatalf("Dial = %v, %v; want conn", c, err)
	}
	if polls != 3 {
		t.Fatalf("polled %d times, want 3", polls)
	}
}

func TestResolve(t *testing.T) {
	if _, err := Resolve(""); errCode(err) != einval {
		t.Fatalf("Resolve(\"\") = %v, want EINVAL", err)
	}
	long := make([]byte, 256)
	for i := range long {
		long[i] = 'a'
	}
	if _, err := Resolve(string(long)); errCode(err) != enametoolong {
		t.Fatalf("Resolve(256 bytes) = %v, want ENAMETOOLONG", err)
	}

	t.Run("error", func(t *testing.T) {
		override(t, &netResolve, func(host *uint8, hostLen int32, ip *uint32) int32 { return 210 })
		if _, err := Resolve("example.com"); errCode(err) != 210 {
			t.Fatalf("Resolve = %v, want HOST_NOT_FOUND", err)
		} else if err.Error() != "HOST_NOT_FOUND (210)" {
			t.Fatalf("Resolve error text = %q", err.Error())
		}
	})

	t.Run("success", func(t *testing.T) {
		var gotHost string
		want := IPv4(192, 168, 4, 1)
		override(t, &netResolve, func(host *uint8, hostLen int32, ip *uint32) int32 {
			buf := make([]byte, hostLen)
			for i := range buf {
				buf[i] = *(*uint8)(unsafeAdd(host, i))
			}
			gotHost = string(buf)
			*ip = want
			return 0
		})
		ip, err := Resolve("host.local")
		if err != nil || ip != want {
			t.Fatalf("Resolve = %#x, %v; want %#x", ip, err, want)
		}
		if gotHost != "host.local" {
			t.Fatalf("netResolve got host %q, want host.local", gotHost)
		}
	})
}

func TestListen(t *testing.T) {
	t.Run("socket error", func(t *testing.T) {
		override(t, &netSocket, func(fd *int32) int32 { return enobufs })
		if l, err := Listen(80); l != nil || errCode(err) != enobufs {
			t.Fatalf("Listen = %v, %v; want ENOBUFS", l, err)
		}
	})
	t.Run("bind error closes", func(t *testing.T) {
		var closed int32 = -1
		override(t, &netSocket, func(fd *int32) int32 { *fd = 4; return 0 })
		override(t, &netBindListen, func(fd, port, backlog int32) int32 { return eaddrinuse })
		override(t, &netClose, func(fd int32) int32 { closed = fd; return 0 })
		if l, err := Listen(80); l != nil || errCode(err) != eaddrinuse {
			t.Fatalf("Listen = %v, %v; want EADDRINUSE", l, err)
		}
		if closed != 4 {
			t.Fatalf("failed Listen closed fd %d, want 4", closed)
		}
	})
	t.Run("success", func(t *testing.T) {
		var gotFD, gotPort, gotBacklog int32
		override(t, &netSocket, func(fd *int32) int32 { *fd = 4; return 0 })
		override(t, &netBindListen, func(fd, port, backlog int32) int32 {
			gotFD, gotPort, gotBacklog = fd, port, backlog
			return 0
		})
		l, err := Listen(8080)
		if err != nil || l == nil || l.fd != 4 {
			t.Fatalf("Listen = %v, %v", l, err)
		}
		if gotFD != 4 || gotPort != 8080 || gotBacklog != 4 {
			t.Fatalf("bind args fd=%d port=%d backlog=%d", gotFD, gotPort, gotBacklog)
		}
	})
}

func TestListenerAcceptGuard(t *testing.T) {
	var l *Listener
	if _, err := l.Accept(); err != ErrClosed {
		t.Fatalf("nil Listener.Accept = %v, want ErrClosed", err)
	}
	if _, err := (&Listener{fd: -1}).Accept(); err != ErrClosed {
		t.Fatalf("closed Listener.Accept = %v, want ErrClosed", err)
	}
	if _, err := l.AcceptTimeout(10); err != ErrClosed {
		t.Fatalf("nil Listener.AcceptTimeout = %v, want ErrClosed", err)
	}
	l = &Listener{fd: 4}
	if _, err := l.AcceptTimeout(0); errCode(err) != einval {
		t.Fatalf("AcceptTimeout(0) = %v, want EINVAL", err)
	}
	if _, err := l.AcceptTimeout(-5); errCode(err) != einval {
		t.Fatalf("AcceptTimeout(-5) = %v, want EINVAL", err)
	}
}

func TestListenerAcceptSuccess(t *testing.T) {
	l := &Listener{fd: 4}
	override(t, &netAccept, func(fd int32, connFd *int32) int32 {
		if fd != 4 {
			t.Fatalf("netAccept on fd %d, want 4", fd)
		}
		*connFd = 11
		return 0
	})
	c, err := l.Accept()
	if err != nil || c == nil || c.fd != 11 {
		t.Fatalf("Accept = %v, %v; want conn fd 11", c, err)
	}
}

func TestListenerAcceptError(t *testing.T) {
	l := &Listener{fd: 4}
	override(t, &netAccept, func(fd int32, connFd *int32) int32 { return econnaborted })
	c, err := l.Accept()
	if c != nil || errCode(err) != econnaborted {
		t.Fatalf("Accept = %v, %v; want ECONNABORTED", c, err)
	}
}

func TestListenerAcceptWouldBlock(t *testing.T) {
	l := &Listener{fd: 4}
	override(t, &netAccept, func(fd int32, connFd *int32) int32 { return eagain })
	polled := false
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		polled = true
		if wantWrite != 0 {
			t.Fatalf("accept poll wantWrite=%d, want 0", wantWrite)
		}
		*ready = 0
		return 0
	})
	c, err := l.Accept()
	if c != nil || err != ErrWouldBlock {
		t.Fatalf("Accept = %v, %v; want ErrWouldBlock", c, err)
	}
	if !polled {
		t.Fatal("Accept did not poll")
	}
}

func TestListenerAcceptPollError(t *testing.T) {
	l := &Listener{fd: 4}
	override(t, &netAccept, func(fd int32, connFd *int32) int32 { return eagain })
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		*ready = 0
		return econnreset
	})
	c, err := l.Accept()
	if c != nil || errCode(err) != econnreset {
		t.Fatalf("Accept = %v, %v; want ECONNRESET", c, err)
	}
}

func TestListenerAcceptDeadline(t *testing.T) {
	clock := uint32(100)
	override(t, &nowMs, func() uint32 { return clock })
	l := &Listener{fd: 4}
	if err := l.SetDeadline(30); err != nil {
		t.Fatalf("SetDeadline = %v", err)
	}
	if !l.hasDeadline || l.deadlineMs != 130 {
		t.Fatalf("deadline state %v/%d, want true/130", l.hasDeadline, l.deadlineMs)
	}
	override(t, &netAccept, func(fd int32, connFd *int32) int32 { return eagain })
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		clock += 50
		*ready = 0
		return 0
	})
	c, err := l.Accept()
	if c != nil || err != ErrTimeout {
		t.Fatalf("Accept = %v, %v; want ErrTimeout", c, err)
	}
}

func TestListenerAcceptDeadlineRetries(t *testing.T) {
	clock := uint32(0)
	override(t, &nowMs, func() uint32 { return clock })
	l := &Listener{fd: 4}
	if err := l.SetDeadline(100); err != nil {
		t.Fatalf("SetDeadline = %v", err)
	}
	attempts := 0
	override(t, &netAccept, func(fd int32, connFd *int32) int32 {
		attempts++
		if attempts < 3 {
			return eagain
		}
		*connFd = 12
		return 0
	})
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		clock += 10
		*ready = 0
		return 0
	})
	c, err := l.Accept()
	if err != nil || c == nil || c.fd != 12 || attempts != 3 {
		t.Fatalf("Accept = %v, %v, attempts=%d", c, err, attempts)
	}
}

func TestListenerAcceptTimeoutPath(t *testing.T) {
	clock := uint32(0)
	override(t, &nowMs, func() uint32 { return clock })
	l := &Listener{fd: 4}
	override(t, &netAccept, func(fd int32, connFd *int32) int32 { return eagain })
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		clock += 100
		*ready = 0
		return 0
	})
	c, err := l.AcceptTimeout(20)
	if c != nil || err != ErrTimeout {
		t.Fatalf("AcceptTimeout = %v, %v; want ErrTimeout", c, err)
	}
}

func TestListenerSetDeadline(t *testing.T) {
	var l *Listener
	if err := l.SetDeadline(10); err != ErrClosed {
		t.Fatalf("nil SetDeadline = %v, want ErrClosed", err)
	}
	l = &Listener{fd: -1}
	if err := l.SetDeadline(10); err != ErrClosed {
		t.Fatalf("closed SetDeadline = %v, want ErrClosed", err)
	}
	l = &Listener{fd: 4}
	if err := l.SetDeadline(-1); errCode(err) != einval {
		t.Fatalf("SetDeadline(-1) = %v, want EINVAL", err)
	}
	if err := l.SetDeadline(50); err != nil || !l.hasDeadline || l.deadlineMs != 50 {
		t.Fatalf("SetDeadline(50) = %v state %v/%d", err, l.hasDeadline, l.deadlineMs)
	}
	if err := l.SetDeadline(0); err != nil || l.hasDeadline {
		t.Fatalf("SetDeadline(0) = %v state hasDeadline=%v", err, l.hasDeadline)
	}
}

func TestListenerClose(t *testing.T) {
	var l *Listener
	if err := l.Close(); err != ErrClosed {
		t.Fatalf("nil Close = %v, want ErrClosed", err)
	}
	l = &Listener{fd: 4}
	var closed int32 = -1
	override(t, &netClose, func(fd int32) int32 { closed = fd; return 0 })
	if err := l.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	if closed != 4 || l.fd != -1 {
		t.Fatalf("Close closed fd %d, l.fd=%d", closed, l.fd)
	}
	if err := l.Close(); err != ErrClosed {
		t.Fatalf("second Close = %v, want ErrClosed", err)
	}
}

func TestListenerCloseError(t *testing.T) {
	l := &Listener{fd: 4}
	override(t, &netClose, func(fd int32) int32 { return ebadf })
	if err := l.Close(); errCode(err) != ebadf {
		t.Fatalf("Close = %v, want EBADF", err)
	}
	if l.fd != -1 {
		t.Fatalf("l.fd = %d after failed Close, want -1", l.fd)
	}
}

func TestTCPReadGuards(t *testing.T) {
	var c *TCPConn
	if _, err := c.Read(make([]byte, 4)); err != ErrClosed {
		t.Fatalf("nil Read = %v", err)
	}
	if _, err := (&TCPConn{fd: -1}).Read(make([]byte, 4)); err != ErrClosed {
		t.Fatalf("closed Read = %v", err)
	}
	c = &TCPConn{fd: 5}
	if n, err := c.Read(nil); n != 0 || err != nil {
		t.Fatalf("zero-length Read = %d, %v; want 0, nil", n, err)
	}
}

func TestTCPReadSuccess(t *testing.T) {
	c := &TCPConn{fd: 5}
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		if fd != 5 || length != 4 {
			t.Fatalf("netRecv fd=%d length=%d", fd, length)
		}
		*buf = 'x'
		*n = 1
		return 0
	})
	buf := make([]byte, 4)
	n, err := c.Read(buf)
	if n != 1 || err != nil || buf[0] != 'x' {
		t.Fatalf("Read = %d, %v, buf[0]=%q", n, err, buf[0])
	}
}

func TestTCPReadEOF(t *testing.T) {
	c := &TCPConn{fd: 5}
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		*n = 0
		return 0
	})
	if n, err := c.Read(make([]byte, 4)); n != 0 || err != ErrEOF {
		t.Fatalf("Read = %d, %v; want 0, ErrEOF", n, err)
	}
}

func TestTCPReadError(t *testing.T) {
	c := &TCPConn{fd: 5}
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		return econnreset
	})
	if n, err := c.Read(make([]byte, 4)); n != 0 || errCode(err) != econnreset {
		t.Fatalf("Read = %d, %v; want ECONNRESET", n, err)
	}
}

func TestTCPReadWouldBlock(t *testing.T) {
	c := &TCPConn{fd: 5}
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		if wantWrite != 0 {
			t.Fatalf("read poll wantWrite=%d, want 0", wantWrite)
		}
		*ready = 0
		return 0
	})
	if n, err := c.Read(make([]byte, 4)); n != 0 || err != ErrWouldBlock {
		t.Fatalf("Read = %d, %v; want 0, ErrWouldBlock", n, err)
	}
}

func TestTCPReadRetriesUntilData(t *testing.T) {
	c := &TCPConn{fd: 5}
	attempts := 0
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		attempts++
		if attempts == 1 {
			return eagain
		}
		*n = 2
		return 0
	})
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		*ready = 1
		return 0
	})
	n, err := c.Read(make([]byte, 4))
	if n != 2 || err != nil || attempts != 2 {
		t.Fatalf("Read = %d, %v, attempts=%d", n, err, attempts)
	}
}

func TestTCPReadTimeout(t *testing.T) {
	clock := uint32(0)
	override(t, &nowMs, func() uint32 { return clock })
	c := &TCPConn{fd: 5}
	if err := c.SetDeadline(10); err != nil {
		t.Fatalf("SetDeadline = %v", err)
	}
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		clock += 50
		*ready = 0
		return 0
	})
	if n, err := c.Read(make([]byte, 4)); n != 0 || err != ErrTimeout {
		t.Fatalf("Read = %d, %v; want 0, ErrTimeout", n, err)
	}
}

func TestTCPReadPollError(t *testing.T) {
	c := &TCPConn{fd: 5}
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		*ready = 0
		return enetunreach
	})
	if n, err := c.Read(make([]byte, 4)); n != 0 || errCode(err) != enetunreach {
		t.Fatalf("Read = %d, %v; want ENETUNREACH", n, err)
	}
}

func TestTCPReadDeadlineNotYetPassedRetries(t *testing.T) {
	clock := uint32(0)
	override(t, &nowMs, func() uint32 { return clock })
	c := &TCPConn{fd: 5}
	if err := c.SetDeadline(100); err != nil {
		t.Fatalf("SetDeadline = %v", err)
	}
	attempts := 0
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		attempts++
		if attempts == 1 {
			return eagain
		}
		*n = 1
		return 0
	})
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		clock += 10
		*ready = 0 // not ready, but deadline still ahead: retry
		return 0
	})
	n, err := c.Read(make([]byte, 4))
	if n != 1 || err != nil {
		t.Fatalf("Read = %d, %v; want 1, nil", n, err)
	}
}

func TestTCPWriteGuards(t *testing.T) {
	var c *TCPConn
	if n, err := c.Write([]byte("x")); n != 0 || err != ErrClosed {
		t.Fatalf("nil Write = %d, %v", n, err)
	}
	if n, err := (&TCPConn{fd: -1}).Write([]byte("x")); n != 0 || err != ErrClosed {
		t.Fatalf("closed Write = %d, %v", n, err)
	}
	c = &TCPConn{fd: 5}
	if n, err := c.Write(nil); n != 0 || err != nil {
		t.Fatalf("zero-length Write = %d, %v", n, err)
	}
}

func TestTCPWriteFull(t *testing.T) {
	c := &TCPConn{fd: 5}
	override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		*n = length
		return 0
	})
	n, err := c.Write([]byte("hello"))
	if n != 5 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
}

func TestTCPWritePartialSends(t *testing.T) {
	c := &TCPConn{fd: 5}
	calls := 0
	override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		calls++
		if calls == 1 {
			if length != 5 {
				t.Fatalf("first send length %d, want 5", length)
			}
			*n = 2
			return 0
		}
		if length != 3 {
			t.Fatalf("second send length %d, want 3", length)
		}
		if *buf != 'c' {
			t.Fatalf("second send starts at %q, want 'c' (offset 2)", *buf)
		}
		*n = 3
		return 0
	})
	n, err := c.Write([]byte("abcde"))
	if n != 5 || err != nil || calls != 2 {
		t.Fatalf("Write = %d, %v, calls=%d", n, err, calls)
	}
}

func TestTCPWriteErrorAfterPrefix(t *testing.T) {
	c := &TCPConn{fd: 5}
	calls := 0
	override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		calls++
		if calls == 1 {
			*n = 2
			return 0
		}
		return econnreset
	})
	n, err := c.Write([]byte("abcde"))
	if n != 2 || errCode(err) != econnreset {
		t.Fatalf("Write = %d, %v; want 2, ECONNRESET", n, err)
	}
}

func TestTCPWriteZeroSendFallsIntoPace(t *testing.T) {
	c := &TCPConn{fd: 5}
	attempts := 0
	override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		attempts++
		if attempts == 1 {
			*n = 0
			return 0 // defensive zero-send
		}
		*n = length
		return 0
	})
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		if wantWrite != 1 {
			t.Fatalf("write poll wantWrite=%d, want 1", wantWrite)
		}
		*ready = 1
		return 0
	})
	n, err := c.Write([]byte("ab"))
	if n != 2 || err != nil || attempts != 2 {
		t.Fatalf("Write = %d, %v, attempts=%d", n, err, attempts)
	}
}

func TestTCPWriteWouldBlock(t *testing.T) {
	c := &TCPConn{fd: 5}
	calls := 0
	override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		calls++
		if calls == 1 {
			*n = 1
			return 0
		}
		return eagain
	})
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		*ready = 0
		return 0
	})
	n, err := c.Write([]byte("ab"))
	if n != 1 || err != ErrWouldBlock {
		t.Fatalf("Write = %d, %v; want 1, ErrWouldBlock", n, err)
	}
}

func TestTCPWriteTimeout(t *testing.T) {
	clock := uint32(0)
	override(t, &nowMs, func() uint32 { return clock })
	c := &TCPConn{fd: 5}
	if err := c.SetDeadline(5); err != nil {
		t.Fatalf("SetDeadline = %v", err)
	}
	override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		clock += 20
		*ready = 0
		return 0
	})
	n, err := c.Write([]byte("ab"))
	if n != 0 || err != ErrTimeout {
		t.Fatalf("Write = %d, %v; want 0, ErrTimeout", n, err)
	}
}

func TestTCPWritePollError(t *testing.T) {
	c := &TCPConn{fd: 5}
	override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		*ready = 0
		return eshutdown
	})
	n, err := c.Write([]byte("ab"))
	if n != 0 || errCode(err) != eshutdown {
		t.Fatalf("Write = %d, %v; want ESHUTDOWN", n, err)
	}
}

func TestTCPCloseWrite(t *testing.T) {
	var c *TCPConn
	if err := c.CloseWrite(); err != ErrClosed {
		t.Fatalf("nil CloseWrite = %v", err)
	}
	if err := (&TCPConn{fd: -1}).CloseWrite(); err != ErrClosed {
		t.Fatalf("closed CloseWrite = %v", err)
	}
	c = &TCPConn{fd: 5}
	var gotHow int32 = -1
	override(t, &netShutdown, func(fd int32, how int32) int32 { gotHow = how; return 0 })
	if err := c.CloseWrite(); err != nil || gotHow != shutWr {
		t.Fatalf("CloseWrite = %v, how=%d", err, gotHow)
	}
	override(t, &netShutdown, func(fd int32, how int32) int32 { return enotconn })
	if err := c.CloseWrite(); errCode(err) != enotconn {
		t.Fatalf("CloseWrite error = %v, want ENOTCONN", err)
	}
}

func TestTCPClose(t *testing.T) {
	var c *TCPConn
	if err := c.Close(); err != ErrClosed {
		t.Fatalf("nil Close = %v", err)
	}
	c = &TCPConn{fd: 5}
	var shutFD, shutHow, closedFD int32 = -1, -1, -1
	override(t, &netShutdown, func(fd int32, how int32) int32 { shutFD, shutHow = fd, how; return 0 })
	override(t, &netClose, func(fd int32) int32 { closedFD = fd; return 0 })
	if err := c.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	if shutFD != 5 || shutHow != shutRdwr || closedFD != 5 || c.fd != -1 {
		t.Fatalf("Close shut=%d/%d closed=%d c.fd=%d", shutFD, shutHow, closedFD, c.fd)
	}
	if err := c.Close(); err != ErrClosed {
		t.Fatalf("second Close = %v, want ErrClosed", err)
	}
	if closedFD != 5 {
		t.Fatal("second Close called netClose again")
	}
}

func TestTCPClosePropagatesError(t *testing.T) {
	c := &TCPConn{fd: 5}
	override(t, &netShutdown, func(fd int32, how int32) int32 { return 0 })
	override(t, &netClose, func(fd int32) int32 { return econnreset })
	if err := c.Close(); errCode(err) != econnreset {
		t.Fatalf("Close = %v, want ECONNRESET", err)
	}
}

func TestTCPConnSetDeadline(t *testing.T) {
	clock := uint32(500)
	override(t, &nowMs, func() uint32 { return clock })
	var c *TCPConn
	if err := c.SetDeadline(10); err != ErrClosed {
		t.Fatalf("nil SetDeadline = %v", err)
	}
	if err := (&TCPConn{fd: -1}).SetDeadline(10); err != ErrClosed {
		t.Fatalf("closed SetDeadline = %v", err)
	}
	c = &TCPConn{fd: 5}
	if err := c.SetDeadline(-1); errCode(err) != einval {
		t.Fatalf("SetDeadline(-1) = %v, want EINVAL", err)
	}
	if err := SetDeadline(c, 40); err != nil {
		t.Fatalf("SetDeadline = %v", err)
	}
	if !c.hasDeadline || c.deadlineMs != 540 {
		t.Fatalf("deadline state %v/%d, want true/540", c.hasDeadline, c.deadlineMs)
	}
	if err := c.SetDeadline(0); err != nil || c.hasDeadline {
		t.Fatalf("SetDeadline(0) = %v hasDeadline=%v", err, c.hasDeadline)
	}
}

func TestPastWrap(t *testing.T) {
	now := uint32(5)
	override(t, &nowMs, func() uint32 { return now })
	if past(6) {
		t.Fatal("past(6) with now=5 reported passed")
	}
	if !past(5) {
		t.Fatal("past(5) with now=5 reported not passed")
	}
	// A deadline set before the 32-bit wrap is reached after it.
	now = 2
	if !past(0xFFFFFFF0) {
		t.Fatal("wrapped deadline not reported passed")
	}
	now = 0xFFFFFFF0
	if past(2) {
		t.Fatal("future deadline across wrap reported passed")
	}
}

func TestErrNameAll(t *testing.T) {
	cases := []struct {
		code int32
		name string
	}{
		{0, "OK"}, {4, "EINTR"}, {5, "EIO"}, {9, "EBADF"}, {11, "EAGAIN"},
		{12, "ENOMEM"}, {13, "EACCES"}, {22, "EINVAL"}, {32, "EPIPE"},
		{91, "ENAMETOOLONG"}, {95, "EOPNOTSUPP"}, {104, "ECONNRESET"},
		{105, "ENOBUFS"}, {106, "EAFNOSUPPORT"}, {107, "EPROTOTYPE"},
		{108, "ENOTSOCK"}, {109, "ENOPROTOOPT"}, {110, "ESHUTDOWN"},
		{111, "ECONNREFUSED"}, {112, "EADDRINUSE"}, {113, "ECONNABORTED"},
		{114, "ENETUNREACH"}, {115, "ENETDOWN"}, {116, "ETIMEDOUT"},
		{117, "EHOSTDOWN"}, {118, "EHOSTUNREACH"}, {119, "EINPROGRESS"},
		{120, "EALREADY"}, {121, "EDESTADDRREQ"}, {122, "EMSGSIZE"},
		{123, "EPROTONOSUPPORT"}, {125, "EADDRNOTAVAIL"}, {126, "ENETRESET"},
		{127, "EISCONN"}, {128, "ENOTCONN"}, {129, "ETOOMANYREFS"},
		{134, "ENOTSUP"}, {200, "EAI_NONAME"}, {201, "EAI_SERVICE"},
		{202, "EAI_FAIL"}, {203, "EAI_MEMORY"}, {204, "EAI_FAMILY"},
		{210, "HOST_NOT_FOUND"}, {211, "NO_DATA"}, {212, "NO_RECOVERY"},
		{213, "TRY_AGAIN"}, {999, "errno 999"},
	}
	for _, c := range cases {
		if got := ErrName(c.code); got != c.name {
			t.Errorf("ErrName(%d) = %q, want %q", c.code, got, c.name)
		}
		if got := ErrName(-c.code); got != c.name {
			t.Errorf("ErrName(%d) = %q, want %q (negative form)", -c.code, got, c.name)
		}
	}
}

func TestDec(t *testing.T) {
	cases := map[uint32]string{0: "0", 7: "7", 42: "42", 1234567890: "1234567890"}
	for v, want := range cases {
		if got := dec(v); got != want {
			t.Errorf("dec(%d) = %q, want %q", v, got, want)
		}
	}
}

func TestIPv4(t *testing.T) {
	if got := IPv4(192, 168, 4, 1); got != 0x0104A8C0 {
		t.Fatalf("IPv4(192,168,4,1) = %#x", got)
	}
}

func TestAddrString(t *testing.T) {
	cases := []struct {
		addr Addr
		want string
	}{
		{Addr{IP: 0, Port: 0}, "0.0.0.0:0"},
		{Addr{IP: IPv4(1, 2, 3, 4), Port: 80}, "1.2.3.4:80"},
		{Addr{IP: IPv4(10, 0, 1, 2), Port: 9000}, "10.0.1.2:9000"},
		{Addr{IP: IPv4(192, 168, 100, 99), Port: 100}, "192.168.100.99:100"},
		{Addr{IP: IPv4(255, 255, 255, 255), Port: 65535}, "255.255.255.255:65535"},
		{Addr{IP: IPv4(0, 0, 0, 1), Port: 9}, "0.0.0.1:9"},
		{Addr{IP: IPv4(0, 0, 0, 1), Port: 1000}, "0.0.0.1:1000"},
		{Addr{IP: IPv4(0, 0, 0, 1), Port: 10000}, "0.0.0.1:10000"},
	}
	for _, c := range cases {
		if got := c.addr.String(); got != c.want {
			t.Errorf("Addr.String() = %q, want %q", got, c.want)
		}
	}
}

func TestListenUDP(t *testing.T) {
	t.Run("socket error", func(t *testing.T) {
		override(t, &netDgramSocket, func(fd *int32) int32 { return enobufs })
		if c, err := ListenUDP(nil); c != nil || errCode(err) != enobufs {
			t.Fatalf("ListenUDP = %v, %v; want ENOBUFS", c, err)
		}
	})
	t.Run("bind error closes", func(t *testing.T) {
		var closed int32 = -1
		override(t, &netDgramSocket, func(fd *int32) int32 { *fd = 6; return 0 })
		override(t, &netBind, func(fd int32, ip uint32, port int32) int32 { return eaddrinuse })
		override(t, &netClose, func(fd int32) int32 { closed = fd; return 0 })
		if c, err := ListenUDP(nil); c != nil || errCode(err) != eaddrinuse || closed != 6 {
			t.Fatalf("ListenUDP = %v, %v, closed=%d", c, err, closed)
		}
	})
	t.Run("wildcard default", func(t *testing.T) {
		var gotIP uint32 = 1
		var gotPort int32 = 1
		override(t, &netDgramSocket, func(fd *int32) int32 { *fd = 6; return 0 })
		override(t, &netBind, func(fd int32, ip uint32, port int32) int32 {
			gotIP, gotPort = ip, port
			return 0
		})
		c, err := ListenUDP(nil)
		if err != nil || c == nil || c.fd != 6 {
			t.Fatalf("ListenUDP = %v, %v", c, err)
		}
		if gotIP != 0 || gotPort != 0 {
			t.Fatalf("nil laddr bound %#x/%d, want wildcard/ephemeral", gotIP, gotPort)
		}
	})
	t.Run("explicit local addr", func(t *testing.T) {
		var gotIP uint32
		var gotPort int32
		override(t, &netDgramSocket, func(fd *int32) int32 { *fd = 6; return 0 })
		override(t, &netBind, func(fd int32, ip uint32, port int32) int32 {
			gotIP, gotPort = ip, port
			return 0
		})
		ip := IPv4(192, 168, 4, 2)
		c, err := ListenUDP(&Addr{IP: ip, Port: 5000})
		if err != nil || c == nil {
			t.Fatalf("ListenUDP = %v, %v", c, err)
		}
		if gotIP != ip || gotPort != 5000 {
			t.Fatalf("bind got %#x/%d, want %#x/5000", gotIP, gotPort, ip)
		}
	})
}

func TestDialUDP(t *testing.T) {
	if c, err := DialUDP(nil, nil); c != nil || errCode(err) != einval {
		t.Fatalf("DialUDP(nil, nil) = %v, %v; want EINVAL", c, err)
	}
	t.Run("listen error", func(t *testing.T) {
		override(t, &netDgramSocket, func(fd *int32) int32 { return enobufs })
		if c, err := DialUDP(nil, &Addr{IP: IPv4(1, 2, 3, 4), Port: 9}); c != nil || errCode(err) != enobufs {
			t.Fatalf("DialUDP = %v, %v; want ENOBUFS", c, err)
		}
	})
	t.Run("connect error closes", func(t *testing.T) {
		var closed int32 = -1
		override(t, &netDgramSocket, func(fd *int32) int32 { *fd = 6; return 0 })
		override(t, &netBind, func(fd int32, ip uint32, port int32) int32 { return 0 })
		override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return enetunreach })
		override(t, &netClose, func(fd int32) int32 { closed = fd; return 0 })
		if c, err := DialUDP(nil, &Addr{IP: IPv4(1, 2, 3, 4), Port: 9}); c != nil || errCode(err) != enetunreach || closed != 6 {
			t.Fatalf("DialUDP = %v, %v, closed=%d", c, err, closed)
		}
	})
	t.Run("success", func(t *testing.T) {
		var gotIP uint32
		var gotPort int32
		override(t, &netDgramSocket, func(fd *int32) int32 { *fd = 6; return 0 })
		override(t, &netBind, func(fd int32, ip uint32, port int32) int32 { return 0 })
		override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 {
			gotIP, gotPort = ip, port
			return 0
		})
		rip := IPv4(10, 0, 0, 9)
		c, err := DialUDP(nil, &Addr{IP: rip, Port: 7000})
		if err != nil || c == nil || !c.swallowRefused {
			t.Fatalf("DialUDP = %v, %v", c, err)
		}
		if gotIP != rip || gotPort != 7000 {
			t.Fatalf("connect got %#x/%d, want %#x/7000", gotIP, gotPort, rip)
		}
	})
}

func TestUDPReadFromGuards(t *testing.T) {
	var c *UDPConn
	if n, a, err := c.ReadFrom(make([]byte, 4)); n != 0 || a != (Addr{}) || err != ErrClosed {
		t.Fatalf("nil ReadFrom = %d, %v, %v", n, a, err)
	}
	if _, _, err := (&UDPConn{fd: -1}).ReadFrom(make([]byte, 4)); err != ErrClosed {
		t.Fatalf("closed ReadFrom = %v", err)
	}
	c = &UDPConn{fd: 6}
	if n, a, err := c.ReadFrom(nil); n != 0 || a != (Addr{}) || err != nil {
		t.Fatalf("zero-length ReadFrom = %d, %v, %v", n, a, err)
	}
}

func TestUDPReadFromSuccess(t *testing.T) {
	c := &UDPConn{fd: 6}
	ip := IPv4(192, 168, 1, 9)
	override(t, &netRecvFrom, func(fd int32, buf *uint8, length int32, rip *uint32, rport *int32, n *int32) int32 {
		if fd != 6 || length != 8 {
			t.Fatalf("netRecvFrom fd=%d length=%d", fd, length)
		}
		*buf = 'q'
		*rip = ip
		*rport = 4000
		*n = 1
		return 0
	})
	buf := make([]byte, 8)
	n, addr, err := c.ReadFrom(buf)
	if err != nil || n != 1 || buf[0] != 'q' || addr.IP != ip || addr.Port != 4000 {
		t.Fatalf("ReadFrom = %d, %v, %v", n, addr, err)
	}
}

func TestUDPReadFromZeroDatagram(t *testing.T) {
	c := &UDPConn{fd: 6}
	override(t, &netRecvFrom, func(fd int32, buf *uint8, length int32, rip *uint32, rport *int32, n *int32) int32 {
		*n = 0
		*rip = IPv4(1, 1, 1, 1)
		*rport = 53
		return 0
	})
	n, addr, err := c.ReadFrom(make([]byte, 8))
	if err != nil || n != 0 || addr.Port != 53 {
		t.Fatalf("ReadFrom = %d, %v, %v; want 0, addr, nil", n, addr, err)
	}
}

func TestUDPReadFromError(t *testing.T) {
	c := &UDPConn{fd: 6}
	override(t, &netRecvFrom, func(fd int32, buf *uint8, length int32, rip *uint32, rport *int32, n *int32) int32 {
		return enetunreach
	})
	if n, a, err := c.ReadFrom(make([]byte, 8)); n != 0 || a != (Addr{}) || errCode(err) != enetunreach {
		t.Fatalf("ReadFrom = %d, %v, %v; want ENETUNREACH", n, a, err)
	}
}

func TestUDPReadFromWouldBlock(t *testing.T) {
	c := &UDPConn{fd: 6}
	override(t, &netRecvFrom, func(fd int32, buf *uint8, length int32, rip *uint32, rport *int32, n *int32) int32 {
		return eagain
	})
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		if wantWrite != 0 {
			t.Fatalf("ReadFrom poll wantWrite=%d, want 0", wantWrite)
		}
		*ready = 0
		return 0
	})
	if n, a, err := c.ReadFrom(make([]byte, 8)); n != 0 || a != (Addr{}) || err != ErrWouldBlock {
		t.Fatalf("ReadFrom = %d, %v, %v; want ErrWouldBlock", n, a, err)
	}
}

func TestUDPReadFromRetries(t *testing.T) {
	c := &UDPConn{fd: 6}
	attempts := 0
	override(t, &netRecvFrom, func(fd int32, buf *uint8, length int32, rip *uint32, rport *int32, n *int32) int32 {
		attempts++
		if attempts == 1 {
			return eagain
		}
		*n = 3
		*rip = IPv4(1, 2, 3, 4)
		*rport = 9
		return 0
	})
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		*ready = 1
		return 0
	})
	n, addr, err := c.ReadFrom(make([]byte, 8))
	if err != nil || n != 3 || addr.Port != 9 || attempts != 2 {
		t.Fatalf("ReadFrom = %d, %v, %v, attempts=%d", n, addr, err, attempts)
	}
}

func TestUDPReadFromTimeoutAndPollError(t *testing.T) {
	clock := uint32(0)
	override(t, &nowMs, func() uint32 { return clock })
	c := &UDPConn{fd: 6}
	if err := c.SetDeadline(5); err != nil {
		t.Fatalf("SetDeadline = %v", err)
	}
	override(t, &netRecvFrom, func(fd int32, buf *uint8, length int32, rip *uint32, rport *int32, n *int32) int32 {
		return eagain
	})
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		clock += 20
		*ready = 0
		return 0
	})
	if _, _, err := c.ReadFrom(make([]byte, 8)); err != ErrTimeout {
		t.Fatalf("ReadFrom = %v, want ErrTimeout", err)
	}
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		*ready = 0
		return enetunreach
	})
	if _, _, err := c.ReadFrom(make([]byte, 8)); errCode(err) != enetunreach {
		t.Fatalf("ReadFrom = %v, want ENETUNREACH", err)
	}
}

func TestUDPWriteToGuards(t *testing.T) {
	var c *UDPConn
	if n, err := c.WriteTo([]byte("x"), Addr{Port: 1}); n != 0 || err != ErrClosed {
		t.Fatalf("nil WriteTo = %d, %v", n, err)
	}
	if n, err := (&UDPConn{fd: -1}).WriteTo([]byte("x"), Addr{Port: 1}); n != 0 || err != ErrClosed {
		t.Fatalf("closed WriteTo = %d, %v", n, err)
	}
	c = &UDPConn{fd: 6}
	if n, err := c.WriteTo(nil, Addr{Port: 1}); n != 0 || err != nil {
		t.Fatalf("zero-length WriteTo = %d, %v", n, err)
	}
}

func TestUDPWriteToSuccess(t *testing.T) {
	c := &UDPConn{fd: 6}
	addr := Addr{IP: IPv4(192, 168, 4, 1), Port: 9000}
	override(t, &netSendTo, func(fd int32, buf *uint8, length int32, ip uint32, port int32, n *int32) int32 {
		if fd != 6 || length != 3 || ip != addr.IP || port != 9000 {
			t.Fatalf("netSendTo fd=%d length=%d ip=%#x port=%d", fd, length, ip, port)
		}
		*n = length
		return 0
	})
	n, err := c.WriteTo([]byte("abc"), addr)
	if n != 3 || err != nil {
		t.Fatalf("WriteTo = %d, %v", n, err)
	}
}

func TestUDPWriteToError(t *testing.T) {
	c := &UDPConn{fd: 6}
	override(t, &netSendTo, func(fd int32, buf *uint8, length int32, ip uint32, port int32, n *int32) int32 {
		return enobufs
	})
	if n, err := c.WriteTo([]byte("abc"), Addr{Port: 1}); n != 0 || errCode(err) != enobufs {
		t.Fatalf("WriteTo = %d, %v; want ENOBUFS", n, err)
	}
}

func TestUDPWriteToEagainPaths(t *testing.T) {
	t.Run("retry then success", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		attempts := 0
		override(t, &netSendTo, func(fd int32, buf *uint8, length int32, ip uint32, port int32, n *int32) int32 {
			attempts++
			if attempts == 1 {
				return eagain
			}
			*n = length
			return 0
		})
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			if wantWrite != 1 {
				t.Fatalf("WriteTo poll wantWrite=%d, want 1", wantWrite)
			}
			*ready = 1
			return 0
		})
		if n, err := c.WriteTo([]byte("abc"), Addr{Port: 1}); n != 3 || err != nil || attempts != 2 {
			t.Fatalf("WriteTo = %d, %v, attempts=%d", n, err, attempts)
		}
	})
	t.Run("would block", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		override(t, &netSendTo, func(fd int32, buf *uint8, length int32, ip uint32, port int32, n *int32) int32 {
			return eagain
		})
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 0
		})
		if n, err := c.WriteTo([]byte("abc"), Addr{Port: 1}); n != 0 || err != ErrWouldBlock {
			t.Fatalf("WriteTo = %d, %v; want ErrWouldBlock", n, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		clock := uint32(0)
		override(t, &nowMs, func() uint32 { return clock })
		c := &UDPConn{fd: 6}
		if err := c.SetDeadline(5); err != nil {
			t.Fatalf("SetDeadline = %v", err)
		}
		override(t, &netSendTo, func(fd int32, buf *uint8, length int32, ip uint32, port int32, n *int32) int32 {
			return eagain
		})
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			clock += 20
			*ready = 0
			return 0
		})
		if n, err := c.WriteTo([]byte("abc"), Addr{Port: 1}); n != 0 || err != ErrTimeout {
			t.Fatalf("WriteTo = %d, %v; want ErrTimeout", n, err)
		}
	})
	t.Run("poll error", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		override(t, &netSendTo, func(fd int32, buf *uint8, length int32, ip uint32, port int32, n *int32) int32 {
			return eagain
		})
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return eshutdown
		})
		if n, err := c.WriteTo([]byte("abc"), Addr{Port: 1}); n != 0 || errCode(err) != eshutdown {
			t.Fatalf("WriteTo = %d, %v; want ESHUTDOWN", n, err)
		}
	})
}

func TestUDPReadGuards(t *testing.T) {
	var c *UDPConn
	if n, err := c.Read(make([]byte, 4)); n != 0 || err != ErrClosed {
		t.Fatalf("nil Read = %d, %v", n, err)
	}
	if _, err := (&UDPConn{fd: -1}).Read(make([]byte, 4)); err != ErrClosed {
		t.Fatalf("closed Read = %v", err)
	}
	c = &UDPConn{fd: 6}
	if n, err := c.Read(nil); n != 0 || err != nil {
		t.Fatalf("zero-length Read = %d, %v", n, err)
	}
}

func TestUDPReadSuccess(t *testing.T) {
	c := &UDPConn{fd: 6}
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		*buf = 'z'
		*n = 1
		return 0
	})
	buf := make([]byte, 4)
	n, err := c.Read(buf)
	if n != 1 || err != nil || buf[0] != 'z' {
		t.Fatalf("Read = %d, %v, buf[0]=%q", n, err, buf[0])
	}
}

func TestUDPReadSwallowsRefusedOnce(t *testing.T) {
	c := &UDPConn{fd: 6, swallowRefused: true}
	attempts := 0
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		attempts++
		if attempts == 1 {
			return econnrefused
		}
		*n = 1
		return 0
	})
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		*ready = 1
		return 0
	})
	n, err := c.Read(make([]byte, 4))
	if n != 1 || err != nil || attempts != 2 {
		t.Fatalf("Read = %d, %v, attempts=%d", n, err, attempts)
	}
	if c.swallowRefused {
		t.Fatal("swallowRefused not cleared after absorbing the leftover error")
	}
}

func TestUDPReadSecondRefusedIsError(t *testing.T) {
	c := &UDPConn{fd: 6, swallowRefused: false}
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		return econnrefused
	})
	if n, err := c.Read(make([]byte, 4)); n != 0 || errCode(err) != econnrefused {
		t.Fatalf("Read = %d, %v; want ECONNREFUSED", n, err)
	}
}

func TestUDPReadError(t *testing.T) {
	c := &UDPConn{fd: 6}
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		return enotconn
	})
	if n, err := c.Read(make([]byte, 4)); n != 0 || errCode(err) != enotconn {
		t.Fatalf("Read = %d, %v; want ENOTCONN", n, err)
	}
}

func TestUDPReadEagainPaths(t *testing.T) {
	t.Run("would block", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 0
		})
		if n, err := c.Read(make([]byte, 4)); n != 0 || err != ErrWouldBlock {
			t.Fatalf("Read = %d, %v; want ErrWouldBlock", n, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		clock := uint32(0)
		override(t, &nowMs, func() uint32 { return clock })
		c := &UDPConn{fd: 6}
		if err := c.SetDeadline(5); err != nil {
			t.Fatalf("SetDeadline = %v", err)
		}
		override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			clock += 20
			*ready = 0
			return 0
		})
		if n, err := c.Read(make([]byte, 4)); n != 0 || err != ErrTimeout {
			t.Fatalf("Read = %d, %v; want ErrTimeout", n, err)
		}
	})
	t.Run("retry then success", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		attempts := 0
		override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
			attempts++
			if attempts == 1 {
				return eagain
			}
			*n = 2
			return 0
		})
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 1
			return 0
		})
		if n, err := c.Read(make([]byte, 4)); n != 2 || err != nil {
			t.Fatalf("Read = %d, %v; want 2, nil", n, err)
		}
	})
	t.Run("poll error", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return econnreset
		})
		if n, err := c.Read(make([]byte, 4)); n != 0 || errCode(err) != econnreset {
			t.Fatalf("Read = %d, %v; want ECONNRESET", n, err)
		}
	})
}

func TestUDPWrite(t *testing.T) {
	var c *UDPConn
	if n, err := c.Write([]byte("x")); n != 0 || err != ErrClosed {
		t.Fatalf("nil Write = %d, %v", n, err)
	}
	if n, err := (&UDPConn{fd: -1}).Write([]byte("x")); n != 0 || err != ErrClosed {
		t.Fatalf("closed Write = %d, %v", n, err)
	}
	c = &UDPConn{fd: 6}
	if n, err := c.Write(nil); n != 0 || err != nil {
		t.Fatalf("zero-length Write = %d, %v", n, err)
	}

	t.Run("success", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 {
			*n = length
			return 0
		})
		if n, err := c.Write([]byte("abc")); n != 3 || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	})
	t.Run("error", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 { return enotconn })
		if n, err := c.Write([]byte("abc")); n != 0 || errCode(err) != enotconn {
			t.Fatalf("Write = %d, %v; want ENOTCONN", n, err)
		}
	})
	t.Run("retry then success", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		attempts := 0
		override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 {
			attempts++
			if attempts == 1 {
				return eagain
			}
			*n = length
			return 0
		})
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			if wantWrite != 1 {
				t.Fatalf("Write poll wantWrite=%d, want 1", wantWrite)
			}
			*ready = 1
			return 0
		})
		if n, err := c.Write([]byte("abc")); n != 3 || err != nil || attempts != 2 {
			t.Fatalf("Write = %d, %v, attempts=%d", n, err, attempts)
		}
	})
	t.Run("would block", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 0
		})
		if n, err := c.Write([]byte("abc")); n != 0 || err != ErrWouldBlock {
			t.Fatalf("Write = %d, %v; want ErrWouldBlock", n, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		clock := uint32(0)
		override(t, &nowMs, func() uint32 { return clock })
		c := &UDPConn{fd: 6}
		if err := c.SetDeadline(5); err != nil {
			t.Fatalf("SetDeadline = %v", err)
		}
		override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			clock += 20
			*ready = 0
			return 0
		})
		if n, err := c.Write([]byte("abc")); n != 0 || err != ErrTimeout {
			t.Fatalf("Write = %d, %v; want ErrTimeout", n, err)
		}
	})
	t.Run("poll error", func(t *testing.T) {
		c := &UDPConn{fd: 6}
		override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 { return eagain })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return eshutdown
		})
		if n, err := c.Write([]byte("abc")); n != 0 || errCode(err) != eshutdown {
			t.Fatalf("Write = %d, %v; want ESHUTDOWN", n, err)
		}
	})
}

func TestUDPClose(t *testing.T) {
	var c *UDPConn
	if err := c.Close(); err != ErrClosed {
		t.Fatalf("nil Close = %v", err)
	}
	c = &UDPConn{fd: 6}
	var closed int32 = -1
	override(t, &netClose, func(fd int32) int32 { closed = fd; return 0 })
	if err := c.Close(); err != nil || closed != 6 || c.fd != -1 {
		t.Fatalf("Close = %v, closed=%d, c.fd=%d", err, closed, c.fd)
	}
	if err := c.Close(); err != ErrClosed {
		t.Fatalf("second Close = %v, want ErrClosed", err)
	}
	c = &UDPConn{fd: 7}
	override(t, &netClose, func(fd int32) int32 { return econnreset })
	if err := c.Close(); errCode(err) != econnreset {
		t.Fatalf("Close = %v, want ECONNRESET", err)
	}
}

func TestUDPConnSetDeadline(t *testing.T) {
	clock := uint32(300)
	override(t, &nowMs, func() uint32 { return clock })
	var c *UDPConn
	if err := c.SetDeadline(10); err != ErrClosed {
		t.Fatalf("nil SetDeadline = %v", err)
	}
	if err := (&UDPConn{fd: -1}).SetDeadline(10); err != ErrClosed {
		t.Fatalf("closed SetDeadline = %v", err)
	}
	c = &UDPConn{fd: 6}
	if err := c.SetDeadline(-1); errCode(err) != einval {
		t.Fatalf("SetDeadline(-1) = %v, want EINVAL", err)
	}
	if err := c.SetDeadline(25); err != nil || !c.hasDeadline || c.deadlineMs != 325 {
		t.Fatalf("SetDeadline(25) = %v state %v/%d", err, c.hasDeadline, c.deadlineMs)
	}
	if err := c.SetDeadline(0); err != nil || c.hasDeadline {
		t.Fatalf("SetDeadline(0) = %v hasDeadline=%v", err, c.hasDeadline)
	}
}

// TestSocketDeadlinePace pins the shared pace helper directly.
func TestSocketDeadlinePace(t *testing.T) {
	clock := uint32(0)
	override(t, &nowMs, func() uint32 { return clock })

	t.Run("poll error", func(t *testing.T) {
		d := &socketDeadline{}
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return econnreset
		})
		if got := d.pace(3, false); got != econnreset {
			t.Fatalf("pace = %d, want ECONNRESET", got)
		}
	})
	t.Run("deadline passed", func(t *testing.T) {
		d := &socketDeadline{deadlineMs: 5, hasDeadline: true}
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			clock = 10
			return 0
		})
		if got := d.pace(3, true); got != etimedout {
			t.Fatalf("pace = %d, want ETIMEDOUT", got)
		}
	})
	t.Run("no deadline not ready", func(t *testing.T) {
		d := &socketDeadline{}
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 0
		})
		if got := d.pace(3, false); got != eagain {
			t.Fatalf("pace = %d, want EAGAIN", got)
		}
	})
	t.Run("no deadline ready", func(t *testing.T) {
		d := &socketDeadline{}
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 1
			return 0
		})
		if got := d.pace(3, false); got != 0 {
			t.Fatalf("pace = %d, want 0", got)
		}
	})
	t.Run("deadline ahead retries", func(t *testing.T) {
		clock = 0
		d := &socketDeadline{deadlineMs: 100, hasDeadline: true}
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 0
		})
		if got := d.pace(3, false); got != 0 {
			t.Fatalf("pace = %d, want 0 (retry)", got)
		}
	})
}

// TestTCPConnImplementsConn is the compile-time assertion's runtime twin.
func TestTCPConnImplementsConn(t *testing.T) {
	var c Conn = &TCPConn{fd: 1}
	if err := c.SetDeadline(0); err != nil {
		t.Fatalf("SetDeadline = %v", err)
	}
	if _, err := c.Read(nil); err != nil {
		t.Fatalf("zero-length Read on interface = %v", err)
	}
}
