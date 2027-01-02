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

// TestControllerSleepTakesOverLockAfterInit pins the controller-sleep policy:
// when the controller sleeps between events, Init hands the bring-up
// NoLightSleep reference to the sleep handshake after sync (the handshake
// holds it while the controller is awake, drops it when the controller
// enters sleep and takes it back before the next event); Deinit stops the
// timer and leaves the lock released.
func TestControllerSleepTakesOverLockAfterInit(t *testing.T) {
	resetBLENoLightSleep(t)
	override(t, &sleepControllerEnabled, func() bool { return true })
	started, stopped := 0, 0
	override(t, &startSleepTimer, func() { started++ })
	override(t, &stopSleepTimer, func() { stopped++ })
	var acquire, release func() error
	override(t, &setSleepHooks, func(a, r func() error) { acquire, release = a, r })
	override(t, &initHost, func() int32 {
		dispatch(Event{Kind: EvSync})
		return 0
	})

	if err := Init(); err != nil {
		t.Fatalf("Init = %v", err)
	}
	if noLightSleep == nil || noLightSleep.Count() != 1 {
		t.Fatalf("Init with controller sleep: count=%v, want 1 (handshake holds it)", noLightSleep)
	}
	if started != 1 || acquire == nil || release == nil {
		t.Fatalf("Init handshake = started %d acquire %v release %v", started, acquire != nil, release != nil)
	}

	// phase2 drops the reference so the CPU can light sleep; phase3 takes it
	// back when the controller wakes.
	if err := release(); err != nil {
		t.Fatalf("release hook = %v", err)
	}
	if noLightSleep.Count() != 0 {
		t.Fatalf("phase2 release count = %d, want 0", noLightSleep.Count())
	}
	if err := acquire(); err != nil {
		t.Fatalf("acquire hook = %v", err)
	}
	if noLightSleep.Count() != 1 {
		t.Fatalf("phase3 acquire count = %d, want 1", noLightSleep.Count())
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

// TestConnectionHoldsSleep pins the connection policy: an active BLE
// connection asks the sleep handshake to keep the CPU awake (setSleepHold),
// and the hold is released when the last connection ends.
func TestConnectionHoldsSleep(t *testing.T) {
	resetBLENoLightSleep(t)
	override(t, &sleepControllerEnabled, func() bool { return true })
	var holds []bool
	override(t, &setSleepHold, func(on bool) { holds = append(holds, on) })

	// Peripheral role: connect/disconnect events toggle the hold.
	dispatch(Event{Kind: EvPeriphConnect, ConnID: 1})
	dispatch(Event{Kind: EvPeriphDisconnect, ConnID: 1, Status: 0x213})
	// Central role: a successful connect holds, a failed one does not.
	dispatch(Event{Kind: EvConnect, OpID: 1, Status: 0, ConnID: 2})
	dispatch(Event{Kind: EvConnect, OpID: 2, Status: 0x3e})
	dispatch(Event{Kind: EvDisconnect, ConnID: 2, Status: 0x213})
	// A second connection keeps the hold until the last one ends.
	dispatch(Event{Kind: EvPeriphConnect, ConnID: 3})
	dispatch(Event{Kind: EvConnect, OpID: 3, Status: 0, ConnID: 4})
	dispatch(Event{Kind: EvPeriphDisconnect, ConnID: 3})
	dispatch(Event{Kind: EvDisconnect, ConnID: 4})
	// Stray disconnect does not go negative.
	dispatch(Event{Kind: EvDisconnect, ConnID: 9})
	// A reset drops all connections without disconnect events.
	dispatch(Event{Kind: EvPeriphConnect, ConnID: 5})
	dispatch(Event{Kind: EvReset})

	want := []bool{true, false, true, false, true, false, true, false}
	if len(holds) != len(want) {
		t.Fatalf("hold transitions = %v, want %v", holds, want)
	}
	for i := range want {
		if holds[i] != want[i] {
			t.Fatalf("hold transitions = %v, want %v", holds, want)
		}
	}
	sleepConns = 0
}

// TestConnectionHoldResetsAcrossLifecycle pins that stale connection counts
// from a previous BLE stack cannot suppress the connection hold after Init or
// keep the CPU awake after Deinit.
func TestConnectionHoldResetsAcrossLifecycle(t *testing.T) {
	resetBLENoLightSleep(t)
	t.Cleanup(func() { sleepConns = 0 })
	override(t, &sleepControllerEnabled, func() bool { return true })
	var holds []bool
	override(t, &setSleepHold, func(on bool) { holds = append(holds, on) })
	override(t, &setSleepHooks, func(acquire, release func() error) {})
	override(t, &startSleepTimer, func() {})
	override(t, &stopSleepTimer, func() {})
	override(t, &initHost, func() int32 {
		dispatch(Event{Kind: EvSync})
		return 0
	})
	override(t, &deinitHost, func() int32 { return 0 })

	sleepConns = 2
	if err := Init(); err != nil {
		t.Fatalf("Init = %v", err)
	}
	if sleepConns != 0 {
		t.Fatalf("Init left stale sleepConns=%d", sleepConns)
	}
	if len(holds) == 0 || holds[len(holds)-1] {
		t.Fatalf("Init hold reset = %v, want final false", holds)
	}

	sleepConns = 1
	if err := Deinit(); err != nil {
		t.Fatalf("Deinit = %v", err)
	}
	if sleepConns != 0 {
		t.Fatalf("Deinit left stale sleepConns=%d", sleepConns)
	}
	if len(holds) < 2 || holds[len(holds)-1] {
		t.Fatalf("Deinit hold reset = %v, want final false", holds)
	}
}
