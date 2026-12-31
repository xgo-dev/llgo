//go:build llgo && baremetal && (esp32s3 || esp32s31)

// The baremetal backend: binds the DWC2 register window to the volatile
// mmio accessors, runs the chip-specific clock/PHY bring-up (chipInit in
// usbhost_regs_esp32s3.go / usbhost_regs_esp32s31.go), and points the
// controller's delays at the cycle counter.
package usbhost

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

type hwRegs struct{}

func (hwRegs) Read(addr uintptr) uint32        { return mmio.Read32(addr) }
func (hwRegs) Write(addr uintptr, v uint32)    { mmio.Write32(addr, v) }
func (hwRegs) Set(addr uintptr, mask uint32)   { mmio.Set32(addr, mask) }
func (hwRegs) Clear(addr uintptr, mask uint32) { mmio.Clear32(addr, mask) }

var hw regWindow = hwRegs{}

// chipDelayUS spins for approximately us microseconds using the chip's
// free-running cycle counter. The tick rate is an upper bound on the CPU
// clock, so the spin is never shorter than requested.
func chipDelayUS(us uint32) {
	start := mmio.Cycles()
	for uint32(mmio.Cycles()-start) < us*chipTicksPerUS {
	}
}

var openController = func() (*controller, error) {
	initSentinels()
	if err := chipInit(hw); err != nil {
		return nil, err
	}
	c, err := newController(hw, chipUSBBase)
	if err != nil {
		return nil, err
	}
	c.waitUS = chipDelayUS
	c.idle = func() { time.Sleep(time.Millisecond) }
	return c, nil
}
