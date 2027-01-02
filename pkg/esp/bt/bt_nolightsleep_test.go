// Host-build tests pinning the Bluedroid driver's NoLightSleep lock: it is
// held before the blocking bring-up and released on every Deinit path.
package bt

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

func resetBTNoLightSleep(t *testing.T) {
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
	resetBTNoLightSleep(t)
	override(t, &glueABI, func() int32 { return glueABIVersion })

	// ABI mismatch: the lock is not touched at all.
	called := false
	override(t, &initBT, func() int32 { called = true; return 0 })
	override(t, &glueABI, func() int32 { return 99 })
	if err := Init(); err != ErrGlueABI {
		t.Fatalf("Init(abi mismatch) = %v", err)
	}
	if called || noLightSleep != nil {
		t.Fatalf("ABI mismatch reached initBT=%v lock=%+v", called, noLightSleep)
	}
	override(t, &glueABI, func() int32 { return glueABIVersion })

	// The lock is held while initBT blocks and dropped again on failure.
	inInit := -1
	override(t, &initBT, func() int32 {
		if noLightSleep != nil {
			inInit = noLightSleep.Count()
		}
		return 0x103
	})
	if err := Init(); codeOf(err) != 0x103 {
		t.Fatalf("Init(error) = %v", err)
	}
	if inInit != 1 {
		t.Fatalf("NoLightSleep count inside initBT() = %d, want 1", inInit)
	}
	if noLightSleep == nil || noLightSleep.Count() != 0 {
		t.Fatalf("failed Init left the lock held: %+v", noLightSleep)
	}

	// Successful Init keeps one reference, a repeated Init does not add one.
	override(t, &initBT, func() int32 { return 0 })
	if err := Init(); err != nil {
		t.Fatalf("Init = %v", err)
	}
	if err := Init(); err != nil {
		t.Fatalf("Init#2 = %v", err)
	}
	if noLightSleep.Count() != 1 {
		t.Fatalf("NoLightSleep count after Init x2 = %d, want 1", noLightSleep.Count())
	}

	// Deinit releases the lock on both the error and the success path.
	override(t, &deinitBT, func() int32 { return 0x103 })
	if err := Deinit(); codeOf(err) != 0x103 {
		t.Fatalf("Deinit(error) = %v", err)
	}
	if noLightSleep.Count() != 0 {
		t.Fatalf("failed Deinit left the lock held: count=%d", noLightSleep.Count())
	}
	override(t, &initBT, func() int32 { return 0 })
	if err := Init(); err != nil {
		t.Fatalf("re-Init = %v", err)
	}
	override(t, &deinitBT, func() int32 { return 0 })
	if err := Deinit(); err != nil {
		t.Fatalf("Deinit = %v", err)
	}
	if noLightSleep.Count() != 0 {
		t.Fatalf("Deinit left the lock held: count=%d", noLightSleep.Count())
	}
}
