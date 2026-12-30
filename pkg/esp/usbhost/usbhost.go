// Package usbhost drives the ESP32-S3 / ESP32-S31 USB OTG controller in
// host mode (DesignWare DWC2 core) from baremetal llgo code.
//
// # Scope
//
// The driver enumerates a single full-speed/low-speed (or high-speed on the
// S31 UTMI PHY) device on the root port: bus reset, GET_DESCRIPTOR,
// SET_ADDRESS, SET_CONFIGURATION and string descriptors, plus control,
// bulk and interrupt transfers. It uses the controller's slave (PIO) mode
// with polled completion, so it needs no interrupt handler and never enters
// the Go scheduler from an ISR - the cooperative fiber runtime stays
// uninterrupted, and a caller can poll from any goroutine.
//
// A small HID boot-keyboard class driver (hid.go) sits on top.
//
// # Usage
//
//	h, err := usbhost.Open()
//	if err != nil { ... }
//	defer h.Close()
//	if _, err := h.WaitConnect(2 * time.Second); err != nil { ... }
//	dev, err := h.Enumerate()
//	if err != nil { ... }
//	// dev.Descriptor, dev.Configs, dev.Manufacturer, dev.Product
//
// # Hardware
//
// ESP32-S3: internal full-speed FSLS PHY on GPIO19 (D-) / GPIO20 (D+). The
// same pads are shared with USB-Serial/JTAG, so a host-mode program loses
// that console (UART0 stays available).
//
// ESP32-S31: internal high-speed UTMI PHY (USB OTG HS controller at
// 0x20300000); the board must route that PHY to the OTG connector.
//
// # Limits
//
//   - One device on the root port; no hubs, no split transactions, no
//     isochronous transfers, no suspend/resume.
//   - Transfers are PIO (slave mode) with a single channel active at a time
//     per call; there is no DMA and no asynchronous queue. Buffers live in
//     ordinary Go memory, which the core does not touch.
//   - The periodic frame list is a fixed 32-entry, 512-byte-aligned static
//     buffer; interrupt endpoints are scheduled at a power-of-two interval
//     dividing 32 frames.
//   - Port reset holds for 10 ms and SetAddress waits 2 ms, both spun on the
//     chip cycle counter (no goroutine yield during a single transfer).
//   - Enumeration uses address 1 and the first configuration; it does not
//     support multiple devices, hubs, or alternate settings.
package usbhost

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// Package error segment: 0x7B01..0x7B0F.
const (
	errNoController      = 0x7B01
	errNoChannel         = 0x7B02
	errStall             = 0x7B03
	errTransaction       = 0x7B04
	errDataToggle        = 0x7B05
	errBabble            = 0x7B06
	errBusError          = 0x7B07
	errFrameOverrun      = 0x7B08
	errInvalidDescriptor = 0x7B09
	errNoHID             = 0x7B0A
	errNoDevice          = 0x7B0B
	errTransferTooLarge  = 0x7B0C
	errNotSupported      = 0x7F00
)

// Package sentinels. Built in initSentinels, called by every entry point:
// llgo does not run package init, and a var initializer cannot execute the
// cross-package esperr.NewSentinel call.
var (
	ErrNoController      *esperr.Error
	ErrNoChannel         *esperr.Error
	ErrStall             *esperr.Error
	ErrTransaction       *esperr.Error
	ErrDataToggle        *esperr.Error
	ErrBabble            *esperr.Error
	ErrBusError          *esperr.Error
	ErrFrameOverrun      *esperr.Error
	ErrInvalidDescriptor *esperr.Error
	ErrNoHID             *esperr.Error
	ErrNoDevice          *esperr.Error
	ErrTransferTooLarge  *esperr.Error
	ErrNotSupported      *esperr.Error
	// ErrTimeout is the shared esperr timeout sentinel, re-exported so
	// callers can match timeouts inside this package's namespace.
	ErrTimeout *esperr.Error
)

// initSentinels builds the package sentinels once; every exported entry
// point calls it because llgo does not run package init, and a nil sentinel
// would turn an error return into a nil error.
func initSentinels() {
	if ErrNoController != nil {
		return
	}
	ErrNoController = esperr.NewSentinel("esp/usbhost: no DWC2 controller", errNoController, "")
	ErrNoChannel = esperr.NewSentinel("esp/usbhost: no free host channel", errNoChannel, "")
	ErrStall = esperr.NewSentinel("esp/usbhost: endpoint stalled", errStall, "")
	ErrTransaction = esperr.NewSentinel("esp/usbhost: transaction error", errTransaction, "")
	ErrDataToggle = esperr.NewSentinel("esp/usbhost: data toggle mismatch", errDataToggle, "")
	ErrBabble = esperr.NewSentinel("esp/usbhost: babble detected", errBabble, "")
	ErrBusError = esperr.NewSentinel("esp/usbhost: bus error", errBusError, "")
	ErrFrameOverrun = esperr.NewSentinel("esp/usbhost: frame overrun", errFrameOverrun, "")
	ErrInvalidDescriptor = esperr.NewSentinel("esp/usbhost: invalid descriptor", errInvalidDescriptor, "")
	ErrNoHID = esperr.NewSentinel("esp/usbhost: no HID keyboard interface", errNoHID, "")
	ErrNoDevice = esperr.NewSentinel("esp/usbhost: no device connected", errNoDevice, "")
	ErrTransferTooLarge = esperr.NewSentinel("esp/usbhost: transfer too large", errTransferTooLarge, "")
	ErrNotSupported = esperr.NewSentinel("esp/usbhost: not supported on this build", errNotSupported, "")
	ErrTimeout = esperr.ErrTimeout
}

// Speed is the negotiated USB bus speed of the connected device.
type Speed int

const (
	SpeedUnknown Speed = iota
	SpeedLow
	SpeedFull
	SpeedHigh
)

// String returns the USB speed name.
func (s Speed) String() string {
	switch s {
	case SpeedLow:
		return "low"
	case SpeedFull:
		return "full"
	case SpeedHigh:
		return "high"
	}
	return "unknown"
}

// Host is an open USB OTG host controller.
type Host struct {
	c *controller
}

// Open brings the USB OTG controller up in host mode and powers the root
// port. It returns ErrNotSupported on builds without a USB host backend
// (hosted builds and chips without the DWC2 controller).
func Open() (*Host, error) {
	initSentinels()
	c, err := openController()
	if err != nil {
		return nil, err
	}
	return &Host{c: c}, nil
}

// Close halts all channels and drops root-port power.
func (h *Host) Close() error {
	if h == nil || h.c == nil {
		return nil
	}
	return h.c.close()
}

// PortStatus returns the current root-port state.
func (h *Host) PortStatus() PortStatus {
	if h == nil || h.c == nil {
		return PortStatus{}
	}
	return h.c.portStatus()
}

// WaitConnect polls the root port until a device connects or timeout
// expires, returning ErrNoDevice on timeout.
func (h *Host) WaitConnect(timeout time.Duration) (PortStatus, error) {
	initSentinels()
	if h == nil || h.c == nil {
		return PortStatus{}, ErrNotSupported
	}
	return h.c.waitConnect(int(timeout / time.Millisecond))
}

// ResetPort issues a USB bus reset on the root port and returns the port
// status after the port enables.
func (h *Host) ResetPort() (PortStatus, error) {
	initSentinels()
	if h == nil || h.c == nil {
		return PortStatus{}, ErrNotSupported
	}
	return h.c.resetPort()
}

// Device is one enumerated USB device on the root port.
type Device struct {
	c              *controller
	Speed          Speed
	Address        uint8
	MaxPacketSize0 uint8
	Descriptor     DeviceDescriptor
	Configs        []ConfigDescriptor
	Manufacturer   string
	Product        string
	Serial         string
	pid            [32]uint32
}

// Enumerate resets the root port if needed, assigns address 1, reads the
// device, configuration and string descriptors, and selects the first
// configuration.
func (h *Host) Enumerate() (*Device, error) {
	initSentinels()
	if h == nil || h.c == nil {
		return nil, ErrNotSupported
	}
	return h.c.enumerate()
}

// Control runs a control transfer with the given setup fields and data
// buffer. The direction is taken from bmRequestType bit 7; for IN
// transfers len(data) is the maximum number of bytes to read and the
// return value is the number of bytes received.
func (d *Device) Control(bmRequestType, bRequest uint8, wValue, wIndex uint16, data []byte) (int, error) {
	initSentinels()
	if d == nil || d.c == nil {
		return 0, ErrNotSupported
	}
	if len(data) > 0xffff {
		return 0, ErrTransferTooLarge
	}
	var setup [8]byte
	setup[0] = bmRequestType
	setup[1] = bRequest
	setup[2] = byte(wValue)
	setup[3] = byte(wValue >> 8)
	setup[4] = byte(wIndex)
	setup[5] = byte(wIndex >> 8)
	setup[6] = byte(len(data))
	setup[7] = byte(len(data) >> 8)
	return d.c.controlTransfer(d.Address, uint16(d.MaxPacketSize0), d.Speed == SpeedLow, setup, data)
}

// timeoutLoops converts a duration to polling-loop iterations (each idle
// iteration waits 1 us in the baremetal backend). The result is capped so
// an absurd timeout cannot overflow the int multiply (32-bit on the
// baremetal targets).
func timeoutLoops(timeout time.Duration) int {
	const maxLoops = 1 << 30
	ms := int64(timeout / time.Millisecond)
	if ms < 1 {
		ms = 1
	}
	if ms > maxLoops/1000 {
		ms = maxLoops / 1000
	}
	return int(ms) * 1000
}

// Transfer runs a bulk or interrupt transfer on ep. For IN endpoints the
// return value is the number of bytes received; for OUT it is the number
// of bytes sent. The endpoint's data toggle is tracked across calls.
func (d *Device) Transfer(ep EndpointDescriptor, data []byte, timeout time.Duration) (int, error) {
	initSentinels()
	if d == nil || d.c == nil {
		return 0, ErrNotSupported
	}
	typ := ep.Type()
	if typ != epTypeBulk && typ != epTypeIntr {
		return 0, ErrNotSupported
	}
	if ep.Number() == 0 {
		return 0, ErrNotSupported
	}
	key := int(ep.Address & 0x0f)
	if ep.IsIn() {
		key += 16
	}
	pid := d.pid[key]
	if pid != pidData1 {
		pid = pidData0
	}
	req := &xferReq{
		devAddr: d.Address,
		epNum:   ep.Number(),
		epType:  typ,
		in:      ep.IsIn(),
		mps:     ep.MaxPacketSize,
		lspd:    d.Speed == SpeedLow,
		pid:     pid,
		data:    data,
		timeout: timeoutLoops(timeout),
	}
	if typ == epTypeIntr {
		req.periodic = true
		req.interval = int(ep.Interval)
	}
	r, err := d.c.transfer(req)
	if err != nil {
		return 0, err
	}
	if r.pid == pidData1 {
		d.pid[key] = pidData1
	} else {
		d.pid[key] = pidData0
	}
	return r.n, nil
}
