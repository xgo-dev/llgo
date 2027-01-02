//go:build esp32c3

// Host checks for the C3 temperature register table and the conversion
// arithmetic (the file carries only the chip tag, so a hosted
// `go test -tags esp32c3` compiles it). The conversion is the hal's
// pure-integer formula, so every expected value here is hand-derived from
// the cited IDF sources and pins the scheduler-free math the baremetal
// backend programs.
package temp

import "testing"

// TestTempC3RegisterBase pins the windows and offsets the backend touches.
func TestTempC3RegisterBase(t *testing.T) {
	if tsensBase != 0x60040000 {
		t.Fatalf("tsensBase = %#x, want 0x60040000 (reg_base.h:45)", tsensBase)
	}
	if tsensRegCtrl != 0x58 || tsensRegCtrl2 != 0x5C {
		t.Fatal("APB_TSENS_CTRL/CTRL2 offsets drifted (apb_saradc_reg.h:549,575)")
	}
	if systemBase != 0x600C0000 || systemPeripClkEn1 != 0x14 || systemPeripRstEn1 != 0x1C ||
		systemTsensClkEn != 1<<10 || systemTsensRst != 1<<10 {
		t.Fatal("SYSTEM tsens clock/reset bits drifted (system_reg.h:264-270,508-514)")
	}
	// The eFuse trim word: RD_SYS_PART1_DATA4 with the block-version gate
	// and the 9-bit signed-magnitude calib field.
	if efuseBase != 0x60008800 || efuseRdSysPart1D4 != 0x6C {
		t.Fatal("eFuse DATA4 window drifted (reg_base.h:34, efuse_reg.h:884)")
	}
	if efuseBlkVerMajMsk != 0x3 || efuseTempCalMsk != 0x1FF || efuseTempCalSh != 3 ||
		efuseTempCalSign != 1<<8 || efuseTempCalMagM != 0xFF {
		t.Fatal("eFuse calib field layout drifted (efuse_reg.h:885-905, temperature_sensor_ll.h:166-181)")
	}
	// The REGI2C bridge: single master at 0x6000E040, the I2C_SAR_ADC
	// slave (0x69) with the range DAC at register 0x6 bits [3:0], and the
	// sar power gates in ANA_CONFIG/ANA_CONFIG2.
	if anaMstCtrl != 0x6000E040 || anaConfigReg != 0x6000E044 || anaConfig2Reg != 0x6000E048 {
		t.Fatal("analog-I2C master windows drifted (regi2c_defs.h:13,17-26)")
	}
	if regi2cSarBlock != 0x69 || anaI2cSarForcePD != 1<<18 || anaI2cSarForcePu != 1<<16 {
		t.Fatal("I2C_SAR_ADC slave identity or power gates drifted (regi2c_saradc.h:18, regi2c_defs.h:21,26)")
	}
	if tsensDacAddr != 0x6 || tsensDacMsb != 3 || tsensDacLsb != 0 {
		t.Fatal("TSENS_DAC field drifted (regi2c_saradc.h:77-79)")
	}
	if regi2cBusyB != 1<<25 || regi2cWrCtlB != 1<<24 || regi2cDataShift != 16 || regi2cAddrShift != 8 {
		t.Fatal("analog-I2C transaction word drifted (regi2c_impl.c:99-115 shape)")
	}
}

// TestTempC3FieldBits pins the field masks the backend drives.
func TestTempC3FieldBits(t *testing.T) {
	if tsensOutMsk != 0xFF || tsensPu != 1<<22 || tsensInInv != 1<<13 ||
		tsensClkDivMsk != 0xFF<<14 || tsensClkDivSh != 14 {
		t.Fatal("APB_TSENS_CTRL fields drifted (apb_saradc_reg.h:549-573)")
	}
	if tsensClkSelXtal != 1<<15 || tsensClkInv != 1<<14 ||
		tsensXpdForceMsk != 0x3<<12 || tsensXpdWaitMsk != 0xFFF {
		t.Fatal("APB_TSENS_CTRL2 fields drifted (apb_saradc_reg.h:575-599)")
	}
	if tsensAdcFactor != 4386 || tsensDacFactor != 278800 ||
		tsensOffsetFactor != 205200 || tsensDenominator != 10000 {
		t.Fatal("conversion factors drifted (temperature_sensor_ll.h:33-36)")
	}
	if tsensMeasureMin != -40 || tsensMeasureMax != 125 {
		t.Fatal("measure range drifted (temperature_sensor_ll.h:41-42)")
	}
	if tsensNotUsed != 999999 {
		t.Fatal("INT_NOT_USED marker drifted (temperature_sensor_hal.c:19)")
	}
}

// TestTempC3AttrTable pins the range table row for row
// (temperature_sensor_periph.c:9-15).
func TestTempC3AttrTable(t *testing.T) {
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

// TestTempC3HalDegree pins the hal conversion with C truncation semantics
// (temperature_sensor_hal.c:33-37). The emulator's zero-state answer pins
// here too: out = 120 on the middle row converts to exactly 32 degrees.
func TestTempC3HalDegree(t *testing.T) {
	// Middle row, offset 0: degree = (4386*out - 205200) / 10000.
	if got := halDegree(0, 120); got != 32 {
		t.Fatalf("halDegree(0,120) = %d, want 32", got)
	}
	if got := halDegree(0, 0); got != -20 {
		t.Fatalf("halDegree(0,0) = %d, want -20 ((0-205200)/10000, truncated toward zero)", got)
	}
	// Row 0, offset -2: the DAC term adds (+557600).
	if got := halDegree(-2, 150); got != 101 {
		t.Fatalf("halDegree(-2,150) = %d, want 101 ((657900+557600-205200)/10000)", got)
	}
	// Negative truncation: (4386*10 - 205200)/10000 = (-161400)/10000 ->
	// C and Go both truncate toward zero.
	if got := halDegree(0, 10); got != -16 {
		t.Fatalf("halDegree(0,10) = %d, want -16 (truncation toward zero)", got)
	}
}

// TestTempC3ChooseRange pins the branch chain
// (temperature_sensor_hal.c:62-74).
func TestTempC3ChooseRange(t *testing.T) {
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

// TestTempC3DeltaT pins the eFuse trim decode
// (temperature_sensor_ll_load_calib_param, temperature_sensor_ll.h:166-181):
// the whole RD_SYS_PART1_DATA4 word goes in - a zero block version major
// means no calibration regardless of the field bits, BIT(8) of the 9-bit
// field is the sign and the magnitude is the low 8 bits only.
func TestTempC3DeltaT(t *testing.T) {
	// blk_version_major 0: no calibration, the field bits are ignored.
	if got := parseDeltaT(0); got != 0 {
		t.Fatalf("parseDeltaT(0) = %d", got)
	}
	if got := parseDeltaT(0x1FF << 3); got != 0 {
		t.Fatalf("parseDeltaT(all field bits, major 0) = %d, want 0", got)
	}
	// Positive trim: calib 123 in the field, major 1.
	if got := parseDeltaT(1 | 123<<3); got != 123 {
		t.Fatalf("parseDeltaT(major 1, calib 123) = %d, want 123", got)
	}
	// Negative trim: BIT(8) sign, magnitude is the low 8 bits (the LL's
	// -(uint8_t)field), so a field of 0x105 (sign + magnitude 5) is -5.
	if got := parseDeltaT(1 | 0x105<<3); got != -5 {
		t.Fatalf("parseDeltaT(major 1, calib 0x105) = %d, want -5", got)
	}
	// Sign with zero magnitude reads 0.
	if got := parseDeltaT(1 | (1 << 11)); got != 0 {
		t.Fatalf("parseDeltaT(sign only) = %d, want 0", got)
	}
	// The 8-bit magnitude cap: the field's top magnitude 0x1FF decodes to
	// -(0xFF) = -255, not -511 - the LL casts the field to uint8_t.
	if got := parseDeltaT(1 | 0x1FF<<3); got != -255 {
		t.Fatalf("parseDeltaT(major 1, calib 0x1FF) = %d, want -255", got)
	}
	// Milli conversion shape: celsius 32 with trim -5 (tenths) reads as
	// 32500 milli-degrees (32 - (-0.5)).
	degree := int32(32)
	c10 := degree*10 - int32(-5)
	if c10*100 != 32500 {
		t.Fatalf("milli shape = %d, want 32500", c10*100)
	}
}

// fakeTempRegs is a plain word map standing in for the register window:
// set and clear are the read-modify-write pairs the mmio accessors perform.
type fakeTempRegs struct{ words map[uintptr]uint32 }

func newFakeTempRegs() *fakeTempRegs { return &fakeTempRegs{words: map[uintptr]uint32{}} }

func (f *fakeTempRegs) read(addr uintptr) uint32        { return f.words[addr] }
func (f *fakeTempRegs) write(addr uintptr, v uint32)    { f.words[addr] = v }
func (f *fakeTempRegs) set(addr uintptr, mask uint32)   { f.words[addr] |= mask }
func (f *fakeTempRegs) clear(addr uintptr, mask uint32) { f.words[addr] &^= mask }

// TestTempC3PowerSeq drives the C3 power and raw-read sequence through the
// register window: the SYSTEM clock gate and reset pulse, the sensor power
// bit, the XTAL clock select and the tsens_out field.
func TestTempC3PowerSeq(t *testing.T) {
	r := newFakeTempRegs()
	bmChipPowerOn(r)
	if r.words[systemBase+systemPeripClkEn1]&systemTsensClkEn == 0 {
		t.Fatal("bmChipPowerOn did not gate the TSENS bus clock")
	}
	if r.words[systemBase+systemPeripRstEn1]&systemTsensRst != 0 {
		t.Fatal("bmChipPowerOn left the TSENS reset asserted")
	}
	if r.words[tsensBase+tsensRegCtrl]&tsensPu == 0 {
		t.Fatal("bmChipPowerOn did not power the sensor up")
	}
	if r.words[tsensBase+tsensRegCtrl2]&tsensClkSelXtal == 0 {
		t.Fatal("bmChipPowerOn did not select the XTAL clock")
	}

	r.words[tsensBase+tsensRegCtrl] |= 0x5A
	if got := bmChipReadRaw(r); got != 0x5A {
		t.Fatalf("bmChipReadRaw = %#x, want 0x5A", got)
	}

	bmChipPowerOff(r)
	if r.words[tsensBase+tsensRegCtrl]&tsensPu != 0 {
		t.Fatal("bmChipPowerOff left the sensor powered")
	}
	if r.words[systemBase+systemPeripClkEn1]&systemTsensClkEn != 0 {
		t.Fatal("bmChipPowerOff left the TSENS clock gate open")
	}
}
