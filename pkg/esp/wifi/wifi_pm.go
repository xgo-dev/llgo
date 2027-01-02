// WiFi power-management policy: when the driver holds pm.NoLightSleep and
// when it arms the WiFi wakeup trigger for automatic light sleep.
//
// The rule mirrors ESP-IDF's esp_pm + WiFi modem-sleep interaction:
//
//   - While the driver is in bring-up, scanning, associating, disconnected,
//     or running with modem sleep disabled (PowerSaveNone), it holds a
//     pm.NoLightSleep lock. The radio stack's OSAL timers and beacon handling
//     then run against a live runtime clock.
//   - Once the station is associated in a modem-sleep mode (PowerSaveMinModem
//     or PowerSaveMaxModem), the lock is dropped and the WiFi wakeup trigger
//     (PMU_WIFI_SOC_WAKEUP_EN, sleep.EnableWiFi) is armed. Automatic light
//     sleep may park the CPU between beacons, and the MAC wakes it through the
//     PMU when a beacon, DTIM or transmit window needs the host. This is the
//     WiFi-connected + automatic-light-sleep configuration (the D5/D6
//     scenario).
//   - Stop disarms the trigger and drops the lock.
//
// The association and scan state come from the radio glue (radio's event
// handler and scan tracking, exposed through staConnected/wifiScanning and
// the state-change hook); the PS mode is tracked here because it is chosen
// through SetPowerSave.
package wifi

import (
	"github.com/xgo-dev/llgo/pkg/esp/pm"
	"github.com/xgo-dev/llgo/pkg/esp/sleep"
)

// wifiPSMode is the last mode SetPowerSave accepted. PowerSaveNone is what
// Start leaves the driver in until a mode is selected.
//
// wifiPSMode, wifiStarted and noLightSleep are plain package state, not
// atomics. Every writer (Setup/Start/Stop/SetPowerSave) runs on the single
// bare-metal Go scheduler, and the state hook is invoked from the radio event
// path (the C3/S3 event loop or S31 blob task context), never from an ISR;
// the cooperative scheduler serializes those callbacks. Keep the fields
// non-atomic for the host test seams and do not call syncPowerLock from an
// ISR or another hart.
var wifiPSMode PowerSaveMode

// wifiStarted mirrors a successful Start until Stop.
var wifiStarted bool

// wifiWakeAheadUs is the out-of-sleep overhead handed to the WiFi stack so
// its modem sleep wakes up ahead of the next beacon (the S31 light-sleep
// exit path takes roughly 1.5 ms: clock restore plus scheduler resume).
const wifiWakeAheadUs = 1500

// syncPowerLock re-evaluates the NoLightSleep lock and the WiFi wake trigger
// from the current state. It is idempotent: HoldNoLightSleep and
// ReleaseNoLightSleep ignore a lock that is already held or dropped.
func syncPowerLock() {
	modemSleep := wifiStarted && wifiPSMode != PowerSaveNone &&
		staConnected() && !wifiScanning()
	if modemSleep {
		sleep.EnableWiFi()
		setLightSleep(1, wifiWakeAheadUs)
		if err := pm.ReleaseNoLightSleep(&noLightSleep); err != nil {
			// The lock is still held, so automatic light sleep stays
			// suppressed. Do not leave the WiFi stack configured for a sleep
			// mode the PM policy did not actually allow.
			sleep.DisableWiFi()
			setLightSleep(0, 0)
		}
		return
	}
	sleep.DisableWiFi()
	setLightSleep(0, 0)
	if wifiStarted {
		_ = pm.HoldNoLightSleep(&noLightSleep, "wifi")
	} else {
		_ = pm.ReleaseNoLightSleep(&noLightSleep)
	}
}
