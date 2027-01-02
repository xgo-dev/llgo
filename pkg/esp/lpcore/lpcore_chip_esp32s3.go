//go:build esp32s3

// Target constants for the ESP32-S3 ULP-RISC-V. The Wakeup values are the
// RTC_CNTL_ULP_CP_TIMER_REG fields that arm a wakeup source
// (components/soc/esp32s3/register/soc/rtc_cntl_reg.h:2675-2693).
package lpcore

// RamSize is the ULP-RISC-V program RAM size: the 8 KiB of RTC slow memory
// at 0x50000000..0x50002000 (also the memory sleep.Retention exposes).
const RamSize = 0x2000

// minImageSize is the smallest image: the reset vector instruction at
// offset 0 of the ULP RAM.
const minImageSize = 4

// Wakeup selects the ULP-RISC-V's wakeup sources: the RTC_CNTL_ULP_CP_TIMER
// bits that arm them.
type Wakeup uint32

const (
	// WakeupTimer lets the ULP timer start the core periodically
	// (RTC_CNTL_ULP_CP_SLP_TIMER_EN). SetTimerPeriod sets the period.
	WakeupTimer Wakeup = 1 << 31
	// WakeupGPIO starts the core on a ULP GPIO edge
	// (RTC_CNTL_ULP_CP_GPIO_WAKEUP_ENA).
	WakeupGPIO Wakeup = 1 << 29
)

// validWakeupMask is the set of wakeup sources this package accepts.
const validWakeupMask = uint32(WakeupTimer | WakeupGPIO)
