// Package lcd drives small SPI TFT panels (ST7789 and ILI9341) from
// llgo-compiled Go code using the pkg/esp/spi and pkg/esp/gpio backends.
//
// The driver is intentionally framebuffer-free: Fill, DrawRect and SetPixel
// stream RGB565 pixels straight to the panel, so a 240x240 panel needs no
// 115 KiB RAM buffer. Flush is a no-op synchronization point (all writes are
// synchronous). The panel's CS line is held low across each window command
// and its pixel payload through spi.AcquireBus/ReleaseBus.
//
// # Wiring
//
//	MOSI -> SDA, SCLK -> SCL, CS -> CS, DC -> DC (or RS), RST -> RST
//
// MISO is unused by the panel; leave Config.MISO negative and the driver
// routes the SPI input to SCLK as a harmless dummy, or set it to a free pin.
// RST may be negative when the panel's reset pin is tied high.
//
// # Usage
//
//	if err := lcd.Init(lcd.Config{
//		Controller: lcd.ST7789, Width: 240, Height: 240,
//		MOSI: 11, SCLK: 12, CS: 10, DC: 13, RST: 14,
//		BGR: true, Invert: true,
//	}); err != nil { ... }
//	defer lcd.Deinit()
//	_ = lcd.Fill(lcd.RGB565(0, 0, 0))
//	_ = lcd.DrawRect(10, 10, 100, 50, lcd.RGB565(255, 0, 0))
//	_ = lcd.SetPixel(120, 120, 0xFFFF)
package lcd

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/spi"
)

const (
	errNotInit     = 0x7441
	errAlreadyInit = 0x7442
	errBadConfig   = 0x7443
	errBadRect     = 0x7444
)

var (
	ErrNotInit     *esperr.Error
	ErrAlreadyInit *esperr.Error
	ErrBadConfig   *esperr.Error
	ErrBadRect     *esperr.Error
)

func initSentinels() {
	ErrNotInit = esperr.NewSentinel("esp/lcd: not initialized", errNotInit, "")
	ErrAlreadyInit = esperr.NewSentinel("esp/lcd: already initialized", errAlreadyInit, "")
	ErrBadConfig = esperr.NewSentinel("esp/lcd: bad config", errBadConfig, "")
	ErrBadRect = esperr.NewSentinel("esp/lcd: rectangle outside panel", errBadRect, "")
}

// Controller selects the panel controller init sequence and command set.
type Controller uint8

const (
	ST7789 Controller = iota
	ILI9341
)

// Config describes the panel and its wiring. Width, Height, XOffset and
// YOffset are the panel's native (unrotated) dimensions and offsets;
// Rotation swaps the logical width/height and the offsets for odd quarter
// turns, matching the controller's MADCTL MV bit.
type Config struct {
	Controller Controller
	Width      int
	Height     int
	MOSI       int32
	MISO       int32 // unused; negative uses SCLK as a dummy input
	SCLK       int32
	CS         int32
	DC         int32
	RST        int32 // negative when reset is tied high
	Freq       uint32
	XOffset    int
	YOffset    int
	Rotation   uint8 // 0..3, clockwise quarter turns
	BGR        bool
	Invert     bool
}

// logicalSize returns the addressable dimensions in the panel's rotated
// orientation.
func (c Config) logicalSize() (w, h int) {
	if c.Rotation&1 != 0 {
		return c.Height, c.Width
	}
	return c.Width, c.Height
}

// logicalOffsets swaps the native panel offsets for the odd quarter turns
// that swap the controller's row and column axes.
func (c Config) logicalOffsets() (x, y int) {
	if c.Rotation&1 != 0 {
		return c.YOffset, c.XOffset
	}
	return c.XOffset, c.YOffset
}

// RGB565 packs an 8-bit RGB triple into the panel's 16-bit pixel format.
func RGB565(r, g, b uint8) uint16 {
	return uint16(r>>3)<<11 | uint16(g>>2)<<5 | uint16(b>>3)
}

type bus interface {
	write([]byte) error
	acquire() error
	release() error
	deinit() error
}

type pin interface {
	set(high bool) error
}

type spiBus struct{}

func (spiBus) write(b []byte) error {
	_, err := spi.Write(b)
	return err
}
func (spiBus) acquire() error { return spi.AcquireBus() }
func (spiBus) release() error { return spi.ReleaseBus() }
func (spiBus) deinit() error  { return spi.Deinit() }

type gpioPin struct{ p gpio.Pin }

func (g gpioPin) set(high bool) error { return g.p.SetLevel(high) }

// Injectable wiring so host tests exercise the protocol without hardware.
var (
	openBus = func(cfg Config) (bus, error) {
		miso := cfg.MISO
		if miso < 0 {
			miso = cfg.SCLK
		}
		freq := cfg.Freq
		if freq == 0 {
			freq = spi.Freq40MHz
		}
		if err := spi.Init(spi.Pin(cfg.MOSI), spi.Pin(miso), spi.Pin(cfg.SCLK),
			spi.Pin(cfg.CS), freq); err != nil {
			return nil, err
		}
		return spiBus{}, nil
	}
	openPin = func(p int32) (pin, error) {
		gp := gpio.Pin(p)
		if err := gp.SetDirection(gpio.Output, gpio.PullNone); err != nil {
			return nil, err
		}
		return gpioPin{p: gp}, nil
	}
	delay = time.Sleep
)

var (
	s_inited bool
	s_cfg    Config
	s_bus    bus
	s_dc     pin
)

func validPin(p int32) bool { return p >= 0 && p < 64 }

func validConfig(cfg Config) bool {
	if cfg.Controller != ST7789 && cfg.Controller != ILI9341 {
		return false
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 1024 || cfg.Height > 1024 {
		return false
	}
	if cfg.Rotation > 3 || cfg.XOffset < 0 || cfg.YOffset < 0 {
		return false
	}
	if !validPin(cfg.MOSI) || !validPin(cfg.SCLK) || !validPin(cfg.CS) || !validPin(cfg.DC) {
		return false
	}
	if cfg.MISO >= 0 && !validPin(cfg.MISO) {
		return false
	}
	if cfg.RST >= 0 && !validPin(cfg.RST) {
		return false
	}
	if cfg.Freq != 0 && cfg.Freq != spi.Freq10MHz && cfg.Freq != spi.Freq20MHz &&
		cfg.Freq != spi.Freq40MHz && cfg.Freq != spi.Freq80MHz {
		return false
	}
	return true
}

func madctl(cfg Config) byte {
	var v byte
	switch cfg.Rotation {
	case 1:
		v = 0x60 // MX | MV
	case 2:
		v = 0xC0 // MY | MX
	case 3:
		v = 0xA0 // MY | MV
	}
	if cfg.BGR {
		v |= 0x08
	}
	return v
}

// Init resets the panel, runs its controller init sequence and leaves the
// display on.
func Init(cfg Config) error {
	initSentinels()
	if s_inited {
		return ErrAlreadyInit
	}
	if !validConfig(cfg) {
		return ErrBadConfig
	}
	dc, err := openPin(cfg.DC)
	if err != nil {
		return err
	}
	var rst pin
	if cfg.RST >= 0 {
		rst, err = openPin(cfg.RST)
		if err != nil {
			return err
		}
		if err := rst.set(true); err != nil {
			return err
		}
		delay(10 * time.Millisecond)
		if err := rst.set(false); err != nil {
			return err
		}
		delay(10 * time.Millisecond)
		if err := rst.set(true); err != nil {
			return err
		}
		delay(120 * time.Millisecond)
	}
	if err := dc.set(false); err != nil {
		return err
	}
	b, err := openBus(cfg)
	if err != nil {
		return err
	}
	s_bus, s_dc = b, dc
	s_cfg = cfg
	if err := initPanel(); err != nil {
		s_bus = nil
		s_dc = nil
		_ = b.deinit()
		return err
	}
	s_inited = true
	return nil
}

// Deinit releases the SPI bus and forgets the panel configuration.
func Deinit() error {
	initSentinels()
	if !s_inited {
		return ErrNotInit
	}
	err := s_bus.deinit()
	s_inited = false
	s_bus = nil
	s_dc = nil
	return err
}

func initPanel() error {
	if s_cfg.Controller == ILI9341 {
		return initILI9341()
	}
	return initST7789()
}

func initST7789() error {
	// Minimal ST7789 bring-up: reset, sleep out, 16-bit RGB565, MADCTL,
	// porch/gate timing and the two gamma tables. Panels with a different
	// gate count can still be driven; only the visible window differs.
	if err := cmd(0x01); err != nil { // SWRESET
		return err
	}
	delay(150 * time.Millisecond)
	if err := cmd(0x11); err != nil { // SLPOUT
		return err
	}
	delay(120 * time.Millisecond)
	if err := cmd(0x3A, 0x55); err != nil { // COLMOD: 16-bit
		return err
	}
	if err := cmd(0x36, madctl(s_cfg)); err != nil { // MADCTL
		return err
	}
	if err := cmd(0xB2, 0x0C, 0x0C, 0x00, 0x33, 0x33); err != nil {
		return err
	}
	if err := cmd(0xB7, 0x35); err != nil {
		return err
	}
	if err := cmd(0xBB, 0x19); err != nil {
		return err
	}
	if err := cmd(0xC0, 0x2C); err != nil {
		return err
	}
	if err := cmd(0xC2, 0x01); err != nil {
		return err
	}
	if err := cmd(0xC3, 0x12); err != nil {
		return err
	}
	if err := cmd(0xC4, 0x20); err != nil {
		return err
	}
	if err := cmd(0xC6, 0x0F); err != nil {
		return err
	}
	if err := cmd(0xD0, 0xA4, 0xA1); err != nil {
		return err
	}
	if err := cmd(0xE0, 0xD0, 0x04, 0x0D, 0x11, 0x13, 0x2B, 0x3F,
		0x54, 0x4C, 0x18, 0x0D, 0x0B, 0x1F, 0x23); err != nil {
		return err
	}
	if err := cmd(0xE1, 0xD0, 0x04, 0x0C, 0x11, 0x13, 0x2C, 0x3F,
		0x44, 0x51, 0x2F, 0x1F, 0x1F, 0x20, 0x23); err != nil {
		return err
	}
	if s_cfg.Invert {
		if err := cmd(0x21); err != nil { // INVON
			return err
		}
	} else if err := cmd(0x20); err != nil { // INVOFF
		return err
	}
	if err := cmd(0x13); err != nil { // NORON
		return err
	}
	if err := cmd(0x29); err != nil { // DISPON
		return err
	}
	delay(20 * time.Millisecond)
	return nil
}

func initILI9341() error {
	if err := cmd(0x01); err != nil { // SWRESET
		return err
	}
	delay(150 * time.Millisecond)
	if err := cmd(0x11); err != nil { // SLPOUT
		return err
	}
	delay(120 * time.Millisecond)
	if err := cmd(0xCF, 0x00, 0xC1, 0x30); err != nil {
		return err
	}
	if err := cmd(0xED, 0x64, 0x03, 0x12, 0x81); err != nil {
		return err
	}
	if err := cmd(0xE8, 0x85, 0x00, 0x78); err != nil {
		return err
	}
	if err := cmd(0xCB, 0x39, 0x2C, 0x00, 0x34, 0x02); err != nil {
		return err
	}
	if err := cmd(0xF7, 0x20); err != nil {
		return err
	}
	if err := cmd(0xEA, 0x00, 0x00); err != nil {
		return err
	}
	if err := cmd(0xC0, 0x23); err != nil { // Power control VRH
		return err
	}
	if err := cmd(0xC1, 0x10); err != nil {
		return err
	}
	if err := cmd(0xC5, 0x3E, 0x28); err != nil { // VCM
		return err
	}
	if err := cmd(0xC7, 0x86); err != nil { // VMCTR
		return err
	}
	if err := cmd(0x36, madctl(s_cfg)); err != nil {
		return err
	}
	if err := cmd(0x3A, 0x55); err != nil { // COLMOD: 16-bit
		return err
	}
	if err := cmd(0xB1, 0x00, 0x18); err != nil { // FRMCTR1
		return err
	}
	if err := cmd(0xB6, 0x08, 0x82, 0x27); err != nil { // DFUNCTR
		return err
	}
	if err := cmd(0xF2, 0x00); err != nil { // 3Gamma disable
		return err
	}
	if s_cfg.Invert {
		if err := cmd(0x21); err != nil {
			return err
		}
	} else if err := cmd(0x20); err != nil {
		return err
	}
	if err := cmd(0x26, 0x01); err != nil { // Gamma curve 1
		return err
	}
	if err := cmd(0xE0, 0x0F, 0x31, 0x2B, 0x0C, 0x0E, 0x08, 0x4E,
		0xF1, 0x37, 0x07, 0x10, 0x03, 0x0E, 0x09, 0x00); err != nil {
		return err
	}
	if err := cmd(0xE1, 0x00, 0x0E, 0x14, 0x03, 0x11, 0x07, 0x31,
		0xC1, 0x48, 0x08, 0x0F, 0x0C, 0x31, 0x36, 0x0F); err != nil {
		return err
	}
	if err := cmd(0x29); err != nil { // DISPON
		return err
	}
	delay(20 * time.Millisecond)
	return nil
}

func (d *device) locked(fn func() error) error {
	if err := d.bus.acquire(); err != nil {
		return err
	}
	err := fn()
	if rerr := d.bus.release(); err == nil {
		err = rerr
	}
	return err
}

type device struct {
	bus bus
	dc  pin
}

func dev() *device { return &device{bus: s_bus, dc: s_dc} }

func (d *device) cmd(c byte, data ...byte) error {
	return d.locked(func() error {
		if err := d.dc.set(false); err != nil {
			return err
		}
		if err := d.bus.write([]byte{c}); err != nil {
			return err
		}
		if len(data) == 0 {
			return nil
		}
		if err := d.dc.set(true); err != nil {
			return err
		}
		return d.bus.write(data)
	})
}

func cmd(c byte, data ...byte) error { return dev().cmd(c, data...) }

func (d *device) writePixels(x0, y0, x1, y1 int, color uint16) error {
	return d.locked(func() error {
		if err := d.dc.set(false); err != nil {
			return err
		}
		if err := d.bus.write([]byte{0x2A}); err != nil {
			return err
		}
		if err := d.dc.set(true); err != nil {
			return err
		}
		offX, offY := s_cfg.logicalOffsets()
		xa, xb := x0+offX, x1+offX
		ya, yb := y0+offY, y1+offY
		if err := d.bus.write([]byte{byte(xa >> 8), byte(xa), byte(xb >> 8), byte(xb)}); err != nil {
			return err
		}
		if err := d.dc.set(false); err != nil {
			return err
		}
		if err := d.bus.write([]byte{0x2B}); err != nil {
			return err
		}
		if err := d.dc.set(true); err != nil {
			return err
		}
		if err := d.bus.write([]byte{byte(ya >> 8), byte(ya), byte(yb >> 8), byte(yb)}); err != nil {
			return err
		}
		if err := d.dc.set(false); err != nil {
			return err
		}
		if err := d.bus.write([]byte{0x2C}); err != nil {
			return err
		}
		if err := d.dc.set(true); err != nil {
			return err
		}
		n := (x1 - x0 + 1) * (y1 - y0 + 1) * 2
		return d.writeColor(n, color)
	})
}

func (d *device) writeColor(n int, color uint16) error {
	hi, lo := byte(color>>8), byte(color)
	var buf [512]byte
	for i := 0; i < len(buf); i += 2 {
		buf[i], buf[i+1] = hi, lo
	}
	for n > 0 {
		chunk := len(buf)
		if chunk > n {
			chunk = n
		}
		if err := d.bus.write(buf[:chunk]); err != nil {
			return err
		}
		n -= chunk
	}
	return nil
}

// Fill paints the whole panel with color.
func Fill(color uint16) error {
	initSentinels()
	if !s_inited {
		return ErrNotInit
	}
	w, h := s_cfg.logicalSize()
	return dev().writePixels(0, 0, w-1, h-1, color)
}

// DrawRect paints the axis-aligned rectangle (x,y,w,h) with color.
func DrawRect(x, y, w, h int, color uint16) error {
	initSentinels()
	if !s_inited {
		return ErrNotInit
	}
	sw, sh := s_cfg.logicalSize()
	if w <= 0 || h <= 0 || x < 0 || y < 0 || x >= sw || y >= sh ||
		w > sw-x || h > sh-y {
		return ErrBadRect
	}
	return dev().writePixels(x, y, x+w-1, y+h-1, color)
}

// SetPixel paints one pixel.
func SetPixel(x, y int, color uint16) error {
	initSentinels()
	if !s_inited {
		return ErrNotInit
	}
	sw, sh := s_cfg.logicalSize()
	if x < 0 || y < 0 || x >= sw || y >= sh {
		return ErrBadRect
	}
	return dev().writePixels(x, y, x, y, color)
}

// Flush is a synchronization point for callers that batch drawing; this
// driver writes synchronously, so it only checks that the panel is up.
func Flush() error {
	initSentinels()
	if !s_inited {
		return ErrNotInit
	}
	return nil
}
