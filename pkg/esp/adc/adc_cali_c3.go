//go:build esp32c3

package adc

// The C3's curve-fitting calibration math, ported from the IDF's
// esp_adc/adc_cali_curve_fitting.c, esp_adc/esp32c3/curve_fitting_coefficients.c
// and efuse/esp32c3/esp_efuse_rtc_calib.c. No hardware access: every
// function takes an eFuse field reader, so the host test suite pins the
// math against the C formulas.
//
// The conversion chain for one raw sample:
//
//	raw (12-bit code)
//	  -> first step: V1 = raw * (65536 * voltage / digi) / 65536, where
//	     (digi, voltage) is the per-attenuation reference point the
//	     calibration eFuse recorded (voltage 400/550/750/1370 mV for atten
//	     0..3; digi = 2000 + a signed-magnitude 9-bit code)
//	  -> second step: error = sum_i (variable[i] * coef[i][0] / coef[i][1])
//	     * sign[i], variable[i] = V1^i (3 terms for atten 0..2, 5 for
//	     atten 3); the C3 shares one coefficient table between ADC1 and ADC2
//	  -> voltage = V1 - error
//
// The scheme exists only when the calibration eFuse block is burnt at
// version 1 (BLK_VERSION_MAJOR == 1); an unburnt block has no reference
// point, and the IDF's scheme creation reports ESP_ERR_NOT_SUPPORTED.

// c3EfuseRead reads one bit field from the eFuse BLK2 window: blk is
// efuseBlk2Base, bit the field's bit offset inside the block, width its
// size in bits.
type c3EfuseRead func(blk uintptr, bit, width uint32) uint32

const (
	// BLK2 carries the block version (bit 128, 2 bits) and the ADC1 init
	// codes / calibration voltages (esp32c3/esp_efuse_table.csv:179-189).
	c3BlkVerMajorBit   = 128
	c3BlkVerMajorWidth = 2

	// The init code and calibration voltage fields are 10 bits each
	// (esp32c3/esp_efuse_table.csv:182-189).
	c3FieldWidth = 10

	// The expected calibration voltages per attenuation (esp_efuse_rtc_calib.c
	// get_cal_voltage: 400, 550, 750, 1370 mV).
	c3CalVolMv0 = 400
	c3CalVolMv1 = 550
	c3CalVolMv2 = 750
	c3CalVolMv3 = 1370

	// coeff_a is a float scaled to an integer (adc_cali_curve_fitting.c:26).
	c3CoeffAScale = 65536
)

// The eFuse bit offsets of the four ADC1 init codes and calibration
// voltages (esp32c3/esp_efuse_table.csv:182-189). The C3 has no ADC2
// calibration fields: ADC2 uses ADC1's.
var (
	c3InitCodeBits = [4]uint32{148, 158, 168, 178}
	c3CalVolBits   = [4]uint32{188, 198, 208, 218}
	c3CalVolExpMv  = [4]uint32{c3CalVolMv0, c3CalVolMv1, c3CalVolMv2, c3CalVolMv3}
)

// c3CaliVersion is esp_efuse_rtc_calib_get_ver: 1 when BLK_VERSION_MAJOR
// is 1 (the ADC calibration V1 block), 0 otherwise.
func c3CaliVersion(read c3EfuseRead) int32 {
	if read(efuseBlk2Base, c3BlkVerMajorBit, c3BlkVerMajorWidth) == 1 {
		return 1
	}
	return 0
}

// c3InitCode is esp_efuse_rtc_calib_get_init_code (version 1): the 10-bit
// eFuse field plus the 1000 offset the chip's calibration version adds.
// Version 0 (unburnt block) yields 0. The unit is ignored: ADC2 shares
// ADC1's init code on this chip.
func c3InitCode(version int32, unit, atten uint32, read c3EfuseRead) uint32 {
	_, _ = unit, atten
	if version != 1 || atten > 3 {
		return 0
	}
	return read(efuseBlk2Base, c3InitCodeBits[atten], c3FieldWidth) + 1000
}

// c3CalVoltage is esp_efuse_rtc_calib_get_cal_voltage: the reference point
// (digi code, expected millivolts) for one attenuation. The 10-bit eFuse
// field is signed-magnitude around 2000 (bit 9 is the sign).
func c3CalVoltage(unit, atten uint32, read c3EfuseRead) (digi, mv uint32, ok bool) {
	_, _ = unit, atten
	if atten > 3 {
		return 0, 0, false
	}
	cal := read(efuseBlk2Base, c3CalVolBits[atten], c3FieldWidth)
	if cal&(1<<9) != 0 {
		digi = 2000 - (cal &^ (1 << 9))
	} else {
		digi = 2000 + cal
	}
	return digi, c3CalVolExpMv[atten], true
}

// The second-step error-polynomial coefficients
// (esp_adc/esp32c3/curve_fitting_coefficients.c): each item is {K,
// multiple} and the real coefficient is K / multiple; sign is the term's
// sign. atten 0..2 use the first 3 terms, atten 3 all 5. ADC1 and ADC2
// share the table.
var c3ErrorCoef = [4][5][2]uint64{
	{{225966470500043, 1e15}, {7265418501948, 1e16}, {109410402681, 1e16}, {0, 0}, {0, 0}},
	{{4229623392600516, 1e16}, {731527490903, 1e16}, {88166562521, 1e16}, {0, 0}, {0, 0}},
	{{1017859239236435, 1e15}, {97159265299153, 1e16}, {149794028038, 1e16}, {0, 0}, {0, 0}},
	{{14912262772850453, 1e16}, {228549975564099, 1e16}, {356391935717, 1e16}, {179964582, 1e16}, {42046, 1e16}},
}

var c3ErrorSign = [4][5]int32{
	{-1, -1, 1, 0, 0},
	{1, -1, 1, 0, 0},
	{-1, -1, 1, 0, 0},
	{-1, -1, 1, -1, 1},
}

// c3TermNum is the number of polynomial terms for one attenuation
// (curve_fitting_get_second_step_coeff: 5 for atten3, 3 otherwise).
func c3TermNum(atten uint32) int {
	if atten == 3 {
		return 5
	}
	return 3
}

// c3ReadingError is get_reading_error: the polynomial error term the
// scheme subtracts from the first-step voltage.
func c3ReadingError(v1 uint64, atten uint32) int32 {
	if v1 == 0 || atten > 3 {
		return 0
	}
	termNum := c3TermNum(atten)
	var variable [5]uint64
	variable[0] = 1
	var err int32
	for i := 0; i < termNum; i++ {
		if i > 0 {
			variable[i] = variable[i-1] * v1
		}
		c := c3ErrorCoef[atten][i]
		if c[1] == 0 {
			continue
		}
		term := variable[i] * c[0] / c[1]
		err += int32(term) * c3ErrorSign[atten][i]
	}
	return err
}

// c3RawToMillivolts is cali_raw_to_voltage: the first-step linear map from
// the raw code through the eFuse reference point, then the second-step
// error polynomial subtracted. ok is false when the calibration eFuse
// block is not burnt at version 1 - the condition the IDF scheme reports
// as ESP_ERR_NOT_SUPPORTED.
func c3RawToMillivolts(version int32, unit, atten uint32, raw int32, read c3EfuseRead) (int32, bool) {
	if version != 1 || atten > 3 {
		return 0, false
	}
	digi, mv, ok := c3CalVoltage(unit, atten, read)
	if !ok || digi == 0 {
		return 0, false
	}
	coeffA := c3CoeffAScale * mv / digi
	v1 := uint64(raw) * uint64(coeffA) / c3CoeffAScale
	err := c3ReadingError(v1, atten)
	return int32(v1) - err, true
}
