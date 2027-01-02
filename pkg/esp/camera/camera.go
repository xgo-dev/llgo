// Package camera provides a minimal register-level DVP camera capture path
// for the ESP32-S3 LCD_CAM peripheral.
//
// The camera sensor's 8-bit parallel data, PCLK, VSYNC and DE/HREF signals
// are routed through the GPIO matrix to the LCD_CAM camera block; a static
// AHB-GDMA RX chain writes one frame into the package's internal frame
// buffer and Capture copies it to the caller's slice. This first version is
// S3-only: the S31 has the same LCD_CAM DVP block, but its camera DMA is on
// the AXI GDMA engine rather than the AHB GDMA the S3 uses.
//
// # Usage
//
//	c := camera.Config{
//		Width: 320, Height: 240,
//		Data: [8]int32{4, 5, 6, 7, 15, 16, 17, 18},
//		VSYNC: 3, DE: 2, PCLK: 1, XCLK: 0,
//	}
//	if err := camera.Init(c); err != nil { ... }
//	buf := make([]byte, c.Width*c.Height)
//	n, err := camera.Capture(buf, 1000)
//
// The captured bytes are the raw 8-bit samples as the DVP bus delivered
// them (one byte per PCLK while DE is high). Configure the sensor's output
// format before Init; this driver does not talk to the sensor over SCCB.
package camera

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

const (
	errNotInit     = 0x7451
	errAlreadyInit = 0x7452
	errBadConfig   = 0x7453
	errBadFrame    = 0x7454
	errTimeout     = 0x7455
	errDMA         = 0x7456
	errUnsupported = 0x7F00
)

var (
	ErrNotInit     *esperr.Error
	ErrAlreadyInit *esperr.Error
	ErrBadConfig   *esperr.Error
	ErrBadFrame    *esperr.Error
	ErrTimeout     *esperr.Error
	ErrDMA         *esperr.Error
	ErrUnsupported *esperr.Error
)

func initSentinels() {
	ErrNotInit = esperr.NewSentinel("esp/camera: not initialized", errNotInit, "")
	ErrAlreadyInit = esperr.NewSentinel("esp/camera: already initialized", errAlreadyInit, "")
	ErrBadConfig = esperr.NewSentinel("esp/camera: bad config", errBadConfig, "")
	ErrBadFrame = esperr.NewSentinel("esp/camera: buffer too small", errBadFrame, "")
	ErrTimeout = esperr.NewSentinel("esp/camera: capture timeout", errTimeout, "")
	ErrDMA = esperr.NewSentinel("esp/camera: GDMA error", errDMA, "")
	ErrUnsupported = esperr.NewSentinel("esp/camera: unsupported", errUnsupported, "")
}

func errOf(code int32) error {
	switch code {
	case 0:
		return nil
	case errNotInit:
		return ErrNotInit
	case errAlreadyInit:
		return ErrAlreadyInit
	case errBadConfig:
		return ErrBadConfig
	case errBadFrame:
		return ErrBadFrame
	case errTimeout:
		return ErrTimeout
	case errDMA:
		return ErrDMA
	case errUnsupported:
		return ErrUnsupported
	}
	return esperr.Coded(code, "")
}

// MaxFrameBytes is the size of the static capture buffer (320x240 8-bit).
const MaxFrameBytes = 320 * 240

// Config describes the DVP pins and frame geometry.
type Config struct {
	Width    int
	Height   int
	Data     [8]int32 // D0..D7 in the sensor's bit order
	VSYNC    int32
	DE       int32
	PCLK     int32
	XCLK     int32
	XCLKFreq uint32 // sensor clock; 0 = 20 MHz; must divide the 40 MHz XTAL
}

func validPinS3(p int32) bool {
	return p >= 0 && p < 49 && !(p >= 22 && p <= 25)
}

func validConfig(c Config) bool {
	if c.Width <= 0 || c.Height <= 0 || c.Width*c.Height > MaxFrameBytes {
		return false
	}
	if c.Width > 4095 || c.Height > 4095 {
		return false
	}
	for _, p := range c.Data {
		if !validPinS3(p) {
			return false
		}
	}
	if !validPinS3(c.VSYNC) || !validPinS3(c.DE) || !validPinS3(c.PCLK) || !validPinS3(c.XCLK) {
		return false
	}
	freq := c.XCLKFreq
	if freq == 0 {
		freq = 20_000_000
	}
	if freq > 20_000_000 || 40_000_000%freq != 0 {
		return false
	}
	// CAM_CLKM_DIV_NUM is an 8-bit field and the HAL requires a divider
	// of at least 2. Reject frequencies whose divider would not fit
	// instead of letting the shift spill into neighboring control fields.
	div := 40_000_000 / freq
	if div < 2 || div > 255 {
		return false
	}
	return true
}

var (
	s_inited     bool
	s_cfg        Config
	s_frameBytes int
)

// Init configures the LCD_CAM DVP block, routes the pins and connects the
// AHB-GDMA RX channel to the camera trigger.
func Init(cfg Config) error {
	initSentinels()
	if s_inited {
		return ErrAlreadyInit
	}
	if !validConfig(cfg) {
		return ErrBadConfig
	}
	s_cfg = cfg
	if err := errOf(init_()); err != nil {
		s_cfg = Config{}
		return err
	}
	s_frameBytes = cfg.Width * cfg.Height
	s_inited = true
	return nil
}

// Capture waits for one frame (VSYNC end) and copies it into buf. The caller
// must pass a slice of at least Width*Height bytes.
func Capture(buf []byte, timeoutMs int32) (int, error) {
	initSentinels()
	if !s_inited {
		return 0, ErrNotInit
	}
	if len(buf) < s_frameBytes {
		return 0, ErrBadFrame
	}
	n, code := capture_(&buf[0], int32(s_frameBytes), timeoutMs)
	if err := errOf(code); err != nil {
		return 0, err
	}
	return int(n), nil
}

// Deinit stops capture, releases the GDMA channel and powers the block down.
func Deinit() error {
	initSentinels()
	if !s_inited {
		return ErrNotInit
	}
	err := errOf(deinit_())
	s_inited = false
	s_frameBytes = 0
	return err
}
