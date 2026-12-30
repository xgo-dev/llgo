//go:build esp32s31

// ESP32-S31 register facts for the USB OTG HS controller (DWC2 v4.30a with
// the internal UTMI high-speed PHY). Every value is transcribed from the
// ESP-IDF v6.1.1 headers (paths relative to components/):
//
//	soc/esp32s31/register/soc/reg_base.h:8,21,79,81  USB_OTGHS 0x20300000,
//	                                     CNNT_SYS 0x20359000, HP_SYS_CLKRST
//	                                     0x20587000, HP_ALIVE_SYS 0x20589000
//	soc/esp32s31/ld/esp32s31.peripherals.ld:26  USB_UTMI 0x20380000
//	esp_hal_usb/esp32s31/include/hal/usb_utmi_ll.h  clock/reset/PHY sequence
//	soc/esp32s31/register/soc/hp_sys_clkrst_reg.h:1921  USB_OTGHS_CTRL0 +0xac
//	soc/esp32s31/register/soc/cnnt_sys_struct.h:223  USB_OTG20_CTRL +0x30
//	soc/esp32s31/register/soc/hp_alive_sys_reg.h:229,724  USB_CTRL +0x24,
//	                                     USB_OTGHS_CTRL +0xb0
//	soc/esp32s31/register/soc/usb_utmi_struct.h:210  UTMI fc_06 +0x18
package usbhost

const (
	chipUSBBase uintptr = 0x20300000

	// Cycle counter ticks per microsecond (RISC-V cycle CSR at 160 MHz).
	chipTicksPerUS = 160

	s31HpSysClkrstBase uintptr = 0x20587000
	s31UsbOtghsCtrl0   uintptr = 0xac
	s31UsbApbClkEn     uint32  = 1 << 0
	s31UsbSysClkEn     uint32  = 1 << 1

	s31CnntSysBase    uintptr = 0x20359000
	s31UsbOtg20Ctrl   uintptr = 0x30
	s31UsbUtmifsClkEn uint32  = 1 << 23
	s31UsbPhyrefSelM  uint32  = 0x3 << 25
	s31UsbPhyrefClkEn uint32  = 1 << 27
	s31UsbPhyRstEn    uint32  = 1 << 29
	s31UsbAhbRstEn    uint32  = 1 << 30
	s31UsbApbRstEn    uint32  = 1 << 31

	s31HpAliveBase    uintptr = 0x20589000
	s31UsbCtrl        uintptr = 0x24
	s31UsbDmPulldown  uint32  = 1 << 2
	s31UsbDpPulldown  uint32  = 1 << 3
	s31UsbOtghsCtrl   uintptr = 0xb0
	s31UsbPllForceEn  uint32  = 1 << 0
	s31UsbPllEn       uint32  = 1 << 1
	s31UsbSuspForceEn uint32  = 1 << 2
	s31UsbOtgSuspM    uint32  = 1 << 7

	s31UsbUtmiBase uintptr = 0x20380000
	s31UsbUtmiFc06 uintptr = 0x18
	s31UsbLsParEn  uint32  = 1 << 0
	s31UsbLsKpalv  uint32  = 1 << 3
)

// chipInit brings up the S31 USB OTG HS block following IDF's
// _usb_utmi_hal_init: enable the APB/SYS/UTMI/PHY-ref clocks, let the DWC2
// core drive PHY suspend/PLL, reset the PHY before the controller, enable
// host-mode pull-downs, release OTG suspend and configure the UTMI
// low-speed keep-alive.
func chipInit(reg regWindow) error {
	reg.Set(s31HpSysClkrstBase+s31UsbOtghsCtrl0, s31UsbApbClkEn|s31UsbSysClkEn)

	cnnt := s31CnntSysBase + s31UsbOtg20Ctrl
	v := reg.Read(cnnt)
	v &^= s31UsbPhyrefSelM // 12 MHz PHY reference clock
	v |= s31UsbUtmifsClkEn | s31UsbPhyrefClkEn
	reg.Write(cnnt, v)

	aliveCtrl := s31HpAliveBase + s31UsbOtghsCtrl
	reg.Clear(aliveCtrl, s31UsbPllForceEn|s31UsbSuspForceEn)

	reg.Set(cnnt, s31UsbPhyRstEn|s31UsbAhbRstEn|s31UsbApbRstEn)
	reg.Clear(cnnt, s31UsbPhyRstEn)
	reg.Clear(cnnt, s31UsbAhbRstEn|s31UsbApbRstEn)

	// Host mode: 15 kOhm pull-downs on D+/D- and release OTG suspend.
	reg.Set(s31HpAliveBase+s31UsbCtrl, s31UsbDmPulldown|s31UsbDpPulldown)
	reg.Set(aliveCtrl, s31UsbOtgSuspM)
	reg.Set(s31UsbUtmiBase+s31UsbUtmiFc06, s31UsbLsParEn|s31UsbLsKpalv)
	return nil
}
