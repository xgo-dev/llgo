//go:build llgo && baremetal && esp32s31

package ota

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// Restart triggers a software reset of the S31 CPU core through the
// LP_AONCLKRST block, the same register the WiFi driver's reboot path uses.
func Restart() error {
	const reg = 0x2070103C // LP_AONCLKRST.hpcore0_reset_ctrl
	const swReset = 1 << 20
	mmio.Set32(reg, swReset)
	for {
	}
}
