//go:build llgo && baremetal && esp32s3.flash

package ota

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// Restart triggers a software system reset of the S3 through the RTC_CNTL
// SW_SYS_RST bit. The S3 flash target boots this app from an OTA slot via
// the second-stage bootloader, so a reset makes the bootloader reread
// otadata and start the newly selected slot.
func Restart() error {
	const reg = 0x60008000     // RTC_CNTL_OPTIONS0_REG
	const swSysReset = 1 << 31 // RTC_CNTL_SW_SYS_RST
	mmio.Set32(reg, swSysReset)
	for {
	}
}
