//go:build esp32s3

// Register facts the baremetal I2C backend needs for the ESP32-S3. Every
// value is transcribed from the ESP-IDF SOC headers (paths relative to
// components/soc/esp32s3/ or the chip's HAL), with the line it comes from.
//
//	register/soc/reg_base.h:24,42       DR_REG_I2C_EXT_BASE 0x60013000, I2C1 0x60027000
//	include/soc/soc.h:36                REG_I2C_BASE(i) = DR_REG_I2C_EXT_BASE + i*0x14000
//	include/soc/soc_caps.h:213          SOC_I2C_NUM = 2
//	register/soc/reg_base.h:59          DR_REG_SYSTEM_BASE = 0x600c0000
//	register/soc/system_reg.h:105,367   SYSTEM_PERIP_CLK_EN0 0x18, PERIP_RST_EN0 0x20
//	register/soc/system_reg.h:250,512   SYSTEM_I2C_EXT0_CLK_EN / _RST = bit 7
//	register/soc/system_reg.h:184,446   SYSTEM_I2C_EXT1_CLK_EN / _RST = bit 18
//	register/soc/i2c_reg.h:1045         I2C_CLK_CONF_REG (0x54) - divider lives here
//	register/soc/reg_base.h:9,18        GPIO 0x60004000, IO_MUX 0x60009000
//	register/soc/gpio_reg.h:2669,7789   GPIO_FUNC0_IN_SEL_CFG 0x154, OUT_SEL_CFG 0x554
//	include/soc/gpio_sig_map.h:169-176  I2CEXT0_SCL/SDA 89/90, I2CEXT1 91/92
package i2c

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

const (
	// i2cPortCount is SOC_I2C_NUM (soc_caps.h:213).
	i2cPortCount = 2

	// Port bases (reg_base.h:24,42), stride 0x14000 (soc.h:36).
	i2cPortBase0 uintptr = 0x60013000
	i2cPortBase1 uintptr = 0x60027000

	// i2cSourceHz is the frequency of the I2C source clock: the default
	// source is XTAL (clk_tree_defs.h:348 I2C_CLK_SRC_DEFAULT = XTAL), a
	// 40 MHz crystal.
	i2cSourceHz uint32 = 40_000_000

	// i2cSCLWaitUS is I2C_LL_SCL_WAIT_US_VAL_DEFAULT
	// (esp_hal_i2c/esp32s3/include/hal/i2c_ll.h:85). 2 ms converts to a TO
	// register value of 17, i.e. 2^17 source ticks = 3.3 ms.
	i2cSCLWaitUS uint32 = 2000

	// The I2C clock divider and source select live inside the I2C block
	// (i2c_reg.h:1045 I2C_CLK_CONF_REG). SCLK_SEL bit 20: 0 = XTAL.
	i2cRegClkConf = 0x54
	i2cClkDivNum  = 0xFF    // I2C_SCLK_DIV_NUM [7:0]
	i2cClkActiveB = 1 << 21 // I2C_SCLK_ACTIVE (bit 21)

	// The APB clock gate and module reset live in the SYSTEM block
	// (system_reg.h:105,367,250,512,184,446): I2C0 bit 7, I2C1 bit 18 of
	// SYSTEM_PERIP_CLK_EN0 / SYSTEM_PERIP_RST_EN0.
	systemBase        uintptr = 0x600c0000 // reg_base.h:59
	systemPeripClkEn0 uintptr = 0x18       // system_reg.h:105
	systemPeripRstEn0 uintptr = 0x20       // system_reg.h:367
	systemI2CExt0Bit  uint32  = 1 << 7     // system_reg.h:250,512
	systemI2CExt1Bit  uint32  = 1 << 18    // system_reg.h:184,446

	// The S3 HAL declines the controller's FSM_RST bit for error recovery
	// (esp_hal_i2c/esp32s3/include/hal/i2c_ll.h:33), so timeout recovery
	// pulses the SYSTEM-block module reset and re-runs the bring-up.
	i2cHwFsmRst = false

	// GPIO block bases for the matrix and pad configuration.
	gpioBaseI2C  uintptr = 0x60004000 // reg_base.h:9
	ioMuxBaseI2C         = 0x60009000 // reg_base.h:18

	// OUT/ENABLE W1TS offsets for routePin's idle-high + sink-enable step
	// (gpio_reg.h:61,85,117,141): OUT_W1TS 0x08, OUT1_W1TS 0x14,
	// ENABLE_W1TS 0x24, ENABLE1_W1TS 0x30.
	gpioOutW1TSPin0 uint32 = 0x08
	gpioOutW1TSPin1 uint32 = 0x14
	gpioEnW1TSPin0  uint32 = 0x24
	gpioEnW1TSPin1  uint32 = 0x30

	// GPIO matrix registers: output selector indexed by pin
	// (gpio_reg.h:7789, 0x554 + 4*pin), input selector indexed by signal
	// (gpio_reg.h:2669, 0x154 + 4*sig).
	gpioFuncOutSelBase = 0x554
	gpioFuncInSelBase  = 0x154
	// Output selector field: OUT_SEL [8:0] (gpio_reg.h:7789-7830). OE_SEL
	// stays clear, handing the pad's output enable to the peripheral.
	gpioOutSelMask uint32 = 0x1FF
	// Input selector fields: FUNC_IN_SEL [5:0] (the GPIO number),
	// FUNC_IN_INV_SEL bit 6, SIG_IN_SEL bit 7 (1 = route via the matrix).
	gpioInSelMask uint32 = 0x3F
	gpioSigInSelB        = 1 << 7
	// GPIO_PINn_REG (gpio_reg.h:277, 0x74 + 4*n), PAD_DRIVER bit 2:
	// 1 = open drain.
	gpioPinRegBase = 0x74
	gpioPinODB     = 1 << 2

	// I/O MUX: FUN_PU bit 8, FUN_IE bit 9, MCU_SEL [14:12]
	// (io_mux_reg.h:47,52,62); PIN_FUNC_GPIO = 1 (io_mux_reg.h:140).
	i2cIOMuxFunPU    uint32 = 1 << 8
	i2cIOMuxFunIE    uint32 = 1 << 9
	i2cIOMuxMcuSel          = 0x7 << 12
	i2cMcuSelShiftBy        = 12
	i2cPinFuncGPIO   uint32 = 1
	// Pad register addressing: gpio0 at IO_MUX+0x04, 4 bytes per pad
	// (io_mux_reg.h:183-...), 49 pads (soc_caps.h:186); GPIO22..25 are
	// holes in the digital pad map (soc_caps.h:193) and rejected by
	// i2cPinOK.
	i2cIOMuxFirstOff = 0x04
	i2cIOMuxStride   = 4
	i2cPinCount      = 49
	i2cPinGapMask    = uint64(1)<<22 | uint64(1)<<23 | uint64(1)<<24 | uint64(1)<<25

	// GPIO matrix signal indices (gpio_sig_map.h:169-176), per port.
	i2cSclSigPort0 = 89 // I2CEXT0_SCL_IN_IDX / OUT_IDX
	i2cSdaSigPort0 = 90 // I2CEXT0_SDA_IN_IDX / OUT_IDX
	i2cSclSigPort1 = 91 // I2CEXT1_SCL_IN_IDX / OUT_IDX
	i2cSdaSigPort1 = 92 // I2CEXT1_SDA_IN_IDX / OUT_IDX

	// cyclesPerMs is the CCOUNT tick rate the wait budgets convert from:
	// the S3 leaves the CPU on the 40 MHz XTAL clock at boot.
	cyclesPerMs = 40_000
)

// i2cPortBase is the register block of one master port.
func i2cPortBase(port int32) uintptr {
	if port == 1 {
		return i2cPortBase1
	}
	return i2cPortBase0
}

// i2cSclSig / i2cSdaSig are the GPIO matrix signal indices of a port.
func i2cSclSig(port int32) uint32 {
	if port == 1 {
		return i2cSclSigPort1
	}
	return i2cSclSigPort0
}

func i2cSdaSig(port int32) uint32 {
	if port == 1 {
		return i2cSdaSigPort1
	}
	return i2cSdaSigPort0
}

// i2cPinOK reports whether pin can carry an I2C signal on this chip.
func i2cPinOK(pin int32) bool {
	if pin < 0 || pin >= i2cPinCount {
		return false
	}
	return i2cPinGapMask&(1<<uint(pin)) == 0
}

// i2cEnablePortClock gates the port's APB clock on and pulses its module
// reset through the SYSTEM block, mirroring i2c_ll_enable_bus_clock and
// i2c_ll_reset_register.
func i2cEnablePortClock(port int32) {
	bit := systemI2CExt0Bit
	if port == 1 {
		bit = systemI2CExt1Bit
	}
	mmio.Set32(systemBase+systemPeripClkEn0, bit)
	mmio.Set32(systemBase+systemPeripRstEn0, bit)
	mmio.Clear32(systemBase+systemPeripRstEn0, bit)
}

// i2cResetPort pulses the port's reset bit in the SYSTEM block.
func i2cResetPort(port int32) {
	bit := systemI2CExt0Bit
	if port == 1 {
		bit = systemI2CExt1Bit
	}
	mmio.Set32(systemBase+systemPeripRstEn0, bit)
	mmio.Clear32(systemBase+systemPeripRstEn0, bit)
}

// i2cApplyClockDiv programs the source clock and the divider inside the I2C
// block (i2c_reg.h:1045): SCLK = XTAL (40 MHz) / div, controller clock on.
func i2cApplyClockDiv(port int32, div uint32) {
	mmio.Write32(i2cPortBase(port)+i2cRegClkConf, (div-1)&i2cClkDivNum|i2cClkActiveB)
}
