// Host-build tests pinning the WiFi driver's NoLightSleep lock: it must be
// held before the blocking bring-up, kept across Start/Finish, and released
// by Stop on every return path.
package wifi

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

func resetWiFiNoLightSleep(t *testing.T) {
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

func TestSetupAndStopHoldNoLightSleep(t *testing.T) {
	resetWiFiNoLightSleep(t)
	override(t, &glueABI, func() int32 { return glueABIVersion })

	// Setup holds the lock before the blocking bring-up runs and drops it
	// again when setup fails.
	inSetup := -1
	override(t, &setup, func() int32 {
		if noLightSleep != nil {
			inSetup = noLightSleep.Count()
		}
		return 0x3001
	})
	if err := Setup(); codeOf(err) != 0x3001 {
		t.Fatalf("Setup(error) = %v", err)
	}
	if inSetup != 1 {
		t.Fatalf("NoLightSleep count inside setup() = %d, want 1", inSetup)
	}
	if noLightSleep == nil || noLightSleep.Count() != 0 {
		t.Fatalf("failed Setup left the lock held: %+v", noLightSleep)
	}

	// Setup ok keeps the lock.
	override(t, &setup, func() int32 { return 0 })
	if err := Setup(); err != nil {
		t.Fatalf("Setup = %v", err)
	}
	if noLightSleep.Count() != 1 {
		t.Fatalf("NoLightSleep count after Setup = %d, want 1", noLightSleep.Count())
	}

	// Finish is a stdio flush, not a stop: it leaves the lock alone.
	override(t, &finish, func() {})
	Finish()
	if noLightSleep.Count() != 1 {
		t.Fatalf("Finish released the lock: count=%d", noLightSleep.Count())
	}

	// Stop releases the lock even when the driver reports an error.
	override(t, &stop, func() int32 { return 0x3003 })
	if err := Stop(); codeOf(err) != 0x3003 {
		t.Fatalf("Stop(error) = %v", err)
	}
	if noLightSleep.Count() != 0 {
		t.Fatalf("failed Stop left the lock held: count=%d", noLightSleep.Count())
	}

	// Start re-holds it once, however often it is called.
	override(t, &start, func() int32 { return 0 })
	if err := Start(); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if err := Start(); err != nil {
		t.Fatalf("Start#2 = %v", err)
	}
	if noLightSleep.Count() != 1 {
		t.Fatalf("NoLightSleep count after Start x2 = %d, want 1", noLightSleep.Count())
	}
	override(t, &stop, func() int32 { return 0 })
	if err := Stop(); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if noLightSleep.Count() != 0 {
		t.Fatalf("Stop left the lock held: count=%d", noLightSleep.Count())
	}

	// A failed Start does not take a reference.
	override(t, &start, func() int32 { return 0x3002 })
	if err := Start(); codeOf(err) != 0x3002 {
		t.Fatalf("Start(error) = %v", err)
	}
	if noLightSleep.Count() != 0 {
		t.Fatalf("failed Start took the lock: count=%d", noLightSleep.Count())
	}
}
