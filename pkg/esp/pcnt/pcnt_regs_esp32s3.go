//go:build esp32s3

// Register facts the baremetal PCNT backend needs for the ESP32-S3. Every
// value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:28         DR_REG_PCNT_BASE 0x60017000
//	register/soc/reg_base.h:59         DR_REG_SYSTEM_BASE 0x600C0000
//	register/soc/system_reg.h:105,234  SYSTEM_PERIP_CLK_EN0 +0x18, PCNT_CLK_EN b10
//	register/soc/system_reg.h:367,496  SYSTEM_PERIP_RST_EN0 +0x20, PCNT_RST b10
//	register/soc/pcnt_reg.h            unit/conf/cnt/int/ctrl offsets
//	register/soc/pcnt_struct.h         field positions (cited per field)
//	register/soc/gpio_reg.h:2669       GPIO_FUNC0_IN_SEL_CFG 0x154
//	register/soc/io_mux_reg.h:183,140  GPIO0_U +0x04, PIN_FUNC_GPIO = 1
//	include/soc/gpio_sig_map.h:72-102  PCNT pulse/ctrl signal ids
//	include/soc/gpio_pins.h:13,14      GPIO_MATRIX_CONST_ONE 0x38, ZERO 0x3C
package pcnt

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

const (
	pcntBase0 uintptr = 0x60017000

	// Per-unit register blocks: three CONF registers at stride 0x0c, CNT at
	// 0x30+4*u, STATUS at 0x50+4*u (pcnt_reg.h:17,157,176,729,909,1145).
	pcntUnitStride uintptr = 0x0C
	pcntRegConf0   uintptr = 0x00
	pcntRegConf1   uintptr = 0x04
	pcntRegConf2   uintptr = 0x08
	pcntRegCntBase uintptr = 0x30
	pcntRegStatus  uintptr = 0x50
	pcntRegIntRaw  uintptr = 0x40
	pcntRegIntClr  uintptr = 0x4C
	pcntRegCtrl    uintptr = 0x60

	// CONF0 field positions (pcnt_reg.h U0CONF0): filter_thres [9:0],
	// filter_en b10, event enables [15:11], ch0: neg [17:16] pos [19:18]
	// hctrl [21:20] lctrl [23:22], ch1: neg [25:24] pos [27:26]
	// hctrl [29:28] lctrl [31:30].
	pcntConf0FilterThresMsk uint32 = 0x3FF
	pcntConf0FilterEn       uint32 = 1 << 10
	pcntConf0EventMsk       uint32 = 0x1F << 11
	pcntConf0Ch0NegSh       uint   = 16
	pcntConf0Ch0PosSh       uint   = 18
	pcntConf0Ch0HCtrlSh     uint   = 20
	pcntConf0Ch0LCtrlSh     uint   = 22
	pcntConf0Ch1NegSh       uint   = 24
	pcntConf0Ch1PosSh       uint   = 26
	pcntConf0Ch1HCtrlSh     uint   = 28
	pcntConf0Ch1LCtrlSh     uint   = 30

	// CTRL register (pcnt_reg.h:1145-1215): per unit, pulse_cnt_rst bit
	// 2*u, cnt_pause bit 2*u+1; clk_en b16.
	pcntCtrlClkEn uint32 = 1 << 16

	// SYSTEM clock/reset gate (system_reg.h:105,234,367,496).
	sysBase        uintptr = 0x600C0000
	sysPeripClkEn0 uintptr = 0x18
	sysPeripRstEn0 uintptr = 0x20
	sysPcntClkEn   uint32  = 1 << 10
	sysPcntRst     uint32  = 1 << 10

	// GPIO matrix input routing (gpio_reg.h:2669; gpio_pins.h:13-14).
	gpioBase            uintptr = 0x60004000
	ioMuxBase           uintptr = 0x60009000
	ioMuxFirstOffset    uintptr = 0x04 // GPIO0_U at IO_MUX+0x04 on the S3
	ioMuxStride         uintptr = 4
	ioMuxFunIE          uint32  = 1 << 9
	ioMuxMcuSelMsk      uint32  = 0x7 << 12
	ioMuxMcuSelGpio     uint32  = 1 << 12
	gpioFuncInSelOff    uintptr = 0x154 // GPIO_FUNC0_IN_SEL_CFG_REG, stride 4
	gpioFuncInSelMsk    uint32  = 0x3F
	gpioFuncInInv       uint32  = 1 << 6
	gpioFuncInMatrixSel uint32  = 1 << 7
	gpioConstHigh       uint32  = 0x38
	gpioConstLow        uint32  = 0x3C

	// Signal indices (gpio_sig_map.h:72-102): per unit four consecutive
	// signals, pulse ch0, pulse ch1, ctrl ch0, ctrl ch1.
	pcntSigPulseBase uint32 = 33 // PCNT_SIG_CH0_IN0
	pcntSigCtrlBase  uint32 = 35 // PCNT_CTRL_CH0_IN0

	pcntPinCount   = 49
	pcntPinGapMask = uint64(1)<<22 | uint64(1)<<23 | uint64(1)<<24 | uint64(1)<<25

	// One PCNT instance with four units (PCNT_U0..U3).
	pcntUnitCount = 4
)

var s_clocked bool

// bmChipUnitBase returns the register base of unit's PCNT instance: the S3
// has a single PCNT block holding all four units.
func bmChipUnitBase(unit int32) uintptr {
	return pcntBase0
}

// bmChipEnableClock turns on the PCNT APB clock and pulses its reset.
func bmChipEnableClock(unit int32) {
	if s_clocked {
		return
	}
	mmio.Set32(sysBase+sysPeripClkEn0, sysPcntClkEn)
	mmio.Set32(sysBase+sysPeripRstEn0, sysPcntRst)
	mmio.Clear32(sysBase+sysPeripRstEn0, sysPcntRst)
	s_clocked = true
}

// bmPulseSig returns the GPIO-matrix pulse input signal for (unit, ch):
// PCNT_SIG_CHm_INu = 33 + unit*4 + ch.
func bmPulseSig(unit, ch int32) uint32 {
	return pcntSigPulseBase + uint32(unit)*4 + uint32(ch)
}

// bmCtrlSig returns the GPIO-matrix control input signal for (unit, ch):
// PCNT_CTRL_CHm_INu = 35 + unit*4 + ch.
func bmCtrlSig(unit, ch int32) uint32 {
	return pcntSigCtrlBase + uint32(unit)*4 + uint32(ch)
}
