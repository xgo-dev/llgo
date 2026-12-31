//go:build esp32s3

package adc

import "testing"

// The reference values below are computed from the IDF C formulas the port
// transcribes: esp_efuse_rtc_calib_get_init_code / _get_cal_voltage
// (efuse/esp32s3/esp_efuse_rtc_calib.c) and the curve-fitting scheme's
// calc_first_step_coefficients / get_reading_error
// (esp_adc/adc_cali_curve_fitting.c) with the S3 coefficient tables
// (esp_adc/esp32s3/curve_fitting_coefficients.c).

// fakeS3Efuse builds a field reader over fixed values: the block version
// major, the four per-unit init-code diffs and the eight calibration
// voltage diffs (ADC1 atten0..3 then ADC2 atten0..3).
func fakeS3Efuse(major uint32, initDiffs [2][4]uint32, calDiffs [8]uint32) s3EfuseRead {
	return func(blk uintptr, bit, width uint32) uint32 {
		if blk == efuseBlk2Base && bit == s3BlkVerMajorBit && width == s3BlkVerMajorWidth {
			return major
		}
		for u := uint32(0); u < 2; u++ {
			for a := uint32(0); a < 4; a++ {
				if blk == efuseBlk2Base && bit == s3InitCodeBits[u][a] {
					return initDiffs[u][a]
				}
			}
		}
		for i := uint32(0); i < 8; i++ {
			u, a := i/4, i%4
			blkWant := efuseBlk2Base
			bitWant := s3CalVolBits[u][a]
			if u == 1 && a == 3 {
				blkWant = efuseBlk1Base
				bitWant = s3CalVolAtten3Blk1Bit
			}
			if blk == blkWant && bit == bitWant {
				return calDiffs[i]
			}
		}
		return 0
	}
}

func TestS3CaliVersion(t *testing.T) {
	read := fakeS3Efuse(1, [2][4]uint32{}, [8]uint32{})
	if v := s3CaliVersion(read); v != 1 {
		t.Fatalf("s3CaliVersion(major=1) = %d, want 1", v)
	}
	for _, major := range []uint32{0, 2, 3} {
		read := fakeS3Efuse(major, [2][4]uint32{}, [8]uint32{})
		if v := s3CaliVersion(read); v != 0 {
			t.Fatalf("s3CaliVersion(major=%d) = %d, want 0", major, v)
		}
	}
}

func TestS3InitCode(t *testing.T) {
	initDiffs := [2][4]uint32{{5, 3, 2, 1}, {4, 2, 1, 1}}
	read := fakeS3Efuse(1, initDiffs, [8]uint32{})
	for _, tc := range []struct {
		unit, atten uint32
		want        uint32
	}{
		// ADC1: 1850+5, +3+90, +2, +1+70
		{0, 0, 1855},
		{0, 1, 1948},
		{0, 2, 1950},
		{0, 3, 2021},
		// ADC2: 2020+4, +2, +1, +1
		{1, 0, 2024},
		{1, 1, 2026},
		{1, 2, 2027},
		{1, 3, 2028},
	} {
		if got := s3InitCode(1, tc.unit, tc.atten, read); got != tc.want {
			t.Errorf("s3InitCode(unit=%d atten=%d) = %d, want %d", tc.unit, tc.atten, got, tc.want)
		}
	}
	// Version 0 (unburnt block) and out-of-range inputs yield 0.
	if got := s3InitCode(0, 0, 0, read); got != 0 {
		t.Errorf("s3InitCode(version=0) = %d, want 0", got)
	}
	for _, tc := range []struct{ unit, atten uint32 }{{2, 0}, {0, 4}, {1, 5}} {
		if got := s3InitCode(1, tc.unit, tc.atten, read); got != 0 {
			t.Errorf("s3InitCode(%d, %d) = %d, want 0", tc.unit, tc.atten, got)
		}
	}
}

func TestS3CalVoltage(t *testing.T) {
	read := fakeS3Efuse(1, [2][4]uint32{}, [8]uint32{5, 3, 2, 1, 4, 2, 1, 1})
	for _, tc := range []struct {
		unit, atten uint32
		want        uint32
	}{
		{0, 0, 3211},
		{0, 1, 2406},
		{0, 2, 1703},
		{0, 3, 901},
		{1, 0, 3247},
		{1, 1, 2414},
		{1, 2, 1722},
		{1, 3, 915},
	} {
		got, ok := s3CalVoltage(tc.unit, tc.atten, read)
		if !ok || got != tc.want {
			t.Errorf("s3CalVoltage(%d, %d) = %d, %v; want %d", tc.unit, tc.atten, got, ok, tc.want)
		}
	}
	for _, tc := range []struct{ unit, atten uint32 }{{2, 0}, {0, 4}} {
		if _, ok := s3CalVoltage(tc.unit, tc.atten, read); ok {
			t.Errorf("s3CalVoltage(%d, %d) ok, want false", tc.unit, tc.atten)
		}
	}
}

func TestS3TermNum(t *testing.T) {
	if got := s3TermNum(0); got != 3 {
		t.Errorf("s3TermNum(0) = %d, want 3", got)
	}
	if got := s3TermNum(3); got != 5 {
		t.Errorf("s3TermNum(3) = %d, want 5", got)
	}
}

func TestS3ReadingError(t *testing.T) {
	for _, tc := range []struct {
		v1          uint64
		unit, atten uint32
		want        int32
	}{
		{264, 0, 0, -3},
		// The C scheme's uint64_t products wrap at atten3's large v1
		// (variable[i] * coef[i][0] overflows 64 bits), so the reference
		// values follow the same wrapping arithmetic.
		{3863, 0, 3, -1226},
		{3804, 1, 3, -1228},
		{26, 1, 0, -2},
		{1021, 0, 2, 4},
		{1931, 0, 3, 37},
	} {
		if got := s3ReadingError(tc.v1, tc.unit, tc.atten); got != tc.want {
			t.Errorf("s3ReadingError(v1=%d unit=%d atten=%d) = %d, want %d",
				tc.v1, tc.unit, tc.atten, got, tc.want)
		}
	}
	if got := s3ReadingError(0, 0, 0); got != 0 {
		t.Errorf("s3ReadingError(0) = %d, want 0", got)
	}
	for _, tc := range []struct{ unit, atten uint32 }{{2, 0}, {0, 4}} {
		if got := s3ReadingError(100, tc.unit, tc.atten); got != 0 {
			t.Errorf("s3ReadingError(%d, %d) = %d, want 0", tc.unit, tc.atten, got)
		}
	}
}

func TestS3RawToMillivolts(t *testing.T) {
	read := fakeS3Efuse(1, [2][4]uint32{}, [8]uint32{5, 3, 2, 1, 4, 2, 1, 1})
	for _, tc := range []struct {
		unit, atten uint32
		raw         int32
		want        int32
	}{
		{0, 0, 0, 0}, {0, 0, 100, 28}, {0, 0, 1000, 267}, {0, 0, 2047, 543}, {0, 0, 4095, 1079},
		{0, 1, 1000, 355}, {0, 1, 4095, 1434},
		{0, 2, 1000, 503}, {0, 2, 4095, 1989},
		{0, 3, 1000, 937}, {0, 3, 2047, 1894}, {0, 3, 4095, 5089},
		{1, 0, 1000, 263}, {1, 0, 4095, 1069},
		{1, 1, 1000, 355}, {1, 1, 4095, 1428},
		{1, 2, 1000, 496}, {1, 2, 4095, 1956},
		{1, 3, 1000, 922}, {1, 3, 4095, 5032},
	} {
		got, ok := s3RawToMillivolts(1, tc.unit, tc.atten, tc.raw, read)
		if !ok || got != tc.want {
			t.Errorf("s3RawToMillivolts(unit=%d atten=%d raw=%d) = %d, %v; want %d",
				tc.unit, tc.atten, tc.raw, got, ok, tc.want)
		}
	}
	// An unburnt calibration block has no scheme.
	if _, ok := s3RawToMillivolts(0, 0, 0, 100, read); ok {
		t.Error("s3RawToMillivolts(version=0) ok, want false")
	}
	for _, tc := range []struct{ unit, atten uint32 }{{2, 0}, {0, 4}} {
		if _, ok := s3RawToMillivolts(1, tc.unit, tc.atten, 100, read); ok {
			t.Errorf("s3RawToMillivolts(%d, %d) ok, want false", tc.unit, tc.atten)
		}
	}
	// A reference point of 0 is refused (division by zero guard).
	zeroRead := func(blk uintptr, bit, width uint32) uint32 {
		if blk == efuseBlk2Base && bit == s3BlkVerMajorBit {
			return 1
		}
		// craft the ADC1 atten0 accumulation to wrap to 0
		switch bit {
		case s3CalVolBits[0][0]:
			return 1<<32 - 800
		case s3CalVolBits[0][1]:
			return 1<<32 - 700
		case s3CalVolBits[0][2]:
			return 1<<32 - 1700
		case s3CalVolBits[0][3]:
			return 0
		}
		return 0
	}
	if _, ok := s3RawToMillivolts(1, 0, 0, 100, zeroRead); ok {
		t.Error("s3RawToMillivolts(digi=0) ok, want false")
	}
}
