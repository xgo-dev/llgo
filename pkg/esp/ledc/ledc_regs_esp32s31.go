//go:build esp32s31

// Register facts the baremetal LEDC backend needs for the ESP32-S31. Every
// value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:39         DR_REG_LEDC0_BASE 0x20392000
//	register/soc/reg_base.h:79         DR_REG_HP_SYS_CLKRST_BASE 0x20587000
//	register/soc/reg_base.h:77         DR_REG_HP_SYS_BASE 0x20586000
//	register/soc/reg_base.h:73,74      IO_MUX 0x20582000, GPIO 0x20583000
//	register/soc/hp_sys_clkrst_reg.h:3275-3345  LEDC_CTRL0 +0x148
//	register/soc/hp_system_reg.h:1131-1158      LEDC0_MEM_LP_CTRL +0x208
//	register/soc/ledc_reg.h            channel/timer/gamma register offsets
//	register/soc/ledc_struct.h         the field positions (cited per field)
//	register/soc/gpio_reg.h:15803      GPIO_FUNC0_OUT_SEL_CFG 0xaf4
//	register/soc/io_mux_reg.h:140      PIN_FUNC_GPIO = 1
//	include/soc/gpio_sig_map.h:263-277 LEDC0_LS_SIG_OUT_PAD_OUT0..7 = 126..133
package ledc

const (
	ledcBase uintptr = 0x20392000

	// Channel register block: stride 0x14 (ledc_reg.h:20,92,105,117,131);
	// eight channels at 0x00..0x9c.
	ledcChStride   uintptr = 0x14
	ledcRegChConf0 uintptr = 0x00
	ledcRegChHpnt  uintptr = 0x04
	ledcRegChDuty  uintptr = 0x08
	ledcRegChConf1 uintptr = 0x0C
	ledcRegChDutyR uintptr = 0x10

	// Timer block: CONF0 at 0xa0, VALUE at 0xa4, stride 8 (ledc_reg.h:1004).
	ledcTimerBase   uintptr = 0xA0
	ledcTimerStride uintptr = 0x08
	ledcRegTmrConf  uintptr = 0x00
	ledcRegTmrVal   uintptr = 0x04

	// Common registers (ledc_reg.h).
	ledcRegGammaConf uintptr = 0x100 // LEDC_CH0_GAMMA_CONF_REG, stride 4
	ledcRegConf      uintptr = 0x170 // LEDC_CONF_REG
	ledcRegChPwrUp   uintptr = 0x174 // LEDC_CH_POWER_UP_CONF_REG
	ledcRegTmrPwrUp  uintptr = 0x178 // LEDC_TIMER_POWER_UP_CONF_REG
	ledcGammaRanges  uintptr = 0x400 // LEDC_CH0_GAMMA_RANGE0_REG, stride 0x40/ch

	// CHn_CONF0 fields (ledc_struct.h:17-67): timer_sel [1:0], sig_out_en b2,
	// idle_lv b3, para_up b4 (WT), ovf_cnt_reset b16 (WT).
	ledcChTimerSelMsk uint32 = 0x3 << 0
	ledcChSigOutEn    uint32 = 1 << 2
	ledcChIdleLv      uint32 = 1 << 3
	ledcChParaUp      uint32 = 1 << 4
	ledcChDutyStart   uint32 = 1 << 31 // CHn_CONF1 (ledc_struct.h:110)

	// TIMERn_CONF fields (ledc_struct.h:118-149): duty_res [4:0], clk_div
	// [22:5] (8 fractional bits), pause b23, rst b24, para_up b26 (WT).
	ledcTmrDutyResMsk uint32 = 0x1F
	ledcTmrClkDivSh   uint   = 5
	ledcTmrClkDivMsk  uint32 = 0x3FFFF << 5
	ledcTmrPause      uint32 = 1 << 23
	ledcTmrRst        uint32 = 1 << 24
	ledcTmrParaUp     uint32 = 1 << 26

	// GAMMA_CONF (ledc_struct.h:156-176): gamma_entry_num [4:0].
	ledcGammaEntryNumMsk uint32 = 0x1F

	// Gamma range parameter layout (ledc_struct.h:1504-1513):
	// duty_inc b0, duty_cycle [10:1], scale [20:11], duty_num [30:21].
	// Direct duty (no fade) uses dir=1, cycle=1, scale=0, num=1 - the IDF
	// ledc_duty_config direct-set shape.
	ledcGammaDirect uint32 = 1 | (1 << 1) | (1 << 21)

	// HP_SYS_CLKRST LEDC_CTRL0 (+0x148): ledc0_apb_clk_en b0, rst_en b1,
	// clk_src_sel [4:3] (0 = XTAL), clk_en b5 (hp_sys_clkrst_reg.h:3275-3310).
	hpClkrstBase      uintptr = 0x20587000
	hpClkrstLedcCtrl0 uintptr = 0x148
	hpLedcApbClkEn    uint32  = 1 << 0
	hpLedcRstEn       uint32  = 1 << 1
	hpLedcClkSrcSh    uint    = 3
	hpLedcClkSrcMsk   uint32  = 0x3 << 3
	hpLedcClkEn       uint32  = 1 << 5

	// HP_SYSTEM LEDC0_MEM_LP_CTRL (+0x208): lp_mode [1:0], lp_en b2,
	// force_ctrl b3 (hp_system_reg.h:1131-1158).
	hpSysBase         uintptr = 0x20586000
	hpLedcMemLpCtrl   uintptr = 0x208
	hpLedcMemLpEn     uint32  = 1 << 2
	hpLedcMemForceCtl uint32  = 1 << 3

	// GPIO matrix output routing (gpio_reg.h:15803; io_mux_reg.h:140).
	gpioBase          uintptr = 0x20583000
	ioMuxBase         uintptr = 0x20582000
	ioMuxFirstOffset  uintptr = 0x00 // GPIO0_U at IO_MUX+0x00 on the S31
	ioMuxStride       uintptr = 4
	ioMuxFunIE        uint32  = 1 << 9
	ioMuxMcuSelMsk    uint32  = 0x7 << 12
	ioMuxMcuSelGpio   uint32  = 1 << 12
	gpioFuncOutSelOff uintptr = 0xAF4 // GPIO_FUNC0_OUT_SEL_CFG_REG, stride 4

	// LEDC0_LS_SIG_OUT_PAD_OUT0_IDX = 126 (gpio_sig_map.h:263).
	ledcSigOut0 uint32 = 126

	ledcChannelCount = 8
	ledcPinCount     = 62
	ledcPinGapMask   = uint64(1)<<29 | uint64(1)<<41

	// SOC_LEDC_TIMER_BIT_WIDTH = 20 on the S31.
	ledcMaxResolution = 20
)

// ledcReg is the register window the LEDC chip helpers drive: the baremetal
// backend binds it to pkg/esp/internal/mmio, host tests bind a word map.
type ledcReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// bmChipEnableClock brings the LEDC0 group up: APB clock gate on, reset
// pulse, XTAL clock source, core clock on, and the LEDC0 memory block forced
// on (hp_system_reg.h:1131).
func bmChipEnableClock(reg ledcReg) {
	ctrl := hpClkrstBase + hpClkrstLedcCtrl0
	reg.set(ctrl, hpLedcApbClkEn)
	reg.set(ctrl, hpLedcRstEn)
	reg.clear(ctrl, hpLedcRstEn)
	reg.clear(ctrl, hpLedcClkSrcMsk)
	reg.set(ctrl, hpLedcClkEn)
	mem := hpSysBase + hpLedcMemLpCtrl
	reg.set(mem, hpLedcMemForceCtl)
	reg.clear(mem, hpLedcMemLpEn)
}

// bmChipPowerUpTimer powers up timer on the S31 (LEDC_TIMER_POWER_UP_CONF).
func bmChipPowerUpTimer(reg ledcReg, timer int32) {
	reg.set(ledcBase+ledcRegTmrPwrUp, 1<<uint(timer))
}

// bmChipPowerUpChannel powers up channel ch on the S31
// (LEDC_CH_POWER_UP_CONF).
func bmChipPowerUpChannel(reg ledcReg, ch int32) {
	reg.set(ledcBase+ledcRegChPwrUp, 1<<uint(ch))
}

// bmChipChannelPrep installs the S31 v2 duty image: one direct gamma range
// (no fade) and all remaining ranges cleared (ledc_duty_config's shape).
func bmChipChannelPrep(reg ledcReg, base uintptr, ch int32) {
	gbase := base + ledcGammaRanges + uintptr(ch)*0x40
	reg.write(gbase, ledcGammaDirect)
	for i := uintptr(1); i < 16; i++ {
		reg.write(gbase+i*4, 0)
	}
	reg.write(base+ledcRegGammaConf+uintptr(ch)*4, 1)
}

// bmChipSetDuty reasserts the S31 direct gamma range on a duty update.
func bmChipSetDuty(reg ledcReg, base uintptr, ch int32) {
	reg.write(base+ledcGammaRanges+uintptr(ch)*0x40, ledcGammaDirect)
}
