//go:build esp32s31

// Register facts the baremetal PCNT backend needs for the ESP32-S31. Every
// value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:30,49      DR_REG_PCNT0_BASE 0x20389000, PCNT1 0x2039D000
//	register/soc/reg_base.h:79         DR_REG_HP_SYS_CLKRST_BASE 0x20587000
//	register/soc/reg_base.h:73,74      IO_MUX 0x20582000, GPIO 0x20583000
//	register/soc/hp_sys_clkrst_reg.h:3216-3258  PCNT_CTRL0 +0x138
//	register/soc/pcnt_reg.h            unit/conf/cnt/int/ctrl offsets
//	register/soc/pcnt_struct.h         field positions (cited per field)
//	register/soc/gpio_reg.h:6326       GPIO_FUNC0_IN_SEL_CFG 0x2f4
//	register/soc/io_mux_reg.h:140,148  PIN_FUNC_GPIO=1, pads at stride 4
//	include/soc/gpio_sig_map.h         PCNT0/PCNT1 pulse/ctrl/clear signal ids
//	include/soc/gpio_pins.h:16-17      GPIO_MATRIX_CONST_ONE 0x80, ZERO 0xC0
package pcnt

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

const (
	pcntBase0 uintptr = 0x20389000
	pcntBase1 uintptr = 0x2039D000

	// Per-unit register blocks: four CONF registers at stride 0x10, CNT at
	// 0x40+4*u, STATUS at 0x60+4*u (pcnt_reg.h:21,160,179,200,825,1005).
	pcntUnitStride uintptr = 0x10
	pcntRegConf0   uintptr = 0x00
	pcntRegConf1   uintptr = 0x04
	pcntRegConf2   uintptr = 0x08
	pcntRegConf3   uintptr = 0x0C
	pcntRegCntBase uintptr = 0x40
	pcntRegStatus  uintptr = 0x60
	pcntRegIntRaw  uintptr = 0x50
	pcntRegIntClr  uintptr = 0x5C
	pcntRegCtrl    uintptr = 0x70

	// CONF0 field positions (pcnt_struct.h pcnt_un_conf0_reg_t):
	// filter_thres [9:0], filter_en b10, event enables [15:11],
	// ch0: neg [17:16] pos [19:18] hctrl [21:20] lctrl [23:22],
	// ch1: neg [25:24] pos [27:26] hctrl [29:28] lctrl [31:30].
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

	// CTRL register (pcnt_struct.h pcnt_ctrl_reg_t): per unit, reset bit
	// 2*u, pause bit 2*u+1; clk_en b16.
	pcntCtrlClkEn uint32 = 1 << 16

	// HP_SYS_CLKRST PCNT_CTRL0 (+0x138): pcnt0 apb clk enable b0, reset b1,
	// pcnt1 apb clk enable b3, reset b4 (hp_sys_clkrst_reg.h:3216-3258).
	hpClkrstBase     uintptr = 0x20587000
	hpClkrstPcntCtrl uintptr = 0x138
	hpPcntApbClkEn   uint32  = 1 << 0 // group 0; group 1 adds 3
	hpPcntRstEn      uint32  = 1 << 1 // group 0; group 1 adds 3

	// GPIO matrix input routing (gpio_reg.h:6326; gpio_pins.h:16-17).
	gpioBase            uintptr = 0x20583000
	ioMuxBase           uintptr = 0x20582000
	ioMuxFirstOffset    uintptr = 0x00 // GPIO0_U at IO_MUX+0x00 on the S31
	ioMuxStride         uintptr = 4
	ioMuxFunIE          uint32  = 1 << 9
	ioMuxMcuSelMsk      uint32  = 0x7 << 12
	ioMuxMcuSelGpio     uint32  = 1 << 12
	gpioFuncInSelOff    uintptr = 0x2F4 // GPIO_FUNC0_IN_SEL_CFG_REG, stride 4
	gpioFuncInSelMsk    uint32  = 0xFF
	gpioFuncInInv       uint32  = 1 << 8
	gpioFuncInMatrixSel uint32  = 1 << 9
	gpioConstHigh       uint32  = 0x80
	gpioConstLow        uint32  = 0xC0

	// Signal indices (gpio_sig_map.h): pulse inputs and control inputs per
	// group, indexed as base + ch*4 + unit_in_group.
	pcntSigPulseBase0 uint32 = 141 // PCNT0_SIG_CH0_IN0
	pcntSigCtrlBase0  uint32 = 149 // PCNT0_CTRL_CH0_IN0
	pcntSigPulseBase1 uint32 = 204 // PCNT1_SIG_CH0_IN0
	pcntSigCtrlBase1  uint32 = 72  // PCNT1_CTRL_CH0_IN0

	pcntPinCount   = 62
	pcntPinGapMask = uint64(1)<<29 | uint64(1)<<41

	// Two PCNT instances of four units each.
	pcntUnitCount = 8
)

var s_groupClocked [2]bool

// bmChipUnitBase returns the register base of unit's PCNT instance.
func bmChipUnitBase(unit int32) uintptr {
	if unit/4 == 0 {
		return pcntBase0
	}
	return pcntBase1
}

// bmChipEnableClock turns on one PCNT instance's APB clock and pulses its
// reset (HP_SYS_CLKRST PCNT_CTRL0).
func bmChipEnableClock(unit int32) {
	group := unit / 4
	if s_groupClocked[group] {
		return
	}
	ctrl := hpClkrstBase + hpClkrstPcntCtrl
	shift := uint(group) * 3
	mmio.Set32(ctrl, hpPcntApbClkEn<<shift)
	mmio.Set32(ctrl, hpPcntRstEn<<shift)
	mmio.Clear32(ctrl, hpPcntRstEn<<shift)
	s_groupClocked[group] = true
}

// bmPulseSig returns the GPIO-matrix pulse input signal for (unit, ch):
// PCNTn_SIG_CHm_INu = base + ch*4 + unit_in_group.
func bmPulseSig(unit, ch int32) uint32 {
	base := pcntSigPulseBase0
	if unit/4 == 1 {
		base = pcntSigPulseBase1
	}
	return base + uint32(ch)*4 + uint32(unit%4)
}

// bmCtrlSig returns the GPIO-matrix control input signal for (unit, ch):
// PCNTn_CTRL_CHm_INu = base + ch*4 + unit_in_group.
func bmCtrlSig(unit, ch int32) uint32 {
	base := pcntSigCtrlBase0
	if unit/4 == 1 {
		base = pcntSigCtrlBase1
	}
	return base + uint32(ch)*4 + uint32(unit%4)
}
