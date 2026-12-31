//go:build !esp32s3 && !esp32c3

package adc

import "testing"

// Reference values computed from the IDF C formulas the port transcribes:
// adc_hal_sw_weight_fold (adc_hal_sw_weight.c:21-33), convert_to_voltage
// (esp_adc/esp32s31/adc_cali_line_fitting.c:46-64) and
// apply_efuse_calibration (same file, lines 29-40).

// TestFoldWeights pins the software-weight fold at the x10000 scale: the
// full vector folds to the 4393 code ceiling, bit16 alone to 2048, and the
// zero vector clamps to 0.
func TestFoldWeights(t *testing.T) {
	w := adcIdealWeights
	for _, tc := range []struct {
		raw  uint32
		code uint32
	}{
		{0x1FFFF, 4393},
		{0x15555, 2927},
		{0x000AA, 26},
		{0x10000, 2048},
		{0x00003, 1}, // bit0's weight is 1 code
		{0, 0},
	} {
		if got := adcFoldWeights(&w, tc.raw); got != tc.code {
			t.Fatalf("fold(%#x) = %d, want %d", tc.raw, got, tc.code)
		}
	}
}

// TestZeroCode pins the N-side zero point: ceil(2000*4393/4000) = 2197,
// and the N-side mirror around it (even channels).
func TestZeroCode(t *testing.T) {
	if got := adcZeroCode(); got != 2197 {
		t.Fatalf("zero code = %d, want 2197", got)
	}
	w := adcIdealWeights
	// raw 3 folds to 1; the N side mirrors it to 2*2197-1 = 4393 (the
	// +2 V ceiling), and a code above the zero clamps to it.
	if got := adcRawToMillivolts(&w, 0, 0x00003, 10000, 0); got != 2000 {
		t.Fatalf("N-side mirror = %d mV, want 2000", got)
	}
	if got := adcRawToMillivolts(&w, 0, 0x1FFFF, 10000, 0); got != 0 {
		t.Fatalf("N-side clamp = %d mV, want 0 (the zero code is 0 mV)", got)
	}
}

// TestMillivoltsNominal pins the nominal-slope chain end to end (version
// 0: k = 10000, b = 0): full-scale reads 2000 mV, mid patterns land on
// the slope, and the channel side selects the branch (odd = P side, no
// mirror).
func TestMillivoltsNominal(t *testing.T) {
	w := adcIdealWeights
	for _, tc := range []struct {
		channel uint32
		raw     uint32
		mv      int32
	}{
		{1, 0x1FFFF, 2000},  // P side, full scale
		{1, 0x15555, 665},   // P side, mid pattern
		{1, 0x000AA, -1976}, // P side, near floor (C division truncates)
		{1, 0x10000, -135},  // P side, bit16 only (C truncation)
		{0, 0x1FFFF, 0},     // N side clamps to the zero (= 0 mV)
		{0, 0x00003, 2000},  // N side mirrors to the ceiling
	} {
		if got := adcRawToMillivolts(&w, tc.channel, tc.raw, 10000, 0); got != tc.mv {
			t.Fatalf("ch%d raw %#x = %d mV, want %d", tc.channel, tc.raw, got, tc.mv)
		}
	}
}

// TestMillivoltsBurnt pins a burnt-characteristics conversion: k = 8500 +
// 1234 = 9734, b = -87 (sign-magnitude of 0x257), a mid code converts
// through the recovered slope.
func TestMillivoltsBurnt(t *testing.T) {
	w := adcIdealWeights
	if got := adcRawToMillivolts(&w, 1, 0x10000, 9734, -87); got != -139 {
		t.Fatalf("burnt conversion = %d mV, want -139", got)
	}
	if got := adcRawToMillivolts(&w, 1, 0x1FFFF, 9734, -87); got != 2055 {
		t.Fatalf("burnt full-scale = %d mV, want 2055", got)
	}
}

// TestDecodeSignMagnitude pins the eFuse b encoding: top bit sign.
func TestDecodeSignMagnitude(t *testing.T) {
	if got := adcDecodeSignMagnitude(87, 9); got != 87 {
		t.Fatalf("positive = %d, want 87", got)
	}
	if got := adcDecodeSignMagnitude(87|(1<<9), 9); got != -87 {
		t.Fatalf("negative = %d, want -87", got)
	}
}

// TestEfuseVersions pins the two version gates: line-fitting keys on
// minor >= 2 (major 0), the weights on minor >= 3.
func TestEfuseVersions(t *testing.T) {
	if adcEfuseCaliVersion(0, 2) != 1 || adcEfuseCaliVersion(0, 3) != 1 {
		t.Fatal("minor 2/3 major 0 should report burnt version 1")
	}
	if adcEfuseCaliVersion(0, 1) != 0 || adcEfuseCaliVersion(1, 7) != 0 {
		t.Fatal("unburnt or major-versioned blocks report 0")
	}
	if !adcHasEfuseWeights(0, 3) || adcHasEfuseWeights(0, 2) {
		t.Fatal("the weight gate sits at minor 3")
	}
}
