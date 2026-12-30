//go:build esp32c3

// Register facts the C3 ADC backend and its calibration math need. Every
// value is transcribed from the ESP-IDF v6.1.1 headers (paths relative to
// components/), with the line or field it comes from.
//
//	register/soc/reg_base.h:6,23,27,34,45  SYSTEM 0x600C0000, GPIO 0x60004000,
//	    IO_MUX 0x60009000, EFUSE 0x60008800, APB_SARADC 0x60040000
//	register/soc/apb_saradc_reg.h        the oneshot digital controller (offsets below)
//	register/soc/apb_saradc_struct.h     field positions (cited per constant)
//	register/soc/system_reg.h:76,97,320,341  APB_SARADC_CLK_EN / _RST b28 in EN0
//	include/soc/regi2c_defs.h:13-26      I2C_MST_ANA_CONF0 0x6000E040,
//	    ANA_CONFIG 0x6000E044 (I2C_SAR_M b18), ANA_CONFIG2 0x6000E048 (ANA_SAR_CFG2_M b16)
//	include/soc/regi2c_saradc.h          I2C_SAR_ADC slave 0x69 and its registers
//	register/soc/io_mux_reg.h:43-66      pad control bits
//	include/soc/adc_channel.h:12-31      GPIO0..4 = ADC1 ch0..4, GPIO5 = ADC2 ch0
package adc

const (
	// The register windows the backend touches (reg_base.h).
	apbSaradcBase uintptr = 0x60040000 // DR_REG_APB_SARADC_BASE
	efuseBase     uintptr = 0x60008800 // DR_REG_EFUSE_BASE
	ioMuxBase     uintptr = 0x60009000 // DR_REG_IO_MUX_BASE
	gpioBase      uintptr = 0x60004000 // DR_REG_GPIO_BASE

	// APB_SARADC registers (apb_saradc_reg.h).
	sarRegCtrl       uintptr = 0x00 // APB_SARADC_CTRL_REG
	sarRegCtrl2      uintptr = 0x04 // APB_SARADC_CTRL2_REG
	sarRegOnetime    uintptr = 0x20 // APB_SARADC_ONETIME_SAMPLE_REG
	sarRegArbCtrl    uintptr = 0x24 // APB_SARADC_APB_ADC_ARB_CTRL_REG
	sarRegData1      uintptr = 0x2C // APB_SARADC_1_DATA_STATUS_REG
	sarRegData2      uintptr = 0x30 // APB_SARADC_2_DATA_STATUS_REG
	sarRegIntRaw     uintptr = 0x44 // APB_SARADC_INT_RAW_REG
	sarRegIntClr     uintptr = 0x4C // APB_SARADC_INT_CLR_REG
	sarRegClkmConf   uintptr = 0x54 // APB_SARADC_APB_ADC_CLKM_CONF_REG
	sarRegTsensCtrl  uintptr = 0x58 // APB_SARADC_APB_TSENS_CTRL_REG
	sarRegTsensCtrl2 uintptr = 0x5C // APB_SARADC_APB_TSENS_CTRL2_REG

	// CTRL fields (apb_saradc_reg.h:14-64): start_force b0, start b1,
	// sar_clk_gated b6, sar_clk_div [14:7], sar_patt_len [17:15],
	// sar_patt_p_clear b23, xpd_sar_force [28:27], wait_arb_cycle [31:30].
	sarCtrlSarClkGated    uint32 = 1 << 6
	sarCtrlSarClkDivSh    uint   = 7
	sarCtrlSarClkDivMsk   uint32 = 0xFF
	sarCtrlXpdSarForceSh  uint   = 27
	sarCtrlXpdSarForceMsk uint32 = 0x3
	sarCtrlXpdSarForceOn  uint32 = 3 // ADC_LL_POWER_SW_ON

	// ONETIME_SAMPLE fields (apb_saradc_reg.h:168-200): onetime_atten
	// [24:23], onetime_channel [28:25], onetime_start b29,
	// adc2_onetime_sample b30, adc1_onetime_sample b31.
	sarOneAttenSh  uint   = 23
	sarOneAttenMsk uint32 = 0x3
	sarOneChanSh   uint   = 25
	sarOneChanMsk  uint32 = 0xF
	sarOneStart    uint32 = 1 << 29
	sarOneAdc2     uint32 = 1 << 30
	sarOneAdc1     uint32 = 1 << 31

	// ARB_CTRL fields (apb_saradc_reg.h:200-250): fix_priority b12,
	// wifi_priority [11:10], rtc_priority [9:8], apb_priority [7:6],
	// grant_force b5, wifi_force b4, rtc_force b3, apb_force b2.
	arbFixPriority   uint32 = 1 << 12
	arbWifiPrioShift        = 10
	arbRtcPrioShift         = 8
	arbApbPrioShift         = 6
	arbPrioMsk       uint32 = 0x3
	arbGrantForce    uint32 = 1 << 5
	arbWifiForce     uint32 = 1 << 4
	arbRtcForce      uint32 = 1 << 3
	arbApbForce      uint32 = 1 << 2

	// CLKM_CONF fields (apb_saradc_reg.h:517-550): clkm_div_num [7:0],
	// clkm_div_b [13:8], clkm_div_a [19:14], clk_en b20, clk_sel [22:21].
	sarClkmDivNumMsk uint32 = 0xFF
	sarClkmDivBSh    uint   = 8
	sarClkmDivBMsk   uint32 = 0x3F
	sarClkmDivASh    uint   = 14
	sarClkmDivAMsk   uint32 = 0x3F
	sarClkmClkEn     uint32 = 1 << 20
	sarClkmClkSelSh  uint   = 21
	sarClkmClkSelMsk uint32 = 0x3

	// INT_RAW / INT_CLR bits (apb_saradc_reg.h:383-420): adc2_done b30,
	// adc1_done b31 (ADC_LL_EVENT_ADCn_ONESHOT_DONE).
	sarIntAdc1Done uint32 = 1 << 31
	sarIntAdc2Done uint32 = 1 << 30

	// The digital-controller clock defaults the LL uses
	// (adc_ll.h:67-74, adc_oneshot_hal.c:60-63).
	sarClkDivDefault     = 1
	sarClkmDivNumDefault = 15
	sarClkmDivBDefault   = 1
	sarClkmDivADefault   = 0
	sarClkSrcAPB         = 2 // adc_ll_digi_clk_sel writes 2 for the APB source

	// The analog-I2C master and SAR slave enable bits (regi2c_defs.h).
	anaMstCtrl       uintptr = 0x6000E040
	anaConfigReg     uintptr = 0x6000E044
	anaConfig2Reg    uintptr = 0x6000E048
	regi2cSarBlock   uint32  = 0x69 // I2C_SAR_ADC (regi2c_saradc.h:12)
	regi2cBusyB      uint32  = 1 << 25
	regi2cWrCtlB     uint32  = 1 << 24
	regi2cDataShift          = 16
	regi2cAddrShift          = 8
	anaI2cSarForcePD uint32  = 1 << 18 // ANA_I2C_SAR_FORCE_PD
	anaI2cSarForcePu uint32  = 1 << 16 // ANA_I2C_SAR_FORCE_PU

	// The SAR slave's registers (regi2c_saradc.h): DREF field [6:4] of
	// 0x2 (unit1) / 0x5 (unit2) set to 1 (adc_ll_calibration_init), and the
	// per-unit initial code high/low registers.
	regi2cSar1DrefAddr     uint8 = 0x2
	regi2cSar2DrefAddr     uint8 = 0x5
	regi2cDrefMsb          uint8 = 6
	regi2cDrefLsb          uint8 = 4
	sarDrefVal             uint8 = 1
	regi2cSar1InitHighAddr uint8 = 0x1
	regi2cSar1InitLowAddr  uint8 = 0x0
	regi2cSar2InitHighAddr uint8 = 0x4
	regi2cSar2InitLowAddr  uint8 = 0x3
	regi2cInitHighMsb      uint8 = 3
	regi2cInitHighLsb      uint8 = 0
	regi2cInitLowMsb       uint8 = 7
	regi2cInitLowLsb       uint8 = 0

	// SYSTEM clock/reset gate (system_reg.h:76,97,320,341): the APB_SARADC
	// bus clock is bit 28 of PERIP_CLK_EN0 / RST_EN0.
	sysBase        uintptr = 0x600C0000
	sysPeripClkEn0 uintptr = 0x10
	sysPeripRstEn0 uintptr = 0x18
	sysSaradcClkEn uint32  = 1 << 28
	sysSaradcRst   uint32  = 1 << 28

	// IO_MUX pad fields (io_mux_reg.h:43-66): FUN_PD b7, FUN_PU b8,
	// FUN_IE b9, MCU_SEL [14:12], PIN_FUNC_GPIO = 1.
	ioMuxFirstOffset = 0x04 // GPIO0_U
	ioMuxStride      = 4
	ioMuxFunPD       = 1 << 7
	ioMuxFunPU       = 1 << 8
	ioMuxFunIE       = 1 << 9
	ioMuxMcuSelShift = 12
	ioMuxMcuSelMsk   = 0x7 << ioMuxMcuSelShift
	ioMuxFuncGpio    = 1

	// GPIO_ENABLE_W1TC (gpio_reg.h:98).
	gpioRegEnableW1TC uintptr = 0x28

	// The eFuse read window: BLK2 (SYS_PART1_DATA0..7) starts at +0x5C
	// (efuse_reg.h; the C3 calibration fields all live in BLK2).
	efuseBlk2Base uintptr = 0x5C
)

// pinChan maps an analog pad to (unit, channel): GPIO0..4 are ADC1
// channels 0..4 and GPIO5 is ADC2 channel 0 (adc_channel.h:12-31).
func pinChan(pin int32) (uint32, uint32, bool) {
	if pin >= 0 && pin <= 4 {
		return 0, uint32(pin), true
	}
	if pin == 5 {
		return 1, 0, true
	}
	return 0, 0, false
}
