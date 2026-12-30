//go:build esp32s3

// Host tests for the ESP32-S3 clock table (clock_esp32s3.go), the register
// sequence (pm_regs_esp32s3.go) and the policy layer as seen through the S3
// frequency set. The register window is a plain word map, so the selector
// writes, the PLL precondition and the ordering are pinned without hardware.
package pm

import (
	"errors"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// resetPMS3 clears the package state without touching the backend hook.
func resetPMS3() {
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

type fakeBackendS3 struct {
	calls []int
	fail  func(mhz int) int32
}

func (f *fakeBackendS3) set(mhz int) int32 {
	if f.fail != nil {
		if rc := f.fail(mhz); rc != 0 {
			return rc
		}
	}
	f.calls = append(f.calls, mhz)
	return 0
}

func useBackendS3(t *testing.T, f *fakeBackendS3) {
	t.Helper()
	prev := hwSetCPUFreq
	hwSetCPUFreq = f.set
	t.Cleanup(func() {
		hwSetCPUFreq = prev
		resetPMS3()
	})
	resetPMS3()
}

type fakeLightSleepS3 struct{ calls []bool }

func useLightSleepBackendS3(t *testing.T) *fakeLightSleepS3 {
	t.Helper()
	f := &fakeLightSleepS3{}
	prev := hwSetIdleLightSleep
	hwSetIdleLightSleep = func(enable bool) { f.calls = append(f.calls, enable) }
	t.Cleanup(func() { hwSetIdleLightSleep = prev })
	return f
}

func assertUnconfiguredS3(t *testing.T) {
	t.Helper()
	st := GetStats()
	if st.Configured || st.FreqMHz != 0 || st.Switches != 0 || st.MaxFreqMHz != 0 || st.MinFreqMHz != 0 {
		t.Fatalf("state changed by a refused call: %+v", st)
	}
}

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
		mhz  int
		sel  uint32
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

func TestS3ConfigureValidation(t *testing.T) {
	f := &fakeBackendS3{}
	useBackendS3(t, f)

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
		assertUnconfiguredS3(t)
	}
	err := Configure(Config{MaxFreqMHz: Freq80MHz, MinFreqMHz: Freq160MHz})
	if !errors.Is(err, ErrInvalidConfig) || esperr.Code(err) != errInvalidConfig {
		t.Fatalf("Configure(min>max) = %v code=%#x, want ErrInvalidConfig", err, esperr.Code(err))
	}
	assertUnconfiguredS3(t)
	if len(f.calls) != 0 {
		t.Fatalf("a refused Configure reached the backend: %v", f.calls)
	}
}

func TestS3ConfigureAndLockPolicy(t *testing.T) {
	f := &fakeBackendS3{}
	useBackendS3(t, f)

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

func TestS3SetCPUFreq(t *testing.T) {
	f := &fakeBackendS3{}
	useBackendS3(t, f)

	if err := SetCPUFreq(Freq240MHz); err != nil {
		t.Fatalf("SetCPUFreq(240) = %v", err)
	}
	if err := SetCPUFreq(Freq80MHz); err != nil {
		t.Fatalf("SetCPUFreq(80) = %v", err)
	}
	if len(f.calls) != 2 || f.calls[0] != Freq240MHz || f.calls[1] != Freq80MHz {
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

func TestS3RollbackOnBackendFailure(t *testing.T) {
	f := &fakeBackendS3{}
	useBackendS3(t, f)
	if err := Configure(Config{MaxFreqMHz: Freq240MHz, MinFreqMHz: Freq80MHz}); err != nil {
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
	if lk.Count() != 1 || GetStats().FreqMHz != Freq240MHz {
		t.Fatalf("Acquire after recovery: count=%d freq=%d", lk.Count(), GetStats().FreqMHz)
	}
}

func TestS3StubBackendIsHonest(t *testing.T) {
	// The host build keeps the stub backend: Configure accepts valid S3
	// frequencies but the switch reports ErrUnsupported and no state moves.
	resetPMS3()
	if err := Configure(Config{MaxFreqMHz: Freq240MHz, MinFreqMHz: Freq80MHz}); !errors.Is(err, ErrUnsupported) || esperr.Code(err) != errUnsupported {
		t.Fatalf("Configure on stub = %v code=%#x, want ErrUnsupported", err, esperr.Code(err))
	}
	assertUnconfiguredS3(t)
	if err := SetCPUFreq(Freq160MHz); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("SetCPUFreq on stub = %v, want ErrUnsupported", err)
	}
}

func TestS3ErrOfMapping(t *testing.T) {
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

func TestS3LightSleepPolicy(t *testing.T) {
	f := &fakeBackendS3{}
	useBackendS3(t, f)
	ls := useLightSleepBackendS3(t)

	cfg := Config{MaxFreqMHz: Freq240MHz, MinFreqMHz: Freq80MHz, LightSleep: true}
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
	if err := Configure(Config{MaxFreqMHz: Freq240MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure off = %v", err)
	}
	if len(ls.calls) != 4 || ls.calls[3] {
		t.Fatalf("light-sleep hook calls = %v, want [..., false]", ls.calls)
	}
}

func TestS3HoldReleaseNoLightSleep(t *testing.T) {
	f := &fakeBackendS3{}
	useBackendS3(t, f)
	if err := Configure(Config{MaxFreqMHz: Freq240MHz, MinFreqMHz: Freq80MHz}); err != nil {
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

func TestS3StatsAndDumpLocks(t *testing.T) {
	f := &fakeBackendS3{}
	useBackendS3(t, f)

	if got := DumpLocks(); !strings.Contains(got, "configured=false") || !strings.Contains(got, "switches=0") {
		t.Fatalf("initial DumpLocks = %q", got)
	}
	if err := Configure(Config{MaxFreqMHz: Freq240MHz, MinFreqMHz: Freq80MHz}); err != nil {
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
		"pm: freq=240MHz max=240 min=80 configured=true switches=2",
		`lock CPUFreqMax "wifi" count=1 acquires=1 releases=0`,
	} {
		if !strings.Contains(dump, want) {
			t.Fatalf("DumpLocks missing %q:\n%s", want, dump)
		}
	}
	st := GetStats()
	if !st.Configured || st.MaxFreqMHz != 240 || st.MinFreqMHz != 80 || st.FreqMHz != 240 || st.Switches != 2 {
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

func TestS3SleepTicksToClockTicks(t *testing.T) {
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
