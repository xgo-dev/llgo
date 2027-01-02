//go:build esp32s3

// Host tests for the ESP32-S3 clock table (clock_esp32s3.go), the register
// sequence (pm_regs_esp32s3.go) and the policy layer as seen through the S3
// frequency set. The register window is a plain word map, so the selector
// writes, the PLL precondition and the ordering are pinned without hardware.
package pm

import "testing"

// fakeRegsS3 is a plain word map standing in for the SYSTEM register window.
type fakeRegsS3 struct {
	words map[uintptr]uint32
	ops   int
}

func newFakeRegsS3() *fakeRegsS3 { return &fakeRegsS3{words: map[uintptr]uint32{}} }

func (r *fakeRegsS3) read(addr uintptr) uint32 { return r.words[addr] }
func (r *fakeRegsS3) write(addr uintptr, v uint32) {
	r.ops++
	r.words[addr] = v
}

func TestS3DividerTable(t *testing.T) {
	rows := []struct {
		mhz  int
		want dividerSet
		apb  int
	}{
		{Freq240MHz, dividerSet{cpuPeriodSel: 2}, 800},
		{Freq160MHz, dividerSet{cpuPeriodSel: 1}, 800},
		{Freq80MHz, dividerSet{cpuPeriodSel: 0}, 800},
	}
	for _, r := range rows {
		got, ok := dividerFor(r.mhz)
		if !ok || got != r.want {
			t.Fatalf("dividerFor(%d) = %+v, %v; want %+v", r.mhz, got, ok, r.want)
		}
		if got := apbFreqTenths(r.mhz); got != r.apb {
			t.Fatalf("apbFreqTenths(%d) = %d, want %d", r.mhz, got, r.apb)
		}
	}
	for _, mhz := range []int{-1, 0, 40, 53, 100, 320, 321} {
		if _, ok := dividerFor(mhz); ok {
			t.Fatalf("dividerFor(%d) accepted a frequency outside the table", mhz)
		}
		if got := apbFreqTenths(mhz); got != 0 {
			t.Fatalf("apbFreqTenths(%d) = %d, want 0", mhz, got)
		}
	}
	if Freq240MHz != 240 || Freq160MHz != 160 || Freq80MHz != 80 {
		t.Fatalf("S3 frequency constants = %d/%d/%d", Freq240MHz, Freq160MHz, Freq80MHz)
	}
}

func TestS3SelectFreq(t *testing.T) {
	// Every S3 row runs APB at 80 MHz, so APBFreqMax picks the lowest
	// frequency in the configured range.
	cases := []struct {
		min, max int
		cpu, apb bool
		want     int
	}{
		{Freq80MHz, Freq240MHz, false, false, Freq80MHz},
		{Freq80MHz, Freq240MHz, true, false, Freq240MHz},
		{Freq80MHz, Freq240MHz, true, true, Freq240MHz},
		{Freq80MHz, Freq240MHz, false, true, Freq80MHz},
		{Freq80MHz, Freq160MHz, false, false, Freq80MHz},
		{Freq80MHz, Freq160MHz, true, false, Freq160MHz},
		{Freq80MHz, Freq160MHz, false, true, Freq80MHz},
		{Freq160MHz, Freq240MHz, false, false, Freq160MHz},
		{Freq160MHz, Freq240MHz, true, false, Freq240MHz},
		{Freq160MHz, Freq240MHz, false, true, Freq160MHz},
		{Freq240MHz, Freq240MHz, false, true, Freq240MHz},
		{Freq80MHz, Freq80MHz, false, false, Freq80MHz},
		{Freq80MHz, Freq80MHz, true, false, Freq80MHz},
	}
	for _, c := range cases {
		cfg := Config{MaxFreqMHz: c.max, MinFreqMHz: c.min}
		if got := selectFreq(cfg, c.cpu, c.apb); got != c.want {
			t.Fatalf("selectFreq(min=%d max=%d cpu=%v apb=%v) = %d, want %d",
				c.min, c.max, c.cpu, c.apb, got, c.want)
		}
	}
	for _, c := range []struct{ min, max, want int }{
		{Freq80MHz, Freq240MHz, Freq80MHz},
		{Freq80MHz, Freq160MHz, Freq80MHz},
		{Freq160MHz, Freq240MHz, Freq160MHz},
		{Freq240MHz, Freq240MHz, Freq240MHz},
	} {
		if got := apbMaxFreq(c.min, c.max); got != c.want {
			t.Fatalf("apbMaxFreq(%d, %d) = %d, want %d", c.min, c.max, got, c.want)
		}
	}
}

// pll480Regs returns a SYSTEM window whose PLL_FREQ_SEL selects the 480 MHz
// BBPLL, the state the boot code leaves behind.
func pll480Regs() *fakeRegsS3 {
	r := newFakeRegsS3()
	r.words[regS3CpuPerConf] = s3PllFreqSel480 // CPUPERIOD_SEL 0 (80 MHz) reset
	return r
}

func TestS3ProgramCPUFreq(t *testing.T) {
	for _, c := range []struct {
		mhz int
		sel uint32
	}{
		{Freq240MHz, 2},
		{Freq160MHz, 1},
		{Freq80MHz, 0},
	} {
		reg := pll480Regs()
		// Start from 240 MHz selected to prove the selector is overwritten.
		reg.words[regS3CpuPerConf] = s3PllFreqSel480 | 2
		// Pre-divider at 7 and clock source not PLL: both must be fixed.
		reg.words[regS3SysClkConf] = 7 | (2 << s3SocClkSelSh)

		var gotMHz []uint32
		rc := programCPUFreq(reg, c.mhz, func(mhz uint32) { gotMHz = append(gotMHz, mhz) })
		if rc != 0 {
			t.Fatalf("programCPUFreq(%d) = %#x", c.mhz, rc)
		}
		if len(gotMHz) != 1 || gotMHz[0] != uint32(c.mhz) {
			t.Fatalf("programCPUFreq(%d) romUpdate got %v", c.mhz, gotMHz)
		}
		if v := reg.words[regS3CpuPerConf]; v&s3CpuPeriodSelMsk != c.sel {
			t.Fatalf("programCPUFreq(%d) CPUPERIOD_SEL = %d, want %d", c.mhz, v&s3CpuPeriodSelMsk, c.sel)
		} else if v&s3PllFreqSelMsk != s3PllFreqSel480 {
			t.Fatalf("programCPUFreq(%d) touched PLL_FREQ_SEL: %#x", c.mhz, v)
		}
		if v := reg.words[regS3SysClkConf]; v&s3PreDivCntMsk != 0 {
			t.Fatalf("programCPUFreq(%d) PRE_DIV_CNT = %#x, want 0", c.mhz, v&s3PreDivCntMsk)
		} else if (v&s3SocClkSelMsk)>>s3SocClkSelSh != s3SocClkSelPLL {
			t.Fatalf("programCPUFreq(%d) SOC_CLK_SEL = %d, want PLL", c.mhz, (v&s3SocClkSelMsk)>>s3SocClkSelSh)
		}
	}

	// A nil romUpdate is allowed (the register write still happens).
	reg := pll480Regs()
	if rc := programCPUFreq(reg, Freq160MHz, nil); rc != 0 {
		t.Fatalf("programCPUFreq(nil rom) = %#x", rc)
	}
}

func TestS3ProgramCPUFreqRefusals(t *testing.T) {
	reg := pll480Regs()
	if rc := programCPUFreq(reg, 320, func(uint32) { t.Fatal("romUpdate on refused freq") }); rc != errInvalidFreq {
		t.Fatalf("programCPUFreq(320) = %#x, want errInvalidFreq", rc)
	}
	if reg.ops != 0 {
		t.Fatalf("refused frequency wrote %d registers", reg.ops)
	}

	// PLL_FREQ_SEL = 0 selects the 320 MHz PLL: the S3 table is computed for
	// 480 MHz and the switch must be refused before touching any register.
	reg = newFakeRegsS3()
	if rc := programCPUFreq(reg, Freq240MHz, func(uint32) { t.Fatal("romUpdate on PLL refusal") }); rc != errPLLNot480 {
		t.Fatalf("programCPUFreq(PLL 320) = %#x, want errPLLNot480", rc)
	}
	if reg.ops != 0 {
		t.Fatalf("PLL refusal wrote %d registers", reg.ops)
	}
	// A register write setting CPUPERIOD_SEL without PLL_FREQ_SEL also fails.
	reg.words[regS3CpuPerConf] = 2
	if rc := programCPUFreq(reg, Freq160MHz, nil); rc != errPLLNot480 {
		t.Fatalf("programCPUFreq(PLL 320, sel 2) = %#x, want errPLLNot480", rc)
	}
}

func TestS3ConfigureAndLockPolicy(t *testing.T) {
	f := &fakeBackendPolicy{}
	useBackendPolicy(t, f)

	// Before Configure the package never touches the clock.
	lk, err := NewLock(CPUFreqMax, "wifi")
	if err != nil {
		t.Fatalf("NewLock = %v", err)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire before Configure = %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("Acquire before Configure reached the backend: %v", f.calls)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("Release = %v", err)
	}

	if err := Configure(Config{MaxFreqMHz: Freq240MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	if len(f.calls) != 1 || f.calls[0] != Freq80MHz {
		t.Fatalf("Configure calls = %v, want [80]", f.calls)
	}

	// Holding CPUFreqMax raises the core to MaxFreqMHz.
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire = %v", err)
	}
	if len(f.calls) != 2 || f.calls[1] != Freq240MHz {
		t.Fatalf("Acquire calls = %v, want [..., 240]", f.calls)
	}
	// A second reference on the same lock does not switch again.
	if err := lk.Acquire(); err != nil {
		t.Fatalf("second Acquire = %v", err)
	}
	if lk.Count() != 2 || len(f.calls) != 2 {
		t.Fatalf("second Acquire: count=%d calls=%v", lk.Count(), f.calls)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("Release 1 = %v", err)
	}
	if len(f.calls) != 2 {
		t.Fatalf("Release 1 switched: %v", f.calls)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("Release 2 = %v", err)
	}
	if len(f.calls) != 3 || f.calls[2] != Freq80MHz {
		t.Fatalf("Release 2 calls = %v, want [..., 80]", f.calls)
	}

	// APBFreqMax selects the lowest APB-maximal row in the range: 80 MHz.
	apb, err := NewLock(APBFreqMax, "spi")
	if err != nil {
		t.Fatalf("NewLock(APBFreqMax) = %v", err)
	}
	if err := apb.Acquire(); err != nil {
		t.Fatalf("apb Acquire = %v", err)
	}
	if len(f.calls) != 3 {
		t.Fatalf("APBFreqMax at the selected frequency switched anyway: %v", f.calls)
	}
	if err := apb.Release(); err != nil {
		t.Fatalf("apb Release = %v", err)
	}

	// Configure in the {160,240} range, then APBFreqMax and CPUFreqMax
	// overlap: CPUFreqMax wins, and dropping it returns to 160.
	if err := Configure(Config{MaxFreqMHz: Freq240MHz, MinFreqMHz: Freq160MHz}); err != nil {
		t.Fatalf("Configure 160..240 = %v", err)
	}
	if len(f.calls) != 4 || f.calls[3] != Freq160MHz {
		t.Fatalf("Configure 160..240 calls = %v", f.calls)
	}
	if err := apb.Acquire(); err != nil {
		t.Fatalf("apb Acquire 2 = %v", err)
	}
	if len(f.calls) != 4 {
		t.Fatalf("APBFreqMax switched: %v", f.calls)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("lk Acquire 3 = %v", err)
	}
	if len(f.calls) != 5 || f.calls[4] != Freq240MHz {
		t.Fatalf("CPUFreqMax did not win: %v", f.calls)
	}
	if err := apb.Release(); err != nil {
		t.Fatalf("apb Release 2 = %v", err)
	}
	if len(f.calls) != 5 {
		t.Fatalf("apb Release switched while CPUFreqMax held: %v", f.calls)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("lk Release 3 = %v", err)
	}
	if len(f.calls) != 6 || f.calls[5] != Freq160MHz {
		t.Fatalf("policy target after release = %v, want 160", f.calls)
	}

	// A second Configure at the current selection is a no-op.
	if err := Configure(Config{MaxFreqMHz: Freq240MHz, MinFreqMHz: Freq160MHz}); err != nil {
		t.Fatalf("repeat Configure = %v", err)
	}
	if len(f.calls) != 6 {
		t.Fatalf("repeat Configure switched: %v", f.calls)
	}

	st := GetStats()
	want := Stats{Configured: true, MaxFreqMHz: Freq240MHz, MinFreqMHz: Freq160MHz, FreqMHz: Freq160MHz, Switches: 6}
	if st != want {
		t.Fatalf("Stats = %+v, want %+v", st, want)
	}
}

func TestS3ConfigureValidation(t *testing.T) { testPolicyConfigureValidation(t) }

func TestS3SetCPUFreq(t *testing.T) { testPolicySetCPUFreq(t, Freq240MHz) }

func TestS3RollbackOnBackendFailure(t *testing.T) {
	testPolicyRollbackOnBackendFailure(t, Freq240MHz)
}

func TestS3StubBackendIsHonest(t *testing.T) {
	testPolicyStubBackendIsHonest(t, Freq240MHz)
}

func TestS3ErrOfMapping(t *testing.T) { testPolicyErrOfMapping(t) }

func TestS3LightSleepPolicy(t *testing.T) {
	testPolicyLightSleepPolicy(t, Freq240MHz)
}

func TestS3HoldReleaseNoLightSleep(t *testing.T) {
	testPolicyHoldReleaseNoLightSleep(t, Freq240MHz)
}

func TestS3StatsAndDumpLocks(t *testing.T) {
	testPolicyStatsAndDumpLocks(t, Freq240MHz)
}

func TestS3SleepTicksToClockTicks(t *testing.T) { testPolicySleepTicksToClockTicks(t) }
