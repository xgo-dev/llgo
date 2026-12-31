//go:build esp32s3

package adc

// The S3's curve-fitting calibration math, ported from the IDF's
// esp_adc/adc_cali_curve_fitting.c, esp_adc/esp32s3/curve_fitting_coefficients.c
// and efuse/esp32s3/esp_efuse_rtc_calib.c. No hardware access: every
// function takes an eFuse field reader, so the host test suite pins the
// math against the C formulas.
//
// The conversion chain for one raw sample:
//
//	raw (12-bit code)
//	  -> first step: V1 = raw * (65536 * 850 / digi) / 65536, where digi is
//	     the reference point the calibration eFuse recorded for this unit
//	     and attenuation (the eFuse stores per-attenuation differences that
//	     accumulate into the full code)
//	  -> second step: error = sum_i (variable[i] * coef[i][0] / coef[i][1])
//	     * sign[i], variable[i] = V1^i (3 terms for atten 0..2, 5 for atten 3)
//	  -> voltage = V1 - error
//
// The scheme exists only when the calibration eFuse block is burnt at
// version 1 (BLK_VERSION_MAJOR == 1); an unburnt block has no reference
// point, and the IDF's scheme creation reports ESP_ERR_NOT_SUPPORTED.

// s3EfuseRead reads one bit field from an eFuse block: blk is efuseBlk1Base
// or efuseBlk2Base (relative to efuseBase), bit the field's bit offset
// inside the block, width its size in bits. It mirrors the IDF's
// esp_efuse_read_field_blob for the fields used here.
type s3EfuseRead func(blk uintptr, bit, width uint32) uint32

const (
	// BLK2 carries the block version (bit 128, 2 bits) and the per-atten
	// init codes and cal voltages (esp_efuse_table.csv:219-248).
	s3BlkVerMajorBit   = 128
	s3BlkVerMajorWidth = 2

	// ADC2_CAL_VOL_ATTEN3 is the one calibration field that lives in BLK1
	// (esp_efuse_table.csv:217).
	s3CalVolAtten3Blk1Bit   = 186
	s3CalVolAtten3Blk1Width = 6

	// The reference voltage is fixed at 850 mV on this chip
	// (esp_efuse_rtc_calib.c:get_cal_voltage).
	s3CalVolMv = 850

	// coeff_a is a float scaled to an integer (adc_cali_curve_fitting.c:26).
	s3CoeffAScale = 65536
)

// The eFuse bit offsets and widths of the per-attenuation init codes and
// calibration voltages (esp_efuse_table.csv:222-248). Unit index 0 is ADC1,
// 1 is ADC2; atten index is the ADC_ATTEN_DB_* value.
var (
	s3InitCodeBits = [2][4]uint32{
		{149, 157, 163, 169},
		{175, 183, 189, 195},
	}
	s3InitCodeLens = [2][4]uint32{
		{8, 6, 6, 6},
		{8, 6, 6, 6},
	}
	s3CalVolBits = [2][4]uint32{
		{201, 209, 217, 225},
		{233, 241, 248, 0}, // atten3 is in BLK1, see s3CalVolAtten3Blk1Bit
	}
	s3CalVolLens = [2][4]uint32{
		{8, 8, 8, 8},
		{8, 7, 7, 6},
	}
)

// s3CaliVersion is esp_efuse_rtc_calib_get_ver: 1 when BLK_VERSION_MAJOR
// is 1 (the ADC calibration V1 block), 0 otherwise.
func s3CaliVersion(read s3EfuseRead) int32 {
	if read(efuseBlk2Base, s3BlkVerMajorBit, s3BlkVerMajorWidth) == 1 {
		return 1
	}
	return 0
}

// s3InitCode is esp_efuse_rtc_calib_get_init_code (version 1): the
// per-attenuation initial code the SAR analog front end loads before a
// conversion. Version 0 (unburnt block) yields 0, the value the IDF's
// adc_calc_hw_calibration_code leaves when the block is not burnt.
func s3InitCode(version int32, unit, atten uint32, read s3EfuseRead) uint32 {
	if version != 1 || unit > 1 || atten > 3 {
		return 0
	}
	var diff [4]uint32
	for i := 0; i < 4; i++ {
		diff[i] = read(efuseBlk2Base, s3InitCodeBits[unit][i], s3InitCodeLens[unit][i])
	}
	var icode [4]uint32
	if unit == 0 {
		icode[0] = diff[0] + 1850
		icode[1] = diff[1] + icode[0] + 90
		icode[2] = diff[2] + icode[1]
		icode[3] = diff[3] + icode[2] + 70
	} else {
		icode[0] = diff[0] + 2020
		icode[1] = diff[1] + icode[0]
		icode[2] = diff[2] + icode[1]
		icode[3] = diff[3] + icode[2]
	}
	return icode[atten]
}

// s3CalVoltage is esp_efuse_rtc_calib_get_cal_voltage: the reference point
// (digi code, 850 mV) for one unit and attenuation. The eFuse holds
// differences that accumulate across the attenuation ladder.
func s3CalVoltage(unit, atten uint32, read s3EfuseRead) (digi uint32, ok bool) {
	if unit > 1 || atten > 3 {
		return 0, false
	}
	var diff [8]uint32
	for i := 0; i < 8; i++ {
		u, a := uint32(i/4), uint32(i%4)
		blk := efuseBlk2Base
		bit := s3CalVolBits[u][a]
		width := s3CalVolLens[u][a]
		if u == 1 && a == 3 {
			blk = efuseBlk1Base
			bit = s3CalVolAtten3Blk1Bit
			width = s3CalVolAtten3Blk1Width
		}
		diff[i] = read(blk, bit, width)
	}
	var adc1Vol, adc2Vol [4]uint32
	adc1Vol[3] = diff[3] + 900
	adc1Vol[2] = diff[2] + adc1Vol[3] + 800
	adc1Vol[1] = diff[1] + adc1Vol[2] + 700
	adc1Vol[0] = diff[0] + adc1Vol[1] + 800
	adc2Vol[3] = adc1Vol[3] - diff[7] + 15
	adc2Vol[2] = adc1Vol[2] - diff[6] + 20
	adc2Vol[1] = adc1Vol[1] - diff[5] + 10
	adc2Vol[0] = adc1Vol[0] - diff[4] + 40
	if unit == 0 {
		return adc1Vol[atten], true
	}
	return adc2Vol[atten], true
}

// The second-step error-polynomial coefficients
// (esp_adc/esp32s3/curve_fitting_coefficients.c): each item is {K,
// multiple} and the real coefficient is K / multiple; sign is the term's
// sign. atten 0..2 use the first 3 terms, atten 3 all 5.
var s3ErrorCoef = [2][4][5][2]uint64{
	{ // ADC1
		{{27856531419538344, 1e16}, {50871540569528, 1e16}, {9798249589, 1e15}, {0, 0}, {0, 0}},
		{{29831022915028695, 1e16}, {49393185868806, 1e16}, {101379430548, 1e16}, {0, 0}, {0, 0}},
		{{23285545746296417, 1e16}, {147640181047414, 1e16}, {208385525314, 1e16}, {0, 0}, {0, 0}},
		{{644403418269478, 1e15}, {644334888647536, 1e16}, {1297891447611, 1e16}, {70769718, 1e15}, {13515, 1e15}},
	},
	{ // ADC2
		{{25668651654328927, 1e16}, {1353548869615, 1e16}, {36615265189, 1e16}, {0, 0}, {0, 0}},
		{{23690184690298404, 1e16}, {66319894226185, 1e16}, {118964995959, 1e16}, {0, 0}, {0, 0}},
		{{9452499397020617, 1e16}, {200996773954387, 1e16}, {259011467956, 1e16}, {0, 0}, {0, 0}},
		{{12247719764336924, 1e16}, {755717904943462, 1e16}, {1478791187119, 1e16}, {79672528, 1e15}, {15038, 1e15}},
	},
}

var s3ErrorSign = [2][4][5]int32{
	{
		{-1, -1, 1, 0, 0},
		{-1, -1, 1, 0, 0},
		{-1, -1, 1, 0, 0},
		{-1, -1, 1, -1, 1},
	},
	{
		{-1, 1, 1, 0, 0},
		{-1, -1, 1, 0, 0},
		{-1, -1, 1, 0, 0},
		{1, -1, 1, -1, 1},
	},
}

// s3TermNum is the number of polynomial terms for one attenuation
// (curve_fitting_get_second_step_coeff).
func s3TermNum(atten uint32) int {
	if atten == 3 {
		return 5
	}
	return 3
}

// s3ReadingError is get_reading_error: the polynomial error term the
// scheme subtracts from the first-step voltage.
func s3ReadingError(v1 uint64, unit, atten uint32) int32 {
	if v1 == 0 || unit > 1 || atten > 3 {
		return 0
	}
	termNum := s3TermNum(atten)
	var variable [5]uint64
	variable[0] = 1
	var err int32
	for i := 0; i < termNum; i++ {
		if i > 0 {
			variable[i] = variable[i-1] * v1
		}
		c := s3ErrorCoef[unit][atten][i]
		if c[1] == 0 {
			continue
		}
		term := variable[i] * c[0] / c[1]
		err += int32(term) * s3ErrorSign[unit][atten][i]
	}
	return err
}

// s3RawToMillivolts is cali_raw_to_voltage: the first-step linear map from
// the raw code through the eFuse reference point, then the second-step
// error polynomial subtracted. ok is false when the calibration eFuse
// block is not burnt at version 1 - the condition the IDF scheme reports
// as ESP_ERR_NOT_SUPPORTED.
func s3RawToMillivolts(version int32, unit, atten uint32, raw int32, read s3EfuseRead) (int32, bool) {
	if version != 1 || unit > 1 || atten > 3 {
		return 0, false
	}
	digi, ok := s3CalVoltage(unit, atten, read)
	if !ok || digi == 0 {
		return 0, false
	}
	coeffA := uint32(s3CoeffAScale * s3CalVolMv / digi)
	v1 := uint64(raw) * uint64(coeffA) / s3CoeffAScale
	err := s3ReadingError(v1, unit, atten)
	return int32(v1) - err, true
}
