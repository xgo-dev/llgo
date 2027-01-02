//go:build !(llgo && baremetal && (esp32c3 || esp32s3 || esp32s31))

package axp2101

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
)

// Open binds the AXP2101 on an already-created I2C bus.  Host builds have no
// hardware I2C controller, so this reports ErrUnsupported; use New with a
// fake Transport for host tests.
func Open(bus *i2c.Bus, speedHz int32) (*PMIC, error) {
	_ = bus
	_ = speedHz
	return nil, esperr.Wrap("axp2101: open", ErrUnsupported)
}
