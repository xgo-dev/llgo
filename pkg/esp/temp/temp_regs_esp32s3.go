//go:build esp32s3

// Register facts the baremetal temperature backend needs for the ESP32-S3.
// Every value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths
// relative to components/), with the line it comes from. The S3 is the tsens
// v1 shape (same analog front end, conversion factors and attribute table as
// the C3), but the sensor block lives in SENS rather than APB_SARADC and its
// bus clock/reset sit in SENS's own gate registers.
//
//	register/soc/reg_base.h:16,13,59      SENS 0x60008800, EFUSE 0x60007000, SYSTEM 0x600C0000
//	register/soc/sens_reg.h:461-470       SENS_SAR_TSENS_CTRL +0x50
//	register/soc/sens_reg.h:472-480       SENS_SAR_TSENS_CTRL2 +0x54
//	register/soc/sens_reg.h:1407,1420     SENS_SAR_PERI_CLK_GATE_CONF +0x104, TSENS_CLK_EN b29
//	register/soc/sens_reg.h:1433,1440     SENS_SAR_PERI_RESET_CONF +0x108, TSENS_RESET b29
//	esp_hal_ana_conv/esp32s3/include/hal/temperature_sensor_ll.h  the LL sequence
//	esp_hal_ana_conv/esp32s3/temperature_sensor_periph.c:9-16  the attribute table
//	include/soc/regi2c_defs.h:12-26       I2C_MST_ANA_CONF0 0x6000E040, ANA_CONFIG 0x6000E044, ANA_CONFIG2 0x6000E048
//	include/soc/regi2c_saradc.h:18,73-75  I2C_SAR_ADC slave 0x69, TSENS_DAC reg 0x6 [3:0]
//	esp_hal_regi2c/esp32s3/include/hal/regi2c_ctrl_ll.h:37-49  sar periph enable bits
//	register/soc/efuse_reg.h:1013-1030    RD_SYS_PART1_DATA4 +0x6c: BLK_VERSION_MAJOR [1:0], TEMP_CALIB [12:4]
package temp

const (
	// The sensor registers live inside the SENS block.
	tsensBase uintptr = 0x60008800 // DR_REG_SENS_BASE (reg_base.h:16)

	tsensRegCtrl  uintptr = 0x50  // SENS_SAR_TSENS_CTRL_REG
	tsensRegCtrl2 uintptr = 0x54  // SENS_SAR_TSENS_CTRL2_REG
	sensClkGate   uintptr = 0x104 // SENS_SAR_PERI_CLK_GATE_CONF_REG
	sensReset     uintptr = 0x108 // SENS_SAR_PERI_RESET_CONF_REG

	// SAR_TSENS_CTRL fields (sens_reg.h:476-520): tsens_out [7:0] RO,
	// tsens_ready b8, tsens_clk_div [21:14], tsens_power_up b22,
	// tsens_power_up_force b23, tsens_dump_out b24.
	tsensOutMsk       uint32 = 0xFF << 0
	tsensReady        uint32 = 1 << 8
	tsensPowerUp      uint32 = 1 << 22
	tsensPowerUpForce uint32 = 1 << 23
	tsensDumpOut      uint32 = 1 << 24

	// SAR_TSENS_CTRL2 fields (sens_reg.h:526-538): tsens_xpd_force [13:12].
	tsensXpdForce uint32 = 1 << 12

	// SAR_PERI_CLK_GATE_CONF / SAR_PERI_RESET_CONF (sens_reg.h:1420,1440):
	// tsens_clk_en b29, tsens_reset b29.
	tsensClkEn uint32 = 1 << 29
	tsensReset uint32 = 1 << 29

	// The conversion factors (temperature_sensor_ll.h:38-45) and the
	// attribute table (temperature_sensor_periph.c:9-16): identical to the
	// C3 (same tsens v1 analog front end).
	tsensAdcFactor    int32 = 4386
	tsensDacFactor    int32 = 278800
	tsensOffsetFactor int32 = 205200
	tsensDenominator  int32 = 10000
	tsensMeasureMin   int32 = -40
	tsensMeasureMax   int32 = 125

	// The REGI2C bridge: a single analog-I2C master in the APB domain at
	// 0x6000E040 (regi2c_defs.h:12). The transaction word is the ROM-era
	// REGI2C_RTC_* layout - slave id [7:0], reg addr [15:8], data
	// [23:16], wr_cntl [24], busy [25]. The S3 has no master root clock
	// gate (ANA_I2C_MST_CLK_HAS_ROOT_GATING undefined) and no slave
	// selection registers; the sar slave's power gates are I2C_SAR_M
	// (BIT(18) of ANA_CONFIG_REG) and ANA_SAR_CFG2_M (BIT(16) of
	// ANA_CONFIG2_REG), driven by regi2c_ctrl_ll_i2c_sar_periph_enable
	// (regi2c_ctrl_ll.h:37-41) at power_acquire (sar_tsens_ctrl.c:45).
	anaMstCtrl       uintptr = 0x6000E040
	anaConfigReg     uintptr = 0x6000E044
	anaConfig2Reg    uintptr = 0x6000E048
	regi2cBusyB      uint32  = 1 << 25
	regi2cWrCtlB     uint32  = 1 << 24
	regi2cDataShift          = 16
	regi2cAddrShift          = 8
	regi2cSarBlock   uint32  = 0x69    // I2C_SAR_ADC (regi2c_saradc.h:18)
	anaI2cSarForcePD uint32  = 1 << 18 // I2C_SAR_M
	anaI2cSarForcePu uint32  = 1 << 16 // ANA_SAR_CFG2_M
	tsensDacAddr     uint8   = 0x6     // I2C_SARADC_TSENS_DAC (regi2c_saradc.h:73)
	tsensDacMsb      uint8   = 3
	tsensDacLsb      uint8   = 0

	// The eFuse trim word (efuse_reg.h:1013-1030): RD_SYS_PART1_DATA4
	// carries BLK_VERSION_MAJOR [1:0] and TEMP_CALIB [12:4], 9 bits. The
	// decode (temperature_sensor_ll_load_calib_param,
	// temperature_sensor_ll.h:166-181): major==0 means no calibration
	// (returns 0), BIT(8) of the field is the sign and the magnitude is
	// only the low 8 bits (the LL casts the field to uint8_t).
	efuseBase         uintptr = 0x60007000 // DR_REG_EFUSE_BASE (reg_base.h:13)
	efuseRdSysPart1D4 uintptr = 0x6C       // EFUSE_RD_SYS_PART1_DATA4_REG
	efuseBlkVerMajMsk uint32  = 0x3        // BLK_VERSION_MAJOR [1:0]
	efuseTempCalMsk   uint32  = 0x1FF      // TEMP_CALIB [12:4]
	efuseTempCalSh    uint    = 4
	efuseTempCalSign  uint32  = 1 << 8
	efuseTempCalMagM  uint32  = 0xFF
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

// tsensAttributes is the chip's range table, in the header's order
// (temperature_sensor_periph.c:9-16).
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
// (temperature_sensor_hal.c:33-37): degree = (4386*out - 278800*offset -
// 205200) / 10000, C integer division throughout (Go truncates the same
// way).
func halDegree(offset, out int32) int32 {
	return (tsensAdcFactor*out - tsensDacFactor*offset - tsensOffsetFactor) / tsensDenominator
}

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

// parseDeltaT decodes the eFuse trim from the whole RD_SYS_PART1_DATA4
// word (temperature_sensor_ll_load_calib_param,
// temperature_sensor_ll.h:166-181): blk_version_major 0 means the system
// block carries no calibration and the trim is 0; otherwise the 9-bit
// temp_calib field is signed-magnitude with BIT(8) the sign and an 8-bit
// magnitude (the LL decodes -(uint8_t)field), tenths of a degree.
func parseDeltaT(word uint32) int32 {
	if word&efuseBlkVerMajMsk == 0 {
		return 0
	}
	raw := (word >> efuseTempCalSh) & efuseTempCalMsk
	if raw&efuseTempCalSign != 0 {
		return -int32(raw & efuseTempCalMagM)
	}
	return int32(raw & efuseTempCalMagM)
}

// tempReg is the register window the S3 power/read helpers drive: the
// baremetal backend binds it to pkg/esp/internal/mmio, host tests bind a
// word map.
type tempReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// bmChipPowerOn opens the SENS tsens bus clock, pulses the block reset,
// powers the sensor up and forces the analog XPD
// (temperature_sensor_ll.h:52-98).
func bmChipPowerOn(reg tempReg) {
	reg.set(tsensBase+sensClkGate, tsensClkEn)
	reg.set(tsensBase+sensReset, tsensReset)
	reg.clear(tsensBase+sensReset, tsensReset)
	reg.set(tsensBase+tsensRegCtrl, tsensPowerUpForce|tsensPowerUp)
	reg.set(tsensBase+tsensRegCtrl2, tsensXpdForce)
}

// bmChipPowerOff unwinds the power path (temperature_sensor_ll_enable(false)
// plus temperature_sensor_ll_bus_clk_enable(false)).
func bmChipPowerOff(reg tempReg) {
	reg.clear(tsensBase+tsensRegCtrl, tsensPowerUpForce|tsensPowerUp)
	reg.clear(tsensBase+tsensRegCtrl2, tsensXpdForce)
	reg.clear(tsensBase+sensClkGate, tsensClkEn)
}

// bmChipReadRaw reads the 8-bit measurement out of SAR_TSENS_CTRL
// (temperature_sensor_ll_get_raw_value, temperature_sensor_ll.h:124-132):
// raise tsens_dump_out, wait for tsens_ready, drop it, take tsens_out.
func bmChipReadRaw(reg tempReg) int32 {
	reg.set(tsensBase+tsensRegCtrl, tsensDumpOut)
	for i := 0; i < 100_000; i++ {
		if reg.read(tsensBase+tsensRegCtrl)&tsensReady != 0 {
			break
		}
	}
	reg.clear(tsensBase+tsensRegCtrl, tsensDumpOut)
	return int32(reg.read(tsensBase+tsensRegCtrl) & tsensOutMsk)
}
