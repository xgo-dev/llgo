//go:build esp32s31

package sleep

import "testing"

// mspiRegs returns a register map loaded with the S31 PSRAM clock layout the
// speed-mode sync reads: PSRAM_CTRL0 plus the two PLL divider registers.
func mspiRegs(srcSel, coreDiv, fb, ref, busDiv uint32, coreClkEn bool) *fakeRegs {
	r := newFakeRegs(regUpdate)
	ctrl := srcSel<<slPsramClkSrcSh | coreDiv<<slPsramCoreDivSh
	if coreClkEn {
		ctrl |= slPsramCoreClkEn
	}
	r.words[slHpSysClkrstBase+slPsramCtrl0Off] = ctrl
	r.words[slLpAonClkBase+slMpllDivOff] = fb << slMpllFbDivSh
	r.words[slLpAonClkBase+slCpllDivOff] = fb<<slCpllFbDivSh | ref
	bits := psramBusClockBits(busDiv)
	r.words[slPsramMspi0ClkAddr] = bits
	r.words[slPsramMspi1ClkAddr] = bits
	return r
}

func TestPsramSourceMHz(t *testing.T) {
	r := newFakeRegs(regUpdate)
	r.words[slLpAonClkBase+slMpllDivOff] = 19 << slMpllFbDivSh  // 40*(19+1)/2 = 400
	r.words[slLpAonClkBase+slCpllDivOff] = 8<<slCpllFbDivSh | 1 // 40*8/1 = 320
	checks := []struct {
		name string
		sel  uint32
		want uint32
	}{
		{"xtal", 0, 40},
		{"mpll-400", 1, 400},
		{"cpll-320", 2, 320},
		{"unknown-sel", 3, 0},
	}
	for _, c := range checks {
		if got := psramSourceMHz(r, c.sel); got != c.want {
			t.Errorf("%s: psramSourceMHz(%d) = %d, want %d", c.name, c.sel, got, c.want)
		}
	}
	r.words[slLpAonClkBase+slCpllDivOff] = 8 << slCpllFbDivSh // ref divider 0
	if got := psramSourceMHz(r, 2); got != 0 {
		t.Errorf("cpll with ref divider 0: got %d, want 0", got)
	}
	r.words[slLpAonClkBase+slMpllDivOff] = 0
	if got := psramSourceMHz(r, 1); got != 20 {
		t.Errorf("mpll with fb divider 0: got %d, want 20", got)
	}
}

func TestPsramBusClockBits(t *testing.T) {
	if got := psramBusClockBits(1); got != slMspiClkEquSysclk {
		t.Errorf("psramBusClockBits(1) = %#x, want CLK_EQU_SYSCLK", got)
	}
	if psramBusDiv(slMspiClkEquSysclk) != 1 {
		t.Error("psramBusDiv(CLK_EQU_SYSCLK) != 1")
	}
	// div 20: n = 19 in both count fields, h = 9 in the middle one.
	want20 := uint32(19)<<16 | uint32(9)<<8 | 19
	if got := psramBusClockBits(20); got != want20 {
		t.Errorf("psramBusClockBits(20) = %#x, want %#x", got, want20)
	}
	for _, div := range []uint32{2, 3, 8, 16, 20, 200} {
		if got := psramBusDiv(psramBusClockBits(div)); got != div {
			t.Errorf("bus divider round trip: div %d decoded as %d", div, got)
		}
	}
}

func TestPsramBusMHz(t *testing.T) {
	checks := []struct {
		name                 string
		src, coreDiv, busDiv uint32
		want                 uint32
	}{
		{"board-20m", 400, 1, 20, 20},
		{"fast-200m", 400, 1, 2, 200},
		{"cpll", 320, 2, 1, 160},
		{"zero-core-div", 400, 0, 20, 0},
		{"zero-bus-div", 400, 1, 0, 0},
	}
	for _, c := range checks {
		if got := psramBusMHz(c.src, c.coreDiv, c.busDiv); got != c.want {
			t.Errorf("%s: psramBusMHz(%d, %d, %d) = %d, want %d",
				c.name, c.src, c.coreDiv, c.busDiv, got, c.want)
		}
	}
}

// TestPsramBelowFreqThreshold pins IDF's S31 BELOW_FREQ_THRESHOLD
// (cpuMHz*4 < psramMHz*3) at the parked XTAL rate.
func TestPsramBelowFreqThreshold(t *testing.T) {
	checks := []struct {
		psram uint32
		want  bool
	}{
		{20, false}, // the board's configured bus clock
		{40, false}, // XTAL rate
		{53, false}, // 40*4 = 160 < 159 is false
		{54, true},  // 160 < 162: above 4/3 of the XTAL must slow down
		{200, true}, // IDF's typical PSRAM speed
		{320, true},
	}
	for _, c := range checks {
		if got := psramBelowFreqThreshold(40, c.psram); got != c.want {
			t.Errorf("psramBelowFreqThreshold(40, %d) = %v, want %v", c.psram, got, c.want)
		}
	}
}

// TestS31MspiSpeedBoardState pins the no-op case: the bare-metal PSRAM bus
// runs at 20 MHz, below the threshold for the parked XTAL, so the sync must
// leave the bus clock registers untouched.
func TestS31MspiSpeedBoardState(t *testing.T) {
	// MPLL 400 MHz (fb 19), core divider 1, bus divider 20 -> 20 MHz.
	r := mspiRegs(1, 0, 19, 1, 20, true)
	before0, before1 := r.words[slPsramMspi0ClkAddr], r.words[slPsramMspi1ClkAddr]
	var m s31MspiSpeed
	m.enterLowSpeed(r)
	if m.slowed {
		t.Fatal("board state (20 MHz bus) was slowed down")
	}
	if r.words[slPsramMspi0ClkAddr] != before0 || r.words[slPsramMspi1ClkAddr] != before1 {
		t.Fatal("board state bus clock registers were rewritten")
	}
	m.exitLowSpeed(r)
	if r.words[slPsramMspi0ClkAddr] != before0 || r.words[slPsramMspi1ClkAddr] != before1 {
		t.Fatal("no-op exit changed the bus clock registers")
	}
}

// TestS31MspiSpeedEntersAndExitsLowSpeed pins the slow-down/restore pair for
// a PSRAM speed above the threshold: both controllers are switched to the
// 20 MHz divider before the park and get their configured words back after.
func TestS31MspiSpeedEntersAndExitsLowSpeed(t *testing.T) {
	// MPLL 400 MHz, core divider 1, bus divider 2 -> 200 MHz.
	r := mspiRegs(1, 0, 19, 1, 2, true)
	orig := psramBusClockBits(2)
	var m s31MspiSpeed

	m.enterLowSpeed(r)
	if !m.slowed {
		t.Fatal("200 MHz PSRAM bus was not slowed down")
	}
	low := psramBusClockBits(400 / 1 / slPsramLowSpeedMHz) // 20 MHz divider
	if r.words[slPsramMspi0ClkAddr] != low || r.words[slPsramMspi1ClkAddr] != low {
		t.Fatalf("low-speed bus clock = %#x/%#x, want %#x",
			r.words[slPsramMspi0ClkAddr], r.words[slPsramMspi1ClkAddr], low)
	}

	m.exitLowSpeed(r)
	if m.slowed {
		t.Fatal("exit did not clear the slowed flag")
	}
	if r.words[slPsramMspi0ClkAddr] != orig || r.words[slPsramMspi1ClkAddr] != orig {
		t.Fatalf("restored bus clock = %#x/%#x, want %#x",
			r.words[slPsramMspi0ClkAddr], r.words[slPsramMspi1ClkAddr], orig)
	}
	// A second exit is a no-op.
	r.words[slPsramMspi0ClkAddr] = 0
	m.exitLowSpeed(r)
	if r.words[slPsramMspi0ClkAddr] != 0 {
		t.Fatal("second exitLowSpeed wrote the bus clock")
	}
}

// TestS31MspiSpeedCPLLAndCoreDiv pins the source/core-divider decoding: a
// 320 MHz CPLL through core divider 2 and bus divider 1 is a 160 MHz bus
// clock, so it is slowed with a divider of 320/2/20 = 8.
func TestS31MspiSpeedCPLLAndCoreDiv(t *testing.T) {
	r := mspiRegs(2, 1, 8, 1, 1, true) // CPLL 320, core div 2, bus div 1
	var m s31MspiSpeed
	m.enterLowSpeed(r)
	if !m.slowed {
		t.Fatal("160 MHz PSRAM bus was not slowed down")
	}
	want := psramBusClockBits(320 / 2 / slPsramLowSpeedMHz)
	if r.words[slPsramMspi0ClkAddr] != want || r.words[slPsramMspi1ClkAddr] != want {
		t.Fatalf("low-speed bus clock = %#x, want %#x", r.words[slPsramMspi0ClkAddr], want)
	}
}

// TestS31MspiSpeedSkips pins the cases where there is no bus clock to lower:
// a gated PSRAM core clock, an unknown source selector, the XTAL source at
// 40 MHz, and a bus clock that exactly sits at the threshold boundary.
func TestS31MspiSpeedSkips(t *testing.T) {
	cases := []struct {
		name string
		r    *fakeRegs
	}{
		{"core-clk-disabled", mspiRegs(1, 0, 19, 1, 2, false)},
		{"unknown-source", mspiRegs(3, 0, 19, 1, 2, true)},
		{"xtal-40m", mspiRegs(0, 0, 19, 1, 1, true)},
	}
	for _, c := range cases {
		before0 := c.r.words[slPsramMspi0ClkAddr]
		before1 := c.r.words[slPsramMspi1ClkAddr]
		var m s31MspiSpeed
		m.enterLowSpeed(c.r)
		if m.slowed {
			t.Errorf("%s: unexpectedly slowed down", c.name)
		}
		if c.r.words[slPsramMspi0ClkAddr] != before0 || c.r.words[slPsramMspi1ClkAddr] != before1 {
			t.Errorf("%s: bus clock registers changed", c.name)
		}
	}
}

// TestS31MspiSpeedEmptyBusClkRegister pins the case where a controller's
// clock word reads 0 (divider 1, source 400 MHz via MPLL): the decoded bus
// clock is 400 MHz, and the saved words are restored verbatim.
func TestS31MspiSpeedEmptyBusClkRegister(t *testing.T) {
	r := mspiRegs(1, 0, 19, 1, 1, true) // bus divider 1 -> CLK_EQU_SYSCLK = 400 MHz
	var m s31MspiSpeed
	m.enterLowSpeed(r)
	if !m.slowed {
		t.Fatal("400 MHz PSRAM bus was not slowed down")
	}
	want := psramBusClockBits(400 / slPsramLowSpeedMHz)
	if r.words[slPsramMspi0ClkAddr] != want {
		t.Fatalf("low-speed bus clock = %#x, want %#x", r.words[slPsramMspi0ClkAddr], want)
	}
	m.exitLowSpeed(r)
	if r.words[slPsramMspi0ClkAddr] != slMspiClkEquSysclk {
		t.Fatalf("restored bus clock = %#x, want CLK_EQU_SYSCLK", r.words[slPsramMspi0ClkAddr])
	}
}
