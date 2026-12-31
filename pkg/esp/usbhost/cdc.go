// CDC ACM (USB virtual serial) class driver.
package usbhost

import (
	"sync"
	"time"
)

const (
	cdcClassComm    = 2
	cdcSubClass     = 2
	cdcProtocol     = 1
	cdcClassData    = 10
	cdcSetLine      = 0x20
	cdcGetLine      = 0x21
	cdcSetCtrl      = 0x22
	cdcLineStateDTR = 1 << 0
	cdcLineStateRTS = 1 << 1
)

// LineCoding describes the CDC ACM line parameters (7-byte USB format).
type LineCoding struct {
	Baud     uint32
	StopBits uint8
	Parity   uint8
	DataBits uint8
}

func (c LineCoding) bytes() [7]byte {
	return [7]byte{
		byte(c.Baud), byte(c.Baud >> 8), byte(c.Baud >> 16), byte(c.Baud >> 24),
		c.StopBits, c.Parity, c.DataBits,
	}
}

func parseLineCoding(b []byte) (LineCoding, error) {
	if len(b) < 7 {
		return LineCoding{}, ErrInvalidDescriptor
	}
	return LineCoding{
		Baud:     uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24,
		StopBits: b[4],
		Parity:   b[5],
		DataBits: b[6],
	}, nil
}

// Serial is a CDC ACM virtual serial port bound to one control interface
// and its bulk IN/OUT data endpoints.
type Serial struct {
	dev     *Device
	ctrlNum uint8
	epIn    EndpointDescriptor
	epOut   EndpointDescriptor
	mu      sync.Mutex
	line    LineCoding
	timeout time.Duration
	closed  bool
}

// OpenSerial finds a CDC ACM control interface and its data interface,
// applies 115200 8N1 and asserts DTR/RTS. It returns ErrNoSerial when the
// device has no suitable CDC ACM interface.
func OpenSerial(dev *Device) (*Serial, error) {
	initSentinels()
	if dev == nil || dev.c == nil {
		return nil, ErrNotSupported
	}
	var ctrl *InterfaceDescriptor
	ctrlCfg := -1
	for ci := range dev.Configs {
		for ii := range dev.Configs[ci].Interfaces {
			it := &dev.Configs[ci].Interfaces[ii]
			if it.Class == cdcClassComm && it.SubClass == cdcSubClass && it.Protocol == cdcProtocol {
				ctrl = it
				ctrlCfg = ci
				break
			}
		}
		if ctrl != nil {
			break
		}
	}
	if ctrl == nil {
		return nil, ErrNoSerial
	}
	// The data interface must come from the same configuration as the
	// control interface, and its bulk endpoints may live in a non-default
	// alternate setting: prefer setting 0, otherwise remember the setting
	// to select before the first transfer.
	var epIn, epOut EndpointDescriptor
	haveIn, haveOut := false, false
	dataNum, dataAlt := uint8(0), uint8(0)
	for ii := range dev.Configs[ctrlCfg].Interfaces {
		it := &dev.Configs[ctrlCfg].Interfaces[ii]
		if it.Class != cdcClassData {
			continue
		}
		var in, out EndpointDescriptor
		hin, hout := false, false
		for _, ep := range it.Endpoints {
			if ep.Type() != epTypeBulk {
				continue
			}
			if ep.IsIn() && !hin {
				in, hin = ep, true
			} else if !ep.IsIn() && !hout {
				out, hout = ep, true
			}
		}
		if !hin || !hout {
			continue
		}
		epIn, epOut, haveIn, haveOut = in, out, true, true
		dataNum, dataAlt = it.Number, it.AlternateSetting
		if dataAlt == 0 {
			break
		}
	}
	if !haveIn || !haveOut {
		return nil, ErrNoSerial
	}
	if dataAlt != 0 {
		if err := dev.SetInterface(dataNum, dataAlt); err != nil {
			return nil, err
		}
	}
	s := &Serial{
		dev:     dev,
		ctrlNum: ctrl.Number,
		epIn:    epIn,
		epOut:   epOut,
		line:    LineCoding{Baud: 115200, StopBits: 0, Parity: 0, DataBits: 8},
		timeout: time.Second,
	}
	if err := s.SetLineCoding(s.line); err != nil {
		return nil, err
	}
	if err := s.SetControlLineState(cdcLineStateDTR | cdcLineStateRTS); err != nil {
		return nil, err
	}
	return s, nil
}

// SetTimeout sets the timeout applied to Read and Write transfers.
func (s *Serial) SetTimeout(d time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.timeout = d
	s.mu.Unlock()
}

// SetLineCoding sends SET_LINE_CODING to the ACM control interface.
func (s *Serial) SetLineCoding(c LineCoding) error {
	initSentinels()
	if s == nil || s.dev == nil || s.dev.c == nil {
		return ErrNotSupported
	}
	if !c.valid() {
		return ErrInvalidArg
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	b := c.bytes()
	if _, err := s.dev.Control(0x21, cdcSetLine, 0, uint16(s.ctrlNum), b[:]); err != nil {
		return err
	}
	s.line = c
	return nil
}

// valid reports whether the line parameters fit the CDC ACM fields: a
// non-zero baud rate, bCharFormat 0..2 (1, 1.5, 2 stop bits), bParityType
// 0..4 and bDataBits one of 5/6/7/8/16.
func (c LineCoding) valid() bool {
	if c.Baud == 0 || c.StopBits > 2 || c.Parity > 4 {
		return false
	}
	switch c.DataBits {
	case 5, 6, 7, 8, 16:
		return true
	}
	return false
}

// GetLineCoding reads GET_LINE_CODING from the ACM control interface.
func (s *Serial) GetLineCoding() (LineCoding, error) {
	initSentinels()
	if s == nil || s.dev == nil || s.dev.c == nil {
		return LineCoding{}, ErrNotSupported
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return LineCoding{}, ErrClosed
	}
	buf := make([]byte, 7)
	n, err := s.dev.Control(0xA1, cdcGetLine, 0, uint16(s.ctrlNum), buf)
	if err != nil {
		return LineCoding{}, err
	}
	if n != 7 {
		return LineCoding{}, ErrInvalidDescriptor
	}
	c, err := parseLineCoding(buf)
	if err != nil {
		return LineCoding{}, err
	}
	s.line = c
	return c, nil
}

// SetControlLineState sends SET_CONTROL_LINE_STATE (bit 0 DTR, bit 1 RTS).
func (s *Serial) SetControlLineState(state uint16) error {
	initSentinels()
	if s == nil || s.dev == nil || s.dev.c == nil {
		return ErrNotSupported
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	_, err := s.dev.Control(0x21, cdcSetCtrl, state, uint16(s.ctrlNum), nil)
	return err
}

// Read receives one bulk IN packet. A timeout returns ErrTimeout.
func (s *Serial) Read(p []byte) (int, error) {
	initSentinels()
	if s == nil || s.dev == nil || s.dev.c == nil {
		return 0, ErrNotSupported
	}
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrClosed
	}
	n, err := s.dev.Transfer(s.epIn, p, s.timeout)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Write sends p over the bulk OUT endpoint, splitting large writes into
// bounded transfers.
func (s *Serial) Write(p []byte) (int, error) {
	initSentinels()
	if s == nil || s.dev == nil || s.dev.c == nil {
		return 0, ErrNotSupported
	}
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, ErrClosed
	}
	total := 0
	for total < len(p) {
		n := len(p) - total
		if n > 16384 {
			n = 16384
		}
		got, err := s.dev.Transfer(s.epOut, p[total:total+n], s.timeout)
		if err != nil {
			return total, err
		}
		if got != n {
			return total + got, ErrTransaction
		}
		total += got
	}
	return total, nil
}

// Close deasserts DTR/RTS and marks the port closed. It is idempotent.
func (s *Serial) Close() error {
	initSentinels()
	if s == nil || s.dev == nil || s.dev.c == nil {
		return ErrNotSupported
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	_, err := s.dev.Control(0x21, cdcSetCtrl, 0, uint16(s.ctrlNum), nil)
	return err
}
