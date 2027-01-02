// Package sntp is a minimal SNTPv4 unicast client (RFC 4330) for the
// bare-metal ESP targets. Sync sends one 48-byte client request over UDP to
// port 123, validates the server's reply, and anchors the wall clock
// (pkg/esp/wallclock) at the server's transmit timestamp. Once anchored,
// pkg/esp/tls checks certificate notBefore/notAfter dates; before that,
// TLS keeps its historical date-unchecked behavior.
//
// # Usage
//
// After the wifi package reports EvGotIP:
//
//	sec, err := sntp.Sync("192.168.4.1", 3000, 3)
//	if err != nil { ... }
//	println("wall clock", sec)
//
// Sync takes a server (an IPv4 dotted quad or a host name resolved through
// pkg/esp/net.Resolve - a name goes through the lwIP DNS client and blocks
// the llgo scheduler while it resolves; prefer a numeric IP), a per-attempt
// timeout in milliseconds and an attempt count. Every attempt opens a
// connected lwIP UDP socket, sends the request, waits up to timeoutMs for
// the reply and closes the socket; the timeout bound is the same
// bounded-quantum wait pkg/esp/net uses, so the watchdog stays fed. The
// total call is bounded by attempts * timeoutMs. The last failure is
// returned when every attempt fails; on success Sync returns the Unix
// seconds it anchored and also records them in pkg/esp/wallclock.
//
// # Reply validation
//
// A reply must be the standard 48-byte SNTP packet and match the request:
// mode 4 (server), version 3 or 4 (a v3 server may answer a v4 request),
// leap indicator not 3 (server not synchronized), stratum 1..15 (0 is a
// kiss-o'-death / unspecified and 16+ means unsynchronized), the originate
// timestamp equal to the request's transmit timestamp (rejects stale,
// off-path or spoofed replies), and a non-zero transmit timestamp. The
// transmit timestamp's 32-bit seconds field is converted from the NTP
// epoch (1900) to Unix seconds with the usual era fold, covering
// 1970..2106; the fractional part is ignored (whole-second resolution).
package sntp

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/wallclock"
)

// Port is the standard SNTP UDP port.
const Port = 123

// packetSize is the fixed SNTP header length (RFC 4330).
const packetSize = 48

// ntpEpochOffset is the number of seconds between the NTP epoch
// (1900-01-01) and the Unix epoch (1970-01-01).
const ntpEpochOffset = 2208988800

// Errors returned by Sync and the reply parser. Transport errors from the
// lwIP socket layer pass through unchanged (pkg/esp/net's *esperr.Error
// values, e.g. ErrTimeout, ErrWouldBlock).
var (
	// ErrInvalidServer: an empty server argument.
	ErrInvalidServer = esperr.New("sntp: invalid server")
	// ErrInvalidTimeout: timeoutMs <= 0 (the bounded model requires an
	// explicit deadline).
	ErrInvalidTimeout = esperr.New("sntp: timeoutMs must be positive")
	// ErrInvalidAttempts: attempts <= 0.
	ErrInvalidAttempts = esperr.New("sntp: attempts must be positive")
	// ErrBadResponse: the reply is too short, not a mode-4 server reply,
	// an unsupported NTP version, does not echo the request's transmit
	// timestamp in its originate field, or carries a zero transmit
	// timestamp.
	ErrBadResponse = esperr.New("sntp: bad response")
	// ErrServerUnsynced: the server reports itself unsynchronized (leap
	// indicator 3, stratum 0 or stratum above 15).
	ErrServerUnsynced = esperr.New("sntp: server not synchronized")
)

// Sync queries the SNTP server and anchors the wall clock at the returned
// Unix seconds. server is an IPv4 address or host name; timeoutMs bounds
// each attempt (must be > 0); attempts is the number of tries (must be > 0).
// Each attempt uses a fresh transmit-timestamp nonce, so a late reply to an
// earlier attempt is rejected. Returns the Unix seconds and nil on success,
// or the last error after every attempt fails. On success the wall clock
// (pkg/esp/wallclock) is anchored, enabling TLS certificate date checks.
func Sync(server string, timeoutMs int32, attempts int) (int64, error) {
	if server == "" {
		return 0, ErrInvalidServer
	}
	if timeoutMs <= 0 {
		return 0, ErrInvalidTimeout
	}
	if attempts <= 0 {
		return 0, ErrInvalidAttempts
	}
	nonce := uint32(time.Now().UnixNano())
	var lastErr error
	for i := 0; i < attempts; i++ {
		nonce++
		req := buildRequest(nonce)
		resp, err := exchange(server, timeoutMs, req[:])
		if err != nil {
			lastErr = err
			continue
		}
		sec, err := parseResponse(resp, nonce)
		if err != nil {
			lastErr = err
			continue
		}
		wallclock.Set(sec)
		return sec, nil
	}
	return 0, lastErr
}

// buildRequest lays out a 48-byte SNTPv4 client request: leap indicator 0
// (no warning), version 4, mode 3 (client), all other fields zero except
// the transmit timestamp's seconds field, which carries the nonce the
// reply must echo in its originate timestamp.
func buildRequest(transmit uint32) [packetSize]byte {
	var p [packetSize]byte
	p[0] = 0x23 // LI=0, VN=4, mode=3
	putBE32(p[40:44], transmit)
	return p
}

// parseResponse validates a server reply against the request's transmit
// nonce and returns the server's transmit timestamp as Unix seconds.
func parseResponse(pkt []byte, transmit uint32) (int64, error) {
	if len(pkt) < packetSize {
		return 0, ErrBadResponse
	}
	li := pkt[0] >> 6
	vn := (pkt[0] >> 3) & 7
	mode := pkt[0] & 7
	if mode != 4 || (vn != 3 && vn != 4) {
		return 0, ErrBadResponse
	}
	if li == 3 {
		return 0, ErrServerUnsynced
	}
	stratum := pkt[1]
	if stratum == 0 || stratum > 15 {
		return 0, ErrServerUnsynced
	}
	if getBE32(pkt[24:28]) != transmit {
		return 0, ErrBadResponse
	}
	ts := getBE32(pkt[40:44])
	if ts == 0 {
		return 0, ErrBadResponse
	}
	return ntpToUnix(ts), nil
}

// ntpToUnix converts a 32-bit NTP seconds timestamp to Unix seconds. NTP
// seconds wrap in 2036; timestamps below the 1970 offset are treated as the
// next era (2036..2106), so the mapping is continuous for 1970..2106.
func ntpToUnix(ts uint32) int64 {
	u := int64(ts) - ntpEpochOffset
	if u < 0 {
		u += 1 << 32
	}
	return u
}

// getBE32 reads a big-endian uint32 from the first four bytes of b.
func getBE32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

// putBE32 writes v as a big-endian uint32 into the first four bytes of b.
func putBE32(b []byte, v uint32) {
	b[0] = byte(v >> 24)
	b[1] = byte(v >> 16)
	b[2] = byte(v >> 8)
	b[3] = byte(v)
}
