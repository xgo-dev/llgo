//go:build esp32c3 || esp32s3

// Shared host-test harness for the C3/S3 pm policy tests. The policy state
// machine is the same on both chips; only the frequency rows differ, so the
// chip test files pass their max frequency into the shared assertions.

package pm

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func resetPMPolicy() {
	pmMu.Lock()
	configured = false
	config = Config{}
	curFreq = 0
	switches = 0
	allLocks = nil
	lockCounts = [numKinds]int{}
	lightSleepOn = false
	lightSleepBusy = nil
	lightSleeps = 0
	lightSleepMs = 0
	pmMu.Unlock()
}

type fakeBackendPolicy struct {
	calls []int
	fail  func(mhz int) int32
}

func (f *fakeBackendPolicy) set(mhz int) int32 {
	if f.fail != nil {
		if rc := f.fail(mhz); rc != 0 {
			return rc
		}
	}
	f.calls = append(f.calls, mhz)
	return 0
}

func useBackendPolicy(t *testing.T, f *fakeBackendPolicy) {
	t.Helper()
	prev := hwSetCPUFreq
	hwSetCPUFreq = f.set
	t.Cleanup(func() {
		hwSetCPUFreq = prev
		resetPMPolicy()
	})
	resetPMPolicy()
}

type fakeLightSleepPolicy struct{ calls []bool }

func useLightSleepBackendPolicy(t *testing.T) *fakeLightSleepPolicy {
	t.Helper()
	f := &fakeLightSleepPolicy{}
	prev := hwSetIdleLightSleep
	hwSetIdleLightSleep = func(enable bool) { f.calls = append(f.calls, enable) }
	t.Cleanup(func() { hwSetIdleLightSleep = prev })
	return f
}

func assertUnconfiguredPolicy(t *testing.T) {
	t.Helper()
	st := GetStats()
	if st.Configured || st.FreqMHz != 0 || st.Switches != 0 || st.MaxFreqMHz != 0 || st.MinFreqMHz != 0 {
		t.Fatalf("state changed by a refused call: %+v", st)
	}
}

func testPolicyConfigureValidation(t *testing.T) {
	f := &fakeBackendPolicy{}
	useBackendPolicy(t, f)

	for _, cfg := range []Config{
		{MaxFreqMHz: 0, MinFreqMHz: Freq80MHz},
		{MaxFreqMHz: 320, MinFreqMHz: Freq80MHz},
		{MaxFreqMHz: 53, MinFreqMHz: Freq80MHz},
		{MaxFreqMHz: Freq80MHz, MinFreqMHz: 40},
		{MaxFreqMHz: 241, MinFreqMHz: Freq80MHz},
		{MaxFreqMHz: Freq80MHz, MinFreqMHz: -1},
	} {
		err := Configure(cfg)
		if !errors.Is(err, ErrInvalidFreq) || esperr.Code(err) != errInvalidFreq {
			t.Fatalf("Configure(%+v) = %v code=%#x, want ErrInvalidFreq", cfg, err, esperr.Code(err))
		}
		assertUnconfiguredPolicy(t)
	}
	err := Configure(Config{MaxFreqMHz: Freq80MHz, MinFreqMHz: Freq160MHz})
	if !errors.Is(err, ErrInvalidConfig) || esperr.Code(err) != errInvalidConfig {
		t.Fatalf("Configure(min>max) = %v code=%#x, want ErrInvalidConfig", err, esperr.Code(err))
	}
	assertUnconfiguredPolicy(t)
	if len(f.calls) != 0 {
		t.Fatalf("a refused Configure reached the backend: %v", f.calls)
	}
}

func testPolicySetCPUFreq(t *testing.T, maxFreq int) {
	f := &fakeBackendPolicy{}
	useBackendPolicy(t, f)

	if err := SetCPUFreq(maxFreq); err != nil {
		t.Fatalf("SetCPUFreq(%d) = %v", maxFreq, err)
	}
	if err := SetCPUFreq(Freq80MHz); err != nil {
		t.Fatalf("SetCPUFreq(80) = %v", err)
	}
	if len(f.calls) != 2 || f.calls[0] != maxFreq || f.calls[1] != Freq80MHz {
		t.Fatalf("SetCPUFreq calls = %v", f.calls)
	}
	st := GetStats()
	if st.Configured || st.FreqMHz != Freq80MHz || st.Switches != 2 {
		t.Fatalf("Stats after SetCPUFreq = %+v", st)
	}
	for _, mhz := range []int{0, 40, 53, 320, 241} {
		err := SetCPUFreq(mhz)
		if !errors.Is(err, ErrInvalidFreq) || esperr.Code(err) != errInvalidFreq {
			t.Fatalf("SetCPUFreq(%d) = %v code=%#x, want ErrInvalidFreq", mhz, err, esperr.Code(err))
		}
	}
	if len(f.calls) != 2 {
		t.Fatalf("refused SetCPUFreq reached the backend: %v", f.calls)
	}
}

func testPolicyRollbackOnBackendFailure(t *testing.T, maxFreq int) {
	f := &fakeBackendPolicy{}
	useBackendPolicy(t, f)
	if err := Configure(Config{MaxFreqMHz: maxFreq, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	lk, err := NewLock(CPUFreqMax, "wifi")
	if err != nil {
		t.Fatalf("NewLock = %v", err)
	}
	f.fail = func(int) int32 { return errPLLNot480 }
	if err := lk.Acquire(); !errors.Is(err, ErrPLLNot480) || esperr.Code(err) != errPLLNot480 {
		t.Fatalf("Acquire = %v code=%#x, want ErrPLLNot480", err, esperr.Code(err))
	}
	if lk.Count() != 0 || lockCounts[CPUFreqMax] != 0 {
		t.Fatalf("failed Acquire left count=%d kindCount=%d", lk.Count(), lockCounts[CPUFreqMax])
	}
	if st := GetStats(); st.FreqMHz != Freq80MHz || st.Switches != 1 {
		t.Fatalf("failed Acquire changed state: %+v", st)
	}
	f.fail = nil
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire after recovery = %v", err)
	}
	if lk.Count() != 1 || GetStats().FreqMHz != maxFreq {
		t.Fatalf("Acquire after recovery: count=%d freq=%d", lk.Count(), GetStats().FreqMHz)
	}
}

func testPolicyStubBackendIsHonest(t *testing.T, maxFreq int) {
	// The host build keeps the stub backend: Configure accepts valid chip
	// frequencies but the switch reports ErrUnsupported and no state moves.
	resetPMPolicy()
	if err := Configure(Config{MaxFreqMHz: maxFreq, MinFreqMHz: Freq80MHz}); !errors.Is(err, ErrUnsupported) || esperr.Code(err) != errUnsupported {
		t.Fatalf("Configure on stub = %v code=%#x, want ErrUnsupported", err, esperr.Code(err))
	}
	assertUnconfiguredPolicy(t)
	if err := SetCPUFreq(maxFreq); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("SetCPUFreq on stub = %v, want ErrUnsupported", err)
	}
}

func testPolicyErrOfMapping(t *testing.T) {
	cases := []struct {
		code int32
		want error
	}{
		{errInvalidFreq, ErrInvalidFreq},
		{errInvalidConfig, ErrInvalidConfig},
		{errInvalidKind, ErrInvalidKind},
		{errLockNotHeld, ErrLockNotHeld},
		{errNotCPLL, ErrNotCPLL},
		{errCPLLNot320, ErrCPLLNot320},
		{errBusUpdateTimeout, ErrBusUpdateTimeout},
		{errPLLNot480, ErrPLLNot480},
		{errUnsupported, ErrUnsupported},
	}
	for _, c := range cases {
		if got := errOf(c.code); got != c.want {
			t.Fatalf("errOf(%#x) = %v, want %v", c.code, got, c.want)
		}
		if got := errOf(c.code); !errors.Is(got, c.want) || esperr.Code(got) != c.code {
			t.Fatalf("errOf(%#x) lost its code or identity", c.code)
		}
	}
	if errOf(0) != nil {
		t.Fatal("errOf(0) != nil")
	}
	if got := errOf(0x7601); got == nil || esperr.Code(got) != 0x7601 {
		t.Fatalf("errOf(foreign) = %v", got)
	}
}

func testPolicyLightSleepPolicy(t *testing.T, maxFreq int) {
	f := &fakeBackendPolicy{}
	useBackendPolicy(t, f)
	ls := useLightSleepBackendPolicy(t)

	cfg := Config{MaxFreqMHz: maxFreq, MinFreqMHz: Freq80MHz, LightSleep: true}
	if err := Configure(cfg); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	if len(ls.calls) != 1 || !ls.calls[0] {
		t.Fatalf("light-sleep hook calls = %v, want [true]", ls.calls)
	}
	if !idleLightSleepReady() {
		t.Fatal("not ready after Configure(LightSleep)")
	}
	lk, err := NewLock(NoLightSleep, "wifi")
	if err != nil {
		t.Fatalf("NewLock(NoLightSleep) = %v", err)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire = %v", err)
	}
	if idleLightSleepReady() {
		t.Fatal("ready while NoLightSleep held")
	}
	if len(ls.calls) != 2 || ls.calls[1] {
		t.Fatalf("light-sleep hook calls = %v, want [true false]", ls.calls)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("Release = %v", err)
	}
	if len(ls.calls) != 3 || !ls.calls[2] {
		t.Fatalf("light-sleep hook calls = %v, want [true false true]", ls.calls)
	}
	// A busy probe vetoes without touching the hook state.
	SetLightSleepBusyProbe(func() bool { return true })
	t.Cleanup(func() { SetLightSleepBusyProbe(nil) })
	if idleLightSleepReady() {
		t.Fatal("ready while busy probe reports busy")
	}
	if !GetStats().LightSleep {
		t.Fatal("busy probe cleared the installed-hook state")
	}
	SetLightSleepBusyProbe(nil)
	if !idleLightSleepReady() {
		t.Fatal("not ready after clearing the busy probe")
	}
	if err := Configure(Config{MaxFreqMHz: maxFreq, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure off = %v", err)
	}
	if len(ls.calls) != 4 || ls.calls[3] {
		t.Fatalf("light-sleep hook calls = %v, want [..., false]", ls.calls)
	}
}

func testPolicyHoldReleaseNoLightSleep(t *testing.T, maxFreq int) {
	f := &fakeBackendPolicy{}
	useBackendPolicy(t, f)
	if err := Configure(Config{MaxFreqMHz: maxFreq, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	var slot *Lock
	if err := HoldNoLightSleep(&slot, "wifi"); err != nil {
		t.Fatalf("HoldNoLightSleep = %v", err)
	}
	if slot == nil || slot.Count() != 1 {
		t.Fatalf("slot = %+v, want count 1", slot)
	}
	if err := HoldNoLightSleep(&slot, "wifi"); err != nil {
		t.Fatalf("second Hold = %v", err)
	}
	if slot.Count() != 1 {
		t.Fatalf("second Hold changed count to %d", slot.Count())
	}
	if err := ReleaseNoLightSleep(&slot); err != nil {
		t.Fatalf("Release = %v", err)
	}
	if slot.Count() != 0 {
		t.Fatalf("Release left count %d", slot.Count())
	}
	if err := ReleaseNoLightSleep(&slot); err != nil {
		t.Fatalf("extra Release = %v", err)
	}
	if err := HoldNoLightSleep(nil, "none"); err != nil {
		t.Fatalf("Hold(nil) = %v", err)
	}
	var nilSlot *Lock
	if err := ReleaseNoLightSleep(&nilSlot); err != nil {
		t.Fatalf("Release(nil) = %v", err)
	}
}

func testPolicyStatsAndDumpLocks(t *testing.T, maxFreq int) {
	f := &fakeBackendPolicy{}
	useBackendPolicy(t, f)

	if got := DumpLocks(); !strings.Contains(got, "configured=false") || !strings.Contains(got, "switches=0") {
		t.Fatalf("initial DumpLocks = %q", got)
	}
	if err := Configure(Config{MaxFreqMHz: maxFreq, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	lk, err := NewLock(CPUFreqMax, "wifi")
	if err != nil {
		t.Fatalf("NewLock = %v", err)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire = %v", err)
	}
	dump := DumpLocks()
	for _, want := range []string{
		fmt.Sprintf("pm: freq=%dMHz max=%d min=80 configured=true switches=2", maxFreq, maxFreq),
		`lock CPUFreqMax "wifi" count=1 acquires=1 releases=0`,
	} {
		if !strings.Contains(dump, want) {
			t.Fatalf("DumpLocks missing %q:\n%s", want, dump)
		}
	}
	st := GetStats()
	if !st.Configured || st.MaxFreqMHz != maxFreq || st.MinFreqMHz != Freq80MHz || st.FreqMHz != maxFreq || st.Switches != 2 {
		t.Fatalf("Stats = %+v", st)
	}
	if lk.Kind() != CPUFreqMax || lk.Name() != "wifi" || lk.Count() != 1 {
		t.Fatalf("lock accessors: kind=%v name=%q count=%d", lk.Kind(), lk.Name(), lk.Count())
	}
	if CPUFreqMax.String() != "CPUFreqMax" || APBFreqMax.String() != "APBFreqMax" ||
		NoLightSleep.String() != "NoLightSleep" || Kind(99).String() != "Unknown" {
		t.Fatal("Kind.String mismatch")
	}
	if _, err := NewLock(Kind(99), "x"); !errors.Is(err, ErrInvalidKind) {
		t.Fatalf("NewLock(bad kind) = %v", err)
	}
	// Releasing a lock that is not held fails with ErrLockNotHeld.
	if err := lk.Release(); err != nil {
		t.Fatalf("Release = %v", err)
	}
	if err := lk.Release(); !errors.Is(err, ErrLockNotHeld) {
		t.Fatalf("Release on zero count = %v, want ErrLockNotHeld", err)
	}
}

func testPolicySleepTicksToClockTicks(t *testing.T) {
	if got := sleepTicksToClockTicks(0, 136000, 240); got != 0 {
		t.Fatalf("zero ticks = %d", got)
	}
	if got := sleepTicksToClockTicks(100, 0, 240); got != 0 {
		t.Fatalf("zero slowHz = %d", got)
	}
	if got := sleepTicksToClockTicks(100, 136000, 0); got != 0 {
		t.Fatalf("zero ticksPerUs = %d", got)
	}
	// 136000 slow ticks are 1 s: 1e6 us at 240 ticks/us = 240e6 ticks.
	if got := sleepTicksToClockTicks(136000, 136000, 240); got != 240_000_000 {
		t.Fatalf("1 s at 240 MHz = %d, want 240000000", got)
	}
	// 1000 ticks at 136 kHz = 7.3529 ms; at 80 MHz = 588235 ticks.
	if got := sleepTicksToClockTicks(1000, 136000, 80); got != 588235 {
		t.Fatalf("1000 slow ticks at 80 MHz = %d, want 588235", got)
	}
}
