//go:build llgo && baremetal && esp32c3

package ota

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// Restart triggers a software reset of the C3 CPU core through the
// RTC_CNTL options register.
func Restart() error {
	const reg = 0x60008000 // RTC_CNTL_OPTIONS0_REG
	const swReset = 1 << 5 // RTC_CNTL_SW_PROCPU_RST
	mmio.Set32(reg, swReset)
	for {
	}
}
