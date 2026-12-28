// Host-build tests for the sleep surface. A host build has no PMU, so
// nothing here claims a chip sleeps: the tests pin what the pure-Go layer
// owns - the duration and pin validation, the wakeup-source state
// machine, the tick conversion, the wake-cause decision, and the
// honest-stub contract.
package sleep

import (
	"errors"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func resetState() {
	timerArmed = false
	timerDur = 0
	gpioMask = 0
	gpioLevel = 0
	touchArmed = false
	touchChan = 0
	touchThresh = 0
	lpCoreArmed = false
	lightSlept = false
}

func TestEnableTimerValidation(t *testing.T) {
	resetState()
	bad := []time.Duration{-time.Second, 0, time.Microsecond, MinSleepDuration - 1, MaxSleepDuration + 1}
	for _, d := range bad {
		err := EnableTimer(d)
		if !errors.Is(err, ErrInvalidDuration) {
			t.Fatalf("EnableTimer(%v) = %v, want ErrInvalidDuration", d, err)
		}
		if esperr.Code(err) != errInvalidDuration {
			t.Fatalf("EnableTimer(%v) code = %#x, want %#x", d, esperr.Code(err), errInvalidDuration)
		}
		if timerArmed {
			t.Fatalf("EnableTimer(%v) armed the timer after refusal", d)
		}
	}
	if err := EnableTimer(MinSleepDuration); err != nil {
		t.Fatalf("EnableTimer(min) = %v", err)
	}
	if !timerArmed || timerDur != MinSleepDuration {
		t.Fatalf("EnableTimer(min) state armed=%v dur=%v", timerArmed, timerDur)
	}
	if err := EnableTimer(5 * time.Second); err != nil || timerDur != 5*time.Second {
		t.Fatalf("EnableTimer(5s) = %v dur=%v", err, timerDur)
	}
	DisableTimer()
	if timerArmed || timerDur != 0 {
		t.Fatalf("DisableTimer left armed=%v dur=%v", timerArmed, timerDur)
	}
}

func TestEnableGPIOValidation(t *testing.T) {
	resetState()
	for _, pin := range []int{-1, 8, 100} {
		err := EnableGPIO(pin, LevelLow)
		if !errors.Is(err, ErrInvalidPin) || esperr.Code(err) != errInvalidPin {
			t.Fatalf("EnableGPIO(%d) = %v code=%#x, want ErrInvalidPin", pin, err, esperr.Code(err))
		}
		if gpioMask != 0 {
			t.Fatalf("EnableGPIO(%d) armed a pin after refusal", pin)
		}
	}
	err := EnableGPIO(3, Level(2))
	if !errors.Is(err, ErrInvalidLevel) || esperr.Code(err) != errInvalidLevel {
		t.Fatalf("EnableGPIO(3,2) = %v code=%#x, want ErrInvalidLevel", err, esperr.Code(err))
	}
	if err := EnableGPIO(0, LevelHigh); err != nil {
		t.Fatalf("EnableGPIO(0,high) = %v", err)
	}
	if err := EnableGPIO(7, LevelLow); err != nil {
		t.Fatalf("EnableGPIO(7,low) = %v", err)
	}
	if gpioMask != 0x81 || gpioLevel != 0x01 {
		t.Fatalf("gpio mask=%#x level=%#x, want 0x81/0x01", gpioMask, gpioLevel)
	}
	// Re-arming a pin with the other level replaces its level, not its mask.
	if err := EnableGPIO(0, LevelLow); err != nil {
		t.Fatalf("EnableGPIO(0,low) = %v", err)
	}
	if gpioMask != 0x81 || gpioLevel != 0x00 {
		t.Fatalf("re-arm mask=%#x level=%#x, want 0x81/0x00", gpioMask, gpioLevel)
	}
	DisableGPIO()
	if gpioMask != 0 || gpioLevel != 0 {
		t.Fatalf("DisableGPIO left mask=%#x level=%#x", gpioMask, gpioLevel)
	}
}

func TestEnableTouchValidation(t *testing.T) {
	resetState()
	for _, ch := range []int{-1, MinTouchChannel - 1, MaxTouchChannel + 1, 100} {
		err := EnableTouch(ch, 100)
		if !errors.Is(err, ErrInvalidTouchChannel) || esperr.Code(err) != errInvalidTouchCh {
			t.Fatalf("EnableTouch(%d) = %v code=%#x, want ErrInvalidTouchChannel", ch, err, esperr.Code(err))
		}
		if touchArmed {
			t.Fatalf("EnableTouch(%d) armed touch after refusal", ch)
		}
	}
	for _, th := range []uint32{0, 0x10000, 0xFFFFFFFF} {
		err := EnableTouch(2, th)
		if !errors.Is(err, ErrInvalidTouchThreshold) || esperr.Code(err) != errInvalidThresh {
			t.Fatalf("EnableTouch(2, %#x) = %v code=%#x, want ErrInvalidTouchThreshold", th, err, esperr.Code(err))
		}
		if touchArmed {
			t.Fatalf("EnableTouch(2, %#x) armed touch after refusal", th)
		}
	}
	if err := EnableTouch(MinTouchChannel, 1); err != nil {
		t.Fatalf("EnableTouch(min) = %v", err)
	}
	if !touchArmed || touchChan != 0 || touchThresh != 1 {
		t.Fatalf("EnableTouch(min) state armed=%v chan=%d thresh=%d", touchArmed, touchChan, touchThresh)
	}
	if err := EnableTouch(MaxTouchChannel, 0xFFFF); err != nil || touchChan != MaxTouchChannel || touchThresh != 0xFFFF {
		t.Fatalf("EnableTouch(max) = %v chan=%d thresh=%d", err, touchChan, touchThresh)
	}
	DisableTouch()
	if touchArmed || touchChan != 0 || touchThresh != 0 {
		t.Fatalf("DisableTouch left armed=%v chan=%d thresh=%d", touchArmed, touchChan, touchThresh)
	}
}

func TestDisableAllAndWakeMask(t *testing.T) {
	resetState()
	if wakeMask() != 0 {
		t.Fatalf("empty wakeMask = %#x", wakeMask())
	}
	_ = EnableTimer(time.Second)
	if wakeMask() != uint32(CauseTimer) {
		t.Fatalf("timer wakeMask = %#x", wakeMask())
	}
	_ = EnableGPIO(2, LevelHigh)
	if wakeMask() != uint32(CauseTimer|CauseGPIO) {
		t.Fatalf("timer+gpio wakeMask = %#x", wakeMask())
	}
	if err := EnableTouch(4, 100); err != nil {
		t.Fatalf("EnableTouch = %v", err)
	}
	if wakeMask() != uint32(CauseTimer|CauseGPIO|CauseTouch) {
		t.Fatalf("timer+gpio+touch wakeMask = %#x", wakeMask())
	}
	DisableAll()
	if wakeMask() != 0 || gpioMask != 0 || timerArmed || touchArmed {
		t.Fatalf("DisableAll left wakeMask=%#x gpio=%#x armed=%v touch=%v", wakeMask(), gpioMask, timerArmed, touchArmed)
	}
}

func TestEnableLPCore(t *testing.T) {
	resetState()
	if CauseLPCore != 1<<0 {
		t.Fatalf("CauseLPCore = %#x, want BIT(0) (PMU_LP_CORE_WAKEUP_HP_EN)", CauseLPCore)
	}
	if validCauseMask&uint32(CauseLPCore) == 0 {
		t.Fatalf("validCauseMask = %#x lacks CauseLPCore", validCauseMask)
	}
	EnableLPCore()
	if !lpCoreArmed || wakeMask() != uint32(CauseLPCore) {
		t.Fatalf("EnableLPCore armed=%v mask=%#x", lpCoreArmed, wakeMask())
	}
	_ = EnableTimer(time.Second)
	if wakeMask() != uint32(CauseLPCore|CauseTimer) {
		t.Fatalf("lp core+timer wakeMask = %#x", wakeMask())
	}
	DisableLPCore()
	if lpCoreArmed || wakeMask() != uint32(CauseTimer) {
		t.Fatalf("DisableLPCore left armed=%v mask=%#x", lpCoreArmed, wakeMask())
	}
	EnableLPCore()
	DisableAll()
	if lpCoreArmed || wakeMask() != 0 {
		t.Fatalf("DisableAll left lp core armed=%v mask=%#x", lpCoreArmed, wakeMask())
	}
}

func TestTimerTicks(t *testing.T) {
	resetState()
	if got := timerTicks(136000); got != 0 {
		t.Fatalf("disarmed timerTicks = %d, want 0", got)
	}
	_ = EnableTimer(time.Second)
	if got := timerTicks(136000); got != 136000 {
		t.Fatalf("1s tick count = %d, want 136000", got)
	}
	if got := timerTicks(32768); got != 32768 {
		t.Fatalf("1s at 32k = %d, want 32768", got)
	}
	if got := timerTicks(0); got != 0 {
		t.Fatalf("zero hz tick count = %d, want 0", got)
	}
	// Sub-tick durations round up to one tick instead of arming 0.
	_ = EnableTimer(MinSleepDuration)
	if got := timerTicks(136000); got != 136 {
		t.Fatalf("1ms tick count = %d, want 136", got)
	}
	_ = EnableTimer(5 * time.Second)
	if got := timerTicks(136000); got != 5*136000 {
		t.Fatalf("5s tick count = %d", got)
	}
	// A duration that overflows the 48-bit comparator clamps to its max.
	_ = EnableTimer(MaxSleepDuration)
	if got := timerTicks(10_000_000); got != maxTimerTicks {
		t.Fatalf("clamped tick count = %d, want %#x", got, maxTimerTicks)
	}
}

func TestCauseHas(t *testing.T) {
	c := CauseTimer | CauseGPIO | CauseTouch
	if !c.Has(CauseTimer) || !c.Has(CauseGPIO) || !c.Has(CauseTouch) || !c.Has(CauseTimer|CauseTouch) {
		t.Fatalf("Has failed on %#x", c)
	}
	if CauseTimer.Has(CauseGPIO) || CauseNone.Has(CauseTimer) {
		t.Fatalf("Has matched a source that is not set")
	}
}

func TestWakeCause(t *testing.T) {
	if got := wakeCause(0x01, uint32(CauseTimer), false); got != CauseNone {
		t.Fatalf("cold boot WakeCause = %#x, want none", got)
	}
	if got := wakeCause(resetCauseDeepSleep, uint32(CauseTimer), false); got != CauseTimer {
		t.Fatalf("deep sleep timer WakeCause = %#x", got)
	}
	if got := wakeCause(resetCauseDeepSleep, uint32(CauseGPIO), false); got != CauseGPIO {
		t.Fatalf("deep sleep gpio WakeCause = %#x", got)
	}
	// Stale status bits from other sources are masked out.
	if got := wakeCause(resetCauseDeepSleep, uint32(CauseTimer|CauseGPIO)|1<<2|1<<9, false); got != CauseTimer|CauseGPIO {
		t.Fatalf("masked WakeCause = %#x", got)
	}
	if got := wakeCause(resetCauseDeepSleep, uint32(CauseTouch), false); got != CauseTouch {
		t.Fatalf("deep sleep touch WakeCause = %#x", got)
	}
	if got := wakeCause(resetCauseDeepSleep, uint32(CauseLPCore), false); got != CauseLPCore {
		t.Fatalf("deep sleep lp core WakeCause = %#x", got)
	}
	// A light sleep wake makes the status meaningful without a reset.
	if got := wakeCause(0x01, uint32(CauseTimer), true); got != CauseTimer {
		t.Fatalf("light sleep WakeCause = %#x", got)
	}
	// CauseNone when nothing matched.
	if got := wakeCause(resetCauseDeepSleep, 1<<2, false); got != CauseNone {
		t.Fatalf("no valid source = %#x, want none", got)
	}
}

func TestErrOf(t *testing.T) {
	if errOf(0) != nil {
		t.Fatalf("errOf(0) != nil")
	}
	cases := []struct {
		code int32
		want error
	}{
		{errInvalidDuration, ErrInvalidDuration},
		{errInvalidPin, ErrInvalidPin},
		{errInvalidLevel, ErrInvalidLevel},
		{errSleepRejected, ErrSleepRejected},
		{errInvalidTouchCh, ErrInvalidTouchChannel},
		{errInvalidThresh, ErrInvalidTouchThreshold},
	}
	for _, c := range cases {
		err := errOf(c.code)
		if !errors.Is(err, c.want) {
			t.Fatalf("errOf(%#x) = %v, want %v", c.code, err, c.want)
		}
	}
	// Any other code forwards with its raw value visible.
	err := errOf(0x102)
	if err == nil || esperr.Code(err) != 0x102 {
		t.Fatalf("errOf(0x102) = %v code=%#x", err, esperr.Code(err))
	}
	if ErrInvalidDuration == nil || ErrInvalidPin == nil || ErrInvalidLevel == nil ||
		ErrSleepRejected == nil || ErrInvalidTouchChannel == nil || ErrInvalidTouchThreshold == nil {
		t.Fatalf("sentinels not built")
	}
}

func TestDefaultStubBindings(t *testing.T) {
	resetState()
	if code := hwEnter(sleepReq{deep: true}); code != errUnsupported {
		t.Fatalf("hwEnter default = %#x", code)
	}
	if hwWakeupStatus() != 0 || hwResetCause() != 0 || hwSlowClockHz() != 0 || hwTicks() != 0 {
		t.Fatalf("stub getters not zero")
	}
	_ = EnableTimer(time.Second)
	if err := DeepSleep(); esperr.Code(err) != errUnsupported {
		t.Fatalf("DeepSleep stub = %v", err)
	}
	if err := LightSleep(); esperr.Code(err) != errUnsupported {
		t.Fatalf("LightSleep stub = %v", err)
	}
	if lightSlept {
		t.Fatalf("failed light sleep set lightSlept")
	}
	// The public getters forward to the backend bindings.
	if got := ResetCause(); got != 0 {
		t.Fatalf("ResetCause stub = %d", got)
	}
	if got := Ticks(); got != 0 {
		t.Fatalf("Ticks stub = %d", got)
	}
	if got := SlowClockHz(); got != 0 {
		t.Fatalf("SlowClockHz stub = %d", got)
	}
	if got := WakeCause(); got != CauseNone {
		t.Fatalf("WakeCause stub = %#x", got)
	}
	if got := Retention(); got != nil {
		t.Fatalf("Retention stub = %v, want nil", got)
	}
}

func TestBackendCalls(t *testing.T) {
	resetState()
	var (
		got   sleepReq
		calls int
	)
	override(t, &hwSlowClockHz, func() uint32 { return 136000 })
	override(t, &hwEnter, func(req sleepReq) int32 {
		calls++
		got = req
		if req.deep {
			return errSleepRejected
		}
		return 0
	})
	_ = EnableTimer(2 * time.Second)
	if err := EnableGPIO(4, LevelHigh); err != nil {
		t.Fatalf("EnableGPIO = %v", err)
	}
	if err := EnableTouch(3, 150); err != nil {
		t.Fatalf("EnableTouch = %v", err)
	}
	if err := LightSleep(); err != nil {
		t.Fatalf("LightSleep = %v", err)
	}
	if calls != 1 || got.deep || got.wakeMask != uint32(CauseTimer|CauseGPIO|CauseTouch) ||
		got.timerTicks != 2*136000 || got.gpioMask != 1<<4 || got.gpioLevel != 1<<4 ||
		got.touchChan != 3 || got.touchThresh != 150 {
		t.Fatalf("LightSleep req deep=%v mask=%#x ticks=%d gpio=%#x/%#x touch=%d/%d",
			got.deep, got.wakeMask, got.timerTicks, got.gpioMask, got.gpioLevel, got.touchChan, got.touchThresh)
	}
	if !lightSlept {
		t.Fatalf("successful LightSleep did not mark the light wake")
	}

	// DeepSleep passes the deep flag; a returning request is a rejection.
	if err := DeepSleep(); !errors.Is(err, ErrSleepRejected) {
		t.Fatalf("DeepSleep = %v, want ErrSleepRejected", err)
	}
	if calls != 2 || !got.deep {
		t.Fatalf("DeepSleep args calls=%d deep=%v", calls, got.deep)
	}

	// A light sleep rejected by the PMU returns the sentinel and does not
	// mark a wake.
	lightSlept = false
	override(t, &hwEnter, func(sleepReq) int32 { return errSleepRejected })
	if err := LightSleep(); !errors.Is(err, ErrSleepRejected) {
		t.Fatalf("rejected LightSleep = %v", err)
	}
	if lightSlept {
		t.Fatalf("rejected light sleep marked lightSlept")
	}

	// Retention forwards the backend slice unchanged.
	want := make([]byte, 16)
	override(t, &hwRetention, func() []byte { return want })
	if got := Retention(); len(got) != len(want) || &got[0] != &want[0] {
		t.Fatalf("Retention did not return the backend slice")
	}

	// Getter forwarding with a scripted backend.
	override(t, &hwResetCause, func() uint32 { return resetCauseDeepSleep })
	override(t, &hwWakeupStatus, func() uint32 { return uint32(CauseTimer) })
	override(t, &hwTicks, func() uint64 { return 42 })
	override(t, &hwSlowClockHz, func() uint32 { return 136001 })
	if got := ResetCause(); got != resetCauseDeepSleep {
		t.Fatalf("ResetCause = %#x", got)
	}
	if got := WakeCause(); got != CauseTimer {
		t.Fatalf("WakeCause = %#x", got)
	}
	if got := Ticks(); got != 42 {
		t.Fatalf("Ticks = %d", got)
	}
	if got := SlowClockHz(); got != 136001 {
		t.Fatalf("SlowClockHz = %d", got)
	}
}

// override swaps a package-level backend binding for the duration of a test.
func override[V any](t *testing.T, target *V, fake V) {
	t.Helper()
	old := *target
	*target = fake
	t.Cleanup(func() { *target = old })
}
