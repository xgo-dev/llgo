// Host-build tests pinning the WiFi driver's power-management policy
// (wifi_pm.go): NoLightSleep is held for the blocking bring-up and whenever
// the station cannot use modem sleep, and is dropped once the station is
// associated with PowerSaveMinModem/PowerSaveMaxModem so automatic light sleep
// can run with the WiFi wakeup trigger armed.
package wifi

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

func resetWiFiPM(t *testing.T) {
	t.Helper()
	if noLightSleep != nil {
		_ = pm.ReleaseNoLightSleep(&noLightSleep)
	}
	noLightSleep = nil
	wifiStarted = false
	wifiPSMode = PowerSaveNone
	t.Cleanup(func() {
		if noLightSleep != nil {
			_ = pm.ReleaseNoLightSleep(&noLightSleep)
		}
		noLightSleep = nil
		wifiStarted = false
		wifiPSMode = PowerSaveNone
	})
}

func lockCount() int {
	if noLightSleep == nil {
		return 0
	}
	return noLightSleep.Count()
}

func TestSetupHoldsLockOnlyForBringup(t *testing.T) {
	resetWiFiPM(t)
	override(t, &glueABI, func() int32 { return glueABIVersion })
	hookInstalled := false
	override(t, &setWiFiStateHook, func(f func()) {
		if f != nil {
			hookInstalled = true
		}
	})

	// Setup holds the lock before the blocking bring-up runs and drops it
	// again when setup fails.
	inSetup := -1
	override(t, &setup, func() int32 {
		inSetup = lockCount()
		return 0x3001
	})
	if err := Setup(); codeOf(err) != 0x3001 {
		t.Fatalf("Setup(error) = %v", err)
	}
	if inSetup != 1 {
		t.Fatalf("NoLightSleep count inside setup() = %d, want 1", inSetup)
	}
	if lockCount() != 0 {
		t.Fatalf("failed Setup left the lock held: count=%d", lockCount())
	}
	if hookInstalled {
		t.Fatal("failed Setup installed the state hook")
	}

	// Setup ok releases the bring-up reference too; the steady-state policy
	// takes over at Start.
	override(t, &setup, func() int32 { return 0 })
	if err := Setup(); err != nil {
		t.Fatalf("Setup = %v", err)
	}
	if lockCount() != 0 {
		t.Fatalf("NoLightSleep count after Setup = %d, want 0", lockCount())
	}
	if !hookInstalled {
		t.Fatal("Setup did not install the state hook")
	}

	// Finish is a stdio flush and leaves the policy alone.
	override(t, &finish, func() {})
	Finish()
	if lockCount() != 0 {
		t.Fatalf("Finish changed the lock: count=%d", lockCount())
	}
}

func TestStartAndStopPolicy(t *testing.T) {
	resetWiFiPM(t)
	override(t, &glueABI, func() int32 { return glueABIVersion })
	override(t, &setup, func() int32 { return 0 })
	override(t, &setWiFiStateHook, func(func()) {})
	if err := Setup(); err != nil {
		t.Fatalf("Setup = %v", err)
	}

	// Start holds the lock across the blocking call and, with the default
	// PowerSaveNone, keeps holding it afterwards.
	inStart := -1
	override(t, &start, func() int32 {
		inStart = lockCount()
		return 0
	})
	if err := Start(); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if inStart != 1 {
		t.Fatalf("NoLightSleep count inside start() = %d, want 1", inStart)
	}
	if lockCount() != 1 {
		t.Fatalf("NoLightSleep count after Start = %d, want 1", lockCount())
	}
	// A second Start is idempotent.
	if err := Start(); err != nil {
		t.Fatalf("Start#2 = %v", err)
	}
	if lockCount() != 1 {
		t.Fatalf("NoLightSleep count after Start x2 = %d, want 1", lockCount())
	}

	// Stop releases the lock.
	override(t, &stop, func() int32 { return 0 })
	if err := Stop(); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if lockCount() != 0 {
		t.Fatalf("Stop left the lock held: count=%d", lockCount())
	}

	// A failed Start does not take a reference.
	override(t, &start, func() int32 { return 0x3002 })
	if err := Start(); codeOf(err) != 0x3002 {
		t.Fatalf("Start(error) = %v", err)
	}
	if lockCount() != 0 {
		t.Fatalf("failed Start took the lock: count=%d", lockCount())
	}
}

func TestModemSleepReleasesLockWhenConnected(t *testing.T) {
	resetWiFiPM(t)
	override(t, &glueABI, func() int32 { return glueABIVersion })
	override(t, &setup, func() int32 { return 0 })
	override(t, &start, func() int32 { return 0 })
	override(t, &stop, func() int32 { return 0 })
	override(t, &setPowerSave, func(ps int32) int32 { return 0 })

	connected := false
	scanning := false
	override(t, &staConnected, func() bool { return connected })
	override(t, &wifiScanning, func() bool { return scanning })
	var hook func()
	override(t, &setWiFiStateHook, func(f func()) { hook = f })

	if err := Setup(); err != nil {
		t.Fatalf("Setup = %v", err)
	}
	if err := Start(); err != nil {
		t.Fatalf("Start = %v", err)
	}

	// Selecting a modem-sleep mode before associating keeps the lock.
	if err := SetPowerSave(PowerSaveMinModem); err != nil {
		t.Fatalf("SetPowerSave = %v", err)
	}
	if lockCount() != 1 {
		t.Fatalf("lock after SetPowerSave while disconnected = %d, want 1", lockCount())
	}

	// Association completes: the radio glue fires the state hook and the
	// lock is dropped so automatic light sleep can run.
	connected = true
	hook()
	if lockCount() != 0 {
		t.Fatalf("lock after connection in modem sleep = %d, want 0", lockCount())
	}

	// A scan re-acquires the lock; its completion releases it again.
	scanning = true
	hook()
	if lockCount() != 1 {
		t.Fatalf("lock while scanning = %d, want 1", lockCount())
	}
	scanning = false
	hook()
	if lockCount() != 0 {
		t.Fatalf("lock after scan = %d, want 0", lockCount())
	}

	// Disabling modem sleep re-acquires the lock even while associated.
	if err := SetPowerSave(PowerSaveNone); err != nil {
		t.Fatalf("SetPowerSave(None) = %v", err)
	}
	if lockCount() != 1 {
		t.Fatalf("lock in PowerSaveNone = %d, want 1", lockCount())
	}
	// MaxModem releases it again.
	if err := SetPowerSave(PowerSaveMaxModem); err != nil {
		t.Fatalf("SetPowerSave(MaxModem) = %v", err)
	}
	if lockCount() != 0 {
		t.Fatalf("lock in PowerSaveMaxModem = %d, want 0", lockCount())
	}

	// A disconnection re-acquires the lock.
	connected = false
	hook()
	if lockCount() != 1 {
		t.Fatalf("lock after disconnect = %d, want 1", lockCount())
	}

	// A failed SetPowerSave leaves the policy untouched.
	override(t, &setPowerSave, func(ps int32) int32 { return 0x102 })
	if err := SetPowerSave(PowerSaveNone); codeOf(err) != 0x102 {
		t.Fatalf("SetPowerSave(error) = %v", err)
	}
	if wifiPSMode != PowerSaveMaxModem {
		t.Fatalf("failed SetPowerSave changed wifiPSMode to %v", wifiPSMode)
	}

	// Stop drops everything.
	if err := Stop(); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if lockCount() != 0 {
		t.Fatalf("Stop left the lock held: count=%d", lockCount())
	}
}

// TestModemSleepSignalsLightSleepToStack pins the blob handshake: the
// stack is told light sleep is on (with the wake-ahead overhead) exactly
// while the modem-sleep state allows automatic light sleep, and told it is
// off again when the policy re-acquires NoLightSleep.
func TestModemSleepSignalsLightSleepToStack(t *testing.T) {
	resetWiFiPM(t)
	override(t, &glueABI, func() int32 { return glueABIVersion })
	override(t, &setup, func() int32 { return 0 })
	override(t, &start, func() int32 { return 0 })
	override(t, &stop, func() int32 { return 0 })
	override(t, &setPowerSave, func(ps int32) int32 { return 0 })

	connected := false
	override(t, &staConnected, func() bool { return connected })
	override(t, &wifiScanning, func() bool { return false })
	var hook func()
	override(t, &setWiFiStateHook, func(f func()) { hook = f })

	var calls []struct {
		on    int32
		ahead uint32
	}
	override(t, &setLightSleep, func(on int32, wakeAheadUs uint32) {
		calls = append(calls, struct {
			on    int32
			ahead uint32
		}{on, wakeAheadUs})
	})
	last := func() (int32, uint32) {
		if len(calls) == 0 {
			return -1, 0
		}
		c := calls[len(calls)-1]
		return c.on, c.ahead
	}

	if err := Setup(); err != nil {
		t.Fatalf("Setup = %v", err)
	}
	if err := Start(); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if on, ahead := last(); on != 0 || ahead != 0 {
		t.Fatalf("Start with PS off signalled light sleep (%d, %d), want (0, 0)", on, ahead)
	}
	if err := SetPowerSave(PowerSaveMinModem); err != nil {
		t.Fatalf("SetPowerSave = %v", err)
	}
	if on, _ := last(); on != 0 {
		t.Fatalf("disconnected station signalled light sleep on=%d, want 0", on)
	}
	connected = true
	hook()
	if on, ahead := last(); on != 1 || ahead != wifiWakeAheadUs {
		t.Fatalf("connected modem-sleep station signalled (%d, %d), want (1, %d)", on, ahead, wifiWakeAheadUs)
	}
	if err := SetPowerSave(PowerSaveNone); err != nil {
		t.Fatalf("SetPowerSave(None) = %v", err)
	}
	if on, _ := last(); on != 0 {
		t.Fatalf("PowerSaveNone signalled light sleep on=%d, want 0", on)
	}
	if err := Stop(); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if on, _ := last(); on != 0 {
		t.Fatalf("Stop signalled light sleep on=%d, want 0", on)
	}
}

// TestStopDoesNotReholdLock pins the Stop ordering: llgo_wifi_stop clears the
// radio association and fires the state hook before returning, so Stop must
// mark wifiStarted false before entering the glue or the hook would re-hold
// NoLightSleep for a station that is being torn down.
func TestStopDoesNotReholdLock(t *testing.T) {
	resetWiFiPM(t)
	override(t, &glueABI, func() int32 { return glueABIVersion })
	override(t, &setup, func() int32 { return 0 })
	override(t, &start, func() int32 { return 0 })
	override(t, &setPowerSave, func(ps int32) int32 { return 0 })

	connected := false
	override(t, &staConnected, func() bool { return connected })
	override(t, &wifiScanning, func() bool { return false })
	var hook func()
	override(t, &setWiFiStateHook, func(f func()) { hook = f })
	if err := Setup(); err != nil {
		t.Fatalf("Setup = %v", err)
	}
	if err := Start(); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if err := SetPowerSave(PowerSaveMinModem); err != nil {
		t.Fatalf("SetPowerSave = %v", err)
	}
	connected = true
	hook()
	if lockCount() != 0 {
		t.Fatalf("lock after connection = %d, want 0", lockCount())
	}

	inStop := -1
	override(t, &stop, func() int32 {
		// Match llgo_wifi_stop: clear the radio association and notify before
		// returning to Stop.
		connected = false
		hook()
		inStop = lockCount()
		return 0
	})
	if err := Stop(); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if inStop != 0 {
		t.Fatalf("state hook re-held NoLightSleep during stop: count=%d, want 0", inStop)
	}
	if lockCount() != 0 {
		t.Fatalf("Stop left the lock held: count=%d", lockCount())
	}
}
