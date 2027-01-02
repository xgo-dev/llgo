//go:build esp32c3

// Host tests for the ESP32-C3 pm policy layer (same policy state machine as
// the S31/S3 tests, over the C3 80/160 MHz clock rows). The register/clock
// table itself is covered by pm_c3_test.go.
package pm

import "testing"

func TestC3PolicySelectFreq(t *testing.T) {
	cases := []struct {
		min, max int
		cpu, apb bool
		want     int
	}{
		{Freq80MHz, Freq160MHz, false, false, Freq80MHz},
		{Freq80MHz, Freq160MHz, true, false, Freq160MHz},
		{Freq80MHz, Freq160MHz, true, true, Freq160MHz},
		{Freq80MHz, Freq160MHz, false, true, Freq80MHz},
		{Freq80MHz, Freq80MHz, false, false, Freq80MHz},
		{Freq160MHz, Freq160MHz, false, true, Freq160MHz},
		{Freq160MHz, Freq160MHz, true, false, Freq160MHz},
	}
	for _, c := range cases {
		cfg := Config{MaxFreqMHz: c.max, MinFreqMHz: c.min}
		if got := selectFreq(cfg, c.cpu, c.apb); got != c.want {
			t.Fatalf("selectFreq(min=%d max=%d cpu=%v apb=%v) = %d, want %d", c.min, c.max, c.cpu, c.apb, got, c.want)
		}
	}
	if apbMaxFreq(Freq80MHz, Freq160MHz) != Freq80MHz || apbMaxFreq(Freq160MHz, Freq160MHz) != Freq160MHz {
		t.Fatal("C3 apbMaxFreq selection")
	}
}

func TestC3PolicyConfigureAndLockPolicy(t *testing.T) {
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

	if err := Configure(Config{MaxFreqMHz: Freq160MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	if len(f.calls) != 1 || f.calls[0] != Freq80MHz {
		t.Fatalf("Configure calls = %v, want [80]", f.calls)
	}

	// Holding CPUFreqMax raises the core to MaxFreqMHz.
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire = %v", err)
	}
	if len(f.calls) != 2 || f.calls[1] != Freq160MHz {
		t.Fatalf("Acquire calls = %v, want [..., 160]", f.calls)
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

	// Reconfigure 80..160 (from the current 80 MHz), then APBFreqMax and
	// CPUFreqMax overlap: CPUFreqMax wins while held, and dropping it returns
	// to the 80 MHz policy floor.
	if err := Configure(Config{MaxFreqMHz: Freq160MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure 80..160 = %v", err)
	}
	if len(f.calls) != 3 {
		t.Fatalf("repeat Configure switched: %v", f.calls)
	}
	if err := apb.Acquire(); err != nil {
		t.Fatalf("apb Acquire 2 = %v", err)
	}
	if len(f.calls) != 3 {
		t.Fatalf("APBFreqMax switched: %v", f.calls)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("lk Acquire 2 = %v", err)
	}
	if len(f.calls) != 4 || f.calls[3] != Freq160MHz {
		t.Fatalf("CPUFreqMax did not win: %v", f.calls)
	}
	if err := apb.Release(); err != nil {
		t.Fatalf("apb Release 2 = %v", err)
	}
	if len(f.calls) != 4 {
		t.Fatalf("apb Release switched while CPUFreqMax held: %v", f.calls)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("lk Release 2 = %v", err)
	}
	if len(f.calls) != 5 || f.calls[4] != Freq80MHz {
		t.Fatalf("policy target after release = %v, want 80", f.calls)
	}

	// A second Configure at the current selection is a no-op.
	if err := Configure(Config{MaxFreqMHz: Freq160MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("repeat Configure = %v", err)
	}
	if len(f.calls) != 5 {
		t.Fatalf("repeat Configure switched: %v", f.calls)
	}

	st := GetStats()
	want := Stats{Configured: true, MaxFreqMHz: Freq160MHz, MinFreqMHz: Freq80MHz, FreqMHz: Freq80MHz, Switches: 5}
	if st != want {
		t.Fatalf("Stats = %+v, want %+v", st, want)
	}
}

func TestC3PolicyConfigureValidation(t *testing.T) { testPolicyConfigureValidation(t) }

func TestC3PolicySetCPUFreq(t *testing.T) { testPolicySetCPUFreq(t, Freq160MHz) }

func TestC3PolicyRollbackOnBackendFailure(t *testing.T) {
	testPolicyRollbackOnBackendFailure(t, Freq160MHz)
}

func TestC3PolicyStubBackendIsHonest(t *testing.T) {
	testPolicyStubBackendIsHonest(t, Freq160MHz)
}

func TestC3PolicyErrOfMapping(t *testing.T) { testPolicyErrOfMapping(t) }

func TestC3PolicyLightSleepPolicy(t *testing.T) {
	testPolicyLightSleepPolicy(t, Freq160MHz)
}

func TestC3PolicyHoldReleaseNoLightSleep(t *testing.T) {
	testPolicyHoldReleaseNoLightSleep(t, Freq160MHz)
}

func TestC3PolicyStatsAndDumpLocks(t *testing.T) {
	testPolicyStatsAndDumpLocks(t, Freq160MHz)
}

func TestC3PolicySleepTicksToClockTicks(t *testing.T) { testPolicySleepTicksToClockTicks(t) }
