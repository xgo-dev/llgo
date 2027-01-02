package nimble

import "testing"

// fakeSleepHooks records the platform calls the sleep handshake makes.
type fakeSleepHooks struct {
	acquireErr  error
	releaseErr  error
	acquires    int
	releases    int
	phyDisables int
	phyEnables  int
	clockSyncs  int
	notifyCalls int
}

func (f *fakeSleepHooks) install(c *sleepCtrl) {
	c.acquire = func() error {
		f.acquires++
		return f.acquireErr
	}
	c.release = func() error {
		f.releases++
		return f.releaseErr
	}
	c.phyDisable = func() { f.phyDisables++ }
	c.phyEnable = func() { f.phyEnables++ }
	c.clockSync = func() { f.clockSyncs++ }
	c.notify = func() { f.notifyCalls++ }
}

func newTestSleepCtrl(f *fakeSleepHooks) *sleepCtrl {
	c := &sleepCtrl{}
	f.install(c)
	return c
}

func TestSleepPhase1Deadline(t *testing.T) {
	f := &fakeSleepHooks{}
	c := newTestSleepCtrl(f)
	c.start()
	f.notifyCalls = 0

	// A 100 ms sleep: the uncertainty is 1/2048 of the window, floored at
	// sleepMinUncertaintyUs (6 ms).
	c.phase1(100_000, 1_000)
	if c.pending.Load() == 0 || c.deadline.Load() != 1_000+100_000-sleepMinUncertaintyUs {
		t.Fatalf("phase1(100ms): pending=%d deadline=%d", c.pending.Load(), c.deadline.Load())
	}
	if f.notifyCalls != 1 {
		t.Fatalf("phase1 notify calls = %d, want 1", f.notifyCalls)
	}
	if got := c.step(1_000); got != 100_000-sleepMinUncertaintyUs {
		t.Fatalf("step at start = %d, want %d", got, 100_000-sleepMinUncertaintyUs)
	}

	// A 40 s sleep: the proportional uncertainty (40e6 >> 11) wins.
	c.phase1(40_000_000, 5_000)
	want := int64(5_000 + 40_000_000 - 40_000_000>>11)
	if got := c.deadline.Load(); got != want {
		t.Fatalf("phase1(40s): deadline=%d, want %d", got, want)
	}

	// A sleep shorter than the floor fires immediately (CPU stays awake).
	c.phase1(3_000, 7_000)
	if got := c.deadline.Load(); got != 7_000 {
		t.Fatalf("phase1(3ms): deadline=%d, want now (7000)", got)
	}

	// Zero lpcycles is ignored.
	c.deadline.Store(123)
	c.pending.Store(0)
	c.phase1(0, 9_000)
	if c.pending.Load() != 0 || c.deadline.Load() != 123 {
		t.Fatalf("phase1(0) changed state: pending=%d deadline=%d", c.pending.Load(), c.deadline.Load())
	}
}

func TestSleepCycle(t *testing.T) {
	f := &fakeSleepHooks{}
	c := newTestSleepCtrl(f)
	c.start()
	if !c.held() || c.isSleeping() || c.phyOn.Load() != 1 {
		t.Fatalf("after start: held=%v sleeping=%v phyOn=%d", c.held(), c.isSleeping(), c.phyOn.Load())
	}

	c.phase1(100_000, 0)
	c.phase2()
	if !c.isSleeping() || c.phyOn.Load() != 0 || c.held() {
		t.Fatalf("after phase2: sleeping=%v phyOn=%d held=%v", c.isSleeping(), c.phyOn.Load(), c.held())
	}
	if f.phyDisables != 1 || f.releases != 1 {
		t.Fatalf("phase2 hooks: phyDisables=%d releases=%d", f.phyDisables, f.releases)
	}

	// Before the deadline nothing happens.
	if got := c.step(50_000); got != 94_000-50_000 {
		t.Fatalf("step(50ms) = %d, want %d", got, 94_000-50_000)
	}
	if f.acquires != 0 || c.held() {
		t.Fatalf("wake-ahead fired early: acquires=%d held=%v", f.acquires, c.held())
	}

	// At the deadline the handshake takes the reference back (CPU awake).
	if got := c.step(94_000); got != 0 {
		t.Fatalf("step(deadline) = %d, want 0", got)
	}
	if f.acquires != 1 || !c.held() || c.pending.Load() != 0 {
		t.Fatalf("wake-ahead: acquires=%d held=%v pending=%d", f.acquires, c.held(), c.pending.Load())
	}

	// phase3 sees the reference already held, powers the PHY and syncs the
	// sleep clock.
	c.phase3()
	if c.isSleeping() || c.phyOn.Load() != 1 || f.phyEnables != 1 || f.clockSyncs != 1 {
		t.Fatalf("phase3: sleeping=%v phyOn=%d phyEnables=%d clockSyncs=%d",
			c.isSleeping(), c.phyOn.Load(), f.phyEnables, f.clockSyncs)
	}
	if f.acquires != 1 {
		t.Fatalf("phase3 re-acquired an already held lock: acquires=%d", f.acquires)
	}

	// The next sleep cycle releases and re-acquires again.
	c.phase1(100_000, 200_000)
	c.phase2()
	if f.releases != 2 || c.held() {
		t.Fatalf("second phase2: releases=%d held=%v", f.releases, c.held())
	}
}

func TestSleepWakeAheadWhenControllerAwake(t *testing.T) {
	f := &fakeSleepHooks{}
	c := newTestSleepCtrl(f)
	c.start()
	c.phase1(100_000, 0) // armed while the controller is still awake
	if got := c.step(94_000); got != 0 {
		t.Fatalf("step = %d, want 0", got)
	}
	if f.acquires != 0 || !c.held() || c.pending.Load() != 0 {
		t.Fatalf("awake wake-ahead: acquires=%d held=%v pending=%d", f.acquires, c.held(), c.pending.Load())
	}
}

func TestSleepHoldKeepsLock(t *testing.T) {
	f := &fakeSleepHooks{}
	c := newTestSleepCtrl(f)
	c.start()
	c.setHold(true)
	if !c.held() || f.acquires != 0 {
		t.Fatalf("hold on awake: held=%v acquires=%d", c.held(), f.acquires)
	}

	c.phase1(100_000, 0)
	c.phase2()
	if !c.isSleeping() || !c.held() || f.releases != 0 {
		t.Fatalf("phase2 under hold: sleeping=%v held=%v releases=%d", c.isSleeping(), c.held(), f.releases)
	}
	if f.phyDisables != 1 {
		t.Fatalf("phase2 under hold did not power down the PHY: %d", f.phyDisables)
	}

	// The wake-ahead timer fires but the reference is already held.
	if got := c.step(94_000); got != 0 || f.acquires != 0 {
		t.Fatalf("wake-ahead under hold: step=%d acquires=%d", got, f.acquires)
	}
	c.phase3()
	if !c.held() || f.phyEnables != 1 {
		t.Fatalf("phase3 under hold: held=%v phyEnables=%d", c.held(), f.phyEnables)
	}

	// Turning the hold off hands the lock back at the next sleep entry.
	c.setHold(false)
	c.phase1(100_000, 200_000)
	c.phase2()
	if c.held() || f.releases != 1 {
		t.Fatalf("phase2 after hold off: held=%v releases=%d", c.held(), f.releases)
	}
}

func TestSleepHoldWhileSleeping(t *testing.T) {
	f := &fakeSleepHooks{}
	c := newTestSleepCtrl(f)
	c.start()
	c.phase1(100_000, 0)
	c.phase2()
	if c.held() {
		t.Fatal("phase2 should have dropped the reference")
	}
	// A connection starts while the controller is asleep: take the
	// reference back right away so the CPU stays awake.
	c.setHold(true)
	if !c.held() || f.acquires != 1 {
		t.Fatalf("hold on while sleeping: held=%v acquires=%d", c.held(), f.acquires)
	}
	// The wake-ahead deadline no longer needs to acquire anything.
	if got := c.step(94_000); got != 0 || f.acquires != 1 {
		t.Fatalf("wake-ahead after hold: step=%d acquires=%d", got, f.acquires)
	}
}

func TestSleepAcquireFailureRetries(t *testing.T) {
	f := &fakeSleepHooks{acquireErr: errSleepTest}
	c := newTestSleepCtrl(f)
	c.start()
	c.phase1(100_000, 0)
	c.phase2()
	if got := c.step(94_000); got != sleepRetryUs {
		t.Fatalf("step after failed acquire = %d, want %d", got, sleepRetryUs)
	}
	if c.held() || c.pending.Load() != 1 || c.deadline.Load() != 94_000+sleepRetryUs {
		t.Fatalf("retry state: held=%v pending=%d deadline=%d", c.held(), c.pending.Load(), c.deadline.Load())
	}
	// The PM recovers: the next attempt succeeds.
	f.acquireErr = nil
	if got := c.step(94_000 + sleepRetryUs); got != 0 {
		t.Fatalf("step after recovery = %d, want 0", got)
	}
	if !c.held() || c.pending.Load() != 0 {
		t.Fatalf("recovered acquire: held=%v pending=%d", c.held(), c.pending.Load())
	}
	if f.acquires != 2 {
		t.Fatalf("acquire attempts = %d, want 2", f.acquires)
	}
}

func TestSleepAcquireFailureGivesUp(t *testing.T) {
	f := &fakeSleepHooks{acquireErr: errSleepTest}
	c := newTestSleepCtrl(f)
	c.start()
	c.phase1(100_000, 0)
	c.phase2()
	now := int64(94_000)
	for i := 0; i < sleepMaxRetries-1; i++ {
		if got := c.step(now); got != sleepRetryUs {
			t.Fatalf("retry %d: step = %d, want %d", i, got, sleepRetryUs)
		}
		now += sleepRetryUs
	}
	if got := c.step(now); got != 0 {
		t.Fatalf("step after giving up = %d, want 0", got)
	}
	if c.pending.Load() != 0 || c.held() {
		t.Fatalf("after giving up: pending=%d held=%v", c.pending.Load(), c.held())
	}
	if f.acquires != sleepMaxRetries {
		t.Fatalf("acquire attempts = %d, want %d", f.acquires, sleepMaxRetries)
	}
}

func TestSleepReleaseFailureKeepsLock(t *testing.T) {
	f := &fakeSleepHooks{releaseErr: errSleepTest}
	c := newTestSleepCtrl(f)
	c.start()
	c.phase2()
	if !c.held() {
		t.Fatal("failed release must keep the reference held")
	}
	if !c.isSleeping() || c.phyOn.Load() != 0 {
		t.Fatalf("phase2 state: sleeping=%v phyOn=%d", c.isSleeping(), c.phyOn.Load())
	}
}

func TestSleepPhase3AcquireRetries(t *testing.T) {
	f := &fakeSleepHooks{acquireErr: errSleepTest}
	c := newTestSleepCtrl(f)
	c.start()
	c.phase2()
	// phase3 retries a failed acquire up to 3 times; it still restores the
	// PHY and syncs the clock.
	c.phase3()
	if f.acquires != 3 {
		t.Fatalf("phase3 acquire attempts = %d, want 3", f.acquires)
	}
	if c.held() {
		t.Fatal("phase3 must not report a reference it failed to take")
	}
	if f.phyEnables != 1 || f.clockSyncs != 1 {
		t.Fatalf("phase3 restore: phyEnables=%d clockSyncs=%d", f.phyEnables, f.clockSyncs)
	}

	// Recovery on the second attempt.
	f.acquireErr = nil
	c.phase2()
	attempts := f.acquires
	f.acquireErr = errSleepTest
	// Fail once, then succeed: emulate with a counting acquire.
	fail := 1
	c.acquire = func() error {
		if fail > 0 {
			fail--
			return errSleepTest
		}
		return nil
	}
	c.phase3()
	if !c.held() || f.acquires != attempts {
		t.Fatalf("phase3 retry recovery: held=%v", c.held())
	}
}

func TestSleepStopAndRestart(t *testing.T) {
	f := &fakeSleepHooks{}
	c := newTestSleepCtrl(f)
	c.start()
	c.phase1(100_000, 0)
	c.phase2()
	c.stop()
	if got := c.step(94_000); got != 0 {
		t.Fatalf("step after stop = %d, want 0", got)
	}
	if c.pending.Load() != 0 {
		t.Fatalf("stop left pending=%d", c.pending.Load())
	}
	// A phase1 after stop is ignored.
	c.phase1(100_000, 100_000)
	if c.pending.Load() != 0 {
		t.Fatal("phase1 after stop armed a deadline")
	}
	// phase3 still restores the PHY and the reference for Deinit.
	c.phase3()
	if !c.held() || c.phyOn.Load() != 1 || f.phyEnables != 1 {
		t.Fatalf("phase3 after stop: held=%v phyOn=%d phyEnables=%d", c.held(), c.phyOn.Load(), f.phyEnables)
	}

	// Restart (Deinit followed by Init) resets the handshake.
	c.start()
	if !c.held() || c.isSleeping() || c.pending.Load() != 0 || c.stopped.Load() != 0 {
		t.Fatalf("restart state: held=%v sleeping=%v pending=%d stopped=%d",
			c.held(), c.isSleeping(), c.pending.Load(), c.stopped.Load())
	}
	c.phase1(100_000, 200_000)
	if c.pending.Load() != 1 {
		t.Fatal("phase1 after restart did not arm a deadline")
	}
}

func TestSleepCallbacksBeforeStart(t *testing.T) {
	f := &fakeSleepHooks{}
	c := newTestSleepCtrl(f)
	// Before Init hands the handshake the reference, the controller sleep
	// callbacks must not touch the lock or the PHY.
	c.phase1(100_000, 0)
	c.phase2()
	c.phase3()
	if c.pending.Load() != 0 || c.isSleeping() || c.held() {
		t.Fatalf("pre-start state: pending=%d sleeping=%v held=%v", c.pending.Load(), c.isSleeping(), c.held())
	}
	if f.acquires != 0 || f.releases != 0 || f.phyDisables != 0 || f.phyEnables != 0 || f.clockSyncs != 0 {
		t.Fatalf("pre-start hooks called: %+v", f)
	}
}

type sleepTestError struct{}

func (sleepTestError) Error() string { return "pm switch timeout" }

var errSleepTest = sleepTestError{}
