//go:build llgo && baremetal && (esp32c3 || esp32s3 || esp32s31)

package qmi8658

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
)

// Open binds the QMI8658 at Addr on bus at speedHz (0 selects 400 kHz).
func Open(bus *i2c.Bus, speedHz int32) (*Device, error) {
	if bus == nil {
		return nil, esperr.Wrap("qmi8658: open", ErrInvalidArg)
	}
	if speedHz == 0 {
		speedHz = 400000
	}
	dev, err := bus.Device(Addr, speedHz)
	if err != nil {
		return nil, err
	}
	d, err := New(dev)
	if err != nil {
		dev.Close()
		return nil, err
	}
	d.close = dev.Close
	return d, nil
}
