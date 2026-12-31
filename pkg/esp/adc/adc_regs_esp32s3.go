//go:build esp32s3

// Register facts the S3 ADC backend and its calibration math need. Every
// value is transcribed from the ESP-IDF v6.1.1 headers (paths relative to
// components/), with the line or field it comes from.
//
//	register/soc/reg_base.h:9,13,16,18,49,57  GPIO 0x60004000, EFUSE 0x60007000,
//	    SENS 0x60008800, IO_MUX 0x60009000, USB_SERIAL_JTAG 0x60038000,
//	    APB_SARADC 0x60040000
//	register/soc/sens_reg.h:15,81,119,127,243,339,377,391,399,413,1407,1433
//	    the SAR registers inside SENS (offsets below)
//	register/soc/apb_saradc_reg.h:261  APB_SARADC_APB_ADC_ARB_CTRL_REG +0x38
//	register/soc/efuse_reg.h:677,897,965,1147
//	    RD_MAC_SPI_SYS_0 +0x44 (BLK1), RD_SYS_PART1_DATA0 +0x5c (BLK2)
//	include/soc/regi2c_defs.h:12-26   I2C_MST_ANA_CONF0 0x6000E040,
//	    ANA_CONFIG 0x6000E044 (I2C_SAR_M b18), ANA_CONFIG2 0x6000E048 (ANA_SAR_CFG2_M b16)
//	include/soc/regi2c_saradc.h:10-67  I2C_SAR_ADC slave 0x69 and its registers
//	register/soc/io_mux_reg.h:12-65,152  pad control bits; USB pins 19/20
//	register/soc/usb_serial_jtag_reg.h:353,370  CONF0 +0x18, USB_PAD_ENABLE b14
//	include/soc/adc_channel.h:12-63   GPIO1..10 = ADC1 ch0..9, GPIO11..20 = ADC2 ch0..9
package adc

const (
	// The register windows the backend touches (reg_base.h).
	sensBase      uintptr = 0x60008800 // DR_REG_SENS_BASE
	apbSaradcBase uintptr = 0x60040000 // DR_REG_APB_SARADC_BASE
	efuseBase     uintptr = 0x60007000 // DR_REG_EFUSE_BASE
	ioMuxBase     uintptr = 0x60009000 // DR_REG_IO_MUX_BASE
	gpioBase      uintptr = 0x60004000 // DR_REG_GPIO_BASE
	usbJtagBase   uintptr = 0x60038000 // DR_REG_USB_SERIAL_JTAG_BASE

	// The SENS SAR registers (sens_reg.h).
	sensRegReader1Ctrl uintptr = 0x00  // SENS_SAR_READER1_CTRL_REG
	sensRegMeas1Ctrl2  uintptr = 0x0C  // SENS_SAR_MEAS1_CTRL2_REG
	sensRegMeas1Mux    uintptr = 0x10  // SENS_SAR_MEAS1_MUX_REG
	sensRegAtten1      uintptr = 0x14  // SENS_SAR_ATTEN1_REG
	sensRegReader2Ctrl uintptr = 0x24  // SENS_SAR_READER2_CTRL_REG
	sensRegMeas2Ctrl2  uintptr = 0x30  // SENS_SAR_MEAS2_CTRL2_REG
	sensRegMeas2Mux    uintptr = 0x34  // SENS_SAR_MEAS2_MUX_REG
	sensRegAtten2      uintptr = 0x38  // SENS_SAR_ATTEN2_REG
	sensRegPowerXpdSar uintptr = 0x3C  // SENS_SAR_POWER_XPD_SAR_REG
	sensRegSlaveAddr1  uintptr = 0x40  // SENS_SAR_SLAVE_ADDR1_REG
	sensRegPeriClkGate uintptr = 0x104 // SENS_SAR_PERI_CLK_GATE_CONF_REG
	sensRegPeriReset   uintptr = 0x108 // SENS_SAR_PERI_RESET_CONF_REG

	// SAR_READERn_CTRL fields (sens_reg.h:15-60, 243-290): clk_div [7:0],
	// data_inv b28 (unit1) / b29 (unit2).
	sensClkDivShift  = 0
	sensClkDivMsk    = 0xFF
	sensSar1DataInv  = 1 << 28
	sensSar2DataInv  = 1 << 29
	sarClkDivDefault = 1 // ADC_LL_SAR_CLK_DIV_DEFAULT (adc_ll.h:49)

	// SAR_MEASn_CTRL2 fields (sens_reg.h:81-118, 339-376): en_pad_force b31,
	// en_pad [30:19], start_force b18, start_sar b17, done_sar b16,
	// data_sar [15:0].
	sensEnPadForce uint32 = 1 << 31
	sensEnPadShift        = 19
	sensEnPadMsk   uint32 = 0xFFF
	sensStartForce uint32 = 1 << 18
	sensStartSar   uint32 = 1 << 17
	sensDoneSar    uint32 = 1 << 16
	sensDataSarMsk uint32 = 0xFFFF

	// SAR_MEAS1_MUX (sens_reg.h:119-126): sar1_dig_force b31.
	sensSar1DigForce uint32 = 1 << 31

	// SAR_MEAS2_MUX (sens_reg.h:377-390): sar2_rtc_force b31,
	// sar2_pwdet_cct [30:28].
	sensPwdetCctShift   = 28
	sensPwdetCctMsk     = 0x7
	sensPwdetCctDefault = 4 // ADC_LL_PWDET_CCT_DEFAULT (adc_ll.h:71)

	// SAR_POWER_XPD_SAR (sens_reg.h:399-412): sarclk_en b31,
	// force_xpd_sar [30:29].
	sensSarClkEn         uint32 = 1 << 31
	sensForceXpdSarShift        = 29
	sensForceXpdSarMsk   uint32 = 0x3 << sensForceXpdSarShift
	sensForceXpdSarOn    uint32 = 0x3 << sensForceXpdSarShift

	// SAR_PERI_CLK_GATE_CONF / SAR_PERI_RESET_CONF (sens_reg.h:1407-1450):
	// saradc_clk_en b30, saradc_reset b30.
	sensSaradcClkEn uint32 = 1 << 30
	sensSaradcReset uint32 = 1 << 30

	// SAR_SLAVE_ADDR1 (sens_reg.h:413-430): meas_status [29:22].
	sensMeasStatusShift = 22
	sensMeasStatusMsk   = 0xFF

	// APB_SARADC_APB_ADC_ARB_CTRL_REG (apb_saradc_reg.h:261-310):
	// fix_priority b12, wifi_priority [11:10], rtc_priority [9:8],
	// apb_priority [7:6], grant_force b5, wifi_force b4, rtc_force b3,
	// apb_force b2.
	apbRegArbCtrl    uintptr = 0x38
	arbFixPriority   uint32  = 1 << 12
	arbWifiPrioShift         = 10
	arbRtcPrioShift          = 8
	arbApbPrioShift          = 6
	arbPrioMsk       uint32  = 0x3
	arbGrantForce    uint32  = 1 << 5
	arbWifiForce     uint32  = 1 << 4
	arbRtcForce      uint32  = 1 << 3
	arbApbForce      uint32  = 1 << 2

	// The analog-I2C master and SAR slave enable bits (regi2c_defs.h):
	// the control word carries slave id [7:0], register address [15:8],
	// data [23:16], wr_cntl b24, busy b25.
	anaMstCtrl       uintptr = 0x6000E040
	anaConfigReg     uintptr = 0x6000E044
	anaConfig2Reg    uintptr = 0x6000E048
	regi2cSarBlock   uint32  = 0x69 // I2C_SAR_ADC (regi2c_saradc.h:10)
	regi2cBusyB      uint32  = 1 << 25
	regi2cWrCtlB     uint32  = 1 << 24
	regi2cDataShift          = 16
	regi2cAddrShift          = 8
	anaI2cSarForcePD uint32  = 1 << 18 // I2C_SAR_M (regi2c_defs.h:25)
	anaI2cSarForcePu uint32  = 1 << 16 // ANA_SAR_CFG2_M (regi2c_defs.h:29)

	// The SAR slave's registers (regi2c_saradc.h): unit1 init code high/low,
	// unit2 init code high/low, and the DREF field [6:4] of 0x2 / 0x5.
	regi2cSar1InitHighAddr uint8 = 0x1
	regi2cSar1InitLowAddr  uint8 = 0x0
	regi2cSar2InitHighAddr uint8 = 0x4
	regi2cSar2InitLowAddr  uint8 = 0x3
	regi2cSar1DrefAddr     uint8 = 0x2
	regi2cSar2DrefAddr     uint8 = 0x5
	regi2cInitHighMsb      uint8 = 3
	regi2cInitHighLsb      uint8 = 0
	regi2cInitLowMsb       uint8 = 7
	regi2cInitLowLsb       uint8 = 0
	regi2cDrefMsb          uint8 = 6
	regi2cDrefLsb          uint8 = 4

	// The eFuse read windows: BLK1 (MAC_SPI_SYS_0..5) and BLK2
	// (SYS_PART1_DATA0..7) (efuse_reg.h:677,965).
	efuseBlk1Base uintptr = 0x44 // EFUSE_RD_MAC_SPI_SYS_0_REG
	efuseBlk2Base uintptr = 0x5C // EFUSE_RD_SYS_PART1_DATA0_REG

	// IO_MUX pad fields (io_mux_reg.h:42-65): FUN_PD b7, FUN_PU b8,
	// FUN_IE b9, MCU_SEL [14:12], PIN_FUNC_GPIO = 1.
	ioMuxFirstOffset = 0x04 // GPIO0_U
	ioMuxStride      = 4
	ioMuxFunPD       = 1 << 7
	ioMuxFunPU       = 1 << 8
	ioMuxFunIE       = 1 << 9
	ioMuxMcuSelShift = 12
	ioMuxMcuSelMsk   = 0x7 << ioMuxMcuSelShift
	ioMuxFuncGpio    = 1

	// GPIO_ENABLE_W1TC (gpio_reg.h:125), the per-pin output-select
	// register (gpio_reg.h:7789: GPIO_FUNC0_OUT_SEL_CFG_REG +0x554, stride 4;
	// OEN_SEL b10, OEN_INV_SEL b11) and the USB-Serial/JTAG pad gate
	// (usb_serial_jtag_reg.h:353,370; io_mux_reg.h:152): GPIO19/20 are the
	// USB D-/D+ pads.
	gpioRegEnableW1TC   uintptr = 0x28
	gpioRegFuncOutSel   uintptr = 0x554
	gpioFuncOenSel      uint32  = 1 << 10
	gpioFuncOenInvSel   uint32  = 1 << 11
	usbJtagConf0        uintptr = 0x18
	usbJtagUsbPadEnable uint32  = 1 << 14
	usbPinDM            Pin     = 19
	usbPinDP            Pin     = 20
)

// pinChan maps an analog pad to (unit, channel): GPIO1..10 are ADC1
// channels 0..9 and GPIO11..20 ADC2 channels 0..9 (adc_channel.h:12-63).
func pinChan(pin int32) (uint32, uint32, bool) {
	if pin >= 1 && pin <= 10 {
		return 0, uint32(pin - 1), true
	}
	if pin >= 11 && pin <= 20 {
		return 1, uint32(pin - 11), true
	}
	return 0, 0, false
}
