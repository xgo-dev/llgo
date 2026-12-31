//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

// Bare-metal backend: the card hangs off the GPSPI2 peripheral driven by
// pkg/esp/spi. Open() brings the bus up at the 400 kHz identification
// clock, runs the card's initialization sequence, then switches the bus to
// Config.Freq.
package sdcard

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/spi"
)

// hwTransport adapts pkg/esp/spi to the transport interface. CS is driven as
// a GPIO (the SPI bus runs in three-wire mode) so the 74 power-up clocks are
// issued with CS high and the whole command response sequence sees one
// unbroken CS low period. Transfer is the full-duplex byte exchange.
type hwTransport struct {
	cs gpio.Pin
}

func (hwTransport) xfer(tx, rx []byte) error {
	if _, err := spi.Transfer(tx, rx); err != nil {
		return esperr.Wrap("esp/sdcard: spi", err)
	}
	return nil
}

func (h hwTransport) selectCard() error {
	if err := h.cs.SetLevel(false); err != nil {
		return esperr.Wrap("esp/sdcard: select", err)
	}
	return nil
}

func (h hwTransport) deselect() error {
	if err := h.cs.SetLevel(true); err != nil {
		return esperr.Wrap("esp/sdcard: deselect", err)
	}
	return nil
}

// Open brings the SPI bus up, identifies the card at 400 kHz and then
// switches the bus to cfg.Freq (10 MHz when zero). On failure the bus is
// torn down again, so a failed Open leaves nothing initialized.
func Open(cfg Config) (*Card, error) {
	if !validFreq(cfg.Freq) {
		return nil, ErrInvalidArg
	}
	if cfg.Freq == 0 {
		cfg.Freq = spi.Freq10MHz
	}
	if cfg.CS < 0 {
		return nil, ErrInvalidArg
	}
	cs := gpio.Pin(cfg.CS)
	if err := cs.SetDirection(gpio.Output, gpio.PullNone); err != nil {
		return nil, esperr.Wrap("esp/sdcard: cs", err)
	}
	if err := cs.SetLevel(true); err != nil {
		return nil, esperr.Wrap("esp/sdcard: cs", err)
	}
	if err := spi.Init(cfg.MOSI, cfg.MISO, cfg.SCLK, spi.NoCS, spi.Freq400KHz); err != nil {
		return nil, err
	}
	c, err := newCard(hwTransport{cs: cs})
	if err != nil {
		_ = cs.SetLevel(true)
		spi.Deinit()
		return nil, err
	}
	c.closeFn = func() error {
		if err := cs.SetLevel(true); err != nil {
			_ = spi.Deinit()
			return esperr.Wrap("esp/sdcard: deselect", err)
		}
		return spi.Deinit()
	}
	// Above the 25 MHz default SD SPI limit the card must be switched to
	// high-speed mode (CMD6) while the bus is still at the identification
	// clock; 40 MHz is the only rate that needs it.
	if cfg.Freq > spi.Freq20MHz {
		if err := c.switchHighSpeed(); err != nil {
			_ = cs.SetLevel(true)
			spi.Deinit()
			return nil, err
		}
	}
	if err := spi.SetFrequency(cfg.Freq); err != nil {
		spi.Deinit()
		return nil, err
	}
	c.freq = cfg.Freq
	return c, nil
}
