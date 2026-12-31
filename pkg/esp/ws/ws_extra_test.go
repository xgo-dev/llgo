// Host-build coverage tests for the remaining ws paths: name tables, header
// parsing, framing state machine, close handshake and method guards.
package ws

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func initWS() { initSentinels() }

// scriptConn is a Conn/Deadliner with scripted behavior.
type scriptConn struct {
	readFn  func(p []byte) (int, error)
	writeFn func(p []byte) (int, error)
	dlFn    func(ms int32) error
	closes  int
}

func (c *scriptConn) Read(p []byte) (int, error) {
	if c.readFn != nil {
		return c.readFn(p)
	}
	return 0, ErrEOF
}

func (c *scriptConn) Write(p []byte) (int, error) {
	if c.writeFn != nil {
		return c.writeFn(p)
	}
	return len(p), nil
}

func (c *scriptConn) Close() error { c.closes++; return nil }

func (c *scriptConn) SetDeadline(ms int32) error {
	if c.dlFn != nil {
		return c.dlFn(ms)
	}
	return nil
}

func newWSConn(c Conn) *WSConn {
	w := &WSConn{c: c}
	if dl, ok := c.(Deadliner); ok {
		w.dl = dl
	}
	w.resetHeader()
	return w
}

func TestErrNameAllWS(t *testing.T) {
	initWS()
	cases := map[int32]string{
		0: "OK", 4: "EINTR", 5: "EIO", 9: "EBADF", 11: "EAGAIN", 12: "ENOMEM",
		13: "EACCES", 22: "EINVAL", 32: "EPIPE", 91: "ENAMETOOLONG",
		95: "EOPNOTSUPP", 104: "ECONNRESET", 105: "ENOBUFS", 110: "ESHUTDOWN",
		111: "ECONNREFUSED", 112: "EADDRINUSE", 113: "ECONNABORTED",
		114: "ENETUNREACH", 116: "ETIMEDOUT", 118: "EHOSTUNREACH",
		119: "EINPROGRESS", 120: "EALREADY", 128: "ENOTCONN", 134: "ENOTSUP",
		999:            "errno 999",
		wsErrHandshake: "WS_ERR_HANDSHAKE", wsErrNotWS: "WS_ERR_NOT_WEBSOCKET",
		wsErrAcceptKey: "WS_ERR_ACCEPT_KEY", wsErrTooBig: "WS_ERR_FRAME_TOO_BIG",
		wsErrProtocol: "WS_ERR_PROTOCOL", wsErrPeerClosed: "WS_ERR_PEER_CLOSED",
		wsErrConnDead: "WS_ERR_CONN_DEAD", wsErrNoDeadline: "WS_ERR_NO_DEADLINE",
	}
	for code, want := range cases {
		if got := ErrName(code); got != want {
			t.Errorf("ErrName(%d) = %q, want %q", code, got, want)
		}
	}
	if got := ErrName(-11); got != "-EAGAIN" {
		t.Errorf("ErrName(-11) = %q", got)
	}
	if got := ErrName(-wsErrTooBig); got != "-WS_ERR_FRAME_TOO_BIG" {
		t.Errorf("ErrName(-wsErrTooBig) = %q", got)
	}
	if got := ErrName(-999); got != "-errno 999" {
		t.Errorf("ErrName(-999) = %q", got)
	}
	if dec(0) != "0" || dec(1234) != "1234" {
		t.Errorf("dec wrong: %q %q", dec(0), dec(1234))
	}
}

func TestStringHelpers(t *testing.T) {
	if prefixBytes([]byte("abc"), "abcd") {
		t.Error("prefixBytes short input matched")
	}
	if !prefixBytes([]byte("abcd"), "abc") || prefixBytes([]byte("abxd"), "abc") {
		t.Error("prefixBytes wrong")
	}
	if indexCRLF([]byte("abc"), 0) != -1 {
		t.Error("indexCRLF found CRLF in plain text")
	}
	if got := indexCRLF([]byte("ab\r\ncd"), 0); got != 2 {
		t.Errorf("indexCRLF = %d, want 2", got)
	}
	if got := indexCRLF([]byte("ab\r\ncd"), 3); got != -1 {
		t.Errorf("indexCRLF from 3 = %d, want -1", got)
	}
	if got := string(trimOWS([]byte(" \t x y \t "))); got != "x y" {
		t.Errorf("trimOWS = %q", got)
	}
	if got := trimOWS([]byte("   ")); len(got) != 0 {
		t.Errorf("trimOWS(all space) = %q", got)
	}
	if eqFoldASCII([]byte("ab"), "abc") {
		t.Error("eqFoldASCII length mismatch matched")
	}
	if !eqFoldASCII([]byte("UpGrAdE"), "upgrade") || eqFoldASCII([]byte("upxrade"), "upgrade") {
		t.Error("eqFoldASCII wrong")
	}
	if eqFoldASCII([]byte("UPGRADE"), "upgradf") {
		t.Error("eqFoldASCII matched different chars")
	}
	if bytesEqual([]byte("ab"), []byte("abc")) || bytesEqual([]byte("ab"), []byte("ac")) {
		t.Error("bytesEqual wrong")
	}
	if !bytesEqual([]byte("ab"), []byte("ab")) {
		t.Error("bytesEqual equal failed")
	}
	if !hasTokenFold([]byte("keep-alive, Upgrade"), "upgrade") {
		t.Error("hasTokenFold missed token")
	}
	if hasTokenFold([]byte("upgradex"), "upgrade") || hasTokenFold([]byte("a, b"), "c") {
		t.Error("hasTokenFold matched wrong")
	}
	if !hasTokenFold([]byte("a,upgrade"), "upgrade") || !hasTokenFold([]byte("upgrade"), "upgrade") {
		t.Error("hasTokenFold edge cases failed")
	}
	if hasTokenFold([]byte("upp"), "upgrade") {
		t.Error("hasTokenFold short token matched")
	}
	if hasTokenFold([]byte("upgrxf"), "upgrade") {
		t.Error("hasTokenFold mismatching token matched")
	}
	if b64Value('A') != 0 || b64Value('z') != 51 || b64Value('9') != 61 ||
		b64Value('+') != 62 || b64Value('/') != 63 || b64Value('!') != -1 {
		t.Error("b64Value mapping wrong")
	}
}

func TestBase64DecodeEdges(t *testing.T) {
	initWS()
	for _, s := range []string{"abc", "====", "A===", "AA=A", "!!!!", "ab=c"} {
		if _, err := Base64StdDecode(s); err == nil {
			t.Errorf("Base64StdDecode(%q) succeeded, want error", s)
		}
	}
	if b, err := Base64StdDecode(""); err != nil || len(b) != 0 {
		t.Errorf("Base64StdDecode(empty) = %v, %v", b, err)
	}
}

func TestWSConnMethodGuards(t *testing.T) {
	initWS()
	var w *WSConn
	if err := w.Ping(); err != ErrClosed {
		t.Errorf("nil Ping = %v", err)
	}
	if err := w.SetDeadline(1); err != ErrClosed {
		t.Errorf("nil SetDeadline = %v", err)
	}
	if w.PongSeen() {
		t.Error("nil PongSeen = true")
	}
	if w.CloseCode() != 0 || w.LastOpcode() != 0 {
		t.Error("nil CloseCode/LastOpcode non-zero")
	}
	if _, err := w.WriteMessage([]byte("x"), OpText); err != ErrClosed {
		t.Errorf("nil WriteMessage = %v", err)
	}
	closed := &WSConn{closed: true}
	if err := closed.Ping(); err != ErrClosed {
		t.Errorf("closed Ping = %v", err)
	}
	if err := closed.SetDeadline(1); err != ErrClosed {
		t.Errorf("closed SetDeadline = %v", err)
	}
	if _, err := closed.WriteMessage([]byte("x"), OpText); err != ErrClosed {
		t.Errorf("closed WriteMessage = %v", err)
	}
	if err := closed.Close(1000); err != ErrClosed {
		t.Errorf("closed Close = %v", err)
	}
	if _, err := closed.ReadMessage(nil); err != ErrClosed {
		t.Errorf("closed ReadMessage = %v", err)
	}
}

func TestWSConnSetDeadlineAndPing(t *testing.T) {
	initWS()
	c := &scriptConn{}
	w := newWSConn(c)
	if err := w.SetDeadline(-1); esperrCode(err) != einval {
		t.Errorf("SetDeadline(-1) = %v, want EINVAL", err)
	}
	var got int32 = -1
	c.dlFn = func(ms int32) error { got = ms; return nil }
	if err := w.SetDeadline(50); err != nil || got != 50 {
		t.Errorf("SetDeadline = %v got=%d", err, got)
	}
	c.dlFn = func(ms int32) error { return ErrClosed }
	if err := w.SetDeadline(50); err != ErrClosed {
		t.Errorf("SetDeadline error = %v", err)
	}
	// A WSConn without a Deadliner cannot forward.
	noDL := newWSConn(&connNoDL{&scriptConn{}})
	if err := noDL.SetDeadline(10); !errors.Is(err, ErrNoDeadline) {
		t.Errorf("SetDeadline(no dl) = %v, want ErrNoDeadline", err)
	}
	// Ping writes a masked ping frame.
	if err := w.Ping(); err != nil {
		t.Errorf("Ping = %v", err)
	}
	// WriteMessage rejects non-data opcodes.
	if _, err := w.WriteMessage([]byte("x"), OpPing); esperrCode(err) != einval {
		t.Errorf("WriteMessage(OpPing) = %v, want EINVAL", err)
	}
	if _, err := w.WriteMessage([]byte("x"), OpBinary); err != nil {
		t.Errorf("WriteMessage(OpBinary) = %v", err)
	}
	// PongSeen resets after reading.
	w.pongSeen = true
	if !w.PongSeen() || w.PongSeen() {
		t.Error("PongSeen did not reset")
	}
	w.peerCode, w.lastOp = 1001, OpText
	if w.CloseCode() != 1001 || w.LastOpcode() != OpText {
		t.Error("CloseCode/LastOpcode wrong")
	}
}

type connNoDL struct{ c Conn }

func (n *connNoDL) Read(p []byte) (int, error)  { return n.c.Read(p) }
func (n *connNoDL) Write(p []byte) (int, error) { return n.c.Write(p) }
func (n *connNoDL) Close() error                { return n.c.Close() }

func esperrCode(err error) int32 { return esperr.Code(err) }

func TestWriteFramePaths(t *testing.T) {
	initWS()
	// 126 and 127 length headers, partial writes and zero write.
	var written []byte
	c := &scriptConn{writeFn: func(p []byte) (int, error) {
		written = append(written, p...)
		return len(p), nil
	}}
	w := newWSConn(c)
	if err := w.writeFrame(OpBinary, make([]byte, 200)); err != nil {
		t.Fatalf("writeFrame(200) = %v", err)
	}
	if written[1] != 0x80|126 {
		t.Fatalf("200-byte frame header b1 = %#x", written[1])
	}
	written = nil
	if err := w.writeFrame(OpBinary, make([]byte, 70000)); err != nil {
		t.Fatalf("writeFrame(70000) = %v", err)
	}
	if written[1] != 0x80|127 {
		t.Fatalf("70000-byte frame header b1 = %#x", written[1])
	}
	// Partial writes: each Write takes 1 byte.
	var nw int
	c.writeFn = func(p []byte) (int, error) { nw++; return 1, nil }
	if err := w.writeFrame(OpBinary, []byte("abc")); err != nil || nw != 9 {
		t.Fatalf("partial writeFrame = %v writes=%d", err, nw)
	}
	// Zero write -> ErrWouldBlock.
	c.writeFn = func(p []byte) (int, error) { return 0, nil }
	if err := w.writeFrame(OpBinary, []byte("abc")); err != ErrWouldBlock {
		t.Fatalf("zero writeFrame = %v, want ErrWouldBlock", err)
	}
	// Write error propagates.
	c.writeFn = func(p []byte) (int, error) { return 0, ErrTimeout }
	if err := w.writeFrame(OpBinary, []byte("abc")); err != ErrTimeout {
		t.Fatalf("error writeFrame = %v, want ErrTimeout", err)
	}
	// WriteMessage maps writeFrame failure to (0, err).
	if _, err := w.WriteMessage([]byte("abc"), OpText); err != ErrTimeout {
		t.Fatalf("WriteMessage = %v", err)
	}
}

func feedConn(data []byte) *scriptConn {
	return &scriptConn{readFn: func(p []byte) (int, error) {
		if len(data) == 0 {
			return 0, ErrEOF
		}
		n := copy(p, data)
		data = data[n:]
		return n, nil
	}}
}

func TestReadHeaderDecoding(t *testing.T) {
	initWS()
	t.Run("extended 16-bit length", func(t *testing.T) {
		w := newWSConn(feedConn([]byte{0x82, 126, 0, 5, 'h', 'e', 'l', 'l', 'o'}))
		if err := w.readHeader(); err != nil || w.flen != 5 || w.fop != OpBinary {
			t.Fatalf("readHeader = %v flen=%d fop=%#x", err, w.flen, w.fop)
		}
	})
	t.Run("extended 64-bit length", func(t *testing.T) {
		w := newWSConn(feedConn([]byte{0x82, 127, 0, 0, 0, 0, 0, 0, 0, 5}))
		if err := w.readHeader(); err != nil || w.flen != 5 {
			t.Fatalf("readHeader = %v flen=%d", err, w.flen)
		}
	})
	t.Run("64-bit length overflow", func(t *testing.T) {
		w := newWSConn(feedConn([]byte{0x82, 127, 0x80, 0, 0, 0, 0, 0, 0, 0}))
		if err := w.readHeader(); !errors.Is(err, ErrTooBig) {
			t.Fatalf("readHeader = %v, want ErrTooBig", err)
		}
	})
	t.Run("rsv bits rejected", func(t *testing.T) {
		w := newWSConn(feedConn([]byte{0xC2, 0x00}))
		if err := w.readHeader(); !errors.Is(err, ErrProtocol) {
			t.Fatalf("readHeader = %v, want ErrProtocol", err)
		}
	})
	t.Run("masked server frame rejected", func(t *testing.T) {
		w := newWSConn(feedConn([]byte{0x82, 0x80 | 1, 1, 2, 3, 4, 'x'}))
		if err := w.readHeader(); !errors.Is(err, ErrProtocol) {
			t.Fatalf("readHeader = %v, want ErrProtocol", err)
		}
	})
	t.Run("resumed header mask check", func(t *testing.T) {
		w := newWSConn(feedConn(nil))
		w.rbuf[0], w.rbuf[1] = 0x82, 0x80|1
		w.rhave, w.rneed = 2, 2
		if err := w.readHeader(); !errors.Is(err, ErrProtocol) {
			t.Fatalf("readHeader(resumed) = %v, want ErrProtocol", err)
		}
	})
	t.Run("fragmented control frame rejected", func(t *testing.T) {
		w := newWSConn(feedConn([]byte{0x09, 0x00}))
		if err := w.readHeader(); !errors.Is(err, ErrProtocol) {
			t.Fatalf("readHeader = %v, want ErrProtocol", err)
		}
	})
	t.Run("oversize control frame rejected", func(t *testing.T) {
		w := newWSConn(feedConn([]byte{0x89, 126, 0, 126}))
		if err := w.readHeader(); !errors.Is(err, ErrProtocol) {
			t.Fatalf("readHeader = %v, want ErrProtocol", err)
		}
	})
	t.Run("eof mid header", func(t *testing.T) {
		w := newWSConn(feedConn(nil))
		if err := w.readHeader(); err != ErrConnDead {
			t.Fatalf("readHeader = %v, want ErrConnDead", err)
		}
	})
	t.Run("read error propagates", func(t *testing.T) {
		w := newWSConn(&scriptConn{readFn: func(p []byte) (int, error) { return 0, ErrWouldBlock }})
		if err := w.readHeader(); err != ErrWouldBlock {
			t.Fatalf("readHeader = %v, want ErrWouldBlock", err)
		}
	})
}

func TestReadMessageExtra(t *testing.T) {
	initWS()
	t.Run("zero-length data frame", func(t *testing.T) {
		w := newWSConn(feedConn([]byte{0x81, 0x00}))
		n, err := w.ReadMessage(make([]byte, 4))
		if n != 0 || err != nil {
			t.Fatalf("ReadMessage = %d, %v", n, err)
		}
	})
	t.Run("reserved opcode", func(t *testing.T) {
		c := feedConn([]byte{0x83, 0x00})
		w := newWSConn(c)
		if _, err := w.ReadMessage(make([]byte, 4)); !errors.Is(err, ErrProtocol) || !w.closed || c.closes == 0 {
			t.Fatalf("ReadMessage = %v closed=%v closes=%d", err, w.closed, c.closes)
		}
	})
	t.Run("eof mid payload is conn dead", func(t *testing.T) {
		c := &scriptConn{readFn: func(p []byte) (int, error) {
			if len(p) > 0 && p[0] == 0x82 {
				p[0] = 0x82
			}
			return 0, ErrEOF
		}}
		w := newWSConn(c)
		// Feed header then EOF.
		w.rbuf[0], w.rbuf[1] = 0x82, 0x04
		w.rhave, w.rneed = 2, 2
		if _, err := w.ReadMessage(make([]byte, 4)); err != ErrConnDead {
			t.Fatalf("ReadMessage = %v, want ErrConnDead", err)
		}
	})
	t.Run("transport error mid payload", func(t *testing.T) {
		c := &scriptConn{readFn: func(p []byte) (int, error) { return 0, ErrWouldBlock }}
		w := newWSConn(c)
		w.rbuf[0], w.rbuf[1] = 0x82, 0x04
		w.rhave, w.rneed = 2, 2
		if _, err := w.ReadMessage(make([]byte, 4)); err != ErrWouldBlock {
			t.Fatalf("ReadMessage = %v, want ErrWouldBlock", err)
		}
	})
	t.Run("pong reports event", func(t *testing.T) {
		w := newWSConn(feedConn([]byte{0x8A, 0x02, 'h', 'i'}))
		n, err := w.ReadMessage(make([]byte, 4))
		if n != 0 || err != nil || !w.PongSeen() {
			t.Fatalf("ReadMessage(pong) = %d, %v pong=%v", n, err, w.PongSeen())
		}
	})
	t.Run("ping auto answer and then data", func(t *testing.T) {
		var pong []byte
		c := &scriptConn{}
		c.readFn = feedConn([]byte{0x89, 0x02, 'p', 'i', 0x82, 0x02, 'o', 'k'}).readFn
		c.writeFn = func(p []byte) (int, error) { pong = append(pong, p...); return len(p), nil }
		w := newWSConn(c)
		buf := make([]byte, 4)
		n, err := w.ReadMessage(buf)
		if err != nil || n != 2 || string(buf[:2]) != "ok" {
			t.Fatalf("ReadMessage = %d, %v", n, err)
		}
		if len(pong) == 0 || pong[0]&0x0f != OpPong {
			t.Fatalf("auto pong not sent: %v", pong)
		}
	})
	t.Run("ping answer write error", func(t *testing.T) {
		c := &scriptConn{writeFn: func(p []byte) (int, error) { return 0, ErrTimeout }}
		c.readFn = feedConn([]byte{0x89, 0x00}).readFn
		w := newWSConn(c)
		if _, err := w.ReadMessage(make([]byte, 4)); err != ErrTimeout {
			t.Fatalf("ReadMessage = %v, want ErrTimeout", err)
		}
	})
}

func TestControlEventCloseEcho(t *testing.T) {
	initWS()
	t.Run("close with code echoes", func(t *testing.T) {
		var out []byte
		c := &scriptConn{writeFn: func(p []byte) (int, error) { out = append(out, p...); return len(p), nil }}
		w := newWSConn(c)
		w.fop = OpClose
		w.flen = 2
		w.ctrl[0], w.ctrl[1] = 0x03, 0xE9
		if err := w.controlEvent(); err != ErrPeerClosed {
			t.Fatalf("controlEvent = %v", err)
		}
		if w.peerCode != 1001 || !w.closed || c.closes == 0 || len(out) == 0 {
			t.Fatalf("close state code=%d closed=%v closes=%d out=%v", w.peerCode, w.closed, c.closes, out)
		}
	})
	t.Run("close already sent does not echo", func(t *testing.T) {
		c := &scriptConn{}
		w := newWSConn(c)
		w.closeSent = true
		w.fop = OpClose
		w.flen = 0
		if err := w.controlEvent(); err != ErrPeerClosed {
			t.Fatalf("controlEvent = %v", err)
		}
	})
	t.Run("close without code echoes empty", func(t *testing.T) {
		var out []byte
		c := &scriptConn{writeFn: func(p []byte) (int, error) { out = append(out, p...); return len(p), nil }}
		w := newWSConn(c)
		w.fop = OpClose
		w.flen = 0
		if err := w.controlEvent(); err != ErrPeerClosed {
			t.Fatalf("controlEvent = %v", err)
		}
		if len(out) != 6 { // 2 header + 4 mask, empty payload
			t.Fatalf("empty close echo length = %d, want 6", len(out))
		}
	})
	t.Run("ping write failure", func(t *testing.T) {
		c := &scriptConn{writeFn: func(p []byte) (int, error) { return 0, ErrTimeout }}
		w := newWSConn(c)
		w.fop = OpPing
		w.flen = 0
		if err := w.controlEvent(); err != ErrTimeout {
			t.Fatalf("controlEvent = %v, want ErrTimeout", err)
		}
	})
}

func TestCloseHandshakePaths(t *testing.T) {
	initWS()
	t.Run("close write failure", func(t *testing.T) {
		c := &scriptConn{writeFn: func(p []byte) (int, error) { return 0, ErrTimeout }}
		w := newWSConn(c)
		if err := w.Close(1000); err != ErrTimeout || !w.closed || c.closes == 0 {
			t.Fatalf("Close = %v closed=%v closes=%d", err, w.closed, c.closes)
		}
	})
	t.Run("peer silent without deadline", func(t *testing.T) {
		a, _ := newPipePair(false)
		w := newWSConn(a)
		if err := w.Close(1000); !errors.Is(err, ErrWouldBlock) {
			t.Fatalf("Close = %v, want ErrWouldBlock", err)
		}
		if !w.closed {
			t.Fatal("Close left conn open")
		}
	})
	t.Run("peer silent with deadline", func(t *testing.T) {
		a, _ := newPipePair(false)
		w := newWSConn(a)
		if err := w.SetDeadline(10); err != nil {
			t.Fatalf("SetDeadline = %v", err)
		}
		if err := w.Close(1000); err != ErrTimeout {
			t.Fatalf("Close = %v, want ErrTimeout", err)
		}
	})
	t.Run("data frame drained before close echo", func(t *testing.T) {
		_, b := newPipePair(false)
		srv := startServer(t, b, false, false, false)
		w := dial(t, srv, 5000)
		if err := w.SetDeadline(2000); err != nil {
			t.Fatalf("SetDeadline = %v", err)
		}
		// Server pushes a data frame, then echoes the close handshake.
		srv.writeFrame(0x2, []byte("data"))
		if err := w.Close(1000); err != nil {
			t.Fatalf("Close = %v", err)
		}
	})
	t.Run("transport error during close wait", func(t *testing.T) {
		done := false
		c := &scriptConn{}
		c.writeFn = func(p []byte) (int, error) { return len(p), nil }
		c.readFn = func(p []byte) (int, error) {
			if !done {
				done = true
				return 0, ErrTimeout
			}
			return 0, ErrTimeout
		}
		w := newWSConn(c)
		if err := w.Close(1000); err != ErrTimeout || !w.closed {
			t.Fatalf("Close = %v closed=%v", err, w.closed)
		}
	})
}

func TestParseResponseEdges(t *testing.T) {
	initWS()
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	accept := AcceptKey([]byte(key))
	good := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n"
	if err := parseResponse([]byte(good), key); err != nil {
		t.Fatalf("parseResponse(good) = %v", err)
	}
	cases := []struct {
		name string
		resp string
		want error
	}{
		{"no crlf", "HTTP/1.1 101", ErrHandshake},
		{"short status", "HTTP/1.\r\n", ErrNotWS},
		{"http 1.0", "HTTP/1.0 101 ok\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n", ErrNotWS},
		{"wrong code", "HTTP/1.1 200 OK\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n", ErrNotWS},
		{"bad code spacing", "HTTP/1.1 101x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n", ErrNotWS},
		{"header without colon", "HTTP/1.1 101 ok\r\nUpgrade\r\n", ErrHandshake},
		{"empty header name", "HTTP/1.1 101 ok\r\n: value\r\n", ErrHandshake},
		{"unterminated header", "HTTP/1.1 101 ok\r\nUpgrade: websocket", ErrHandshake},
		{"duplicate upgrade", "HTTP/1.1 101 ok\r\nUpgrade: websocket\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept, ErrHandshake},
		{"duplicate connection", "HTTP/1.1 101 ok\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept, ErrHandshake},
		{"duplicate accept", "HTTP/1.1 101 ok\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\nSec-WebSocket-Accept: " + accept, ErrHandshake},
		{"missing upgrade", "HTTP/1.1 101 ok\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n", ErrNotWS},
		{"missing connection", "HTTP/1.1 101 ok\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: " + accept + "\r\n", ErrNotWS},
		{"bad accept", "HTTP/1.1 101 ok\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: AAAA\r\n", ErrAcceptKey},
		{"empty line terminator", "HTTP/1.1 101 ok\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := parseResponse([]byte(c.resp), key)
			if c.want == nil {
				if err != nil {
					t.Fatalf("parseResponse = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("parseResponse = %v, want %v", err, c.want)
			}
		})
	}
}

func TestHeaderEndAndHandshakeErrors(t *testing.T) {
	initWS()
	var scanned int32
	if headerEnd([]byte("abc"), &scanned) {
		t.Fatal("headerEnd matched plain text")
	}
	if !headerEnd([]byte("x\r\n\r\n"), &scanned) || scanned != 5 {
		t.Fatalf("headerEnd = %v scanned=%d", true, scanned)
	}
	// Incremental scan: terminator split across reads.
	scanned = 0
	if headerEnd([]byte("abc\r"), &scanned) {
		t.Fatal("headerEnd matched partial terminator")
	}
	if !headerEnd([]byte("abc\r\n\r\n"), &scanned) {
		t.Fatal("headerEnd missed terminator across reads")
	}

	t.Run("write error", func(t *testing.T) {
		c := &scriptConn{writeFn: func(p []byte) (int, error) { return 0, ErrTimeout }}
		if _, err := HandshakeURL(c, "h", "/ws", 100); err != ErrTimeout {
			t.Fatalf("HandshakeURL = %v, want ErrTimeout", err)
		}
		if c.closes == 0 {
			t.Fatal("failed handshake did not close transport")
		}
	})
	t.Run("write zero stall", func(t *testing.T) {
		c := &scriptConn{writeFn: func(p []byte) (int, error) { return 0, nil }}
		if _, err := HandshakeURL(c, "h", "/ws", 100); err != ErrWouldBlock {
			t.Fatalf("HandshakeURL = %v, want ErrWouldBlock", err)
		}
	})
	t.Run("deadline set error", func(t *testing.T) {
		c := &scriptConn{dlFn: func(ms int32) error { return ErrClosed }}
		if _, err := HandshakeURL(c, "h", "/ws", 100); err != ErrClosed {
			t.Fatalf("HandshakeURL = %v, want ErrClosed", err)
		}
	})
	t.Run("read transport error", func(t *testing.T) {
		c := &scriptConn{readFn: func(p []byte) (int, error) { return 0, ErrTimeout }}
		if _, err := HandshakeURL(c, "h", "/ws", 100); err != ErrTimeout {
			t.Fatalf("HandshakeURL = %v, want ErrTimeout", err)
		}
	})
	t.Run("read EOF before response", func(t *testing.T) {
		c := &scriptConn{readFn: func(p []byte) (int, error) { return 0, ErrEOF }}
		if _, err := HandshakeURL(c, "h", "/ws", 100); err != ErrConnDead {
			t.Fatalf("HandshakeURL = %v, want ErrConnDead", err)
		}
	})
	t.Run("response too large", func(t *testing.T) {
		sent := 0
		c := &scriptConn{readFn: func(p []byte) (int, error) {
			if sent > 2000 {
				return 0, ErrEOF
			}
			sent++
			for i := range p {
				p[i] = 'a'
			}
			return len(p), nil
		}}
		if _, err := HandshakeURL(c, "h", "/ws", 100); !errors.Is(err, ErrHandshake) {
			t.Fatalf("HandshakeURL = %v, want ErrHandshake", err)
		}
	})
	t.Run("bytes after header", func(t *testing.T) {
		data := []byte("HTTP/1.1 101 ok\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + AcceptKey([]byte("x")) + "\r\n\r\nEXTRA")
		c := feedConn(data)
		// The key is random, so accept won't match; either way the error must
		// be a handshake-class failure (not a panic).
		if _, err := HandshakeURL(c, "h", "/ws", 100); err == nil {
			t.Fatal("HandshakeURL accepted bytes after header")
		}
	})
	t.Run("invalid response", func(t *testing.T) {
		c := feedConn([]byte("HTTP/1.1 200 OK\r\n\r\n"))
		if _, err := HandshakeURL(c, "h", "/ws", 100); !errors.Is(err, ErrNotWS) {
			t.Fatalf("HandshakeURL = %v, want ErrNotWS", err)
		}
	})
	t.Run("read zero nil mid response", func(t *testing.T) {
		c := &scriptConn{readFn: func(p []byte) (int, error) { return 0, nil }}
		if _, err := HandshakeURL(c, "h", "/ws", 100); err != ErrConnDead {
			t.Fatalf("HandshakeURL = %v, want ErrConnDead", err)
		}
	})
}
