//go:build esp32s31

package sleep

import "testing"

// mspiRegs returns a register map with the S31 PSRAM clock layout the
// speed-mode sync reads: MPLL 400 MHz (fb 19), CPLL 320 MHz (fb 8, ref 1),
// PSRAM_CTRL0 selecting psramSel with coreDiv, both controller bus clock
// words set for busDiv, and the CPU clock tree running at cpuMHz from the
// CPLL.
func mspiRegs(psramSel, coreDiv, busDiv uint32, coreClkEn bool, cpuMHz uint32) *fakeRegs {
	r := newFakeRegs(regUpdate)
	ctrl := psramSel<<slPsramClkSrcSh | (coreDiv-1)<<slPsramCoreDivSh
	if coreClkEn {
		ctrl |= slPsramCoreClkEn
	}
	r.words[slHpSysClkrstBase+slPsramCtrl0Off] = ctrl
	r.words[slLpAonClkBase+slMpllDivOff] = 19 << slMpllFbDivSh
	r.words[slLpAonClkBase+slCpllDivOff] = 8<<slCpllFbDivSh | 1
	bits := psramBusClockBits(busDiv)
	r.words[slPsramMspi0ClkAddr] = bits
	r.words[slPsramMspi1ClkAddr] = bits
	setCPUClockMHz(r, cpuMHz)
	return r
}

// setCPUClockMHz programs the HP_SYS_CLKRST CPU tree: CPLL root (320 MHz)
// divided down to cpuMHz (320, 160, 80 or 53).
func setCPUClockMHz(r *fakeRegs, cpuMHz uint32) {
	r.words[slHpSysClkrstBase] = 1 // soc_clk_sel = CPLL
	r.words[slHpSysClkrstBase+slHpSysClkrstCPUDivOff] = 320/cpuMHz - 1
}

// countingRegs wraps fakeRegs and records every write and paired bus clock
// write so tests can assert the no-op paths and the pair-write binding.
type countingRegs struct {
	*fakeRegs
	writes []uintptr
	pairs  [][2]uint32
}

func (r *countingRegs) write(addr uintptr, v uint32) {
	r.writes = append(r.writes, addr)
	r.fakeRegs.write(addr, v)
}

func (r *countingRegs) setPsramBusClock(b0, b1 uint32) {
	r.pairs = append(r.pairs, [2]uint32{b0, b1})
	r.writes = append(r.writes, slPsramMspi0ClkAddr, slPsramMspi1ClkAddr)
	r.fakeRegs.write(slPsramMspi0ClkAddr, b0)
	r.fakeRegs.write(slPsramMspi1ClkAddr, b1)
}

func newCountingRegs(psramSel, coreDiv, busDiv uint32, coreClkEn bool, cpuMHz uint32) *countingRegs {
	return &countingRegs{fakeRegs: mspiRegs(psramSel, coreDiv, busDiv, coreClkEn, cpuMHz)}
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
		{"fast-200m", 400, 1, 2, 200},
		{"low-20m", 400, 1, 20, 20},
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
// (cpuMHz*4 < psramMHz*3): the 200 MHz PSRAM needs a CPU above 150 MHz.
func TestPsramBelowFreqThreshold(t *testing.T) {
	checks := []struct {
		cpuMHz uint32
		want   bool
	}{
		{40, true},  // parked XTAL
		{53, true},  // slowest CPLL row
		{80, true},  // DFS floor
		{149, true}, // just below 4/3 of 200 MHz
		{150, false},
		{160, false},
		{320, false},
	}
	for _, c := range checks {
		if got := psramBelowFreqThreshold(c.cpuMHz, slPsramConfiguredMHz); got != c.want {
			t.Errorf("psramBelowFreqThreshold(%d, 200) = %v, want %v", c.cpuMHz, got, c.want)
		}
	}
}

// TestS31CpuClockMHz pins the CPU clock tree decode the restore path uses.
func TestS31CpuClockMHz(t *testing.T) {
	checks := []struct {
		name   string
		cpuMHz uint32
		want   uint32
	}{
		{"cpll-320", 320, 320},
		{"cpll-160", 160, 160},
		{"cpll-80", 80, 80},
		{"cpll-53", 53, 53},
	}
	for _, c := range checks {
		r := mspiRegs(1, 1, 2, true, c.cpuMHz)
		if got := s31CpuClockMHz(r); got != c.want {
			t.Errorf("%s: s31CpuClockMHz = %d, want %d", c.name, got, c.want)
		}
	}

	// XTAL root: 40 MHz divided by the CPU divider.
	r := mspiRegs(1, 1, 2, true, 320)
	r.words[slHpSysClkrstBase] = 0 // soc_clk_sel = XTAL
	if got := s31CpuClockMHz(r); got != 40 {
		t.Errorf("xtal root: s31CpuClockMHz = %d, want 40", got)
	}

	// Unknown root source (RC_FAST) and fractional dividers decode as 0.
	r.words[slHpSysClkrstBase] = 2
	if got := s31CpuClockMHz(r); got != 0 {
		t.Errorf("RC_FAST root: s31CpuClockMHz = %d, want 0", got)
	}
	r = mspiRegs(1, 1, 2, true, 320)
	r.words[slHpSysClkrstBase+slHpSysClkrstCPUDivOff] = 1 << 8 // fractional num
	if got := s31CpuClockMHz(r); got != 0 {
		t.Errorf("fractional divider: s31CpuClockMHz = %d, want 0", got)
	}

	// A CPLL with a zero ref divider decodes as 0.
	r = mspiRegs(1, 1, 2, true, 320)
	r.words[slLpAonClkBase+slCpllDivOff] = 8 << slCpllFbDivSh
	if got := s31CpuClockMHz(r); got != 0 {
		t.Errorf("cpll ref 0: s31CpuClockMHz = %d, want 0", got)
	}
}

// TestS31MspiSpeedParkCycle pins the light-sleep park sequence for the
// 200 MHz PSRAM: the sync lowers both bus clocks to 20 MHz before the park
// and puts the 200 MHz divider back after the CPU tree is restored.
func TestS31MspiSpeedParkCycle(t *testing.T) {
	r := mspiRegs(1, 1, 2, true, 320)
	high := psramBusClockBits(400 / 1 / slPsramConfiguredMHz) // div 2
	low := psramBusClockBits(400 / 1 / slPsramLowSpeedMHz)    // div 20
	if r.words[slPsramMspi0ClkAddr] != high {
		t.Fatalf("fixture bus clock = %#x, want %#x", r.words[slPsramMspi0ClkAddr], high)
	}

	var m s31MspiSpeed
	m.enterLowSpeed(r, slPsramXtalMHz)
	if r.words[slPsramMspi0ClkAddr] != low || r.words[slPsramMspi1ClkAddr] != low {
		t.Fatalf("low-speed bus clock = %#x/%#x, want %#x",
			r.words[slPsramMspi0ClkAddr], r.words[slPsramMspi1ClkAddr], low)
	}

	m.exitLowSpeed(r) // CPU tree restored to 320 MHz
	if r.words[slPsramMspi0ClkAddr] != high || r.words[slPsramMspi1ClkAddr] != high {
		t.Fatalf("restored bus clock = %#x/%#x, want %#x",
			r.words[slPsramMspi0ClkAddr], r.words[slPsramMspi1ClkAddr], high)
	}

	// Already at the configured speed: exit is a no-op.
	cr := newCountingRegs(1, 1, 2, true, 320)
	m.exitLowSpeed(cr)
	if len(cr.writes) != 0 {
		t.Fatalf("exit at the configured speed wrote %#x", cr.writes)
	}
}

// TestS31MspiSpeedThresholds pins which target CPU frequencies lower the
// 200 MHz PSRAM bus and which leave it alone.
func TestS31MspiSpeedThresholds(t *testing.T) {
	low := psramBusClockBits(400 / 1 / slPsramLowSpeedMHz)
	high := psramBusClockBits(400 / 1 / slPsramConfiguredMHz)
	for _, tc := range []struct {
		cpuMHz uint32
		slow   bool
	}{
		{320, false},
		{160, false},
		{150, false}, // boundary: 150*4 == 200*3 is allowed
		{149, true},
		{80, true},
		{53, true},
		{40, true},
	} {
		r := newCountingRegs(1, 1, 2, true, 320)
		var m s31MspiSpeed
		m.enterLowSpeed(r, tc.cpuMHz)
		want := high
		if tc.slow {
			want = low
		}
		if got := r.words[slPsramMspi0ClkAddr]; got != want {
			t.Errorf("enterLowSpeed(%d): bus clock = %#x, want %#x", tc.cpuMHz, got, want)
		}
		if tc.slow && len(r.pairs) != 1 {
			t.Errorf("enterLowSpeed(%d): pair writes = %d, want 1", tc.cpuMHz, len(r.pairs))
		}
		if !tc.slow && len(r.writes) != 0 {
			t.Errorf("enterLowSpeed(%d) wrote %#x, want no write", tc.cpuMHz, r.writes)
		}
	}
}

// TestS31MspiSpeedAlreadyLow pins the interleaving of a DFS low step and the
// light-sleep park: an already lowered bus is not rewritten on the way down,
// and the restore waits for a CPU clock that can support 200 MHz.
func TestS31MspiSpeedAlreadyLow(t *testing.T) {
	r := newCountingRegs(1, 1, 20, true, 80) // CPU at 80 MHz, bus at 20 MHz
	var m s31MspiSpeed
	m.enterLowSpeed(r, slPsramXtalMHz) // park at 40 MHz: already low
	if len(r.writes) != 0 {
		t.Fatalf("park with an already low bus wrote %#x", r.writes)
	}
	m.exitLowSpeed(r) // CPU restored to 80 MHz: still below the threshold
	if len(r.writes) != 0 {
		t.Fatalf("exit at 80 MHz wrote %#x", r.writes)
	}
	if r.words[slPsramMspi0ClkAddr] != psramBusClockBits(20) {
		t.Fatalf("bus clock changed at 80 MHz: %#x", r.words[slPsramMspi0ClkAddr])
	}
	// Once the CPU is back at 320 MHz the restore raises the bus again.
	setCPUClockMHz(r.fakeRegs, 320)
	m.exitLowSpeed(r)
	if got, want := r.words[slPsramMspi0ClkAddr], psramBusClockBits(2); got != want {
		t.Fatalf("exit at 320 MHz: bus clock = %#x, want %#x", got, want)
	}
	if len(r.pairs) != 1 || r.pairs[0] != [2]uint32{psramBusClockBits(2), psramBusClockBits(2)} {
		t.Fatalf("restore pair writes = %#x, want one pair at the 200 MHz divider", r.pairs)
	}
}

// TestS31MspiSpeedDFSCycle drives a full DFS walk (320 -> 80 -> 320 -> 160
// -> 80 -> 160 -> 320) through the same before/after calls programCPUFreq
// makes, checking the bus clock after every step.
func TestS31MspiSpeedDFSCycle(t *testing.T) {
	r := newCountingRegs(1, 1, 2, true, 320)
	high := psramBusClockBits(2)
	low := psramBusClockBits(20)
	var m s31MspiSpeed

	step := func(from, to uint32, wantBus uint32) {
		t.Helper()
		m.enterLowSpeed(r, to) // before: CPU still at `from`
		setCPUClockMHz(r.fakeRegs, to)
		m.exitLowSpeed(r) // after: CPU tree is at `to`
		if got := r.words[slPsramMspi0ClkAddr]; got != wantBus {
			t.Fatalf("DFS %d -> %d: bus clock = %#x, want %#x", from, to, got, wantBus)
		}
		if got := r.words[slPsramMspi1ClkAddr]; got != wantBus {
			t.Fatalf("DFS %d -> %d: MSPI1 clock = %#x, want %#x", from, to, got, wantBus)
		}
	}
	step(320, 80, low)
	step(80, 320, high)
	step(320, 160, high)
	step(160, 80, low)
	step(80, 160, high)
	step(160, 320, high)
	step(320, 53, low)
	step(53, 320, high)
}

// TestS31MspiSpeedSkips pins the cases where the sync must not touch the
// bus clock: a gated PSRAM core clock, an unknown PSRAM source, an XTAL
// PSRAM source, and a CPU tree the sync cannot decode on the restore path.
func TestS31MspiSpeedSkips(t *testing.T) {
	var m s31MspiSpeed

	r := newCountingRegs(1, 1, 2, false, 320) // core clock gated
	m.enterLowSpeed(r, 40)
	m.exitLowSpeed(r)
	if len(r.writes) != 0 {
		t.Errorf("gated core clock: wrote %#x", r.writes)
	}

	r = newCountingRegs(3, 1, 2, true, 320) // unknown PSRAM source selector
	m.enterLowSpeed(r, 40)
	m.exitLowSpeed(r)
	if len(r.writes) != 0 {
		t.Errorf("unknown source: wrote %#x", r.writes)
	}

	r = newCountingRegs(0, 1, 1, true, 320) // PSRAM source is the 40 MHz XTAL
	m.enterLowSpeed(r, 40)
	if len(r.writes) != 0 {
		t.Errorf("XTAL PSRAM source: wrote %#x", r.writes)
	}

	r = newCountingRegs(1, 1, 20, true, 320) // bus lowered by DFS, CPU tree unknown
	r.words[slHpSysClkrstBase] = 2           // RC_FAST root
	m.exitLowSpeed(r)
	if len(r.writes) != 0 {
		t.Errorf("unknown CPU source: wrote %#x", r.writes)
	}
}

// TestS31MspiSpeedExitNonIntegralSourceSkips pins the restore guard: a
// PSRAM source that cannot produce 200 MHz exactly must not be raised to an
// undivided source (for example 320 MHz CPLL -> CLK_EQU_SYSCLK).
func TestS31MspiSpeedExitNonIntegralSourceSkips(t *testing.T) {
	r := newCountingRegs(2, 1, 20, true, 320) // CPLL 320 MHz PSRAM source
	low := r.words[slPsramMspi0ClkAddr]
	var m s31MspiSpeed
	m.exitLowSpeed(r)
	if len(r.writes) != 0 {
		t.Fatalf("non-integral source wrote %#x, want no write", r.writes)
	}
	if r.words[slPsramMspi0ClkAddr] != low {
		t.Fatalf("non-integral source bus clock = %#x, want unchanged %#x",
			r.words[slPsramMspi0ClkAddr], low)
	}
}

// TestS31MspiSpeedPairWrite pins the cache-safe binding: a register window
// implementing setPsramBusClock gets one pair call for both controllers, not
// two single register writes.
func TestS31MspiSpeedPairWrite(t *testing.T) {
	r := newCountingRegs(1, 1, 2, true, 320)
	var m s31MspiSpeed
	m.enterLowSpeed(r, 40)
	low := psramBusClockBits(20)
	if len(r.pairs) != 1 || r.pairs[0] != [2]uint32{low, low} {
		t.Fatalf("enter pair writes = %#x, want [[%#x %#x]]", r.pairs, low, low)
	}
	if len(r.writes) != 2 {
		t.Fatalf("enter writes = %#x, want only the two bus clock addresses", r.writes)
	}
	m.exitLowSpeed(r)
	high := psramBusClockBits(2)
	if len(r.pairs) != 2 || r.pairs[1] != [2]uint32{high, high} {
		t.Fatalf("exit pair writes = %#x, want second pair [%#x %#x]", r.pairs, high, high)
	}
}

// exportedMspiReg is a sleep.MspiReg over the counting fake: the exported
// interface pkg/esp/pm hands to the sync.
type exportedMspiReg struct{ *countingRegs }

func (r exportedMspiReg) Read32(addr uintptr) uint32     { return r.read(addr) }
func (r exportedMspiReg) Write32(addr uintptr, v uint32) { r.write(addr, v) }
func (r exportedMspiReg) SetPsramBusClock(b0, b1 uint32) { r.setPsramBusClock(b0, b1) }

// TestMspiSpeedExported pins the exported before/after entry points
// pkg/esp/pm calls around the CPU frequency switch.
func TestMspiSpeedExported(t *testing.T) {
	r := newCountingRegs(1, 1, 2, true, 320)
	reg := exportedMspiReg{r}
	low := psramBusClockBits(20)
	high := psramBusClockBits(2)

	MspiSpeedBeforeCPUFreq(reg, 80)
	if r.words[slPsramMspi0ClkAddr] != low || len(r.pairs) != 1 {
		t.Fatalf("BeforeCPUFreq(80): bus=%#x pairs=%d, want %#x/1",
			r.words[slPsramMspi0ClkAddr], len(r.pairs), low)
	}
	setCPUClockMHz(r.fakeRegs, 80)
	MspiSpeedAfterCPUFreq(reg)
	if r.words[slPsramMspi0ClkAddr] != low || len(r.pairs) != 1 {
		t.Fatalf("AfterCPUFreq at 80 MHz changed the bus: %#x pairs=%d",
			r.words[slPsramMspi0ClkAddr], len(r.pairs))
	}

	MspiSpeedBeforeCPUFreq(reg, 320)
	setCPUClockMHz(r.fakeRegs, 320)
	MspiSpeedAfterCPUFreq(reg)
	if r.words[slPsramMspi0ClkAddr] != high || len(r.pairs) != 2 {
		t.Fatalf("AfterCPUFreq at 320 MHz: bus=%#x pairs=%d, want %#x/2",
			r.words[slPsramMspi0ClkAddr], len(r.pairs), high)
	}
}
