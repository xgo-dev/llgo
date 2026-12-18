//go:build esp32s31

// Host checks for the S31 temperature register table and the conversion
// arithmetic (the file carries only the chip tag, so a hosted
// `go test -tags esp32s31` compiles it). The conversion is the hal's
// pure-integer formula, so every expected value here is hand-derived from
// the cited IDF sources and pins the scheduler-free math the baremetal
// backend programs.
package temp

import "testing"

// TestTempRegisterBase pins the windows and offsets the backend touches.
func TestTempRegisterBase(t *testing.T) {
	if tsensBase != 0x20818000 {
		t.Fatalf("tsensBase = %#x, want 0x20818000 (reg_base.h:111)", tsensBase)
	}
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"CTRL", tsensRegCtrl, 0x00},
		{"INT_ST", tsensRegIntSt, 0x0C},
		{"INT_ENA", tsensRegIntEna, 0x10},
		{"INT_CLR", tsensRegIntClr, 0x14},
		{"WAKEUP", tsensRegWakeup, 0x24},
		{"SAMPLE_RATE", tsensRegSampleRt, 0x28},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s offset = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if lpClkrstTsensOff != 0x30 || lpTsensClkEn != 1<<30 || lpTsensRstEn != 1<<31 {
		t.Fatal("LP TSENS clock gate drifted (lp_peri_clkrst_struct.h:242-249)")
	}
	if efuseRdSysPart1D4 != 0x78 || efuseTempCalMsk != 0x3FF || efuseTempCalSign != 1<<9 {
		t.Fatal("eFuse calibration word drifted (efuse_reg.h:1474)")
	}
	// The REGI2C PERIF slave: block 0x69 with CONF bit BIT(9), the range
	// DAC at register 0x6 bits [3:0].
	if regi2cPerifBlock != 0x69 || regi2cPerifConfB != 1<<9 {
		t.Fatal("PERIF slave identity drifted (regi2c_impl.c:22,65-66)")
	}
	if tsensDacAddr != 0x6 || tsensDacMsb != 3 || tsensDacLsb != 0 {
		t.Fatal("TSENS_DAC field drifted (regi2c_saradc.h:115-117)")
	}
	if anaMstBase != 0x2010F800 || regi2cBusyB != 1<<25 || regi2cWrCtlB != 1<<24 ||
		regi2cDataShift != 16 || regi2cAddrShift != 8 {
		t.Fatal("analog-I2C master constants drifted (i2c_ana_mst_reg.h)")
	}
	if modemLpconBase != 0x2010F000 || lpconClkConfOff != 0x18 || lpconI2cMstEn != 1<<2 {
		t.Fatal("MODEM_LPCON bridge clock gate drifted (modem_lpcon_reg.h:140-151)")
	}
	if pmuBase != 0x20704000 || pmuAnaPwrCtrl != 0x208 || pmuXpdPerifI2C != 1<<30 || pmuRstbPerifI2C != 1<<31 {
		t.Fatal("PMU PERIF_I2C power bits drifted (pmu_reg.h:4218-4232)")
	}
}

// TestTempFieldBits pins the field masks the backend drives.
func TestTempFieldBits(t *testing.T) {
	if tsensOutMsk != 0xFF || tsensSampleEn != 1<<9 || tsensPowerUp != 1<<22 {
		t.Fatal("TSENS ctrl fields drifted (tsens_struct.h:19-52)")
	}
	if tsensWakeupEn != 1<<30 || tsensThHighMsk != 0xFF<<14 {
		t.Fatal("wakeup fields drifted (tsens_struct.h wakeup_ctrl)")
	}
	if tsensAdcFactor != 4386 || tsensDacFactor != 278800 ||
		tsensOffsetFactor != 205200 || tsensDenominator != 10000 {
		t.Fatal("conversion factors drifted (temperature_sensor_ll.h:40-45)")
	}
	if tsensMeasureMin != -40 || tsensMeasureMax != 125 {
		t.Fatal("measure range drifted")
	}
	if tsensNotUsed != 999999 {
		t.Fatal("INT_NOT_USED marker drifted (temperature_sensor_hal.c:19)")
	}
}

// TestTempAttrTable pins the range table row for row
// (temperature_sensor_periph.c:9-16).
func TestTempAttrTable(t *testing.T) {
	want := [5]tsensAttr{
		{-2, 5, 50, 125, 3},
		{-1, 7, 20, 100, 2},
		{0, 15, -10, 80, 1},
		{1, 11, -30, 50, 2},
		{2, 10, -40, 20, 3},
	}
	for i, a := range tsensAttributes {
		if a != want[i] {
			t.Fatalf("attr[%d] = %+v, want %+v", i, a, want[i])
		}
	}
	// The install order: stable sort by error - the default row (idx 2,
	// error 1) first, then the error-2 rows in header order, then the
	// error-3 rows.
	order := sortRangeOrder()
	wantOrder := [5]int{2, 1, 3, 0, 4}
	for i, v := range order {
		if v != wantOrder[i] {
			t.Fatalf("sortRangeOrder[%d] = %d, want %d", i, v, wantOrder[i])
		}
	}
}

// TestTempHalDegree pins the hal conversion with C truncation semantics
// (temperature_sensor_hal.c:41-45, OFFSET_SCALE 1 on this chip). The
// emulator's zero-state answer pins here too: out = 120 on the middle row
// converts to exactly 32 degrees, the constant the IDF-path emu runs
// print.
func TestTempHalDegree(t *testing.T) {
	// Middle row, offset 0: degree = (4386*out - 205200) / 10000.
	if got := halDegree(0, 120); got != 32 {
		t.Fatalf("halDegree(0,120) = %d, want 32", got)
	}
	if got := halDegree(0, 0); got != -20 {
		t.Fatalf("halDegree(0,0) = %d, want -20 ((0-205200)/10000, truncated toward zero)", got)
	}
	// Row 0, offset -2: the DAC term adds (+557600)/1.
	if got := halDegree(-2, 150); got != 101 {
		t.Fatalf("halDegree(-2,150) = %d, want 101 ((657900+557600-205200)/10000)", got)
	}
	// Negative truncation: (4386*10 - 205200)/10000 = (-161400)/10000 ->
	// C and Go both truncate toward zero.
	if got := halDegree(0, 10); got != -16 {
		t.Fatalf("halDegree(0,10) = %d, want -16 (truncation toward zero)", got)
	}
}

// TestTempChooseRange pins the branch chain
// (temperature_sensor_hal.c:62-74).
func TestTempChooseRange(t *testing.T) {
	for _, tc := range []struct {
		degree int32
		want   int
	}{
		{130, 0}, // >= attr[1].range_max (100)
		{90, 1},  // >= 80 and < 100
		{32, 2},  // the default middle
		{-20, 3}, // <= -10 and > -30
		{-35, 4}, // <= -30
	} {
		if got := chooseRange(tc.degree); got != tc.want {
			t.Fatalf("chooseRange(%d) = %d, want %d", tc.degree, got, tc.want)
		}
	}
}

// TestTempDeltaT pins the eFuse trim decode (10-bit signed-magnitude).
func TestTempDeltaT(t *testing.T) {
	if got := parseDeltaT(0); got != 0 {
		t.Fatalf("parseDeltaT(0) = %d", got)
	}
	if got := parseDeltaT(123); got != 123 {
		t.Fatalf("parseDeltaT(123) = %d", got)
	}
	if got := parseDeltaT(1<<9 | 123); got != -123 {
		t.Fatalf("parseDeltaT(neg 123) = %d, want -123", got)
	}
	if got := parseDeltaT(1 << 9); got != 0 {
		t.Fatalf("parseDeltaT(sign only) = %d, want 0", got)
	}
	// Milli conversion shape: celsius 32 with trim -5 (tenths) reads as
	// 32500 milli-degrees (32 - (-0.5)).
	degree := int32(32)
	c10 := degree*10 - int32(-5)
	if c10*100 != 32500 {
		t.Fatalf("milli shape = %d, want 32500", c10*100)
	}
}
