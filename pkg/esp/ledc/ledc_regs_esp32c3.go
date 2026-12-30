//go:build esp32c3

// Register facts the baremetal LEDC backend needs for the ESP32-C3. Every
// value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:33         DR_REG_LEDC_BASE 0x60019000
//	register/soc/reg_base.h:6          DR_REG_SYSTEM_BASE 0x600C0000
//	register/soc/reg_base.h:27,23      IO_MUX 0x60009000, GPIO 0x60004000
//	register/soc/system_reg.h:76,320   SYSTEM_PERIP_CLK_EN0 +0x10, RST_EN0 +0x18
//	register/soc/system_reg.h:199,443  SYSTEM_LEDC_CLK_EN / RST = bit 11
//	register/soc/ledc_reg.h:14..1204   channel/timer/conf register offsets
//	register/soc/ledc_struct.h         the field positions (cited per field)
//	register/soc/gpio_reg.h:3882       GPIO_FUNC0_OUT_SEL_CFG 0x554
//	register/soc/io_mux_reg.h:163,120  GPIO0_U +0x04, PIN_FUNC_GPIO = 1
//	include/soc/gpio_sig_map.h:77      LEDC_LS_SIG_OUT0_IDX = 45
//	include/soc/soc_caps.h:220-222     4 timers, 6 channels, 14-bit duty
package ledc

const (
	ledcBase uintptr = 0x60019000

	// Channel register block: stride 0x14 (ledc_reg.h:14,114,214,314);
	// six channels at 0x00..0x74.
	ledcChStride   uintptr = 0x14
	ledcRegChConf0 uintptr = 0x00
	ledcRegChHpnt  uintptr = 0x04
	ledcRegChDuty  uintptr = 0x08
	ledcRegChConf1 uintptr = 0x0C
	ledcRegChDutyR uintptr = 0x10

	// Timer block: CONF at 0xa0, VALUE at 0xa4, stride 8 (ledc_reg.h:614).
	ledcTimerBase   uintptr = 0xA0
	ledcTimerStride uintptr = 0x08
	ledcRegTmrConf  uintptr = 0x00
	ledcRegTmrVal   uintptr = 0x04

	// Global register (ledc_reg.h:1190): LEDC_CONF_REG.
	ledcRegConf uintptr = 0xD0

	// CHn_CONF0 fields (ledc_struct.h:18-29): timer_sel [1:0], sig_out_en b2,
	// idle_lv b3, low_speed_update b4 (WT). CHn_CONF1 duty_start b31.
	ledcChTimerSelMsk uint32 = 0x3 << 0
	ledcChSigOutEn    uint32 = 1 << 2
	ledcChIdleLv      uint32 = 1 << 3
	ledcChParaUp      uint32 = 1 << 4
	ledcChDutyStart   uint32 = 1 << 31

	// TIMERn_CONF fields (ledc_struct.h:76-82): duty_resolution [3:0],
	// clock_divider [21:4] (8 fractional bits), pause b22, rst b23,
	// low_speed_update b25 (WT). The C3 has no tick_sel bit.
	ledcTmrDutyResMsk uint32 = 0xF
	ledcTmrClkDivSh   uint   = 4
	ledcTmrClkDivMsk  uint32 = 0x3FFFF << 4
	ledcTmrPause      uint32 = 1 << 22
	ledcTmrRst        uint32 = 1 << 23
	ledcTmrParaUp     uint32 = 1 << 25

	// LEDC_CONF (ledc_reg.h:1190-1204): apb_clk_sel [1:0] selects the global
	// clock (1 = APB, 2 = RC_FAST, 3 = XTAL; ledc_ll.h:187-198).
	ledcClkSelMsk  uint32 = 0x3
	ledcClkSelXtal uint32 = 3

	// SYSTEM clock/reset gate (system_reg.h:76,199,320,443).
	sysBase        uintptr = 0x600C0000
	sysPeripClkEn0 uintptr = 0x10
	sysPeripRstEn0 uintptr = 0x18
	sysLedcClkEn   uint32  = 1 << 11
	sysLedcRst     uint32  = 1 << 11

	// GPIO matrix output routing (gpio_reg.h:3882; io_mux_reg.h:120,163).
	gpioBase          uintptr = 0x60004000
	ioMuxBase         uintptr = 0x60009000
	ioMuxFirstOffset  uintptr = 0x04 // GPIO0_U at IO_MUX+0x04 on the S3
	ioMuxStride       uintptr = 4
	ioMuxMcuSelMsk    uint32  = 0x7 << 12
	ioMuxMcuSelGpio   uint32  = 1 << 12
	gpioFuncOutSelOff uintptr = 0x554 // GPIO_FUNC0_OUT_SEL_CFG_REG, stride 4

	// LEDC_LS_SIG_OUT0_IDX = 45 (gpio_sig_map.h:77).
	ledcSigOut0 uint32 = 45

	// SOC_LEDC_CHANNEL_NUM = 6, SOC_GPIO_PIN_COUNT = 22 with no holes
	// (soc_caps.h:221,168).
	ledcChannelCount = 6
	ledcPinCount     = 22
	ledcPinGapMask   = 0

	// SOC_LEDC_TIMER_BIT_WIDTH = 14 on the C3 (soc_caps.h:222).
	ledcMaxResolution = 14
)

// ledcReg is the register window the LEDC chip helpers drive: the baremetal
// backend binds it to pkg/esp/internal/mmio, host tests bind a word map.
type ledcReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// bmChipEnableClock brings the LEDC group up: SYSTEM bus clock gate on,
// module reset pulse, and the global clock mux switched to XTAL (40 MHz).
// The C3 LEDC has no per-channel/timer power-up registers and no memory
// block; ledc_ll_enable_clock and the power hooks are no-ops in the IDF.
func bmChipEnableClock(reg ledcReg) {
	reg.set(sysBase+sysPeripClkEn0, sysLedcClkEn)
	reg.set(sysBase+sysPeripRstEn0, sysLedcRst)
	reg.clear(sysBase+sysPeripRstEn0, sysLedcRst)
	// Global clock mux: the core clock must be attached to a real source
	// before any register operation (LEDC_LL_GLOBAL_CLK_NC_BY_DEFAULT).
	v := reg.read(ledcBase + ledcRegConf)
	v &^= ledcClkSelMsk
	v |= ledcClkSelXtal
	reg.write(ledcBase+ledcRegConf, v)
}

// bmChipPowerUpTimer is a no-op on the C3 (no timer power control).
func bmChipPowerUpTimer(reg ledcReg, timer int32) { _, _ = reg, timer }

// bmChipPowerUpChannel is a no-op on the C3 (no channel power control).
func bmChipPowerUpChannel(reg ledcReg, ch int32) { _, _ = reg, ch }

// bmChipChannelPrep is a no-op on the C3: duty comes straight from the
// channel's duty field, with no gamma engine.
func bmChipChannelPrep(reg ledcReg, base uintptr, ch int32) {
	_, _, _ = reg, base, ch
}

// bmChipSetDuty is a no-op on the C3: no gamma engine to reassert.
func bmChipSetDuty(reg ledcReg, base uintptr, ch int32) {
	_, _, _ = reg, base, ch
}
