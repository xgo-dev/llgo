//go:build esp32s3

// Host checks for the S3 temperature register table and the conversion
// arithmetic.
package temp

import "testing"

func TestTempS3RegisterBase(t *testing.T) {
	if tsensBase != 0x60008800 || tsensRegCtrl != 0x50 || tsensRegCtrl2 != 0x54 {
		t.Fatal("SENS tsens register base drifted")
	}
	if sensClkGate != 0x104 || sensReset != 0x108 {
		t.Fatal("SENS tsens clock/reset register offsets drifted")
	}
	if efuseBase != 0x60007000 || efuseRdSysPart1D4 != 0x6C {
		t.Fatal("eFuse temp calibration word drifted")
	}
	if anaMstCtrl != 0x6000E040 || anaConfigReg != 0x6000E044 || anaConfig2Reg != 0x6000E048 {
		t.Fatal("REGI2C master registers drifted")
	}
	if tsensDacAddr != 0x6 || regi2cSarBlock != 0x69 {
		t.Fatal("REGI2C sar slave facts drifted")
	}
}

func TestTempS3FieldBits(t *testing.T) {
	if tsensOutMsk != 0xFF || tsensReady != 1<<8 || tsensPowerUp != 1<<22 ||
		tsensPowerUpForce != 1<<23 || tsensDumpOut != 1<<24 {
		t.Fatal("SAR_TSENS_CTRL field positions drifted")
	}
	if tsensXpdForce != 1<<12 {
		t.Fatal("SAR_TSENS_CTRL2 xpd_force position drifted")
	}
	if tsensClkEn != 1<<29 || tsensReset != 1<<29 {
		t.Fatal("SENS tsens clock/reset bits drifted")
	}
	if anaI2cSarForcePD != 1<<18 || anaI2cSarForcePu != 1<<16 {
		t.Fatal("REGI2C sar power bits drifted")
	}
	if regi2cBusyB != 1<<25 || regi2cWrCtlB != 1<<24 || regi2cDataShift != 16 || regi2cAddrShift != 8 {
		t.Fatal("REGI2C transaction layout drifted")
	}
	if efuseBlkVerMajMsk != 0x3 || efuseTempCalMsk != 0x1FF || efuseTempCalSh != 4 ||
		efuseTempCalSign != 1<<8 || efuseTempCalMagM != 0xFF {
		t.Fatal("eFuse temp calibration field drifted")
	}
}

func TestTempS3AttrTable(t *testing.T) {
	if len(tsensAttributes) != 5 {
		t.Fatal("attribute table size drifted")
	}
	order := sortRangeOrder()
	want := [5]int{2, 1, 3, 0, 4}
	if order != want {
		t.Fatalf("sort order = %v, want %v", order, want)
	}
	if tsensAttributes[2].offset != 0 || tsensAttributes[2].regVal != 15 ||
		tsensAttributes[2].rMin != -10 || tsensAttributes[2].rMax != 80 {
		t.Fatal("middle attribute row drifted")
	}
}

func TestTempS3HalDegree(t *testing.T) {
	cases := []struct {
		offset, out, want int32
	}{
		{0, 0, -20},
		{0, 50, 1},
		{-1, 60, 33},
		{2, 0, -76},
	}
	for _, c := range cases {
		if got := halDegree(c.offset, c.out); got != c.want {
			t.Fatalf("halDegree(%d, %d) = %d, want %d", c.offset, c.out, got, c.want)
		}
	}
}

func TestTempS3ChooseRange(t *testing.T) {
	if chooseRange(100) != 0 || chooseRange(80) != 1 || chooseRange(30) != 2 ||
		chooseRange(0) != 2 || chooseRange(-20) != 3 || chooseRange(-40) != 4 {
		t.Fatal("chooseRange branch chain drifted")
	}
}

func TestTempS3DeltaT(t *testing.T) {
	// blk_version_major 0: no calibration.
	if got := parseDeltaT(0); got != 0 {
		t.Fatalf("parseDeltaT(0) = %d, want 0", got)
	}
	// Positive trim: field at bit 4, value 5.
	if got := parseDeltaT(1 | (5 << 4)); got != 5 {
		t.Fatalf("positive trim = %d, want 5", got)
	}
	// Negative trim: sign bit 8 of the field, magnitude 7.
	if got := parseDeltaT(1 | ((1<<8 | 7) << 4)); got != -7 {
		t.Fatalf("negative trim = %d, want -7", got)
	}
	// Magnitude masks off the sign bit (uint8 cast in the LL).
	if got := parseDeltaT(1 | ((1<<8 | 0xFF) << 4)); got != -255 {
		t.Fatalf("negative full-magnitude trim = %d, want -255", got)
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

// TestTempS3PowerSeq drives the S3 power and raw-read sequence through the
// register window: the clock gate, reset pulse, power/XPD forces, the
// dump_out/ready handshake and the tsens_out field.
func TestTempS3PowerSeq(t *testing.T) {
	r := newFakeTempRegs()
	bmChipPowerOn(r)
	if r.words[tsensBase+sensClkGate]&tsensClkEn == 0 {
		t.Fatal("bmChipPowerOn did not gate the SENS clock")
	}
	if r.words[tsensBase+sensReset]&tsensReset != 0 {
		t.Fatal("bmChipPowerOn left the SENS reset asserted")
	}
	if got := r.words[tsensBase+tsensRegCtrl] & (tsensPowerUpForce | tsensPowerUp); got != tsensPowerUpForce|tsensPowerUp {
		t.Fatalf("tsens power bits = %#x, want power-up and force set", got)
	}
	if r.words[tsensBase+tsensRegCtrl2]&tsensXpdForce == 0 {
		t.Fatal("bmChipPowerOn did not force the analog XPD")
	}

	// Ready already set: one poll iteration, dump_out dropped afterwards,
	// and tsens_out returned.
	ctrl := tsensBase + tsensRegCtrl
	r.words[ctrl] |= tsensReady | 0x5A
	if got := bmChipReadRaw(r); got != 0x5A {
		t.Fatalf("bmChipReadRaw = %#x, want 0x5A", got)
	}
	if r.words[ctrl]&tsensDumpOut != 0 {
		t.Fatal("bmChipReadRaw left tsens_dump_out set")
	}

	// Ready never set: the poll budget expires and the out field is still
	// returned.
	v := r.words[ctrl]
	v &^= tsensReady | tsensOutMsk
	v |= 0x33
	r.words[ctrl] = v
	if got := bmChipReadRaw(r); got != 0x33 {
		t.Fatalf("bmChipReadRaw (not ready) = %#x, want 0x33", got)
	}

	bmChipPowerOff(r)
	if r.words[ctrl]&(tsensPowerUpForce|tsensPowerUp) != 0 {
		t.Fatal("bmChipPowerOff left the tsens power bits set")
	}
	if r.words[tsensBase+tsensRegCtrl2]&tsensXpdForce != 0 {
		t.Fatal("bmChipPowerOff left the analog XPD forced")
	}
	if r.words[tsensBase+sensClkGate]&tsensClkEn != 0 {
		t.Fatal("bmChipPowerOff left the SENS clock gate open")
	}
}
