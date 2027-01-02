// Package ml307 drives the China Mobile ML307Y 4G module on the xatom
// ESP32-S3 board over UART and GPIO DTR/power control.
//
// The module uses the OneMO MIP* AT socket family:
//
//	AT+MIPOPEN=<fd>,"TCP","<host>",<port>,<timeout>,0,0
//	AT+MIPSEND=<fd>,<length>       (wait for "> ", then send exactly length bytes)
//	AT+MIPCLOSE=<fd>
//
// Connection results and downlink data are asynchronous URCs:
//
//	+MIPOPEN: <fd>,<code>           (code 0 = connected)
//	+MIPURC: "rtcp",<fd>,<len>,<raw bytes>
//	+MIPURC: "rudp",<fd>,<len>,<raw bytes>
//	+MIPURC: "disconn",<fd>,<reason>
//
// The transport is abstracted as Link so the AT/URC state machine is
// host-testable; Open supplies the board UART and GPIO implementation.
package ml307

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

const (
	// DefaultBaud is the verified module rate (921600 does not answer).
	DefaultBaud = 115200
	// Default pins on the xatom board.
	DefaultTX    = 43
	DefaultRX    = 44
	DefaultDTR   = 21
	DefaultPower = 45
	// DefaultPort routes UART1 through the GPIO matrix to TX43/RX44.  The
	// pkg/esp/uart driver reserves UART0 for the console, so the xatom
	// module pins use UART1 instead of the original firmware's UART0.
	DefaultPort = 1
)

// Error sentinels.
var (
	ErrInvalidArg   = esperr.New("esp/ml307: invalid argument")
	ErrUnsupported  = esperr.New("esp/ml307: unsupported on this build")
	ErrTimeout      = esperr.New("esp/ml307: timeout")
	ErrNoControl    = esperr.New("esp/ml307: no GPIO control")
	ErrATError      = esperr.New("esp/ml307: AT error")
	ErrCMEError     = esperr.New("esp/ml307: CME error")
	ErrPrompt       = esperr.New("esp/ml307: no data prompt")
	ErrConnect      = esperr.New("esp/ml307: socket connect failed")
	ErrDisconnected = esperr.New("esp/ml307: socket disconnected")
	ErrNoData       = esperr.New("esp/ml307: no data")
	ErrBadURC       = esperr.New("esp/ml307: malformed URC")
)

// Config selects the UART and GPIO pins used by Open.
type Config struct {
	Port  int
	TX    int
	RX    int
	DTR   int
	Power int
	Baud  int
}

// DefaultConfig returns the xatom ML307Y wiring.
func DefaultConfig() Config {
	return Config{Port: DefaultPort, TX: DefaultTX, RX: DefaultRX,
		DTR: DefaultDTR, Power: DefaultPower, Baud: DefaultBaud}
}

// Link is the byte transport the modem uses.  Read returns (0, nil) when the
// timeout elapses without data and a non-nil error only for a real transport
// failure.
type Link interface {
	Write(p []byte) (int, error)
	Read(p []byte, timeoutMs int) (int, error)
	FlushInput() error
}

// Control is the DTR and supply-enable GPIO pair.  The xatom module needs
// DTR low to stay awake and GPIO45 high to power the rail.
type Control interface {
	SetDTR(high bool) error
	SetPower(on bool) error
}

// URCKind identifies a modem unsolicited result code.
type URCKind int

const (
	URCRTCP URCKind = iota
	URCRUDP
	URCDisconnect
)

// URC is one decoded +MIPURC event.
type URC struct {
	Kind   URCKind
	FD     int
	Data   []byte // rtcp/rudp payload
	Reason int    // disconn reason
}

// CEReg is the decoded +CEREG? registration status.
type CEReg struct {
	Stat       int
	Registered bool
}

// Modem is an ML307 AT client bound to a Link and optional Control.
type Modem struct {
	link  Link
	ctrl  Control
	sleep func(time.Duration)
	close func() error
	rx    []byte
	urcs  []URC
}

// New wraps link and ctrl.  ctrl may be nil for host tests or a UART-only
// link, in which case Wake/Power methods report ErrNoControl.
func New(link Link, ctrl Control) (*Modem, error) {
	if link == nil {
		return nil, esperr.Wrap("ml307: new", ErrInvalidArg)
	}
	return &Modem{link: link, ctrl: ctrl, sleep: time.Sleep}, nil
}

// Close releases the UART opened by Open. It is safe on nil, on a handle from
// New, and after an earlier Close.
func (m *Modem) Close() error {
	if m == nil || m.close == nil {
		return nil
	}
	close := m.close
	m.close = nil
	return close()
}

// SetSleep overrides the delay function (host tests use a no-op).
func (m *Modem) SetSleep(fn func(time.Duration)) {
	if m != nil && fn != nil {
		m.sleep = fn
	}
}

// Wake pulses DTR high for 120 ms then low for 300 ms, matching the module's
// sleep/wake behaviour.
func (m *Modem) Wake() error {
	if m == nil || m.ctrl == nil {
		return esperr.Wrap("ml307: wake", ErrNoControl)
	}
	if err := m.ctrl.SetDTR(true); err != nil {
		return err
	}
	m.sleep(120 * time.Millisecond)
	if err := m.ctrl.SetDTR(false); err != nil {
		return err
	}
	m.sleep(300 * time.Millisecond)
	return nil
}

// PowerOn enables the module supply (GPIO45) and leaves DTR low.  The module
// needs 6-10 s after power-up before it answers AT, so callers normally pass
// the settling wait to Init.
func (m *Modem) PowerOn() error {
	if m == nil || m.ctrl == nil {
		return esperr.Wrap("ml307: power", ErrNoControl)
	}
	if err := m.ctrl.SetDTR(false); err != nil {
		return err
	}
	return m.ctrl.SetPower(true)
}

// PowerOff disables the module supply.
func (m *Modem) PowerOff() error {
	if m == nil || m.ctrl == nil {
		return esperr.Wrap("ml307: power", ErrNoControl)
	}
	return m.ctrl.SetPower(false)
}

// PowerCycle powers the module off for offWait, then on and waits bootWait.
func (m *Modem) PowerCycle(offWait, bootWait time.Duration) error {
	if m == nil || m.ctrl == nil {
		return esperr.Wrap("ml307: power", ErrNoControl)
	}
	if err := m.PowerOff(); err != nil {
		return err
	}
	m.sleep(offWait)
	if err := m.PowerOn(); err != nil {
		return err
	}
	m.sleep(bootWait)
	return nil
}

// Init powers the module on, waits for the rail, and probes with AT.  On a
// timeout it pulses DTR and retries up to three times.
func (m *Modem) Init(timeoutMs int) error {
	if m == nil || m.link == nil {
		return esperr.Wrap("ml307: init", ErrInvalidArg)
	}
	if timeoutMs <= 0 {
		return esperr.Wrap("ml307: init", ErrInvalidArg)
	}
	if m.ctrl != nil {
		if err := m.PowerOn(); err != nil {
			return err
		}
		m.sleep(8 * time.Second)
	}
	for i := 0; i < 3; i++ {
		if _, err := m.AT("AT", timeoutMs); err == nil {
			return nil
		}
		if m.ctrl != nil {
			_ = m.Wake()
		}
	}
	return esperr.Wrap("ml307: init", ErrTimeout)
}

func (m *Modem) readSome(timeoutMs int) error {
	if timeoutMs <= 0 {
		timeoutMs = 1
	}
	buf := make([]byte, 256)
	n, err := m.link.Read(buf, timeoutMs)
	if n > 0 {
		m.rx = append(m.rx, buf[:n]...)
	}
	if err != nil {
		return err
	}
	return nil
}

// extractURCs removes complete +MIPURC records from rx and queues them.
func (m *Modem) extractURCs() {
	const prefix = "+MIPURC:"
	for {
		i := indexOf(m.rx, []byte(prefix))
		if i < 0 {
			return
		}
		// Remove any preceding text from the scan window only by keeping it;
		// parse the URC starting at i.
		rest := m.rx[i+len(prefix):]
		// Skip spaces.
		j := 0
		for j < len(rest) && rest[j] == ' ' {
			j++
		}
		if j >= len(rest) {
			return
		}
		if rest[j] != '"' {
			// Malformed prefix: skip one byte to make progress.
			m.rx = append(m.rx[:i], m.rx[i+1:]...)
			continue
		}
		kindEnd := j + 1
		for kindEnd < len(rest) && rest[kindEnd] != '"' {
			kindEnd++
		}
		if kindEnd >= len(rest) {
			return
		}
		kindStr := string(rest[j+1 : kindEnd])
		pos := kindEnd + 1
		// Expect comma after the closing quote.
		if pos >= len(rest) {
			return
		}
		if rest[pos] != ',' {
			m.rx = append(m.rx[:i], m.rx[i+1:]...)
			continue
		}
		pos++
		fd, n, ok := parseUint(rest, pos)
		if !ok {
			return
		}
		pos = n
		if pos >= len(rest) {
			return
		}
		if rest[pos] != ',' {
			m.rx = append(m.rx[:i], m.rx[i+1:]...)
			continue
		}
		pos++
		val, n, ok := parseUint(rest, pos)
		if !ok {
			return
		}
		pos = n
		switch kindStr {
		case "rtcp", "rudp":
			if pos >= len(rest) {
				return
			}
			if rest[pos] != ',' {
				m.rx = append(m.rx[:i], m.rx[i+1:]...)
				continue
			}
			pos++
			if len(rest)-pos < val {
				return
			}
			payload := append([]byte(nil), rest[pos:pos+val]...)
			k := URCRTCP
			if kindStr == "rudp" {
				k = URCRUDP
			}
			m.urcs = append(m.urcs, URC{Kind: k, FD: fd, Data: payload})
			m.rx = append(m.rx[:i], rest[pos+val:]...)
		case "disconn":
			m.urcs = append(m.urcs, URC{Kind: URCDisconnect, FD: fd, Reason: val})
			m.rx = append(m.rx[:i], rest[pos:]...)
		default:
			m.rx = append(m.rx[:i], m.rx[i+1:]...)
		}
	}
}

func indexOf(b, needle []byte) int {
	if len(needle) == 0 {
		return 0
	}
	for i := 0; i+len(needle) <= len(b); i++ {
		match := true
		for j := range needle {
			if b[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func parseUint(b []byte, pos int) (int, int, bool) {
	if pos >= len(b) || b[pos] < '0' || b[pos] > '9' {
		return 0, pos, false
	}
	const maxValue = 1 << 30
	v := 0
	for pos < len(b) && b[pos] >= '0' && b[pos] <= '9' {
		d := int(b[pos] - '0')
		if v > (maxValue-d)/10 {
			return 0, pos, false
		}
		v = v*10 + d
		pos++
	}
	return v, pos, true
}

// replyKind classifies a complete response line.
type replyKind int

const (
	replyNone replyKind = iota
	replyOK
	replyError
	replyCME
)

func trimCR(line []byte) []byte {
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	return line
}

// scanReply finds the first complete AT result line in b.
func scanReply(b []byte) (end int, kind replyKind) {
	start := 0
	for i := 0; i <= len(b); i++ {
		if i < len(b) && b[i] != '\n' {
			continue
		}
		line := trimCR(b[start:i])
		// Include the newline in the consumed prefix.
		next := i
		if next < len(b) {
			next++
		}
		if string(line) == "OK" {
			return next, replyOK
		}
		if string(line) == "ERROR" {
			return next, replyError
		}
		if hasPrefix(line, "+CME ERROR") || hasPrefix(line, "+CMS ERROR") {
			return next, replyCME
		}
		start = next
	}
	return 0, replyNone
}

func hasPrefix(b []byte, s string) bool {
	if len(b) < len(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if b[i] != s[i] {
			return false
		}
	}
	return true
}

// waitReply pumps bytes until a complete OK/ERROR/CME line arrives.
func (m *Modem) waitReply(timeoutMs int) (string, error) {
	if timeoutMs <= 0 {
		return "", esperr.Wrap("ml307: reply", ErrInvalidArg)
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		m.extractURCs()
		if end, kind := scanReply(m.rx); kind != replyNone {
			text := string(m.rx[:end])
			m.rx = append([]byte(nil), m.rx[end:]...)
			switch kind {
			case replyOK:
				return text, nil
			case replyError:
				return text, esperr.Wrap("ml307: AT", ErrATError)
			case replyCME:
				return text, esperr.Wrap("ml307: AT", ErrCMEError)
			}
		}
		remaining := int(deadline.Sub(time.Now()) / time.Millisecond)
		if remaining <= 0 {
			return "", esperr.Wrap("ml307: reply", ErrTimeout)
		}
		if err := m.readSome(remaining); err != nil {
			return "", err
		}
	}
}

func (m *Modem) startCommand(cmd string) error {
	if err := m.link.FlushInput(); err != nil {
		return err
	}
	m.rx = m.rx[:0]
	m.extractURCs()
	line := cmd + "\r\n"
	_, err := m.link.Write([]byte(line))
	return err
}

// AT sends one AT command and returns the raw reply text through the final
// OK/ERROR line.  A non-OK result returns ErrATError or ErrCMEError together
// with the reply.
func (m *Modem) AT(cmd string, timeoutMs int) (string, error) {
	if m == nil || m.link == nil {
		return "", esperr.Wrap("ml307: AT", ErrInvalidArg)
	}
	if cmd == "" || timeoutMs <= 0 {
		return "", esperr.Wrap("ml307: AT", ErrInvalidArg)
	}
	if err := m.startCommand(cmd); err != nil {
		return "", err
	}
	return m.waitReply(timeoutMs)
}

// ATI returns the module identity response.
func (m *Modem) ATI(timeoutMs int) (string, error) { return m.AT("ATI", timeoutMs) }

// GMR returns the firmware revision response.
func (m *Modem) GMR(timeoutMs int) (string, error) { return m.AT("AT+GMR", timeoutMs) }

// CEReg queries AT+CEREG? and decodes the registration state.
func (m *Modem) CEReg(timeoutMs int) (CEReg, error) {
	text, err := m.AT("AT+CEREG?", timeoutMs)
	if err != nil {
		return CEReg{}, err
	}
	line := findLinePrefix([]byte(text), "+CEREG:")
	if line == nil {
		return CEReg{}, esperr.Wrap("ml307: cereg", ErrBadURC)
	}
	// Skip "+CEREG:" and the <n> field, then read <stat>.
	i := len("+CEREG:")
	_, i, ok := parseUint(line, skipSpaces(line, i))
	if !ok {
		return CEReg{}, esperr.Wrap("ml307: cereg", ErrBadURC)
	}
	i = skipSpaces(line, i)
	if i >= len(line) || line[i] != ',' {
		return CEReg{}, esperr.Wrap("ml307: cereg", ErrBadURC)
	}
	i++
	stat, _, ok := parseUint(line, skipSpaces(line, i))
	if !ok {
		return CEReg{}, esperr.Wrap("ml307: cereg", ErrBadURC)
	}
	return CEReg{Stat: stat, Registered: stat == 1 || stat == 5}, nil
}

func skipSpaces(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	return i
}

func findLinePrefix(b []byte, prefix string) []byte {
	start := 0
	for i := 0; i <= len(b); i++ {
		if i < len(b) && b[i] != '\n' {
			continue
		}
		line := trimCR(b[start:i])
		if hasPrefix(line, prefix) {
			return line
		}
		start = i + 1
	}
	return nil
}

// parseMIPOpen extracts "+MIPOPEN: <fd>,<code>" for the requested fd.
func parseMIPOpen(text []byte, fd int) (code int, found bool) {
	line := findLinePrefix(text, "+MIPOPEN:")
	if line == nil {
		return 0, false
	}
	i := skipSpaces(line, len("+MIPOPEN:"))
	gotFD, i, ok := parseUint(line, i)
	if !ok || gotFD != fd {
		return 0, false
	}
	i = skipSpaces(line, i)
	if i >= len(line) || line[i] != ',' {
		return 0, false
	}
	i++
	c, _, ok := parseUint(line, skipSpaces(line, i))
	if !ok {
		return 0, false
	}
	return c, true
}

func (m *Modem) waitMIPOpen(fd, timeoutMs int) error {
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		m.extractURCs()
		if c, ok := parseMIPOpen(m.rx, fd); ok {
			if c == 0 {
				return nil
			}
			return esperr.Wrap("ml307: open", ErrConnect)
		}
		remaining := int(deadline.Sub(time.Now()) / time.Millisecond)
		if remaining <= 0 {
			return esperr.Wrap("ml307: open", ErrTimeout)
		}
		if err := m.readSome(remaining); err != nil {
			return err
		}
	}
}

// OpenTCP opens fd as a TCP client.  The module acknowledges the command with
// OK and later reports +MIPOPEN: fd,0; both orderings are accepted.
func (m *Modem) OpenTCP(fd int, host string, port, timeoutMs int) error {
	if fd < 0 || fd > 5 || host == "" || port <= 0 || port > 65535 || timeoutMs <= 0 {
		return esperr.Wrap("ml307: open", ErrInvalidArg)
	}
	sec := (timeoutMs + 999) / 1000
	if sec < 1 {
		sec = 1
	}
	cmd := "AT+MIPOPEN=" + itoa(fd) + ",\"TCP\",\"" + host + "\"," + itoa(port) + "," + itoa(sec) + ",0,0"
	text, err := m.AT(cmd, timeoutMs)
	if err != nil {
		return err
	}
	if c, ok := parseMIPOpen([]byte(text), fd); ok {
		if c == 0 {
			return nil
		}
		return esperr.Wrap("ml307: open", ErrConnect)
	}
	return m.waitMIPOpen(fd, timeoutMs)
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// Send transmits data on an open fd: it waits for the "> " prompt, writes
// exactly len(data) raw bytes, then waits for the final OK.
func (m *Modem) Send(fd int, data []byte, timeoutMs int) error {
	if m == nil || m.link == nil {
		return esperr.Wrap("ml307: send", ErrInvalidArg)
	}
	if fd < 0 || fd > 5 || len(data) == 0 || timeoutMs <= 0 {
		return esperr.Wrap("ml307: send", ErrInvalidArg)
	}
	cmd := "AT+MIPSEND=" + itoa(fd) + "," + itoa(len(data))
	if err := m.startCommand(cmd); err != nil {
		return err
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		m.extractURCs()
		if idx := indexOf(m.rx, []byte(">")); idx >= 0 {
			start := idx + 1
			for start < len(m.rx) && (m.rx[start] == ' ' || m.rx[start] == '\t') {
				start++
			}
			m.rx = append([]byte(nil), m.rx[start:]...)
			if _, err := m.link.Write(data); err != nil {
				return err
			}
			_, err := m.waitReply(timeoutMs)
			return err
		}
		if end, kind := scanReply(m.rx); kind == replyError || kind == replyCME {
			m.rx = append([]byte(nil), m.rx[end:]...)
			if kind == replyCME {
				return esperr.Wrap("ml307: send", ErrCMEError)
			}
			return esperr.Wrap("ml307: send", ErrATError)
		}
		remaining := int(deadline.Sub(time.Now()) / time.Millisecond)
		if remaining <= 0 {
			return esperr.Wrap("ml307: send", ErrPrompt)
		}
		if err := m.readSome(remaining); err != nil {
			return err
		}
	}
}

// Recv waits for the next rtcp/rudp URC on fd and returns its payload.  A
// disconn URC returns ErrDisconnected.
func (m *Modem) Recv(fd, timeoutMs int) ([]byte, error) {
	if m == nil || m.link == nil {
		return nil, esperr.Wrap("ml307: recv", ErrInvalidArg)
	}
	if fd < 0 || fd > 5 || timeoutMs <= 0 {
		return nil, esperr.Wrap("ml307: recv", ErrInvalidArg)
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		m.extractURCs()
		for i, u := range m.urcs {
			if u.FD != fd {
				continue
			}
			if u.Kind == URCDisconnect {
				m.urcs = append(m.urcs[:i], m.urcs[i+1:]...)
				return nil, esperr.Wrap("ml307: recv", ErrDisconnected)
			}
			if u.Kind == URCRTCP || u.Kind == URCRUDP {
				m.urcs = append(m.urcs[:i], m.urcs[i+1:]...)
				return u.Data, nil
			}
		}
		remaining := int(deadline.Sub(time.Now()) / time.Millisecond)
		if remaining <= 0 {
			return nil, esperr.Wrap("ml307: recv", ErrTimeout)
		}
		if err := m.readSome(remaining); err != nil {
			return nil, err
		}
	}
}

// CloseTCP closes a socket fd.
func (m *Modem) CloseTCP(fd, timeoutMs int) error {
	if fd < 0 || fd > 5 || timeoutMs <= 0 {
		return esperr.Wrap("ml307: close", ErrInvalidArg)
	}
	_, err := m.AT("AT+MIPCLOSE="+itoa(fd), timeoutMs)
	return err
}

// ParseURC parses one complete +MIPURC line/payload for callers that already
// have a byte stream.  It returns the parsed URC and the number of bytes
// consumed.
func ParseURC(data []byte) (URC, int, error) {
	m := &Modem{rx: append([]byte(nil), data...)}
	m.extractURCs()
	if len(m.urcs) == 0 {
		return URC{}, 0, esperr.Wrap("ml307: parse URC", ErrBadURC)
	}
	return m.urcs[0], len(data) - len(m.rx), nil
}
