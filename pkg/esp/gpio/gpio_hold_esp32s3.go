//go:build esp32s3

// Pad hold for the ESP32-S3: RTC_CNTL_PAD_HOLD_REG bit n for the RTC pads
// 0..21 (rtc_io_desc hold_force = BIT(n)) and RTC_CNTL_DIG_PAD_HOLD_REG
// GPIO_HOLD_MASK[pin] = BIT(pin-21) for the digital pads 26..48
// (soc/esp32s3/gpio_periph.c, gpio_ll.h:471).
package gpio

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// padHoldReg returns the hold register and bit mask for a valid pin.
func padHoldReg(pin int32) (uintptr, uint32) {
	if pin < rtcioPinCount {
		return rtcCntlBase + rtcCntlPadHoldOff, uint32(1) << uint(pin)
	}
	return rtcCntlBase + rtcCntlDigPadHoldOff, uint32(1) << uint(pin-digHoldBitBase)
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
