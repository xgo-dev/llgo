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
