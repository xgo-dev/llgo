package flash

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/target"
)

type mockSerialPort struct {
	mu       sync.Mutex
	name     string
	mode     SerialMode
	dtrCalls []bool
	rtsCalls []bool
	dtrErr   error
	rtsErr   error
	readBuf  bytes.Buffer
	written  bytes.Buffer
	closed   bool
}

func (m *mockSerialPort) Read(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, io.EOF
	}
	return m.readBuf.Read(p)
}

func (m *mockSerialPort) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, io.ErrClosedPipe
	}
	return m.written.Write(p)
}

func (m *mockSerialPort) SetDTR(dtr bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dtrCalls = append(m.dtrCalls, dtr)
	return m.dtrErr
}

func (m *mockSerialPort) SetRTS(rts bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rtsCalls = append(m.rtsCalls, rts)
	return m.rtsErr
}

func (m *mockSerialPort) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

type mockSerialBackend struct {
	mu       sync.Mutex
	openFn   func(name string, mode SerialMode) (SerialPort, error)
	listFn   func() ([]PortInfo, error)
	opened   []*mockSerialPort
	listHits int
}

func (b *mockSerialBackend) Open(name string, mode SerialMode) (SerialPort, error) {
	b.mu.Lock()
	fn := b.openFn
	b.mu.Unlock()
	if fn != nil {
		return fn(name, mode)
	}
	p := &mockSerialPort{name: name, mode: mode}
	b.mu.Lock()
	b.opened = append(b.opened, p)
	b.mu.Unlock()
	return p, nil
}

func (b *mockSerialBackend) ListPorts() ([]PortInfo, error) {
	b.mu.Lock()
	b.listHits++
	fn := b.listFn
	b.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return nil, nil
}

func TestSelectPortByIDs(t *testing.T) {
	ports := []PortInfo{
		{Name: "/dev/cu.Bluetooth-Incoming-Port", IsUSB: false},
		{Name: "/dev/cu.usbmodem14101", IsUSB: true, VID: "303a", PID: "1001", Product: "ESP32-C3"},
		{Name: "/dev/cu.usbmodem14201", IsUSB: true, VID: "2e8a", PID: "000a", Product: "Pico"},
	}
	listFn := func() ([]PortInfo, error) { return ports, nil }

	t.Run("single_explicit_port_bypasses_enumeration", func(t *testing.T) {
		called := false
		got, err := SelectPortByIDs("/dev/ttyCUSTOM", []string{"303a:1001"}, func() ([]PortInfo, error) {
			called = true
			return nil, errors.New("should not enumerate")
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if called {
			t.Fatal("expected single explicit port not to enumerate")
		}
		if got != "/dev/ttyCUSTOM" {
			t.Fatalf("got %q, want /dev/ttyCUSTOM", got)
		}
	})

	t.Run("preferred_usb_vid_pid_match_case_insensitive", func(t *testing.T) {
		spec := &target.Spec{SerialPort: []string{"0x303A:1001"}}
		got, err := SelectPortWith(spec, "", listFn)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "/dev/cu.usbmodem14101" {
			t.Fatalf("got %q, want /dev/cu.usbmodem14101", got)
		}
	})

	t.Run("comma_candidates_prefer_matching_usb", func(t *testing.T) {
		got, err := SelectPortByIDs("/dev/cu.usbmodem14201, /dev/cu.usbmodem14101", []string{"303a:1001"}, listFn)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "/dev/cu.usbmodem14101" {
			t.Fatalf("got %q, want /dev/cu.usbmodem14101", got)
		}
	})

	t.Run("comma_candidates_fallback_to_non_usb", func(t *testing.T) {
		got, err := SelectPortByIDs("/dev/cu.missing,/dev/cu.Bluetooth-Incoming-Port", nil, listFn)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "/dev/cu.Bluetooth-Incoming-Port" {
			t.Fatalf("got %q, want /dev/cu.Bluetooth-Incoming-Port", got)
		}
	})

	t.Run("comma_candidates_none_exist", func(t *testing.T) {
		_, err := SelectPortByIDs("/dev/ttyA,/dev/ttyB", nil, listFn)
		if !errors.Is(err, ErrPortNotFound) {
			t.Fatalf("expected ErrPortNotFound, got %v", err)
		}
	})

	t.Run("ambiguous_multiple_matching_usb", func(t *testing.T) {
		dup := func() ([]PortInfo, error) {
			return []PortInfo{
				{Name: "/dev/ttyACM0", IsUSB: true, VID: "2341", PID: "0043"},
				{Name: "/dev/ttyACM1", IsUSB: true, VID: "2341", PID: "0043"},
			}, nil
		}
		_, err := SelectPortByIDs("", []string{"2341:0043"}, dup)
		if err == nil || !strings.Contains(err.Error(), "multiple matching") {
			t.Fatalf("expected multiple matching error, got %v", err)
		}
	})

	t.Run("no_matching_usb_lists_available", func(t *testing.T) {
		_, err := SelectPortByIDs("", []string{"239a:802b"}, listFn)
		if !errors.Is(err, ErrPortNotFound) {
			t.Fatalf("expected ErrPortNotFound, got %v", err)
		}
		if !strings.Contains(err.Error(), "/dev/cu.usbmodem14101") {
			t.Fatalf("expected available ports in error, got %v", err)
		}
	})

	t.Run("no_filter_single_usb_port", func(t *testing.T) {
		single := func() ([]PortInfo, error) {
			return []PortInfo{
				{Name: "/dev/cu.Bluetooth-Incoming-Port", IsUSB: false},
				{Name: "/dev/cu.usbserial-0001", IsUSB: true, VID: "10c4", PID: "ea60"},
			}, nil
		}
		got, err := SelectPortByIDs("", nil, single)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "/dev/cu.usbserial-0001" {
			t.Fatalf("got %q, want /dev/cu.usbserial-0001", got)
		}
	})

	t.Run("no_filter_multiple_usb_ports_ambiguous", func(t *testing.T) {
		_, err := SelectPortByIDs("", nil, listFn)
		if err == nil || !strings.Contains(err.Error(), "multiple serial ports") {
			t.Fatalf("expected ambiguous error, got %v", err)
		}
	})

	t.Run("no_ports_available", func(t *testing.T) {
		_, err := SelectPortByIDs("", nil, func() ([]PortInfo, error) { return nil, nil })
		if !errors.Is(err, ErrPortNotFound) {
			t.Fatalf("expected ErrPortNotFound, got %v", err)
		}
	})

	t.Run("malformed_vid_pid", func(t *testing.T) {
		for _, bad := range []string{"invalid", "zzzz:1001", "303a:zzzz", "303a:", ":1001"} {
			if _, err := SelectPortByIDs("", []string{bad}, listFn); err == nil {
				t.Fatalf("expected error for malformed USB ID %q", bad)
			}
		}
	})
}

func TestParseDarwinIORegPlist(t *testing.T) {
	const samplePlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<array>
  <dict>
    <key>IOObjectClass</key><string>IOUSBHostDevice</string>
    <key>idVendor</key><integer>12346</integer>
    <key>idProduct</key><integer>4097</integer>
    <key>USB Serial Number</key><string>EC:DA:3B:00:11:22</string>
    <key>USB Product Name</key><string>USB JTAG/serial debug unit</string>
    <key>IORegistryEntryChildren</key>
    <array>
      <dict>
        <key>IOObjectClass</key><string>IOUSBHostInterface</string>
        <key>IORegistryEntryChildren</key>
        <array>
          <dict>
            <key>IOObjectClass</key><string>IOSerialBSDClient</string>
            <key>IOCalloutDevice</key><string>/dev/cu.usbmodem14101</string>
          </dict>
        </array>
      </dict>
    </array>
  </dict>
  <dict>
    <key>IOObjectClass</key><string>IOUSBHostDevice</string>
    <key>idVendor</key><integer>1027</integer>
    <key>idProduct</key><integer>24577</integer>
    <key>kUSBSerialNumberString</key><string>FT123456</string>
    <key>kUSBProductString</key><string>FT232R USB UART</string>
    <key>IORegistryEntryChildren</key>
    <array>
      <dict>
        <key>IOCalloutDevice</key><string>/dev/cu.usbserial-FT123456</string>
      </dict>
    </array>
  </dict>
  <dict>
    <key>IOObjectClass</key><string>IOUSBHostDevice</string>
    <key>idVendor</key><integer>1452</integer>
    <key>idProduct</key><integer>4776</integer>
    <key>USB Product Name</key><string>NonSerialAccessory</string>
  </dict>
</array>
</plist>`

	ports, err := parseDarwinIORegPlist([]byte(samplePlist))
	if err != nil {
		t.Fatalf("parseDarwinIORegPlist failed: %v", err)
	}
	if len(ports) != 2 {
		t.Fatalf("got %d ports, want 2: %+v", len(ports), ports)
	}

	p0 := ports[0]
	if p0.Name != "/dev/cu.usbmodem14101" || !p0.IsUSB || p0.VID != "303a" || p0.PID != "1001" ||
		p0.SerialNumber != "EC:DA:3B:00:11:22" || p0.Product != "USB JTAG/serial debug unit" {
		t.Fatalf("unexpected port[0]: %+v", p0)
	}

	p1 := ports[1]
	if p1.Name != "/dev/cu.usbserial-FT123456" || !p1.IsUSB || p1.VID != "0403" || p1.PID != "6001" ||
		p1.SerialNumber != "FT123456" || p1.Product != "FT232R USB UART" {
		t.Fatalf("unexpected port[1]: %+v", p1)
	}

	if empty, err := parseDarwinIORegPlist(nil); err != nil || len(empty) != 0 {
		t.Fatalf("expected empty result for nil input, got (%+v, %v)", empty, err)
	}
	if _, err := parseDarwinIORegPlist([]byte("<plist><dict><key>x</key><string>unclosed")); err == nil {
		t.Fatal("expected parse error for malformed XML")
	}
}

func TestDiscoverLinuxSysfsPorts(t *testing.T) {
	root := t.TempDir()
	sysClass := filepath.Join(root, "sys", "class", "tty")
	devDir := filepath.Join(root, "dev")
	mustMkdir := func(p string) {
		t.Helper()
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}
	mustWrite := func(p, data string) {
		t.Helper()
		mustMkdir(filepath.Dir(p))
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	// 1. Virtual console tty0 without device dir (must be skipped).
	mustMkdir(filepath.Join(sysClass, "tty0"))
	mustWrite(filepath.Join(devDir, "tty0"), "")

	// 2. USB CDC ACM device ttyACM0 with parent idVendor/idProduct.
	// Windows forbids ':' in directory names, so use a Windows-safe interface name there.
	ifaceName := "1-2:1.0"
	if runtime.GOOS == "windows" {
		ifaceName = "1-2_1.0"
	}
	usbDev := filepath.Join(root, "sys", "devices", "pci0", "usb1", "1-2")
	usbIface := filepath.Join(usbDev, ifaceName)
	mustWrite(filepath.Join(usbDev, "idVendor"), "2e8a\n")
	mustWrite(filepath.Join(usbDev, "idProduct"), "000a\n")
	mustWrite(filepath.Join(usbDev, "serial"), "E660583883\n")
	mustWrite(filepath.Join(usbDev, "product"), "Pico\n")
	mustMkdir(usbIface)
	mustMkdir(filepath.Join(sysClass, "ttyACM0"))
	mustWrite(filepath.Join(devDir, "ttyACM0"), "")

	// Use symlink where supported; on Windows without symlink privileges, fall
	// back to an in-place directory hierarchy so the walk logic is still tested.
	if err := os.Symlink(usbIface, filepath.Join(sysClass, "ttyACM0", "device")); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatalf("symlink ttyACM0: %v", err)
		}
		mustWrite(filepath.Join(sysClass, "ttyACM0", "device", "idVendor"), "2e8a\n")
		mustWrite(filepath.Join(sysClass, "ttyACM0", "device", "idProduct"), "000a\n")
		mustWrite(filepath.Join(sysClass, "ttyACM0", "device", "serial"), "E660583883\n")
		mustWrite(filepath.Join(sysClass, "ttyACM0", "device", "product"), "Pico\n")
	}

	// 3. Real platform UART ttyS0 with driver (included, IsUSB=false).
	mustMkdir(filepath.Join(sysClass, "ttyS0", "device", "driver"))
	mustWrite(filepath.Join(devDir, "ttyS0"), "")

	// 4. Unbound phantom platform UART ttyS1 without driver (skipped).
	mustMkdir(filepath.Join(sysClass, "ttyS1", "device"))
	mustWrite(filepath.Join(devDir, "ttyS1"), "")

	ports, err := discoverLinuxSysfsPorts(sysClass, devDir)
	if err != nil {
		t.Fatalf("discoverLinuxSysfsPorts failed: %v", err)
	}
	if len(ports) != 2 {
		t.Fatalf("got %d ports, want 2: %+v", len(ports), ports)
	}

	wantACM := filepath.Join(devDir, "ttyACM0")
	wantS0 := filepath.Join(devDir, "ttyS0")
	if ports[0].Name != wantACM || !ports[0].IsUSB || ports[0].VID != "2e8a" || ports[0].PID != "000a" ||
		ports[0].SerialNumber != "E660583883" || ports[0].Product != "Pico" {
		t.Fatalf("unexpected ports[0]: %+v", ports[0])
	}
	if ports[1].Name != wantS0 || ports[1].IsUSB {
		t.Fatalf("unexpected ports[1]: %+v", ports[1])
	}
}

func TestWindowsSerialHelpers(t *testing.T) {
	cases := []struct {
		in      string
		wantVID string
		wantPID string
		wantOK  bool
	}{
		{`VID_303A&PID_1001&MI_00`, "303a", "1001", true},
		{`USB\VID_2341&PID_0043`, "2341", "0043", true},
		{`FTDIBUS\VID_0403+PID_6001+A50285BI`, "0403", "6001", true},
		{`VID_123&PID_0043`, "", "", false},
		{`ROOT_HUB30`, "", "", false},
	}
	for _, tc := range cases {
		vid, pid, ok := parseWindowsUSBDeviceID(tc.in)
		if ok != tc.wantOK || vid != tc.wantVID || pid != tc.wantPID {
			t.Errorf("parseWindowsUSBDeviceID(%q) = (%q,%q,%v), want (%q,%q,%v)",
				tc.in, vid, pid, ok, tc.wantVID, tc.wantPID, tc.wantOK)
		}
	}

	pathCases := [][2]string{
		{"COM3", `\\.\COM3`},
		{"com12", `\\.\COM12`},
		{`\\.\COM7`, `\\.\COM7`},
		{"/dev/ttyACM0", "/dev/ttyACM0"},
	}
	for _, tc := range pathCases {
		if got := normalizeWindowsPortPath(tc[0]); got != tc[1] {
			t.Errorf("normalizeWindowsPortPath(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}

	if !isLikelyDarwinUSBSerialName("/dev/cu.usbmodem14101") || !isLikelyDarwinUSBSerialName("/dev/cu.SLAB_USBtoUART") {
		t.Fatal("expected USB serial names to be recognized")
	}
	if isLikelyDarwinUSBSerialName("/dev/cu.Bluetooth-Incoming-Port") {
		t.Fatal("Bluetooth port must not be classified as USB serial")
	}
}

func TestTouchSerialPortAt1200Bps(t *testing.T) {
	t.Run("opens_1200_clears_dtr_and_closes", func(t *testing.T) {
		var opened *mockSerialPort
		be := &mockSerialBackend{
			openFn: func(name string, mode SerialMode) (SerialPort, error) {
				opened = &mockSerialPort{name: name, mode: mode}
				return opened, nil
			},
		}
		if err := touchSerialPortAt1200Bps(context.Background(), be, "linux", time.Millisecond, "/dev/ttyACM0"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if opened == nil || opened.mode.BaudRate != 1200 || len(opened.dtrCalls) != 1 || opened.dtrCalls[0] || !opened.closed {
			t.Fatalf("unexpected serial interaction: %+v", opened)
		}
	})

	t.Run("retries_transient_error_then_succeeds", func(t *testing.T) {
		attempts := 0
		be := &mockSerialBackend{
			openFn: func(name string, mode SerialMode) (SerialPort, error) {
				attempts++
				if attempts < 3 {
					return nil, &PortError{Code: PortErrorPortBusy, Err: errors.New("busy")}
				}
				return &mockSerialPort{name: name, mode: mode}, nil
			},
		}
		if err := touchSerialPortAt1200Bps(context.Background(), be, "darwin", time.Millisecond, "/dev/cu.usbmodem1"); err != nil {
			t.Fatalf("expected retry success, got %v", err)
		}
		if attempts != 3 {
			t.Fatalf("got %d attempts, want 3", attempts)
		}
	})

	t.Run("windows_invalid_serial_port_is_bootloader_transition", func(t *testing.T) {
		be := &mockSerialBackend{
			openFn: func(name string, mode SerialMode) (SerialPort, error) {
				return nil, &PortError{Code: PortErrorInvalidSerialPort, Err: errors.New("file not found")}
			},
		}
		if err := touchSerialPortAt1200Bps(context.Background(), be, "windows", time.Millisecond, "COM5"); err != nil {
			t.Fatalf("expected nil on Windows InvalidSerialPort transition, got %v", err)
		}
	})

	t.Run("dtr_disconnect_treated_as_success", func(t *testing.T) {
		be := &mockSerialBackend{
			openFn: func(name string, mode SerialMode) (SerialPort, error) {
				return &mockSerialPort{
					name:   name,
					mode:   mode,
					dtrErr: &PortError{Code: PortErrorInvalidSerialPort, Err: errors.New("enxio")},
				}, nil
			},
		}
		if err := touchSerialPortAt1200Bps(context.Background(), be, "linux", time.Millisecond, "/dev/ttyACM0"); err != nil {
			t.Fatalf("expected nil when endpoint drops during SetDTR, got %v", err)
		}
	})

	t.Run("context_cancellation_aborts_retries", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		be := &mockSerialBackend{}
		if err := touchSerialPortAt1200Bps(ctx, be, "linux", time.Second, "/dev/ttyACM0"); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}
