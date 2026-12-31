//go:build esp32s3

// Register facts the classic TWAI backend needs for the ESP32-S3, transcribed
// from the ESP-IDF SOC headers (paths relative to components/soc/esp32s3/).
//
//	register/soc/reg_base.h          DR_REG_TWAI_BASE = 0x6002B000
//	register/soc/reg_base.h          DR_REG_SYSTEM_BASE = 0x600C0000
//	register/soc/system_reg.h:105    SYSTEM_PERIP_CLK_EN0_REG = base + 0x18
//	register/soc/system_reg.h:178    SYSTEM_TWAI_CLK_EN = BIT(19)
//	register/soc/system_reg.h:367    SYSTEM_PERIP_RST_EN0_REG = base + 0x20
//	register/soc/system_reg.h:440    SYSTEM_TWAI_RST = BIT(19)
//	register/soc/reg_base.h          DR_REG_GPIO_BASE = 0x60004000
//	register/soc/gpio_reg.h:2669     GPIO_FUNC0_IN_SEL_CFG_REG = base + 0x154
//	register/soc/gpio_reg.h:7789     GPIO_FUNC0_OUT_SEL_CFG_REG = base + 0x554
//	register/soc/gpio_reg.h          FUNC0_IN_SEL_V = 0x3F, FUNC0_OUT_SEL_V = 0x1FF
//	include/soc/gpio_pins.h:13-14    MATRIX_CONST_ONE = 0x38, ZERO = 0x3C
//	include/soc/gpio_sig_map.h:210   TWAI_RX_IDX = 116, TWAI_TX_IDX = 116
//	include/soc/soc_caps.h:186,193   SOC_GPIO_PIN_COUNT = 49, holes 22..25
package twai

const (
	// twaiClockHz is the APB clock feeding the TWAI controller.
	twaiClockHz uint32 = 80_000_000
	// twaiCyclesPerUS is the Xtensa CCOUNT frequency (40 MHz XTAL).
	twaiCyclesPerUS uint32 = 40

	twaiMaxControllers = 1

	twaiBase        uintptr = 0x6002B000
	twaiSystemBase  uintptr = 0x600C0000
	twaiSysClkEnOff uintptr = 0x18
	twaiSysRstOff   uintptr = 0x20
	twaiSysBit      uint32  = 1 << 19

	twaiGpioBase   uintptr = 0x60004000
	twaiGpioOutSel uintptr = 0x554
	twaiGpioInSel  uintptr = 0x154
	twaiOutMask    uint32  = 0x1FF
	twaiInMask     uint32  = 0x3F
	twaiInMatrix   uint32  = 1 << 7
	twaiConstHigh  uint32  = 0x38
	twaiOutSig     uint32  = 116
	twaiInSig      uint32  = 116
	twaiPinCount   int     = 49
	twaiPinGapMask uint64  = 1<<22 | 1<<23 | 1<<24 | 1<<25

	twaiIomuxBase     uintptr = 0x60009000
	twaiIomuxFirstOff uintptr = 0x04
	twaiIomuxStride   uintptr = 4
	twaiIomuxMcuSel   uint32  = 0x7 << 12
	twaiIomuxFuncGPIO uint32  = 1
	twaiIomuxFunIE    uint32  = 1 << 9
	twaiIomuxFunPU    uint32  = 1 << 8
	twaiGpioEnW1TS    uintptr = 0x24
	twaiGpioEnW1TS1   uintptr = 0x30
)
