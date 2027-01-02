//go:build esp32s31

// Pad hold for the ESP32-S31: the LP system block's pad-hold and HP GPIO
// hold-control registers (lp_system_reg.h; gpio_ll_hold_en, gpio_ll.h:580).
// Pads 0..7 are the LP/RTC pads and use PADCTRL.pad_hold[15:8]; pads 8..39
// use HP_GPIO_O_HOLD_CTRL0; pads 40..61 use HP_GPIO_O_HOLD_CTRL1.
package gpio

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// padHoldReg returns the hold register and bit mask for a valid pin.
func padHoldReg(pin int32) (uintptr, uint32) {
	switch {
	case pin < lpSysRtcioPinCount:
		return lpSysBase + lpSysPadCtrlOff, uint32(1) << uint(uint32(pin)+lpSysPadHoldBase)
	case pin < lpSysRtcioPinCount+32:
		return lpSysBase + lpSysHpGpioOHoldCtrl0Off, uint32(1) << uint(pin-lpSysRtcioPinCount)
	default:
		return lpSysBase + lpSysHpGpioOHoldCtrl1Off, uint32(1) << uint(pin-lpSysRtcioPinCount-32)
	}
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
