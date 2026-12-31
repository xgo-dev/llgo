//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package lcd

import (
	"errors"
	"testing"
	"time"
)

var errTest = errors.New("lcd test failure")

type fakeBus struct {
	writes      [][]byte
	writeN      int
	acquireN    int
	releaseN    int
	deinitN     int
	failWriteAt int // 0 = never fail; otherwise 1-based write index
	failAcquire bool
	failRelease bool
	failDeinit  bool
}

func (b *fakeBus) write(p []byte) error {
	b.writeN++
	if b.failWriteAt > 0 && b.writeN == b.failWriteAt {
		return errTest
	}
	cp := append([]byte(nil), p...)
	b.writes = append(b.writes, cp)
	return nil
}
func (b *fakeBus) acquire() error {
	b.acquireN++
	if b.failAcquire {
		return errTest
	}
	return nil
}
func (b *fakeBus) release() error {
	b.releaseN++
	if b.failRelease {
		return errTest
	}
	return nil
}
func (b *fakeBus) deinit() error {
	b.deinitN++
	if b.failDeinit {
		return errTest
	}
	return nil
}

type fakePin struct {
	levels []bool
	n      int
	failAt int // 1-based set call
}

func (p *fakePin) set(high bool) error {
	p.n++
	if p.failAt > 0 && p.n == p.failAt {
		return errTest
	}
	p.levels = append(p.levels, high)
	return nil
}

type fakeWiring struct {
	bus        *fakeBus
	pins       map[int32]*fakePin
	openFail   int32 // pin number whose open fails (-1 none)
	busOpenErr bool
}

func resetLCD() {
	s_inited = false
	s_cfg = Config{}
	s_bus = nil
	s_dc = nil
}

func installWiring(t *testing.T, w *fakeWiring) {
	t.Helper()
	oldBus, oldPin, oldDelay := openBus, openPin, delay
	t.Cleanup(func() {
		openBus, openPin, delay = oldBus, oldPin, oldDelay
		resetLCD()
	})
	w.bus = &fakeBus{}
	w.pins = map[int32]*fakePin{}
	openBus = func(cfg Config) (bus, error) {
		if w.busOpenErr {
			return nil, errTest
		}
		return w.bus, nil
	}
	openPin = func(p int32) (pin, error) {
		if p == w.openFail {
			return nil, errTest
		}
		fp := w.pins[p]
		if fp == nil {
			fp = &fakePin{}
			w.pins[p] = fp
		}
		return fp, nil
	}
	delay = func(time.Duration) {}
}

func testConfig(ctrl Controller) Config {
	return Config{
		Controller: ctrl, Width: 16, Height: 16,
		MOSI: 11, SCLK: 12, CS: 10, DC: 13, RST: 14,
		BGR: true, Invert: true,
	}
}

func hasWrite(b *fakeBus, seq ...byte) bool {
	for _, w := range b.writes {
		if len(w) == len(seq) {
			ok := true
			for i := range seq {
				if w[i] != seq[i] {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
	}
	return false
}

func totalPixelBytes(b *fakeBus) int {
	n := 0
	for _, w := range b.writes {
		n += len(w)
	}
	return n
}

func TestValidConfigAndHelpers(t *testing.T) {
	valid := testConfig(ST7789)
	if !validConfig(valid) {
		t.Fatal("valid config rejected")
	}
	noMiso := valid
	noMiso.MISO = -1
	noMiso.RST = -1
	noMiso.Freq = 0
	if !validConfig(noMiso) {
		t.Fatal("optional MISO/RST/Freq rejected")
	}
	for _, mut := range []func(*Config){
		func(c *Config) { c.Controller = 2 },
		func(c *Config) { c.Width = 0 },
		func(c *Config) { c.Width = 1025 },
		func(c *Config) { c.Height = 0 },
		func(c *Config) { c.Height = 1025 },
		func(c *Config) { c.Rotation = 4 },
		func(c *Config) { c.XOffset = -1 },
		func(c *Config) { c.YOffset = -1 },
		func(c *Config) { c.MOSI = -1 },
		func(c *Config) { c.SCLK = 64 },
		func(c *Config) { c.CS = -1 },
		func(c *Config) { c.DC = 64 },
		func(c *Config) { c.MISO = 64 },
		func(c *Config) { c.RST = 64 },
		func(c *Config) { c.Freq = 12345 },
	} {
		c := valid
		mut(&c)
		if validConfig(c) {
			t.Errorf("invalid config accepted: %+v", c)
		}
	}
	want := map[uint8]byte{0: 0x00, 1: 0x60, 2: 0xC0, 3: 0xA0}
	for rot, w := range want {
		c := valid
		c.BGR = false
		c.Rotation = rot
		if got := madctl(c); got != w {
			t.Errorf("madctl rot %d = %#x, want %#x", rot, got, w)
		}
		c.BGR = true
		if got := madctl(c); got != w|0x08 {
			t.Errorf("madctl BGR rot %d = %#x", rot, got)
		}
	}
	if got := RGB565(0, 0, 0); got != 0 {
		t.Errorf("RGB565 black = %#x", got)
	}
	if got := RGB565(255, 255, 255); got != 0xFFFF {
		t.Errorf("RGB565 white = %#x", got)
	}
	if got := RGB565(255, 0, 0); got != 0xF800 {
		t.Errorf("RGB565 red = %#x", got)
	}
}

func TestDefaultWiringMethods(t *testing.T) {
	if err := (spiBus{}).write([]byte{1}); err == nil {
		t.Error("spiBus.write on host should fail")
	}
	if err := (spiBus{}).acquire(); err == nil {
		t.Error("spiBus.acquire on host should fail")
	}
	if err := (spiBus{}).release(); err == nil {
		t.Error("spiBus.release on host should fail")
	}
	if err := (spiBus{}).deinit(); err == nil {
		t.Error("spiBus.deinit on host should fail")
	}
	if err := (gpioPin{}).set(true); err == nil {
		t.Error("gpioPin.set on host should fail")
	}
}

func TestInitErrorsAndCleanup(t *testing.T) {
	resetLCD()
	if err := Deinit(); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Deinit before Init: %v", err)
	}
	if err := Fill(0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Fill before Init: %v", err)
	}
	if err := DrawRect(0, 0, 1, 1, 0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("DrawRect before Init: %v", err)
	}
	if err := SetPixel(0, 0, 0); !errors.Is(err, ErrNotInit) {
		t.Fatalf("SetPixel before Init: %v", err)
	}
	if err := Flush(); !errors.Is(err, ErrNotInit) {
		t.Fatalf("Flush before Init: %v", err)
	}
	w := &fakeWiring{}
	installWiring(t, w)
	bad := testConfig(ST7789)
	bad.Width = 0
	if err := Init(bad); !errors.Is(err, ErrBadConfig) {
		t.Fatalf("bad config: %v", err)
	}
	w.openFail = 13 // DC open
	if err := Init(testConfig(ST7789)); err == nil {
		t.Fatal("DC open failure not reported")
	}
	w.openFail = 14 // RST open
	if err := Init(testConfig(ST7789)); err == nil {
		t.Fatal("RST open failure not reported")
	}
	w.openFail = -1
	// RST set failure (first set call).
	w2 := &fakeWiring{}
	installWiring(t, w2)
	rst := &fakePin{failAt: 1}
	w2.pins[14] = rst
	if err := Init(testConfig(ST7789)); err == nil {
		t.Fatal("RST set failure not reported")
	}
	// DC set failure during Init.
	w3 := &fakeWiring{}
	installWiring(t, w3)
	w3.pins[13] = &fakePin{failAt: 1}
	if err := Init(testConfig(ST7789)); err == nil {
		t.Fatal("DC set failure not reported")
	}
	// Bus open failure.
	w4 := &fakeWiring{busOpenErr: true}
	installWiring(t, w4)
	if err := Init(testConfig(ST7789)); err == nil {
		t.Fatal("bus open failure not reported")
	}
	// Init command failure cleans up the bus and state.
	w5 := &fakeWiring{}
	installWiring(t, w5)
	w5.bus.failWriteAt = 1
	if err := Init(testConfig(ST7789)); err == nil {
		t.Fatal("init command failure not reported")
	}
	if s_inited || w5.bus.deinitN != 1 {
		t.Fatalf("failed Init left state=%v deinit=%d", s_inited, w5.bus.deinitN)
	}
	// Already initialized.
	w6 := &fakeWiring{}
	installWiring(t, w6)
	if err := Init(testConfig(ST7789)); err != nil {
		t.Fatal(err)
	}
	if err := Init(testConfig(ST7789)); !errors.Is(err, ErrAlreadyInit) {
		t.Fatalf("second Init: %v", err)
	}
	if err := Deinit(); err != nil {
		t.Fatal(err)
	}
}

func TestCmdAndWritePixelsBranches(t *testing.T) {
	resetLCD()
	w := &fakeWiring{}
	installWiring(t, w)
	if err := Init(testConfig(ST7789)); err != nil {
		t.Fatal(err)
	}
	dc := w.pins[13]
	// cmd: DC-low failure, command-write failure, DC-high failure, data-write failure.
	dc.failAt = dc.n + 1
	if err := cmd(0x3A, 0x55); err == nil {
		t.Fatal("cmd DC-low failure not reported")
	}
	dc.failAt = 0
	w.bus.writeN = 0
	w.bus.failWriteAt = 1
	if err := cmd(0x3A, 0x55); err == nil {
		t.Fatal("cmd command-write failure not reported")
	}
	w.bus.failWriteAt = 0
	dc.failAt = dc.n + 2 // first set succeeds, second (DC high) fails
	if err := cmd(0x3A, 0x55); err == nil {
		t.Fatal("cmd DC-high failure not reported")
	}
	dc.failAt = 0
	w.bus.writeN = 0
	w.bus.failWriteAt = 2 // data write fails
	if err := cmd(0x3A, 0x55); err == nil {
		t.Fatal("cmd data-write failure not reported")
	}
	w.bus.failWriteAt = 0
	// writePixels: fail each DC set in turn.
	for i := 0; i < 6; i++ {
		dc.failAt = dc.n + i + 1
		if err := SetPixel(0, 0, 0); err == nil {
			t.Fatalf("writePixels DC set %d failure not reported", i)
		}
		dc.failAt = 0
	}
}

func TestInitSuccessBothControllers(t *testing.T) {
	for _, ctrl := range []Controller{ST7789, ILI9341} {
		resetLCD()
		w := &fakeWiring{}
		installWiring(t, w)
		cfg := testConfig(ctrl)
		if err := Init(cfg); err != nil {
			t.Fatalf("controller %d Init: %v", ctrl, err)
		}
		if !s_inited {
			t.Fatal("not inited after success")
		}
		if len(w.pins[14].levels) != 3 || !w.pins[14].levels[0] || w.pins[14].levels[1] || !w.pins[14].levels[2] {
			t.Fatalf("reset pulse = %v", w.pins[14].levels)
		}
		if !hasWrite(w.bus, 0x3A) || !hasWrite(w.bus, 0x55) {
			t.Fatal("missing COLMOD")
		}
		if ctrl == ILI9341 && (!hasWrite(w.bus, 0xCF) || !hasWrite(w.bus, 0x00, 0xC1, 0x30)) {
			t.Fatal("missing ILI9341 CF command")
		}
		if ctrl == ST7789 && (!hasWrite(w.bus, 0xB2) || !hasWrite(w.bus, 0x0C, 0x0C, 0x00, 0x33, 0x33)) {
			t.Fatal("missing ST7789 B2 command")
		}
		if !hasWrite(w.bus, 0x29) {
			t.Fatal("missing DISPON")
		}
		if err := Flush(); err != nil {
			t.Fatal(err)
		}
		if err := Deinit(); err != nil {
			t.Fatal(err)
		}
		if w.bus.deinitN != 1 {
			t.Fatalf("deinit count = %d", w.bus.deinitN)
		}
		resetLCD()
	}
}

func TestInitFailureSweep(t *testing.T) {
	for _, ctrl := range []Controller{ST7789, ILI9341} {
		limit := 80
		if ctrl == ILI9341 {
			limit = 160
		}
		for failAt := 1; failAt <= limit; failAt++ {
			resetLCD()
			w := &fakeWiring{}
			installWiring(t, w)
			w.bus.failWriteAt = failAt
			err := Init(testConfig(ctrl))
			if err == nil {
				// Reached past the last write; clean up and stop sweeping.
				if d := Deinit(); d != nil {
					t.Fatalf("cleanup deinit: %v", d)
				}
				break
			}
			if s_inited {
				t.Fatalf("controller %d failAt %d left inited", ctrl, failAt)
			}
			if w.bus.deinitN != 1 {
				t.Fatalf("controller %d failAt %d deinit=%d", ctrl, failAt, w.bus.deinitN)
			}
		}
	}
}

func TestRotationSwapsLogicalGeometry(t *testing.T) {
	resetLCD()
	w := &fakeWiring{}
	installWiring(t, w)
	cfg := testConfig(ST7789)
	cfg.Width, cfg.Height = 16, 10
	cfg.XOffset, cfg.YOffset = 2, 3
	cfg.Rotation = 1
	if err := Init(cfg); err != nil {
		t.Fatal(err)
	}
	if w, h := s_cfg.logicalSize(); w != 10 || h != 16 {
		t.Fatalf("logicalSize = %d x %d, want 10 x 16", w, h)
	}
	if x, y := s_cfg.logicalOffsets(); x != 3 || y != 2 {
		t.Fatalf("logicalOffsets = %d,%d, want 3,2", x, y)
	}
	startWrites := len(w.bus.writes)
	if err := Fill(0x1234); err != nil {
		t.Fatal(err)
	}
	// Rotated 16x10 panel: logical window is 10x16, offsets are swapped.
	if !hasWrite(w.bus, 0x00, 0x03, 0x00, 0x0C) ||
		!hasWrite(w.bus, 0x00, 0x02, 0x00, 0x11) {
		t.Fatalf("rotated Fill window missing (writes=%d)", len(w.bus.writes)-startWrites)
	}
	if err := DrawRect(0, 0, 10, 16, 0); err != nil {
		t.Fatalf("logical full panel rect: %v", err)
	}
	for _, r := range [][4]int{{0, 0, 11, 1}, {0, 0, 1, 17}, {9, 15, 2, 1}} {
		if err := DrawRect(r[0], r[1], r[2], r[3], 0); !errors.Is(err, ErrBadRect) {
			t.Errorf("rotated DrawRect %v = %v", r, err)
		}
	}
	if err := SetPixel(9, 15, 0); err != nil {
		t.Fatalf("logical last pixel: %v", err)
	}
	if err := SetPixel(10, 0, 0); !errors.Is(err, ErrBadRect) {
		t.Errorf("rotated SetPixel x out of range = %v", err)
	}
	if err := SetPixel(0, 16, 0); !errors.Is(err, ErrBadRect) {
		t.Errorf("rotated SetPixel y out of range = %v", err)
	}
	// Rotation 2 keeps the native dimensions and offsets.
	cfg.Rotation = 2
	if err := Deinit(); err != nil {
		t.Fatal(err)
	}
	resetLCD()
	if err := Init(cfg); err != nil {
		t.Fatal(err)
	}
	if w, h := s_cfg.logicalSize(); w != 16 || h != 10 {
		t.Fatalf("rotation 2 logicalSize = %d x %d, want 16 x 10", w, h)
	}
	if x, y := s_cfg.logicalOffsets(); x != 2 || y != 3 {
		t.Fatalf("rotation 2 logicalOffsets = %d,%d, want 2,3", x, y)
	}
}

func TestDrawOperationsAndErrors(t *testing.T) {
	resetLCD()
	w := &fakeWiring{}
	installWiring(t, w)
	cfg := testConfig(ST7789)
	cfg.Width, cfg.Height = 17, 17
	cfg.XOffset, cfg.YOffset = 2, 3
	if err := Init(cfg); err != nil {
		t.Fatal(err)
	}
	// Fill: 17*17*2 = 578 bytes -> two 512/66 chunks.
	startWrites := len(w.bus.writes)
	if err := Fill(0x1234); err != nil {
		t.Fatal(err)
	}
	if !hasWrite(w.bus, 0x2C) {
		t.Fatal("Fill did not send RAMWR")
	}
	// Check window coordinates include offsets (x0=2,x1=18,y0=3,y1=19).
	if !hasWrite(w.bus, 0x00, 0x02, 0x00, 0x12) ||
		!hasWrite(w.bus, 0x00, 0x03, 0x00, 0x13) {
		t.Fatal("Fill window offsets missing")
	}
	pix := 0
	for _, wr := range w.bus.writes[startWrites:] {
		pix += len(wr)
	}
	if pix < 578 {
		t.Fatalf("Fill pixel payload too short: %d", pix)
	}
	// DrawRect valid and invalid.
	if err := DrawRect(2, 3, 4, 5, 0xF800); err != nil {
		t.Fatal(err)
	}
	maxInt := int(^uint(0) >> 1)
	for _, r := range [][4]int{{-1, 0, 1, 1}, {0, -1, 1, 1}, {0, 0, 0, 1}, {0, 0, 1, 0},
		{0, 0, 18, 1}, {0, 0, 1, 18}, {maxInt, 0, 1, 1}, {0, 0, maxInt, 1}} {
		if err := DrawRect(r[0], r[1], r[2], r[3], 0); !errors.Is(err, ErrBadRect) {
			t.Errorf("DrawRect %v = %v", r, err)
		}
	}
	if err := SetPixel(16, 16, 0xABCD); err != nil {
		t.Fatal(err)
	}
	if err := SetPixel(-1, 0, 0); !errors.Is(err, ErrBadRect) {
		t.Fatalf("SetPixel negative: %v", err)
	}
	if err := SetPixel(17, 0, 0); !errors.Is(err, ErrBadRect) {
		t.Fatalf("SetPixel out of range: %v", err)
	}
	if err := SetPixel(0, 17, 0); !errors.Is(err, ErrBadRect) {
		t.Fatalf("SetPixel out of range y: %v", err)
	}
	// Bus acquire/release/pin/ write failures on SetPixel.
	w.bus.failAcquire = true
	if err := SetPixel(0, 0, 0); err == nil {
		t.Fatal("acquire failure not reported")
	}
	w.bus.failAcquire = false
	w.bus.failRelease = true
	if err := SetPixel(0, 0, 0); err == nil {
		t.Fatal("release failure not reported")
	}
	w.bus.failRelease = false
	// Pin failure on DC set during SetPixel.
	dc := w.pins[13]
	dc.failAt = dc.n + 1
	if err := SetPixel(0, 0, 0); err == nil {
		t.Fatal("DC pin failure not reported")
	}
	dc.failAt = 0
	// Fail each bus write in SetPixel and check cleanup/release still happens.
	for failAt := 1; failAt <= 8; failAt++ {
		w.bus.writeN = 0
		w.bus.failWriteAt = failAt
		beforeRel := w.bus.releaseN
		err := SetPixel(0, 0, 0)
		w.bus.failWriteAt = 0
		if err == nil {
			break
		}
		if w.bus.releaseN != beforeRel+1 {
			t.Fatalf("SetPixel write failure %d did not release bus", failAt)
		}
	}
	// Deinit error is returned but state is cleared.
	w.bus.failDeinit = true
	if err := Deinit(); err == nil {
		t.Fatal("deinit failure not reported")
	}
	if s_inited {
		t.Fatal("Deinit failure left s_inited true")
	}
}
