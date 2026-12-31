//go:build !(llgo && baremetal && (esp32s3 || esp32s31))

package usbhost

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func hidDeviceDescriptor() []byte {
	return []byte{
		18, DescDevice,
		0x00, 0x02, // bcdUSB 2.00
		0, 0, 0, // class/sub/proto
		64,         // bMaxPacketSize0
		0x6d, 0x04, // idVendor 0x046d
		0x1c, 0xc3, // idProduct 0xc31c
		0x00, 0x01, // bcdDevice 1.00
		1, 2, 3, // string indices
		1, // bNumConfigurations
	}
}

func hidConfigBlob() []byte {
	cfg := []byte{9, DescConfig, 34, 0, 1, 1, 0, 0xa0, 50}
	iface := []byte{9, DescInterface, 0, 0, 1, 3, 1, 1, 0}
	ep := []byte{7, DescEndpoint, 0x81, 0x03, 8, 0, 10}
	hid := []byte{9, DescHID, 0x11, 0x01, 0, 1, DescReport, 63, 0}
	out := append([]byte{}, cfg...)
	out = append(out, iface...)
	out = append(out, ep...)
	out = append(out, hid...)
	return out
}

func cdcConfigBlob() []byte {
	cfg := []byte{9, DescConfig, 32, 0, 1, 1, 0, 0x80, 50}
	iface := []byte{9, DescInterface, 0, 0, 2, 0x0a, 0, 0, 0}
	epIn := []byte{7, DescEndpoint, 0x82, 0x02, 64, 0, 0}
	epOut := []byte{7, DescEndpoint, 0x02, 0x02, 64, 0, 0}
	out := append([]byte{}, cfg...)
	out = append(out, iface...)
	out = append(out, epIn...)
	out = append(out, epOut...)
	return out
}

func newHIDFake() *fakeController {
	dev := newFakeDevice()
	dev.devDesc = hidDeviceDescriptor()
	dev.cfgDesc = hidConfigBlob()
	dev.strings = map[uint8]string{1: "ACME", 2: "USB Keyboard", 3: "SN123"}
	return newFakeController(dev)
}

func newCDCFake() *fakeController {
	dev := newFakeDevice()
	dev.devDesc = hidDeviceDescriptor()
	dev.devDesc[4] = 0x02 // CDC class
	dev.cfgDesc = cdcConfigBlob()
	return newFakeController(dev)
}

func enumerateOK(t *testing.T, f *fakeController) *Device {
	t.Helper()
	h := f.newHost(t)
	dev, err := h.Enumerate()
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	return dev
}

func TestDescriptorParse(t *testing.T) {
	dd, err := parseDeviceDescriptor(hidDeviceDescriptor())
	if err != nil {
		t.Fatalf("parseDeviceDescriptor: %v", err)
	}
	if dd.USBVersion != 0x0200 || dd.MaxPacketSize0 != 64 || dd.VendorID != 0x046d ||
		dd.ProductID != 0xc31c || dd.DeviceVersion != 0x0100 || dd.Manufacturer != 1 ||
		dd.Product != 2 || dd.Serial != 3 || dd.NumConfigurations != 1 {
		t.Fatalf("device descriptor mismatch: %+v", dd)
	}

	for _, bad := range [][]byte{
		nil,
		make([]byte, 17),
		append([]byte{17}, make([]byte, 17)...),
		func() []byte { b := hidDeviceDescriptor(); b[1] = DescConfig; return b }(),
	} {
		if _, err := parseDeviceDescriptor(bad); !errors.Is(err, ErrInvalidDescriptor) {
			t.Fatalf("parseDeviceDescriptor(%v) err = %v, want ErrInvalidDescriptor", bad, err)
		}
	}

	cfgs, err := parseConfigDescriptors(hidConfigBlob())
	if err != nil {
		t.Fatalf("parseConfigDescriptors: %v", err)
	}
	if len(cfgs) != 1 || cfgs[0].Value != 1 || cfgs[0].TotalLength != 34 ||
		cfgs[0].Attributes != 0xa0 || cfgs[0].MaxPower != 50 {
		t.Fatalf("config mismatch: %+v", cfgs)
	}
	if len(cfgs[0].Interfaces) != 1 {
		t.Fatalf("interfaces = %d, want 1", len(cfgs[0].Interfaces))
	}
	iface := cfgs[0].Interfaces[0]
	if iface.Number != 0 || iface.Class != 3 || iface.SubClass != 1 || iface.Protocol != 1 ||
		iface.NumEndpoints != 1 || len(iface.Endpoints) != 1 {
		t.Fatalf("interface mismatch: %+v", iface)
	}
	ep := iface.Endpoints[0]
	if ep.Address != 0x81 || ep.Type() != epTypeIntr || !ep.IsIn() || ep.Number() != 1 ||
		ep.MaxPacketSize != 8 || ep.Interval != 10 {
		t.Fatalf("endpoint mismatch: %+v", ep)
	}

	badConfigs := [][]byte{
		nil,
		{9},                                     // truncated header
		{1, DescConfig},                         // length < 2
		{5, DescConfig, 0, 0, 0},                // config descriptor too short
		{9, DescInterface, 0, 0, 0, 0, 0, 0, 0}, // interface before config
		{9, DescConfig, 9, 0, 0, 1, 0, 0, 0, 7, DescEndpoint, 0, 0, 0, 0, 0},                                   // endpoint before interface
		{9, DescConfig, 16, 0, 0, 1, 0, 0, 0, 5, DescInterface, 0, 0, 0, 0},                                    // interface too short
		{9, DescConfig, 14, 0, 0, 1, 0, 0, 0, 9, DescInterface, 0, 0, 0, 0, 0, 0, 0, 5, DescEndpoint, 0, 0, 0}, // endpoint too short
		{9, DescConfig, 10, 0, 0, 1, 0, 0, 0, 0, 0},                                                            // zero-length descriptor after config
		{4, DescString, 0x09, 0x04},                                                                            // no config at all
		func() []byte { // bNumEndpoints says 2, only one endpoint follows
			b := hidConfigBlob()
			b[9+4] = 2
			return b
		}(),
		func() []byte { // bNumEndpoints says 0, one endpoint follows
			b := hidConfigBlob()
			b[9+4] = 0
			return b
		}(),
		func() []byte { // wTotalLength shorter than the descriptors present
			b := hidConfigBlob()
			b[2] = 20
			return b
		}(),
		func() []byte { // wTotalLength larger than the blob
			b := hidConfigBlob()
			b[2] = 40
			return b
		}(),
		func() []byte { // wTotalLength below the config header size
			b := hidConfigBlob()
			b[2] = 4
			return b
		}(),
		func() []byte { // trailing descriptor past the declared wTotalLength
			return append(hidConfigBlob(), 7, DescEndpoint, 0x82, 2, 64, 0, 0)
		}(),
		func() []byte { // a config after a config whose total length is wrong
			b := hidConfigBlob()
			b[2] = 30
			return append(b, 9, DescConfig, 9, 0, 0, 2, 0, 0x80, 50)
		}(),
	}
	for _, b := range badConfigs {
		if _, err := parseConfigDescriptors(b); !errors.Is(err, ErrInvalidDescriptor) {
			t.Fatalf("parseConfigDescriptors(%v) err = %v, want ErrInvalidDescriptor", b, err)
		}
	}

	// Multiple configurations in one blob.
	multi := append([]byte{}, hidConfigBlob()...)
	multi = append(multi, 9, DescConfig, 9, 0, 0, 2, 0, 0x80, 50)
	cfgs, err = parseConfigDescriptors(multi)
	if err != nil || len(cfgs) != 2 || cfgs[1].Value != 2 {
		t.Fatalf("multi-config parse: %v %+v", err, cfgs)
	}

	s, err := parseStringDescriptor(encodeString("Ab€"))
	if err != nil || s != "Ab€" {
		t.Fatalf("parseStringDescriptor = %q, %v", s, err)
	}
	if s, err := parseStringDescriptor([]byte{2, DescString}); err != nil || s != "" {
		t.Fatalf("empty string = %q, %v", s, err)
	}
	for _, bad := range [][]byte{
		nil,
		{1, DescString},
		{5, DescString, 'a', 0, 'b'}, // odd payload length
		{4, DescDevice, 'a', 0},      // wrong type
		{6, DescString, 'a', 0},      // bLength beyond buffer
	} {
		if _, err := parseStringDescriptor(bad); !errors.Is(err, ErrInvalidDescriptor) {
			t.Fatalf("parseStringDescriptor(%v) err = %v, want ErrInvalidDescriptor", bad, err)
		}
	}
}

func TestControllerInit(t *testing.T) {
	f := newFakeController(newFakeDevice())
	h := f.newHost(t)
	c := h.c
	if c.chans != 8 || c.fifoRX != 128 || c.fifoNP != 64 || c.fifoP != 64 {
		t.Fatalf("controller params: %+v", c)
	}
	if c.frameAddr%512 != 0 {
		t.Fatalf("frame list address 0x%x not 512-aligned", c.frameAddr)
	}
	if v := f.words[testBase+regHCFG]; v&hcfgPerSchedEna == 0 || (v>>hcfgFrListEnSh)&3 != 2 {
		t.Fatalf("HCFG = 0x%x, want periodic scheduler + 32-entry list", v)
	}
	if v := f.words[testBase+regHFLBAddr]; v != uint32(c.frameAddr) {
		t.Fatalf("HFLBAddr = 0x%x, want 0x%x", v, uint32(c.frameAddr))
	}
	if v := f.words[testBase+regGUSBCFG]; v&gusbForceHost == 0 || v&gusbForceDev != 0 {
		t.Fatalf("GUSBCFG = 0x%x, want host mode", v)
	}
	if v := f.words[testBase+regGRXFSIZ]; v != 128 {
		t.Fatalf("GRXFSIZ = %d, want 128", v)
	}
	if v := f.words[testBase+regGNPTXFSIZ]; v != (64<<16)|128 {
		t.Fatalf("GNPTXFSIZ = 0x%x", v)
	}
	if v := f.words[testBase+regHPTXFSIZ]; v != (64<<16)|192 {
		t.Fatalf("HPTXFSIZ = 0x%x", v)
	}
	if st := h.PortStatus(); !st.Powered || !st.Connected || st.Enabled || st.Speed != SpeedFull {
		t.Fatalf("port status after init: %+v", st)
	}

	// S31-style reset handshake (CSFTRSTDONE) and HS UTMI PHY selection.
	f2 := newFakeController(newFakeDevice())
	f2.s31 = true
	f2.hs = true
	f2.words[testBase+regGHWCFG2] = uint32((8-1)<<14) | (1 << 6)
	f2.words[testBase+regGSNPSID] = 0x4F54430A
	f2.words[testBase+regGHWCFG3] = uint32(1024) << 16
	h2 := f2.newHost(t)
	if !h2.c.hsPHY || h2.c.fifoRX != 512 || h2.c.fifoNP != 256 || h2.c.fifoP != 256 {
		t.Fatalf("HS controller params: %+v", h2.c)
	}
	if v := f2.words[testBase+regGUSBCFG]; v&gusbPHYIF16 == 0 || v&gusbULPIUTMI != 0 || v&gusbPHYSel != 0 || v&gusbTOUTCALMsk != 5 {
		t.Fatalf("GUSBCFG (HS) = 0x%x", v)
	}
	if v := f2.words[testBase+regGRSTCTL]; v&grstCSftRstDone != 0 || v&grstCSftRst != 0 {
		t.Fatalf("GRSTCTL after S31 reset = 0x%x", v)
	}

	// Error paths.
	bad := newFakeController(newFakeDevice())
	bad.words[testBase+regGSNPSID] = 0x12345678
	if _, err := newController(bad, testBase); !errors.Is(err, ErrNoController) {
		t.Fatalf("bad GSNPSID err = %v", err)
	}
	small := newFakeController(newFakeDevice())
	small.words[testBase+regGHWCFG3] = uint32(64) << 16
	if _, err := newController(small, testBase); !errors.Is(err, ErrNoController) {
		t.Fatalf("small FIFO err = %v", err)
	}
	for name, mut := range map[string]func(*fakeController){
		"reset":   func(f *fakeController) { f.stuckRst = true },
		"txflush": func(f *fakeController) { f.stuckFlsh = true },
		"rxflush": func(f *fakeController) { f.stuckRxFlsh = true },
		"noidle":  func(f *fakeController) { f.noIdle = true },
	} {
		ff := newFakeController(newFakeDevice())
		mut(ff)
		if _, err := newController(ff, testBase); !errors.Is(err, ErrTimeout) {
			t.Fatalf("%s timeout err = %v, want ErrTimeout", name, err)
		}
	}
}

func TestPortStatusAndReset(t *testing.T) {
	for _, tc := range []struct {
		spd  uint32
		want Speed
	}{{0, SpeedHigh}, {1, SpeedFull}, {2, SpeedLow}, {3, SpeedUnknown}} {
		if got := speedFromHPRT(tc.spd << hprtSpdSh); got != tc.want {
			t.Fatalf("speedFromHPRT(%d) = %v, want %v", tc.spd, got, tc.want)
		}
	}
	for s, want := range map[Speed]string{SpeedLow: "low", SpeedFull: "full", SpeedHigh: "high", SpeedUnknown: "unknown"} {
		if s.String() != want {
			t.Fatalf("Speed(%d).String() = %q", s, s.String())
		}
	}
	st := portStatusFrom(hprtConnSts | hprtEna | hprtPwr | hprtOvCurAct | (2 << hprtSpdSh))
	if !st.Connected || !st.Enabled || !st.Powered || !st.Overcurrent || st.Speed != SpeedLow {
		t.Fatalf("portStatusFrom: %+v", st)
	}

	f := newHIDFake()
	h := f.newHost(t)
	st, err := h.WaitConnect(5 * time.Millisecond)
	if err != nil || !st.Connected {
		t.Fatalf("WaitConnect: %+v %v", st, err)
	}

	// Reset a full-speed device: FSLS clock divider 1, FRINT 48000.
	st, err = h.ResetPort()
	if err != nil || !st.Enabled || st.Speed != SpeedFull {
		t.Fatalf("ResetPort: %+v %v", st, err)
	}
	if v := f.words[testBase+regHCFG]; v&hcfgFSLSPclkSelMsk != 1 {
		t.Fatalf("HCFG FSLSPCLKSEL = %d, want 1", v&hcfgFSLSPclkSelMsk)
	}
	if v := f.words[testBase+regHFIR]; v != 48000 {
		t.Fatalf("HFIR = %d, want 48000", v)
	}

	// Low-speed device: divider 2, FRINT 6000.
	f.dev.speed = 2
	st, err = h.ResetPort()
	if err != nil || st.Speed != SpeedLow {
		t.Fatalf("ResetPort low: %+v %v", st, err)
	}
	if v := f.words[testBase+regHCFG]; v&hcfgFSLSPclkSelMsk != 2 {
		t.Fatalf("HCFG FSLSPCLKSEL = %d, want 2", v&hcfgFSLSPclkSelMsk)
	}
	if v := f.words[testBase+regHFIR]; v != 6000 {
		t.Fatalf("HFIR = %d, want 6000", v)
	}

	// HS PHY: no FSLS clock programming.
	f2 := newHIDFake()
	f2.hs = true
	f2.words[testBase+regGHWCFG2] = uint32((8-1)<<14) | (1 << 6)
	h2 := f2.newHost(t)
	if _, err := h2.ResetPort(); err != nil {
		t.Fatalf("ResetPort HS: %v", err)
	}
	if v := f2.words[testBase+regHCFG]; v&hcfgFSLSPclkSelMsk != 0 {
		t.Fatalf("HS HCFG FSLSPCLKSEL = %d, want 0", v&hcfgFSLSPclkSelMsk)
	}

	// No device connected.
	f3 := newFakeController(newFakeDevice())
	f3.dev.present = false
	h3 := f3.newHost(t)
	if _, err := h3.WaitConnect(time.Millisecond); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("WaitConnect no device err = %v", err)
	}
	if _, err := h3.Enumerate(); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("Enumerate no device err = %v", err)
	}
	if _, err := h3.WaitConnect(0); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("WaitConnect(0) err = %v", err)
	}

	// Port never enables after reset.
	f4 := newHIDFake()
	f4.noReset = true
	h4 := f4.newHost(t)
	if _, err := h4.ResetPort(); !errors.Is(err, ErrTimeout) {
		t.Fatalf("ResetPort timeout err = %v", err)
	}
}

func TestEnumerateHID(t *testing.T) {
	f := newHIDFake()
	h := f.newHost(t)
	dev, err := h.Enumerate()
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if dev.Speed != SpeedFull || dev.Address != 1 || dev.MaxPacketSize0 != 64 {
		t.Fatalf("device: speed=%v addr=%d mps=%d", dev.Speed, dev.Address, dev.MaxPacketSize0)
	}
	if dev.Descriptor.VendorID != 0x046d || dev.Descriptor.ProductID != 0xc31c || dev.Descriptor.Class != 0 {
		t.Fatalf("descriptor: %+v", dev.Descriptor)
	}
	if dev.Manufacturer != "ACME" || dev.Product != "USB Keyboard" || dev.Serial != "SN123" {
		t.Fatalf("strings: %q %q %q", dev.Manufacturer, dev.Product, dev.Serial)
	}
	if f.dev.address != 1 || f.dev.configValue != 1 {
		t.Fatalf("device state: addr=%d cfg=%d", f.dev.address, f.dev.configValue)
	}
	if len(dev.Configs) != 1 || len(dev.Configs[0].Interfaces) != 1 ||
		len(dev.Configs[0].Interfaces[0].Endpoints) != 1 {
		t.Fatalf("configs: %+v", dev.Configs)
	}

	// A second enumeration resets the bus and re-enumerates from address 0.
	dev2, err := h.Enumerate()
	if err != nil || dev2.Address != 1 || f.dev.address != 1 || f.dev.configValue != 1 {
		t.Fatalf("second Enumerate: %+v %v (addr=%d cfg=%d)", dev2, err, f.dev.address, f.dev.configValue)
	}
}

func TestEnumerateVariants(t *testing.T) {
	// Small EP0 MPS (8): every control packet is split into 8-byte packets.
	f := newHIDFake()
	f.dev.devDesc[7] = 8
	h := f.newHost(t)
	dev, err := h.Enumerate()
	if err != nil {
		t.Fatalf("Enumerate mps=8: %v", err)
	}
	if dev.MaxPacketSize0 != 8 || dev.Manufacturer != "ACME" {
		t.Fatalf("mps=8 device: %+v", dev)
	}

	// Invalid bMaxPacketSize0 keeps the default 64.
	f = newHIDFake()
	f.dev.devDesc[7] = 7
	if _, err := f.newHost(t).Enumerate(); err != nil {
		t.Fatalf("Enumerate bad mps: %v", err)
	}

	// Low-speed device: initial MPS 8 and SET_ADDRESS at 8-byte packets.
	f = newHIDFake()
	f.dev.speed = 2
	dev, err = f.newHost(t).Enumerate()
	if err != nil || dev.Speed != SpeedLow {
		t.Fatalf("Enumerate low speed: %+v %v", dev, err)
	}

	// No strings on the device: enumeration still succeeds.
	f = newHIDFake()
	f.dev.strings = map[uint8]string{}
	dev, err = f.newHost(t).Enumerate()
	if err != nil || dev.Manufacturer != "" || dev.Product != "" || dev.Serial != "" {
		t.Fatalf("Enumerate no strings: %+v %v", dev, err)
	}

	// A device with two configurations selects the first.
	f = newHIDFake()
	cfg := hidConfigBlob()
	cfg[5] = 2 // bConfigurationValue = 2
	f.dev.cfgDesc = cfg
	dev, err = f.newHost(t).Enumerate()
	if err != nil || len(dev.Configs) != 1 || f.dev.configValue != 2 {
		t.Fatalf("Enumerate cfg value: %+v %v (cfg=%d)", dev, err, f.dev.configValue)
	}
}

func TestEnumerateErrors(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*fakeController)
		want error
	}{
		{"setup stall", func(f *fakeController) { f.dev.stallSetup = true }, ErrStall},
		{"head type", func(f *fakeController) { f.dev.devDesc[1] = DescConfig }, ErrInvalidDescriptor},
		{"descriptor short", func(f *fakeController) { f.dev.devDesc[0] = 5 }, ErrInvalidDescriptor},
		{"config header total", func(f *fakeController) {
			b := append([]byte{}, f.dev.cfgDesc...)
			b[2] = 5
			f.dev.cfgDesc = b
		}, ErrInvalidDescriptor},
		{"config header type", func(f *fakeController) {
			b := append([]byte{}, f.dev.cfgDesc...)
			b[1] = DescInterface
			f.dev.cfgDesc = b
		}, ErrInvalidDescriptor},
		{"config body", func(f *fakeController) {
			b := append([]byte{}, f.dev.cfgDesc...)
			b[9] = 0
			f.dev.cfgDesc = b
		}, ErrInvalidDescriptor},
		{"set address stall", func(f *fakeController) { f.dev.stallReq = 5 }, ErrStall},
		{"set config stall", func(f *fakeController) { f.dev.stallReq = 9 }, ErrStall},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newHIDFake()
			tc.mut(f)
			h := f.newHost(t)
			if _, err := h.Enumerate(); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestControlTransfer(t *testing.T) {
	f := newCDCFake()
	dev := enumerateOK(t, f)

	// Control IN, 2 bytes (GET_STATUS).
	buf := make([]byte, 2)
	n, err := dev.Control(0x80, 0, 0, 0, buf)
	if err != nil || n != 2 || buf[0] != 0 || buf[1] != 0 {
		t.Fatalf("GET_STATUS: n=%d buf=%v err=%v", n, buf, err)
	}

	// Control OUT with no data stage.
	if _, err := dev.Control(0x01, 11, 0, 0, nil); err != nil {
		t.Fatalf("SET_INTERFACE: %v", err)
	}

	// Control OUT with a data stage (vendor request accepted by the fake).
	out := []byte{1, 2, 3, 4, 5}
	n, err = dev.Control(0x40, 0x01, 0, 0, out)
	if err != nil || n != 5 {
		t.Fatalf("vendor OUT: n=%d err=%v", n, err)
	}
	if !bytes.Equal(f.ctrl.outData, out) {
		t.Fatalf("captured OUT data = %v, want %v", f.ctrl.outData, out)
	}

	// wLength clamp when the caller passes a longer setup length than data.
	var setup [8]byte
	setup[0] = 0x80
	setup[1] = 6
	setup[3] = DescDevice
	setup[6] = 64
	small := make([]byte, 8)
	n, err = f.newHost(t).c.controlTransfer(1, 64, false, setup, small)
	if err != nil || n != 8 {
		t.Fatalf("control clamp: n=%d err=%v", n, err)
	}

	// STALL at setup, data and status stages.
	for name, mut := range map[string]func(*fakeController){
		"setup":  func(f *fakeController) { f.dev.stallSetup = true },
		"data":   func(f *fakeController) { f.dev.stallData = true },
		"status": func(f *fakeController) { f.dev.stallStatus = true },
	} {
		t.Run("stall "+name, func(t *testing.T) {
			ff := newCDCFake()
			d := enumerateOK(t, ff)
			mut(ff)
			_, err := d.Control(0x80, 6, uint16(DescDevice)<<8, 0, make([]byte, 18))
			if !errors.Is(err, ErrStall) {
				t.Fatalf("err = %v, want ErrStall", err)
			}
		})
	}

	// A channel that never completes times out.
	ft := newCDCFake()
	ft.noComplete = true
	h := ft.newHost(t)
	if _, err := h.Enumerate(); !errors.Is(err, ErrTimeout) {
		t.Fatalf("timeout err = %v, want ErrTimeout", err)
	}
}

func TestBulkAndInterruptTransfer(t *testing.T) {
	f := newCDCFake()
	dev := enumerateOK(t, f)
	iface := dev.Configs[0].Interfaces[0]
	var epIn, epOut EndpointDescriptor
	for _, ep := range iface.Endpoints {
		if ep.IsIn() {
			epIn = ep
		} else {
			epOut = ep
		}
	}

	// Bulk IN, single short packet (bounce buffer path: 5 bytes with MPS 64).
	f.dev.inData[2] = [][]byte{{1, 2, 3, 4, 5}}
	buf := make([]byte, 16)
	n, err := dev.Transfer(epIn, buf, 10*time.Millisecond)
	if err != nil || n != 5 || !bytes.Equal(buf[:5], []byte{1, 2, 3, 4, 5}) {
		t.Fatalf("bulk IN short: n=%d buf=%v err=%v", n, buf[:n], err)
	}

	// Bulk IN, multi-packet response (100 bytes = 64 + 36).
	big := make([]byte, 100)
	for i := range big {
		big[i] = byte(i)
	}
	f.dev.inData[2] = [][]byte{big}
	out := make([]byte, 128)
	n, err = dev.Transfer(epIn, out, 10*time.Millisecond)
	if err != nil || n != 100 || !bytes.Equal(out[:100], big) {
		t.Fatalf("bulk IN big: n=%d err=%v", n, err)
	}

	// Bulk IN, exact multiple of MPS (in-place buffer path).
	exact := make([]byte, 64)
	f.dev.inData[2] = [][]byte{exact}
	out = make([]byte, 64)
	n, err = dev.Transfer(epIn, out, 10*time.Millisecond)
	if err != nil || n != 64 {
		t.Fatalf("bulk IN exact: n=%d err=%v", n, err)
	}

	// Bulk OUT, two transfers toggling DATA0/DATA1.
	pkt := []byte("hello bulk")
	n, err = dev.Transfer(epOut, pkt, 10*time.Millisecond)
	if err != nil || n != len(pkt) || !bytes.Equal(f.dev.outData[2], pkt) {
		t.Fatalf("bulk OUT: n=%d err=%v data=%q", n, err, f.dev.outData[2])
	}
	pkt2 := []byte("second")
	n, err = dev.Transfer(epOut, pkt2, 10*time.Millisecond)
	if err != nil || n != len(pkt2) || !bytes.Equal(f.dev.outData[2], pkt2) {
		t.Fatalf("bulk OUT 2: n=%d err=%v data=%q", n, err, f.dev.outData[2])
	}

	// No data queued: the fake NAKs until the timeout expires.
	if _, err := dev.Transfer(epIn, make([]byte, 8), time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("bulk IN timeout err = %v", err)
	}

	// Toggle mismatch: the fake reports DATATGLERR.
	f.dev.inData[2] = [][]byte{{1, 2, 3, 4, 5, 6, 7, 8}}
	f.dev.inToggle[2] = pidData0
	if _, err := dev.Transfer(epIn, make([]byte, 8), time.Millisecond); !errors.Is(err, ErrDataToggle) {
		t.Fatalf("toggle mismatch err = %v", err)
	}
	f.dev.inData[2] = nil
	f.dev.inToggle[2] = pidData1 // re-sync with the driver's tracked toggle

	// STALL on a bulk endpoint.
	f.dev.stallEp[2] = true
	if _, err := dev.Transfer(epIn, make([]byte, 8), time.Millisecond); !errors.Is(err, ErrStall) {
		t.Fatalf("bulk stall err = %v", err)
	}
	f.dev.stallEp[2] = false

	// Error injection: every HCINT error bit maps to its sentinel.
	errCases := []struct {
		bit  uint32
		want error
	}{
		{hcintStall, ErrStall},
		{hcintDataTglErr, ErrDataToggle},
		{hcintBblErr, ErrBabble},
		{hcintXactErr, ErrTransaction},
		{hcintBNA, ErrBusError},
		{hcintAHBErr, ErrBusError},
		{hcintFrmOvRun, ErrFrameOverrun},
		{hcintXCS, ErrTransaction},
	}
	for _, tc := range errCases {
		f.dev.errInj = tc.bit
		if _, err := dev.Transfer(epIn, make([]byte, 8), time.Millisecond); !errors.Is(err, tc.want) {
			t.Fatalf("errInj 0x%x: err = %v, want %v", tc.bit, err, tc.want)
		}
	}
	if err := hcintError(hcintDescRoll); !errors.Is(err, ErrTransaction) {
		t.Fatalf("hcintError default = %v", err)
	}

	// Transfers larger than the HCTSIZ fields are rejected, not truncated.
	f.dev.outData[2] = nil
	if _, err := dev.Transfer(epOut, make([]byte, 600000), 10*time.Millisecond); !errors.Is(err, ErrTransferTooLarge) {
		t.Fatalf("oversized bulk OUT err = %v", err)
	}
	if f.dev.outData[2] != nil {
		t.Fatalf("oversized bulk OUT wrote %d bytes", len(f.dev.outData[2]))
	}
	if _, err := dev.Transfer(epIn, make([]byte, 600000), 10*time.Millisecond); !errors.Is(err, ErrTransferTooLarge) {
		t.Fatalf("oversized bulk IN err = %v", err)
	}
	if _, err := dev.Control(0x40, 0, 0, 0, make([]byte, 65536)); !errors.Is(err, ErrTransferTooLarge) {
		t.Fatalf("oversized control OUT err = %v", err)
	}

	// Unsupported endpoint types and endpoint 0.
	if _, err := dev.Transfer(EndpointDescriptor{Address: 0x83, Attributes: epTypeIso}, nil, time.Millisecond); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("isoc err = %v", err)
	}
	if _, err := dev.Transfer(EndpointDescriptor{Address: 0x80, Attributes: epTypeBulk}, nil, time.Millisecond); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("ep0 err = %v", err)
	}

	// OUT with no FIFO space times out (and exercises the non-progress path).
	fs := newCDCFake()
	d2 := enumerateOK(t, fs)
	fs.noTxSpace = true
	if _, err := d2.Transfer(epOut, pkt, time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("no tx space err = %v", err)
	}
}

func TestInterruptTransferPeriodic(t *testing.T) {
	f := newHIDFake()
	dev := enumerateOK(t, f)
	kb, err := OpenKeyboard(dev)
	if err != nil {
		t.Fatalf("OpenKeyboard: %v", err)
	}
	if f.dev.hidProtocol != 0 || f.dev.hidIdle != 0 {
		t.Fatalf("HID setup: protocol=%d idle=%d", f.dev.hidProtocol, f.dev.hidIdle)
	}

	// Odd frame number exercises the ODDFRM bit path.
	f.words[testBase+regHFNUM] = 1
	f.dev.inData[1] = [][]byte{
		{ModLeftShift, 0, 0x04, 0, 0, 0, 0, 0},
		{0, 0, 0x04, 0x05, 0, 0, 0, 0},
	}
	rep, err := kb.Poll(10 * time.Millisecond)
	if err != nil || rep.Modifiers != ModLeftShift || !rep.Pressed(0x04) || rep.Pressed(0x05) {
		t.Fatalf("Poll 1: %+v %v", rep, err)
	}
	if f.words[testBase+regChanBase+chHCCHAR]&hccharOddFrm == 0 {
		// The channel register may hold the last value from the transfer;
		// ODDFRM must have been programmed for the odd HFNUM.
		t.Fatalf("ODDFRM not set on odd frame")
	}
	rep, err = kb.Poll(10 * time.Millisecond)
	if err != nil || rep.Modifiers != 0 || !rep.Pressed(0x04) || !rep.Pressed(0x05) {
		t.Fatalf("Poll 2: %+v %v", rep, err)
	}
	// No report: NAK until timeout.
	if _, err := kb.Poll(time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Poll timeout err = %v", err)
	}
	// Short report from the endpoint.
	f.dev.inData[1] = [][]byte{{1, 2, 3, 4}}
	if _, err := kb.Poll(10 * time.Millisecond); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("Poll short err = %v", err)
	}
	// STALL on the interrupt endpoint.
	f.dev.stallEp[1] = true
	if _, err := kb.Poll(10 * time.Millisecond); !errors.Is(err, ErrStall) {
		t.Fatalf("Poll stall err = %v", err)
	}
	f.dev.stallEp[1] = false

	// Channel disable never completing after a periodic completion.
	f2 := newHIDFake()
	d2 := enumerateOK(t, f2)
	kb2, err := OpenKeyboard(d2)
	if err != nil {
		t.Fatalf("OpenKeyboard: %v", err)
	}
	f2.dev.inData[1] = [][]byte{{0, 0, 0x04, 0, 0, 0, 0, 0}}
	f2.stuckChDis = true
	if _, err := kb2.Poll(10 * time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("stuck CHDIS err = %v", err)
	}
}

func TestKeyboard(t *testing.T) {
	f := newHIDFake()
	dev := enumerateOK(t, f)
	kb, err := OpenKeyboard(dev)
	if err != nil {
		t.Fatalf("OpenKeyboard: %v", err)
	}
	if kb.ep.Address != 0x81 || kb.ep.MaxPacketSize != 8 {
		t.Fatalf("keyboard: %+v", kb)
	}
	f.dev.inData[1] = [][]byte{{0, 0, 0x1e, 0, 0, 0, 0, 0}}
	rep, err := kb.Poll(10 * time.Millisecond)
	if err != nil || !rep.Pressed(0x1e) || rep.Pressed(0x1f) {
		t.Fatalf("Poll: %+v %v", rep, err)
	}

	// Report parser edge cases.
	if _, err := ParseKeyboardReport([]byte{1, 2, 3}); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("short report err = %v", err)
	}
	r, err := ParseKeyboardReport([]byte{ModRightAlt, 0, 4, 5, 0, 0, 0, 0})
	if err != nil || r.Modifiers != ModRightAlt || r.Keys[0] != 4 || r.Keys[1] != 5 || r.Keys[5] != 0 {
		t.Fatalf("ParseKeyboardReport: %+v %v", r, err)
	}
	for _, m := range []uint8{ModLeftCtrl, ModLeftShift, ModLeftAlt, ModLeftGUI, ModRightCtrl, ModRightShift, ModRightAlt, ModRightGUI} {
		if m == 0 {
			t.Fatal("zero modifier")
		}
	}

	// Non-HID device: no keyboard interface.
	cdc := newCDCFake()
	cdcDev := enumerateOK(t, cdc)
	if _, err := OpenKeyboard(cdcDev); !errors.Is(err, ErrNoHID) {
		t.Fatalf("non-HID err = %v", err)
	}

	// HID interface without an interrupt IN endpoint.
	f2 := newHIDFake()
	cfg := hidConfigBlob()
	// Endpoint descriptor starts at offset 18; change it to a bulk OUT ep.
	cfg[18+2] = 0x01
	cfg[18+3] = 0x02
	f2.dev.cfgDesc = cfg
	d2 := enumerateOK(t, f2)
	if _, err := OpenKeyboard(d2); !errors.Is(err, ErrNoHID) {
		t.Fatalf("HID without intr IN err = %v", err)
	}

	// Nil receivers and nil devices.
	if _, err := OpenKeyboard(nil); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("OpenKeyboard(nil) err = %v", err)
	}
	var nilKB *Keyboard
	if _, err := nilKB.Poll(time.Millisecond); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil Poll err = %v", err)
	}
	var nilDev *Device
	if _, err := nilDev.Transfer(EndpointDescriptor{}, nil, time.Millisecond); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil Transfer err = %v", err)
	}
	if _, err := nilDev.Control(0, 0, 0, 0, nil); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil Control err = %v", err)
	}

	// Poll clamps the report buffer for odd endpoint MPS values.
	kbSmall := &Keyboard{dev: dev, ep: EndpointDescriptor{Address: 0x81, Attributes: epTypeIntr, MaxPacketSize: 0}}
	f.dev.inData[1] = [][]byte{{0, 0, 4, 0, 0, 0, 0, 0}}
	if _, err := kbSmall.Poll(10 * time.Millisecond); err != nil {
		t.Fatalf("Poll mps=0: %v", err)
	}
	kbBig := &Keyboard{dev: dev, ep: EndpointDescriptor{Address: 0x81, Attributes: epTypeIntr, MaxPacketSize: 128}}
	f.dev.inData[1] = [][]byte{{0, 0, 4, 0, 0, 0, 0, 0}}
	if _, err := kbBig.Poll(10 * time.Millisecond); err != nil {
		t.Fatalf("Poll mps=128: %v", err)
	}
}

func TestHostAPIAndHelpers(t *testing.T) {
	// Hosted build: Open reports ErrNotSupported with sentinels initialised.
	if _, err := Open(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("Open() err = %v", err)
	}
	for _, e := range []error{
		ErrNoController, ErrNoChannel, ErrStall, ErrTransaction, ErrDataToggle,
		ErrBabble, ErrBusError, ErrFrameOverrun, ErrInvalidDescriptor, ErrNoHID,
		ErrNoDevice, ErrTransferTooLarge, ErrNotSupported, ErrTimeout,
	} {
		if e == nil || e.Error() == "" {
			t.Fatalf("sentinel not initialised: %v", e)
		}
	}

	var nilHost *Host
	if err := nilHost.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}
	if st := nilHost.PortStatus(); st != (PortStatus{}) {
		t.Fatalf("nil PortStatus: %+v", st)
	}
	if _, err := nilHost.WaitConnect(time.Millisecond); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil WaitConnect err = %v", err)
	}
	if _, err := nilHost.ResetPort(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil ResetPort err = %v", err)
	}
	if _, err := nilHost.Enumerate(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("nil Enumerate err = %v", err)
	}

	f := newHIDFake()
	h := f.newHost(t)
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if v := f.words[testBase+regHPRT]; v&hprtPwr != 0 {
		t.Fatalf("HPRT after Close = 0x%x, want port power off", v)
	}

	if got := timeoutLoops(0); got != 1000 {
		t.Fatalf("timeoutLoops(0) = %d", got)
	}
	if got := timeoutLoops(5 * time.Millisecond); got != 5000 {
		t.Fatalf("timeoutLoops(5ms) = %d", got)
	}

	// Register-window geometry helpers.
	c := h.c
	if c.chanBase(1) != testBase+regChanBase+regChanStride {
		t.Fatalf("chanBase(1) = 0x%x", c.chanBase(1))
	}
	if c.fifoAddr(2) != testBase+regFIFO0+2*regFIFOStride {
		t.Fatalf("fifoAddr(2) = 0x%x", c.fifoAddr(2))
	}
	if c.rxAddr() != testBase+regFIFO0 {
		t.Fatalf("rxAddr = 0x%x", c.rxAddr())
	}

	// Periodic frame-list scheduling rounds the interval to a power of two.
	fl := frameList()
	for i := range fl {
		fl[i] = 0
	}
	c.schedulePeriodic(2, 10, true)
	for i := 0; i < 32; i++ {
		want := i%8 == 0
		if got := fl[i]&(1<<2) != 0; got != want {
			t.Fatalf("frame %d bit2 = %v, want %v", i, got, want)
		}
	}
	c.schedulePeriodic(2, 0, false)
	for i := 0; i < 32; i++ {
		if fl[i] != 0 {
			t.Fatalf("frame %d not cleared: 0x%x", i, fl[i])
		}
	}
	c.schedulePeriodic(3, 64, true)
	for i := 0; i < 32; i++ {
		if got, want := fl[i]&(1<<3) != 0, i == 0; got != want {
			t.Fatalf("interval 64 (clamped to 32): frame %d bit3 = %v, want %v", i, got, want)
		}
	}
	c.schedulePeriodic(3, 64, false)

	// Channel allocation exhausts at the controller's channel count.
	var chans []int
	for {
		ch := c.allocChannel()
		if ch < 0 {
			break
		}
		chans = append(chans, ch)
	}
	if len(chans) != c.chans {
		t.Fatalf("allocated %d channels, want %d", len(chans), c.chans)
	}
	if _, err := c.transfer(&xferReq{}); !errors.Is(err, ErrNoChannel) {
		t.Fatalf("transfer without channel err = %v", err)
	}
	for _, ch := range chans {
		c.freeChannel(ch)
	}
	c.freeChannel(-1)
	c.freeChannel(20)

	// haltChannel: idle channel, CHDIS completing, and CHDIS stuck.
	cr := c.chanBase(0)
	if err := c.haltChannel(0); err != nil {
		t.Fatalf("halt idle: %v", err)
	}
	f.words[cr+chHCCHAR] = hccharChEna
	if err := c.haltChannel(0); err != nil {
		t.Fatalf("halt enabled: %v", err)
	}
	f.stuckChDis = true
	f.words[cr+chHCCHAR] = hccharChEna
	if err := c.haltChannel(0); !errors.Is(err, ErrTimeout) {
		t.Fatalf("halt stuck err = %v", err)
	}
	f.stuckChDis = false
	f.words[cr+chHCCHAR] = 0
}

// TestRXDrain pins the RX FIFO bookkeeping: the DWC2 host core queues RX
// status entries for OUT/SETUP completions and channel halts as well as IN
// data packets, so every transfer must leave the FIFO empty and a failed
// transfer must not leave stale packets for the next IN.
func TestRXDrain(t *testing.T) {
	f := newCDCFake()
	dev := enumerateOK(t, f)
	if len(f.rxStatus) != 0 || len(f.rxWords) != 0 {
		t.Fatalf("after enumeration: %d status entries, %d words left", len(f.rxStatus), len(f.rxWords))
	}
	iface := dev.Configs[0].Interfaces[0]
	var epIn, epOut EndpointDescriptor
	for _, ep := range iface.Endpoints {
		if ep.IsIn() {
			epIn = ep
		} else {
			epOut = ep
		}
	}

	// Bulk OUT: the completion status entry is popped during the transfer.
	if n, err := dev.Transfer(epOut, []byte("drain me"), 10*time.Millisecond); err != nil || n != 8 {
		t.Fatalf("bulk OUT: n=%d err=%v", n, err)
	}
	if len(f.rxStatus) != 0 || len(f.rxWords) != 0 {
		t.Fatalf("after bulk OUT: %d status entries, %d words left", len(f.rxStatus), len(f.rxWords))
	}

	// Control transfer (vendor OUT with data stage + status stage): the
	// setup and status completions queue status entries too.
	if _, err := dev.Control(0x40, 1, 0, 0, []byte{1, 2, 3, 4}); err != nil {
		t.Fatalf("control OUT: %v", err)
	}
	if len(f.rxStatus) != 0 || len(f.rxWords) != 0 {
		t.Fatalf("after control OUT: %d status entries, %d words left", len(f.rxStatus), len(f.rxWords))
	}

	// Bulk IN of 100 packets: the completion drain must pop every packet's
	// status entry (a fixed 64-entry cap would truncate the data).
	big := make([]byte, 64*100)
	for i := range big {
		big[i] = byte(i * 7)
	}
	f.dev.inData[2] = [][]byte{big}
	out := make([]byte, len(big))
	n, err := dev.Transfer(epIn, out, 10*time.Millisecond)
	if err != nil || n != len(big) || !bytes.Equal(out, big) {
		t.Fatalf("bulk IN 100 packets: n=%d err=%v", n, err)
	}
	if len(f.rxStatus) != 0 || len(f.rxWords) != 0 {
		t.Fatalf("after bulk IN: %d status entries, %d words left", len(f.rxStatus), len(f.rxWords))
	}

	// A failed transfer must discard the RX FIFO residue (stale data
	// packets and their status entries) instead of letting the next IN read
	// them as its own payload.
	f.rxStatus = append(f.rxStatus,
		fakeRxStatus{0, 8, 2}, fakeRxStatus{0, 8, 2}, fakeRxStatus{0, 0, 3})
	f.rxWords = append(f.rxWords, 0x11111111, 0x22222222, 0x33333333, 0x44444444)
	f.dev.errInj = hcintStall
	if _, err := dev.Transfer(epIn, make([]byte, 8), time.Millisecond); !errors.Is(err, ErrStall) {
		t.Fatalf("stale + errInj err = %v", err)
	}
	if len(f.rxStatus) != 0 || len(f.rxWords) != 0 {
		t.Fatalf("after failed transfer: %d status entries, %d words left", len(f.rxStatus), len(f.rxWords))
	}
	// A timeout (NAK) with residue queued discards it as well.
	f.rxStatus = append(f.rxStatus, fakeRxStatus{0, 4, 2})
	f.rxWords = append(f.rxWords, 0xdeadbeef)
	if _, err := dev.Transfer(epIn, make([]byte, 8), time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("stale + timeout err = %v", err)
	}
	if len(f.rxStatus) != 0 || len(f.rxWords) != 0 {
		t.Fatalf("after timeout: %d status entries, %d words left", len(f.rxStatus), len(f.rxWords))
	}
	// The next IN gets its own packet, not the stale words.
	f.dev.inData[2] = [][]byte{{0xa1, 0xa2, 0xa3, 0xa4}}
	buf := make([]byte, 8)
	n, err = dev.Transfer(epIn, buf, 10*time.Millisecond)
	if err != nil || n != 4 || !bytes.Equal(buf[:4], []byte{0xa1, 0xa2, 0xa3, 0xa4}) {
		t.Fatalf("IN after residue: n=%d buf=%v err=%v", n, buf[:n], err)
	}
}

// TestTimeoutLoopsClamp pins the timeoutLoops conversion: an absurd
// duration must not overflow the 32-bit int multiply.
func TestTimeoutLoopsClamp(t *testing.T) {
	if got := timeoutLoops(-time.Second); got != 1000 {
		t.Fatalf("negative timeout loops = %d, want 1000", got)
	}
	if got := timeoutLoops(time.Second); got != 1000*1000 {
		t.Fatalf("1s timeout loops = %d", got)
	}
	big := timeoutLoops(time.Duration(1<<62) * time.Nanosecond)
	if big <= 0 || big > 1<<30 {
		t.Fatalf("huge timeout loops = %d, want (0, 1<<30]", big)
	}
}

// TestSentinelsBeforeInit pins that the entry points work before any
// controller exists: a nil receiver must report the sentinel, not nil.
func TestSentinelsBeforeInit(t *testing.T) {
	saved := ErrNotSupported
	ErrNotSupported = nil
	ErrNoController = nil
	defer func() {
		ErrNotSupported = saved
		initSentinels()
	}()
	if _, err := (*Keyboard)(nil).Poll(time.Second); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("Poll nil: %v", err)
	}
	ErrNotSupported = nil
	ErrNoController = nil
	if _, err := ParseKeyboardReport(nil); !errors.Is(err, ErrInvalidDescriptor) {
		t.Fatalf("ParseKeyboardReport nil: %v", err)
	}
	ErrNotSupported = nil
	ErrNoController = nil
	var h *Host
	var d *Device
	if _, err := h.WaitConnect(time.Second); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("WaitConnect nil: %v", err)
	}
	if _, err := h.ResetPort(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("ResetPort nil: %v", err)
	}
	if _, err := h.Enumerate(); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("Enumerate nil: %v", err)
	}
	if _, err := d.Control(0, 0, 0, 0, nil); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("Control nil: %v", err)
	}
	if _, err := d.Transfer(EndpointDescriptor{}, nil, time.Second); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("Transfer nil: %v", err)
	}
	if _, err := (*Keyboard)(nil).Poll(time.Second); !errors.Is(err, ErrNotSupported) {
		t.Fatalf("Poll nil: %v", err)
	}
}
