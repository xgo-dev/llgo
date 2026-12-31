//go:build esp32c3

// Register facts the classic TWAI backend needs for the ESP32-C3, transcribed
// from the ESP-IDF SOC headers (paths relative to components/soc/esp32c3/).
//
//	register/soc/reg_base.h          DR_REG_TWAI_BASE = 0x6002B000
//	register/soc/reg_base.h          DR_REG_SYSTEM_BASE = 0x600C0000
//	register/soc/system_reg.h:76     SYSTEM_PERIP_CLK_EN0_REG = base + 0x10
//	register/soc/system_reg.h:149    SYSTEM_TWAI_CLK_EN = BIT(19)
//	register/soc/system_reg.h:320    SYSTEM_PERIP_RST_EN0_REG = base + 0x18
//	register/soc/system_reg.h:393    SYSTEM_TWAI_RST = BIT(19)
//	register/soc/reg_base.h          DR_REG_GPIO_BASE = 0x60004000
//	register/soc/gpio_reg.h:1322     GPIO_FUNC0_IN_SEL_CFG_REG = base + 0x154
//	register/soc/gpio_reg.h:3882     GPIO_FUNC0_OUT_SEL_CFG_REG = base + 0x554
//	register/soc/gpio_reg.h          FUNC0_IN_SEL_V = 0x1F, FUNC0_OUT_SEL_V = 0xFF
//	include/soc/gpio_pins.h:13-14    MATRIX_CONST_ONE = 0x1E, ZERO = 0x1F
//	include/soc/gpio_sig_map.h:113   TWAI_RX_IDX = 74, TWAI_TX_IDX = 74
//	include/soc/soc_caps.h:156       SOC_GPIO_PIN_COUNT = 22, no gaps
package twai

const (
	// twaiClockHz is the APB clock feeding the TWAI controller.
	twaiClockHz uint32 = 80_000_000
	// twaiCyclesPerUS is the RISC-V cycle CSR frequency (160 MHz).
	twaiCyclesPerUS uint32 = 160

	twaiMaxControllers = 1

	twaiBase        uintptr = 0x6002B000
	twaiSystemBase  uintptr = 0x600C0000
	twaiSysClkEnOff uintptr = 0x10
	twaiSysRstOff   uintptr = 0x18
	twaiSysBit      uint32  = 1 << 19

	twaiGpioBase   uintptr = 0x60004000
	twaiGpioOutSel uintptr = 0x554
	twaiGpioInSel  uintptr = 0x154
	twaiOutMask    uint32  = 0xFF
	twaiInMask     uint32  = 0x1F
	twaiInMatrix   uint32  = 1 << 6
	twaiConstHigh  uint32  = 0x1E
	twaiOutSig     uint32  = 74
	twaiInSig      uint32  = 74
	twaiPinCount   int     = 22
	twaiPinGapMask uint64  = 0

	twaiIomuxBase     uintptr = 0x60009000
	twaiIomuxFirstOff uintptr = 0x04
	twaiIomuxStride   uintptr = 4
	twaiIomuxMcuSel   uint32  = 0x7 << 12
	twaiIomuxFuncGPIO uint32  = 1
	twaiIomuxFunIE    uint32  = 1 << 9
	twaiIomuxFunPU    uint32  = 1 << 8
	twaiGpioEnW1TS    uintptr = 0x24
	twaiGpioEnW1TS1   uintptr = 0x24
)
