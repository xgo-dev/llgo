//go:build llgo && baremetal && (esp32c3 || esp32s3 || esp32s31)

package axp2101

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
)

// Open binds the AXP2101 at Addr on bus at the given SCL speed (0 selects
// 400 kHz, the board's I2C bus rate).
func Open(bus *i2c.Bus, speedHz int32) (*PMIC, error) {
	if bus == nil {
		return nil, esperr.Wrap("axp2101: open", ErrInvalidArg)
	}
	if speedHz == 0 {
		speedHz = 400000
	}
	dev, err := bus.Device(Addr, speedHz)
	if err != nil {
		return nil, err
	}
	p, err := New(dev)
	if err != nil {
		dev.Close()
		return nil, err
	}
	p.close = dev.Close
	return p, nil
}
