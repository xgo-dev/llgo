//go:build !esp32s3 && !esp32c3

// Host-build tests for the idle-hook readiness check and the NoLightSleep
// helpers' error handling.
package pm

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestIdleLightSleepReady(t *testing.T) {
	f := &fakeBackend{}
	useBackend(t, f)
	ls := useLightSleepBackend(t)

	if idleLightSleepReady() {
		t.Fatal("ready before Configure")
	}
	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz, LightSleep: true}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	if !idleLightSleepReady() {
		t.Fatal("not ready with LightSleep configured and no locks")
	}

	// A busy probe vetoes the hook without touching the installed-hook state.
	busy := true
	SetLightSleepBusyProbe(func() bool { return busy })
	t.Cleanup(func() { SetLightSleepBusyProbe(nil) })
	if idleLightSleepReady() {
		t.Fatal("ready while the busy probe reports busy")
	}
	if !GetStats().LightSleep {
		t.Fatal("busy probe uninstalled the hook")
	}
	// A lock acquisition while busy must not flip the hook state either.
	cpu, err := NewLock(CPUFreqMax, "audio")
	if err != nil {
		t.Fatalf("NewLock = %v", err)
	}
	before := len(ls.calls)
	if err := cpu.Acquire(); err != nil {
		t.Fatalf("Acquire = %v", err)
	}
	if err := cpu.Release(); err != nil {
		t.Fatalf("Release = %v", err)
	}
	if len(ls.calls) != before {
		t.Fatalf("busy probe + lock cycle changed the hook calls: %v", ls.calls)
	}
	// Once the busy window ends the hook is ready again.
	busy = false
	if !idleLightSleepReady() {
		t.Fatal("not ready after the busy window ended")
	}

	// A NoLightSleep lock vetoes too.
	lk, err := NewLock(NoLightSleep, "wifi")
	if err != nil {
		t.Fatalf("NewLock = %v", err)
	}
	if err := lk.Acquire(); err != nil {
		t.Fatalf("Acquire = %v", err)
	}
	if idleLightSleepReady() {
		t.Fatal("ready while a NoLightSleep lock is held")
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("Release = %v", err)
	}
	if !idleLightSleepReady() {
		t.Fatal("not ready after the lock was released")
	}

	// Clearing the probe leaves the plain policy check.
	SetLightSleepBusyProbe(nil)
	if !idleLightSleepReady() {
		t.Fatal("not ready after clearing the busy probe")
	}
	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure off = %v", err)
	}
	if idleLightSleepReady() {
		t.Fatal("ready with LightSleep off")
	}
}

func TestHoldNoLightSleepReportsAcquireError(t *testing.T) {
	f := &fakeBackend{}
	useBackend(t, f)
	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	// Put the hardware off the policy target so the next reconcile switches.
	if err := SetCPUFreq(Freq320MHz); err != nil {
		t.Fatalf("SetCPUFreq = %v", err)
	}
	f.fail = func(int) int32 { return errBusUpdateTimeout }

	var slot *Lock
	err := HoldNoLightSleep(&slot, "wifi")
	if !errors.Is(err, ErrBusUpdateTimeout) || esperr.Code(err) != errBusUpdateTimeout {
		t.Fatalf("HoldNoLightSleep = %v code=%#x, want ErrBusUpdateTimeout", err, esperr.Code(err))
	}
	// The reference was rolled back, so light sleep is not suppressed.
	if slot == nil || slot.Count() != 0 {
		t.Fatalf("failed Hold left slot=%+v", slot)
	}
	if lockCounts[NoLightSleep] != 0 {
		t.Fatal("failed Hold suppressed light sleep")
	}

	// With the backend healthy again the same slot can be held.
	f.fail = nil
	if err := HoldNoLightSleep(&slot, "wifi"); err != nil {
		t.Fatalf("HoldNoLightSleep after recovery = %v", err)
	}
	if slot.Count() != 1 || lockCounts[NoLightSleep] != 1 {
		t.Fatalf("Hold after recovery: count=%d kindCount=%d", slot.Count(), lockCounts[NoLightSleep])
	}
}

func TestReleaseNoLightSleepReportsReleaseError(t *testing.T) {
	f := &fakeBackend{}
	useBackend(t, f)
	if err := Configure(Config{MaxFreqMHz: Freq320MHz, MinFreqMHz: Freq80MHz}); err != nil {
		t.Fatalf("Configure = %v", err)
	}
	var slot *Lock
	if err := HoldNoLightSleep(&slot, "wifi"); err != nil {
		t.Fatalf("HoldNoLightSleep = %v", err)
	}
	// Put the hardware off the policy target so the release has to switch
	// back, and make that switch fail.
	if err := SetCPUFreq(Freq320MHz); err != nil {
		t.Fatalf("SetCPUFreq = %v", err)
	}
	f.fail = func(int) int32 { return errBusUpdateTimeout }
	err := ReleaseNoLightSleep(&slot)
	if !errors.Is(err, ErrBusUpdateTimeout) || esperr.Code(err) != errBusUpdateTimeout {
		t.Fatalf("ReleaseNoLightSleep = %v code=%#x, want ErrBusUpdateTimeout", err, esperr.Code(err))
	}
	// The failed release leaves the reference held: light sleep stays off.
	if slot.Count() != 1 || lockCounts[NoLightSleep] != 1 {
		t.Fatalf("failed Release: count=%d kindCount=%d", slot.Count(), lockCounts[NoLightSleep])
	}

	f.fail = nil
	if err := ReleaseNoLightSleep(&slot); err != nil {
		t.Fatalf("ReleaseNoLightSleep after recovery = %v", err)
	}
	if slot.Count() != 0 || lockCounts[NoLightSleep] != 0 {
		t.Fatalf("Release after recovery: count=%d kindCount=%d", slot.Count(), lockCounts[NoLightSleep])
	}
	// Releasing with nothing held (and nil) is a no-op.
	if err := ReleaseNoLightSleep(&slot); err != nil {
		t.Fatalf("extra ReleaseNoLightSleep = %v", err)
	}
	var nilSlot *Lock
	if err := ReleaseNoLightSleep(&nilSlot); err != nil {
		t.Fatalf("ReleaseNoLightSleep(&nil) = %v", err)
	}
	if err := HoldNoLightSleep(nil, "none"); err != nil {
		t.Fatalf("HoldNoLightSleep(nil) = %v", err)
	}
}
