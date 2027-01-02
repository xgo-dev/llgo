// Host-build tests pinning the NimBLE driver's NoLightSleep lock: it is held
// from before the blocking bring-up to Deinit, and released on every Init
// failure path.
package ble

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

func resetBLENoLightSleep(t *testing.T) {
	t.Helper()
	if noLightSleep != nil {
		_ = pm.ReleaseNoLightSleep(&noLightSleep)
	}
	noLightSleep = nil
	t.Cleanup(func() {
		if noLightSleep != nil {
			_ = pm.ReleaseNoLightSleep(&noLightSleep)
		}
		noLightSleep = nil
	})
}

func TestInitAndDeinitHoldNoLightSleep(t *testing.T) {
	resetBLENoLightSleep(t)

	// The lock is held while initHost blocks and dropped again on failure.
	inInit := -1
	override(t, &initHost, func() int32 {
		if noLightSleep != nil {
			inInit = noLightSleep.Count()
		}
		return 0x101
	})
	if err := Init(); errCodeOf(err) != 0x101 {
		t.Fatalf("Init(error) = %v", err)
	}
	if inInit != 1 {
		t.Fatalf("NoLightSleep count inside initHost() = %d, want 1", inInit)
	}
	if noLightSleep == nil || noLightSleep.Count() != 0 {
		t.Fatalf("failed Init left the lock held: %+v", noLightSleep)
	}

	// Every post-initHost failure releases it again: sync status error,
	// controller reset, and the sync timeout.
	failures := []struct {
		name string
		init func() int32
	}{
		{"sync status", func() int32 {
			dispatch(Event{Kind: EvSync, Status: 0x03})
			return 0
		}},
		{"controller reset", func() int32 {
			dispatch(Event{Kind: EvReset})
			return 0
		}},
	}
	for _, f := range failures {
		override(t, &initHost, f.init)
		if err := Init(); err == nil {
			t.Fatalf("Init(%s) = nil, want error", f.name)
		}
		if noLightSleep == nil || noLightSleep.Count() != 0 {
			t.Fatalf("Init(%s) left the lock held: %+v", f.name, noLightSleep)
		}
	}
	advanceClock(t)
	override(t, &initHost, func() int32 { return 0 })
	if err := Init(); err != ErrTimeout {
		t.Fatalf("Init(timeout) = %v, want ErrTimeout", err)
	}
	if noLightSleep == nil || noLightSleep.Count() != 0 {
		t.Fatalf("timed-out Init left the lock held: %+v", noLightSleep)
	}

	// A successful Init keeps one reference across a repeated Init.
	override(t, &initHost, func() int32 {
		dispatch(Event{Kind: EvSync})
		return 0
	})
	if err := Init(); err != nil {
		t.Fatalf("Init = %v", err)
	}
	if err := Init(); err != nil {
		t.Fatalf("Init#2 = %v", err)
	}
	if noLightSleep == nil || noLightSleep.Count() != 1 {
		t.Fatalf("NoLightSleep count after Init x2 = %+v, want 1", noLightSleep)
	}

	// Deinit releases the lock on the error path as well as the success one.
	override(t, &deinitHost, func() int32 { return 0x103 })
	if err := Deinit(); errCodeOf(err) != 0x103 {
		t.Fatalf("Deinit(error) = %v", err)
	}
	if noLightSleep.Count() != 0 {
		t.Fatalf("failed Deinit left the lock held: count=%d", noLightSleep.Count())
	}
	override(t, &initHost, func() int32 {
		dispatch(Event{Kind: EvSync})
		return 0
	})
	if err := Init(); err != nil {
		t.Fatalf("re-Init = %v", err)
	}
	override(t, &deinitHost, func() int32 { return 0 })
	if err := Deinit(); err != nil {
		t.Fatalf("Deinit = %v", err)
	}
	if noLightSleep.Count() != 0 {
		t.Fatalf("Deinit left the lock held: count=%d", noLightSleep.Count())
	}
}

// TestControllerSleepReleasesLockAfterInit pins the controller-sleep policy:
// when the controller sleeps between events, Init drops the bring-up
// NoLightSleep reference after sync and hands the lock to the sleep
// handshake hooks; Deinit stops the timer and leaves the lock released.
func TestControllerSleepReleasesLockAfterInit(t *testing.T) {
	resetBLENoLightSleep(t)
	override(t, &sleepControllerEnabled, func() bool { return true })
	started, stopped := 0, 0
	override(t, &startSleepTimer, func() { started++ })
	override(t, &stopSleepTimer, func() { stopped++ })
	var acquire, release func()
	override(t, &setSleepHooks, func(a, r func()) { acquire, release = a, r })
	override(t, &initHost, func() int32 {
		dispatch(Event{Kind: EvSync})
		return 0
	})

	if err := Init(); err != nil {
		t.Fatalf("Init = %v", err)
	}
	if noLightSleep == nil || noLightSleep.Count() != 0 {
		t.Fatalf("Init with controller sleep left the lock held: %+v", noLightSleep)
	}
	if started != 1 || acquire == nil || release == nil {
		t.Fatalf("Init handshake = started %d acquire %v release %v", started, acquire != nil, release != nil)
	}

	// The sleep handshake re-acquires the lock when the controller wakes and
	// releases it when the controller enters sleep again.
	acquire()
	if noLightSleep.Count() != 1 {
		t.Fatalf("acquire hook count = %d, want 1", noLightSleep.Count())
	}
	release()
	if noLightSleep.Count() != 0 {
		t.Fatalf("release hook count = %d, want 0", noLightSleep.Count())
	}

	override(t, &deinitHost, func() int32 { return 0 })
	if err := Deinit(); err != nil {
		t.Fatalf("Deinit = %v", err)
	}
	if stopped != 1 {
		t.Fatalf("Deinit stopped the sleep timer %d times, want 1", stopped)
	}
	if noLightSleep.Count() != 0 {
		t.Fatalf("Deinit left the lock held: count=%d", noLightSleep.Count())
	}

	// A failed Init does not start the handshake.
	started, stopped = 0, 0
	override(t, &initHost, func() int32 { return 0x101 })
	if err := Init(); errCodeOf(err) != 0x101 {
		t.Fatalf("Init(error) = %v", err)
	}
	if started != 0 || noLightSleep.Count() != 0 {
		t.Fatalf("failed Init started=%d count=%d, want 0/0", started, noLightSleep.Count())
	}
}
