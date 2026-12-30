// Host-build state-machine tests for tls: the stub bindings are function
// values, so each test replaces the ones it needs with a scripted fake and
// drives the real dial, handshake, record-layer and close paths.
package tls

import (
	"errors"
	"io"
	"os"
	"testing"
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestMain(m *testing.M) {
	initSentinels()
	os.Exit(m.Run())
}

func override[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func IPv4ForTest(b0, b1, b2, b3 uint8) uint32 {
	return uint32(b0) | uint32(b1)<<8 | uint32(b2)<<16 | uint32(b3)<<24
}

func codeOf(err error) int32 {
	if err == nil {
		return 0
	}
	return esperr.Code(err)
}

// TestHostBindingDefaults pins the honest default of every host stub.
func TestHostBindingDefaults(t *testing.T) {
	var h uintptr
	var b byte
	var n int32
	var ip uint32
	var fd int32
	if got := tlsNew(1, &b, 1, &b, 1, 0, 0, &h); got != errUnsupported {
		t.Errorf("tlsNew = %#x", got)
	}
	if tlsVersion(0) != nil || tlsCiphersuite(0) != nil {
		t.Error("tlsVersion/tlsCiphersuite returned non-nil")
	}
	if got := tlsPeerCert(0, &b, 1, &n); got != errUnsupported {
		t.Errorf("tlsPeerCert = %#x", got)
	}
	if got := tlsHandstep(0); got != errUnsupported {
		t.Errorf("tlsHandstep = %#x", got)
	}
	if got := tlsRead(0, &b, 1, &n); got != errUnsupported {
		t.Errorf("tlsRead = %#x", got)
	}
	if got := tlsWrite(0, &b, 1, &n); got != errUnsupported {
		t.Errorf("tlsWrite = %#x", got)
	}
	if got := tlsCloseNotify(0); got != errUnsupported {
		t.Errorf("tlsCloseNotify = %#x", got)
	}
	tlsFree(0)
	if got := netSocket(&fd); got != errUnsupported {
		t.Errorf("netSocket = %#x", got)
	}
	if got := netConnect(1, ip, 1); got != errUnsupported {
		t.Errorf("netConnect = %#x", got)
	}
	if got := netResolve(&b, 1, &ip); got != errUnsupported {
		t.Errorf("netResolve = %#x", got)
	}
	var ready int32
	if got := netPoll(1, 0, 20, &ready); got != errUnsupported || ready != 0 {
		t.Errorf("netPoll = %#x ready=%d", got, ready)
	}
	if got := netSockError(1, &n); got != errUnsupported {
		t.Errorf("netSockError = %#x", got)
	}
	if got := netShutdown(1, shutRdwr); got != errUnsupported {
		t.Errorf("netShutdown = %#x", got)
	}
	if got := netClose(1); got != errUnsupported {
		t.Errorf("netClose = %#x", got)
	}
	if nowMs() != 0 {
		t.Error("nowMs default is not 0")
	}
}

func TestSplitHostPort(t *testing.T) {
	good := []struct {
		addr string
		host string
		port uint16
	}{
		{"127.0.0.1:9443", "127.0.0.1", 9443},
		{"example.com:80", "example.com", 80},
		{"host:65535", "host", 65535},
		{"host:1", "host", 1},
	}
	for _, c := range good {
		host, port, e := splitHostPort(c.addr)
		if e != 0 || host != c.host || port != c.port {
			t.Errorf("splitHostPort(%q) = %q, %d, %d", c.addr, host, port, e)
		}
	}
	bad := []struct {
		addr string
		code int32
	}{
		{"", einval},
		{"host", einval},
		{":80", einval},
		{"host:", einval},
		{"::1:80", einval},
		{"host:0", einval},
		{"host:65536", einval},
		{"host:123456", einval},
		{"host:8a", einval},
		{"host:-1", einval},
	}
	for _, c := range bad {
		if _, _, e := splitHostPort(c.addr); e != c.code {
			t.Errorf("splitHostPort(%q) code = %d, want %d", c.addr, e, c.code)
		}
	}
	long := make([]byte, 256)
	for i := range long {
		long[i] = 'a'
	}
	if _, _, e := splitHostPort(string(long) + ":80"); e != enametoolong {
		t.Errorf("splitHostPort(long host) code = %d, want ENAMETOOLONG", e)
	}
}

func TestResolveHost(t *testing.T) {
	if _, e := resolveHost(""); e != einval {
		t.Fatalf("resolveHost(\"\") = %d, want EINVAL", e)
	}
	long := make([]byte, 256)
	for i := range long {
		long[i] = 'a'
	}
	if _, e := resolveHost(string(long)); e != enametoolong {
		t.Fatalf("resolveHost(long) = %d, want ENAMETOOLONG", e)
	}
	override(t, &netResolve, func(host *byte, length int32, ip *uint32) int32 { return 210 })
	if _, e := resolveHost("example.com"); e != 210 {
		t.Fatalf("resolveHost = %d, want 210", e)
	}
	want := uint32(0x0104A8C0)
	var gotHost string
	override(t, &netResolve, func(host *byte, length int32, ip *uint32) int32 {
		gotHost = string(unsafe.Slice(host, int(length)))
		*ip = want
		return 0
	})
	ip, e := resolveHost("1.2.3.4")
	if e != 0 || ip != want || gotHost != "1.2.3.4" {
		t.Fatalf("resolveHost = %#x, %d, host=%q", ip, e, gotHost)
	}
}

func TestBoolToInt32(t *testing.T) {
	if boolToInt32(true) != 1 || boolToInt32(false) != 0 {
		t.Fatal("boolToInt32 wrong")
	}
}

func TestDialGuards(t *testing.T) {
	cfg := &Config{InsecureSkipVerify: true}
	if _, err := Dial("127.0.0.1:9443", 0, cfg); codeOf(err) != einval {
		t.Fatalf("Dial(timeout=0) = %v, want EINVAL", err)
	}
	if _, err := Dial("127.0.0.1:9443", -5, cfg); codeOf(err) != einval {
		t.Fatalf("Dial(timeout=-5) = %v, want EINVAL", err)
	}
	if _, err := Dial("badaddr", 100, cfg); codeOf(err) != einval {
		t.Fatalf("Dial(bad addr) = %v, want EINVAL", err)
	}
	if _, err := Dial("127.0.0.1:9443", 100, &Config{InsecureSkipVerify: true, MinVersion: 0x0301}); codeOf(err) != einval {
		t.Fatalf("Dial(bad MinVersion) = %v, want EINVAL", err)
	}
	if _, err := Dial("127.0.0.1:9443", 100, nil); !errors.Is(err, ErrNoRootCAs) {
		t.Fatalf("Dial(nil cfg) = %v, want ErrNoRootCAs", err)
	}
	longName := make([]byte, 256)
	for i := range longName {
		longName[i] = 'n'
	}
	if _, err := Dial("127.0.0.1:9443", 100, &Config{InsecureSkipVerify: true, ServerName: string(longName)}); codeOf(err) != enametoolong {
		t.Fatalf("Dial(long ServerName) = %v, want ENAMETOOLONG", err)
	}
	override(t, &netResolve, func(host *byte, length int32, ip *uint32) int32 { return 213 })
	if _, err := Dial("example.com:443", 100, cfg); codeOf(err) != 213 {
		t.Fatalf("Dial(resolve fail) = %v, want 213", err)
	}
}

// dialFake wires the happy-path fakes up to tlsNew and stops there (or
// proceeds when h is set).
type dialFake struct {
	closedFD   int32
	shutdownFD int32
	freedH     uintptr
}

func newDialFake(t *testing.T) *dialFake {
	t.Helper()
	f := &dialFake{closedFD: -1, shutdownFD: -1}
	override(t, &netSocket, func(fd *int32) int32 { *fd = 5; return 0 })
	override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return 0 })
	override(t, &netClose, func(fd int32) int32 { f.closedFD = fd; return 0 })
	override(t, &netShutdown, func(fd int32, how int32) int32 { f.shutdownFD = fd; return 0 })
	override(t, &tlsFree, func(h uintptr) { f.freedH = h })
	return f
}

func TestDialIPConnectPaths(t *testing.T) {
	t.Run("socket error", func(t *testing.T) {
		override(t, &netSocket, func(fd *int32) int32 { return 105 })
		if _, err := TLSDial(1, 443, 100, nil); codeOf(err) != 105 {
			t.Fatalf("dialIP = %v, want 105", err)
		}
	})
	t.Run("connect failure closes", func(t *testing.T) {
		f := newDialFake(t)
		override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return 111 })
		if _, err := TLSDial(1, 443, 100, nil); codeOf(err) != 111 || f.closedFD != 5 {
			t.Fatalf("dialIP = %v, closed=%d", err, f.closedFD)
		}
	})
	t.Run("poll error", func(t *testing.T) {
		f := newDialFake(t)
		override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return einprogress })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			if wantWrite != 1 {
				t.Fatalf("connect poll wantWrite=%d, want 1", wantWrite)
			}
			*ready = 0
			return 114
		})
		if _, err := TLSDial(1, 443, 100, nil); codeOf(err) != 114 || f.closedFD != 5 {
			t.Fatalf("dialIP = %v, closed=%d", err, f.closedFD)
		}
	})
	t.Run("sock error call error", func(t *testing.T) {
		f := newDialFake(t)
		override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return ealready })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 1
			return 0
		})
		override(t, &netSockError, func(fd int32, e *int32) int32 { return 104 })
		if _, err := TLSDial(1, 443, 100, nil); codeOf(err) != 104 || f.closedFD != 5 {
			t.Fatalf("dialIP = %v, closed=%d", err, f.closedFD)
		}
	})
	t.Run("SO_ERROR set", func(t *testing.T) {
		f := newDialFake(t)
		override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return einprogress })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 1
			return 0
		})
		override(t, &netSockError, func(fd int32, e *int32) int32 { *e = 111; return 0 })
		if _, err := TLSDial(1, 443, 100, nil); codeOf(err) != 111 || f.closedFD != 5 {
			t.Fatalf("dialIP = %v, closed=%d", err, f.closedFD)
		}
	})
	t.Run("connect timeout", func(t *testing.T) {
		f := newDialFake(t)
		clock := uint32(0)
		override(t, &nowMs, func() uint32 { return clock })
		override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return einprogress })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			clock += 100
			*ready = 0
			return 0
		})
		if _, err := TLSDial(1, 443, 50, nil); err != ErrTimeout || f.closedFD != 5 {
			t.Fatalf("dialIP = %v, closed=%d", err, f.closedFD)
		}
	})
	t.Run("connect retries until ready", func(t *testing.T) {
		newDialFake(t)
		override(t, &netConnect, func(fd int32, ip uint32, port int32) int32 { return einprogress })
		polls := 0
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			polls++
			if polls < 3 {
				*ready = 0
			} else {
				*ready = 1
			}
			return 0
		})
		override(t, &netSockError, func(fd int32, e *int32) int32 { *e = 0; return 0 })
		override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
			verifyNone int32, minVersion int32, h *uintptr) int32 {
			*h = 0x1234
			return 0
		})
		override(t, &tlsHandstep, func(h uintptr) int32 { return 0 })
		c, err := TLSDial(1, 443, 1000, nil)
		if err != nil || c == nil || c.fd != 5 || c.h != 0x1234 || polls != 3 {
			t.Fatalf("dialIP = %v, %v, polls=%d", c, err, polls)
		}
	})
}

func TestDialIPSetupAndHandshake(t *testing.T) {
	t.Run("tlsNew error frees nothing and closes", func(t *testing.T) {
		f := newDialFake(t)
		override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
			verifyNone int32, minVersion int32, h *uintptr) int32 {
			return tlsCaParseFailed
		})
		if _, err := TLSDial(1, 443, 100, []byte("ca")); !errors.Is(err, ErrCaParseFailed) || f.closedFD != 5 {
			t.Fatalf("dialIP = %v, closed=%d", err, f.closedFD)
		}
	})
	t.Run("tlsNew argument shapes", func(t *testing.T) {
		type args struct {
			fd         int32
			caPtr      *byte
			caLen      int32
			hostPtr    *byte
			hostLen    int32
			verifyNone int32
			minVersion int32
		}
		var got args
		setup := func(t *testing.T) {
			newDialFake(t)
			override(t, &netResolve, func(host *byte, length int32, ip *uint32) int32 {
				*ip = IPv4ForTest(127, 0, 0, 1)
				return 0
			})
			override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
				verifyNone int32, minVersion int32, h *uintptr) int32 {
				got = args{fd, caPEM, caLen, host, hostLen, verifyNone, minVersion}
				return 1 // stop after setup
			})
		}
		t.Run("insecure no ca no host", func(t *testing.T) {
			setup(t)
			if _, err := TLSDial(0x0104A8C0, 9443, 100, nil); codeOf(err) != 1 {
				t.Fatalf("dialIP = %v", err)
			}
			if got.caPtr != nil || got.caLen != 0 || got.hostPtr != nil || got.hostLen != 0 ||
				got.verifyNone != 1 || got.minVersion != 0 || got.fd != 5 {
				t.Fatalf("tlsNew args = %+v", got)
			}
		})
		t.Run("ca and hostname", func(t *testing.T) {
			setup(t)
			ca := []byte("PEMDATA")
			if _, err := Dial("127.0.0.1:443", 100, &Config{RootCAs: ca, ServerName: "svc.local", MinVersion: VersionTLS13}); codeOf(err) != 1 {
				t.Fatalf("Dial = %v", err)
			}
			if got.caPtr == nil || got.caLen != 7 || string(unsafe.Slice(got.caPtr, int(got.caLen))) != "PEMDATA" {
				t.Fatalf("ca args = %v/%d", got.caPtr, got.caLen)
			}
			if got.hostPtr == nil || got.hostLen != 9 || string(unsafe.Slice(got.hostPtr, int(got.hostLen))) != "svc.local" {
				t.Fatalf("host args = %v/%d", got.hostPtr, got.hostLen)
			}
			if got.verifyNone != 0 || got.minVersion != int32(VersionTLS13) {
				t.Fatalf("verifyNone=%d minVersion=%#x", got.verifyNone, got.minVersion)
			}
		})
		t.Run("insecure ignores ca", func(t *testing.T) {
			setup(t)
			if _, err := Dial("127.0.0.1:443", 100, &Config{RootCAs: []byte("x"), InsecureSkipVerify: true}); codeOf(err) != 1 {
				t.Fatalf("Dial = %v", err)
			}
			if got.caPtr != nil || got.caLen != 0 || got.verifyNone != 1 {
				t.Fatalf("tlsNew args = %+v", got)
			}
			if got.hostLen != 9 || string(unsafe.Slice(got.hostPtr, int(got.hostLen))) != "127.0.0.1" {
				t.Fatalf("default hostname not passed: %v/%d", got.hostPtr, got.hostLen)
			}
		})
	})

	t.Run("handshake success", func(t *testing.T) {
		newDialFake(t)
		override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
			verifyNone int32, minVersion int32, h *uintptr) int32 {
			*h = 0x99
			return 0
		})
		override(t, &tlsHandstep, func(h uintptr) int32 {
			if h != 0x99 {
				t.Fatalf("tlsHandstep handle %#x", h)
			}
			return 0
		})
		c, err := TLSDial(1, 443, 100, nil)
		if err != nil || c.h != 0x99 || c.fd != 5 {
			t.Fatalf("dialIP = %v, %v", c, err)
		}
	})
	t.Run("handshake wants read then succeeds", func(t *testing.T) {
		newDialFake(t)
		override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
			verifyNone int32, minVersion int32, h *uintptr) int32 {
			*h = 0x99
			return 0
		})
		steps := 0
		override(t, &tlsHandstep, func(h uintptr) int32 {
			steps++
			if steps == 1 {
				return mbErrWantRead
			}
			return 0
		})
		var want int32 = -1
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			want = wantWrite
			*ready = 0
			return 0
		})
		c, err := TLSDial(1, 443, 100, nil)
		if err != nil || c == nil || steps != 2 || want != 0 {
			t.Fatalf("dialIP = %v, %v, steps=%d want=%d", c, err, steps, want)
		}
	})
	t.Run("handshake wants write polls writable", func(t *testing.T) {
		newDialFake(t)
		override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
			verifyNone int32, minVersion int32, h *uintptr) int32 {
			*h = 0x99
			return 0
		})
		steps := 0
		override(t, &tlsHandstep, func(h uintptr) int32 {
			steps++
			if steps == 1 {
				return mbErrWantWrite
			}
			return 0
		})
		var want int32 = -1
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			want = wantWrite
			*ready = 1
			return 0
		})
		if _, err := TLSDial(1, 443, 100, nil); err != nil || want != 1 {
			t.Fatalf("dialIP = %v, want=%d", err, want)
		}
	})
	t.Run("handshake poll error frees", func(t *testing.T) {
		f := newDialFake(t)
		override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
			verifyNone int32, minVersion int32, h *uintptr) int32 {
			*h = 0x99
			return 0
		})
		override(t, &tlsHandstep, func(h uintptr) int32 { return mbErrWantRead })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 104
		})
		if _, err := TLSDial(1, 443, 100, nil); codeOf(err) != 104 || f.freedH != 0x99 || f.closedFD != 5 {
			t.Fatalf("dialIP = %v freed=%#x closed=%d", err, f.freedH, f.closedFD)
		}
	})
	t.Run("handshake timeout frees", func(t *testing.T) {
		f := newDialFake(t)
		clock := uint32(0)
		override(t, &nowMs, func() uint32 { return clock })
		override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
			verifyNone int32, minVersion int32, h *uintptr) int32 {
			*h = 0x99
			return 0
		})
		override(t, &tlsHandstep, func(h uintptr) int32 { return mbErrWantWrite })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			clock += 100
			*ready = 0
			return 0
		})
		if _, err := TLSDial(1, 443, 50, nil); err != ErrHandshakeTimeout || f.freedH != 0x99 || f.closedFD != 5 {
			t.Fatalf("dialIP = %v freed=%#x closed=%d", err, f.freedH, f.closedFD)
		}
	})
	t.Run("cert verify failed", func(t *testing.T) {
		f := newDialFake(t)
		override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
			verifyNone int32, minVersion int32, h *uintptr) int32 {
			*h = 0x99
			return 0
		})
		override(t, &tlsHandstep, func(h uintptr) int32 { return mbErrCertVerifyFailed })
		if _, err := TLSDial(1, 443, 100, nil); err != ErrCertVerifyFailed || f.freedH != 0x99 || f.closedFD != 5 {
			t.Fatalf("dialIP = %v freed=%#x closed=%d", err, f.freedH, f.closedFD)
		}
	})
	t.Run("handshake fatal error", func(t *testing.T) {
		f := newDialFake(t)
		override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
			verifyNone int32, minVersion int32, h *uintptr) int32 {
			*h = 0x99
			return 0
		})
		override(t, &tlsHandstep, func(h uintptr) int32 { return -0x7780 })
		if _, err := TLSDial(1, 443, 100, nil); err != ErrHandshake || f.freedH != 0x99 || f.closedFD != 5 {
			t.Fatalf("dialIP = %v freed=%#x closed=%d", err, f.freedH, f.closedFD)
		}
	})
}

func TestTLSDialTimeoutGuard(t *testing.T) {
	if _, err := TLSDial(1, 443, 0, nil); codeOf(err) != einval {
		t.Fatalf("TLSDial(0) = %v, want EINVAL", err)
	}
}

func TestTLSConnRead(t *testing.T) {
	if _, err := (*TLSConn)(nil).Read(make([]byte, 1)); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Read = %v", err)
	}
	if _, err := (&TLSConn{fd: -1}).Read(make([]byte, 1)); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Read = %v", err)
	}
	c := &TLSConn{h: 1, fd: 5}
	if n, err := c.Read(nil); n != 0 || err != nil {
		t.Fatalf("empty Read = %d, %v", n, err)
	}

	t.Run("data", func(t *testing.T) {
		override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			*buf = 'z'
			*n = 1
			return 0
		})
		buf := make([]byte, 4)
		n, err := c.Read(buf)
		if n != 1 || err != nil || buf[0] != 'z' {
			t.Fatalf("Read = %d, %v, buf=%q", n, err, buf[0])
		}
	})
	t.Run("zero bytes is EOF", func(t *testing.T) {
		override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			*n = 0
			return 0
		})
		if _, err := c.Read(make([]byte, 4)); err != ErrEOF {
			t.Fatalf("Read = %v, want ErrEOF", err)
		}
	})
	for _, code := range []int32{mbErrPeerCloseNotify, mbErrConnEOF} {
		t.Run("close notify "+ErrName(code), func(t *testing.T) {
			override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 { return code })
			if _, err := c.Read(make([]byte, 4)); err != ErrEOF {
				t.Fatalf("Read = %v, want ErrEOF", err)
			}
		})
	}
	t.Run("fatal error", func(t *testing.T) {
		override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 { return -0x7780 })
		if _, err := c.Read(make([]byte, 4)); codeOf(err) != -0x7780 {
			t.Fatalf("Read = %v, want fatal code", err)
		}
	})
	t.Run("would block", func(t *testing.T) {
		override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 { return mbErrWantRead })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			if wantWrite != 0 {
				t.Fatalf("read poll wantWrite=%d, want 0", wantWrite)
			}
			*ready = 0
			return 0
		})
		if _, err := c.Read(make([]byte, 4)); err != ErrWouldBlock {
			t.Fatalf("Read = %v, want ErrWouldBlock", err)
		}
	})
	t.Run("want write polls writable and retries", func(t *testing.T) {
		attempts := 0
		override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			attempts++
			if attempts == 1 {
				return mbErrWantWrite
			}
			*n = 2
			return 0
		})
		var want int32 = -1
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			want = wantWrite
			*ready = 1
			return 0
		})
		if n, err := c.Read(make([]byte, 4)); n != 2 || err != nil || want != 1 {
			t.Fatalf("Read = %d, %v, want=%d", n, err, want)
		}
	})
	t.Run("poll error", func(t *testing.T) {
		override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 { return mbErrWantRead })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 104
		})
		if _, err := c.Read(make([]byte, 4)); codeOf(err) != 104 {
			t.Fatalf("Read = %v, want 104", err)
		}
	})
	t.Run("deadline timeout", func(t *testing.T) {
		clock := uint32(0)
		override(t, &nowMs, func() uint32 { return clock })
		dc := &TLSConn{h: 1, fd: 5}
		if err := dc.SetDeadline(5); err != nil {
			t.Fatalf("SetDeadline = %v", err)
		}
		override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 { return mbErrWantRead })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			clock += 50
			*ready = 0
			return 0
		})
		if _, err := dc.Read(make([]byte, 4)); err != ErrTimeout {
			t.Fatalf("Read = %v, want ErrTimeout", err)
		}
	})
	t.Run("deadline ahead retries", func(t *testing.T) {
		clock := uint32(0)
		override(t, &nowMs, func() uint32 { return clock })
		dc := &TLSConn{h: 1, fd: 5}
		if err := dc.SetDeadline(100); err != nil {
			t.Fatalf("SetDeadline = %v", err)
		}
		attempts := 0
		override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			attempts++
			if attempts == 1 {
				return mbErrWantRead
			}
			*n = 1
			return 0
		})
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 0
		})
		if n, err := dc.Read(make([]byte, 4)); n != 1 || err != nil {
			t.Fatalf("Read = %d, %v", n, err)
		}
	})
}

func TestTLSConnWrite(t *testing.T) {
	if _, err := (*TLSConn)(nil).Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Write = %v", err)
	}
	if _, err := (&TLSConn{fd: -1}).Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Write = %v", err)
	}
	c := &TLSConn{h: 1, fd: 5}
	if n, err := c.Write(nil); n != 0 || err != nil {
		t.Fatalf("empty Write = %d, %v", n, err)
	}

	t.Run("full write", func(t *testing.T) {
		override(t, &tlsWrite, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			*n = length
			return 0
		})
		if n, err := c.Write([]byte("abc")); n != 3 || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	})
	t.Run("partial writes loop", func(t *testing.T) {
		calls := 0
		override(t, &tlsWrite, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			calls++
			if calls == 1 {
				if length != 5 {
					t.Fatalf("first write length %d", length)
				}
				*n = 2
				return 0
			}
			if *buf != 'c' || length != 3 {
				t.Fatalf("second write starts at %q length %d", *buf, length)
			}
			*n = 3
			return 0
		})
		if n, err := c.Write([]byte("abcde")); n != 5 || err != nil || calls != 2 {
			t.Fatalf("Write = %d, %v, calls=%d", n, err, calls)
		}
	})
	t.Run("zero accepted is would block", func(t *testing.T) {
		override(t, &tlsWrite, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			*n = 0
			return 0
		})
		n, err := c.Write([]byte("abc"))
		if n != 0 || !errors.Is(err, ErrWouldBlock) {
			t.Fatalf("Write = %d, %v; want 0, ErrWouldBlock", n, err)
		}
	})
	t.Run("want read retries", func(t *testing.T) {
		attempts := 0
		override(t, &tlsWrite, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			attempts++
			if attempts == 1 {
				return mbErrWantRead
			}
			*n = length
			return 0
		})
		var want int32 = -1
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			want = wantWrite
			*ready = 1
			return 0
		})
		if n, err := c.Write([]byte("abc")); n != 3 || err != nil || want != 0 {
			t.Fatalf("Write = %d, %v, want=%d", n, err, want)
		}
	})
	t.Run("want write polls writable", func(t *testing.T) {
		attempts := 0
		override(t, &tlsWrite, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			attempts++
			if attempts == 1 {
				return mbErrWantWrite
			}
			*n = length
			return 0
		})
		var want int32 = -1
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			want = wantWrite
			*ready = 1
			return 0
		})
		if n, err := c.Write([]byte("abc")); n != 3 || err != nil || want != 1 {
			t.Fatalf("Write = %d, %v, want=%d", n, err, want)
		}
	})
	t.Run("would block without deadline", func(t *testing.T) {
		override(t, &tlsWrite, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			return mbErrWantWrite
		})
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 0
		})
		if n, err := c.Write([]byte("abc")); n != 0 || err != ErrWouldBlock {
			t.Fatalf("Write = %d, %v; want ErrWouldBlock", n, err)
		}
	})
	t.Run("timeout after prefix", func(t *testing.T) {
		clock := uint32(0)
		override(t, &nowMs, func() uint32 { return clock })
		dc := &TLSConn{h: 1, fd: 5}
		if err := dc.SetDeadline(5); err != nil {
			t.Fatalf("SetDeadline = %v", err)
		}
		calls := 0
		override(t, &tlsWrite, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			calls++
			if calls == 1 {
				*n = 1
				return 0
			}
			return mbErrWantWrite
		})
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			clock += 50
			*ready = 0
			return 0
		})
		if n, err := dc.Write([]byte("abc")); n != 1 || err != ErrTimeout {
			t.Fatalf("Write = %d, %v; want 1, ErrTimeout", n, err)
		}
	})
	t.Run("fatal error", func(t *testing.T) {
		calls := 0
		override(t, &tlsWrite, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			calls++
			if calls == 1 {
				*n = 1
				return 0
			}
			return -0x7780
		})
		if n, err := c.Write([]byte("abc")); n != 1 || codeOf(err) != -0x7780 {
			t.Fatalf("Write = %d, %v; want 1, fatal", n, err)
		}
	})
	t.Run("poll error after prefix", func(t *testing.T) {
		calls := 0
		override(t, &tlsWrite, func(h uintptr, buf *byte, length int32, n *int32) int32 {
			calls++
			if calls == 1 {
				*n = 1
				return 0
			}
			return mbErrWantWrite
		})
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 104
		})
		if n, err := c.Write([]byte("abc")); n != 1 || codeOf(err) != 104 {
			t.Fatalf("Write = %d, %v; want 1, 104", n, err)
		}
	})
}

func TestTLSConnClose(t *testing.T) {
	if err := (*TLSConn)(nil).Close(); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Close = %v", err)
	}
	if err := (&TLSConn{fd: -1}).Close(); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Close = %v", err)
	}

	type closeLog struct {
		freedH   uintptr
		shutFD   int32
		shutHow  int32
		closedFD int32
	}
	setup := func(t *testing.T) (*TLSConn, *closeLog) {
		t.Helper()
		c := &TLSConn{h: 0x77, fd: 5}
		l := &closeLog{shutFD: -1, closedFD: -1}
		override(t, &tlsFree, func(h uintptr) { l.freedH = h })
		override(t, &netShutdown, func(fd int32, how int32) int32 { l.shutFD, l.shutHow = fd, how; return 0 })
		override(t, &netClose, func(fd int32) int32 { l.closedFD = fd; return 0 })
		return c, l
	}

	t.Run("clean close", func(t *testing.T) {
		c, l := setup(t)
		override(t, &tlsCloseNotify, func(h uintptr) int32 { return 0 })
		if err := c.Close(); err != nil {
			t.Fatalf("Close = %v", err)
		}
		if l.freedH != 0x77 || l.shutFD != 5 || l.shutHow != shutRdwr || l.closedFD != 5 {
			t.Fatalf("close log = %+v", l)
		}
		if c.fd != -1 || c.h != 0 {
			t.Fatalf("conn state fd=%d h=%#x", c.fd, c.h)
		}
		if err := c.Close(); !errors.Is(err, ErrClosed) {
			t.Fatalf("second Close = %v, want ErrClosed", err)
		}
	})
	t.Run("close notify retries then succeeds", func(t *testing.T) {
		c, _ := setup(t)
		calls := 0
		override(t, &tlsCloseNotify, func(h uintptr) int32 {
			calls++
			if calls == 1 {
				return mbErrWantRead
			}
			return 0
		})
		var want int32 = -1
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			want = wantWrite
			*ready = 0
			return 0
		})
		if err := c.Close(); err != nil || calls != 2 || want != 0 {
			t.Fatalf("Close = %v, calls=%d want=%d", err, calls, want)
		}
	})
	t.Run("close notify wants write", func(t *testing.T) {
		c, _ := setup(t)
		calls := 0
		override(t, &tlsCloseNotify, func(h uintptr) int32 {
			calls++
			if calls == 1 {
				return mbErrWantWrite
			}
			return 0
		})
		var want int32 = -1
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			want = wantWrite
			*ready = 1
			return 0
		})
		if err := c.Close(); err != nil || want != 1 {
			t.Fatalf("Close = %v, want=%d", err, want)
		}
	})
	t.Run("poll error reported, teardown anyway", func(t *testing.T) {
		c, l := setup(t)
		override(t, &tlsCloseNotify, func(h uintptr) int32 { return mbErrWantRead })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 104
		})
		if err := c.Close(); codeOf(err) != 104 || l.freedH != 0x77 || l.closedFD != 5 {
			t.Fatalf("Close = %v, log=%+v", err, l)
		}
	})
	t.Run("close notify timeout", func(t *testing.T) {
		c, l := setup(t)
		clock := uint32(0)
		override(t, &nowMs, func() uint32 { return clock })
		override(t, &tlsCloseNotify, func(h uintptr) int32 { return mbErrWantRead })
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			clock += 600
			*ready = 0
			return 0
		})
		if err := c.Close(); !errors.Is(err, ErrWantPollExhausted) || l.freedH != 0x77 {
			t.Fatalf("Close = %v, log=%+v", err, l)
		}
	})
	t.Run("fatal close notify error reported", func(t *testing.T) {
		c, l := setup(t)
		override(t, &tlsCloseNotify, func(h uintptr) int32 { return -0x7780 })
		if err := c.Close(); codeOf(err) != -0x7780 || l.freedH != 0x77 || l.closedFD != 5 {
			t.Fatalf("Close = %v, log=%+v", err, l)
		}
	})
	t.Run("net close error surfaces when no report", func(t *testing.T) {
		c, _ := setup(t)
		override(t, &tlsCloseNotify, func(h uintptr) int32 { return 0 })
		override(t, &netClose, func(fd int32) int32 { return 104 })
		if err := c.Close(); codeOf(err) != 104 {
			t.Fatalf("Close = %v, want 104", err)
		}
	})
	t.Run("report wins over net close error", func(t *testing.T) {
		c, _ := setup(t)
		override(t, &tlsCloseNotify, func(h uintptr) int32 { return -0x7780 })
		override(t, &netClose, func(fd int32) int32 { return 104 })
		if err := c.Close(); codeOf(err) != -0x7780 {
			t.Fatalf("Close = %v, want fatal code", err)
		}
	})
}

func TestTLSConnSetDeadline(t *testing.T) {
	if err := (*TLSConn)(nil).SetDeadline(1); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil SetDeadline = %v", err)
	}
	if err := (&TLSConn{fd: -1}).SetDeadline(1); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed SetDeadline = %v", err)
	}
	clock := uint32(300)
	override(t, &nowMs, func() uint32 { return clock })
	c := &TLSConn{h: 1, fd: 5}
	if err := c.SetDeadline(-1); codeOf(err) != einval {
		t.Fatalf("SetDeadline(-1) = %v, want EINVAL", err)
	}
	if err := c.SetDeadline(25); err != nil || !c.hasDeadline || c.deadlineMs != 325 {
		t.Fatalf("SetDeadline(25) = %v state %v/%d", err, c.hasDeadline, c.deadlineMs)
	}
	if err := c.SetDeadline(0); err != nil || c.hasDeadline {
		t.Fatalf("SetDeadline(0) = %v hasDeadline=%v", err, c.hasDeadline)
	}
}

func cstr(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func TestTLSConnState(t *testing.T) {
	if st := (*TLSConn)(nil).State(); st.Version != "" || len(st.PeerCerts) != 0 {
		t.Fatalf("nil State = %+v", st)
	}
	if st := (&TLSConn{fd: -1}).State(); st.Version != "" {
		t.Fatalf("closed State = %+v", st)
	}
	c := &TLSConn{h: 0x42, fd: 5}
	ver := cstr("TLSv1.3")
	cipher := cstr("TLS1-3-AES-128-GCM-SHA256")
	override(t, &tlsVersion, func(h uintptr) *byte { return &ver[0] })
	override(t, &tlsCiphersuite, func(h uintptr) *byte { return &cipher[0] })

	t.Run("peer cert error leaves version/cipher", func(t *testing.T) {
		override(t, &tlsPeerCert, func(h uintptr, buf *byte, cap int32, outLen *int32) int32 {
			return -0x004E
		})
		st := c.State()
		if st.Version != "TLSv1.3" || st.CipherSuite != "TLS1-3-AES-128-GCM-SHA256" || len(st.PeerCerts) != 0 {
			t.Fatalf("State = %+v", st)
		}
	})
	t.Run("no peer cert", func(t *testing.T) {
		override(t, &tlsPeerCert, func(h uintptr, buf *byte, cap int32, outLen *int32) int32 {
			*outLen = 0
			return 0
		})
		st := c.State()
		if len(st.PeerCerts) != 0 {
			t.Fatalf("State = %+v", st)
		}
	})
	t.Run("peer cert success", func(t *testing.T) {
		calls := 0
		override(t, &tlsPeerCert, func(h uintptr, buf *byte, cap int32, outLen *int32) int32 {
			calls++
			if calls == 1 {
				if buf != nil || cap != 0 {
					t.Fatalf("size query got buf=%v cap=%d", buf, cap)
				}
				*outLen = 3
				return 0
			}
			if buf == nil || cap != 3 {
				t.Fatalf("read got buf=%v cap=%d", buf, cap)
			}
			copy(unsafe.Slice(buf, 3), "DER")
			return 0
		})
		st := c.State()
		if len(st.PeerCerts) != 1 || string(st.PeerCerts[0]) != "DER" {
			t.Fatalf("State = %+v", st)
		}
	})
	t.Run("peer cert read error", func(t *testing.T) {
		calls := 0
		override(t, &tlsPeerCert, func(h uintptr, buf *byte, cap int32, outLen *int32) int32 {
			calls++
			if calls == 1 {
				*outLen = 3
				return 0
			}
			return -0x004E
		})
		st := c.State()
		if len(st.PeerCerts) != 0 || st.Version != "TLSv1.3" {
			t.Fatalf("State = %+v", st)
		}
	})
}

func TestTLSConnBuffered(t *testing.T) {
	if got := (*TLSConn)(nil).Buffered(); got != 0 {
		t.Fatalf("nil Buffered = %d", got)
	}
	if got := (&TLSConn{fd: -1}).Buffered(); got != 0 {
		t.Fatalf("closed Buffered = %d", got)
	}
	c := &TLSConn{h: 0x42, fd: 5}
	var seen uintptr
	override(t, &tlsBytesAvail, func(h uintptr) int32 {
		seen = h
		return 250
	})
	if got := c.Buffered(); got != 250 || seen != 0x42 {
		t.Fatalf("Buffered = %d (h=%#x)", got, seen)
	}
}

func TestTLSPace(t *testing.T) {
	clock := uint32(0)
	override(t, &nowMs, func() uint32 { return clock })
	c := &TLSConn{h: 1, fd: 5}
	t.Run("poll error", func(t *testing.T) {
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 104
		})
		if got := c.pace(false); got != 104 {
			t.Fatalf("pace = %d, want 104", got)
		}
	})
	t.Run("wantWrite mapping", func(t *testing.T) {
		var want int32 = -1
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			want = wantWrite
			*ready = 1
			return 0
		})
		if got := c.pace(true); got != 0 || want != 1 {
			t.Fatalf("pace = %d want=%d", got, want)
		}
	})
	t.Run("deadline passed", func(t *testing.T) {
		dc := &TLSConn{h: 1, fd: 5, deadlineMs: 5, hasDeadline: true}
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			clock = 10
			return 0
		})
		if got := dc.pace(false); got != etimedout {
			t.Fatalf("pace = %d, want ETIMEDOUT", got)
		}
	})
	t.Run("no deadline not ready", func(t *testing.T) {
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 0
		})
		if got := c.pace(false); got != eagain {
			t.Fatalf("pace = %d, want EAGAIN", got)
		}
	})
	t.Run("no deadline ready", func(t *testing.T) {
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 1
			return 0
		})
		if got := c.pace(false); got != 0 {
			t.Fatalf("pace = %d, want 0", got)
		}
	})
	t.Run("deadline ahead retries", func(t *testing.T) {
		clock = 0
		dc := &TLSConn{h: 1, fd: 5, deadlineMs: 100, hasDeadline: true}
		override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
			*ready = 0
			return 0
		})
		if got := dc.pace(false); got != 0 {
			t.Fatalf("pace = %d, want 0", got)
		}
	})
}

func TestPastTLS(t *testing.T) {
	now := uint32(5)
	override(t, &nowMs, func() uint32 { return now })
	if past(6) || !past(5) {
		t.Fatal("past wrong around now=5")
	}
	now = 2
	if !past(0xFFFFFFF0) {
		t.Fatal("wrapped deadline not passed")
	}
	now = 0xFFFFFFF0
	if past(2) {
		t.Fatal("future deadline across wrap reported passed")
	}
}

func TestErrNameAllTLS(t *testing.T) {
	cases := map[int32]string{
		mbErrWantRead:         "MBEDTLS_ERR_SSL_WANT_READ",
		mbErrWantWrite:        "MBEDTLS_ERR_SSL_WANT_WRITE",
		mbErrPeerCloseNotify:  "MBEDTLS_ERR_SSL_PEER_CLOSE_NOTIFY",
		mbErrConnEOF:          "MBEDTLS_ERR_SSL_CONN_EOF",
		mbErrCertVerifyFailed: "MBEDTLS_ERR_X509_CERT_VERIFY_FAILED",
		-0x7780:               "MBEDTLS_ERR_SSL_FATAL_ALERT_MESSAGE",
		-0x7700:               "MBEDTLS_ERR_SSL_UNEXPECTED_MESSAGE",
		-0x7300:               "MBEDTLS_ERR_SSL_DECODE_ERROR",
		-0x7200:               "MBEDTLS_ERR_SSL_INVALID_RECORD",
		-0x7180:               "MBEDTLS_ERR_SSL_INVALID_MAC",
		-0x7080:               "MBEDTLS_ERR_SSL_FEATURE_UNAVAILABLE",
		-0x7000:               "MBEDTLS_ERR_SSL_CRYPTO_IN_PROGRESS",
		-0x7A00:               "MBEDTLS_ERR_SSL_BAD_CERTIFICATE",
		-0x7500:               "MBEDTLS_ERR_SSL_UNSUPPORTED_EXTENSION",
		-0x7800:               "MBEDTLS_ERR_SSL_UNRECOGNIZED_NAME",
		-0x7480:               "MBEDTLS_ERR_SSL_NO_CLIENT_CERTIFICATE",
		-0x004C:               "MBEDTLS_ERR_NET_RECV_FAILED",
		-0x004E:               "MBEDTLS_ERR_NET_SEND_FAILED",
		-0x004F:               "MBEDTLS_ERR_NET_CONN_RESET",
		-9999:                 "mbedtls -0x270f",
		-11:                   "EAGAIN",
		0:                     "OK",
		tlsHandshakeTimeout:   "TLS_ERR_HANDSHAKE_TIMEOUT",
		tlsCertVerifyFailed:   "TLS_ERR_CERT_VERIFY",
		tlsCaParseFailed:      "TLS_ERR_CA_PARSE",
		tlsWantPollExhausted:  "TLS_ERR_WANT_POLL_EXHAUSTED",
		tlsHandshakeFailure:   "TLS_ERR_HANDSHAKE",
		tlsPsaInitFailed:      "TLS_ERR_PSA_INIT",
		tlsNoRootCAs:          "TLS_ERR_NO_ROOT_CAS",
		tlsNoPeerCert:         "TLS_ERR_NO_PEER_CERT",
		4:                     "EINTR", 5: "EIO", 9: "EBADF", 11: "EAGAIN", 12: "ENOMEM",
		13: "EACCES", 22: "EINVAL", 32: "EPIPE", 91: "ENAMETOOLONG",
		95: "EOPNOTSUPP", 104: "ECONNRESET", 105: "ENOBUFS",
		106: "EAFNOSUPPORT", 107: "EPROTOTYPE", 108: "ENOTSOCK",
		109: "ENOPROTOOPT", 110: "ESHUTDOWN", 111: "ECONNREFUSED",
		112: "EADDRINUSE", 113: "ECONNABORTED", 114: "ENETUNREACH",
		115: "ENETDOWN", 116: "ETIMEDOUT", 117: "EHOSTDOWN",
		118: "EHOSTUNREACH", 119: "EINPROGRESS", 120: "EALREADY",
		121: "EDESTADDRREQ", 122: "EMSGSIZE", 123: "EPROTONOSUPPORT",
		125: "EADDRNOTAVAIL", 126: "ENETRESET", 127: "EISCONN",
		128: "ENOTCONN", 134: "ENOTSUP", 210: "errno 210",
	}
	for code, want := range cases {
		if got := ErrName(code); got != want {
			t.Errorf("ErrName(%d) = %q, want %q", code, got, want)
		}
	}
}

func TestDecHexTLS(t *testing.T) {
	if dec(0) != "0" || dec(123) != "123" {
		t.Fatal("dec wrong")
	}
	if hex(0) != "0" || hex(0x1a2b) != "1a2b" || hex(0xf) != "f" {
		t.Fatalf("hex wrong: %q %q %q", hex(0), hex(0x1a2b), hex(0xf))
	}
}

func TestCString(t *testing.T) {
	if got := cString(nil); got != "" {
		t.Fatalf("cString(nil) = %q", got)
	}
	empty := cstr("")
	if got := cString(&empty[0]); got != "" {
		t.Fatalf("cString(empty) = %q", got)
	}
	s := cstr("hello")
	if got := cString(&s[0]); got != "hello" {
		t.Fatalf("cString = %q", got)
	}
}

func TestNetConnAdapter(t *testing.T) {
	if got := tlsAddr("x").Network(); got != "tcp" {
		t.Fatalf("Network = %q", got)
	}
	if got := tlsAddr("1.2.3.4:443").String(); got != "1.2.3.4:443" {
		t.Fatalf("String = %q", got)
	}
	c := &TLSConn{h: 1, fd: 5}
	ad := c.NetConn("1.2.3.4:443").(*netConnAdapter)
	if ad.LocalAddr().String() != "0.0.0.0:0" {
		t.Fatalf("LocalAddr = %q", ad.LocalAddr())
	}
	if ad.RemoteAddr().String() != "1.2.3.4:443" {
		t.Fatalf("RemoteAddr = %q", ad.RemoteAddr())
	}
	if err := ad.SetDeadline(time.Time{}); err != nil || c.hasDeadline {
		t.Fatalf("SetDeadline(zero) = %v hasDeadline=%v", err, c.hasDeadline)
	}
	if err := ad.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil || !c.hasDeadline {
		t.Fatalf("SetReadDeadline = %v hasDeadline=%v", err, c.hasDeadline)
	}
	if err := ad.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil || !c.hasDeadline {
		t.Fatalf("SetWriteDeadline(past) = %v hasDeadline=%v", err, c.hasDeadline)
	}
	if err := ad.SetDeadline(time.Time{}); err != nil || c.hasDeadline {
		t.Fatalf("clearing deadline = %v hasDeadline=%v", err, c.hasDeadline)
	}
	// ErrEOF is translated to io.EOF.
	override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 {
		*n = 0
		return 0
	})
	if n, err := ad.Read(make([]byte, 4)); n != 0 || err != io.EOF {
		t.Fatalf("adapter Read EOF = %d, %v", n, err)
	}
	// Other errors pass through.
	override(t, &tlsRead, func(h uintptr, buf *byte, length int32, n *int32) int32 {
		return mbErrWantRead
	})
	override(t, &netPoll, func(fd int32, wantWrite, timeoutMs int32, ready *int32) int32 {
		*ready = 0
		return 0
	})
	if _, err := ad.Read(make([]byte, 4)); err != ErrWouldBlock {
		t.Fatalf("adapter Read = %v, want ErrWouldBlock", err)
	}
	override(t, &tlsWrite, func(h uintptr, buf *byte, length int32, n *int32) int32 {
		*n = length
		return 0
	})
	if n, err := ad.Write([]byte("abc")); n != 3 || err != nil {
		t.Fatalf("adapter Write = %d, %v", n, err)
	}
	override(t, &tlsCloseNotify, func(h uintptr) int32 { return 0 })
	override(t, &netShutdown, func(fd int32, how int32) int32 { return 0 })
	override(t, &netClose, func(fd int32) int32 { return 0 })
	if err := ad.Close(); err != nil {
		t.Fatalf("adapter Close = %v", err)
	}
}

func TestDialNetConn(t *testing.T) {
	if _, err := DialNetConn("127.0.0.1:443", 0, &Config{InsecureSkipVerify: true}); codeOf(err) != einval {
		t.Fatalf("DialNetConn(bad timeout) = %v, want EINVAL", err)
	}
	newDialFake(t)
	override(t, &netResolve, func(host *byte, length int32, ip *uint32) int32 {
		*ip = IPv4ForTest(127, 0, 0, 1)
		return 0
	})
	override(t, &tlsNew, func(fd int32, caPEM *byte, caLen int32, host *byte, hostLen int32,
		verifyNone int32, minVersion int32, h *uintptr) int32 {
		*h = 0x55
		return 0
	})
	override(t, &tlsHandstep, func(h uintptr) int32 { return 0 })
	conn, err := DialNetConn("127.0.0.1:443", 100, &Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("DialNetConn = %v", err)
	}
	if conn.RemoteAddr().String() != "127.0.0.1:443" {
		t.Fatalf("RemoteAddr = %q", conn.RemoteAddr())
	}
}
