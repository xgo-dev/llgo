//go:build esp32c3

// Pad hold for the ESP32-C3: RTC_CNTL_PAD_HOLD_REG for the RTC pads 0..5 and
// RTC_CNTL_DIG_PAD_HOLD_REG for the digital pads 6..21, the two registers
// gpio_ll_hold_en writes (esp_hal_gpio/esp32c3/include/hal/gpio_ll.h:448).
package gpio

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// padHoldReg returns the hold register and bit mask for a valid pin.
func padHoldReg(pin int32) (uintptr, uint32) {
	bit := uint32(1) << uint(pin)
	if pin <= rtcioHoldPinMax {
		return rtcCntlBase + rtcCntlPadHoldOff, bit
	}
	return rtcCntlBase + rtcCntlDigPadHoldOff, bit
}

// setPadHold sets or clears the pad's hold bit.
func setPadHold(pin int32, on bool) {
	addr, bit := padHoldReg(pin)
	if holdAccess != nil {
		holdAccess(addr, bit, on)
		return
	}
	if on {
		mmio.Set32(addr, bit)
	} else {
		mmio.Clear32(addr, bit)
	}
}
