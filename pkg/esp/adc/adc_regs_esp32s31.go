//go:build esp32s31

// Register facts the baremetal ADC backend needs for the ESP32-S31. Every
// value is transcribed from the ESP-IDF SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:96,108      DR_REG_EFUSE_BASE 0x20715000, DR_REG_ADC_BASE 0x20815000
//	register/soc/reg_base.h:92,87       LP_PERICLKRST 0x20710000, HP_SYS_CLKRST 0x20587000
//	register/soc/lp_peri_clkrst_reg.h:28,178,185,195,202  ADC_CTRL +0x20, div [7:0], clk_sel [29:28], clk_en b30, rst_en b31
//	register/soc/adc_reg.h              the ADC block (offsets below)
//	register/soc/adc_struct.h           the field positions (cited per field)
//	register/soc/efuse_reg.h:1296,1474,2282  RD_MAC_SYS3 +0x5c, RD_SYS_PART1_DATA0 +0x68, RD_SYS_PART2_DATA0 +0x148
//	register/soc/efuse_reg.h:1333-1349  BLK_VERSION_MINOR [28:26], BLK_VERSION_MAJOR [30:29]
//	register/soc/pmu_reg.h:4218-4232    ANA_PERI_PWR_CTRL +0x208, XPD_PERIF_I2C b30, RSTB_PERIF_I2C b31
//	include/modem/reg_base.h:20-25      MODEM_SYSCON 0x20109C00, MODEM_LPCON 0x2010F000, I2C_ANA_MST 0x2010F800
//	include/modem/modem_lpcon_reg.h:140-151  CLK_CONF +0x18, CLK_I2C_MST_EN b2
//	include/modem/i2c_ana_mst_reg.h:15,43,47-68,146-185  the analog-I2C master
package adc

const (
	// adcBase is the unified SAR ADC register window (reg_base.h:108).
	adcBase uintptr = 0x20815000

	// Register offsets within the ADC block (adc_reg.h).
	adcRegCtrl0     uintptr = 0x00  // adc_reg.h:16   ADC_CTRL0_REG (ADC1 side)
	adcRegCtrl1     uintptr = 0x04  // adc_reg.h:85   ADC_CTRL1_REG (ADC2 side)
	adcRegCtrl2     uintptr = 0x08  // adc_reg.h:154  ADC_CTRL2_REG
	adcRegSar1Patt1 uintptr = 0x1C  // adc_reg.h:192  ADC_SAR1_PATT_TAB1_REG
	adcRegSar2Patt1 uintptr = 0x2C  // adc_reg.h:240  ADC_SAR2_PATT_TAB1_REG
	adcRegSar1Data  uintptr = 0x40  // adc_reg.h:314  ADC_SAR1_DATA_STATUS_REG
	adcRegSar2Data  uintptr = 0x44  // adc_reg.h:326  ADC_SAR2_DATA_STATUS_REG
	adcRegIntRaw    uintptr = 0x68  // adc_reg.h:490  ADC_INT_RAW_REG
	adcRegIntClr    uintptr = 0x70  // adc_reg.h:598  ADC_INT_CLR_REG
	adcRegRefCtrl   uintptr = 0x78  // adc_reg.h:685  ADC_REF_CONTROL_REG
	adcRegCtrlDate  uintptr = 0x3FC // adc_reg.h:754  ADC_CTRL_DATE_REG (clk_en)

	// CTRL0 / CTRL1 fields (adc_struct.h; the two units mirror each other:
	// ctrl1 carries the same layout for SAR2 - trigger_stop b0,
	// trigger_start b1, trigger_mode [3:2], patt_len [17:14],
	// patt_p_clear b22, patt_type b23, continue_mode_en b25, xpd_force
	// [27:26]).
	adcCtrlTriggerStop  uint32 = 1 << 0
	adcCtrlTriggerStart uint32 = 1 << 1
	adcCtrlTriggerMsk   uint32 = 0x3 << 2
	adcCtrlPattLenMsk   uint32 = 0xF << 14
	adcCtrlPattPClear   uint32 = 1 << 22
	adcCtrlPattType     uint32 = 1 << 23
	adcCtrlContinueEn   uint32 = 1 << 25
	adcCtrlXpdForceMsk  uint32 = 0x3 << 26

	// CTRL2: timer_en b24 (adc_struct.h; digi trigger gate).
	adcCtrl2TimerEn uint32 = 1 << 24

	// INT_RAW / INT_CLR: done flags live at the top of the register
	// (adc_struct.h adc_int_raw_reg_t): sar2_done b30, sar1_done b31.
	adcIntSar1Done uint32 = 1 << 31
	adcIntSar2Done uint32 = 1 << 30

	// REF_CONTROL fields (adc_struct.h adc_ref_control_reg_t):
	// rtc_ref_delay b29, rtc_pre_charge b30, rtc_xpd_refgen b31 - the
	// reference-generator warm-up sequence adc_ll_enable_refgen drives
	// (adc_ll.h:568-587).
	adcRefRtcRefDelay  uint32 = 1 << 29
	adcRefRtcPreCharge uint32 = 1 << 30
	adcRefRtcXpdRefgen uint32 = 1 << 31

	// SAR data masks: the 17-bit comparator vector
	// (adc_oneshot_ll_get_raw_result, adc_ll.h:743-751).
	adcSar1DataMsk uint32 = 0x1FFFF

	// LP_PERI_CLKRST (reg_base.h:92) ADC_CTRL (lp_peri_clkrst_reg.h:28):
	// div_num [7:0] (adc_ll_digi_controller_clk_div, adc_ll.h:124), clk_sel
	// [29:28] (adc_ll_digi_clk_sel, adc_ll.h:134: 1 = XTAL), clk_en b30,
	// rst_en b31.
	lpClkrstBase        uintptr = 0x20710000
	lpClkrstAdcCtrl     uintptr = 0x20
	lpAdcDivNumMsk      uint32  = 0xFF
	lpAdcClkSelXTAL     uint32  = 1 << 28
	lpAdcClkEn          uint32  = 1 << 30
	lpAdcRstEn          uint32  = 1 << 31
	lpAdcClkmDivDefault uint32  = 4 // ADC_LL_CLKM_DIV_NUM_DEFAULT (adc_ll.h:60)

	// PMU (reg_base.h:87) ANA_PERI_PWR_CTRL (pmu_reg.h:4221): XPD_PERIF_I2C
	// b30, RSTB_PERIF_I2C b31 - the analog-I2C domain power the regi2c
	// bridge needs (regi2c_ctrl_ll_i2c_sar_periph_enable,
	// esp_hal_regi2c/esp32s31/include/hal/regi2c_ctrl_ll.h:86).
	pmuBase           uintptr = 0x20704000
	pmuAnaPeriPwrCtrl uintptr = 0x208
	pmuXpdPerifI2C    uint32  = 1 << 30
	pmuRstbPerifI2C   uint32  = 1 << 31

	// MODEM_LPCON (modem/reg_base.h:22) CLK_CONF (modem_lpcon_reg.h:140):
	// clk_i2c_mst_en b2 - the analog-I2C master gate
	// (_regi2c_ctrl_ll_master_enable_clock, regi2c_ctrl_ll.h:23).
	modemLpconBase   uintptr = 0x2010F000
	modemLpClkConf   uintptr = 0x18
	modemClkI2cMstEn uint32  = 1 << 2

	// The analog-I2C master (modem/reg_base.h:24, i2c_ana_mst_reg.h):
	// I2C0_CTRL +0x0, I2C1_CTRL +0x4 (I2C_CTRL_REG(n) at :43); CONF1 +0x1c
	// (:146), CONF2 +0x20 (:160). Field positions (:47-68): busy b25,
	// wr_cntl b24, data [23:16], addr [15:8], slave_id [7:0]. Slave
	// select: CONF1 at bit*2 (:178), CONF2 at bit*4 (:178), and the SAR
	// slaves' BIT_MASKs (:183-184).
	anaMstBase          uintptr = 0x2010F800
	anaMstI2cCtrl0      uintptr = 0x00
	anaMstAnaConf1      uintptr = 0x1C
	anaMstAnaConf2      uintptr = 0x20
	regi2cBusyB         uint32  = 1 << 25
	regi2cWrCtlB        uint32  = 1 << 24
	regi2cDataShift             = 16
	regi2cAddrShift             = 8
	regi2cConf1SelShift         = 2
	regi2cConf2SelShift         = 4

	// The two SAR analog-I2C slaves (regi2c_saradc.h:10-15): SAR1 block id
	// 0x10, SAR2 0x11 (REGI2C_SAR_MASTER / REGI2C_SAR_SLAVE in
	// esp_hal_regi2c/esp32s31/regi2c_impl.c:28-29); CONF bit masks
	// BIT(7)/BIT(8) (i2c_ana_mst_reg.h:183-184).
	regi2cSar1Block uint32 = 0x10
	regi2cSar2Block uint32 = 0x11
	regi2cSar1ConfB uint32 = 1 << 7
	regi2cSar2ConfB uint32 = 1 << 8

	// The analog registers inside each SAR slave (regi2c_saradc.h):
	// CAL_DONE at 0x0 bit 0, REF_SEL_IN at 0x1 bits [5:4],
	// EN_RAW_DATA at 0x4 bit 4, CAL_SEL at 0x2 [7:0], CAL_SEL_1 at 0x3
	// [7:0], POL_SEL at 0x0 bit 1.
	regi2cAdcCalDoneAddr   uint8 = 0x0
	regi2cAdcPolSelAddr    uint8 = 0x0
	regi2cAdcRefSelAddr    uint8 = 0x1
	regi2cAdcCalSelAddr    uint8 = 0x2
	regi2cAdcCalSel1Addr   uint8 = 0x3
	regi2cAdcEnRawDataAddr uint8 = 0x4

	// EFUSE windows (reg_base.h:96; efuse_reg.h:1296,1474,2282): the
	// block-version word, the SAR weight words (SYS_PART1) and the
	// line-fitting k/b words (SYS_PART2).
	efuseBase             uintptr = 0x20715000
	efuseRdMacSys3        uintptr = 0x5C
	efuseRdSysPart1       uintptr = 0x68
	efuseRdSysPart2       uintptr = 0x148
	efuseBlkVerMinorShift         = 26 // BLK_VERSION_MINOR [28:26] (efuse_reg.h:1333)
	efuseBlkVerMinorMsk   uint32  = 0x7
	efuseBlkVerMajorShift         = 29 // BLK_VERSION_MAJOR [30:29] (efuse_reg.h:1341)
	efuseBlkVerMajorMsk   uint32  = 0x3
)

// pinChan maps an analog pad to (unit, channel): GPIO42..49 are ADC1
// channels 0..7, GPIO50..57 are ADC2 channels 0..7 (adc_channel.h:12-43).
func pinChan(pin int32) (uint32, uint32, bool) {
	if pin >= 42 && pin <= 49 {
		return 0, uint32(pin - 42), true
	}
	if pin >= 50 && pin <= 57 {
		return 1, uint32(pin - 50), true
	}
	return 0, 0, false
}
