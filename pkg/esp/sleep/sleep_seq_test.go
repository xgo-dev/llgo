//go:build esp32s31

// Host tests for the S31 sleep register sequences (sleep_seq_esp32s31.go):
// every sequence runs against the fake register map and the final word
// values are pinned against the constants from sleep_regs_esp32s31.go.
package sleep

import (
	"testing"
	"time"
)

func newSeqRegs() *fakeRegs { return newFakeRegs(regUpdate) }

func TestSlRtcNow(t *testing.T) {
	r := newSeqRegs()
	r.words[slRtcTimerBase+slRtcTimerBuf0LowOff] = 0x11223344
	// The high half is 16 bits; the upper bits of the word must be masked.
	r.words[slRtcTimerBase+slRtcTimerBuf0HighOff] = 0xdead0000 | 0x5678
	got := slRtcNow(r)
	want := uint64(0x5678)<<32 | 0x11223344
	if got != want {
		t.Fatalf("slRtcNow = %#x, want %#x", got, want)
	}
	if r.words[slRtcTimerBase+slRtcTimerUpdateOff] != slRtcTimerUpdateMain {
		t.Fatalf("slRtcNow did not latch the counter: update = %#x",
			r.words[slRtcTimerBase+slRtcTimerUpdateOff])
	}
}

func TestSlClockSourceReads(t *testing.T) {
	r := newSeqRegs()
	root := slLpAonClkBase + slLpAonRootClkOff
	r.words[root] = 1<<slLpAonSlowClkSelSh | 1<<slLpAonFastClkSelSh
	if !slSlowClockIsXtal32k(r) {
		t.Fatal("slow clock source 1 not reported as XTAL32K")
	}
	if got := slFastClockHz(r); got != slFastHzXtal {
		t.Fatalf("fast clock = %d, want XTAL %d", got, slFastHzXtal)
	}

	r.words[root] = 2 << slLpAonSlowClkSelSh // neither RC_SLOW nor XTAL32K
	if slSlowClockIsXtal32k(r) {
		t.Fatal("slow clock source 2 reported as XTAL32K")
	}
	r.words[root] = 0
	if slSlowClockIsXtal32k(r) {
		t.Fatal("slow clock source 0 reported as XTAL32K")
	}
	if got := slFastClockHz(r); got != slFastHzRC {
		t.Fatalf("fast clock = %d, want RC %d", got, slFastHzRC)
	}
}

func TestSlResetCause(t *testing.T) {
	r := newSeqRegs()
	r.words[slLpAonClkBase+slLpAonResetCauseOff] = 0x05<<slLpAonResetCauseSh | 0xdead0000 | 1
	if got := slResetCause(r); got != 0x05 {
		t.Fatalf("slResetCause = %#x, want 0x05", got)
	}
}

func TestSlWakeupStatus(t *testing.T) {
	r := newSeqRegs()
	r.words[slPmuBase+slPmuSlpWakeupStatusOff] = 0x1234
	r.words[slLpSysBase+slLpSysStore9Off] = 0x5678
	if got := slWakeupStatus(r); got != 0x1234 {
		t.Fatalf("slWakeupStatus = %#x, want the PMU status 0x1234", got)
	}
	r.words[slPmuBase+slPmuSlpWakeupStatusOff] = 0
	if got := slWakeupStatus(r); got != 0x5678 {
		t.Fatalf("slWakeupStatus fallback = %#x, want LP store9 0x5678", got)
	}
}

func TestSlReleaseDomainForces(t *testing.T) {
	r := newSeqRegs()
	offs := [...]uintptr{
		slPmuPdTopCntlOff, slPmuPdHpAliveCntlOff, slPmuPdModemPwrCntlOff,
		slPmuPdHpCPUCntlOff, slPmuPdHpCnntCntlOff, slPmuPdModemTopCntlOff,
		slPmuPdLpPeriCntlOff,
	}
	for _, off := range offs {
		r.words[slPmuBase+off] = 0xffffffc0 | slPmuPdForceMask // other bits + all force bits
	}
	r.words[slPmuBase+slPmuPowerMemCntlOff] = 0xffffffff
	slReleaseDomainForces(r)
	for _, off := range offs {
		if got, want := r.words[slPmuBase+off], uint32(0xffffffc0); got != want {
			t.Errorf("PD control +%#x = %#x, want %#x (force bits cleared, others kept)", off, got, want)
		}
	}
	if got := r.words[slPmuBase+slPmuPowerMemCntlOff]; got != 0 {
		t.Errorf("memory control = %#x, want 0", got)
	}
}

func TestSlSelectFastClockRC(t *testing.T) {
	r := newSeqRegs()
	root := slLpAonClkBase + slLpAonRootClkOff
	r.words[root] = slLpAonFastClkSelMsk | 1<<slLpAonSlowClkSelSh | 0x1
	slSelectFastClockRC(r)
	want := uint32(1<<slLpAonSlowClkSelSh | 0x1)
	if got := r.words[root]; got != want {
		t.Fatalf("fast clock select not cleared: %#x, want %#x", got, want)
	}
	// Already on RC_FAST: the write is skipped and other bits stay.
	r.words[root] = want
	slSelectFastClockRC(r)
	if got := r.words[root]; got != want {
		t.Fatalf("selectFastClockRC changed an RC_FAST tree: %#x", got)
	}
}

func TestSlAssertActiveState(t *testing.T) {
	r := newSeqRegs()
	// Preload a PLL rail bit that must survive the Set32 of the power word.
	r.words[slPmuBase+slHpActiveClkPowerOff] = 1 << 22
	slAssertActiveState(r)

	checks := []struct {
		name string
		off  uintptr
		want uint32
	}{
		{"dig-power", slHpActiveDigPowerOff, 0},
		{"icg-func", slHpActiveIcgFuncOff, slHpActiveIcgAllOn},
		{"icg-apb", slHpActiveIcgApbOff, slHpActiveIcgAllOn},
		{"icg-func1", slHpActiveIcgFunc1Off, slHpActiveIcgAllOn},
		{"icg-apb1", slHpActiveIcgApb1Off, slHpActiveIcgAllOn},
		{"icg-modem", slHpActiveIcgModemOff, slIcgModemCodeActive},
		{"sys-cntl", slHpActiveSysCntlOff, slHpSysCntlCChannel},
		{"clk-power", slHpActiveClkPowerOff, (1 << 22) | slHpActiveClkPower},
		{"bias", slHpActiveBiasOff, slHpBiasXpd},
		{"sysclk", slHpActiveSysclkOff, slHpSysclkIcgEn},
		{"xtal", slHpActiveXtalOff, slHpActiveXtalXpd},
	}
	for _, c := range checks {
		if got := r.words[slPmuBase+c.off]; got != c.want {
			t.Errorf("HP_ACTIVE %s (+%#x) = %#x, want %#x", c.name, c.off, got, c.want)
		}
	}
}

func TestSlProgramSleepStateLight(t *testing.T) {
	r := newSeqRegs()
	r.words[slPmuBase+slPmuPowerMemMaskOff] = 0x3
	r.words[slPmuBase+slPmuPowerMemCntlOff] = 0x3
	slProgramSleepState(r, false, false)

	checks := []struct {
		name string
		off  uintptr
		want uint32
	}{
		{"hp-dig-power", slPmuHpSleepDigPowerOff, slHpSleepDigPowerLight},
		{"hp-icg-func", slPmuHpSleepIcgFuncOff, 0},
		{"hp-icg-apb", slPmuHpSleepIcgApbOff, 0},
		{"hp-icg-func1", slPmuHpSleepIcgFunc1Off, 0},
		{"hp-icg-apb1", slPmuHpSleepIcgApb1Off, 0},
		{"hp-icg-modem", slPmuHpSleepIcgModemOff, 0},
		{"hp-sys-cntl", slPmuHpSleepSysCntlOff, slHpSleepSysCntlLight},
		{"hp-clk-power", slPmuHpSleepClkPowerOff, slHpSleepClkPowerPLL},
		{"hp-sysclk", slPmuHpSleepSysclkOff, slHpSleepSysClk},
		{"hp-bias", slPmuHpSleepBiasOff, slHpSleepBiasLight},
		{"hp-reg0", slPmuHpSleepReg0Off, slHpSleepReg0Light},
		{"hp-reg1", slPmuHpSleepReg1Off, 0},
		{"hp-xtal", slPmuHpSleepXtalOff, slHpSleepXtalLight},
		{"hp-lp-dig-power", slPmuHpSleepLpDigPowerOff, 0},
		{"hp-lp-clk-power", slPmuHpSleepLpClkPowerOff, slLpClkAllOn},
		{"lp-dig-power", slPmuLpSleepDigPowerOff, 0},
		{"lp-clk-power", slPmuLpSleepClkPowerOff, slLpClkAllOn},
		{"lp-xtal", slPmuLpSleepXtalOff, 1 << 31},
		{"lp-bias", slPmuLpSleepBiasOff, slLpSleepBiasLight},
		{"lp-reg0", slPmuLpSleepReg0Off, slLpSleepReg0Light},
		{"lp-reg1", slPmuLpSleepReg1Off, 0},
		{"mem-mask", slPmuPowerMemMaskOff, slMemMaskKeepOn | 0x3},
		{"mem-cntl", slPmuPowerMemCntlOff, 0x3 | 1<<31},
	}
	for _, c := range checks {
		if got := r.words[slPmuBase+c.off]; got != c.want {
			t.Errorf("light sleep %s (+%#x) = %#x, want %#x", c.name, c.off, got, c.want)
		}
	}
}

func TestSlProgramSleepStateDeep(t *testing.T) {
	// Plain deep sleep with the slow clock source on RC_SLOW.
	r := newSeqRegs()
	r.words[slPmuBase+slPmuPowerMemMaskOff] = slMemMaskKeepOn | 0x5
	r.words[slPmuBase+slPmuPowerMemCntlOff] = 1<<31 | 0x5
	slProgramSleepState(r, true, false)

	checks := []struct {
		name string
		off  uintptr
		want uint32
	}{
		{"hp-dig-power", slPmuHpSleepDigPowerOff, slHpSleepDigPowerDeep},
		{"hp-sys-cntl", slPmuHpSleepSysCntlOff, slHpSleepSysCntlDeep},
		{"hp-clk-power", slPmuHpSleepClkPowerOff, slHpSleepClkPower},
		{"hp-bias", slPmuHpSleepBiasOff, slHpSleepBiasDeep},
		{"hp-reg0", slPmuHpSleepReg0Off, slHpSleepReg0Deep},
		{"hp-xtal", slPmuHpSleepXtalOff, slHpSleepXtalDeep},
		{"hp-lp-clk-power", slPmuHpSleepLpClkPowerOff, slLpClkFosc},
		{"lp-dig-power", slPmuLpSleepDigPowerOff, slLpSleepDigPowerDeep},
		{"lp-clk-power", slPmuLpSleepClkPowerOff, 0},
		{"lp-xtal", slPmuLpSleepXtalOff, slLpSleepXtalDeep},
		{"lp-bias", slPmuLpSleepBiasOff, slLpSleepBiasDeep},
		{"lp-reg0", slPmuLpSleepReg0Off, slLpSleepReg0Deep},
		{"mem-mask", slPmuPowerMemMaskOff, 0x5},
		{"mem-cntl", slPmuPowerMemCntlOff, 0x5},
	}
	for _, c := range checks {
		if got := r.words[slPmuBase+c.off]; got != c.want {
			t.Errorf("deep sleep %s (+%#x) = %#x, want %#x", c.name, c.off, got, c.want)
		}
	}

	// Deep sleep with the LP core running: LP_PERIPH and the FOSC clock stay
	// powered and the LP pads are not held.
	r = newSeqRegs()
	slProgramSleepState(r, true, true)
	if got := r.words[slPmuBase+slPmuHpSleepSysCntlOff]; got != slHpSleepSysCntlDeep&^slSysCntlLpHoldAll {
		t.Errorf("lp-core sys-cntl = %#x, want lpHoldAll cleared", got)
	}
	if got := r.words[slPmuBase+slPmuLpSleepClkPowerOff]; got != slLpClkFosc {
		t.Errorf("lp-core LP_SLEEP clock power = %#x, want FOSC", got)
	}
	if got := r.words[slPmuBase+slPmuLpSleepDigPowerOff]; got != 0 {
		t.Errorf("lp-core LP_SLEEP dig power = %#x, want 0", got)
	}

	// XTAL32K slow clock: both LP clock banks keep the crystal powered.
	r = newSeqRegs()
	r.words[slLpAonClkBase+slLpAonRootClkOff] = 1 << slLpAonSlowClkSelSh
	slProgramSleepState(r, true, false)
	if got, want := r.words[slPmuBase+slPmuHpSleepLpClkPowerOff], slLpClkFosc|slLpClkXtal32k; got != want {
		t.Errorf("xtal32k HP_SLEEP LP clock = %#x, want %#x", got, want)
	}
	if got, want := r.words[slPmuBase+slPmuLpSleepClkPowerOff], slLpClkXtal32k; got != want {
		t.Errorf("xtal32k LP_SLEEP clock = %#x, want %#x", got, want)
	}
}

func TestSlProgramSleepParamsLight(t *testing.T) {
	hz, fastHz := uint32(136000), uint32(17500000)
	r := newSeqRegs()
	// Preload every timer word with bits in fields the sequence preserves.
	r.words[slPmuBase+slPmuSlpWakeupCntl7Off] = 0xffff // low half preserved
	r.words[slPmuBase+slPmuPowerWaitTimer0Off] = 0x3fff
	r.words[slPmuBase+slPmuPowerWaitTimer1Off] = 0xffff
	r.words[slPmuBase+slPmuSlpWakeupCntl5Off] = 0x00f00000 // bits [23:20] preserved
	slProgramSleepParams(r, false, hz, fastHz)

	minSlp := uint32(450 * hz / 1_000_000) // 61
	checks := []struct {
		name string
		off  uintptr
		want uint32
	}{
		{"cntl3", slPmuSlpWakeupCntl3Off,
			slSleepProtectHpLp | minSlp<<8 | minSlp},
		{"cntl7", slPmuSlpWakeupCntl7Off,
			uint32(154*fastHz/1_000_000)<<16 | 0xffff},
		{"timer0", slPmuPowerWaitTimer0Off,
			uint32(2*fastHz/1_000_000)<<14 | uint32(2*fastHz/1_000_000)<<23 | 0x3fff},
		{"timer1", slPmuPowerWaitTimer1Off,
			uint32(2*fastHz/1_000_000)<<16 | uint32(2*fastHz/1_000_000)<<23 | 0xffff},
		{"timer2", slPmuPowerWaitTimer2Off, 0x11111111},
		{"cntl5", slPmuSlpWakeupCntl5Off,
			uint32(slModemWakeupCycles) | uint32(154*hz/1_000_000)<<24 | 0x00f00000},
		{"clk-wait", slPmuPowerClkWaitOff,
			uint32(250*hz/1_000_000) | uint32(50*fastHz/1_000_000)<<16},
	}
	for _, c := range checks {
		if got := r.words[slPmuBase+c.off]; got != c.want {
			t.Errorf("light params %s (+%#x) = %#x, want %#x", c.name, c.off, got, c.want)
		}
	}
}

func TestSlProgramSleepParamsDeep(t *testing.T) {
	hz, fastHz := uint32(32768), uint32(40000000)
	r := newSeqRegs()
	slProgramSleepParams(r, true, hz, fastHz)
	// Deep sleep: the LP analog wait uses the 500 us deep-sleep value and the
	// XTAL stable wait is counted in RTC_FAST cycles.
	wantCntl5 := uint32(slModemWakeupCycles) | (500*hz/1_000_000)<<24
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl5Off]; got != wantCntl5 {
		t.Errorf("deep cntl5 = %#x, want %#x", got, wantCntl5)
	}
	wantWait := usToFast(fastHz, 250) | usToFast(fastHz, 50)<<16
	if got := r.words[slPmuBase+slPmuPowerClkWaitOff]; got != wantWait {
		t.Errorf("deep clk wait = %#x, want %#x", got, wantWait)
	}
	// The minimum sleep protection never drops below the hardware floor:
	// 450 us at 20 kHz is 9 cycles, below the 10-cycle minimum.
	r = newSeqRegs()
	slProgramSleepParams(r, true, 20000, fastHz)
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl3Off]; got != slSleepProtectHpLp|slMinSlpCycleFloor<<8|slMinSlpCycleFloor {
		t.Errorf("cntl3 = %#x, want the minimum-cycle floor", got)
	}
	// Large slow-clock values clamp to each field's width: 450 us at 20 MHz
	// is 9000 cycles (clamped to 0xff) and 250 us is 5000 (clamped to 0x1000).
	r = newSeqRegs()
	slProgramSleepParams(r, false, 20000000, fastHz)
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl3Off]; got>>8&0xff != 0xff || got&0xff != 0xff {
		t.Errorf("clamped min-sleep field = %#x, want 0xff in both", got)
	}
	if got := r.words[slPmuBase+slPmuPowerClkWaitOff]; uint16(got) != 0x1000 {
		t.Errorf("light xtal stable wait = %#x, want clamped to 0x1000", uint16(got))
	}
}

func TestSlArmTimer(t *testing.T) {
	r := newFakeRegs(regUpdate)
	r.words[slRtcTimerBase+slRtcTimerBuf0LowOff] = 1000
	r.words[slRtcTimerBase+slRtcTimerBuf0HighOff] = 0
	o := &orderedRegs{fakeRegs: r}

	slArmTimer(o, 500)
	if got := r.words[slRtcTimerBase+slRtcTimerTar0LowOff]; got != 1500 {
		t.Errorf("TAR0 low = %d, want 1500", got)
	}
	if got := r.words[slRtcTimerBase+slRtcTimerTar0HighOff]; got != slRtcTimerTarEn {
		t.Errorf("TAR0 high = %#x, want the enable bit only", got)
	}
	if got := r.words[slRtcTimerBase+slRtcTimerIntClrOff]; got != slRtcTimerWakeupClr {
		t.Errorf("timer int clr = %#x, want the wakeup clear bit", got)
	}
	// Order: clear the alarm status, disable the comparator, write the low
	// half, then arm the high half (a half-written deadline cannot fire).
	n := len(o.writes)
	if n < 4 {
		t.Fatalf("armTimer wrote %d registers, want at least 4", n)
	}
	wantTail := []uintptr{
		slRtcTimerBase + slRtcTimerIntClrOff,
		slRtcTimerBase + slRtcTimerTar0HighOff,
		slRtcTimerBase + slRtcTimerTar0LowOff,
		slRtcTimerBase + slRtcTimerTar0HighOff,
	}
	gotTail := o.writes[n-len(wantTail):]
	for i := range wantTail {
		if gotTail[i] != wantTail[i] {
			t.Fatalf("armTimer write order tail = %#x, want %#x", gotTail, wantTail)
		}
	}

	// A deadline that crosses a 32-bit boundary arms the high half too.
	r = newFakeRegs(regUpdate)
	r.words[slRtcTimerBase+slRtcTimerBuf0LowOff] = 0xfffffff0
	r.words[slRtcTimerBase+slRtcTimerBuf0HighOff] = 1
	slArmTimer(r, 0x20)
	if got, want := r.words[slRtcTimerBase+slRtcTimerTar0LowOff], uint32(0x10); got != want {
		t.Errorf("wrapped TAR0 low = %#x, want %#x", got, want)
	}
	if got, want := r.words[slRtcTimerBase+slRtcTimerTar0HighOff], uint32(2)|slRtcTimerTarEn; got != want {
		t.Errorf("wrapped TAR0 high = %#x, want %#x", got, want)
	}
}

func TestSlDisarmTimer(t *testing.T) {
	r := newSeqRegs()
	r.words[slRtcTimerBase+slRtcTimerTar0HighOff] = slRtcTimerTarEn | 0x1234
	slDisarmTimer(r)
	if got := r.words[slRtcTimerBase+slRtcTimerTar0HighOff]; got != 0 {
		t.Errorf("disarm left TAR0 high = %#x, want 0", got)
	}
	if got := r.words[slRtcTimerBase+slRtcTimerIntClrOff]; got != slRtcTimerWakeupClr {
		t.Errorf("disarm int clr = %#x, want the wakeup clear bit", got)
	}
}

func TestSlArmEXT1AndDisarm(t *testing.T) {
	const mask = uint32(1<<2 | 1<<5)
	const level = uint32(1 << 5) // pin 5 wakes on high, pin 2 on low
	r := newSeqRegs()
	r.words[slLpSysBase+slLpSysPadctrlOff] = 1 << 30
	r.words[slLpIOmuxBase+2*slLpIOmuxStride] = 0xffffffff
	r.words[slLpIOmuxBase+5*slLpIOmuxStride] = 0xffffffff
	r.words[slPmuBase+slPmuExtWakeupCntlOff] = 0
	slArmEXT1(r, mask, level, false)

	if got := r.words[slLpPeriClk+slLpPeriIomuxCtrlOff]; got&slLpPeriIomuxClkEn == 0 {
		t.Error("LP IO MUX clock gate not enabled")
	}
	if got := r.words[slLpGpioBase+slLpGpioClkGateOff]; got&slLpGpioClkEn == 0 {
		t.Error("LP GPIO clock gate not enabled")
	}
	padctrl := r.words[slLpSysBase+slLpSysPadctrlOff]
	if padctrl&(1<<2) == 0 || padctrl&(1<<5) == 0 || padctrl&(1<<30) == 0 {
		t.Errorf("padctrl = %#x, want pads 2 and 5 routed to the LP mux, bit 30 kept", padctrl)
	}
	if padctrl&(1<<(slLpSysPadHoldBase+2)) != 0 {
		t.Error("light sleep arm held a pad")
	}
	clearedPad := slLpIomuxSlpSel | slLpIomuxMcuIe | slLpIomuxMcuWpu | slLpIomuxMcuWpd |
		slLpIomuxFunIe | slLpIomuxFunWpu | slLpIomuxFunWpd | slLpIomuxMcuSelMsk
	for _, pin := range []uintptr{2, 5} {
		pad := slLpIOmuxBase + pin*slLpIOmuxStride
		w := uint32(0xffffffff) &^ clearedPad // MacuOe (b0) and the undefined bits survive
		w |= slLpIomuxMcuSelLP | slLpIomuxSlpSel | slLpIomuxMcuIe | slLpIomuxFunIe
		if level&(1<<pin) != 0 {
			w |= slLpIomuxMcuWpd | slLpIomuxFunWpd
		} else {
			w |= slLpIomuxMcuWpu | slLpIomuxFunWpu
		}
		if got := r.words[pad]; got != w {
			t.Errorf("pad %d = %#x, want %#x", pin, got, w)
		}
		if got := r.words[slLpGpioBase+slLpGpioFuncOutSel+pin*slLpGpioFuncOutStride]; got != slLpSigGpioOutIdx {
			t.Errorf("pad %d output select = %#x, want %#x", pin, got, slLpSigGpioOutIdx)
		}
	}
	if got := r.words[slPmuBase+slPmuExtWakeupSelOff]; got != mask {
		t.Errorf("EXT1 sel = %#x, want %#x", got, mask)
	}
	if got := r.words[slPmuBase+slPmuExtWakeupLvOff]; got != level {
		t.Errorf("EXT1 level = %#x, want %#x", got, level)
	}
	if got := r.words[slPmuBase+slPmuExtWakeupCntlOff]; got&slExtWakeupStatusClr != 0 {
		t.Errorf("EXT1 status clear pulse left bit set: %#x", got)
	}

	// Deep sleep also arms the pad hold bits.
	r = newSeqRegs()
	slArmEXT1(r, mask, level, true)
	padctrl = r.words[slLpSysBase+slLpSysPadctrlOff]
	if padctrl&(1<<(slLpSysPadHoldBase+2)) == 0 || padctrl&(1<<(slLpSysPadHoldBase+5)) == 0 {
		t.Errorf("deep arm padctrl = %#x, want both pad hold bits", padctrl)
	}

	// Disarm returns the pads to the HP mux and clears the EXT1 masks.
	r = newSeqRegs()
	r.words[slLpSysBase+slLpSysPadctrlOff] = 1<<30 | 1<<2 | 1<<5 | 1<<(slLpSysPadHoldBase+2)
	r.words[slLpIOmuxBase+2*slLpIOmuxStride] = slLpIomuxSlpSel | slLpIomuxMcuIe | slLpIomuxFunIe | slLpIomuxMcuSelLP | slLpIomuxMcuOe
	r.words[slPmuBase+slPmuExtWakeupSelOff] = 0xdead
	r.words[slPmuBase+slPmuExtWakeupLvOff] = 0xbeef
	slDisarmEXT1(r, mask)
	if got := r.words[slPmuBase+slPmuExtWakeupSelOff]; got != 0 {
		t.Errorf("disarm EXT1 sel = %#x, want 0", got)
	}
	if got := r.words[slPmuBase+slPmuExtWakeupLvOff]; got != 0 {
		t.Errorf("disarm EXT1 level = %#x, want 0", got)
	}
	padctrl = r.words[slLpSysBase+slLpSysPadctrlOff]
	if padctrl&(1<<2) != 0 || padctrl&(1<<(slLpSysPadHoldBase+2)) != 0 {
		t.Errorf("disarm left pad 2 bits set: %#x", padctrl)
	}
	if padctrl&(1<<30) == 0 {
		t.Error("disarm dropped unrelated padctrl bit")
	}
	want2 := uint32(slLpIomuxMcuOe) // only the output-enable bit survives
	if got := r.words[slLpIOmuxBase+2*slLpIOmuxStride]; got != want2 {
		t.Errorf("disarm pad 2 = %#x, want %#x", got, want2)
	}
}

func TestSlArmUART(t *testing.T) {
	r := newSeqRegs()
	base := slUartBase + slUartStride                           // UART1
	r.words[base+slUartSleepConf2Off] = slUartWkModeMsk | 0x3ff // stale mode + threshold
	r.words[slHpAliveSysBase+slHpPadUartCtrlOff+slHpPadUartStride] = 0x1234
	slArmUART(r, 1, 10)

	if got, want := r.words[base+slUartSleepConf2Off], uint32(uartActiveThresh(10))<<slUartActiveThreshSh; got != want {
		t.Errorf("UART sleep conf2 = %#x, want %#x (threshold-3, active mode)", got, want)
	}
	if got := r.words[base+slUartIntClrOff]; got != slUartIntWakeup {
		t.Errorf("UART int clr = %#x, want the wakeup clear bit", got)
	}
	if got, want := r.words[slHpAliveSysBase+slHpPadUartCtrlOff+slHpPadUartStride], uint32(0x1234|slHpPadUartSlpClkEn); got != want {
		t.Errorf("UART pad sleep clock word = %#x, want %#x", got, want)
	}
	// UART0 was not touched.
	if got := r.words[slUartBase+slUartSleepConf2Off]; got != 0 {
		t.Errorf("UART0 sleep conf2 = %#x, want untouched", got)
	}
}

func TestSlArmTouch(t *testing.T) {
	r := newSeqRegs()
	r.words[slTouchAonBase+slTouchSlp0Off] = 0xffffffff
	r.words[slPmuBase+slPmuTouchPwrCtrlOff] = 0x1
	slArmTouch(r, 4, 1500)

	if got := r.words[slLpPeriClk+slLpPeriTouchCtrlOff]; got&slTouchClkEn == 0 {
		t.Error("touch clock gate not enabled")
	}
	wantSlp0 := uint32(0xffffffff)&^(slTouchSlpThMsk|slTouchSlpPadMsk) |
		1500&slTouchSlpThMsk | (uint32(4)<<slTouchSlpPadSh)&slTouchSlpPadMsk | slTouchSlpClr
	if got := r.words[slTouchAonBase+slTouchSlp0Off]; got != wantSlp0 {
		t.Errorf("TOUCH SLP0 = %#x, want %#x", got, wantSlp0)
	}
	if got, want := r.words[slTouchAonBase+slTouchSlp1Off], uint32(1500<<16|1500); got != want {
		t.Errorf("TOUCH SLP1 = %#x, want %#x", got, want)
	}
	if got, want := r.words[slPmuBase+slPmuTouchPwrCtrlOff], uint32(1)|slTouchWaitMax<<slTouchWaitSh; got != want {
		t.Errorf("TOUCH_PWR_CTRL = %#x, want %#x", got, want)
	}
	if got := r.words[slTouchSensBase+slTouchIntClrOff]; got != slTouchIntAllMsk {
		t.Errorf("touch int clr = %#x, want %#x", got, slTouchIntAllMsk)
	}
}

func TestSlSetSleepKind(t *testing.T) {
	r := newSeqRegs()
	r.words[slLpSysBase+slLpSysStore8Off] = 0x2
	slSetSleepKind(r, true)
	if got := r.words[slLpSysBase+slLpSysStore8Off]; got != 0x3 {
		t.Errorf("deep sleep kind = %#x, want bit 0 set with bit 1 kept", got)
	}
	slSetSleepKind(r, false)
	if got := r.words[slLpSysBase+slLpSysStore8Off]; got != 0x2 {
		t.Errorf("light sleep kind = %#x, want bit 0 cleared with bit 1 kept", got)
	}
}

func TestSlRequestSleep(t *testing.T) {
	const wakeMask = uint32(CauseTimer | CauseGPIO)
	const foreign = uint32(1 << 2) // not a valid wakeup source

	r := newSeqRegs()
	slRequestSleep(r, false, wakeMask|foreign)
	wantReject := wakeMask & validCauseMask
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl2Off]; got != wakeMask|foreign {
		t.Errorf("wakeup enable mask = %#x, want %#x", got, wakeMask|foreign)
	}
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl1Off]; got != wantReject {
		t.Errorf("reject mask = %#x, want %#x (only valid causes)", got, wantReject)
	}
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl4Off]; got != slRejectCauseClr {
		t.Errorf("reject cause clear = %#x, want %#x", got, slRejectCauseClr)
	}
	if got := r.words[slPmuBase+slPmuIntClrOff]; got != slIntSw|slIntReject|slIntWakeup {
		t.Errorf("PMU int clr = %#x, want the sw/reject/wakeup clear bits", got)
	}
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl0Off]; got != slSleepReq|slSlpRejectEn {
		t.Errorf("sleep request cntl0 = %#x, want sleep_req with reject enable", got)
	}

	// A deep sleep request carries no reject mask and no reject enable.
	r = newSeqRegs()
	slRequestSleep(r, true, wakeMask)
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl1Off]; got != 0 {
		t.Errorf("deep reject mask = %#x, want 0", got)
	}
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl0Off]; got != slSleepReq {
		t.Errorf("deep request cntl0 = %#x, want sleep_req only", got)
	}

	// A light request with no valid wakeup cause cannot enable the reject path.
	r = newSeqRegs()
	slRequestSleep(r, false, foreign)
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl1Off]; got != 0 {
		t.Errorf("reject mask = %#x, want 0 for a foreign-only mask", got)
	}
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl0Off]; got != slSleepReq {
		t.Errorf("request cntl0 = %#x, want sleep_req only", got)
	}
}

func TestSlPMUInterrupts(t *testing.T) {
	r := newSeqRegs()
	raw := slPmuBase + slPmuIntRawOff
	r.words[raw] = slIntReject
	if !slPMURejected(r) || slPMUWoke(r) {
		t.Fatal("reject status decoded wrong")
	}
	r.words[raw] = slIntWakeup
	if slPMURejected(r) || !slPMUWoke(r) {
		t.Fatal("wakeup status decoded wrong")
	}
	r.words[raw] = 0
	if slPMURejected(r) || slPMUWoke(r) {
		t.Fatal("idle status decoded as an interrupt")
	}

	slAckReject(r)
	if got := r.words[slPmuBase+slPmuIntClrOff]; got != slIntReject {
		t.Errorf("ack reject int clr = %#x, want %#x", got, slIntReject)
	}
	if got := r.words[slPmuBase+slPmuSlpWakeupCntl4Off]; got != slRejectCauseClr {
		t.Errorf("ack reject cause clear = %#x, want %#x", got, slRejectCauseClr)
	}
	r.words[slPmuBase+slPmuIntClrOff] = 0
	slAckWake(r)
	if got := r.words[slPmuBase+slPmuIntClrOff]; got != slIntWakeup {
		t.Errorf("ack wake int clr = %#x, want %#x", got, slIntWakeup)
	}
}

func TestSlCalibrateSlowClock(t *testing.T) {
	// 2720 LP ticks over 20 ms is the nominal 136 kHz RC_SLOW rate.
	if got := slCalibrateSlowClock(2720, 20*time.Millisecond); got != 136000 {
		t.Fatalf("calibrated = %d, want 136000", got)
	}
	// 655 XTAL32K ticks over 20 ms -> 32750 (inside the 20..200 kHz band).
	if got := slCalibrateSlowClock(655, 20*time.Millisecond); got != 32750 {
		t.Errorf("calibrated = %d, want 32750", got)
	}
	// Not measurable: no delta, no elapsed time or a backwards clock.
	for _, c := range []struct {
		delta   uint64
		elapsed time.Duration
	}{
		{0, 20 * time.Millisecond},
		{2720, 0},
		{2720, -time.Millisecond},
	} {
		if got := slCalibrateSlowClock(c.delta, c.elapsed); got != slSlowHzNominal {
			t.Errorf("slCalibrateSlowClock(%d, %v) = %d, want the nominal %d",
				c.delta, c.elapsed, got, slSlowHzNominal)
		}
	}
	// Out-of-band results fall back to the nominal value (too slow / too fast).
	if got := slCalibrateSlowClock(1, time.Second); got != slSlowHzNominal {
		t.Errorf("too-slow calibration = %d, want nominal", got)
	}
	if got := slCalibrateSlowClock(300000, time.Second); got != slSlowHzNominal {
		t.Errorf("too-fast calibration = %d, want nominal", got)
	}
}

func TestSlHelpers(t *testing.T) {
	if got := usToSlow(136000, 450); got != 61 {
		t.Errorf("usToSlow = %d, want 61", got)
	}
	if got := usToFast(17500000, 50); got != 875 {
		t.Errorf("usToFast = %d, want 875", got)
	}
	if clampField(10, 0xff) != 10 || clampField(0x1ff, 0xff) != 0xff {
		t.Error("clampField bounds wrong")
	}
	if pick(true, 1, 2) != 1 || pick(false, 1, 2) != 2 {
		t.Error("pick select wrong")
	}
}

func TestSlSetClearBits(t *testing.T) {
	r := newSeqRegs()
	const addr = uintptr(0x1000)
	r.words[addr] = 0x0f
	slSetBits(r, addr, 0xf0)
	if got := r.words[addr]; got != 0xff {
		t.Errorf("slSetBits = %#x, want 0xff", got)
	}
	slClearBits(r, addr, 0x0f)
	if got := r.words[addr]; got != 0xf0 {
		t.Errorf("slClearBits = %#x, want 0xf0", got)
	}
}
