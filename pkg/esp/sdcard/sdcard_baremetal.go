//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

// Bare-metal backend: the card hangs off the GPSPI2 peripheral driven by
// pkg/esp/spi. Open() brings the bus up at the 400 kHz identification
// clock, runs the card's initialization sequence, then switches the bus to
// Config.Freq.
package sdcard

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/spi"
)

// hwTransport adapts pkg/esp/spi to the transport interface: AcquireBus
// keeps CS asserted across the command/response sequence (ReleaseBus drops
// it), and Transfer is the full-duplex byte exchange.
type hwTransport struct{}

func (hwTransport) xfer(tx, rx []byte) error {
	if _, err := spi.Transfer(tx, rx); err != nil {
		return esperr.Wrap("esp/sdcard: spi", err)
	}
	return nil
}

func (hwTransport) selectCard() error {
	if err := spi.AcquireBus(); err != nil {
		return esperr.Wrap("esp/sdcard: select", err)
	}
	return nil
}

func (hwTransport) deselect() error {
	if err := spi.ReleaseBus(); err != nil {
		return esperr.Wrap("esp/sdcard: deselect", err)
	}
	return nil
}

// Open brings the SPI bus up, identifies the card at 400 kHz and then
// switches the bus to cfg.Freq (10 MHz when zero). On failure the bus is
// torn down again, so a failed Open leaves nothing initialized.
func Open(cfg Config) (*Card, error) {
	if cfg.Freq == 0 {
		cfg.Freq = spi.Freq10MHz
	}
	switch cfg.Freq {
	case spi.Freq10MHz, spi.Freq20MHz, spi.Freq40MHz, spi.Freq80MHz:
	default:
		return nil, ErrInvalidArg
	}
	if err := spi.Init(cfg.MOSI, cfg.MISO, cfg.SCLK, cfg.CS, spi.Freq400KHz); err != nil {
		return nil, err
	}
	c, err := newCard(hwTransport{})
	if err != nil {
		spi.Deinit()
		return nil, err
	}
	c.closeFn = func() error { return spi.Deinit() }
	if err := spi.SetFrequency(cfg.Freq); err != nil {
		spi.Deinit()
		return nil, err
	}
	return c, nil
}
