//go:build !esp32s3 && !esp32c3

// Host-build tests for the pm policy layer. A host build has no S31 clock
// tree, so nothing here switches a real clock: the tests pin what the
// pure-Go layer owns - the divider table and encoders, the frequency
// selection, the configuration validation, the lock reference-count state
// machine, the stats/dump views and the honest-stub contract of the
// default backend.
package pm

import (
	"errors"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// resetPM clears the package state without touching the backend hook.
func resetPM() {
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

// fakeLightSleep records the enable/disable calls the policy makes to the
// idle light-sleep backend hook and restores the stub afterwards.
type fakeLightSleep struct {
	calls []bool
}

func useLightSleepBackend(t *testing.T) *fakeLightSleep {
	t.Helper()
	f := &fakeLightSleep{}
	prev := hwSetIdleLightSleep
	hwSetIdleLightSleep = func(enable bool) { f.calls = append(f.calls, enable) }
	t.Cleanup(func() { hwSetIdleLightSleep = prev })
	return f
}

// fakeBackend stands in for the S31 clock switch on a host build: it records
// every frequency the policy asks for and can refuse calls with a raw code.
type fakeBackend struct {
	calls []int
	fail  func(mhz int) int32
}

func (f *fakeBackend) set(mhz int) int32 {
	if f.fail != nil {
		if rc := f.fail(mhz); rc != 0 {
			return rc
		}
	}
	f.calls = append(f.calls, mhz)
	return 0
}

// useBackend resets the package state, installs f as the hardware hook and
// restores the stub when the test finishes.
func useBackend(t *testing.T, f *fakeBackend) {
	t.Helper()
	prev := hwSetCPUFreq
	hwSetCPUFreq = f.set
	t.Cleanup(func() {
		hwSetCPUFreq = prev
		resetPM()
	})
	resetPM()
}

// assertUnconfigured pins "a refused call changes no state".
func assertUnconfigured(t *testing.T) {
	t.Helper()
	st := GetStats()
	if st.Configured || st.FreqMHz != 0 || st.Switches != 0 || st.MaxFreqMHz != 0 || st.MinFreqMHz != 0 {
		t.Fatalf("state changed by a refused call: %+v", st)
	}
}

func TestDividerTable(t *testing.T) {
	rows := []struct {
		mhz  int
		want dividerSet
		apb  int
	}{
		{Freq320MHz, dividerSet{cpu: 1, mem: 2, sys: 3, apb: 2}, 533},
		{Freq160MHz, dividerSet{cpu: 2, mem: 1, sys: 2, apb: 2}, 400},
		{Freq80MHz, dividerSet{cpu: 4, mem: 1, sys: 1, apb: 2}, 400},
		{Freq53MHz, dividerSet{cpu: 6, mem: 1, sys: 1, apb: 1}, 533},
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
	for _, mhz := range []int{-1, 0, 40, 240, 321, 100} {
		if _, ok := dividerFor(mhz); ok {
			t.Fatalf("dividerFor(%d) accepted a frequency outside the table", mhz)
		}
		if got := apbFreqTenths(mhz); got != 0 {
			t.Fatalf("apbFreqTenths(%d) = %d, want 0", mhz, got)
		}
	}
}

func TestDividerFieldEncoding(t *testing.T) {
	for _, c := range []struct{ div, want uint32 }{{1, 0}, {2, 1}, {4, 3}, {6, 5}, {256, 255}, {257, 0}} {
		if got := dividerField(c.div); got != c.want {
			t.Fatalf("dividerField(%d) = %#x, want %#x", c.div, got, c.want)
		}
	}
	for _, c := range []struct{ div, want uint32 }{{1, 0}, {2, 1}, {3, 0}} {
		if got := memDividerField(c.div); got != c.want {
			t.Fatalf("memDividerField(%d) = %#x, want %#x", c.div, got, c.want)
		}
	}
}

func TestSelectFreq(t *testing.T) {
	cases := []struct {
		min, max int
		cpu, apb bool
		want     int
	}{
		{Freq80MHz, Freq320MHz, false, false, Freq80MHz},
		{Freq80MHz, Freq320MHz, true, false, Freq320MHz},
		{Freq80MHz, Freq320MHz, true, true, Freq320MHz},
		{Freq80MHz, Freq320MHz, false, true, Freq320MHz},
		{Freq80MHz, Freq160MHz, false, false, Freq80MHz},
		{Freq80MHz, Freq160MHz, true, false, Freq160MHz},
		{Freq80MHz, Freq160MHz, false, true, Freq80MHz},
		{Freq53MHz, Freq320MHz, false, true, Freq53MHz},
		{Freq53MHz, Freq160MHz, false, true, Freq53MHz},
		{Freq53MHz, Freq80MHz, false, true, Freq53MHz},
		{Freq53MHz, Freq53MHz, false, true, Freq53MHz},
		{Freq160MHz, Freq320MHz, false, true, Freq320MHz},
		{Freq160MHz, Freq160MHz, false, true, Freq160MHz},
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
}

func TestConfigureValidation(t *testing.T) {
	f := &fakeBackend{}
	useBackend(t, f)

	for _, cfg := range []Config{
		{MaxFreqMHz: 0, MinFreqMHz: Freq80MHz},
		{MaxFreqMHz: 240, MinFreqMHz: Freq80MHz},
		{MaxFreqMHz: Freq80MHz, MinFreqMHz: 40},
		{MaxFreqMHz: 321, MinFreqMHz: Freq53MHz},
		{MaxFreqMHz: Freq80MHz, MinFreqMHz: -1},
	} {
		err := Configure(cfg)
		if !errors.Is(err, ErrInvalidFreq) || esperr.Code(err) != errInvalidFreq {
			t.Fatalf("Configure(%+v) = %v code=%#x, want ErrInvalidFreq", cfg, err, esperr.Code(err))
		}
		assertUnconfigured(t)
	}

	err := Configure(Config{MaxFreqMHz: Freq80MHz, MinFreqMHz: Freq160MHz})
	if !errors.Is(err, ErrInvalidConfig) || esperr.Code(err) != errInvalidConfig {
		t.Fatalf("Configure(min>max) = %v code=%#x, want ErrInvalidConfig", err, esperr.Code(err))
	}
	assertUnconfigured(t)

	if len(f.calls) != 0 {
		t.Fatalf("a refused Configure reached the backend: %v", f.calls)
	}
}

func TestConfigureAndLockPolicy(t *testing.T) {
	f := &fakeBackend{}
	useBackend(t, f)

	// Before Configure the package never touches the clock.
	lk, err := NewLock(CPUFreqMax, "wifi")
	if err != nil {
		t.Fatalf("NewLock(CPUFreqMax) = %v", err)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire before Configure = %v", err)
	}
	if lk.Count() != 1 || len(f.calls) != 0 {
		t.Fatalf("pre-Configure Acquire: count=%d calls=%v", lk.Count(), f.calls)
	}

	// Configure with a CPUFreqMax lock already held selects MaxFreqMHz.
	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	if len(f.calls) != 1 || f.calls[0] != Freq320MHz {
		t.Fatalf("Configure with lock held: calls=%v, want [320]", f.calls)
	}

	// A second reference does not switch again.
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire#2 = %v", err)
	}
	if lk.Count() != 2 || len(f.calls) != 1 {
		t.Fatalf("second Acquire: count=%d calls=%v", lk.Count(), f.calls)
	}

	// Releasing one of two references keeps MaxFreqMHz.
	if err := lk.Release(); err != nil {
		t.Fatalf("Release#1 = %v", err)
	}
	if lk.Count() != 1 || len(f.calls) != 1 {
		t.Fatalf("first Release: count=%d calls=%v", lk.Count(), f.calls)
	}

	// The last release drops to MinFreqMHz.
	if err := lk.Release(); err != nil {
		t.Fatalf("Release#2 = %v", err)
	}
	if lk.Count() != 0 || len(f.calls) != 2 || f.calls[1] != Freq80MHz {
		t.Fatalf("last Release: count=%d calls=%v, want [320 80]", lk.Count(), f.calls)
	}

	// An APBFreqMax lock in a {320, 80} config reaches for MaxFreqMHz, the
	// only row that runs APB at 53.33 MHz.
	apb, err := NewLock(APBFreqMax, "spi")
	if err != nil {
		t.Fatalf("NewLock(APBFreqMax) = %v", err)
	}
	if err := apb.Acquire(); err != nil {
		t.Fatalf("APB Acquire = %v", err)
	}
	if len(f.calls) != 3 || f.calls[2] != Freq320MHz {
		t.Fatalf("APB Acquire: calls=%v, want [320 80 320]", f.calls)
	}

	// A CPUFreqMax lock on top does not switch; releasing it leaves the APB
	// lock holding the core at max.
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire over APB = %v", err)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("Release over APB = %v", err)
	}
	if len(f.calls) != 3 {
		t.Fatalf("CPU lock over APB lock switched: calls=%v", f.calls)
	}
	if err := apb.Release(); err != nil {
		t.Fatalf("APB Release = %v", err)
	}
	if len(f.calls) != 4 || f.calls[3] != Freq80MHz {
		t.Fatalf("APB Release: calls=%v, want [320 80 320 80]", f.calls)
	}

	// NoLightSleep is recorded and never changes the frequency.
	nls, err := NewLock(NoLightSleep, "idle")
	if err != nil {
		t.Fatalf("NewLock(NoLightSleep) = %v", err)
	}
	if err := nls.Acquire(); err != nil {
		t.Fatalf("NoLightSleep Acquire = %v", err)
	}
	if nls.Count() != 1 || len(f.calls) != 4 {
		t.Fatalf("NoLightSleep Acquire: count=%d calls=%v", nls.Count(), f.calls)
	}
	if err := nls.Release(); err != nil {
		t.Fatalf("NoLightSleep Release = %v", err)
	}
	if len(f.calls) != 4 {
		t.Fatalf("NoLightSleep changed the clock: calls=%v", f.calls)
	}

	// Unbalanced release is refused and changes nothing.
	err = lk.Release()
	if !errors.Is(err, ErrLockNotHeld) || esperr.Code(err) != errLockNotHeld {
		t.Fatalf("unbalanced Release = %v code=%#x, want ErrLockNotHeld", err, esperr.Code(err))
	}
	if lk.Count() != 0 || len(f.calls) != 4 {
		t.Fatalf("unbalanced Release: count=%d calls=%v", lk.Count(), f.calls)
	}

	// Reconfiguring while a lock is held applies the new MaxFreqMHz, and a
	// Configure that selects the current frequency does not switch.
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire before reconfigure = %v", err)
	}
	if err := Configure(Config{MaxFreqMHz: Freq160MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("reconfigure = %v", err)
	}
	if len(f.calls) != 6 || f.calls[4] != Freq320MHz || f.calls[5] != Freq160MHz {
		t.Fatalf("reconfigure: calls=%v", f.calls)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("Release after reconfigure = %v", err)
	}
	if len(f.calls) != 7 || f.calls[6] != Freq80MHz {
		t.Fatalf("Release after reconfigure: calls=%v", f.calls)
	}
	if err := Configure(Config{MaxFreqMHz: Freq160MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("re-Configure at the selected frequency = %v", err)
	}
	if len(f.calls) != 7 {
		t.Fatalf("re-Configure at the selected frequency switched: calls=%v", f.calls)
	}

	st := GetStats()
	want := Stats{Configured: true, MaxFreqMHz: Freq160MHz, MinFreqMHz: Freq80MHz, FreqMHz: Freq80MHz, Switches: 7}
	if st != want {
		t.Fatalf("GetStats() = %+v, want %+v", st, want)
	}
}

func TestSetCPUFreq(t *testing.T) {
	f := &fakeBackend{}
	useBackend(t, f)

	for _, mhz := range []int{-5, 0, 40, 240, 321} {
		err := SetCPUFreq(mhz)
		if !errors.Is(err, ErrInvalidFreq) || esperr.Code(err) != errInvalidFreq {
			t.Fatalf("SetCPUFreq(%d) = %v code=%#x, want ErrInvalidFreq", mhz, err, esperr.Code(err))
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("an invalid SetCPUFreq reached the backend: %v", f.calls)
	}

	// A direct switch bypasses the policy and is recorded.
	if err := SetCPUFreq(Freq320MHz); err != nil {
		t.Fatalf("SetCPUFreq(320) = %v", err)
	}
	if err := SetCPUFreq(Freq53MHz); err != nil {
		t.Fatalf("SetCPUFreq(53) = %v", err)
	}
	if len(f.calls) != 2 || f.calls[0] != Freq320MHz || f.calls[1] != Freq53MHz {
		t.Fatalf("SetCPUFreq calls = %v", f.calls)
	}
	st := GetStats()
	if st.Configured || st.FreqMHz != Freq53MHz || st.Switches != 2 {
		t.Fatalf("GetStats() after direct switches = %+v", st)
	}
}

func TestRollbackOnBackendFailure(t *testing.T) {
	f := &fakeBackend{}
	useBackend(t, f)

	// Configure refuses to commit when the switch fails.
	f.fail = func(int) int32 { return errNotCPLL }
	err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz})
	if !errors.Is(err, ErrNotCPLL) || esperr.Code(err) != errNotCPLL {
		t.Fatalf("Configure with failing backend = %v code=%#x, want ErrNotCPLL", err, esperr.Code(err))
	}
	assertUnconfigured(t)

	f.fail = nil
	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure = %v", err)
	}

	// A failing Acquire rolls the reference back.
	lk, err := NewLock(CPUFreqMax, "wifi")
	if err != nil {
		t.Fatalf("NewLock = %v", err)
	}
	f.fail = func(int) int32 { return errCPLLNot320 }
	err = lk.Acquire()
	if !errors.Is(err, ErrCPLLNot320) || esperr.Code(err) != errCPLLNot320 {
		t.Fatalf("Acquire with failing backend = %v code=%#x, want ErrCPLLNot320", err, esperr.Code(err))
	}
	if lk.Count() != 0 || lockCounts[CPUFreqMax] != 0 {
		t.Fatalf("failed Acquire left count=%d kindCount=%d", lk.Count(), lockCounts[CPUFreqMax])
	}
	if st := GetStats(); st.FreqMHz != Freq80MHz || st.Switches != 1 {
		t.Fatalf("failed Acquire changed the state: %+v", st)
	}

	// With the backend healthy again Acquire succeeds.
	f.fail = nil
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire after recovery = %v", err)
	}
	if lk.Count() != 1 || GetStats().FreqMHz != Freq320MHz {
		t.Fatalf("Acquire after recovery: count=%d stats=%+v", lk.Count(), GetStats())
	}

	// A failing Release restores the reference.
	f.fail = func(mhz int) int32 {
		if mhz == Freq80MHz {
			return errBusUpdateTimeout
		}
		return 0
	}
	err = lk.Release()
	if !errors.Is(err, ErrBusUpdateTimeout) || esperr.Code(err) != errBusUpdateTimeout {
		t.Fatalf("Release with failing backend = %v code=%#x, want ErrBusUpdateTimeout", err, esperr.Code(err))
	}
	if lk.Count() != 1 || lockCounts[CPUFreqMax] != 1 {
		t.Fatalf("failed Release left count=%d kindCount=%d", lk.Count(), lockCounts[CPUFreqMax])
	}
	if st := GetStats(); st.FreqMHz != Freq320MHz {
		t.Fatalf("failed Release changed the frequency: %+v", st)
	}

	f.fail = nil
	if err := lk.Release(); err != nil {
		t.Fatalf("Release after recovery = %v", err)
	}
	if lk.Count() != 0 || GetStats().FreqMHz != Freq80MHz {
		t.Fatalf("Release after recovery: count=%d stats=%+v", lk.Count(), GetStats())
	}
}

func TestStubBackendIsHonest(t *testing.T) {
	resetPM()
	t.Cleanup(resetPM)

	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz}); !errors.Is(err, ErrUnsupported) || esperr.Code(err) != errUnsupported {
		t.Fatalf("Configure on the stub = %v code=%#x, want ErrUnsupported", err, esperr.Code(err))
	}
	if err := SetCPUFreq(Freq160MHz); !errors.Is(err, ErrUnsupported) || esperr.Code(err) != errUnsupported {
		t.Fatalf("SetCPUFreq on the stub = %v code=%#x, want ErrUnsupported", err, esperr.Code(err))
	}
	assertUnconfigured(t)

	// The policy state still works without hardware: an unconfigured Acquire
	// does not reconcile, so it succeeds and never reaches the stub.
	lk, err := NewLock(CPUFreqMax, "stub")
	if err != nil {
		t.Fatalf("NewLock = %v", err)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire on the stub before Configure = %v", err)
	}
	if lk.Count() != 1 {
		t.Fatalf("stub Acquire count = %d, want 1", lk.Count())
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("Release on the stub before Configure = %v", err)
	}
}

func TestKindAndLockAccessors(t *testing.T) {
	resetPM()
	t.Cleanup(resetPM)

	for k, want := range map[Kind]string{
		CPUFreqMax:   "CPUFreqMax",
		APBFreqMax:   "APBFreqMax",
		NoLightSleep: "NoLightSleep",
		Kind(3):      "Unknown",
		Kind(250):    "Unknown",
	} {
		if got := k.String(); got != want {
			t.Fatalf("Kind(%d).String() = %q, want %q", k, got, want)
		}
	}

	lk, err := NewLock(APBFreqMax, "i2s")
	if err != nil {
		t.Fatalf("NewLock(APBFreqMax) = %v", err)
	}
	if lk.Kind() != APBFreqMax || lk.Name() != "i2s" || lk.Count() != 0 {
		t.Fatalf("accessors: kind=%v name=%q count=%d", lk.Kind(), lk.Name(), lk.Count())
	}

	for _, k := range []Kind{numKinds, numKinds + 5, 200} {
		l, err := NewLock(k, "bad")
		if l != nil || !errors.Is(err, ErrInvalidKind) || esperr.Code(err) != errInvalidKind {
			t.Fatalf("NewLock(%d) = %v, %v; want nil, ErrInvalidKind", k, l, err)
		}
	}
	if len(allLocks) != 1 || lockCounts[CPUFreqMax]+lockCounts[APBFreqMax]+lockCounts[NoLightSleep] != 0 {
		t.Fatalf("refused NewLock changed the tables: locks=%d counts=%v", len(allLocks), lockCounts)
	}
}

func TestStatsAndDumpLocks(t *testing.T) {
	f := &fakeBackend{}
	useBackend(t, f)

	dump := DumpLocks()
	if want := "pm: freq=0MHz max=0 min=0 configured=false switches=0"; dump != want {
		t.Fatalf("empty DumpLocks() = %q, want %q", dump, want)
	}

	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq160MHz}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	lk, err := NewLock(CPUFreqMax, "wifi")
	if err != nil {
		t.Fatalf("NewLock = %v", err)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire = %v", err)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire#2 = %v", err)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("Release = %v", err)
	}

	st := GetStats()
	if want := (Stats{Configured: true, MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq160MHz, FreqMHz: Freq320MHz, Switches: 2}); st != want {
		t.Fatalf("GetStats() = %+v, want %+v", st, want)
	}
	dump = DumpLocks()
	for _, want := range []string{
		"pm: freq=320MHz max=320 min=160 configured=true switches=2",
		`lock CPUFreqMax "wifi" count=1 acquires=2 releases=1`,
	} {
		if !strings.Contains(dump, want) {
			t.Fatalf("DumpLocks() = %q, missing %q", dump, want)
		}
	}
}

func TestAppendUint(t *testing.T) {
	for _, c := range []struct {
		v    uint64
		want string
	}{
		{0, "0"}, {1, "1"}, {9, "9"}, {10, "10"}, {123, "123"}, {320, "320"},
		{1<<32 - 1, "4294967295"}, {1<<64 - 1, "18446744073709551615"},
	} {
		if got := string(appendUint(nil, c.v)); got != c.want {
			t.Fatalf("appendUint(%d) = %q, want %q", c.v, got, c.want)
		}
	}
	if got := string(appendUint([]byte("x="), 42)); got != "x=42" {
		t.Fatalf("appendUint to existing bytes = %q, want x=42", got)
	}
}

func TestErrOfMapping(t *testing.T) {
	initSentinels()
	first := ErrUnsupported
	initSentinels()
	if ErrUnsupported != first {
		t.Fatal("initSentinels rebuilt the sentinels")
	}

	if err := errOf(0); err != nil {
		t.Fatalf("errOf(0) = %v, want nil", err)
	}
	for _, c := range []struct {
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
		{errUnsupported, ErrUnsupported},
	} {
		err := errOf(c.code)
		if !errors.Is(err, c.want) || esperr.Code(err) != c.code {
			t.Fatalf("errOf(%#x) = %v code=%#x, want %v", c.code, err, esperr.Code(err), c.want)
		}
	}

	// A forwarded code keeps its raw value and matches none of the sentinels.
	fwd := errOf(0x1234)
	if fwd == nil || esperr.Code(fwd) != 0x1234 || errors.Is(fwd, ErrUnsupported) {
		t.Fatalf("errOf(0x1234) = %v code=%#x", fwd, esperr.Code(fwd))
	}
}

func TestConfigureLightSleepAccepted(t *testing.T) {
	f := &fakeBackend{}
	useBackend(t, f)
	ls := useLightSleepBackend(t)

	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz, LightSleep: true}); err != nil {
		t.Fatalf("Configure(LightSleep) = %v", err)
	}
	if len(ls.calls) != 1 || !ls.calls[0] {
		t.Fatalf("Configure(LightSleep) hook calls = %v, want [true]", ls.calls)
	}
	if st := GetStats(); !st.Configured || !st.LightSleep || !st.LightSleepConfigured {
		t.Fatalf("GetStats() after Configure(LightSleep) = %+v", st)
	}

	// Validation still runs with LightSleep set.
	if err := Configure(Config{MaxFreqMHz: 240, MinFreqMHz: Freq80MHz, LightSleep: true}); !errors.Is(err, ErrInvalidFreq) {
		t.Fatalf("Configure(bad freq, LightSleep) = %v, want ErrInvalidFreq", err)
	}
	if err := Configure(Config{MaxFreqMHz: Freq80MHz, MinFreqMHz: Freq160MHz, LightSleep: true}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Configure(min>max, LightSleep) = %v, want ErrInvalidConfig", err)
	}
	if len(ls.calls) != 1 {
		t.Fatalf("a refused Configure changed the light-sleep hook: %v", ls.calls)
	}
}

func TestLightSleepPolicyAndLocks(t *testing.T) {
	f := &fakeBackend{}
	useBackend(t, f)
	ls := useLightSleepBackend(t)

	// Before Configure the hook stays off even with NoLightSleep locks cycling.
	lk, err := NewLock(NoLightSleep, "radio")
	if err != nil {
		t.Fatalf("NewLock = %v", err)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire = %v", err)
	}
	if len(ls.calls) != 0 {
		t.Fatalf("unconfigured Acquire touched the hook: %v", ls.calls)
	}

	// Configure with LightSleep while a NoLightSleep lock is held: stays off.
	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz, LightSleep: true}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	if len(ls.calls) != 0 || GetStats().LightSleep || !GetStats().LightSleepConfigured {
		t.Fatalf("hook enabled under NoLightSleep: calls=%v stats=%+v", ls.calls, GetStats())
	}

	// Last release turns it on, the next acquire turns it off again.
	if err := lk.Release(); err != nil {
		t.Fatalf("Release = %v", err)
	}
	if len(ls.calls) != 1 || !ls.calls[0] || !GetStats().LightSleep {
		t.Fatalf("hook after last release: calls=%v stats=%+v", ls.calls, GetStats())
	}
	second, err := NewLock(NoLightSleep, "bt")
	if err != nil {
		t.Fatalf("NewLock = %v", err)
	}
	if err := second.Acquire(); err != nil {
		t.Fatalf("Acquire#2 = %v", err)
	}
	if len(ls.calls) != 2 || ls.calls[1] || GetStats().LightSleep {
		t.Fatalf("hook after acquire: calls=%v stats=%+v", ls.calls, GetStats())
	}
	// A second NoLightSleep reference keeps the hook off.
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire re-hold = %v", err)
	}
	if len(ls.calls) != 2 {
		t.Fatalf("second lock reference changed the hook: %v", ls.calls)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("Release re-hold = %v", err)
	}
	if len(ls.calls) != 2 || GetStats().LightSleep {
		t.Fatalf("still-held lock enabled the hook: calls=%v stats=%+v", ls.calls, GetStats())
	}
	if err := second.Release(); err != nil {
		t.Fatalf("Release#2 = %v", err)
	}
	if len(ls.calls) != 3 || !ls.calls[2] || !GetStats().LightSleep {
		t.Fatalf("hook after all released: calls=%v stats=%+v", ls.calls, GetStats())
	}

	// Reconfigure with LightSleep off clears it; turning it back on re-enables.
	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("reconfigure off = %v", err)
	}
	if len(ls.calls) != 4 || ls.calls[3] || GetStats().LightSleep {
		t.Fatalf("hook after reconfigure off: calls=%v stats=%+v", ls.calls, GetStats())
	}
	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz, LightSleep: true}); err != nil {
		t.Fatalf("reconfigure on = %v", err)
	}
	if len(ls.calls) != 5 || !ls.calls[4] {
		t.Fatalf("hook after reconfigure on: calls=%v", ls.calls)
	}

	// A CPUFreqMax lock does not affect the light-sleep hook.
	cpu, err := NewLock(CPUFreqMax, "audio")
	if err != nil {
		t.Fatalf("NewLock(CPUFreqMax) = %v", err)
	}
	if err := cpu.Acquire(); err != nil {
		t.Fatalf("Acquire(CPUFreqMax) = %v", err)
	}
	if err := cpu.Release(); err != nil {
		t.Fatalf("Release(CPUFreqMax) = %v", err)
	}
	if len(ls.calls) != 5 {
		t.Fatalf("CPUFreqMax lock touched the light-sleep hook: %v", ls.calls)
	}
}

func TestHoldReleaseNoLightSleep(t *testing.T) {
	resetPM()
	t.Cleanup(resetPM)

	var slot *Lock
	ReleaseNoLightSleep(nil)
	ReleaseNoLightSleep(&slot)

	HoldNoLightSleep(&slot, "drv")
	if slot == nil || slot.Kind() != NoLightSleep || slot.Name() != "drv" || slot.Count() != 1 {
		t.Fatalf("HoldNoLightSleep slot=%+v", slot)
	}
	HoldNoLightSleep(&slot, "drv")
	if slot.Count() != 1 || len(allLocks) != 1 {
		t.Fatalf("second Hold re-created or re-acquired: count=%d locks=%d", slot.Count(), len(allLocks))
	}
	ReleaseNoLightSleep(&slot)
	if slot.Count() != 0 {
		t.Fatalf("ReleaseNoLightSleep left count=%d", slot.Count())
	}
	ReleaseNoLightSleep(&slot)
	if slot.Count() != 0 {
		t.Fatalf("extra ReleaseNoLightSleep changed count=%d", slot.Count())
	}
	HoldNoLightSleep(&slot, "drv")
	if slot.Count() != 1 || len(allLocks) != 1 {
		t.Fatalf("re-Hold: count=%d locks=%d", slot.Count(), len(allLocks))
	}
	ReleaseNoLightSleep(&slot)
}

func TestSleepTicksToClockTicks(t *testing.T) {
	if got := sleepTicksToClockTicks(1000, 0, 16); got != 0 {
		t.Fatalf("zero slow clock = %d, want 0", got)
	}
	if got := sleepTicksToClockTicks(1000, 136000, 0); got != 0 {
		t.Fatalf("zero ticks/us = %d, want 0", got)
	}
	cases := []struct {
		lp    uint64
		hz    uint32
		perUs uint32
		want  uint32
	}{
		{0, 136000, 16, 0},
		{136000, 136000, 16, 16_000_000},   // 1 s at 16 MHz
		{32768, 32768, 16, 16_000_000},     // 1 s on the 32k crystal
		{136, 136000, 16, 16_000},          // 1 ms
		{136, 136000, 40, 40_000},          // 1 ms on a 40 MHz clock
		{1360000, 136000, 16, 160_000_000}, // 10 s
		{1, 136000, 16, 117},               // 117.6 ticks, truncated
		{18253611, 136000, 16, 2147483647}, // half a 32-bit wrap at 16 MHz
		{18253612, 136000, 16, 2147483764}, // just past half a wrap
	}
	for _, c := range cases {
		if got := sleepTicksToClockTicks(c.lp, c.hz, c.perUs); got != c.want {
			t.Fatalf("sleepTicksToClockTicks(%d, %d, %d) = %d, want %d",
				c.lp, c.hz, c.perUs, got, c.want)
		}
	}
}
