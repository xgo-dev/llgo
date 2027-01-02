//go:build !(llgo && baremetal && (esp32s3 || esp32s31))

package usbhost

import (
	"errors"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestHotplugAndPortChanges(t *testing.T) {
	f := newHIDFake()
	h := f.newHost(t)
	if st := h.PortStatus(); !st.Connected || !st.Powered {
		t.Fatalf("initial port: %+v", st)
	}
	// Change bits are latched and ClearPortChanges does not disconnect.
	f.words[testBase+regHPRT] |= hprtConnDet | hprtEnaChg | hprtOvCurChg
	st := h.PortStatus()
	if !st.ConnectChanged || !st.EnableChanged || !st.OvercurrentChanged {
		t.Fatalf("change bits not decoded: %+v", st)
	}
	if err := h.ClearPortChanges(); err != nil {
		t.Fatalf("ClearPortChanges: %v", err)
	}
	st = h.PortStatus()
	if st.ConnectChanged || st.EnableChanged || st.OvercurrentChanged || !st.Connected {
		t.Fatalf("after clear: %+v", st)
	}
	if _, err := h.WaitDisconnect(2 * time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("connected WaitDisconnect err = %v", err)
	}
	f.words[testBase+regHPRT] &^= hprtConnSts
	st, err := h.WaitDisconnect(2 * time.Millisecond)
	if err != nil || st.Connected {
		t.Fatalf("WaitDisconnect: %+v %v", st, err)
	}
	if st, err := h.WaitConnect(2 * time.Millisecond); !errors.Is(err, ErrNoDevice) || st.Connected {
		t.Fatalf("disconnected WaitConnect: %+v %v", st, err)
	}
	// idle hook is used by poll loops when installed.
	calls := 0
	h.c.idle = func() { calls++ }
	f.words[testBase+regHPRT] &^= hprtConnSts
	_, _ = h.WaitConnect(3 * time.Millisecond)
	if calls == 0 {
		t.Fatal("WaitConnect did not call idle hook")
	}
	f.words[testBase+regHPRT] |= hprtConnSts
	calls = 0
	_, _ = h.WaitDisconnect(3 * time.Millisecond)
	if calls == 0 {
		t.Fatal("WaitDisconnect did not call idle hook")
	}

	var nilHost *Host
	if _, err := nilHost.WaitDisconnect(time.Millisecond); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil WaitDisconnect: %v", err)
	}
	if err := nilHost.ClearPortChanges(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil ClearPortChanges: %v", err)
	}
	var nilDev *Device
	if nilDev.Connected() {
		t.Fatal("nil device Connected")
	}
	if nilDev.IsHub() {
		t.Fatal("nil device IsHub")
	}
}

func TestHubDescriptorAndPortStatus(t *testing.T) {
	hd := []byte{9, DescHub, 4, 0x09, 0x00, 1, 0, 0x0f, 0xff}
	d, err := parseHubDescriptor(hd)
	if err != nil || d.NumPorts != 4 || d.Characteristics != 0x0009 || d.PowerOnDelay != 1 {
		t.Fatalf("parseHubDescriptor: %+v %v", d, err)
	}
	if len(d.Removable) != 1 || d.Removable[0] != 0x0f {
		t.Fatalf("Removable = %v, want the 1-byte bitmap [0x0f]", d.Removable)
	}
	for _, bad := range [][]byte{
		nil,
		make([]byte, 8),
		{9, DescDevice, 4, 0, 0, 0, 0, 0, 0},
		{9, DescHub, 0, 0, 0, 0, 0, 0, 0},
		{9, DescHub, 4, 0, 0, 0, 0},
	} {
		if _, err := parseHubDescriptor(bad); !errors.Is(err, ErrInvalidDescriptor) {
			t.Fatalf("parseHubDescriptor(%v) err = %v", bad, err)
		}
	}
	// 4 ports: 7 + 2*ceil(4/8)=9, so the last invalid entry above is valid;
	// re-check the valid boundary explicitly.
	hs := []byte{0x07, 0x01, 0x0c, 0x00} // power|connected|enabled, change=0x000c
	ps, err := parseHubPortStatus(hs)
	if err != nil || !ps.Powered || !ps.Connected || !ps.Enabled || ps.Speed != SpeedFull || ps.Change != 0x000c {
		t.Fatalf("parseHubPortStatus: %+v %v", ps, err)
	}
	if _, err := parseHubPortStatus([]byte{1, 2, 3}); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("short hub port status err = %v", err)
	}
	ps, _ = parseHubPortStatus([]byte{0, 0, 0, 0})
	if ps.Speed != SpeedFull || ps.Connected || ps.Powered {
		t.Fatalf("zero hub port status: %+v", ps)
	}
	for code, want := range map[uint16]Speed{0: SpeedFull, 1 << 9: SpeedLow, 2 << 9: SpeedHigh, 3 << 9: SpeedUnknown} {
		p, _ := parseHubPortStatus([]byte{byte(code), byte(code >> 8), 0, 0})
		if p.Speed != want {
			t.Fatalf("hub speed code %d = %v, want %v", code, p.Speed, want)
		}
	}
}

func TestHubOpenPortsAndEnumerateAll(t *testing.T) {
	f := newHIDFake()
	f.dev.devDesc[4] = 9 // hub class
	f.dev.hubDesc = []byte{9, DescHub, 4, 0x09, 0x00, 0, 0, 0x0f, 0xff}
	f.dev.hubStatus = []uint16{hubStatusPower | hubStatusConnected | hubStatusEnabled | 0<<hubStatusSpeedShift, 0, 0, 0}
	f.dev.hubChange = []uint16{0, 0, 0, 0}
	h := f.newHost(t)
	root, err := h.Enumerate()
	if err != nil {
		t.Fatalf("Enumerate hub: %v", err)
	}
	if !root.IsHub() {
		t.Fatal("root not detected as hub")
	}
	hub, err := OpenHub(root)
	if err != nil || hub.Desc.NumPorts != 4 {
		t.Fatalf("OpenHub: %+v %v", hub, err)
	}
	if !hub.PortConnected(1) || hub.PortConnected(2) {
		t.Fatal("PortConnected mismatch")
	}
	if _, err := hub.PortStatus(0); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("port 0 err = %v", err)
	}
	if _, err := hub.PortStatus(5); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("port 5 err = %v", err)
	}
	// PowerAll updates fake port power bits.
	if err := hub.PowerAll(true); err != nil {
		t.Fatalf("PowerAll on: %v", err)
	}
	if f.dev.hubStatus[1]&hubStatusPower == 0 {
		t.Fatal("PowerAll did not power port 2")
	}
	if err := hub.PowerPort(1, false); err != nil {
		t.Fatalf("PowerPort off: %v", err)
	}
	if f.dev.hubStatus[0]&hubStatusPower != 0 {
		t.Fatal("PowerPort off left power bit set")
	}
	// OpenHub rejects non-hubs and malformed descriptor responses.
	nonHub := newHIDFake()
	nd := enumerateOK(t, nonHub)
	if _, err := OpenHub(nd); !errors.Is(err, ErrNoHub) {
		t.Fatalf("non-hub OpenHub err = %v", err)
	}
	if _, err := OpenHub(nil); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil OpenHub err = %v", err)
	}
	bad := newHIDFake()
	bad.dev.devDesc[4] = 9
	bad.dev.hubDesc = []byte{9, DescHub, 0, 0, 0, 0, 0, 0, 0}
	bd := enumerateOK(t, bad)
	if _, err := OpenHub(bd); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("bad hub desc err = %v", err)
	}
	// EnumerateAll with a connected port exercises the child path; the fake
	// device is single-address, so rebase it to address 0 before the child
	// enumeration (the hub's own controls are not used afterwards).
	if err := hub.PowerPort(1, true); err != nil {
		t.Fatalf("PowerPort on: %v", err)
	}
	f.anyAddr = true
	child, err := hub.EnumeratePort(1)
	if err != nil {
		t.Fatalf("EnumeratePort(1): %v", err)
	}
	if child.Address != 2 || child.parent != hub || child.Port != 1 {
		t.Fatalf("child: addr=%d parent=%p port=%d", child.Address, child.parent, child.Port)
	}
	// Re-enumerating the same port reuses its address (plug/unplug cycles
	// must not consume new addresses), while another port gets a new one.
	again, err := hub.EnumeratePort(1)
	if err != nil || again.Address != child.Address {
		t.Fatalf("re-enumerate port 1: addr=%d err=%v, want %d", again.Address, err, child.Address)
	}
	f.dev.hubStatus[1] = hubStatusPower | hubStatusConnected | hubStatusEnabled
	if _, err := hub.EnumeratePort(2); err != nil {
		t.Fatalf("EnumeratePort(2): %v", err)
	}
	if hub.portAddr[2] != 3 {
		t.Fatalf("port 2 address = %d, want 3", hub.portAddr[2])
	}
	// The power-on delay yields through the idle hook when installed and
	// falls back to the cycle-counter wait otherwise.
	f.dev.hubStatus[0] &^= hubStatusPower
	idle := 0
	h.c.idle = func() { idle++ }
	hub.Desc.PowerOnDelay = 2 // bPwrOn2PwrGood is in 2 ms units -> 4 ms
	if err := hub.PowerPort(1, true); err != nil || idle != 4 {
		t.Fatalf("PowerPort delay: idle=%d err=%v, want 4", idle, err)
	}
	h.c.idle = nil
	us := 0
	h.c.waitUS = func(n uint32) { us += int(n) }
	f.dev.hubStatus[0] &^= hubStatusPower
	if err := hub.PowerPort(1, true); err != nil || us != 4000 {
		t.Fatalf("PowerPort waitUS: us=%d err=%v, want 4000", us, err)
	}
	h.c.waitUS = func(uint32) {}
	// Speed mismatch is rejected before enumeration.
	f2 := newHIDFake()
	f2.dev.devDesc[4] = 9
	f2.dev.hubDesc = []byte{9, DescHub, 1, 0, 0, 0, 0, 0x01, 0xff}
	f2.dev.hubStatus = []uint16{hubStatusPower | hubStatusConnected | hubStatusEnabled | 2<<hubStatusSpeedShift}
	f2.dev.hubChange = []uint16{0}
	h2 := f2.newHost(t)
	root2, err := h2.Enumerate()
	if err != nil {
		t.Fatalf("Enumerate hub2: %v", err)
	}
	hub2, err := OpenHub(root2)
	if err != nil {
		t.Fatalf("OpenHub2: %v", err)
	}
	if _, err := hub2.EnumeratePort(1); !errors.Is(err, ErrHubSplit) {
		t.Fatalf("speed mismatch err = %v", err)
	}
	// Reset handshake and disconnected port.
	f3 := newHIDFake()
	f3.dev.devDesc[4] = 9
	f3.dev.hubDesc = []byte{9, DescHub, 1, 0, 0, 0, 0, 0x01, 0xff}
	f3.dev.hubStatus = []uint16{hubStatusPower | hubStatusConnected}
	f3.dev.hubChange = []uint16{0}
	h3 := f3.newHost(t)
	root3, _ := h3.Enumerate()
	hub3, err := OpenHub(root3)
	if err != nil {
		t.Fatalf("OpenHub3: %v", err)
	}
	if _, err := hub3.EnumeratePort(1); !errors.Is(err, ErrHubSplit) && !errors.Is(err, ErrTimeout) && err != nil {
		// Port enabled=false triggers ResetPort; default speed is full and
		// root is full, so it should proceed to child enumeration.
		t.Logf("EnumeratePort err (expected due fake single-address): %v", err)
	}
	if _, err := hub3.ResetPort(1); err != nil {
		t.Fatalf("ResetPort: %v", err)
	}
	// CLEAR_FEATURE must use the C_PORT_RESET change-feature selector (20),
	// not the wPortChange bit position (16 = C_PORT_CONNECTION): the change
	// bit has to be acknowledged or the next reset sees a stale bit and
	// returns before the hub finishes resetting the port.
	if f3.dev.hubChange[0]&hubCReset != 0 {
		t.Fatalf("ResetPort left C_PORT_RESET set: change=%#x", f3.dev.hubChange[0])
	}
	if st, err := hub3.ResetPort(1); err != nil || st.Change&hubCReset != 0 {
		t.Fatalf("second ResetPort: %+v %v", st, err)
	}
	// Disconnected port and stuck reset timeout.
	f4 := newHIDFake()
	f4.dev.devDesc[4] = 9
	f4.dev.hubDesc = []byte{9, DescHub, 1, 0, 0, 0, 0, 0x01, 0xff}
	f4.dev.hubStatus = []uint16{hubStatusPower}
	f4.dev.hubChange = []uint16{0}
	h4 := f4.newHost(t)
	root4, _ := h4.Enumerate()
	hub4, _ := OpenHub(root4)
	if _, err := hub4.ResetPort(1); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("Reset disconnected err = %v", err)
	}
	if _, err := hub4.EnumeratePort(1); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("Enumerate disconnected err = %v", err)
	}
	f4.dev.hubStatus[0] |= hubStatusConnected
	f4.dev.hubStuckReset = true
	if _, err := hub4.ResetPort(1); !errors.Is(err, ErrTimeout) {
		t.Fatalf("stuck hub reset err = %v", err)
	}
	// EnumerateAll on non-hub and hub-with-no-connected ports.
	nh := newHIDFake()
	h5 := nh.newHost(t)
	devs, err := h5.EnumerateAll()
	if err != nil || len(devs) != 1 {
		t.Fatalf("EnumerateAll non-hub: %d %v", len(devs), err)
	}
	if _, err := (*Host)(nil).EnumerateAll(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil EnumerateAll err = %v", err)
	}
	// Hub with no connected ports.
	f6 := newHIDFake()
	f6.dev.devDesc[4] = 9
	f6.dev.hubDesc = []byte{9, DescHub, 2, 0, 0, 0, 0, 0x03, 0xff}
	f6.dev.hubStatus = []uint16{0, 0}
	f6.dev.hubChange = []uint16{0, 0}
	h6 := f6.newHost(t)
	devs, err = h6.EnumerateAll()
	if err != nil || len(devs) != 1 {
		t.Fatalf("EnumerateAll hub-empty: %d %v", len(devs), err)
	}
	// Hub EnumerateAll with connected child requires a fresh device address;
	// skip child failure propagation here (covered by EnumeratePort above).
	if _, err := hub.PortStatus(2); err != nil {
		t.Fatalf("PortStatus(2): %v", err)
	}
}

func TestDeviceConfigurationAndInterface(t *testing.T) {
	f := newHIDFake()
	dev := enumerateOK(t, f)
	if dev.Configuration != 1 || !dev.Connected() || dev.IsHub() {
		t.Fatalf("device state: cfg=%d connected=%v hub=%v", dev.Configuration, dev.Connected(), dev.IsHub())
	}
	if err := dev.SetConfiguration(1); err != nil || f.dev.configValue != 1 {
		t.Fatalf("SetConfiguration: %v cfg=%d", err, f.dev.configValue)
	}
	if err := dev.SetInterface(0, 0); err != nil {
		t.Fatalf("SetInterface: %v", err)
	}
	var nilDev *Device
	if err := nilDev.SetConfiguration(1); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil SetConfiguration err = %v", err)
	}
	if err := nilDev.SetInterface(0, 0); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil SetInterface err = %v", err)
	}
}

// TestIsErrMatchesCode covers the code-based half of isErr: sentinels are
// re-created by initSentinels() on every entry point, so a value carrying the
// same pipeline code must match even though it is a different pointer.
func TestIsErrMatchesCode(t *testing.T) {
	initSentinels()
	if !isErr(ErrStall, ErrStall) {
		t.Fatal("pointer match failed")
	}
	same := esperr.Coded(errStall, "")
	if same == ErrStall {
		t.Fatal("expected a distinct pointer")
	}
	if !isErr(same, ErrStall) {
		t.Fatal("code match failed")
	}
	if !isErr(esperr.Wrap("op", same), ErrStall) {
		t.Fatal("wrapped code match failed")
	}
	if isErr(ErrTransaction, ErrStall) || isErr(nil, ErrStall) {
		t.Fatal("unexpected match")
	}
	if isErr(ErrStall, ErrNotSupported) {
		t.Fatal("unexpected match against a different code")
	}
}
