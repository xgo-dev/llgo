//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host build: there is no SPI bus to drive, so Open reports ErrUnsupported.
// The protocol driver itself is pure Go and is exercised on the host through
// the fake transport in the tests.
package sdcard

// Open reports ErrUnsupported on host builds.
func Open(cfg Config) (*Card, error) {
	_, _, _, _ = cfg.MOSI, cfg.MISO, cfg.SCLK, cfg.CS
	return nil, ErrUnsupported
}
