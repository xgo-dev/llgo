// Package radar parses the CEM5861G-M11 24 GHz human-presence radar stream
// used on the xatom ESP32-S3 board and reads it over UART2 (TX17/RX18).
//
// Wire format (radar -> host):
//
//	55 A5 | length (2, big endian) | func | cmd (2) | data | checksum
//
// length counts everything after the length field (func + cmd + data +
// checksum).  checksum is the low byte of the sum of every preceding byte,
// including both header bytes.  A target report has command 0x8100 and a
// 10-byte payload: target id, state (0 none, 1 moving, 2 static), distance
// cm (u16), speed cm/s (s16), azimuth and elevation (signed bytes), and
// signal strength (u16).  Passive reports use func 0x02 and active reports
// use func 0x03; both are accepted.
//
// Parser is incremental and host-testable; Reader binds it to the board UART.
package radar

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

const (
	// DefaultBaud is the verified module baud rate (9600 produces garbage).
	DefaultBaud = 115200
	// DefaultTX / DefaultRX are the xatom UART2 pins.
	DefaultTX = 17
	DefaultRX = 18
	// DefaultPort is UART2 on the S3.
	DefaultPort = 2
)

// Error sentinels.
var (
	ErrInvalidArg  = esperr.New("esp/radar: invalid argument")
	ErrUnsupported = esperr.New("esp/radar: unsupported on this build")
	ErrBadChecksum = esperr.New("esp/radar: bad checksum")
	ErrShortFrame  = esperr.New("esp/radar: short frame")
	ErrNotTarget   = esperr.New("esp/radar: not a target report")
	ErrShortData   = esperr.New("esp/radar: short target data")
	ErrBadState    = esperr.New("esp/radar: invalid target state")
	ErrTimeout     = esperr.New("esp/radar: timeout")
)

const (
	funcRead      uint8  = 0x00
	funcWrite     uint8  = 0x01
	funcPassive   uint8  = 0x02
	funcActive    uint8  = 0x03
	cmdTarget     uint16 = 0x8100
	maxFrameBytes        = 512
)

// Frame is one validated radar frame.
type Frame struct {
	Func uint8
	Cmd  uint16
	Data []byte
}

// Target is one decoded 0x8100 target report.
type Target struct {
	ID         uint8
	State      uint8 // 0 none, 1 moving, 2 static
	DistanceCm uint16
	SpeedCmS   int16
	Azimuth    int8
	Elevation  int8
	Signal     uint16
}

// Parser incrementally extracts validated frames from a byte stream.
// Invalid checksums and garbage are skipped while the stream resynchronises.
type Parser struct {
	buf []byte
}

// Pending returns the number of buffered bytes not yet forming a complete
// frame.
func (p *Parser) Pending() int { return len(p.buf) }

// Feed appends bytes and returns every complete, checksum-valid frame.
func (p *Parser) Feed(data []byte) []Frame {
	if len(data) == 0 {
		return nil
	}
	p.buf = append(p.buf, data...)
	var out []Frame
	for {
		if len(p.buf) < 2 {
			break
		}
		// Resynchronise on the 0x55 0xA5 header.
		if p.buf[0] != 0x55 || p.buf[1] != 0xA5 {
			i := 1
			for i < len(p.buf) {
				if p.buf[i] == 0x55 {
					break
				}
				i++
			}
			p.buf = p.buf[i:]
			continue
		}
		if len(p.buf) < 4 {
			break
		}
		length := int(p.buf[2])<<8 | int(p.buf[3])
		if length < 4 || length > maxFrameBytes {
			p.buf = p.buf[1:]
			continue
		}
		total := 4 + length
		if len(p.buf) < total {
			break
		}
		sum := uint8(0)
		for i := 0; i < total-1; i++ {
			sum += p.buf[i]
		}
		if sum != p.buf[total-1] {
			p.buf = p.buf[1:]
			continue
		}
		dataLen := length - 4
		f := Frame{
			Func: p.buf[4],
			Cmd:  uint16(p.buf[5])<<8 | uint16(p.buf[6]),
		}
		if dataLen > 0 {
			f.Data = append([]byte(nil), p.buf[7:7+dataLen]...)
		}
		out = append(out, f)
		p.buf = p.buf[total:]
	}
	// Keep the buffer bounded if a malformed stream never synchronises.
	if len(p.buf) > maxFrameBytes*2 {
		p.buf = append([]byte(nil), p.buf[len(p.buf)-maxFrameBytes:]...)
	}
	return out
}

// ParseFrames parses one complete byte slice.
func ParseFrames(data []byte) []Frame {
	var p Parser
	return p.Feed(data)
}

// Checksum returns the low byte of the sum of b.
func Checksum(b []byte) uint8 {
	var s uint8
	for _, v := range b {
		s += v
	}
	return s
}

// BuildFrame builds a host->radar frame (header 55 5A) with a valid checksum.
func BuildFrame(funcCode uint8, cmd uint16, data []byte) []byte {
	length := 1 + 2 + len(data) + 1
	out := make([]byte, 0, 4+length)
	out = append(out, 0x55, 0x5A, byte(length>>8), byte(length), funcCode,
		byte(cmd>>8), byte(cmd))
	out = append(out, data...)
	out = append(out, Checksum(out))
	return out
}

// DecodeTarget decodes a 0x8100 target report from a validated frame.
func DecodeTarget(f Frame) (Target, error) {
	if (f.Func != funcPassive && f.Func != funcActive) || f.Cmd != cmdTarget {
		return Target{}, esperr.Wrap("radar: decode target", ErrNotTarget)
	}
	if len(f.Data) < 10 {
		return Target{}, esperr.Wrap("radar: decode target", ErrShortData)
	}
	d := f.Data
	t := Target{
		ID:         d[0],
		State:      d[1],
		DistanceCm: uint16(d[2])<<8 | uint16(d[3]),
		SpeedCmS:   int16(uint16(d[4])<<8 | uint16(d[5])),
		Azimuth:    int8(d[6]),
		Elevation:  int8(d[7]),
		Signal:     uint16(d[8])<<8 | uint16(d[9]),
	}
	if t.State > 2 {
		return Target{}, esperr.Wrap("radar: decode target", ErrBadState)
	}
	return t, nil
}

// ParseTargets decodes all target-report frames in a slice.
func ParseTargets(frames []Frame) []Target {
	var out []Target
	for _, f := range frames {
		if t, err := DecodeTarget(f); err == nil {
			out = append(out, t)
		}
	}
	return out
}

// Config selects the UART wiring for Open.
type Config struct {
	Port int
	TX   int
	RX   int
	Baud int
}

// DefaultConfig returns the xatom radar UART2 configuration.
func DefaultConfig() Config {
	return Config{Port: DefaultPort, TX: DefaultTX, RX: DefaultRX, Baud: DefaultBaud}
}

// Reader streams validated radar targets from the UART.
type Reader struct {
	cfg    Config
	parser Parser
	open   bool
}
