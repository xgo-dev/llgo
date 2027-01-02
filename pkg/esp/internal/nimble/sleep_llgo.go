//go:build llgo && baremetal && (esp32c3flash || esp32s3)

package nimble

import (
	"sync/atomic"
	"time"
	_ "unsafe"
)

// Controller sleep host side (BTDM sleep mode 1, main XTAL LP clock).
//
// The controller blob decides when it can sleep between BLE events and calls
// the OSI callbacks wired in btdm_c3.c / btdm_s3.c:
//
//   - check_duration: the idle window must be at least BTDM_MIN_SLEEP_DURATION
//     half-slots (15 ms) minus the modem wake-up delay.
//   - enter_phase1(lpcycles): arm a wake-up timer that fires
//     (sleep time - uncertainty) before the controller's next event, so the
//     host is awake and the BT PHY is back on before the baseband needs it.
//     IDF uses an esp_timer + an offload task for this; here the timer is a
//     Go goroutine (the scheduler's idle park wakes on its deadline, which is
//     what lets the CPU light sleep in the first place).
//   - enter_phase2: power down the BT PHY and release the NoLightSleep lock
//     (the ble package's lock, installed through SetSleepLockHooks) so the
//     scheduler can enter light sleep.
//   - exit_phase3: re-acquire the lock, power the BT PHY back up, cancel the
//     wake-up timer and wait for the controller's sleep clock to sync.
//
// The wake-up timer mirrors IDF's btdm_sleep_exit_phase0 for the timer event:
// when it fires it only re-acquires the NoLightSleep lock (so the scheduler
// stays awake), it does not wake the controller — the controller wakes itself
// on its own low-power timer before the next BLE event and raises the BT
// interrupt (armed as a light-sleep wakeup source through sleep.EnableBLE).

//go:linkname cSleepPhyDisable C.llgo_nimble_bt_phy_disable
func cSleepPhyDisable()

//go:linkname cSleepPhyEnable C.llgo_nimble_bt_phy_enable
func cSleepPhyEnable()

//go:linkname cSleepClockSync C.llgo_nimble_bt_sleep_clock_sync
func cSleepClockSync()

//go:linkname cSetSleepPoll C.llgo_nimble_set_sleep_poll
func cSetSleepPoll(on int32)

const (
	// sleepMinUncertaintyUs is the minimum wake-up margin before the next
	// BLE event: the scheduler wakes the helper, the helper asks the
	// controller to wake, the cooperative pump runs the BT ISR and
	// exit_phase3 re-enables the PHY. 6 ms covers those steps plus the
	// pump's 4 ms poll slice.
	sleepMinUncertaintyUs = 6000
	// sleepIdlePoll is the helper's poll period while no sleep is pending.
	// It is also the scheduler's idle-park bound, so it must stay >= the
	// runtime's 2 ms light-sleep threshold; 4 ms matches the S31 OSAL slice.
	sleepIdlePoll = 4 * time.Millisecond
)

var (
	sleepPending  atomic.Uint32
	sleepDeadline atomic.Int64 // UnixNano
	sleeping      atomic.Uint32
	phyEnabled    atomic.Uint32
	lockReleased  atomic.Uint32
	sleepStarted  atomic.Uint32
	sleepStop     atomic.Uint32

	sleepAcquire = func() {}
	sleepRelease = func() {}
)

// SetSleepLockHooks installs the NoLightSleep acquire/release callbacks the
// sleep phases call. pkg/esp/ble wires its "ble" lock here.
func SetSleepLockHooks(acquire, release func()) {
	sleepAcquire = acquire
	sleepRelease = release
}

// StartSleepTimer resets the sleep handshake state and starts the wake-up
// timer goroutine once. Called from ble.Init after the host has synced.
func StartSleepTimer() {
	phyEnabled.Store(1)
	lockReleased.Store(0)
	sleeping.Store(0)
	sleepPending.Store(0)
	sleepStop.Store(0)
	cSetSleepPoll(1)
	if sleepStarted.Swap(1) == 0 {
		go sleepTimerLoop()
	}
}

// StopSleepTimer disarms the controller sleep handshake (Deinit): the OSI
// wait loops go back to yielding and pending wake-up timers are dropped.
func StopSleepTimer() {
	sleepStop.Store(1)
	cSetSleepPoll(0)
	sleepPending.Store(0)
	if lockReleased.Swap(0) != 0 {
		sleepAcquire()
	}
}

func sleepTimerLoop() {
	for {
		if sleepStop.Load() != 0 {
			time.Sleep(sleepIdlePoll)
			continue
		}
		if sleepPending.Load() == 0 {
			time.Sleep(sleepIdlePoll)
			continue
		}
		dl := sleepDeadline.Load()
		now := time.Now().UnixNano()
		if now >= dl {
			sleepPending.Store(0)
			if lockReleased.Swap(0) != 0 {
				sleepAcquire()
			}
			continue
		}
		time.Sleep(time.Duration(dl - now))
	}
}

//export llgo_nimble_sleep_phase1
func llgo_nimble_sleep_phase1(lpcycles uint32) {
	// Main XTAL / 40 = 1 MHz low-power clock: one lpcycle is one microsecond.
	us := int64(lpcycles)
	if us <= 0 {
		return
	}
	uncertainty := us >> 11
	if uncertainty < sleepMinUncertaintyUs {
		uncertainty = sleepMinUncertaintyUs
	}
	if us <= uncertainty {
		return
	}
	sleepDeadline.Store(time.Now().UnixNano() + (us-uncertainty)*1000)
	sleepPending.Store(1)
}

//export llgo_nimble_sleep_phase2
func llgo_nimble_sleep_phase2() {
	sleeping.Store(1)
	if phyEnabled.Swap(0) != 0 {
		cSleepPhyDisable()
	}
	if lockReleased.Swap(1) == 0 {
		sleepRelease()
	}
}

//export llgo_nimble_sleep_phase3
func llgo_nimble_sleep_phase3() {
	sleepPending.Store(0)
	sleeping.Store(0)
	if lockReleased.Swap(0) != 0 {
		sleepAcquire()
	}
	if phyEnabled.Swap(1) == 0 {
		cSleepPhyEnable()
	}
	cSleepClockSync()
}
