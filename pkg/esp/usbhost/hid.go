// HID boot-keyboard class driver on top of the host controller.
package usbhost

import (
	"time"
)

// KeyboardReport is an 8-byte HID boot-protocol keyboard input report.
type KeyboardReport struct {
	Modifiers uint8
	Keys      [6]uint8
}

// Modifier bit masks (HID usage page 0x07 keyboard modifiers).
const (
	ModLeftCtrl   = 1 << 0
	ModLeftShift  = 1 << 1
	ModLeftAlt    = 1 << 2
	ModLeftGUI    = 1 << 3
	ModRightCtrl  = 1 << 4
	ModRightShift = 1 << 5
	ModRightAlt   = 1 << 6
	ModRightGUI   = 1 << 7
)

// Pressed reports whether the given HID usage is in the report's key array.
func (r KeyboardReport) Pressed(usage uint8) bool {
	for _, k := range r.Keys {
		if k == usage {
			return true
		}
	}
	return false
}

// ParseKeyboardReport decodes a boot-protocol keyboard report (at least
// 8 bytes: modifiers, reserved, six key usages).
func ParseKeyboardReport(b []byte) (KeyboardReport, error) {
	initSentinels()
	if len(b) < 8 {
		return KeyboardReport{}, ErrInvalidDescriptor
	}
	r := KeyboardReport{Modifiers: b[0]}
	copy(r.Keys[:], b[2:8])
	return r, nil
}

// Keyboard is a HID boot-protocol keyboard bound to one interrupt IN
// endpoint. buf is reused by Poll so a polling loop allocates nothing.
type Keyboard struct {
	dev *Device
	ep  EndpointDescriptor
	buf [64]byte
}

// OpenKeyboard finds the first HID boot keyboard interface on dev, selects
// the boot protocol and disables idle reports so input reports only arrive
// when a key changes.
func OpenKeyboard(dev *Device) (*Keyboard, error) {
	initSentinels()
	if dev == nil || dev.c == nil {
		return nil, ErrNotSupported
	}
	var found *InterfaceDescriptor
	for ci := range dev.Configs {
		for ii := range dev.Configs[ci].Interfaces {
			iface := &dev.Configs[ci].Interfaces[ii]
			if iface.Class == 3 && iface.SubClass == 1 && iface.Protocol == 1 {
				found = iface
				break
			}
		}
		if found != nil {
			break
		}
	}
	if found == nil {
		return nil, ErrNoHID
	}
	var ep EndpointDescriptor
	haveEP := false
	for _, e := range found.Endpoints {
		if e.Type() == epTypeIntr && e.IsIn() {
			ep = e
			haveEP = true
			break
		}
	}
	if !haveEP {
		return nil, ErrNoHID
	}
	// HID SET_PROTOCOL(boot) and SET_IDLE(0) are host-to-interface class
	// requests with no data stage.
	if _, err := dev.Control(0x21, 0x0b, 0, uint16(found.Number), nil); err != nil {
		return nil, err
	}
	if _, err := dev.Control(0x21, 0x0a, 0, uint16(found.Number), nil); err != nil {
		return nil, err
	}
	return &Keyboard{dev: dev, ep: ep}, nil
}

// Poll waits for one keyboard input report. It returns ErrTimeout when no
// report arrives within timeout.
func (k *Keyboard) Poll(timeout time.Duration) (KeyboardReport, error) {
	initSentinels()
	if k == nil || k.dev == nil {
		return KeyboardReport{}, ErrNotSupported
	}
	n := int(k.ep.MaxPacketSize)
	if n < 8 {
		n = 8
	}
	if n > len(k.buf) {
		n = len(k.buf)
	}
	buf := k.buf[:n]
	got, err := k.dev.Transfer(k.ep, buf, timeout)
	if err != nil {
		return KeyboardReport{}, err
	}
	if got < 8 {
		return KeyboardReport{}, ErrInvalidDescriptor
	}
	return ParseKeyboardReport(buf[:got])
}
