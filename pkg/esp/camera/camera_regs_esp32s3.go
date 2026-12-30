//go:build esp32s3

// Register facts and setup helpers for the ESP32-S3 LCD_CAM DVP camera.
// Values are transcribed from ESP-IDF v6.1.1 SOC/HAL headers:
//
//	register/soc/reg_base.h:58        DR_REG_LCD_CAM_BASE 0x60041000
//	register/soc/reg_base.h:59,9,18   SYSTEM 0x600C0000, GPIO 0x60004000, IO_MUX 0x60009000
//	register/soc/system_reg.h:299,574 perip_clk_en1 +0x1C, perip_rst_en1 +0x24, LCD_CAM bit 8
//	register/soc/lcd_cam_reg.h        CAM_CTRL +0x4, CAM_CTRL1 +0x8, CAM_RGB_YUV +0xC
//	register/soc/gpio_reg.h:117,125,2669,7789 GPIO_ENABLE_W1TS/W1TC, FUNC*_IN/OUT_SEL
//	include/soc/gpio_sig_map.h:235-273 CAM_DATA_IN0=133, PCLK/CLK=149, DE=150, VSYNC=152
package camera

const (
	camS3Base          uintptr = 0x60041000
	camS3Ctrl          uintptr = 0x04
	camS3Ctrl1         uintptr = 0x08
	camS3RgbYuv        uintptr = 0x0C
	camS3SysBase       uintptr = 0x600C0000
	camS3GpioBase      uintptr = 0x60004000
	camS3IoMux         uintptr = 0x60009000
	camS3PeripClkEn1   uintptr = 0x1C
	camS3PeripRstEn1   uintptr = 0x24
	camS3LcdCamClkEn   uint32  = 1 << 8
	camS3SysBusInitBit uint32  = 1 << 8

	camS3GpioEnW1TS     uintptr = 0x24
	camS3GpioEnW1TC     uintptr = 0x28
	camS3GpioEnW1TS1    uintptr = 0x30
	camS3GpioEnW1TC1    uintptr = 0x34
	camS3InSel          uintptr = 0x154
	camS3OutSel         uintptr = 0x554
	camS3IoMuxFirst     uintptr = 0x04
	camS3IoMuxFunIE     uint32  = 1 << 9
	camS3IoMuxMcuSelMsk uint32  = 0x7 << 12
	camS3IoMuxGpio      uint32  = 1 << 12
	camS3InSelB         uint32  = 1 << 7
	camS3OutSelMask     uint32  = 0x1FF

	camS3CtrlStopEn    uint32 = 1 << 0
	camS3CtrlUpdate    uint32 = 1 << 4
	camS3CtrlByteOrder uint32 = 1 << 5
	camS3CtrlBitOrder  uint32 = 1 << 6
	camS3CtrlVsEOF     uint32 = 1 << 8
	camS3CtrlClkSelSh  uint   = 29
	camS3CtrlClkSelMsk uint32 = 0x3 << 29
	camS3CtrlClkXtal   uint32 = 1 << 29
	camS3CtrlDivSh     uint   = 9
	camS3CtrlDivMsk    uint32 = 0xFF << 9

	camS3Ctrl1ByteLenMsk uint32 = 0xFFFF
	camS3Ctrl1TwoByte    uint32 = 1 << 24
	camS3Ctrl1DeInv      uint32 = 1 << 25
	camS3Ctrl1HsyncInv   uint32 = 1 << 26
	camS3Ctrl1VsyncInv   uint32 = 1 << 27
	camS3Ctrl1VhDe       uint32 = 1 << 28
	camS3Ctrl1Start      uint32 = 1 << 29
	camS3Ctrl1Reset      uint32 = 1 << 30
	camS3Ctrl1FifoReset  uint32 = 1 << 31
	camS3ConvBypass      uint32 = 1 << 31

	camS3SigData0 uint32 = 133
	camS3SigPclk  uint32 = 149
	camS3SigClk   uint32 = 149
	camS3SigDE    uint32 = 150
	camS3SigVSync uint32 = 152
)

type camReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

func camS3RouteIn(reg camReg, pin int32, sig uint32) {
	mux := camS3IoMux + camS3IoMuxFirst + uintptr(pin)*4
	v := reg.read(mux)
	v &^= camS3IoMuxMcuSelMsk | camS3IoMuxFunIE
	v |= camS3IoMuxGpio | camS3IoMuxFunIE
	reg.write(mux, v)
	if pin < 32 {
		reg.write(camS3GpioBase+camS3GpioEnW1TC, 1<<uint(pin))
	} else {
		reg.write(camS3GpioBase+camS3GpioEnW1TC1, 1<<uint(pin-32))
	}
	reg.write(camS3GpioBase+camS3InSel+uintptr(sig)*4,
		uint32(pin)&0x3F|camS3InSelB)
}

func camS3RouteOut(reg camReg, pin int32, sig uint32) {
	mux := camS3IoMux + camS3IoMuxFirst + uintptr(pin)*4
	v := reg.read(mux)
	v &^= camS3IoMuxMcuSelMsk | camS3IoMuxFunIE
	v |= camS3IoMuxGpio | camS3IoMuxFunIE
	reg.write(mux, v)
	reg.write(camS3GpioBase+camS3OutSel+uintptr(pin)*4, sig&camS3OutSelMask)
	if pin < 32 {
		reg.write(camS3GpioBase+camS3GpioEnW1TS, 1<<uint(pin))
	} else {
		reg.write(camS3GpioBase+camS3GpioEnW1TS1, 1<<uint(pin-32))
	}
}

func camS3Configure(reg camReg, cfg Config) int32 {
	if !validConfig(cfg) {
		return errBadConfig
	}
	// Bus clock and module reset (cam_ll_enable_bus_clock / _reset_register).
	reg.set(camS3SysBase+camS3PeripClkEn1, camS3LcdCamClkEn)
	reg.set(camS3SysBase+camS3PeripRstEn1, camS3SysBusInitBit)
	reg.clear(camS3SysBase+camS3PeripRstEn1, camS3SysBusInitBit)

	// Pins: data, PCLK, DE and VSYNC in; XCLK out.
	for i := 0; i < 8; i++ {
		camS3RouteIn(reg, cfg.Data[i], camS3SigData0+uint32(i))
	}
	camS3RouteIn(reg, cfg.PCLK, camS3SigPclk)
	camS3RouteIn(reg, cfg.DE, camS3SigDE)
	camS3RouteIn(reg, cfg.VSYNC, camS3SigVSync)
	camS3RouteOut(reg, cfg.XCLK, camS3SigClk)

	// Clock: XTAL 40 MHz / div_num, fractional a/b = 0.
	freq := cfg.XCLKFreq
	if freq == 0 {
		freq = 20_000_000
	}
	div := uint32(40_000_000 / freq)
	ctrl := reg.read(camS3Base + camS3Ctrl)
	ctrl &^= camS3CtrlStopEn | camS3CtrlByteOrder | camS3CtrlBitOrder |
		camS3CtrlClkSelMsk | camS3CtrlDivMsk
	ctrl |= camS3CtrlClkXtal | (div << camS3CtrlDivSh) | camS3CtrlVsEOF
	reg.write(camS3Base+camS3Ctrl, ctrl)

	// 8-bit input, VSYNC/DE active high, DE+VSYNC mode, no byte swap.
	ctrl1 := reg.read(camS3Base + camS3Ctrl1)
	ctrl1 &^= camS3Ctrl1ByteLenMsk | camS3Ctrl1TwoByte | camS3Ctrl1DeInv |
		camS3Ctrl1HsyncInv | camS3Ctrl1VsyncInv | camS3Ctrl1VhDe |
		camS3Ctrl1Start | camS3Ctrl1Reset | camS3Ctrl1FifoReset
	ctrl1 |= camS3Ctrl1Reset | camS3Ctrl1FifoReset
	reg.write(camS3Base+camS3Ctrl1, ctrl1)
	reg.write(camS3Base+camS3Ctrl1, ctrl1&^(camS3Ctrl1Reset|camS3Ctrl1FifoReset))
	// Bypass the RGB/YUV converter (bit 31 = 0 per lcd_cam_reg.h).
	reg.clear(camS3Base+camS3RgbYuv, camS3ConvBypass)
	return 0
}

func camS3Start(reg camReg, n int) {
	ctrl := reg.read(camS3Base + camS3Ctrl)
	ctrl |= camS3CtrlUpdate
	reg.write(camS3Base+camS3Ctrl, ctrl)
	ctrl1 := reg.read(camS3Base + camS3Ctrl1)
	ctrl1 &^= camS3Ctrl1ByteLenMsk
	if n <= 0xFFFF {
		ctrl1 |= uint32(n)
	}
	ctrl1 |= camS3Ctrl1Start
	reg.write(camS3Base+camS3Ctrl1, ctrl1)
}

func camS3Stop(reg camReg) {
	ctrl1 := reg.read(camS3Base + camS3Ctrl1)
	ctrl1 &^= camS3Ctrl1Start
	reg.write(camS3Base+camS3Ctrl1, ctrl1)
	ctrl := reg.read(camS3Base + camS3Ctrl)
	ctrl |= camS3CtrlUpdate
	reg.write(camS3Base+camS3Ctrl, ctrl)
}

func camS3DisableClock(reg camReg) {
	reg.clear(camS3SysBase+camS3PeripClkEn1, camS3LcdCamClkEn)
}
