// Package flash implements embedded board flashing (command, OpenOCD,
// mass-storage device, and Black Magic Probe) and pure-Go serial port
// discovery, configuration, and 1200-bps bootloader touch-reset.
package flash

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/target"
)

// Parity selects serial port parity bit checking.
type Parity uint8

const (
	NoParity Parity = iota
	OddParity
	EvenParity
)

// StopBits selects the number of serial stop bits.
type StopBits uint8

const (
	OneStopBit StopBits = iota
	TwoStopBits
)

// SerialMode configures serial port line parameters.
type SerialMode struct {
	BaudRate int      // Defaults to 115200 when zero.
	DataBits int      // 5, 6, 7, or 8; defaults to 8 when zero.
	Parity   Parity   // Defaults to NoParity.
	StopBits StopBits // Defaults to OneStopBit.
}

func (m SerialMode) withDefaults() SerialMode {
	if m.BaudRate <= 0 {
		m.BaudRate = 115200
	}
	if m.DataBits == 0 {
		m.DataBits = 8
	}
	return m
}

// PortInfo describes a discovered host serial port.
type PortInfo struct {
	Name         string // OS device path or COM name (e.g. /dev/cu.usbmodem101, /dev/ttyACM0, COM3).
	IsUSB        bool   // True when backed by a USB serial bridge or CDC ACM device.
	VID          string // Lowercase 4-digit hex USB vendor ID when known.
	PID          string // Lowercase 4-digit hex USB product ID when known.
	SerialNumber string // Optional USB serial string.
	Product      string // Optional human-readable product description.
}

// SerialPort is an open bidirectional serial connection with modem-control lines.
type SerialPort interface {
	io.ReadWriteCloser
	SetDTR(dtr bool) error
	SetRTS(rts bool) error
}

// SerialBackend abstracts host serial port opening and enumeration so callers
// and tests can inject deterministic mock ports without hardware.
type SerialBackend interface {
	Open(name string, mode SerialMode) (SerialPort, error)
	ListPorts() ([]PortInfo, error)
}

// PortErrorCode categorizes platform serial port failures.
type PortErrorCode int

const (
	PortErrorOther PortErrorCode = iota
	PortErrorInvalidSerialPort
	PortErrorPortBusy
	PortErrorPermissionDenied
	PortErrorUnsupported
)

// PortError wraps a platform serial error with a portable error code.
type PortError struct {
	Code PortErrorCode
	Err  error
}

func (e *PortError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	switch e.Code {
	case PortErrorInvalidSerialPort:
		return "invalid serial port"
	case PortErrorPortBusy:
		return "serial port busy"
	case PortErrorPermissionDenied:
		return "serial port permission denied"
	case PortErrorUnsupported:
		return "serial port unsupported on this OS"
	default:
		return "serial port error"
	}
}

func (e *PortError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

var (
	// ErrPortNotFound is returned when no matching serial port can be located.
	ErrPortNotFound = errors.New("flash: serial port not found")
	// ErrUnsupportedOS is returned when native serial operations are unsupported on runtime.GOOS.
	ErrUnsupportedOS = errors.New("flash: serial port operation unsupported on this OS")
)

type osSerialBackend struct{}

func (osSerialBackend) Open(name string, mode SerialMode) (SerialPort, error) {
	return openSerial(name, mode.withDefaults())
}

func (osSerialBackend) ListPorts() ([]PortInfo, error) {
	return listSerialPorts()
}

// DefaultSerialBackend returns the native pure-Go OS serial port backend.
func DefaultSerialBackend() SerialBackend {
	return osSerialBackend{}
}

// OpenSerial opens a host serial port using the native pure-Go OS backend.
func OpenSerial(name string, mode SerialMode) (SerialPort, error) {
	return DefaultSerialBackend().Open(name, mode)
}

// ListSerialPorts enumerates host serial ports using the native pure-Go OS backend.
func ListSerialPorts() ([]PortInfo, error) {
	return DefaultSerialBackend().ListPorts()
}

// SelectPort chooses the target serial port for spec and an optional user
// requested port specification (single path or comma-separated candidates).
func SelectPort(spec *target.Spec, requested string) (string, error) {
	return SelectPortWith(spec, requested, ListSerialPorts)
}

// SelectPortWith chooses a serial port using a custom port listing function.
func SelectPortWith(spec *target.Spec, requested string, listPorts func() ([]PortInfo, error)) (string, error) {
	var usbIDs []string
	if spec != nil {
		usbIDs = spec.SerialPort
	}
	return SelectPortByIDs(requested, usbIDs, listPorts)
}

// SelectPortByIDs resolves a serial port from an optional comma-separated
// requested port list and preferred "vid:pid" USB interface identifiers.
func SelectPortByIDs(requested string, usbInterfaces []string, listPorts func() ([]PortInfo, error)) (string, error) {
	candidates := splitPortCandidates(requested)
	if len(candidates) == 1 {
		return candidates[0], nil
	}

	preferredIDs, err := parseUSBInterfaceList(usbInterfaces)
	if err != nil {
		return "", err
	}

	if listPorts == nil {
		listPorts = ListSerialPorts
	}
	portsList, err := listPorts()
	if err != nil {
		return "", err
	}

	var primaryPorts []string
	var secondaryPorts []string
	var allNames []string
	for _, p := range portsList {
		if p.Name == "" {
			continue
		}
		allNames = append(allNames, p.Name)
		if !p.IsUSB {
			continue
		}
		if matchesPreferredUSB(p, preferredIDs) {
			primaryPorts = append(primaryPorts, p.Name)
			continue
		}
		secondaryPorts = append(secondaryPorts, p.Name)
	}

	// If explicit comma-separated candidates were provided, match them in caller
	// order against preferred USB ports first, then other USB ports, then all.
	if len(candidates) > 1 {
		for _, pool := range [][]string{primaryPorts, secondaryPorts, allNames} {
			for _, cand := range candidates {
				if slices.Contains(pool, cand) {
					return cand, nil
				}
			}
		}
		if len(allNames) == 0 {
			return "", fmt.Errorf("%w: none of [%s] found (no serial ports available)", ErrPortNotFound, strings.Join(candidates, ", "))
		}
		return "", fmt.Errorf("%w: none of [%s] exist, available ports: %s", ErrPortNotFound, strings.Join(candidates, ", "), strings.Join(allNames, ", "))
	}

	if len(primaryPorts) == 1 {
		return primaryPorts[0], nil
	}
	if len(primaryPorts) > 1 {
		return "", fmt.Errorf("multiple matching serial ports available - specify -port, available ports: %s", strings.Join(primaryPorts, ", "))
	}

	if len(secondaryPorts) == 0 {
		if len(allNames) == 1 && len(preferredIDs) == 0 {
			return allNames[0], nil
		}
		if len(allNames) > 0 && len(preferredIDs) == 0 {
			return "", fmt.Errorf("multiple serial ports available - specify -port, available ports: %s", strings.Join(allNames, ", "))
		}
		return "", fmt.Errorf("%w: no serial ports available", ErrPortNotFound)
	}

	if len(preferredIDs) > 0 {
		return "", fmt.Errorf("%w: no matching USB device (%s) - specify -port, available ports: %s",
			ErrPortNotFound, strings.Join(usbInterfaces, ", "), strings.Join(secondaryPorts, ", "))
	}
	if len(secondaryPorts) == 1 {
		return secondaryPorts[0], nil
	}
	return "", fmt.Errorf("multiple serial ports available - specify -port, available ports: %s", strings.Join(secondaryPorts, ", "))
}

func splitPortCandidates(requested string) []string {
	var out []string
	for _, part := range strings.Split(requested, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func parseUSBInterfaceList(usbInterfaces []string) ([][2]uint16, error) {
	if len(usbInterfaces) == 0 {
		return nil, nil
	}
	ids := make([][2]uint16, 0, len(usbInterfaces))
	for _, s := range usbInterfaces {
		vid, pid, err := parseUSBInterfaceSpec(s)
		if err != nil {
			return nil, err
		}
		ids = append(ids, [2]uint16{vid, pid})
	}
	return ids, nil
}

func matchesPreferredUSB(p PortInfo, preferredIDs [][2]uint16) bool {
	if len(preferredIDs) == 0 || p.VID == "" || p.PID == "" {
		return false
	}
	vid, err1 := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(p.VID)), "0x"), 16, 16)
	pid, err2 := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(p.PID)), "0x"), 16, 16)
	if err1 != nil || err2 != nil {
		return false
	}
	for _, id := range preferredIDs {
		if uint16(vid) == id[0] && uint16(pid) == id[1] {
			return true
		}
	}
	return false
}

// TouchSerialPortAt1200Bps opens port at 1200 baud and deasserts DTR to trigger
// USB CDC bootloader reset on Arduino, SAMD, RP2040, and compatible boards.
func TouchSerialPortAt1200Bps(port string) error {
	return touchSerialPortAt1200Bps(context.Background(), DefaultSerialBackend(), runtime.GOOS, time.Second, port)
}

func touchSerialPortAt1200Bps(ctx context.Context, backend SerialBackend, goos string, retryDelay time.Duration, port string) error {
	if backend == nil {
		backend = DefaultSerialBackend()
	}
	if retryDelay <= 0 {
		retryDelay = time.Second
	}
	const retryCount = 3
	var lastErr error
	for i := range retryCount {
		if err := ctx.Err(); err != nil {
			return err
		}
		p, err := backend.Open(port, SerialMode{BaudRate: 1200})
		if err != nil {
			if goos == "windows" {
				var pe *PortError
				if errors.As(err, &pe) && pe.Code == PortErrorInvalidSerialPort {
					// On Windows the COM port can disappear immediately during
					// transition into the USB bootloader.
					return nil
				}
			}
			lastErr = err
			if i+1 < retryCount {
				if err := sleepContext(ctx, retryDelay); err != nil {
					return err
				}
			}
			continue
		}
		dtrErr := p.SetDTR(false)
		closeErr := p.Close()
		if dtrErr != nil {
			// Some CDC bootloaders drop the USB endpoint the instant 1200 baud
			// is configured, before SetDTR completes; treat disconnect as OK.
			var pe *PortError
			if errors.As(dtrErr, &pe) && pe.Code == PortErrorInvalidSerialPort {
				return nil
			}
			return fmt.Errorf("set DTR false on %s: %w", port, dtrErr)
		}
		_ = closeErr
		return nil
	}
	return fmt.Errorf("opening port %s at 1200 bps: %w", port, lastErr)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
