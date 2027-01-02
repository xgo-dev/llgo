// BLE controller sleep policy (NimBLE on C3/S3).
//
// The controller sleeps between BLE events in BTDM sleep mode 1 with the main
// XTAL as its 1 MHz low-power clock. The host side of that handshake lives in
// pkg/esp/internal/nimble (sleep_llgo.go): it runs the wake-up timer that
// pre-wakes the chip before the next event and releases/re-acquires the
// NoLightSleep lock around the controller's sleep phases.
//
// With controller sleep enabled, the "ble" lock is only held while the stack
// is coming up and while the controller is awake: once the host has synced,
// Init drops the bring-up reference and the sleep handshake owns the lock, so
// the scheduler can enter automatic light sleep between events. Without
// controller sleep (host stub, S31 Bluedroid) the lock stays held for the
// whole lifetime of the stack.

package ble

import (
	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

// acquireBLELock takes the BLE NoLightSleep reference (sleep handshake exit).
func acquireBLELock() {
	_ = pm.HoldNoLightSleep(&noLightSleep, "ble")
}

// releaseBLELock drops the BLE NoLightSleep reference (sleep handshake entry).
func releaseBLELock() {
	_ = pm.ReleaseNoLightSleep(&noLightSleep)
}
