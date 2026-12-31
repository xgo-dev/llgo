//go:build esp32s3

// ESP32-S3 register facts for the DWC2 USB OTG host controller. Every value
// is transcribed from the ESP-IDF v6.1.1 headers (paths relative to
// components/):
//
//	soc/esp32s3/ld/esp32s3.peripherals.ld:47   USB_DWC 0x60080000
//	soc/esp32s3/register/soc/reg_base.h:50     USB_WRAP 0x60039000
//	soc/esp32s3/register/soc/reg_base.h:18,14,59  RTCCNTL 0x60008000,
//	                                           GPIO 0x60004000, SYSTEM 0x600C0000
//	soc/esp32s3/register/soc/system_reg.h:105,154  PERIP_CLK_EN0 +0x18,
//	                                           USB_CLK_EN bit 23
//	soc/esp32s3/register/soc/system_reg.h:367,416  PERIP_RST_EN0 +0x20,
//	                                           USB_RST bit 23
//	soc/esp32s3/register/soc/rtc_cntl_reg.h:3071,3074,3078  USB_CONF +0x120,
//	                                           SW_HW_USB_PHY_SEL bit 20,
//	                                           SW_USB_PHY_SEL bit 19
//	soc/esp32s3/register/soc/usb_wrap_reg.h:15,20..50  OTG_CONF fields
//	soc/esp32s3/include/soc/gpio_sig_map.h:122-133  USB_OTG_* signal indices
//	soc/esp32s3/include/soc/gpio_pins.h:13,14   GPIO_MATRIX_CONST_ONE/ZERO
//	soc/esp32s3/register/soc/gpio_reg.h:2669    GPIO_FUNC0_IN_SEL_CFG +0x154
//	soc/esp32s3/register/soc/io_mux_reg.h:282,288,57  GPIO19/20 IO_MUX
//	                                           offsets and FUN_DRV
package usbhost

const (
	chipUSBBase uintptr = 0x60080000

	// Cycle counter ticks per microsecond (CCOUNT runs at the CPU clock;
	// 240 MHz is an upper bound so delays are never short).
	chipTicksPerUS = 240

	s3SysBase       uintptr = 0x600C0000
	s3SysPeripClkEn uintptr = 0x18
	s3SysPeripRstEn uintptr = 0x20
	s3SysUsbClkEn   uint32  = 1 << 23
	s3SysUsbRst     uint32  = 1 << 23

	s3RtcBase         uintptr = 0x60008000
	s3RtcUsbConf      uintptr = 0x120
	s3RtcSwHwUsbPhyEn uint32  = 1 << 20
	s3RtcSwUsbPhySel  uint32  = 1 << 19

	s3UsbWrapBase    uintptr = 0x60039000
	s3UsbWrapOtgConf uintptr = 0x00
	s3OtgPhySel      uint32  = 1 << 2
	s3OtgPadPullOvr  uint32  = 1 << 12
	s3OtgDpPullup    uint32  = 1 << 13
	s3OtgDpPulldown  uint32  = 1 << 14
	s3OtgDmPullup    uint32  = 1 << 15
	s3OtgDmPulldown  uint32  = 1 << 16
	s3OtgPadEnable   uint32  = 1 << 18
	s3OtgAhbClkForce uint32  = 1 << 19
	s3OtgPhyClkForce uint32  = 1 << 20

	s3GpioBase     uintptr = 0x60004000
	s3GpioInSelOff uintptr = 0x154
	s3GpioInZero   uint32  = 0x3C
	s3GpioInOne    uint32  = 0x38

	// USB OTG GPIO-matrix input signal indices (gpio_sig_map.h:122-129).
	s3SigOtgIddig    = 58
	s3SigOtgAvalid   = 59
	s3SigOtgBvalid   = 60
	s3SigOtgVbusvald = 61

	s3IomuxBase    uintptr = 0x60009000
	s3IomuxGpio19  uintptr = 0x50
	s3IomuxGpio20  uintptr = 0x54
	s3IomuxFunDrvM uint32  = 0x3 << 10
	s3IomuxFunDrv3 uint32  = 0x3 << 10
)

// chipInit brings up the S3 USB OTG block: bus clock and reset pulse,
// routing the internal FSLS PHY to the OTG controller (and away from
// USB-Serial/JTAG), enabling the PHY pads with host-mode pull-downs, tying
// the OTG sense inputs to the A-side levels, and setting 40 mA drive
// strength on the D-/D+ pads.
func chipInit(reg regWindow) error {
	reg.Set(s3SysBase+s3SysPeripClkEn, s3SysUsbClkEn)
	reg.Set(s3SysBase+s3SysPeripRstEn, s3SysUsbRst)
	reg.Clear(s3SysBase+s3SysPeripRstEn, s3SysUsbRst)

	// Internal FSLS PHY -> USB wrap, USJ -> external PHY (usb_wrap_ll_phy_enable_external).
	reg.Set(s3RtcBase+s3RtcUsbConf, s3RtcSwHwUsbPhyEn|s3RtcSwUsbPhySel)

	otg := s3UsbWrapBase + s3UsbWrapOtgConf
	reg.Clear(otg, s3OtgPhySel|s3OtgAhbClkForce|s3OtgPhyClkForce)
	reg.Clear(otg, s3OtgDpPullup|s3OtgDmPullup)
	reg.Set(otg, s3OtgPadEnable|s3OtgPadPullOvr|s3OtgDpPulldown|s3OtgDmPulldown)

	// OTG sense inputs: ID=0, AVALID=1, BVALID=0, VBUSVALID=1 (A-device).
	inSel := func(sig int, sel uint32) {
		reg.Write(s3GpioBase+s3GpioInSelOff+uintptr(sig)*4, sel)
	}
	inSel(s3SigOtgIddig, s3GpioInZero)
	inSel(s3SigOtgAvalid, s3GpioInOne)
	inSel(s3SigOtgBvalid, s3GpioInZero)
	inSel(s3SigOtgVbusvald, s3GpioInOne)

	// 40 mA drive strength on GPIO19/20 (USB D-/D+).
	for _, off := range []uintptr{s3IomuxGpio19, s3IomuxGpio20} {
		v := reg.Read(s3IomuxBase + off)
		v &^= s3IomuxFunDrvM
		v |= s3IomuxFunDrv3
		reg.Write(s3IomuxBase+off, v)
	}
	return nil
}
