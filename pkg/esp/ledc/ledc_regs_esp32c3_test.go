//go:build esp32c3

// Host checks for the C3 LEDC register table. The file carries only the
// chip tag, so a hosted `go test -tags esp32c3` compiles it.
package ledc

import "testing"

func TestRegisters(t *testing.T) {
	if ledcBase != 0x60019000 {
		t.Fatalf("ledcBase = 0x%X", ledcBase)
	}
	if ledcChStride != 0x14 || ledcTimerBase != 0xA0 || ledcTimerStride != 0x08 {
		t.Fatalf("strides drifted: ch=%d timerBase=0x%X timerStride=%d", ledcChStride, ledcTimerBase, ledcTimerStride)
	}
	if ledcRegChConf0 != 0 || ledcRegChHpnt != 4 || ledcRegChDuty != 8 || ledcRegChConf1 != 0xC || ledcRegChDutyR != 0x10 {
		t.Fatal("channel register offsets drifted")
	}
	if ledcRegConf != 0xD0 {
		t.Fatalf("LEDC_CONF = 0x%X, want 0xD0", ledcRegConf)
	}
	if sysPeripClkEn0 != 0x10 || sysPeripRstEn0 != 0x18 || sysLedcClkEn != 1<<11 || sysLedcRst != 1<<11 {
		t.Fatal("SYSTEM LEDC clock/reset facts drifted")
	}
	if ledcClkSelXtal != 3 || ledcClkSelMsk != 3 {
		t.Fatal("LEDC_CONF clock select encoding drifted")
	}
	if ledcTmrClkDivSh != 4 || ledcTmrClkDivMsk != 0x3FFFF<<4 || ledcTmrDutyResMsk != 0xF {
		t.Fatal("timer CONF field positions drifted")
	}
	if ledcTmrPause != 1<<22 || ledcTmrRst != 1<<23 || ledcTmrParaUp != 1<<25 {
		t.Fatal("timer CONF control bits drifted")
	}
	if ledcChParaUp != 1<<4 || ledcChDutyStart != 1<<31 {
		t.Fatal("channel CONF update bits drifted")
	}
	if ledcSigOut0 != 45 {
		t.Fatalf("LEDC sig out base = %d, want 45", ledcSigOut0)
	}
	if gpioFuncOutSelOff != 0x554 || ioMuxFirstOffset != 0x04 || ioMuxMcuSelGpio != 1<<12 {
		t.Fatal("gpio matrix facts drifted")
	}
	if ledcMaxResolution != 14 {
		t.Fatalf("ledcMaxResolution = %d, want 14", ledcMaxResolution)
	}
	if ledcChannelCount != 6 || ledcPinCount != 22 || ledcPinGapMask != 0 {
		t.Fatalf("channel/pin range drifted: ch=%d pins=%d gap=%#x", ledcChannelCount, ledcPinCount, ledcPinGapMask)
	}
}

// fakeLedcRegs is a plain word map standing in for the register window:
// set and clear are the read-modify-write pairs the mmio accessors perform.
type fakeLedcRegs struct{ words map[uintptr]uint32 }

func newFakeLedcRegs() *fakeLedcRegs { return &fakeLedcRegs{words: map[uintptr]uint32{}} }

func (f *fakeLedcRegs) read(addr uintptr) uint32        { return f.words[addr] }
func (f *fakeLedcRegs) write(addr uintptr, v uint32)    { f.words[addr] = v }
func (f *fakeLedcRegs) set(addr uintptr, mask uint32)   { f.words[addr] |= mask }
func (f *fakeLedcRegs) clear(addr uintptr, mask uint32) { f.words[addr] &^= mask }

// TestLEDCClockC3 drives the C3 LEDC bring-up through the register window:
// the bus clock gate, the reset pulse and the global clock mux switch to
// XTAL. The power-up/duty hooks are no-ops on the C3 and must not write.
func TestLEDCClockC3(t *testing.T) {
	r := newFakeLedcRegs()
	conf := ledcBase + ledcRegConf
	r.words[conf] = 0xFFFF_FFF0 | ledcClkSelMsk // stale clock select bits
	bmChipEnableClock(r)
	if r.words[sysBase+sysPeripClkEn0]&sysLedcClkEn == 0 {
		t.Fatal("bmChipEnableClock did not gate the LEDC bus clock")
	}
	if r.words[sysBase+sysPeripRstEn0]&sysLedcRst != 0 {
		t.Fatal("bmChipEnableClock left the LEDC reset asserted")
	}
	if got := r.words[conf]; got&ledcClkSelMsk != ledcClkSelXtal || got&^ledcClkSelMsk != 0xFFFF_FFF0 {
		t.Fatalf("CONF = %#x, want the XTAL mux and the other bits preserved", got)
	}

	before := len(r.words)
	bmChipPowerUpTimer(r, 0)
	bmChipPowerUpChannel(r, 1)
	bmChipChannelPrep(r, ledcBase, 2)
	bmChipSetDuty(r, ledcBase, 3)
	if len(r.words) != before {
		t.Fatal("C3 no-op power/duty hooks wrote registers")
	}
}
