package ota

import (
	espnet "github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/tls"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// TLSConfig is the TLS configuration used for https:// URLs. It is an
// alias of tls.Config so callers only need this package.
type TLSConfig = tls.Config

// Conn is the connection contract shared by net.TCPConn and tls.TLSConn:
// the HTTP client reads, writes, closes and sets a relative deadline.
type Conn interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
	SetDeadline(ms int32) error
}

const (
	defaultTimeoutMs   int32 = 10000
	defaultIOTimeoutMs int32 = 10000
	maxRedirects             = 5
	readBufSize              = 1024
	maxHeaderLine            = 1024
	maxHeaderLines           = 64
	maxChunkLine             = 128
)

// dialConn opens a connection to host:port with the given scheme. It is a
// variable so host tests can substitute a scripted fake connection.
var dialConn = func(scheme, host string, port int, timeoutMs int32, cfg *TLSConfig) (Conn, error) {
	if scheme == "https" {
		c, err := tls.Dial(joinHostPort(host, port), timeoutMs, cfg)
		if err != nil {
			return nil, err
		}
		return c, nil
	}
	ip, err := espnet.Resolve(host)
	if err != nil {
		return nil, err
	}
	c, err := espnet.Dial(ip, uint16(port), timeoutMs)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// parsedURL is the subset of a URL this HTTP client needs.
type parsedURL struct {
	scheme string // "http" or "https"
	host   string
	port   int
	target string // request target, begins with '/'
}

func (u *parsedURL) hostPort() string { return joinHostPort(u.host, u.port) }

func (u *parsedURL) hostHeader() string {
	if (u.scheme == "http" && u.port == 80) || (u.scheme == "https" && u.port == 443) {
		return u.host
	}
	return joinHostPort(u.host, u.port)
}

func parseURL(raw string) (*parsedURL, error) {
	sep := indexSubstr(raw, "://")
	if sep <= 0 {
		return nil, esperr.Wrap("esp/ota: URL", ErrInvalidURL)
	}
	scheme := raw[:sep]
	port := 0
	switch {
	case asciiEqualFold(scheme, "http"):
		scheme, port = "http", 80
	case asciiEqualFold(scheme, "https"):
		scheme, port = "https", 443
	default:
		return nil, esperr.Wrap("esp/ota: URL scheme", ErrInvalidURL)
	}
	rest := raw[sep+3:]
	end := len(rest)
	for i := 0; i < len(rest); i++ {
		if rest[i] == '/' || rest[i] == '?' || rest[i] == '#' {
			end = i
			break
		}
	}
	auth := rest[:end]
	path := rest[end:]
	if auth == "" || indexByte(auth, '@') >= 0 {
		return nil, esperr.Wrap("esp/ota: URL authority", ErrInvalidURL)
	}
	host := auth
	if c := indexByte(auth, ':'); c >= 0 {
		if indexByteFrom(auth, ':', c+1) >= 0 {
			return nil, esperr.Wrap("esp/ota: URL port", ErrInvalidURL)
		}
		host = auth[:c]
		p, ok := parseDecimal(auth[c+1:], 1, 65535)
		if !ok {
			return nil, esperr.Wrap("esp/ota: URL port", ErrInvalidURL)
		}
		port = p
	}
	if host == "" || len(host) > 255 {
		return nil, esperr.Wrap("esp/ota: URL host", ErrInvalidURL)
	}
	for i := 0; i < len(host); i++ {
		if host[i] <= 0x20 || host[i] >= 0x7f {
			return nil, esperr.Wrap("esp/ota: URL host", ErrInvalidURL)
		}
	}
	if path == "" || path[0] == '#' {
		path = "/"
	}
	if path[0] == '?' {
		path = "/" + path
	}
	if h := indexByte(path, '#'); h >= 0 {
		path = path[:h]
	}
	for i := 0; i < len(path); i++ {
		if path[i] <= 0x20 || path[i] >= 0x7f {
			return nil, esperr.Wrap("esp/ota: URL path", ErrInvalidURL)
		}
	}
	return &parsedURL{scheme: scheme, host: host, port: port, target: path}, nil
}

// resolveRedirect resolves a Location header value against the URL that
// produced it. Absolute URLs, absolute paths and relative paths are
// supported; other targets are rejected.
func resolveRedirect(base *parsedURL, loc string) (*parsedURL, error) {
	if loc == "" {
		return nil, esperr.Wrap("esp/ota: redirect", ErrInvalidURL)
	}
	if hasPrefixFold(loc, "http://") || hasPrefixFold(loc, "https://") {
		return parseURL(loc)
	}
	if i := indexSubstr(loc, "://"); i > 0 {
		return nil, esperr.Wrap("esp/ota: redirect scheme", ErrInvalidURL)
	}
	if loc[0] == '/' {
		return parseURL(base.scheme + "://" + base.hostPort() + loc)
	}
	if loc[0] == '#' {
		cp := *base
		return &cp, nil
	}
	basePath := base.target
	if q := indexByte(basePath, '?'); q >= 0 {
		basePath = basePath[:q]
	}
	if loc[0] == '?' {
		return parseURL(base.scheme + "://" + base.hostPort() + basePath + loc)
	}
	dir := "/"
	for i := len(basePath) - 1; i >= 0; i-- {
		if basePath[i] == '/' {
			dir = basePath[:i+1]
			break
		}
	}
	return parseURL(base.scheme + "://" + base.hostPort() + dir + loc)
}

// statusError carries the HTTP status code in its text while still
// matching ErrHTTPStatus.
type statusError struct{ status int }

func (e *statusError) Error() string { return "esp/ota: HTTP status " + itoa(e.status) }
func (e *statusError) Unwrap() error { return ErrHTTPStatus }

// deadlineConn applies a relative deadline before each read and write, the
// pkg/esp transport deadline model.
type deadlineConn struct {
	c  Conn
	ms int32
}

func (d *deadlineConn) Read(p []byte) (int, error) {
	if d.ms > 0 {
		if err := d.c.SetDeadline(d.ms); err != nil {
			return 0, esperr.Wrap("esp/ota: set deadline", err)
		}
	}
	return d.c.Read(p)
}

func (d *deadlineConn) Write(p []byte) (int, error) {
	if d.ms > 0 {
		if err := d.c.SetDeadline(d.ms); err != nil {
			return 0, esperr.Wrap("esp/ota: set deadline", err)
		}
	}
	return d.c.Write(p)
}

func (d *deadlineConn) Close() error               { return d.c.Close() }
func (d *deadlineConn) SetDeadline(ms int32) error { return d.c.SetDeadline(ms) }

// bufReader buffers the connection so header lines and body reads share one
// stream. A read error observed alongside bytes is remembered and returned
// after the buffered bytes are consumed.
type bufReader struct {
	c    Conn
	buf  []byte
	r, w int
	err  error
}

func newBufReader(c Conn) *bufReader {
	return &bufReader{c: c, buf: make([]byte, readBufSize)}
}

func (b *bufReader) fill() error {
	if b.err != nil {
		return b.err
	}
	n, err := b.c.Read(b.buf)
	if n > 0 {
		b.r, b.w = 0, n
		if err != nil {
			b.err = err
		}
		return nil
	}
	if err == nil {
		err = esperr.ErrEOF
	}
	b.err = err
	return err
}

func (b *bufReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.r == b.w {
		if err := b.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, b.buf[b.r:b.w])
	b.r += n
	return n, nil
}

func (b *bufReader) readLine(max int) (string, error) {
	var line []byte
	for {
		var ch [1]byte
		n, err := b.Read(ch[:])
		if n == 0 {
			if err != nil {
				if isErr(err, esperr.ErrEOF) {
					if len(line) == 0 {
						return "", esperr.ErrEOF
					}
					return "", esperr.Wrap("esp/ota: HTTP line", ErrHTTPProtocol)
				}
				return "", err
			}
			return "", esperr.Wrap("esp/ota: HTTP line", ErrHTTPProtocol)
		}
		c := ch[0]
		if c == '\n' {
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			return string(line), nil
		}
		line = append(line, c)
		if len(line) > max {
			return "", esperr.Wrap("esp/ota: HTTP line", ErrHTTPProtocol)
		}
	}
}

func writeAll(c Conn, p []byte) error {
	for len(p) > 0 {
		n, err := c.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if len(p) == 0 {
			return nil
		}
		if err != nil {
			return esperr.Wrap("esp/ota: write request", err)
		}
		if n == 0 {
			return esperr.Wrap("esp/ota: write request", ErrShortRead)
		}
	}
	return nil
}

type httpResponse struct {
	status        int
	contentLength int64 // -1 when unknown
	chunked       bool
	location      string
}

func readHTTPResponse(br *bufReader) (*httpResponse, error) {
	line, err := br.readLine(maxHeaderLine)
	if err != nil {
		if isErr(err, esperr.ErrEOF) {
			return nil, esperr.Wrap("esp/ota: HTTP status line", ErrHTTPProtocol)
		}
		return nil, err
	}
	if !hasPrefixFold(line, "http/") {
		return nil, esperr.Wrap("esp/ota: HTTP status line", ErrHTTPProtocol)
	}
	sp := indexByte(line, ' ')
	if sp < 0 {
		return nil, esperr.Wrap("esp/ota: HTTP status line", ErrHTTPProtocol)
	}
	i := sp + 1
	for i < len(line) && line[i] == ' ' {
		i++
	}
	if i+3 > len(line) {
		return nil, esperr.Wrap("esp/ota: HTTP status line", ErrHTTPProtocol)
	}
	status := 0
	for k := 0; k < 3; k++ {
		d := line[i+k]
		if d < '0' || d > '9' {
			return nil, esperr.Wrap("esp/ota: HTTP status line", ErrHTTPProtocol)
		}
		status = status*10 + int(d-'0')
	}
	if i+3 < len(line) && line[i+3] != ' ' {
		return nil, esperr.Wrap("esp/ota: HTTP status line", ErrHTTPProtocol)
	}
	resp := &httpResponse{status: status, contentLength: -1}
	lines := 0
	for {
		line, err := br.readLine(maxHeaderLine)
		if err != nil {
			if isErr(err, esperr.ErrEOF) {
				return nil, esperr.Wrap("esp/ota: HTTP headers", ErrHTTPProtocol)
			}
			return nil, err
		}
		if line == "" {
			break
		}
		lines++
		if lines > maxHeaderLines {
			return nil, esperr.Wrap("esp/ota: too many HTTP headers", ErrHTTPProtocol)
		}
		colon := indexByte(line, ':')
		if colon <= 0 {
			return nil, esperr.Wrap("esp/ota: HTTP header", ErrHTTPProtocol)
		}
		name := line[:colon]
		val := trimOWS(line[colon+1:])
		switch {
		case asciiEqualFold(name, "content-length"):
			n, ok := parseDecimal64(val)
			if !ok {
				return nil, esperr.Wrap("esp/ota: content-length", ErrHTTPProtocol)
			}
			// Two conflicting Content-Length headers are a response
			// smuggling vector; only an identical repeat is tolerated.
			if resp.contentLength >= 0 && resp.contentLength != n {
				return nil, esperr.Wrap("esp/ota: conflicting content-length", ErrHTTPProtocol)
			}
			resp.contentLength = n
		case asciiEqualFold(name, "transfer-encoding"):
			if containsTokenFold(val, "chunked") {
				resp.chunked = true
			}
		case asciiEqualFold(name, "location"):
			resp.location = val
		}
	}
	if resp.chunked {
		resp.contentLength = -1
	}
	return resp, nil
}

type lengthReader struct {
	r         byteReader
	remaining int64
}

func (l *lengthReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, esperr.ErrEOF
	}
	if int64(len(p)) > l.remaining {
		p = p[:int(l.remaining)]
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := l.r.Read(p)
	if n > 0 {
		l.remaining -= int64(n)
	}
	if err != nil {
		if isErr(err, esperr.ErrEOF) {
			return n, esperr.Wrap("esp/ota: HTTP body", ErrShortRead)
		}
		return n, err
	}
	if n == 0 {
		return 0, esperr.Wrap("esp/ota: HTTP body", ErrShortRead)
	}
	return n, nil
}

type chunkedReader struct {
	br        *bufReader
	remaining int64
	needCRLF  bool
	done      bool
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.done {
		return 0, esperr.ErrEOF
	}
	if c.remaining == 0 {
		if c.needCRLF {
			line, err := c.br.readLine(maxChunkLine)
			if err != nil {
				if isErr(err, esperr.ErrEOF) {
					return 0, esperr.Wrap("esp/ota: chunked body", ErrShortRead)
				}
				return 0, err
			}
			if line != "" {
				return 0, esperr.Wrap("esp/ota: chunk terminator", ErrHTTPProtocol)
			}
			c.needCRLF = false
		}
		if err := c.readChunkHeader(); err != nil {
			if isErr(err, esperr.ErrEOF) {
				return 0, esperr.Wrap("esp/ota: chunked body", ErrShortRead)
			}
			return 0, err
		}
		if c.done {
			return 0, esperr.ErrEOF
		}
	}
	if int64(len(p)) > c.remaining {
		p = p[:int(c.remaining)]
	}
	n, err := c.br.Read(p)
	if n > 0 {
		c.remaining -= int64(n)
		if c.remaining == 0 {
			c.needCRLF = true
		}
	}
	if err != nil {
		if isErr(err, esperr.ErrEOF) {
			return n, esperr.Wrap("esp/ota: chunked body", ErrShortRead)
		}
		return n, err
	}
	if n == 0 {
		return 0, esperr.Wrap("esp/ota: chunked body", ErrShortRead)
	}
	return n, nil
}

func (c *chunkedReader) readChunkHeader() error {
	line, err := c.br.readLine(maxChunkLine)
	if err != nil {
		return err
	}
	if i := indexByte(line, ';'); i >= 0 {
		line = line[:i]
	}
	line = trimOWS(line)
	if line == "" {
		return esperr.Wrap("esp/ota: chunk size", ErrHTTPProtocol)
	}
	n, ok := parseHex64(line)
	if !ok {
		return esperr.Wrap("esp/ota: chunk size", ErrHTTPProtocol)
	}
	if n == 0 {
		lines := 0
		for {
			tl, err := c.br.readLine(maxHeaderLine)
			if err != nil {
				if isErr(err, esperr.ErrEOF) {
					return esperr.Wrap("esp/ota: chunk trailer", ErrHTTPProtocol)
				}
				return err
			}
			if tl == "" {
				break
			}
			// Trailers are headers too: cap them like the response
			// headers so a server cannot keep the parser busy with
			// endless lines.
			lines++
			if lines > maxHeaderLines {
				return esperr.Wrap("esp/ota: too many chunk trailers", ErrHTTPProtocol)
			}
		}
		c.done = true
		return nil
	}
	c.remaining = n
	return nil
}

// fetchOnce performs one HTTP request on conn and parses the image from a
// 200 response body. A 3xx response returns the Location header instead of
// an image. On success the body must end exactly at the end of the image.
func fetchOnce(conn Conn, u *parsedURL, ioTimeout int32, opts *imageOpts) (*ImageInfo, string, error) {
	if conn == nil {
		return nil, "", ErrInvalidArg
	}
	dc := &deadlineConn{c: conn, ms: ioTimeout}
	req := "GET " + u.target + " HTTP/1.1\r\nHost: " + u.hostHeader() +
		"\r\nUser-Agent: llgo-ota\r\nAccept: */*\r\nConnection: close\r\n\r\n"
	if err := writeAll(dc, []byte(req)); err != nil {
		return nil, "", err
	}
	br := newBufReader(dc)
	resp, err := readHTTPResponse(br)
	if err != nil {
		return nil, "", err
	}
	switch resp.status {
	case 301, 302, 303, 307, 308:
		if resp.location == "" {
			return nil, "", &statusError{status: resp.status}
		}
		return nil, resp.location, nil
	case 200:
	default:
		return nil, "", &statusError{status: resp.status}
	}

	var body byteReader
	var lr *lengthReader
	switch {
	case resp.chunked:
		body = &chunkedReader{br: br}
	case resp.contentLength >= 0:
		lr = &lengthReader{r: br, remaining: resp.contentLength}
		body = lr
	default:
		body = br
	}
	info, err := parseImage(body, opts)
	if err != nil {
		return nil, "", err
	}
	// The body must end exactly at the end of the image: extra bytes mean
	// the URL served something other than a bare application image.
	var one [1]byte
	if lr != nil {
		if lr.remaining > 0 {
			n, rerr := lr.Read(one[:])
			if n > 0 {
				return nil, "", ErrTrailingData
			}
			if rerr != nil {
				return nil, "", rerr
			}
			return nil, "", ErrTrailingData
		}
	} else {
		n, rerr := body.Read(one[:])
		if n > 0 {
			return nil, "", ErrTrailingData
		}
		if rerr != nil && !isErr(rerr, esperr.ErrEOF) {
			return nil, "", rerr
		}
	}
	return info, "", nil
}

// fetchAndParse downloads and validates the image at rawURL, following up
// to maxRedirects HTTP redirects.
func fetchAndParse(rawURL string, cfg *Config, opts *imageOpts) (*ImageInfo, error) {
	if cfg == nil {
		cfg = &Config{}
	}
	timeout := cfg.TimeoutMs
	if timeout <= 0 {
		timeout = defaultTimeoutMs
	}
	ioTimeout := cfg.IOTimeoutMs
	if ioTimeout <= 0 {
		ioTimeout = defaultIOTimeoutMs
	}
	u, err := parseURL(rawURL)
	if err != nil {
		return nil, err
	}
	for redirects := 0; redirects <= maxRedirects; redirects++ {
		conn, err := dialConn(u.scheme, u.host, u.port, timeout, cfg.TLS)
		if err != nil {
			return nil, esperr.Wrap("esp/ota: dial", err)
		}
		info, location, err := fetchOnce(conn, u, ioTimeout, opts)
		conn.Close()
		if err != nil {
			return nil, err
		}
		if location == "" {
			return info, nil
		}
		if redirects == maxRedirects {
			return nil, ErrTooManyRedirects
		}
		u, err = resolveRedirect(u, location)
		if err != nil {
			return nil, err
		}
	}
	return nil, ErrTooManyRedirects
}

func lowerByte(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

func hasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if lowerByte(s[i]) != prefix[i] {
			return false
		}
	}
	return true
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if lowerByte(a[i]) != lowerByte(b[i]) {
			return false
		}
	}
	return true
}

func indexByte(s string, c byte) int { return indexByteFrom(s, c, 0) }

func indexByteFrom(s string, c byte, from int) int {
	for i := from; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}

func indexSubstr(s, sub string) int {
	if len(sub) == 0 {
		return 0
	}
	last := len(s) - len(sub)
	for i := 0; i <= last; i++ {
		ok := true
		for j := 0; j < len(sub); j++ {
			if s[i+j] != sub[j] {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

func trimOWS(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	j := len(s)
	for j > i && (s[j-1] == ' ' || s[j-1] == '\t') {
		j--
	}
	return s[i:j]
}

func containsTokenFold(val, token string) bool {
	for {
		part := val
		if comma := indexByte(val, ','); comma >= 0 {
			part = val[:comma]
			val = val[comma+1:]
		} else {
			val = ""
		}
		if asciiEqualFold(trimOWS(part), token) {
			return true
		}
		if val == "" {
			return false
		}
	}
}

func parseDecimal(s string, min, max int) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
		if n > max {
			return 0, false
		}
	}
	if n < min {
		return 0, false
	}
	return n, true
}

func parseDecimal64(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	var n int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		if n > (1<<62)/10 {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, true
}

func parseHex64(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	var n int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		var d int64
		switch {
		case c >= '0' && c <= '9':
			d = int64(c - '0')
		case c >= 'a' && c <= 'f':
			d = int64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = int64(c-'A') + 10
		default:
			return 0, false
		}
		if n > (1 << 56) {
			return 0, false
		}
		n = n*16 + d
	}
	return n, true
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func joinHostPort(host string, port int) string {
	return host + ":" + itoa(port)
}
