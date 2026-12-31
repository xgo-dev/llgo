package ota

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func mustParseURL(t *testing.T, raw string) *parsedURL {
	t.Helper()
	u, err := parseURL(raw)
	if err != nil {
		t.Fatalf("parseURL(%q): %v", raw, err)
	}
	return u
}

func TestParseURL(t *testing.T) {
	cases := []struct {
		raw        string
		scheme     string
		host       string
		port       int
		target     string
		hostHeader string
	}{
		{"http://example.com", "http", "example.com", 80, "/", "example.com"},
		{"http://example.com/", "http", "example.com", 80, "/", "example.com"},
		{"http://example.com:8080/a/b?c=d#frag", "http", "example.com", 8080, "/a/b?c=d", "example.com:8080"},
		{"HTTPS://Example.COM:443/path", "https", "Example.COM", 443, "/path", "Example.COM"},
		{"https://example.com?x=1", "https", "example.com", 443, "/?x=1", "example.com"},
		{"https://example.com#frag", "https", "example.com", 443, "/", "example.com"},
		{"http://192.168.1.5:8000/app.bin", "http", "192.168.1.5", 8000, "/app.bin", "192.168.1.5:8000"},
		{"https://example.com:8443/x", "https", "example.com", 8443, "/x", "example.com:8443"},
	}
	for _, tc := range cases {
		u, err := parseURL(tc.raw)
		if err != nil {
			t.Fatalf("parseURL(%q): %v", tc.raw, err)
		}
		if u.scheme != tc.scheme || u.host != tc.host || u.port != tc.port || u.target != tc.target {
			t.Errorf("parseURL(%q) = %+v", tc.raw, u)
		}
		if got := u.hostHeader(); got != tc.hostHeader {
			t.Errorf("hostHeader(%q) = %q, want %q", tc.raw, got, tc.hostHeader)
		}
	}
	if got := mustParseURL(t, "http://example.com:8080/x").hostPort(); got != "example.com:8080" {
		t.Fatalf("hostPort = %q", got)
	}

	bad := []string{
		"",
		"example.com/x",
		"://example.com",
		"ftp://example.com/x",
		"http:///x",
		"http://user@example.com/x",
		"http://example.com:0/x",
		"http://example.com:65536/x",
		"http://example.com:abc/x",
		"http://example.com:/x",
		"http://example.com:80:90/x",
		"http://:80/x",
		"http://exa mple.com/x",
		"http://example.com/a b",
		"http://example.com/a\nb",
		"http://" + string(bytes.Repeat([]byte{'a'}, 256)) + "/x",
	}
	for _, raw := range bad {
		if _, err := parseURL(raw); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("parseURL(%q) err = %v, want ErrInvalidURL", raw, err)
		}
	}
}

func TestResolveRedirect(t *testing.T) {
	base := mustParseURL(t, "http://example.com:8080/dir/file.bin?old=1")
	cases := []struct {
		loc  string
		want string
	}{
		{"https://other.com/x", "https://other.com/x"},
		{"/abs/path", "http://example.com:8080/abs/path"},
		{"next.bin", "http://example.com:8080/dir/next.bin"},
		{"?new=2", "http://example.com:8080/dir/file.bin?new=2"},
		{"#frag", "http://example.com:8080/dir/file.bin?old=1"},
	}
	for _, tc := range cases {
		u, err := resolveRedirect(base, tc.loc)
		if err != nil {
			t.Fatalf("resolveRedirect(%q): %v", tc.loc, err)
		}
		want := mustParseURL(t, tc.want)
		if *u != *want {
			t.Errorf("resolveRedirect(%q) = %+v, want %+v", tc.loc, u, want)
		}
	}
	// Base URL without a path directory.
	nopath := mustParseURL(t, "http://example.com")
	if u, err := resolveRedirect(nopath, "x.bin"); err != nil || u.target != "/x.bin" {
		t.Fatalf("resolveRedirect from root = %+v, %v", u, err)
	}
	// Fragment stripping on a target with no fragment is a no-op.
	noFrag := mustParseURL(t, "http://example.com/a.bin")
	if u, err := resolveRedirect(noFrag, "#x"); err != nil || u.target != "/a.bin" {
		t.Fatalf("resolveRedirect fragment = %+v, %v", u, err)
	}
	// Query stripping where the base target has a query and no fragment.
	if u, err := resolveRedirect(base, "rel"); err != nil || u.target != "/dir/rel" {
		t.Fatalf("resolveRedirect rel with query = %+v, %v", u, err)
	}
	if _, err := resolveRedirect(base, ""); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("empty location err = %v", err)
	}
	if _, err := resolveRedirect(base, "ftp://x/y"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("bad scheme location err = %v", err)
	}
	if _, err := resolveRedirect(nopath, "   "); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("space location err = %v", err)
	}
}

func TestStatusErrorAndHelpers(t *testing.T) {
	e := &statusError{status: 404}
	if got := e.Error(); got != "esp/ota: HTTP status 404" {
		t.Fatalf("Error() = %q", got)
	}
	if !errors.Is(e, ErrHTTPStatus) {
		t.Fatal("statusError does not unwrap to ErrHTTPStatus")
	}
	if itoa(0) != "0" || itoa(-12) != "-12" || itoa(345) != "345" {
		t.Fatalf("itoa = %q, %q, %q", itoa(0), itoa(-12), itoa(345))
	}
	if joinHostPort("h", 81) != "h:81" {
		t.Fatal("joinHostPort")
	}
	if !hasPrefixFold("HTTP/1.1", "http/") || hasPrefixFold("HTP", "http/") {
		t.Fatal("hasPrefixFold")
	}
	if lowerByte('A') != 'a' || lowerByte('z') != 'z' {
		t.Fatal("lowerByte")
	}
	if !asciiEqualFold("Content-Length", "content-length") || asciiEqualFold("a", "b") || asciiEqualFold("a", "ab") {
		t.Fatal("asciiEqualFold")
	}
	if trimOWS(" \t x \t ") != "x" || trimOWS(" ") != "" || trimOWS("abc") != "abc" {
		t.Fatal("trimOWS")
	}
	if indexByte("abc", 'b') != 1 || indexByteFrom("abc", 'z', 0) != -1 || indexByteFrom("aaa", 'a', 1) != 1 {
		t.Fatal("indexByte")
	}
	if indexSubstr("abcabc", "ca") != 2 || indexSubstr("abc", "") != 0 || indexSubstr("abc", "z") != -1 {
		t.Fatal("indexSubstr")
	}
	if !containsTokenFold("gzip, chunked", "chunked") || !containsTokenFold("chunked", "chunked") ||
		containsTokenFold("chunkedx", "chunked") || containsTokenFold("", "chunked") {
		t.Fatal("containsTokenFold")
	}
	if n, ok := parseDecimal("80", 1, 65535); !ok || n != 80 {
		t.Fatalf("parseDecimal = %d, %v", n, ok)
	}
	for _, s := range []string{"", "0", "65536", "abc", "-1"} {
		if _, ok := parseDecimal(s, 1, 65535); ok {
			t.Errorf("parseDecimal(%q) succeeded", s)
		}
	}
	if n, ok := parseDecimal64("123456"); !ok || n != 123456 {
		t.Fatalf("parseDecimal64 = %d, %v", n, ok)
	}
	for _, s := range []string{"", "12x", "99999999999999999999"} {
		if _, ok := parseDecimal64(s); ok {
			t.Errorf("parseDecimal64(%q) succeeded", s)
		}
	}
	if n, ok := parseHex64("1aF"); !ok || n != 0x1AF {
		t.Fatalf("parseHex64 = %d, %v", n, ok)
	}
	for _, s := range []string{"", "xyz", "1234567890abcdef12345"} {
		if _, ok := parseHex64(s); ok {
			t.Errorf("parseHex64(%q) succeeded", s)
		}
	}
}

func TestDeadlineConn(t *testing.T) {
	fc := &fakeConn{}
	d := &deadlineConn{c: fc, ms: 500}
	if _, err := d.Write([]byte("hi")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if len(fc.writeBuf) != 2 {
		t.Fatal("write not forwarded")
	}
	// Read needs data; point the fake at some bytes.
	fc.data = []byte("ab")
	n, err := d.Read(make([]byte, 2))
	if err != nil || n != 2 {
		t.Fatalf("Read = %d, %v", n, err)
	}
	if len(fc.deadlines) != 2 || fc.deadlines[0] != 500 || fc.deadlines[1] != 500 {
		t.Fatalf("deadlines = %v", fc.deadlines)
	}
	if err := d.Close(); err != nil || !fc.closed {
		t.Fatalf("Close = %v, closed=%v", err, fc.closed)
	}
	if err := d.SetDeadline(42); err != nil {
		t.Fatalf("SetDeadline: %v", err)
	}
	// ms <= 0 skips the deadline call.
	zero := &deadlineConn{c: fc, ms: 0}
	before := len(fc.deadlines)
	if _, err := zero.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	fc.data = append(fc.data, 'c')
	if _, err := zero.Read(make([]byte, 4)); err != nil {
		t.Fatal(err)
	}
	if len(fc.deadlines) != before {
		t.Fatal("zero-ms deadlineConn set a deadline")
	}
	// Deadline errors propagate from Read and Write.
	boom := errors.New("deadline boom")
	fail := &deadlineConn{c: &fakeConn{deadlineErr: boom}, ms: 100}
	if _, err := fail.Write([]byte("x")); !errors.Is(err, boom) {
		t.Fatalf("Write deadline err = %v", err)
	}
	if _, err := fail.Read(make([]byte, 1)); !errors.Is(err, boom) {
		t.Fatalf("Read deadline err = %v", err)
	}
}

func TestBufReader(t *testing.T) {
	// Basic read through the buffer, including a short destination.
	br := newBufReader(&fakeConn{data: []byte("hello world")})
	buf := make([]byte, 5)
	if n, err := br.Read(buf); err != nil || string(buf[:n]) != "hello" {
		t.Fatalf("Read = %q, %v", buf[:n], err)
	}
	if n, err := br.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) = %d, %v", n, err)
	}
	rest := make([]byte, 20)
	var got []byte
	for {
		n, err := br.Read(rest)
		got = append(got, rest[:n]...)
		if err != nil {
			if !isErr(err, esperr.ErrEOF) {
				t.Fatalf("unexpected err %v", err)
			}
			break
		}
	}
	if string(got) != " world" {
		t.Fatalf("rest = %q", got)
	}
	if _, err := br.Read(rest); !isErr(err, esperr.ErrEOF) {
		t.Fatalf("pending EOF = %v", err)
	}

	// Error returned alongside the final bytes is remembered and returned
	// after the bytes are consumed.
	boom := errors.New("boom")
	fc := &fakeConn{data: []byte("ab"), readErr: boom, errWithLast: true}
	br2 := newBufReader(fc)
	if n, err := br2.Read(make([]byte, 1)); n != 1 || err != nil {
		t.Fatalf("first Read = %d, %v", n, err)
	}
	if n, err := br2.Read(make([]byte, 1)); n != 1 || err != nil {
		t.Fatalf("second Read = %d, %v", n, err)
	}
	if _, err := br2.Read(make([]byte, 1)); !errors.Is(err, boom) {
		t.Fatalf("pending error = %v", err)
	}

	// (0, nil) from the connection is treated as EOF to avoid spinning.
	br3 := newBufReader(zeroConn{})
	if _, err := br3.Read(make([]byte, 1)); !isErr(err, esperr.ErrEOF) {
		t.Fatalf("zeroConn err = %v", err)
	}

	// readLine variants.
	br4 := newBufReader(&fakeConn{data: []byte("line1\r\nline2\nline3")})
	if s, err := br4.readLine(10); err != nil || s != "line1" {
		t.Fatalf("readLine 1 = %q, %v", s, err)
	}
	if s, err := br4.readLine(10); err != nil || s != "line2" {
		t.Fatalf("readLine 2 = %q, %v", s, err)
	}
	// EOF in the middle of a line is a protocol error.
	if _, err := br4.readLine(10); !errors.Is(err, ErrHTTPProtocol) {
		t.Fatalf("partial line err = %v", err)
	}
	// Clean EOF at a line boundary.
	br5 := newBufReader(&fakeConn{})
	if _, err := br5.readLine(10); !isErr(err, esperr.ErrEOF) {
		t.Fatalf("empty readLine err = %v", err)
	}
	// Overlong line.
	br6 := newBufReader(&fakeConn{data: []byte("abcdefghij")})
	if _, err := br6.readLine(4); !errors.Is(err, ErrHTTPProtocol) {
		t.Fatalf("long line err = %v", err)
	}
	// Non-EOF read error propagates.
	br7 := newBufReader(&fakeConn{readErr: boom})
	if _, err := br7.readLine(10); !errors.Is(err, boom) {
		t.Fatalf("readLine error = %v", err)
	}
	// A line ending at exactly the max.
	br8 := newBufReader(&fakeConn{data: []byte("abcd\n")})
	if s, err := br8.readLine(4); err != nil || s != "abcd" {
		t.Fatalf("max line = %q, %v", s, err)
	}
}

type zeroConn struct{}

func (zeroConn) Read(p []byte) (int, error)  { return 0, nil }
func (zeroConn) Write(p []byte) (int, error) { return len(p), nil }
func (zeroConn) Close() error                { return nil }
func (zeroConn) SetDeadline(ms int32) error  { return nil }

func TestWriteAll(t *testing.T) {
	fc := &fakeConn{writeChunk: 3}
	if err := writeAll(&deadlineConn{c: fc}, []byte("abcdefgh")); err != nil {
		t.Fatalf("writeAll: %v", err)
	}
	if string(fc.writeBuf) != "abcdefgh" {
		t.Fatalf("written = %q", fc.writeBuf)
	}
	if err := writeAll(&deadlineConn{c: &fakeConn{}}, nil); err != nil {
		t.Fatalf("empty writeAll = %v", err)
	}
	boom := errors.New("write boom")
	if err := writeAll(&deadlineConn{c: &fakeConn{writeErr: boom}}, []byte("x")); !errors.Is(err, boom) {
		t.Fatalf("write error = %v", err)
	}
	if err := writeAll(&deadlineConn{c: &fakeConn{writeZero: true}}, []byte("x")); !errors.Is(err, ErrShortRead) {
		t.Fatalf("zero write err = %v", err)
	}
}

func TestHTTPResponseParsing(t *testing.T) {
	good := []struct {
		name     string
		raw      string
		status   int
		cl       int64
		chunked  bool
		location string
	}{
		{"basic", "HTTP/1.1 200 OK\r\nContent-Length: 42\r\n\r\n", 200, 42, false, ""},
		{"case insensitive headers", "HTTP/1.1 200 OK\r\ncontent-length: 7\r\n\r\n", 200, 7, false, ""},
		{"no reason phrase", "HTTP/1.1 204\r\n\r\n", 204, -1, false, ""},
		{"extra spaces and lowercase protocol", "hTtP/1.0  201 Created\r\n\r\n", 201, -1, false, ""},
		{"chunked", "HTTP/1.1 200 OK\r\nTransfer-Encoding: gzip, CHUNKED\r\n\r\n", 200, -1, true, ""},
		{"chunked overrides content-length", "HTTP/1.1 200 OK\r\nContent-Length: 5\r\nTransfer-Encoding: chunked\r\n\r\n", 200, -1, true, ""},
		{"location", "HTTP/1.1 302 Found\r\nLocation: /next\r\n\r\n", 302, -1, false, "/next"},
		{"ignored headers", "HTTP/1.1 200 OK\r\nServer: x\r\nX-Empty:\r\nContent-Length: 0\r\n\r\n", 200, 0, false, ""},
		{"repeated identical content-length", "HTTP/1.1 200 OK\r\nContent-Length: 7\r\nContent-Length: 7\r\n\r\n", 200, 7, false, ""},
	}
	for _, tc := range good {
		br := newBufReader(&fakeConn{data: []byte(tc.raw)})
		resp, err := readHTTPResponse(br)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if resp.status != tc.status || resp.contentLength != tc.cl || resp.chunked != tc.chunked || resp.location != tc.location {
			t.Errorf("%s: resp = %+v", tc.name, resp)
		}
	}

	bad := []string{
		"",
		"garbage\r\n",
		"HTTP/1.1\r\n",
		"HTTP/1.1 2\r\n",
		"HTTP/1.1 20x OK\r\n",
		"HTTP/1.1 200x\r\n",
		"HTTP/1.1 200 OK\r\nContent-Length: abc\r\n\r\n",
		"HTTP/1.1 200 OK\r\nContent-Length:\r\n\r\n",
		"HTTP/1.1 200 OK\r\nNoColon\r\n",
		"HTTP/1.1 200 OK\r\n: empty\r\n",
		"HTTP/1.1 200 OK\r\nContent-Length: 1",
		"HTTP/1.1 200 OK\r\n",
		"HTTP/1.1 200 OK\r\nContent-Length: 5\r\nContent-Length: 6\r\n\r\n",
		"HTTP/1.1 200 OK\r\nContent-Length: 5\r\nContent-Length: abc\r\n\r\n",
	}
	for _, raw := range bad {
		br := newBufReader(&fakeConn{data: []byte(raw)})
		if _, err := readHTTPResponse(br); !errors.Is(err, ErrHTTPProtocol) {
			t.Errorf("readHTTPResponse(%q) err = %v, want ErrHTTPProtocol", raw, err)
		}
	}
	// Too many headers.
	var many bytes.Buffer
	many.WriteString("HTTP/1.1 200 OK\r\n")
	for i := 0; i < maxHeaderLines+1; i++ {
		many.WriteString("X: y\r\n")
	}
	many.WriteString("\r\n")
	br := newBufReader(&fakeConn{data: many.Bytes()})
	if _, err := readHTTPResponse(br); !errors.Is(err, ErrHTTPProtocol) {
		t.Fatalf("too many headers err = %v", err)
	}
	// Overlong status line.
	br = newBufReader(&fakeConn{data: []byte("HTTP/1.1 " + string(bytes.Repeat([]byte{'2'}, maxHeaderLine)) + "\r\n")})
	if _, err := readHTTPResponse(br); !errors.Is(err, ErrHTTPProtocol) {
		t.Fatalf("long status line err = %v", err)
	}
	// Read errors other than EOF propagate.
	boom := errors.New("read boom")
	br = newBufReader(&fakeConn{readErr: boom})
	if _, err := readHTTPResponse(br); !errors.Is(err, boom) {
		t.Fatalf("status line read error = %v", err)
	}
	br = newBufReader(&fakeConn{data: []byte("HTTP/1.1 200 OK\r\nX: y\r\n"), readErr: boom})
	if _, err := readHTTPResponse(br); !errors.Is(err, boom) {
		t.Fatalf("header read error = %v", err)
	}
}

func TestLengthReader(t *testing.T) {
	lr := &lengthReader{r: newSliceReader([]byte("abcdef")), remaining: 4}
	if n, err := lr.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) = %d, %v", n, err)
	}
	buf := make([]byte, 10)
	n, err := lr.Read(buf)
	if n != 4 || err != nil || string(buf[:n]) != "abcd" {
		t.Fatalf("Read = %q, %v", buf[:n], err)
	}
	if n, err := lr.Read(buf); n != 0 || !isErr(err, esperr.ErrEOF) {
		t.Fatalf("done Read = %d, %v", n, err)
	}
	// Short body: the first Read returns the available bytes, the next
	// reports the short read.
	lr = &lengthReader{r: newSliceReader([]byte("ab")), remaining: 4}
	if n, err := lr.Read(buf); n != 2 || err != nil {
		t.Fatalf("short Read = %d, %v", n, err)
	}
	if n, err := lr.Read(buf); n != 0 || !errors.Is(err, ErrShortRead) {
		t.Fatalf("short Read 2 = %d, %v", n, err)
	}
	// Zero-progress body.
	lr = &lengthReader{r: zeroReader{}, remaining: 4}
	if n, err := lr.Read(buf); n != 0 || !errors.Is(err, ErrShortRead) {
		t.Fatalf("zero Read = %d, %v", n, err)
	}
	// Data plus EOF in one call.
	lr = &lengthReader{r: &dataErrReader{data: []byte("ab"), err: esperr.ErrEOF, sameCall: true}, remaining: 4}
	if n, err := lr.Read(buf); n != 2 || !errors.Is(err, ErrShortRead) {
		t.Fatalf("data+EOF Read = %d, %v", n, err)
	}
	// Non-EOF error.
	boom := errors.New("boom")
	lr = &lengthReader{r: &dataErrReader{err: boom}, remaining: 4}
	if n, err := lr.Read(buf); n != 0 || !errors.Is(err, boom) {
		t.Fatalf("error Read = %d, %v", n, err)
	}
	// Clip to a smaller buffer than the remaining count and complete exactly.
	lr = &lengthReader{r: newSliceReader([]byte("abcdef")), remaining: 6}
	if n, err := lr.Read(buf[:3]); n != 3 || err != nil {
		t.Fatalf("clip Read = %d, %v", n, err)
	}
	if n, err := lr.Read(buf); n != 3 || err != nil {
		t.Fatalf("second Read = %d, %v", n, err)
	}
}

type dataErrReader struct {
	data     []byte
	pos      int
	err      error
	sameCall bool
}

func (r *dataErrReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		if r.sameCall && r.pos == len(r.data) {
			return n, r.err
		}
		return n, nil
	}
	return 0, r.err
}

func TestChunkedReader(t *testing.T) {
	// Basic multi-chunk body with extensions, upper-case hex, trailers.
	raw := "4;ext=1\r\nWiki\r\n5\r\npedia\r\n3\r\n in\r\n0\r\nTrailer: x\r\nX-Other: y\r\n\r\n"
	ch := &chunkedReader{br: newBufReader(&fakeConn{data: []byte(raw)})}
	buf := make([]byte, 3)
	var got []byte
	for {
		n, err := ch.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			if !isErr(err, esperr.ErrEOF) {
				t.Fatalf("chunked read err %v", err)
			}
			break
		}
	}
	if string(got) != "Wikipedia in" {
		t.Fatalf("chunked body = %q", got)
	}
	if n, err := ch.Read(buf); n != 0 || !isErr(err, esperr.ErrEOF) {
		t.Fatalf("done Read = %d, %v", n, err)
	}
	if n, err := ch.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) = %d, %v", n, err)
	}

	bad := []struct {
		name string
		raw  string
		want error
	}{
		{"empty size line", "\r\n", ErrHTTPProtocol},
		{"bad hex", "zz\r\n", ErrHTTPProtocol},
		{"missing CRLF after data", "2\r\nabcd\r\n0\r\n\r\n", ErrHTTPProtocol},
		{"truncated chunk", "4\r\nab", ErrShortRead},
		{"truncated after data", "2\r\nab", ErrShortRead},
		{"missing terminal chunk", "2\r\nab\r\n", ErrShortRead},
		{"trailer EOF", "0\r\nX: y", ErrHTTPProtocol},
		{"trailer clean EOF", "0\r\nX: y\r\n", ErrHTTPProtocol},
	}
	for _, tc := range bad {
		ch := &chunkedReader{br: newBufReader(&fakeConn{data: []byte(tc.raw)})}
		var err error
		for i := 0; i < 8; i++ {
			_, err = ch.Read(make([]byte, 8))
			if err != nil {
				break
			}
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}

	// Endless trailers are rejected like endless headers.
	var trailers bytes.Buffer
	trailers.WriteString("0\r\n")
	for i := 0; i < maxHeaderLines+1; i++ {
		trailers.WriteString("X: y\r\n")
	}
	trailers.WriteString("\r\n")
	ch = &chunkedReader{br: newBufReader(&fakeConn{data: trailers.Bytes()})}
	if _, err := ch.Read(make([]byte, 4)); !errors.Is(err, ErrHTTPProtocol) {
		t.Fatalf("too many trailers err = %v", err)
	}

	// Non-EOF read errors in the size line, trailer line and data path.
	boom := errors.New("boom")
	ch = &chunkedReader{br: newBufReader(&fakeConn{readErr: boom})}
	if _, err := ch.Read(make([]byte, 4)); !errors.Is(err, boom) {
		t.Fatalf("size read err = %v", err)
	}
	ch = &chunkedReader{br: newBufReader(&fakeConn{data: []byte("0\r\nX: y\r\n"), readErr: boom})}
	if _, err := ch.Read(make([]byte, 4)); !errors.Is(err, boom) {
		t.Fatalf("trailer read err = %v", err)
	}
	// Data path: a connection that delivers the chunk header + some data
	// then fails with a non-EOF error.
	ch = &chunkedReader{br: newBufReader(&fakeConn{data: []byte("8\r\nab"), readErr: boom, errWithLast: true})}
	var dataErr error
	for i := 0; i < 4; i++ {
		_, dataErr = ch.Read(make([]byte, 8))
		if dataErr != nil {
			break
		}
	}
	if !errors.Is(dataErr, boom) {
		t.Fatalf("data read err = %v", dataErr)
	}
	// CRLF terminator line read error (non-EOF) after data.
	ch = &chunkedReader{br: newBufReader(&fakeConn{data: []byte("2\r\nab"), readErr: boom})}
	if _, err := ch.Read(make([]byte, 2)); err != nil {
		t.Fatalf("chunk data: %v", err)
	}
	if _, err := ch.Read(make([]byte, 2)); !errors.Is(err, boom) {
		t.Fatalf("terminator read err = %v", err)
	}
	// Data read returning EOF mid-chunk maps to ErrShortRead.
	ch = &chunkedReader{br: newBufReader(&fakeConn{data: []byte("8\r\nab")})}
	if n, err := ch.Read(make([]byte, 8)); n != 2 || err != nil {
		t.Fatalf("partial chunk data = %d, %v", n, err)
	}
	if _, err := ch.Read(make([]byte, 8)); !errors.Is(err, ErrShortRead) {
		t.Fatalf("truncated chunk data err = %v", err)
	}
	// Zero-size chunk with no trailers and no data.
	ch = &chunkedReader{br: newBufReader(&fakeConn{data: []byte("0\r\n\r\n")})}
	if _, err := ch.Read(make([]byte, 4)); !isErr(err, esperr.ErrEOF) {
		t.Fatalf("empty terminal err = %v", err)
	}
}

func chunkedRaw(chunks [][]byte) []byte {
	var buf bytes.Buffer
	for _, c := range chunks {
		buf.WriteString(fmt.Sprintf("%x\r\n", len(c)))
		buf.Write(c)
		buf.WriteString("\r\n")
	}
	buf.WriteString("0\r\n\r\n")
	return buf.Bytes()
}

func chunkedHTTPResponse(chunks [][]byte, trailers string) []byte {
	var body bytes.Buffer
	for _, c := range chunks {
		body.WriteString(fmt.Sprintf("%x\r\n", len(c)))
		body.Write(c)
		body.WriteString("\r\n")
	}
	body.WriteString("0\r\n")
	body.WriteString(trailers)
	body.WriteString("\r\n")
	return buildHTTPResponse("200 OK", []string{"Transfer-Encoding: chunked"}, body.Bytes())
}

func testURL(t *testing.T) *parsedURL {
	t.Helper()
	return mustParseURL(t, "http://example.com/fw.bin")
}

func TestFetchOnce(t *testing.T) {
	img := defaultImage().data
	opts := func() *imageOpts {
		return &imageOpts{partitionOffset: testOTA0Off, partitionSize: testAppPartSize}
	}
	capture := &captureSink{}
	optsSink := opts()
	optsSink.sink = capture
	conn := &fakeConn{data: okResponse(img)}
	info, loc, err := fetchOnce(conn, testURL(t), 777, optsSink)
	if err != nil || loc != "" {
		t.Fatalf("fetchOnce length: %v, loc=%q", err, loc)
	}
	if info.Length != uint32(len(img)) || !bytes.Equal(capture.buf, img) {
		t.Fatalf("unexpected info/sink: %d/%d", info.Length, len(capture.buf))
	}
	if len(conn.deadlines) == 0 || conn.deadlines[0] != 777 {
		t.Fatalf("deadlines = %v", conn.deadlines)
	}
	if !bytes.HasPrefix(conn.writeBuf, []byte("GET /fw.bin HTTP/1.1\r\nHost: example.com\r\n")) {
		t.Fatalf("request = %q", conn.writeBuf)
	}

	// Chunked response.
	split := len(img) / 2
	conn = &fakeConn{data: chunkedHTTPResponse([][]byte{img[:split], img[split:]}, "")}
	if info, _, err = fetchOnce(conn, testURL(t), 0, opts()); err != nil || info.Length != uint32(len(img)) {
		t.Fatalf("fetchOnce chunked: %v", err)
	}
	// Chunked with trailers.
	conn = &fakeConn{data: chunkedHTTPResponse([][]byte{img}, "X-T: 1\r\n")}
	if _, _, err = fetchOnce(conn, testURL(t), 0, opts()); err != nil {
		t.Fatalf("fetchOnce chunked trailers: %v", err)
	}
	// Close-delimited response.
	conn = &fakeConn{data: buildHTTPResponse("200 OK", nil, img)}
	if info, _, err = fetchOnce(conn, testURL(t), 0, opts()); err != nil || info.Length != uint32(len(img)) {
		t.Fatalf("fetchOnce close-delimited: %v", err)
	}
	// Redirect statuses.
	for _, st := range []string{"301 Moved", "302 Found", "303 See Other", "307 Temporary Redirect", "308 Permanent Redirect"} {
		c := &fakeConn{data: buildHTTPResponse(st, []string{"Location: /next"}, nil)}
		_, loc, err := fetchOnce(c, testURL(t), 0, opts())
		if err != nil || loc != "/next" {
			t.Errorf("redirect %s: loc=%q err=%v", st, loc, err)
		}
	}
	// Redirect without a Location header.
	c := &fakeConn{data: buildHTTPResponse("302 Found", nil, nil)}
	if _, _, err := fetchOnce(c, testURL(t), 0, opts()); !errors.Is(err, ErrHTTPStatus) {
		t.Fatalf("redirect no location err = %v", err)
	}
	// Non-200 statuses.
	for _, st := range []string{"404 Not Found", "500 Internal Server Error"} {
		c := &fakeConn{data: buildHTTPResponse(st, nil, nil)}
		_, _, err := fetchOnce(c, testURL(t), 0, opts())
		if !errors.Is(err, ErrHTTPStatus) {
			t.Errorf("status %s err = %v", st, err)
		}
	}
	// nil conn.
	if _, _, err := fetchOnce(nil, testURL(t), 0, opts()); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("nil conn err = %v", err)
	}
	// Write failure and zero-progress write.
	boom := errors.New("boom")
	if _, _, err := fetchOnce(&fakeConn{writeErr: boom}, testURL(t), 0, opts()); !errors.Is(err, boom) {
		t.Fatalf("write err = %v", err)
	}
	if _, _, err := fetchOnce(&fakeConn{writeZero: true}, testURL(t), 0, opts()); !errors.Is(err, ErrShortRead) {
		t.Fatalf("write zero err = %v", err)
	}
	// Partial writes then success.
	partial := &fakeConn{writeChunk: 4, data: okResponse(img)}
	if _, _, err := fetchOnce(partial, testURL(t), 0, opts()); err != nil {
		t.Fatalf("partial write err = %v", err)
	}
	if string(partial.writeBuf) != string(buildRequest(t, testURL(t))) {
		t.Fatalf("partial-written request mismatch")
	}
	// Read error during response headers.
	if _, _, err := fetchOnce(&fakeConn{readErr: boom}, testURL(t), 0, opts()); !errors.Is(err, boom) {
		t.Fatalf("header read err = %v", err)
	}
	// Deadline error on write.
	if _, _, err := fetchOnce(&fakeConn{deadlineErr: boom}, testURL(t), 10, opts()); !errors.Is(err, boom) {
		t.Fatalf("deadline err = %v", err)
	}
	// Bad image body (long enough for the full 24-byte header).
	if _, _, err := fetchOnce(&fakeConn{data: okResponse(bytes.Repeat([]byte{0}, 32))}, testURL(t), 0, opts()); !errors.Is(err, ErrBadImage) {
		t.Fatalf("bad image err = %v", err)
	}
	// Empty body.
	if _, _, err := fetchOnce(&fakeConn{data: buildHTTPResponse("200 OK", []string{"Content-Length: 0"}, nil)}, testURL(t), 0, opts()); !errors.Is(err, ErrShortRead) {
		t.Fatalf("empty body err = %v", err)
	}
	// Trailing data with Content-Length.
	trailing := append(append([]byte(nil), img...), 'x', 'y')
	if _, _, err := fetchOnce(&fakeConn{data: okResponse(trailing)}, testURL(t), 0, opts()); !errors.Is(err, ErrTrailingData) {
		t.Fatalf("trailing length err = %v", err)
	}
	// Content-Length claims more than the image but the connection ends.
	declared := buildHTTPResponse("200 OK", []string{"Content-Length: " + itoa(len(img)+5)}, img)
	if _, _, err := fetchOnce(&fakeConn{data: declared}, testURL(t), 0, opts()); !errors.Is(err, ErrShortRead) {
		t.Fatalf("short content-length err = %v", err)
	}
	// Trailing data in a chunked body (same chunk).
	trailingChunk := chunkedHTTPResponse([][]byte{trailing}, "")
	if _, _, err := fetchOnce(&fakeConn{data: trailingChunk}, testURL(t), 0, opts()); !errors.Is(err, ErrTrailingData) {
		t.Fatalf("trailing chunk err = %v", err)
	}
	// Trailing data in a second chunk.
	twoChunks := chunkedHTTPResponse([][]byte{img, []byte("extra")}, "")
	if _, _, err := fetchOnce(&fakeConn{data: twoChunks}, testURL(t), 0, opts()); !errors.Is(err, ErrTrailingData) {
		t.Fatalf("trailing second chunk err = %v", err)
	}
	// Chunked body missing the terminal chunk after the image.
	noTerm := buildHTTPResponse("200 OK", []string{"Transfer-Encoding: chunked"},
		[]byte(fmt.Sprintf("%x\r\n", len(img))+string(img)+"\r\n"))
	if _, _, err := fetchOnce(&fakeConn{data: noTerm}, testURL(t), 0, opts()); !errors.Is(err, ErrShortRead) {
		t.Fatalf("chunked no terminal err = %v", err)
	}
	// Trailing data with a close-delimited body.
	closeTrailing := buildHTTPResponse("200 OK", nil, trailing)
	if _, _, err := fetchOnce(&fakeConn{data: closeTrailing}, testURL(t), 0, opts()); !errors.Is(err, ErrTrailingData) {
		t.Fatalf("trailing close err = %v", err)
	}
	// Non-EOF error after a close-delimited body.
	closeErrConn := &fakeConn{data: buildHTTPResponse("200 OK", nil, img), readErr: boom}
	if _, _, err := fetchOnce(closeErrConn, testURL(t), 0, opts()); !errors.Is(err, boom) {
		t.Fatalf("close body error = %v", err)
	}
}

func buildRequest(t *testing.T, u *parsedURL) []byte {
	t.Helper()
	return []byte("GET " + u.target + " HTTP/1.1\r\nHost: " + u.hostHeader() +
		"\r\nUser-Agent: llgo-ota\r\nAccept: */*\r\nConnection: close\r\n\r\n")
}

func TestFetchAndParseRedirects(t *testing.T) {
	img := defaultImage().data
	opts := &imageOpts{partitionOffset: testOTA0Off, partitionSize: testAppPartSize}
	c1 := &fakeConn{data: buildHTTPResponse("302 Found", []string{"Location: /next"}, nil)}
	c2 := &fakeConn{data: buildHTTPResponse("301 Moved", []string{"Location: http://other:81/fw.bin"}, nil)}
	c3 := &fakeConn{data: okResponse(img), closeErr: errors.New("close boom")}
	recs := queueDial(t, c1, c2, c3)
	info, err := fetchAndParse("http://example.com/start", &Config{TimeoutMs: 11, IOTimeoutMs: 22}, opts)
	if err != nil {
		t.Fatalf("fetchAndParse redirects: %v", err)
	}
	if info.Length != uint32(len(img)) {
		t.Fatalf("length = %d", info.Length)
	}
	if len(*recs) != 3 {
		t.Fatalf("dials = %d, want 3", len(*recs))
	}
	r0, r1, r2 := (*recs)[0], (*recs)[1], (*recs)[2]
	if r0.host != "example.com" || r0.port != 80 || r0.timeout != 11 {
		t.Fatalf("dial 0 = %+v", r0)
	}
	if r1.host != "example.com" || r1.port != 80 || !bytes.Contains(c2.writeBuf, []byte("GET /next HTTP/1.1")) {
		t.Fatalf("dial 1 = %+v, req = %q", r1, c2.writeBuf)
	}
	if r2.host != "other" || r2.port != 81 || !bytes.Contains(c3.writeBuf, []byte("Host: other:81")) {
		t.Fatalf("dial 2 = %+v, req = %q", r2, c3.writeBuf)
	}
	if !c1.closed || !c2.closed || !c3.closed {
		t.Fatal("connections not closed")
	}
	if c1.deadlines[0] != 22 {
		t.Fatalf("io deadline = %v", c1.deadlines)
	}

	// Default config and nil config.
	queueDial(t, &fakeConn{data: okResponse(img)})
	if _, err := fetchAndParse("http://example.com/fw.bin", nil, opts); err != nil {
		t.Fatalf("nil cfg: %v", err)
	}
	recs = queueDial(t, &fakeConn{data: okResponse(img)})
	if _, err := fetchAndParse("http://example.com/fw.bin", &Config{TimeoutMs: -5, IOTimeoutMs: -5}, opts); err != nil {
		t.Fatalf("negative cfg: %v", err)
	}
	if (*recs)[0].timeout != defaultTimeoutMs {
		t.Fatalf("default timeout = %d", (*recs)[0].timeout)
	}

	// URL parse error happens before dialing.
	overrideDial(t, func(scheme, host string, port int, timeoutMs int32, cfg *TLSConfig) (Conn, error) {
		t.Fatal("dial should not be called")
		return nil, nil
	})
	if _, err := fetchAndParse("::bad", nil, opts); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("bad URL err = %v", err)
	}

	// Dial error.
	boom := errors.New("dial boom")
	overrideDial(t, func(scheme, host string, port int, timeoutMs int32, cfg *TLSConfig) (Conn, error) {
		return nil, boom
	})
	if _, err := fetchAndParse("http://example.com/fw.bin", nil, opts); !errors.Is(err, boom) {
		t.Fatalf("dial err = %v", err)
	}

	// Invalid redirect location.
	queueDial(t, &fakeConn{data: buildHTTPResponse("302 Found", []string{"Location: ftp://x/y"}, nil)})
	if _, err := fetchAndParse("http://example.com/fw.bin", nil, opts); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("bad redirect err = %v", err)
	}

	// Too many redirects: maxRedirects+1 requests all redirect.
	conns := make([]Conn, 0, maxRedirects+1)
	for i := 0; i <= maxRedirects; i++ {
		conns = append(conns, &fakeConn{data: buildHTTPResponse("302 Found", []string{"Location: /again"}, nil)})
	}
	queueDial(t, conns...)
	if _, err := fetchAndParse("http://example.com/fw.bin", nil, opts); !errors.Is(err, ErrTooManyRedirects) {
		t.Fatalf("too many redirects err = %v", err)
	}
}

func TestDialConnDefault(t *testing.T) {
	orig := dialConn
	// Exercise the real default dial function's error paths on the host:
	// the ESP net/tls bindings are stubs here, so both schemes fail.
	if _, err := orig("http", "127.0.0.1", 80, 100, nil); err == nil {
		t.Fatal("expected http dial error on host")
	}
	if _, err := orig("https", "127.0.0.1", 443, 100, &TLSConfig{InsecureSkipVerify: true}); err == nil {
		t.Fatal("expected https dial error on host")
	}
}
