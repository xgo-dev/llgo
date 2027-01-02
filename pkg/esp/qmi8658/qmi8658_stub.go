//go:build !(llgo && baremetal && (esp32c3 || esp32s3 || esp32s31))

package qmi8658

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
)

// Open binds the QMI8658 at Addr on an I2C bus.  Host builds report
// ErrUnsupported; use New with a fake Transport for host tests.
func Open(bus *i2c.Bus, speedHz int32) (*Device, error) {
	_ = bus
	_ = speedHz
	return nil, esperr.Wrap("qmi8658: open", ErrUnsupported)
}
