// BLE controller sleep policy (NimBLE on C3/S3).
//
// The controller sleeps between BLE events in BTDM sleep mode 1 with the main
// XTAL as its 1 MHz low-power clock. The host side of that handshake lives in
// pkg/esp/internal/nimble (sleep_llgo.go): it runs the wake-up timer that
// pre-wakes the chip before the next event and releases/re-acquires the
// NoLightSleep lock around the controller's sleep phases.
//
// With controller sleep enabled, Init hands the bring-up reference to the
// sleep handshake after sync: the handshake holds it while the controller is
// awake, drops it when the controller enters sleep and takes it back at the
// wake-ahead deadline, so the scheduler can enter automatic light sleep
// between events. While a BLE connection is active the handshake keeps the
// reference held (SetSleepHold) so connection events are serviced reliably.
// Without controller sleep (host stub, S31 Bluedroid) the lock stays held for
// the whole lifetime of the stack.

package ble

import (
	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

// acquireBLELock takes the BLE NoLightSleep reference (sleep handshake exit).
func acquireBLELock() error {
	return pm.HoldNoLightSleep(&noLightSleep, "ble")
}

// releaseBLELock drops the BLE NoLightSleep reference (sleep handshake entry).
func releaseBLELock() error {
	return pm.ReleaseNoLightSleep(&noLightSleep)
}
