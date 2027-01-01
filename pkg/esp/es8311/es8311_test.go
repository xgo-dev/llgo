package es8311

import (
	"errors"
	"testing"
)

var errFake = errors.New("fake i2c failure")

type fakeTransport struct {
	regs        [256]byte
	writes      []regValue
	writeCalls  int
	readCalls   int
	failWriteAt int // 1-based; 0 = never
	failReadAt  int // 1-based; 0 = never
}

func newFake() *fakeTransport {
	f := &fakeTransport{}
	f.regs[RegChipID1] = ChipID
	return f
}

func (f *fakeTransport) Write(data []byte) error {
	f.writeCalls++
	if f.failWriteAt > 0 && f.writeCalls == f.failWriteAt {
		return errFake
	}
	if len(data) != 2 {
		return errFake
	}
	f.regs[data[0]] = data[1]
	f.writes = append(f.writes, regValue{data[0], data[1]})
	return nil
}

func (f *fakeTransport) WriteRead(write, read []byte) error {
	f.readCalls++
	if f.failReadAt > 0 && f.readCalls == f.failReadAt {
		return errFake
	}
	if len(write) != 1 || len(read) != 1 {
		return errFake
	}
	read[0] = f.regs[write[0]]
	return nil
}

func mustNew(t *testing.T, f *fakeTransport) *Codec {
	t.Helper()
	c, err := New(f)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestNewAndNilReceivers(t *testing.T) {
	if c, err := New(nil); c != nil || !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("New(nil) = %v, %v; want nil, ErrInvalidArg", c, err)
	}
	var c *Codec
	var zero Codec
	checks := []struct {
		name string
		err  error
	}{
		{"probe-nil", func() error { _, err := c.Probe(); return err }()},
		{"probe-zero", func() error { _, err := zero.Probe(); return err }()},
		{"init-nil", c.Init(Config{})},
		{"init-zero", zero.Init(Config{})},
		{"rate-nil", c.ConfigureSampleRate(DefaultMCLKHz, DefaultSampleRate)},
		{"rate-zero", zero.ConfigureSampleRate(DefaultMCLKHz, DefaultSampleRate)},
		{"read-nil", func() error { _, err := c.ReadReg(RegReset); return err }()},
		{"read-zero", func() error { _, err := zero.ReadReg(RegReset); return err }()},
		{"write-nil", c.WriteReg(RegReset, 1)},
		{"write-zero", zero.WriteReg(RegReset, 1)},
		{"volume-nil", c.SetVolume(50)},
		{"volume-zero", zero.SetVolume(50)},
		{"mute-nil", c.SetMute(true)},
		{"mute-zero", zero.SetMute(true)},
		{"gain-nil", c.SetMicGain(MicGain0dB)},
		{"gain-zero", zero.SetMicGain(MicGain0dB)},
	}
	for _, tc := range checks {
		if !errors.Is(tc.err, ErrInvalidArg) {
			t.Errorf("%s: err = %v, want ErrInvalidArg", tc.name, tc.err)
		}
	}
}

func TestProbe(t *testing.T) {
	f := newFake()
	c := mustNew(t, f)
	id, err := c.Probe()
	if err != nil || id != ChipID {
		t.Fatalf("Probe = %#x, %v; want %#x, nil", id, err, ChipID)
	}
	if f.readCalls != 1 {
		t.Fatalf("readCalls = %d, want 1", f.readCalls)
	}

	f = newFake()
	f.regs[RegChipID1] = 0x84
	c = mustNew(t, f)
	id, err = c.Probe()
	if id != 0x84 || !errors.Is(err, ErrBadChip) {
		t.Fatalf("bad Probe = %#x, %v; want 0x84, ErrBadChip", id, err)
	}

	f = newFake()
	f.failReadAt = 1
	c = mustNew(t, f)
	if _, err := c.Probe(); !errors.Is(err, errFake) {
		t.Fatalf("Probe transport err = %v, want errFake", err)
	}
}

func TestInitDefault(t *testing.T) {
	f := newFake()
	c := mustNew(t, f)
	if err := c.Init(Config{}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	want := map[uint8]uint8{
		RegReset:   0x80,
		RegClkMgr2: 0x00,
		RegClkMgr3: 0x10,
		RegClkMgr4: 0x20,
		RegClkMgr5: 0x00,
		RegClkMgr6: 0x03,
		RegClkMgr7: 0x00,
		RegClkMgr8: 0xFF,
		RegSDPIn:   0x0C,
		RegSDPOut:  0x0C,
		RegAdc16:   0x04,
		RegDac32:   0xBF,
		RegDac31:   0x00,
	}
	for reg, v := range want {
		if got := f.regs[reg]; got != v {
			t.Errorf("reg %#02x = %#02x, want %#02x", reg, got, v)
		}
	}
	if len(f.writes) != len(initSeq)+7 {
		t.Fatalf("writes = %d, want %d", len(f.writes), len(initSeq)+7)
	}
	if f.readCalls != 6 { // chip id + five clock-manager reads
		t.Fatalf("readCalls = %d, want 6", f.readCalls)
	}
}

func TestInitCustomRates(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		regs map[uint8]uint8
	}{
		{
			name: "16k-18.432M",
			cfg:  Config{SampleRate: 16000, MCLKHz: 18432000},
			regs: map[uint8]uint8{
				RegClkMgr2: 0x48,
				RegClkMgr3: 0x10,
				RegClkMgr4: 0x20,
				RegClkMgr5: 0x22,
				RegClkMgr6: 0x0B,
				RegClkMgr7: 0x02,
				RegClkMgr8: 0xFF,
			},
		},
		{
			name: "48k-default-mclk",
			cfg:  Config{SampleRate: 48000},
			regs: map[uint8]uint8{
				RegClkMgr2: 0x00,
				RegClkMgr3: 0x10,
				RegClkMgr4: 0x10,
				RegClkMgr5: 0x00,
				RegClkMgr6: 0x03,
				RegClkMgr7: 0x00,
				RegClkMgr8: 0xFF,
			},
		},
		{
			name: "8k-explicit-mclk",
			cfg:  Config{SampleRate: 8000, MCLKHz: 18432000},
			regs: map[uint8]uint8{
				RegClkMgr2: 0x48,
				RegClkMgr3: 0x10,
				RegClkMgr4: 0x20,
				RegClkMgr5: 0x22,
				RegClkMgr6: 0x18,
				RegClkMgr7: 0x05,
				RegClkMgr8: 0xFF,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			c := mustNew(t, f)
			if err := c.Init(tc.cfg); err != nil {
				t.Fatalf("Init: %v", err)
			}
			for reg, want := range tc.regs {
				if got := f.regs[reg]; got != want {
					t.Errorf("reg %#02x = %#02x, want %#02x", reg, got, want)
				}
			}
		})
	}
}

func TestInitErrors(t *testing.T) {
	f := newFake()
	c := mustNew(t, f)
	if err := c.Init(Config{SampleRate: 12345}); !errors.Is(err, ErrUnsupportedRate) {
		t.Fatalf("unsupported rate err = %v, want ErrUnsupportedRate", err)
	}
	if f.writeCalls != 0 || f.readCalls != 0 {
		t.Fatalf("unsupported rate touched bus: writes=%d reads=%d", f.writeCalls, f.readCalls)
	}
	if err := c.Init(Config{SampleRate: -1}); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("negative rate err = %v, want ErrInvalidArg", err)
	}
	if err := c.Init(Config{SampleRate: 16000, MCLKHz: -1}); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("negative mclk err = %v, want ErrInvalidArg", err)
	}

	f = newFake()
	f.regs[RegChipID1] = 0
	c = mustNew(t, f)
	if err := c.Init(Config{}); !errors.Is(err, ErrBadChip) {
		t.Fatalf("bad chip Init err = %v, want ErrBadChip", err)
	}

	f = newFake()
	f.failReadAt = 1
	c = mustNew(t, f)
	if err := c.Init(Config{}); !errors.Is(err, errFake) {
		t.Fatalf("probe fail Init err = %v, want errFake", err)
	}

	f = newFake()
	f.failWriteAt = 1
	c = mustNew(t, f)
	if err := c.Init(Config{}); !errors.Is(err, errFake) {
		t.Fatalf("write fail Init err = %v, want errFake", err)
	}

	// Make ConfigureSampleRate fail after the init sequence writes.
	f = newFake()
	f.failReadAt = 2
	c = mustNew(t, f)
	if err := c.Init(Config{}); !errors.Is(err, errFake) {
		t.Fatalf("clock read fail Init err = %v, want errFake", err)
	}
}

func TestConfigureSampleRateErrors(t *testing.T) {
	f := newFake()
	c := mustNew(t, f)
	if err := c.ConfigureSampleRate(0, 16000); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("zero mclk err = %v, want ErrInvalidArg", err)
	}
	if err := c.ConfigureSampleRate(4096000, 0); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("zero rate err = %v, want ErrInvalidArg", err)
	}
	if err := c.ConfigureSampleRate(1234, 16000); !errors.Is(err, ErrUnsupportedRate) {
		t.Fatalf("unsupported rate err = %v, want ErrUnsupportedRate", err)
	}

	// Fail each read and write call in ConfigureSampleRate to cover every
	// error return in the sequence.
	for n := 1; n <= 5; n++ {
		f := newFake()
		f.failReadAt = n
		c := mustNew(t, f)
		if err := c.ConfigureSampleRate(4096000, 16000); !errors.Is(err, errFake) {
			t.Errorf("read failure %d: err = %v, want errFake", n, err)
		}
	}
	for n := 1; n <= 7; n++ {
		f := newFake()
		f.failWriteAt = n
		c := mustNew(t, f)
		if err := c.ConfigureSampleRate(4096000, 16000); !errors.Is(err, errFake) {
			t.Errorf("write failure %d: err = %v, want errFake", n, err)
		}
	}
}

func TestConfigureSampleRatePreservesBits(t *testing.T) {
	f := newFake()
	f.regs[RegClkMgr2] = 0x07
	f.regs[RegClkMgr3] = 0x80
	f.regs[RegClkMgr4] = 0x80
	f.regs[RegClkMgr6] = 0xE0
	f.regs[RegClkMgr7] = 0xC0
	c := mustNew(t, f)
	if err := c.ConfigureSampleRate(4096000, 16000); err != nil {
		t.Fatalf("ConfigureSampleRate: %v", err)
	}
	want := map[uint8]uint8{
		RegClkMgr2: 0x07,
		RegClkMgr3: 0x90,
		RegClkMgr4: 0xA0,
		RegClkMgr6: 0xE3,
		RegClkMgr7: 0xC0,
	}
	for reg, v := range want {
		if got := f.regs[reg]; got != v {
			t.Errorf("reg %#02x = %#02x, want %#02x", reg, got, v)
		}
	}
}

func TestSetVolume(t *testing.T) {
	cases := []struct {
		percent int
		want    uint8
	}{
		{-10, 0x6F},
		{0, 0x6F},
		{50, 0x97},
		{100, 0xBF},
		{200, 0xBF},
		{25, 0x83},
	}
	for _, tc := range cases {
		f := newFake()
		c := mustNew(t, f)
		if err := c.SetVolume(tc.percent); err != nil {
			t.Fatalf("SetVolume(%d): %v", tc.percent, err)
		}
		if got := f.regs[RegDac32]; got != tc.want {
			t.Errorf("SetVolume(%d) reg = %#02x, want %#02x", tc.percent, got, tc.want)
		}
	}
	f := newFake()
	f.failWriteAt = 1
	c := mustNew(t, f)
	if err := c.SetVolume(50); !errors.Is(err, errFake) {
		t.Fatalf("SetVolume write err = %v, want errFake", err)
	}
}

func TestSetMute(t *testing.T) {
	f := newFake()
	f.regs[RegDac31] = 0x90
	c := mustNew(t, f)
	if err := c.SetMute(true); err != nil {
		t.Fatalf("SetMute(true): %v", err)
	}
	if got := f.regs[RegDac31]; got != 0xF0 {
		t.Fatalf("muted reg = %#02x, want 0xF0", got)
	}
	if err := c.SetMute(false); err != nil {
		t.Fatalf("SetMute(false): %v", err)
	}
	if got := f.regs[RegDac31]; got != 0x90 {
		t.Fatalf("unmuted reg = %#02x, want 0x90", got)
	}

	f = newFake()
	f.failReadAt = 1
	c = mustNew(t, f)
	if err := c.SetMute(true); !errors.Is(err, errFake) {
		t.Fatalf("SetMute read err = %v, want errFake", err)
	}
	f = newFake()
	f.failWriteAt = 1
	c = mustNew(t, f)
	if err := c.SetMute(true); !errors.Is(err, errFake) {
		t.Fatalf("SetMute write err = %v, want errFake", err)
	}
}

func TestSetMicGain(t *testing.T) {
	for g := MicGain0dB; g <= MicGain42dB; g++ {
		f := newFake()
		c := mustNew(t, f)
		if err := c.SetMicGain(g); err != nil {
			t.Fatalf("SetMicGain(%d): %v", g, err)
		}
		if got := f.regs[RegAdc16]; got != uint8(g) {
			t.Errorf("SetMicGain(%d) reg = %d", g, got)
		}
	}
	f := newFake()
	c := mustNew(t, f)
	if err := c.SetMicGain(MicGain(8)); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("SetMicGain(8) err = %v, want ErrInvalidArg", err)
	}
	f = newFake()
	f.failWriteAt = 1
	c = mustNew(t, f)
	if err := c.SetMicGain(MicGain24dB); !errors.Is(err, errFake) {
		t.Fatalf("SetMicGain write err = %v, want errFake", err)
	}
}

func TestReadWriteRegErrors(t *testing.T) {
	f := newFake()
	f.failWriteAt = 1
	c := mustNew(t, f)
	if err := c.WriteReg(RegReset, 1); !errors.Is(err, errFake) {
		t.Fatalf("WriteReg err = %v, want errFake", err)
	}
	f = newFake()
	f.failReadAt = 1
	c = mustNew(t, f)
	if _, err := c.ReadReg(RegReset); !errors.Is(err, errFake) {
		t.Fatalf("ReadReg err = %v, want errFake", err)
	}
	f = newFake()
	f.regs[RegReset] = 0x5A
	c = mustNew(t, f)
	if err := c.WriteReg(RegReset, 0xA5); err != nil {
		t.Fatalf("WriteReg: %v", err)
	}
	if got, err := c.ReadReg(RegReset); err != nil || got != 0xA5 {
		t.Fatalf("ReadReg = %#02x, %v; want 0xA5, nil", got, err)
	}
}
