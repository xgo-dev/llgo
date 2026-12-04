//go:build esp32s31

// Register facts the baremetal temperature backend needs for the ESP32-S31.
// Every value is transcribed from the ESP-IDF SOC headers (paths relative
// to components/), with the line it comes from.
//
//	register/soc/reg_base.h:96,111,92,87    EFUSE 0x20715000, TSENS 0x20818000, LP_PERICLKRST 0x20710000, PMU 0x20704000
//	register/soc/lp_peri_clkrst_reg.h:264-267 + struct:236-252  TSENS_CTRL +0x30: clk_en b30, rst_en b31
//	register/soc/tsens_reg.h / tsens_struct.h  the TSENS block (offsets and fields below)
//	register/soc/efuse_reg.h:1474 + struct  RD_SYS_PART1_DATA4 +0x78, temp_calibration [9:0]
//	include/modem/reg_base.h:20-25      MODEM_LPCON 0x2010F000, I2C_ANA_MST 0x2010F800
//	include/modem/modem_lpcon_reg.h:140-151  CLK_CONF +0x18, CLK_I2C_MST_EN b2
//	include/modem/i2c_ana_mst_reg.h:190  REGI2C_PERIF_BIT_MASK BIT(9) - the PERIF slave's CONF bit
//	soc/esp32s31/include/soc/regi2c_saradc.h:115-117  I2C_SARADC_TSENS_DAC addr 0x6, [3:0]
//	esp_hal_ana_conv/esp32s31/include/hal/temperature_sensor_ll.h  the conversion factors and the REGI2C range write
//	esp_hal_ana_conv/temperature_sensor_hal.c:16-44  the hal conversion and the attribute table shape
//	register/soc/pmu_reg.h:4218-4232    ANA_PERI_PWR_CTRL +0x208: XPD_PERIF_I2C b30, RSTB_PERIF_I2C b31
package temp

const (
	tsensBase uintptr = 0x20818000

	// TSENS block offsets (tsens_reg.h).
	tsensRegCtrl     uintptr = 0x00
	tsensRegIntSt    uintptr = 0x0C
	tsensRegIntEna   uintptr = 0x10
	tsensRegIntClr   uintptr = 0x14
	tsensRegWakeup   uintptr = 0x24
	tsensRegSampleRt uintptr = 0x28

	// TSENS_CTRL fields (tsens_struct.h:19-52): out [7:0] RO (the 8-bit
	// measurement), ready b8, sample_en b9, clk_div [21:14] (default 6,
	// no actual impact per the LL), power_up b22, power_up_force b23.
	tsensOutMsk     uint32 = 0xFF << 0
	tsensReady      uint32 = 1 << 8
	tsensSampleEn   uint32 = 1 << 9
	tsensClkDivMsk  uint32 = 0x7F << 14
	tsensClkDivSh   uint   = 14
	tsensPowerUp    uint32 = 1 << 22
	tsensPowerUpFrc uint32 = 1 << 23

	// WAKEUP_CTRL (tsens_struct.h, the wakeup_ctrl register): th_low
	// [7:0], th_high [21:14] (reset 255), wakeup_en b30, wakeup_mode b31.
	tsensThLowMsk  uint32 = 0xFF << 0
	tsensThHighMsk uint32 = 0xFF << 14
	tsensThHighSh  uint   = 14
	tsensWakeupEn  uint32 = 1 << 30

	// LP_PERICLKRST.TSENS_CTRL (+0x30, lp_peri_clkrst_struct.h:242-249):
	// the clock gate and reset pulse.
	lpClkrstBase     uintptr = 0x20710000
	lpClkrstTsensOff uintptr = 0x30
	lpTsensClkEn     uint32  = 1 << 30
	lpTsensRstEn     uint32  = 1 << 31

	// The eFuse calibration word (reg_base.h:96, efuse_reg.h:1474,
	// tsens rd_sys_part1_data4): temp_calibration [9:0], 10-bit
	// signed-magnitude - BIT(9) is the sign (temperature_sensor_ll_load_
	// calib_param:267-272).
	efuseBase         uintptr = 0x20715000
	efuseRdSysPart1D4 uintptr = 0x78
	efuseTempCalMsk   uint32  = 0x3FF
	efuseTempCalSign  uint32  = 1 << 9

	// The conversion factors (temperature_sensor_ll.h:40-45) and the
	// attribute table (temperature_sensor_periph.c:9-16): offset,
	// reg_val, range min/max, error_max per entry. OFFSET_SCALE falls
	// back to 1 on this chip (temperature_sensor_hal.c:16-17).
	tsensAdcFactor    int32 = 4386
	tsensDacFactor    int32 = 278800
	tsensOffsetFactor int32 = 205200
	tsensDenominator  int32 = 10000
	tsensMeasureMin   int32 = -40
	tsensMeasureMax   int32 = 125

	// The REGI2C bridge: the analog-I2C master in the modem power domain
	// (the same controller the adc backend drives; replicated per the
	// pkg/esp dependency-free rule). The PERIF slave (0x69) carries the
	// tsens range DAC at register 0x6 bits [3:0]; its CONF bit is BIT(9)
	// (regi2c_impl.c:22,65-66 + i2c_ana_mst_reg.h:190).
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
	regi2cPerifBlock    uint32  = 0x69
	regi2cPerifConfB    uint32  = 1 << 9
	tsensDacAddr        uint8   = 0x6
	tsensDacMsb         uint8   = 3
	tsensDacLsb         uint8   = 0

	// The bridge's power chain (shared with the adc backend's shape):
	// MODEM_LPCON CLK_CONF +0x18 clk_i2c_mst_en b2 (modem_lpcon_reg.h:
	// 140-151) and PMU ANA_PERI_PWR_CTRL +0x208 XPD/RSTB b30/31
	// (pmu_reg.h:4218-4232).
	modemLpconBase  uintptr = 0x2010F000
	lpconClkConfOff uintptr = 0x18
	lpconI2cMstEn   uint32  = 1 << 2
	pmuBase         uintptr = 0x20704000
	pmuAnaPwrCtrl   uintptr = 0x208
	pmuXpdPerifI2C  uint32  = 1 << 30
	pmuRstbPerifI2C uint32  = 1 << 31
)

// tsensAttr is one row of temperature_sensor_attributes
// (temperature_sensor_periph.c:9-16): the offset folded into the
// conversion, the REGI2C DAC value that selects the row, the degree range
// it covers and the error bound the install sorts by.
type tsensAttr struct {
	offset int32
	regVal uint32
	rMin   int32
	rMax   int32
	error  int32
}

// tsensAttributes is the chip's range table, in the header's order.
var tsensAttributes = [5]tsensAttr{
	{-2, 5, 50, 125, 3},
	{-1, 7, 20, 100, 2},
	{0, 15, -10, 80, 1},
	{1, 11, -30, 50, 2},
	{2, 10, -40, 20, 3},
}

// tsensNotUsed mirrors INT_NOT_USED (temperature_sensor_hal.c:19): the
// record range starts unset.
const tsensNotUsed int32 = 999999

// halDegree is the hal's raw conversion
// (temperature_sensor_hal.c:41-45): degree = (4386*out - 278800*offset -
// 205200) / 10000, C integer division throughout (Go truncates the same
// way).
func halDegree(offset, out int32) int32 {
	return (tsensAdcFactor*out - tsensDacFactor*offset/tsensOffsetScale() - tsensOffsetFactor) / tsensDenominator
}

// tsensOffsetScale is OFFSET_SCALE, which the S31 LL leaves undefined so
// the hal's fallback of 1 applies (temperature_sensor_hal.c:16-17).
func tsensOffsetScale() int32 { return 1 }

// chooseRange mirrors temperature_sensor_hal_get_degree's branch chain
// (temperature_sensor_hal.c:62-74): the indices for a degree outside the
// recorded range.
func chooseRange(degree int32) int {
	switch {
	case degree >= tsensAttributes[1].rMax:
		return 0
	case degree >= tsensAttributes[2].rMax && degree < tsensAttributes[1].rMax:
		return 1
	case degree <= tsensAttributes[2].rMin && degree > tsensAttributes[3].rMin:
		return 3
	case degree <= tsensAttributes[3].rMin:
		return 4
	}
	return 2
}

// sortRangeOrder is the install-time selection order: stable sort by
// error_max (accuracy_compare, temperature_sensor.c:46-48) over the
// header-ordered table - the middles-accuracy-first permutation.
func sortRangeOrder() [5]int {
	idx := [5]int{0, 1, 2, 3, 4}
	// insertion sort, stable, by error asc
	for i := 1; i < 5; i++ {
		for j := i; j > 0 && tsensAttributes[idx[j]].error < tsensAttributes[idx[j-1]].error; j-- {
			idx[j], idx[j-1] = idx[j-1], idx[j]
		}
	}
	return idx
}

// parseDeltaT decodes the eFuse calibration: 10-bit signed-magnitude,
// BIT(9) the sign (temperature_sensor_ll_load_calib_param:267-272).
func parseDeltaT(raw uint32) int32 {
	if raw&efuseTempCalSign != 0 {
		return -int32(raw &^ efuseTempCalSign)
	}
	return int32(raw)
}
