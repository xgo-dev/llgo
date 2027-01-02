//go:build !(llgo && baremetal)

package tls

import (
	"errors"
	"io"
	stdnet "net"
	"time"
)

type tlsAddr string

func (a tlsAddr) Network() string { return "tcp" }
func (a tlsAddr) String() string  { return string(a) }

// netConnAdapter wraps *TLSConn to satisfy Go's standard net.Conn interface
// (host builds; the bare-metal C3 stdlib net port is not available yet)
// (for direct use with net/http.Transport.DialTLSContext, bufio, etc.).
type netConnAdapter struct {
	c      *TLSConn
	remote tlsAddr
}

// NetConn adapts c to Go's standard library net.Conn interface. ErrEOF is
// translated to io.EOF so standard library readers (net/http, io.ReadAll,
// bufio) observe normal end-of-stream semantics.
func (c *TLSConn) NetConn(remoteAddr string) stdnet.Conn {
	return &netConnAdapter{c: c, remote: tlsAddr(remoteAddr)}
}

// DialNetConn connects and completes the TLS handshake, returning a standard
// net.Conn backed by the lightweight bare-metal mbedTLS stack.
func DialNetConn(addr string, timeoutMs int32, cfg *Config) (stdnet.Conn, error) {
	c, err := Dial(addr, timeoutMs, cfg)
	if err != nil {
		return nil, err
	}
	return c.NetConn(addr), nil
}

func (a *netConnAdapter) Read(p []byte) (int, error) {
	n, err := a.c.Read(p)
	if errors.Is(err, ErrEOF) {
		return n, io.EOF
	}
	return n, err
}

func (a *netConnAdapter) Write(p []byte) (int, error) {
	return a.c.Write(p)
}

func (a *netConnAdapter) Close() error {
	return a.c.Close()
}

func (a *netConnAdapter) LocalAddr() stdnet.Addr  { return tlsAddr("0.0.0.0:0") }
func (a *netConnAdapter) RemoteAddr() stdnet.Addr { return a.remote }

func (a *netConnAdapter) SetDeadline(t time.Time) error {
	if t.IsZero() {
		return a.c.SetDeadline(0)
	}
	ms := int32(time.Until(t) / time.Millisecond)
	if ms < 1 {
		ms = 1
	}
	return a.c.SetDeadline(ms)
}

func (a *netConnAdapter) SetReadDeadline(t time.Time) error  { return a.SetDeadline(t) }
func (a *netConnAdapter) SetWriteDeadline(t time.Time) error { return a.SetDeadline(t) }
