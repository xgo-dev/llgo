// USB hub class driver (class 9): one-level hub descriptor, port status,
// power and reset, and same-speed downstream enumeration.
package usbhost

import "sync"

const (
	hubClass            = 9
	hubPortPowerFeature = 8
	hubPortResetFeature = 4
	// wPortChange bit positions (USB 2.0 11.14.1.2). A change bit is
	// acknowledged with CLEAR_FEATURE using a *different* selector: the
	// change-feature selectors are 16..20 (table 11-17), not the bit
	// numbers 0..4. Clearing C_PORT_RESET therefore needs selector 20;
	// selector 16 is C_PORT_CONNECTION.
	hubCConnection       = 1 << 0
	hubCEnable           = 1 << 1
	hubCSuspend          = 1 << 2
	hubCOverCurrent      = 1 << 3
	hubCReset            = 1 << 4
	hubCPortConnFeature  = 16
	hubCPortResetFeature = 20
	hubStatusConnected   = 1 << 0
	hubStatusEnabled     = 1 << 1
	hubStatusSuspended   = 1 << 2
	hubStatusOverCurrent = 1 << 3
	hubStatusReset       = 1 << 4
	hubStatusPower       = 1 << 8
	hubStatusSpeedShift  = 9
	hubStatusSpeedMsk    = 0x3 << hubStatusSpeedShift
)

// HubDescriptor is the standard USB 2.0 hub descriptor (type 0x29).
type HubDescriptor struct {
	Length          uint8
	NumPorts        uint8
	Characteristics uint16
	PowerOnDelay    uint8
	DeviceCurrent   uint8
	Removable       []byte
}

func parseHubDescriptor(b []byte) (HubDescriptor, error) {
	if len(b) < 9 || b[0] < 9 || b[1] != DescHub {
		return HubDescriptor{}, ErrInvalidDescriptor
	}
	n := int(b[2])
	if n == 0 || n > 127 {
		return HubDescriptor{}, ErrInvalidDescriptor
	}
	remLen := (n + 7) / 8
	need := 7 + 2*remLen
	if int(b[0]) < need || len(b) < need {
		return HubDescriptor{}, ErrInvalidDescriptor
	}
	return HubDescriptor{
		Length:          b[0],
		NumPorts:        b[2],
		Characteristics: le16(b[3:5]),
		PowerOnDelay:    b[5],
		DeviceCurrent:   b[6],
		Removable:       append([]byte(nil), b[7:7+remLen]...),
	}, nil
}

// HubPortStatus is one hub port's decoded wPortStatus/wPortChange pair.
type HubPortStatus struct {
	Connected   bool
	Enabled     bool
	Suspended   bool
	Overcurrent bool
	Reset       bool
	Powered     bool
	Speed       Speed
	Change      uint16
}

func parseHubPortStatus(b []byte) (HubPortStatus, error) {
	if len(b) < 4 {
		return HubPortStatus{}, ErrInvalidDescriptor
	}
	ws := le16(b[0:2])
	wc := le16(b[2:4])
	var sp Speed
	switch (ws & hubStatusSpeedMsk) >> hubStatusSpeedShift {
	case 0:
		sp = SpeedFull
	case 1:
		sp = SpeedLow
	case 2:
		sp = SpeedHigh
	default:
		sp = SpeedUnknown
	}
	return HubPortStatus{
		Connected:   ws&hubStatusConnected != 0,
		Enabled:     ws&hubStatusEnabled != 0,
		Suspended:   ws&hubStatusSuspended != 0,
		Overcurrent: ws&hubStatusOverCurrent != 0,
		Reset:       ws&hubStatusReset != 0,
		Powered:     ws&hubStatusPower != 0,
		Speed:       sp,
		Change:      wc,
	}, nil
}

// Hub is an opened USB hub device. Only one level of downstream ports is
// enumerated; a hub attached to a hub is reported but not recursed into.
type Hub struct {
	dev  *Device
	Desc HubDescriptor
	mu   sync.Mutex
	// portAddr remembers the bus address last given to each 1-based port
	// (0 = none). Re-enumerating a port reuses it, so plug/unplug cycles do
	// not leak addresses and the allocator's 7-bit space does not wrap onto
	// a device that is still attached.
	portAddr []uint8
}

// OpenHub reads the hub descriptor from a device with class 9. Port power
// is controlled explicitly with PowerPort/PowerAll so callers can manage
// inrush delay.
func OpenHub(dev *Device) (*Hub, error) {
	initSentinels()
	if dev == nil || dev.c == nil {
		return nil, ErrNotSupported
	}
	if !dev.IsHub() {
		return nil, ErrNoHub
	}
	h := &Hub{dev: dev}
	buf := make([]byte, 9)
	n, err := dev.Control(0x80, 6, uint16(DescHub)<<8, 0, buf)
	if err != nil {
		return nil, err
	}
	if n < 9 {
		return nil, ErrInvalidDescriptor
	}
	nports := int(buf[2])
	if nports == 0 || nports > 127 {
		return nil, ErrInvalidDescriptor
	}
	full := 7 + 2*((nports+7)/8)
	if full < 9 {
		full = 9
	}
	if full > len(buf) {
		b := make([]byte, full)
		n, err = dev.Control(0x80, 6, uint16(DescHub)<<8, 0, b)
		if err != nil {
			return nil, err
		}
		buf = b[:n]
	}
	desc, err := parseHubDescriptor(buf)
	if err != nil {
		return nil, err
	}
	h.Desc = desc
	return h, nil
}

func (h *Hub) check(port int) error {
	if h == nil || h.dev == nil || h.dev.c == nil {
		return ErrNotSupported
	}
	if port < 1 || port > int(h.Desc.NumPorts) {
		return ErrInvalidDescriptor
	}
	return nil
}

// PortStatus reads GET_PORT_STATUS for a 1-based hub port.
func (h *Hub) PortStatus(port int) (HubPortStatus, error) {
	initSentinels()
	if err := h.check(port); err != nil {
		return HubPortStatus{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var b [4]byte
	n, err := h.dev.Control(0xA3, 0, 0, uint16(port), b[:])
	if err != nil {
		return HubPortStatus{}, err
	}
	if n < 4 {
		return HubPortStatus{}, ErrInvalidDescriptor
	}
	return parseHubPortStatus(b[:])
}

// PortConnected reports whether a hub port currently has a device.
func (h *Hub) PortConnected(port int) bool {
	st, err := h.PortStatus(port)
	return err == nil && st.Connected
}

func (h *Hub) setFeature(port int, feature uint16, set bool) error {
	initSentinels()
	if err := h.check(port); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	req := uint8(1) // CLEAR_FEATURE
	if set {
		req = 3 // SET_FEATURE
	}
	_, err := h.dev.Control(0x23, req, feature, uint16(port), nil)
	return err
}

// PowerPort turns one hub port's power on or off.
func (h *Hub) PowerPort(port int, on bool) error {
	initSentinels()
	if err := h.setFeature(port, hubPortPowerFeature, on); err != nil {
		return err
	}
	// A hub may not report the port powered until its power switch delay
	// (bPwrOn2PwrGood is in 2 ms units). Yield between ticks on baremetal
	// instead of spinning the cycle counter for up to half a second.
	if on && h.Desc.PowerOnDelay > 0 {
		ms := int(h.Desc.PowerOnDelay) * 2
		if h.dev.c.idle != nil {
			for i := 0; i < ms; i++ {
				h.dev.c.idle()
			}
		} else {
			h.dev.c.waitUS(uint32(ms) * 1000)
		}
	}
	return nil
}

// PowerAll applies PowerPort to every port in the hub descriptor.
func (h *Hub) PowerAll(on bool) error {
	initSentinels()
	if h == nil || h.dev == nil {
		return ErrNotSupported
	}
	for p := 1; p <= int(h.Desc.NumPorts); p++ {
		if err := h.PowerPort(p, on); err != nil {
			return err
		}
	}
	return nil
}

// ResetPort drives the hub port reset handshake and waits for the
// C_PORT_RESET change bit, then acknowledges it.
func (h *Hub) ResetPort(port int) (HubPortStatus, error) {
	initSentinels()
	if err := h.check(port); err != nil {
		return HubPortStatus{}, err
	}
	st, err := h.PortStatus(port)
	if err != nil {
		return HubPortStatus{}, err
	}
	if !st.Connected {
		return HubPortStatus{}, ErrNoDevice
	}
	if !st.Powered {
		if err := h.PowerPort(port, true); err != nil {
			return HubPortStatus{}, err
		}
	}
	if err := h.setFeature(port, hubPortResetFeature, true); err != nil {
		return HubPortStatus{}, err
	}
	for i := 0; i < 200; i++ {
		st, err = h.PortStatus(port)
		if err != nil {
			return HubPortStatus{}, err
		}
		if st.Change&hubCReset != 0 {
			_ = h.setFeature(port, hubCPortResetFeature, false)
			return h.PortStatus(port)
		}
		h.dev.c.waitPollIdle()
	}
	return HubPortStatus{}, ErrTimeout
}

// EnumeratePort resets a connected hub port and enumerates its device.
// Split transactions are not implemented: the downstream device must run
// at the same speed as the hub (full/full or high/high), otherwise
// ErrHubSplit is returned.
func (h *Hub) EnumeratePort(port int) (*Device, error) {
	initSentinels()
	if err := h.check(port); err != nil {
		return nil, err
	}
	st, err := h.PortStatus(port)
	if err != nil {
		return nil, err
	}
	if !st.Connected {
		return nil, ErrNoDevice
	}
	if !st.Enabled {
		st, err = h.ResetPort(port)
		if err != nil {
			return nil, err
		}
	}
	if st.Speed != h.dev.Speed {
		return nil, ErrHubSplit
	}
	h.mu.Lock()
	if h.portAddr == nil {
		h.portAddr = make([]uint8, int(h.Desc.NumPorts)+1)
	}
	var addr uint8
	if port < len(h.portAddr) {
		addr = h.portAddr[port]
	}
	if addr == 0 {
		addr, err = h.dev.c.allocateAddress()
		if err != nil {
			h.mu.Unlock()
			return nil, err
		}
		if port < len(h.portAddr) {
			h.portAddr[port] = addr
		}
	}
	h.mu.Unlock()
	return h.dev.c.enumerateDevice(st.Speed, addr, h, port)
}

// EnumerateAll enumerates the root device and one level of hub ports.
func (h *Host) EnumerateAll() ([]*Device, error) {
	initSentinels()
	if h == nil || h.c == nil {
		return nil, ErrNotSupported
	}
	root, err := h.c.enumerate()
	if err != nil {
		return nil, err
	}
	out := []*Device{root}
	if !root.IsHub() {
		return out, nil
	}
	hub, err := OpenHub(root)
	if err != nil {
		return out, err
	}
	if err := hub.PowerAll(true); err != nil {
		return out, err
	}
	for p := 1; p <= int(hub.Desc.NumPorts); p++ {
		st, err := hub.PortStatus(p)
		if err != nil {
			return out, err
		}
		if !st.Connected {
			continue
		}
		dev, err := hub.EnumeratePort(p)
		if err != nil {
			return out, err
		}
		out = append(out, dev)
		if dev.IsHub() {
			continue // one-level hub support; do not recurse
		}
	}
	return out, nil
}
