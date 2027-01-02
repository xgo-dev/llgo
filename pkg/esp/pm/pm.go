// Package pm is the bare-metal power-management layer for the ESP32-C3,
// ESP32-S3 and ESP32-S31: reference-counted PM locks and runtime CPU
// frequency scaling (DFS).
//
// # The clock tree
//
// On the ESP32-C3 the core runs from the 480 MHz BBPLL through
// SYSTEM_CPU_PER_CONF.CPUPERIOD_SEL; clock_esp32c3.go carries its rows
// (Freq160MHz, Freq80MHz) from esp_hw_support/port/esp32c3/rtc_clk.c.
// On the ESP32-S31 the core runs from the 320 MHz CPLL through
// HP_SYS_CLKRST's integer dividers; clock_esp32s31.go carries the usable
// combinations (Freq320MHz, Freq160MHz, Freq80MHz, Freq53MHz) that IDF
// v6.1.1 pins in esp_hw_support/port/esp32s31/rtc_clk.c. On the ESP32-S3
// the core runs from the 480 MHz BBPLL through
// SYSTEM_CPU_PER_CONF.CPUPERIOD_SEL; clock_esp32s3.go carries its rows
// (Freq240MHz, Freq160MHz, Freq80MHz) from
// esp_hw_support/port/esp32s3/rtc_clk.c. The pkg/esp peripheral drivers
// take their clocks from fixed sources (XTAL 40 MHz, REF_F80M, BBPLL
// 480 MHz) rather than from SYS/APB, so a frequency switch does not change
// any peripheral's timing.
//
// # Locks and the DFS policy
//
// A Lock is a reference-counted request to hold the power manager out of a
// low-power state. Three kinds exist, matching ESP-IDF:
//
//	CPUFreqMax     keep the CPU at Config.MaxFreqMHz
//	APBFreqMax     keep the APB clock at its highest reachable value
//	NoLightSleep   keep out of automatic light sleep
//
// Configure installs the frequency range, enables the DFS policy and (with
// LightSleep set) enables automatic light sleep while idle. The policy is
// re-evaluated after every successful Configure, Acquire and Release:
//
//   - while at least one CPUFreqMax lock is held: MaxFreqMHz;
//   - otherwise, while at least one APBFreqMax lock is held: the lowest
//     supported frequency in [MinFreqMHz, MaxFreqMHz] whose APB clock is
//     the highest one reachable in that range (see apbMaxFreq);
//   - otherwise: MinFreqMHz.
//
// NoLightSleep never changes the CPU frequency. It gates automatic light
// sleep: while any NoLightSleep lock is held the scheduler's idle park stays
// on the WFI path. The WiFi, Bluetooth, BLE and wakenet drivers hold one from
// before their bring-up to stop, and pkg/esp/core1 vetoes light sleep while a
// core-1 job is in flight, so the frozen runtime clock of a light sleep can
// never cut into the radio stacks' timing or a core-1 job.
//
// # Automatic light sleep
//
// With LightSleep configured and no NoLightSleep lock held, the scheduler's
// idle park enters light sleep on the ESP32-S31 whenever the earliest pending
// deadline is at least 2 ms away. The SYSTIMER stops in light sleep, so the
// park wakes on the LP timer (RC_SLOW, ~136 kHz) instead; the sleep is
// measured on the LP timer's always-on counter and the elapsed time is added
// to the runtime clock, so the sleepers and timers see time advance across
// the sleep. A wake earlier than the deadline (the RC_SLOW tolerance or an
// armed wakeup source) simply returns to the scheduler, which re-evaluates
// the remaining deadline and sleeps again.
//
// Light sleep is a no-op on targets without an idle light-sleep hook (the
// ESP32-C3, the ESP32-S3 and host builds): the configuration is accepted
// and stored, and the idle park keeps its wait path.
//
// Before Configure succeeds the package leaves the core clock alone (the
// boot path leaves it at 160 MHz on the S31 and 240 MHz on the S3).
// Configure switches the core right away
// and every later Acquire and Release follows; there is no scheduler hook,
// so an idle CPU stays at the last selected frequency.
//
//	pm.Configure(pm.Config{MaxFreqMHz: pm.Freq320MHz, MinFreqMHz: pm.Freq80MHz})
//	lk, _ := pm.NewLock(pm.CPUFreqMax, "wifi")
//	lk.Acquire() // 320 MHz
//	...
//	lk.Release() // back to 80 MHz when no other CPUFreqMax lock is held
//
// # Locks and SetCPUFreq
//
// SetCPUFreq is the bare switch under the policy: it validates the
// frequency, checks the clock-tree preconditions and programs the
// dividers. It ignores the configured range and the locks; the next lock
// transition puts the policy's target back.
//
// # Targets
//
// The ESP32-C3 (SYSTEM_CPU_PER_CONF 80/160 MHz rows), the ESP32-S3
// (SYSTEM_CPU_PER_CONF 80/160/240 MHz rows) and the ESP32-S31
// (HP_SYS_CLKRST dividers) have the frequency backend, each with its ROM
// ticks-per-us hook. A host build and every other baremetal target keep the
// policy state and honest stubs: a hardware switch reports ErrUnsupported.
package pm

import (
	"sync"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// The package's internal error segment: 0x7510..0x751F, the block above
// sleep's 0x7501..0x750F in the 0x75xx segment and below the shared stub
// tag (0x7F00).
const (
	errInvalidFreq      = 0x7510
	errInvalidConfig    = 0x7511
	errInvalidKind      = 0x7512
	errLockNotHeld      = 0x7513
	errNotCPLL          = 0x7515
	errCPLLNot320       = 0x7516
	errBusUpdateTimeout = 0x7517
	errPLLNot480        = 0x7518

	// errUnsupported is the honest-stub answer on builds without a
	// frequency backend (see pm_stub.go), and the shared pkg/esp stub tag.
	errUnsupported = 0x7F00
)

// The refusals this package makes itself. They are lazily built from
// package entry points rather than package init: llgo never invokes a
// package's init, and the llgo var-initializer context does not execute the
// cross-package call that constructs an esperr value.
var (
	// ErrInvalidFreq reports a CPU frequency outside the chip's divider
	// table: the clock_esp32s31.go rows on the S31 and the clock_esp32s3.go
	// rows on the S3.
	ErrInvalidFreq error
	// ErrInvalidConfig reports a Config whose MinFreqMHz exceeds MaxFreqMHz.
	ErrInvalidConfig error
	// ErrInvalidKind reports a lock kind outside CPUFreqMax, APBFreqMax and
	// NoLightSleep.
	ErrInvalidKind error
	// ErrLockNotHeld reports a Release of a lock whose reference count is 0.
	ErrLockNotHeld error
	// ErrNotCPLL reports a frequency switch while the CPU clock source is
	// not the CPLL; the divider table is computed for that root only.
	ErrNotCPLL error
	// ErrCPLLNot320 reports a frequency switch while the CPLL is not
	// configured at 320 MHz (LP_AONCLKRST_CPLL_DIV_REG does not give 320 MHz
	// with the 40 MHz XTAL).
	ErrCPLLNot320 error
	// ErrBusUpdateTimeout reports that soc_clk_update did not read back 0
	// within the poll budget after the divider writes.
	ErrBusUpdateTimeout error
	// ErrPLLNot480 reports an ESP32-S3 frequency switch while the BBPLL is
	// configured at 320 MHz (SYSTEM_CPU_PER_CONF.PLL_FREQ_SEL = 0); the S3
	// selector table is computed for the 480 MHz root only.
	ErrPLLNot480 error
	// ErrUnsupported reports that this build has no CPU frequency backend
	// (a host build or a baremetal target other than the ESP32-C3/S3/S31).
	ErrUnsupported error
)

func initSentinels() {
	if ErrInvalidFreq != nil {
		return
	}
	ErrInvalidFreq = esperr.NewSentinel("esp/pm: unsupported cpu frequency", errInvalidFreq, "")
	ErrInvalidConfig = esperr.NewSentinel("esp/pm: min frequency above max frequency", errInvalidConfig, "")
	ErrInvalidKind = esperr.NewSentinel("esp/pm: invalid lock kind", errInvalidKind, "")
	ErrLockNotHeld = esperr.NewSentinel("esp/pm: lock not held", errLockNotHeld, "")
	ErrNotCPLL = esperr.NewSentinel("esp/pm: cpu clock is not sourced from CPLL", errNotCPLL, "")
	ErrCPLLNot320 = esperr.NewSentinel("esp/pm: CPLL is not configured at 320 MHz", errCPLLNot320, "")
	ErrBusUpdateTimeout = esperr.NewSentinel("esp/pm: soc_clk_update did not commit", errBusUpdateTimeout, "")
	ErrPLLNot480 = esperr.NewSentinel("esp/pm: PLL is not configured at 480 MHz", errPLLNot480, "")
	ErrUnsupported = esperr.NewSentinel("esp/pm: no cpu frequency backend on this target", errUnsupported, "")
}

// errOf maps a backend result code to the package's error value (nil for
// 0). The package's own codes become the sentinels above; any other code is
// forwarded unchanged.
func errOf(code int32) error {
	if code == 0 {
		return nil
	}
	switch code {
	case errInvalidFreq:
		return ErrInvalidFreq
	case errInvalidConfig:
		return ErrInvalidConfig
	case errInvalidKind:
		return ErrInvalidKind
	case errLockNotHeld:
		return ErrLockNotHeld
	case errNotCPLL:
		return ErrNotCPLL
	case errCPLLNot320:
		return ErrCPLLNot320
	case errBusUpdateTimeout:
		return ErrBusUpdateTimeout
	case errPLLNot480:
		return ErrPLLNot480
	case errUnsupported:
		return ErrUnsupported
	}
	return esperr.Coded(code, "")
}

// Kind selects the resource a PM lock protects. The values mirror ESP-IDF's
// esp_pm_lock_type_t.
type Kind uint8

const (
	// CPUFreqMax keeps the core at Config.MaxFreqMHz while held.
	CPUFreqMax Kind = iota
	// APBFreqMax keeps the APB clock at the highest frequency the
	// configured range can reach while held.
	APBFreqMax
	// NoLightSleep keeps the core out of automatic light sleep. It has no
	// frequency effect; while any reference is held the scheduler's idle park
	// stays on the WFI path.
	NoLightSleep

	numKinds = 3
)

// String returns the lock kind's name.
func (k Kind) String() string {
	switch k {
	case CPUFreqMax:
		return "CPUFreqMax"
	case APBFreqMax:
		return "APBFreqMax"
	case NoLightSleep:
		return "NoLightSleep"
	}
	return "Unknown"
}

// Config is the DFS configuration installed by Configure.
type Config struct {
	// MaxFreqMHz is the CPU frequency the policy selects while a CPUFreqMax
	// lock is held: one of the chip's table frequencies.
	MaxFreqMHz int
	// MinFreqMHz is the CPU frequency the policy selects when no CPU
	// frequency lock is held: one of the chip's table frequencies, not above
	// MaxFreqMHz.
	MinFreqMHz int
	// LightSleep requests automatic light sleep while idle: the scheduler's
	// idle park enters light sleep on the LP timer whenever no NoLightSleep
	// lock is held and the earliest deadline is far enough away. Accepted on
	// every target; the S31 idle backend is the one that acts on it.
	LightSleep bool
}

// The package state. pmMu serialises every transition: a lock's reference
// count, the frequency selection and the hardware switch are one atomic
// step, so two locks cannot observe a half-applied policy. The package is
// not reentrant from interrupt context - every entry takes the mutex.
var (
	pmMu sync.Mutex

	configured   bool
	config       Config
	curFreq      int    // frequency of the last hardware switch; 0 = none yet
	switches     uint64 // hardware frequency switches performed
	allLocks     []*Lock
	lockCounts   [numKinds]int // reference counts per lock kind
	lightSleepOn bool          // idle light sleep hook currently enabled

	// lightSleepBusy is an extra veto the idle hook consults before entering
	// light sleep, independent of the lock counts: pkg/esp/core1 installs a
	// probe that reports a core-1 job in flight, which owns the Go heap and
	// relies on the shared clock tree the park would change.
	lightSleepBusy func() bool

	// Counters for the idle light sleeps the S31 hook performed, read back
	// through GetStats. The hook updates them under pmMu.
	lightSleeps  uint64
	lightSleepMs uint64
)

// Lock is a reference-counted PM lock. Acquire and Release pair up; the
// policy sees the lock as held while its count is non-zero. A Lock must be
// created by NewLock and is safe to share between goroutines.
type Lock struct {
	kind Kind
	name string

	// Protected by pmMu.
	count    int
	acquires uint64
	releases uint64
}

// NewLock creates a lock of the given kind. The name is free-form and only
// shows up in DumpLocks. NewLock fails with ErrInvalidKind for a kind
// outside CPUFreqMax, APBFreqMax and NoLightSleep.
func NewLock(kind Kind, name string) (*Lock, error) {
	initSentinels()
	if kind >= numKinds {
		return nil, errOf(errInvalidKind)
	}
	l := &Lock{kind: kind, name: name}
	pmMu.Lock()
	allLocks = append(allLocks, l)
	pmMu.Unlock()
	return l, nil
}

// Kind returns the lock's kind.
func (l *Lock) Kind() Kind { return l.kind }

// Name returns the lock's name.
func (l *Lock) Name() string { return l.name }

// Count returns the lock's current reference count.
func (l *Lock) Count() int {
	pmMu.Lock()
	defer pmMu.Unlock()
	return l.count
}

// Acquire takes one reference on the lock and re-evaluates the DFS policy.
// While the lock is held it keeps the resource its kind names. The call is
// atomic with respect to the policy: if the hardware switch to the selected
// frequency fails, the reference is rolled back and the error is returned.
func (l *Lock) Acquire() error {
	initSentinels()
	pmMu.Lock()
	defer pmMu.Unlock()
	l.count++
	lockCounts[l.kind]++
	if err := reconcileLocked(); err != nil {
		l.count--
		lockCounts[l.kind]--
		return err
	}
	updateLightSleepLocked()
	l.acquires++
	return nil
}

// Release drops one reference on the lock and re-evaluates the DFS policy.
// Releasing a lock whose count is zero is refused with ErrLockNotHeld and
// leaves the state untouched. If the hardware switch that follows the last
// reference fails, the reference is restored and the error is returned.
func (l *Lock) Release() error {
	initSentinels()
	pmMu.Lock()
	defer pmMu.Unlock()
	if l.count == 0 {
		return errOf(errLockNotHeld)
	}
	l.count--
	lockCounts[l.kind]--
	if err := reconcileLocked(); err != nil {
		l.count++
		lockCounts[l.kind]++
		return err
	}
	updateLightSleepLocked()
	l.releases++
	return nil
}

// Configure installs cfg and enables the DFS policy: the core is switched to
// the frequency the policy selects for the current locks right away, and
// follows the policy on every later Acquire and Release. A second call
// replaces the configuration, including the LightSleep request.
//
// Configure is refused without changing any state when a frequency is not
// in the chip's divider table, MinFreqMHz exceeds MaxFreqMHz, or the
// hardware switch fails.
func Configure(cfg Config) error {
	initSentinels()
	if _, ok := dividerFor(cfg.MaxFreqMHz); !ok {
		return errOf(errInvalidFreq)
	}
	if _, ok := dividerFor(cfg.MinFreqMHz); !ok {
		return errOf(errInvalidFreq)
	}
	if cfg.MinFreqMHz > cfg.MaxFreqMHz {
		return errOf(errInvalidConfig)
	}
	pmMu.Lock()
	defer pmMu.Unlock()
	target := selectFreq(cfg, lockCounts[CPUFreqMax] > 0, lockCounts[APBFreqMax] > 0)
	if target != curFreq {
		if err := switchToLocked(target); err != nil {
			return err
		}
	}
	config = cfg
	configured = true
	updateLightSleepLocked()
	return nil
}

// SetCPUFreq switches the CPU to mhz and tells the ROM the new rate. mhz
// must be one of the chip's table frequencies (clock_esp32s31.go on the
// S31, clock_esp32s3.go on the S3).
//
// On the S31 the switch is refused with ErrNotCPLL when the CPU clock source
// is not the CPLL, with ErrCPLLNot320 when the CPLL is not configured at
// 320 MHz (the divider table is computed for that root), and with
// ErrBusUpdateTimeout when soc_clk_update does not commit within the poll
// budget. On the S3 it is refused with ErrPLLNot480 while the BBPLL is
// configured at 320 MHz. On a build without a frequency backend it fails
// with ErrUnsupported.
//
// SetCPUFreq is the bare switch under the lock policy: it ignores the
// configured range and the locks, and the next lock transition puts the
// policy's target back.
func SetCPUFreq(mhz int) error {
	initSentinels()
	if _, ok := dividerFor(mhz); !ok {
		return errOf(errInvalidFreq)
	}
	pmMu.Lock()
	defer pmMu.Unlock()
	return switchToLocked(mhz)
}

// switchToLocked performs the hardware switch unconditionally and records
// it. Caller holds pmMu.
func switchToLocked(mhz int) error {
	if rc := hwSetCPUFreq(mhz); rc != 0 {
		return errOf(rc)
	}
	curFreq = mhz
	switches++
	return nil
}

// reconcileLocked drives the hardware to the frequency the policy selects
// for the current configuration and lock counts. It is a no-op while
// unconfigured and when the core already runs at the selected frequency.
// Caller holds pmMu.
func reconcileLocked() error {
	if !configured {
		return nil
	}
	target := selectFreq(config, lockCounts[CPUFreqMax] > 0, lockCounts[APBFreqMax] > 0)
	if target == curFreq {
		return nil
	}
	return switchToLocked(target)
}

// idleLightSleepAllowedLocked reports whether the scheduler's idle park may
// enter light sleep: LightSleep configured and no NoLightSleep reference
// held. Caller holds pmMu.
func idleLightSleepAllowedLocked() bool {
	return configured && config.LightSleep && lockCounts[NoLightSleep] == 0
}

// SetLightSleepBusyProbe installs (or clears, with nil) a probe the idle
// hook consults before entering automatic light sleep. It lets a subsystem
// veto light sleep for its own busy window without a pm lock transition;
// pkg/esp/core1 reports a core-1 job in flight that way.
func SetLightSleepBusyProbe(probe func() bool) {
	pmMu.Lock()
	lightSleepBusy = probe
	pmMu.Unlock()
}

// idleLightSleepReady reports whether the scheduler's idle hook may enter
// light sleep right now: allowed by Configure and the locks, and no busy
// probe veto. The S31 idle hook calls it on every park, since a busy window
// can begin and end without a lock transition.
func idleLightSleepReady() bool {
	pmMu.Lock()
	ok := idleLightSleepAllowedLocked()
	if ok && lightSleepBusy != nil && lightSleepBusy() {
		ok = false
	}
	pmMu.Unlock()
	return ok
}

// updateLightSleepLocked tells the backend to enable or disable the idle
// light-sleep hook when the allowed state changed. Caller holds pmMu.
func updateLightSleepLocked() {
	allow := idleLightSleepAllowedLocked()
	if allow == lightSleepOn {
		return
	}
	hwSetIdleLightSleep(allow)
	lightSleepOn = allow
}

// HoldNoLightSleep lazily creates the NoLightSleep lock named name in *slot
// and holds one reference on it. The drivers call it before their bring-up
// so the idle park stays on the WFI path while the subsystem that depends on
// the runtime clock is running. Calling it while the reference is already
// held is a no-op.
//
// It returns the Acquire error when the reference could not be taken (the
// policy switch that follows a reference change failed); the lock is already
// stored in *slot, so a later call retries the Acquire.
func HoldNoLightSleep(slot **Lock, name string) error {
	if slot == nil {
		return nil
	}
	if *slot == nil {
		lk, err := NewLock(NoLightSleep, name)
		if err != nil {
			return err
		}
		*slot = lk
	}
	if (*slot).Count() == 0 {
		return (*slot).Acquire()
	}
	return nil
}

// ReleaseNoLightSleep drops the reference HoldNoLightSleep took. Calling it
// with nothing held (or a nil slot) is a no-op. It returns the Release error
// when the reference could not be dropped; the lock then stays held, which
// keeps light sleep suppressed.
func ReleaseNoLightSleep(slot **Lock) error {
	if slot == nil || *slot == nil || (*slot).Count() == 0 {
		return nil
	}
	return (*slot).Release()
}

// sleepTicksToClockTicks converts the LP slow-clock ticks measured across a
// light sleep into the runtime clock's tick domain. slowHz is the calibrated
// LP slow clock rate (sleep.SlowClockHz) and ticksPerUs the runtime clock's
// calibrated ticks per microsecond (llgoTimeTicksPerUs): the elapsed time is
// lp_ticks/slowHz seconds and a second is ticksPerUs*1e6 runtime ticks. The
// result wraps at 32 bits like the runtime clock itself. The scheduler caps
// a single idle park at baremetalIdleMaxTicks (1<<29 runtime ticks, about
// 33 s at 16 MHz: 1/8 of the 32-bit wrap window), which keeps the product
// inside uint64 on the S31's clocks.
func sleepTicksToClockTicks(lpTicks uint64, slowHz, ticksPerUs uint32) uint32 {
	if slowHz == 0 || ticksPerUs == 0 {
		return 0
	}
	return uint32(lpTicks * 1_000_000 * uint64(ticksPerUs) / uint64(slowHz))
}

// Stats is a snapshot of the package's DFS state: the installed
// configuration, the frequency last applied, the switch counter and the
// automatic light-sleep counters.
type Stats struct {
	Configured bool
	MaxFreqMHz int
	MinFreqMHz int
	FreqMHz    int    // last applied CPU frequency; 0 before the first switch
	Switches   uint64 // hardware frequency switches performed
	// LightSleep reports whether the idle light-sleep hook is currently
	// enabled (LightSleep configured and no NoLightSleep lock held). A busy
	// core-1 job vetoes each idle park on top of that; the hook stays
	// installed across the veto.
	LightSleep bool
	// LightSleepConfigured reports whether pm.Configure asked for automatic
	// light sleep, independent of the NoLightSleep locks: drivers that tune
	// their wait granularity for light sleep use it to tell "not configured"
	// from "configured but currently vetoed by a lock".
	LightSleepConfigured bool
	// LightSleeps counts the idle light sleeps the S31 hook entered.
	LightSleeps uint64
	// LightSleepMs is the LP timer time spent in those idle light sleeps.
	LightSleepMs uint64
}

// GetStats returns a snapshot of the DFS state.
func GetStats() Stats {
	pmMu.Lock()
	defer pmMu.Unlock()
	return Stats{
		Configured:           configured,
		MaxFreqMHz:           config.MaxFreqMHz,
		MinFreqMHz:           config.MinFreqMHz,
		FreqMHz:              curFreq,
		Switches:             switches,
		LightSleep:           lightSleepOn,
		LightSleepConfigured: config.LightSleep,
		LightSleeps:          lightSleeps,
		LightSleepMs:         lightSleepMs,
	}
}

// DumpLocks renders the policy state and every lock created by NewLock, one
// record per line, for console debugging:
//
//	pm: freq=80MHz max=320 min=80 configured=true switches=3
//	lock CPUFreqMax "wifi" count=1 acquires=2 releases=1
func DumpLocks() string {
	pmMu.Lock()
	defer pmMu.Unlock()

	dst := make([]byte, 0, 64+32*len(allLocks))
	dst = append(dst, "pm: freq="...)
	dst = appendUint(dst, uint64(curFreq))
	dst = append(dst, "MHz max="...)
	dst = appendUint(dst, uint64(config.MaxFreqMHz))
	dst = append(dst, " min="...)
	dst = appendUint(dst, uint64(config.MinFreqMHz))
	dst = append(dst, " configured="...)
	if configured {
		dst = append(dst, "true"...)
	} else {
		dst = append(dst, "false"...)
	}
	dst = append(dst, " switches="...)
	dst = appendUint(dst, switches)
	for _, l := range allLocks {
		dst = append(dst, "\nlock "...)
		dst = append(dst, l.kind.String()...)
		dst = append(dst, ` "`...)
		dst = append(dst, l.name...)
		dst = append(dst, `" count=`...)
		dst = appendUint(dst, uint64(l.count))
		dst = append(dst, " acquires="...)
		dst = appendUint(dst, l.acquires)
		dst = append(dst, " releases="...)
		dst = appendUint(dst, l.releases)
	}
	return string(dst)
}

// appendUint appends v in decimal to dst. The package keeps its debug
// output free of strconv, like the rest of pkg/esp.
func appendUint(dst []byte, v uint64) []byte {
	if v == 0 {
		return append(dst, '0')
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return append(dst, buf[i:]...)
}
