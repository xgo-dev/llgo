//go:build !esp32s3 && !esp32c3

package adc

// The S31 calibration math, ported from the IDF's line-fitting scheme for
// this chip (esp_adc/esp32s31/adc_cali_line_fitting.c) and its software
// weight layer (esp_hal_ana_conv/adc_hal_sw_weight.c). The S31 side of the
// build (!esp32s3); the host test suite pins every step against the C
// formulas.
//
// The conversion chain for one raw sample:
//
//	raw (17-bit comparator vector)
//	  -> adc_hal_sw_weight_apply: fold the vector's set bits through the
//	     per-bit weights (fixed-point x10000)
//	  -> N-side clamp/mirror around the -2 V zero code
//	  -> apply_efuse_calibration: recover V = (x - b) / k through the
//	     scheme's fixed-point slope (4000 mV over the 4393 code ceiling,
//	     offset -2000 mV)
//
// The weights come from the calibration eFuse when the block is burnt
// (blk_version_major == 0 && minor >= 3, adc_ll_has_efuse_weight_calibration,
// esp_hal_ana_conv/esp32s31/include/hal/adc_ll.h:842) and from the ideal
// table otherwise - with one documented gap: the IDF's in-chip histogram
// refinement (adc_hal_sw_weight_calibrate's 2048-sample flow) is not
// replicated, so an unburnt chip runs the ideal weights where the driver
// would have refined them (see adc_baremetal.go and pkg/esp/README.md).

// ADC_HAL_SW_WEIGHT_SCALE and the ideal weight table, indexed MSB first
// (esp_hal_ana_conv/include/hal/adc_periph.h:31-50 and
// esp_hal_ana_conv/esp32s31/adc_periph.c:38-45).
const adcSwWeightScale = 10000

var adcIdealWeights = [17]int32{
	20480000, 10240000, 5120000, 2560000, 2560000, 1280000, 640000,
	320000, 320000, 160000, 80000, 80000, 40000, 20000,
	20000, 0, 10000,
}

// The eFuse weight bit offsets, indexed [unit][bit_from_msb], and their
// widths (adc_ll_get_efuse_weight, adc_ll.h:864-874; the bits live in
// RD_SYS_PART1).
var adcEfuseWeightBits = [2][7]uint32{
	{145, 155, 164, 172, 180, 188, 194},
	{199, 209, 218, 226, 234, 242, 248},
}
var adcEfuseWeightLen = [7]uint32{10, 9, 8, 8, 8, 6, 5}

// The line-fitting k/b bit offsets, indexed [unit][n_side]
// (adc_ll_get_efuse_line_fitting_k / _b, adc_ll.h:842-862; the bits live
// in RD_SYS_PART2; k is 11 bits, b 10 bits).
var adcEfuseLineFittingKBits = [2][2]uint32{
	{21, 42},
	{84, 105},
}
var adcEfuseLineFittingBBits = [2][2]uint32{
	{32, 53},
	{95, 116},
}

// The scheme's fixed-point slope: 4000 mV over the 4393 code ceiling,
// offset -2000 mV (adc_cali_line_fitting.c:24-26).
const (
	adcCodeSlopeNum   = 4000
	adcCodeSlopeDen   = 4393
	adcCodeOffsetMV   = -2000
	adcEfuseCaliScale = 10000 // ADC_HAL_EFUSE_CALI_SCALE (adc_efuse_hal.h:25)
	adcKBias          = 8500  // ADC_K_BIAS (esp32s31/adc_efuse_hal.c:15)
)

// adcHasEfuseWeights reports whether the burnt block carries the per-bit
// weights: major 0, minor >= 3 (adc_ll.h:842).
func adcHasEfuseWeights(major, minor uint32) bool {
	return major == 0 && minor >= 3
}

// adcEfuseCaliVersion reports the value CaliEfuseVersion exposes and the
// line-fitting scheme keys on: ADC_HAL_EFUSE_CALIB_VER (1) when the block
// is burnt at minor >= 2, 0 for the nominal regime
// (adc_hal_efuse_get_version, esp32s31/adc_efuse_hal.c:25-33).
func adcEfuseCaliVersion(major, minor uint32) int32 {
	if major == 0 && minor >= 2 {
		return 1
	}
	return 0
}

// adcEfuseWeights loads the 17 fold weights for one unit: the ideal base
// plus the burnt correction * 1000 (adc_hal_sw_weight_calibrate,
// adc_hal_sw_weight.c:116-127). `read` is the raw eFuse word-reader, so
// the host test can drive the extraction; the caller has already checked
// adcHasEfuseWeights (the ideal table alone is what an unburnt chip gets).
func adcEfuseWeights(unit uint32, read func(uintptr, uint32, uint32) uint32, part1 uintptr) [17]int32 {
	var w [17]int32
	copy(w[:], adcIdealWeights[:])
	for i := 0; i < 7; i++ {
		raw := read(part1, adcEfuseWeightBits[unit][i], adcEfuseWeightLen[i])
		w[i] = adcIdealWeights[i] + int32(raw)*1000
	}
	return w
}

// adcFoldWeights folds one 17-bit vector through the weights, MSB first,
// rounded to whole codes (adc_hal_sw_weight_fold, adc_hal_sw_weight.c:21-33).
func adcFoldWeights(weights *[17]int32, raw uint32) uint32 {
	var code int64
	for i := 0; i < 17; i++ {
		if (raw>>(16-i))&1 != 0 {
			code += int64(weights[i])
		}
	}
	if code <= 0 {
		return 0
	}
	return uint32((code + adcSwWeightScale/2) / adcSwWeightScale)
}

// adcZeroCode is the N-side zero-code: the code the +2 V..-2 V slope puts
// at 0 mV (adc_cali_line_fitting.c convert_to_voltage's zero_code_scaled).
func adcZeroCode() uint32 {
	scaled := int64(-adcCodeOffsetMV)*adcCodeSlopeDen + adcCodeSlopeNum - 1
	return uint32(scaled / adcCodeSlopeNum)
}

// adcDecodeSignMagnitude is the eFuse b field's encoding: top bit sign,
// the rest magnitude (esp32s31/adc_efuse_hal.c:17-22).
func adcDecodeSignMagnitude(value uint32, dataBits uint32) int32 {
	magnitude := value & ((1 << dataBits) - 1)
	if value&(1<<dataBits) != 0 {
		return -int32(magnitude)
	}
	return int32(magnitude)
}

// adcLineFittingParams derives one side's (k_scaled, b_scaled): burnt
// values when the version says so, the nominal k = SCALE / b = 0 otherwise
// (adc_hal_efuse_get_line_fitting_params, esp32s31/adc_efuse_hal.c:35-57).
func adcLineFittingParams(version int32, unit, side uint32, read func(uintptr, uint32, uint32) uint32, part2 uintptr) (int32, int32) {
	if version == 0 {
		return adcEfuseCaliScale, 0
	}
	k := int32(read(part2, adcEfuseLineFittingKBits[unit][side], 11)) + adcKBias
	b := adcDecodeSignMagnitude(read(part2, adcEfuseLineFittingBBits[unit][side], 10), 9)
	return k, b
}

// adcApplyEfuseCalibration recovers the millivolts from a folded code
// (adc_cali_line_fitting.c apply_efuse_calibration, lines 29-40): the
// forward model is x = k*V + b, recovered as V = (x - b) / k with the
// rounding applied to the full-precision numerator before the divide.
func adcApplyEfuseCalibration(code uint32, kScaled, bScaled int32) int32 {
	voltageTimesDen := int64(code)*adcCodeSlopeNum + int64(adcCodeOffsetMV)*adcCodeSlopeDen
	num := voltageTimesDen*adcEfuseCaliScale - int64(bScaled)*adcCodeSlopeDen
	den := int64(kScaled) * adcCodeSlopeDen
	if num >= 0 {
		num += den / 2
	} else {
		num -= den / 2
	}
	return int32(num / den)
}

// adcRawToMillivolts is the whole chain for one sample: fold, the N-side
// clamp/mirror (even channels are the N side - adc_cali_line_fitting.c
// cali_chan_raw_to_voltage), then the slope recovery.
func adcRawToMillivolts(weights *[17]int32, channel uint32, raw uint32, kScaled, bScaled int32) int32 {
	code := adcFoldWeights(weights, raw)
	if channel&1 == 0 { // even channel: the N side
		zero := adcZeroCode()
		if code >= zero {
			code = zero
		} else {
			code = 2*zero - code
		}
	}
	return adcApplyEfuseCalibration(code, kScaled, bScaled)
}
