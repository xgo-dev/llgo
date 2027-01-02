//go:build esp32s31

// Register facts the baremetal GPIO backend needs for the ESP32-S31. Every
// value below is transcribed from the ESP-IDF SOC headers (paths relative to
// components/soc/esp32s31/) together with the line it comes from.
//
//	register/soc/reg_base.h:74         DR_REG_GPIO_BASE   = 0x20583000
//	register/soc/reg_base.h:73         DR_REG_IO_MUX_BASE = 0x20582000
//	register/soc/gpio_reg.h:37,53,69   GPIO_OUT_REG 0x4, W1TS 0x8, W1TC 0xC
//	register/soc/gpio_reg.h:201,218    GPIO_ENABLE_W1TS 0x38, W1TC 0x3C
//	register/soc/gpio_reg.h:333        GPIO_IN_REG 0x64
//	register/soc/io_mux_reg.h:148-...  PERIPHS_IO_MUX_U_* offsets
//	register/soc/io_mux_reg.h:140      PIN_FUNC_GPIO = 1
//	include/soc/soc_caps.h:228,242     SOC_GPIO_PIN_COUNT = 62, valid mask
//	                                   excludes BIT29 and BIT41
package gpio

// gpioBaremetalChip names the SoC in the backend's diagnostics.
const gpioBaremetalChip = "esp32s31"

const (
	// gpioBase is DR_REG_GPIO_BASE (reg_base.h:74).
	gpioBase uintptr = 0x20583000
	// ioMuxBase is DR_REG_IO_MUX_BASE (reg_base.h:73).
	ioMuxBase uintptr = 0x20582000

	// GPIO register offsets inside gpioBase. The S31 GPIO block moved the
	// enable and input registers relative to the C3, so these are the S31
	// values, not a copy of the C3 table.
	gpioRegOut        = 0x04  // GPIO_OUT_REG (gpio_reg.h:37)
	gpioRegOutW1TS    = 0x08  // GPIO_OUT_W1TS_REG (gpio_reg.h:53)
	gpioRegOutW1TC    = 0x0C  // GPIO_OUT_W1TC_REG (gpio_reg.h:69)
	gpioRegOut1       = 0x10  // GPIO_OUT1_REG (gpio_reg.h:86)
	gpioRegOut1W1TS   = 0x14  // GPIO_OUT1_W1TS_REG (gpio_reg.h:102)
	gpioRegOut1W1TC   = 0x18  // GPIO_OUT1_W1TC_REG (gpio_reg.h:119)
	gpioRegEnableW1S  = 0x38  // GPIO_ENABLE_W1TS_REG (gpio_reg.h:201)
	gpioRegEnableW1C  = 0x3C  // GPIO_ENABLE_W1TC_REG (gpio_reg.h:218)
	gpioRegEnable1W1S = 0x44  // GPIO_ENABLE1_W1TS_REG (gpio_reg.h:250)
	gpioRegEnable1W1C = 0x48  // GPIO_ENABLE1_W1TC_REG (gpio_reg.h:267)
	gpioRegFuncOutSel = 0xAF4 // GPIO_FUNC0_OUT_SEL_CFG_REG (gpio_reg.h:15803); per-pin stride 4
	sigGpioOutIdx     = 256   // SIG_GPIO_OUT_IDX (gpio_sig_map.h:515)
	gpioRegIn         = 0x64  // GPIO_IN_REG (gpio_reg.h:333)
	gpioRegIn1        = 0x68  // GPIO_IN1_REG (gpio_reg.h:348)

	// Pads 0..61 are GPIOs; 29 and 41 are holes in the pad map
	// (soc_caps.h:228 SOC_GPIO_PIN_COUNT = 62, soc_caps.h:242 valid mask
	// = all 62 minus BIT29 and BIT41).
	gpioPinCount = 62
	// gpioPinGapMask marks those two holes.
	gpioPinGapMask uint64 = 1<<29 | 1<<41

	// I/O MUX register addressing: gpio0 sits at IO_MUX+0x00 and every
	// later pad is 4 bytes further (io_mux_reg.h:148-...:
	// U_XTAL32K_HYS_P 0x0, U_XTAL32K_HYS_N 0x4, U_GPIO2 0x8, ...,
	// U_GPIO62 0xF8).
	ioMuxFirstOffset = 0x00
	ioMuxStride      = 4

	// Pad hold registers in the LP system block (reg_base.h:83,
	// lp_system_reg.h:1094,1512,1524; gpio_ll_hold_en, gpio_ll.h:580):
	// pads 0..7 through LP_SYSTEM_REG_PADCTRL_REG.pad_hold[15:8] (bit pin+8),
	// pads 8..39 through LP_SYSTEM_REG_HP_GPIO_O_HOLD_CTRL0_REG bit pin-8,
	// pads 40..61 through LP_SYSTEM_REG_HP_GPIO_O_HOLD_CTRL1_REG bit pin-40.
	lpSysBase                uintptr = 0x20700000 // DR_REG_LP_SYS_BASE
	lpSysPadCtrlOff          uintptr = 0x1C4      // LP_SYSTEM_REG_PADCTRL_REG
	lpSysPadHoldBase         uint32  = 8          // LP_SYSTEM_REG_PAD_HOLD_S
	lpSysHpGpioOHoldCtrl0Off uintptr = 0x274      // LP_SYSTEM_REG_HP_GPIO_O_HOLD_CTRL0_REG
	lpSysHpGpioOHoldCtrl1Off uintptr = 0x270      // LP_SYSTEM_REG_HP_GPIO_O_HOLD_CTRL1_REG
	lpSysRtcioPinCount       int32   = 8          // SOC_RTCIO_PIN_COUNT (soc_caps.h:259)
)
