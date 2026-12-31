//go:build esp32c3

package adc

import "testing"

// The reference values below are computed from the IDF C formulas the port
// transcribes: esp_efuse_rtc_calib_get_init_code / _get_cal_voltage
// (efuse/esp32c3/esp_efuse_rtc_calib.c) and the curve-fitting scheme's
// calc_first_step_coefficients / get_reading_error
// (esp_adc/adc_cali_curve_fitting.c) with the C3 coefficient table
// (esp_adc/esp32c3/curve_fitting_coefficients.c).

// fakeC3Efuse builds a field reader over fixed values: the block version
// major, the four init codes and the four calibration voltages.
func fakeC3Efuse(major uint32, initCodes, calVols [4]uint32) c3EfuseRead {
	return func(blk uintptr, bit, width uint32) uint32 {
		if blk != efuseBlk2Base {
			return 0
		}
		if bit == c3BlkVerMajorBit && width == c3BlkVerMajorWidth {
			return major
		}
		for a := uint32(0); a < 4; a++ {
			if bit == c3InitCodeBits[a] && width == c3FieldWidth {
				return initCodes[a]
			}
			if bit == c3CalVolBits[a] && width == c3FieldWidth {
				return calVols[a]
			}
		}
		return 0
	}
}

func TestC3CaliVersion(t *testing.T) {
	read := fakeC3Efuse(1, [4]uint32{}, [4]uint32{})
	if v := c3CaliVersion(read); v != 1 {
		t.Fatalf("c3CaliVersion(major=1) = %d, want 1", v)
	}
	for _, major := range []uint32{0, 2, 3} {
		read := fakeC3Efuse(major, [4]uint32{}, [4]uint32{})
		if v := c3CaliVersion(read); v != 0 {
			t.Fatalf("c3CaliVersion(major=%d) = %d, want 0", major, v)
		}
	}
}

func TestC3InitCode(t *testing.T) {
	read := fakeC3Efuse(1, [4]uint32{5, 3, 2, 1}, [4]uint32{})
	for _, tc := range []struct {
		unit, atten uint32
		want        uint32
	}{
		{0, 0, 1005}, {0, 1, 1003}, {0, 2, 1002}, {0, 3, 1001},
		// ADC2 shares ADC1's init code on the C3.
		{1, 0, 1005}, {1, 3, 1001},
	} {
		if got := c3InitCode(1, tc.unit, tc.atten, read); got != tc.want {
			t.Errorf("c3InitCode(unit=%d atten=%d) = %d, want %d", tc.unit, tc.atten, got, tc.want)
		}
	}
	if got := c3InitCode(0, 0, 0, read); got != 0 {
		t.Errorf("c3InitCode(version=0) = %d, want 0", got)
	}
	if got := c3InitCode(1, 0, 4, read); got != 0 {
		t.Errorf("c3InitCode(atten=4) = %d, want 0", got)
	}
}

func TestC3CalVoltage(t *testing.T) {
	read := fakeC3Efuse(1, [4]uint32{}, [4]uint32{5, 3, 2, 0x200 | 7})
	for _, tc := range []struct {
		atten, wantDigi, wantMV uint32
	}{
		{0, 2005, 400},
		{1, 2003, 550},
		{2, 2002, 750},
		{3, 2000 - 7, 1370},
	} {
		digi, mv, ok := c3CalVoltage(0, tc.atten, read)
		if !ok || digi != tc.wantDigi || mv != tc.wantMV {
			t.Errorf("c3CalVoltage(atten=%d) = (%d, %d, %v), want (%d, %d, true)",
				tc.atten, digi, mv, ok, tc.wantDigi, tc.wantMV)
		}
		// ADC2 uses the same reference data.
		if digi2, mv2, ok2 := c3CalVoltage(1, tc.atten, read); !ok2 || digi2 != tc.wantDigi || mv2 != tc.wantMV {
			t.Errorf("c3CalVoltage(unit=1 atten=%d) = (%d, %d, %v)", tc.atten, digi2, mv2, ok2)
		}
	}
	if _, _, ok := c3CalVoltage(0, 4, read); ok {
		t.Error("c3CalVoltage(atten=4) ok, want false")
	}
}

func TestC3TermNum(t *testing.T) {
	for _, tc := range []struct {
		atten uint32
		want  int
	}{{0, 3}, {1, 3}, {2, 3}, {3, 5}} {
		if got := c3TermNum(tc.atten); got != tc.want {
			t.Errorf("c3TermNum(%d) = %d, want %d", tc.atten, got, tc.want)
		}
	}
}

func TestC3ReadingError(t *testing.T) {
	for _, tc := range []struct {
		v1    uint64
		atten uint32
		want  int32
	}{
		{264, 0, 0},
		{3863, 3, 341},
		{26, 0, 0},
		{1021, 2, 5},
		{1931, 3, 16},
	} {
		if got := c3ReadingError(tc.v1, tc.atten); got != tc.want {
			t.Errorf("c3ReadingError(v1=%d atten=%d) = %d, want %d", tc.v1, tc.atten, got, tc.want)
		}
	}
	if got := c3ReadingError(0, 0); got != 0 {
		t.Errorf("c3ReadingError(0) = %d, want 0", got)
	}
	if got := c3ReadingError(100, 4); got != 0 {
		t.Errorf("c3ReadingError(atten=4) = %d, want 0", got)
	}
}

func TestC3RawToMillivolts(t *testing.T) {
	zero := fakeC3Efuse(1, [4]uint32{}, [4]uint32{})
	for _, tc := range []struct {
		unit, atten uint32
		raw         int32
		want        int32
	}{
		{0, 0, 0, 0}, {0, 0, 1000, 199}, {0, 0, 2047, 408}, {0, 0, 4095, 811},
		{0, 1, 1000, 274}, {0, 1, 2047, 560}, {0, 1, 4095, 1115},
		{0, 2, 1000, 377}, {0, 2, 2047, 767}, {0, 2, 4095, 1515},
		{0, 3, 1000, 689}, {0, 3, 2047, 1398}, {0, 3, 4095, 2727},
		// ADC2 shares the ADC1 reference point and coefficients.
		{1, 0, 1000, 199}, {1, 3, 4095, 2727},
	} {
		got, ok := c3RawToMillivolts(1, tc.unit, tc.atten, tc.raw, zero)
		if !ok || got != tc.want {
			t.Errorf("c3RawToMillivolts(unit=%d atten=%d raw=%d) = %d, %v; want %d",
				tc.unit, tc.atten, tc.raw, got, ok, tc.want)
		}
	}
	// A non-zero calibration voltage shifts the reference point.
	pos := fakeC3Efuse(1, [4]uint32{}, [4]uint32{5, 5, 5, 5})
	for _, tc := range []struct {
		atten uint32
		raw   int32
		want  int32
	}{
		{0, 1000, 199}, {0, 4095, 809},
		{1, 1000, 274}, {1, 4095, 1112},
		{2, 1000, 376}, {2, 4095, 1511},
		{3, 1000, 688}, {3, 4095, 2720},
	} {
		if got, ok := c3RawToMillivolts(1, 0, tc.atten, tc.raw, pos); !ok || got != tc.want {
			t.Errorf("c3RawToMillivolts(cal=5 atten=%d raw=%d) = %d, %v; want %d",
				tc.atten, tc.raw, got, ok, tc.want)
		}
	}
	// Negative calibration voltage (sign bit 9 set).
	neg := fakeC3Efuse(1, [4]uint32{}, [4]uint32{0x200 | 5, 0x200 | 5, 0x200 | 5, 0x200 | 5})
	for _, tc := range []struct {
		atten uint32
		raw   int32
		want  int32
	}{
		{0, 1000, 200}, {0, 4095, 814},
		{1, 1000, 275}, {1, 4095, 1117},
		{2, 1000, 377}, {2, 4095, 1519},
		{3, 1000, 691}, {3, 4095, 2734},
	} {
		if got, ok := c3RawToMillivolts(1, 0, tc.atten, tc.raw, neg); !ok || got != tc.want {
			t.Errorf("c3RawToMillivolts(cal=-5 atten=%d raw=%d) = %d, %v; want %d",
				tc.atten, tc.raw, got, ok, tc.want)
		}
	}
	// An unburnt calibration block has no scheme.
	if _, ok := c3RawToMillivolts(0, 0, 0, 100, zero); ok {
		t.Error("c3RawToMillivolts(version=0) ok, want false")
	}
	if _, ok := c3RawToMillivolts(1, 0, 4, 100, zero); ok {
		t.Error("c3RawToMillivolts(atten=4) ok, want false")
	}
}
