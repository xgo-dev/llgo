//go:build esp32c3

// Register facts the baremetal temperature backend needs for the ESP32-C3.
// Every value is transcribed from the ESP-IDF SOC headers (paths relative
// to components/, IDF v6.1.0 tree), with the line it comes from. The C3 is
// the tsens v1 shape: the sensor block lives inside APB_SARADC (the S31's
// own tsens block and the PMU/LP_PERICLKRST/modem power chain do not exist
// on this chip), the analog-I2C master is a single instance in the APB
// domain, and the eFuse trim is a 9-bit signed-magnitude field gated by
// the system-part block version.
//
//	register/soc/reg_base.h:45,34,6        APB_SARADC 0x60040000, EFUSE 0x60008800, SYSTEM 0x600C0000
//	register/soc/apb_saradc_reg.h:549-573  APB_TSENS_CTRL +0x058: TSENS_OUT [7:0] RO, CLK_DIV [21:14], IN_INV [13], TSENS_PU [22]
//	register/soc/apb_saradc_reg.h:575-581  APB_TSENS_CTRL2 +0x05C: TSENS_CLK_SEL [15]
//	register/soc/apb_saradc_struct.h:217-239  the two tsens unions (field layout as transcribed)
//	register/soc/system_reg.h:264-270      PERIP_CLK_EN1 +0x014: TSENS_CLK_EN b10
//	register/soc/system_reg.h:508-514      PERIP_RST_EN1 +0x01C: TSENS_RST b10
//	register/soc/system_struct.h:100,154   reg_tsens_clk_en / reg_tsens_rst field positions
//	register/soc/efuse_reg.h:884-905       RD_SYS_PART1_DATA4 +0x6C: BLK_VERSION_MAJOR [1:0], TEMP_CALIB [11:3]
//	include/soc/regi2c_defs.h:13,17-26     I2C_MST_ANA_CONF0 0x6000E040, ANA_CONFIG 0x6000E044, ANA_CONFIG2 0x6000E048
//	include/soc/regi2c_saradc.h:18-19,77-79  I2C_SAR_ADC slave 0x69 hostid 0; TSENS_DAC reg 0x6 [3:0]
//	esp_hal_ana_conv/esp32c3/include/hal/temperature_sensor_ll.h  the LL sequence (lines cited per field below)
//	esp_hal_ana_conv/temperature_sensor_hal.c  the hal conversion and branch chain (shared with S31)
//	esp_hal_ana_conv/esp32c3/temperature_sensor_periph.c:8-15  the attribute table
package temp

const (
	// The sensor registers live inside the APB_SARADC block (no tsens_reg.h
	// on this chip): temperature_sensor_ll_enable/get_raw_value drive
	// APB_SARADC.apb_tsens_ctrl (temperature_sensor_ll.h:49-54,118-121).
	tsensBase uintptr = 0x60040000 // DR_REG_APB_SARADC_BASE (reg_base.h:45)

	tsensRegCtrl  uintptr = 0x58 // APB_SARADC_APB_TSENS_CTRL_REG (apb_saradc_reg.h:549)
	tsensRegCtrl2 uintptr = 0x5C // APB_SARADC_APB_TSENS_CTRL2_REG (apb_saradc_reg.h:575)

	// APB_TSENS_CTRL fields (apb_saradc_reg.h:549-573, struct :217-227):
	// tsens_out [7:0] RO (the 8-bit measurement), tsens_in_inv [13],
	// tsens_clk_div [21:14] (default 6, no actual impact per the LL),
	// tsens_pu [22] (the sensor power, temperature_sensor_ll.h:49-54).
	tsensOutMsk    uint32 = 0xFF << 0
	tsensInInv     uint32 = 1 << 13
	tsensClkDivMsk uint32 = 0xFF << 14
	tsensClkDivSh  uint   = 14
	tsensPu        uint32 = 1 << 22

	// APB_TSENS_CTRL2 (apb_saradc_reg.h:575-599): xpd_wait [11:0],
	// xpd_force [13:12], clk_inv [14] (reset 1), clk_sel [15].
	// temperature_sensor_ll_clk_sel writes clk_sel: XTAL=1, RC_FAST=0
	// (temperature_sensor_ll.h:85-106); the driver default is XTAL
	// (soc/esp32c3/include/soc/clk_tree_defs.h:201-205).
	tsensXpdWaitMsk  uint32 = 0xFFF << 0
	tsensXpdForceMsk uint32 = 0x3 << 12
	tsensClkInv      uint32 = 1 << 14
	tsensClkSelXtal  uint32 = 1 << 15

	// The SYSTEM-domain bus clock and reset (SYSTEM.perip_clk_en1/
	// perip_rst_en1, temperature_sensor_ll.h:57-77; the power_acquire
	// caller is esp_hw_support/sar_tsens_ctrl.c:48-51).
	systemBase        uintptr = 0x600C0000 // DR_REG_SYSTEM_BASE (reg_base.h:6)
	systemPeripClkEn1 uintptr = 0x14       // SYSTEM_PERIP_CLK_EN1_REG (system_reg.h:264)
	systemPeripRstEn1 uintptr = 0x1C       // SYSTEM_PERIP_RST_EN1_REG (system_reg.h:508)
	systemTsensClkEn  uint32  = 1 << 10    // SYSTEM_TSENS_CLK_EN (system_reg.h:267)
	systemTsensRst    uint32  = 1 << 10    // SYSTEM_TSENS_RST (system_reg.h:511)

	// The conversion factors (temperature_sensor_ll.h:33-42) and the
	// attribute table (temperature_sensor_periph.c:8-15): identical
	// factors and rows to the S31 (same tsens v1 analog front end).
	tsensAdcFactor    int32 = 4386
	tsensDacFactor    int32 = 278800
	tsensOffsetFactor int32 = 205200
	tsensDenominator  int32 = 10000
	tsensMeasureMin   int32 = -40
	tsensMeasureMax   int32 = 125

	// The REGI2C bridge: a single analog-I2C master in the APB domain at
	// 0x6000E040 (regi2c_defs.h:13). The transaction word is the ROM-era
	// REGI2C_RTC_* layout - slave id [7:0], reg addr [15:8], data
	// [23:16], wr_cntl [24], busy [25] - the shape the S31 impl spells
	// out (esp_hal_regi2c/esp32s31/regi2c_impl.c:99-115); the C3 has no
	// CONF1/CONF2 slave-selection registers (single instance) and no
	// master root clock gate (ANA_I2C_MST_CLK_HAS_ROOT_GATING undefined,
	// so esp_hw_support/include/esp_private/regi2c_ctrl.h:58-63's
	// ANALOG_CLOCK_ENABLE is a no-op). The sar slave's power gates are
	// ANA_I2C_SAR_FORCE_PD (BIT(18) of ANA_CONFIG_REG) and
	// ANA_I2C_SAR_FORCE_PU (BIT(16) of ANA_CONFIG2_REG), driven by
	// regi2c_ctrl_ll_i2c_sar_periph_enable (esp_hal_regi2c/esp32c3/
	// include/hal/regi2c_ctrl_ll.h:49-52) at power_acquire
	// (sar_tsens_ctrl.c:45 via esp_hw_support/sar_periph_ctrl_common.c:21-30).
	anaMstCtrl       uintptr = 0x6000E040
	anaConfigReg     uintptr = 0x6000E044
	anaConfig2Reg    uintptr = 0x6000E048
	regi2cBusyB      uint32  = 1 << 25
	regi2cWrCtlB     uint32  = 1 << 24
	regi2cDataShift          = 16
	regi2cAddrShift          = 8
	regi2cSarBlock   uint32  = 0x69 // I2C_SAR_ADC (regi2c_saradc.h:18)
	anaI2cSarForcePD uint32  = 1 << 18
	anaI2cSarForcePu uint32  = 1 << 16
	tsensDacAddr     uint8   = 0x6 // I2C_SARADC_TSENS_DAC (regi2c_saradc.h:77)
	tsensDacMsb      uint8   = 3
	tsensDacLsb      uint8   = 0

	// The eFuse trim word (efuse_reg.h:884-905): RD_SYS_PART1_DATA4
	// carries BLK_VERSION_MAJOR [1:0] (read back by
	// efuse_ll_get_blk_version_major, hal/esp32c3/include/hal/
	// efuse_ll.h:71-74) and TEMP_CALIB [11:3], 9 bits. The decode
	// (temperature_sensor_ll_load_calib_param,
	// temperature_sensor_ll.h:166-181): major==0 means no calibration
	// (returns 0), BIT(8) of the field is the sign and the magnitude is
	// only the low 8 bits (the LL casts the field to uint8_t).
	efuseBase         uintptr = 0x60008800 // DR_REG_EFUSE_BASE (reg_base.h:34)
	efuseRdSysPart1D4 uintptr = 0x6C       // EFUSE_RD_SYS_PART1_DATA4_REG (efuse_reg.h:884)
	efuseBlkVerMajMsk uint32  = 0x3        // BLK_VERSION_MAJOR [1:0] (efuse_reg.h:885-890)
	efuseTempCalMsk   uint32  = 0x1FF      // TEMP_CALIB [11:3] (efuse_reg.h:899-905)
	efuseTempCalSh    uint    = 3
	efuseTempCalSign  uint32  = 1 << 8
	efuseTempCalMagM  uint32  = 0xFF
)

// tsensAttr is one row of temperature_sensor_attributes
// (temperature_sensor_periph.c:8-15): the offset folded into the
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
// (temperature_sensor_periph.c:9-15).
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

// tempReg is the register window the C3 power/read helpers drive: the
// baremetal backend binds it to pkg/esp/internal/mmio, host tests bind a
// word map.
type tempReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// bmChipPowerOn opens the SYSTEM bus clock, pulses the block reset, powers
// the sensor up and selects XTAL (temperature_sensor_ll.h:57-106; the
// driver's TEMPERATURE_SENSOR_CLK_SRC_DEFAULT, clk_tree_defs.h:201-205).
func bmChipPowerOn(reg tempReg) {
	reg.set(systemBase+systemPeripClkEn1, systemTsensClkEn) // sar_tsens_ctrl.c:48-49
	reg.set(systemBase+systemPeripRstEn1, systemTsensRst)   // the reset pulse
	reg.clear(systemBase+systemPeripRstEn1, systemTsensRst) // (temperature_sensor_ll.h:69-72)
	reg.set(tsensBase+tsensRegCtrl, tsensPu)                // ll_enable(true), sar_tsens_ctrl.c:52
	reg.set(tsensBase+tsensRegCtrl2, tsensClkSelXtal)       // ll_clk_sel(XTAL)
}

// bmChipPowerOff unwinds the power path (sar_tsens_ctrl.c:71-77).
func bmChipPowerOff(reg tempReg) {
	reg.clear(tsensBase+tsensRegCtrl, tsensPu)
	reg.clear(systemBase+systemPeripClkEn1, systemTsensClkEn)
}

// bmChipReadRaw reads the 8-bit measurement out of APB_TSENS_CTRL.
func bmChipReadRaw(reg tempReg) int32 {
	return int32(reg.read(tsensBase+tsensRegCtrl) & tsensOutMsk)
}
