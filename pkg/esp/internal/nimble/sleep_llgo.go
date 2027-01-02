//go:build llgo && baremetal && (esp32c3flash || esp32s3)

package nimble

import (
	"sync/atomic"
	"time"
	_ "unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

// Controller sleep host side (BTDM sleep mode 1, main XTAL LP clock).
//
// The state machine is sleepCtrl (sleep_core.go). This file is the bare-metal
// glue: it wires the controller sleep hooks to the C helpers, runs the
// wake-ahead timer goroutine and exports the phase entry points the OSI
// callbacks in btdm_c3.c / btdm_s3.c call.
//
// The wake-ahead timer mirrors IDF's btdm_sleep_exit_phase0 for the timer
// event: when it fires it only re-acquires the NoLightSleep reference, it
// does not wake the controller — the controller wakes itself on its own
// low-power timer before the next BLE event and raises the BT interrupt
// (armed as a light-sleep wakeup source through sleep.EnableBLE).
//
// Callback contract: phase1 runs on the controller task with CPU interrupts
// masked by the OSI glue (bt_global_intr_disable). Its Go entry point only
// reads the monotonic clock (osNanotime, no locks), does atomic stores and a
// non-blocking send on the buffered wake channel; phase2/phase3 call the PM
// lock hooks and the PHY/clock C helpers. None of them block or allocate.

//go:linkname cSleepPhyDisable C.llgo_nimble_bt_phy_disable
func cSleepPhyDisable()

//go:linkname cSleepPhyEnable C.llgo_nimble_bt_phy_enable
func cSleepPhyEnable()

//go:linkname cSleepClockSync C.llgo_nimble_bt_sleep_clock_sync
func cSleepClockSync()

//go:linkname cSetSleepPoll C.llgo_nimble_set_sleep_poll
func cSetSleepPoll(on int32)

var (
	sleepCtrlState sleepCtrl
	sleepEpoch     time.Time
	sleepWakeCh    chan struct{}
	sleepLoopOn    atomic.Uint32

	sleepHooksAcquire func() error
	sleepHooksRelease func() error
)

// monoNowUs is the monotonic microsecond clock the sleep deadlines use:
// time.Since reads the runtime monotonic clock, so wall-clock adjustments
// (SNTP, SetWallTime) never move the wake-ahead point.
func monoNowUs() int64 {
	return int64(time.Since(sleepEpoch) / time.Microsecond)
}

// signalSleep wakes the timer goroutine without blocking. It is safe from the
// interrupt-masked phase1 callback: the channel is buffered and this is the
// non-blocking fast path.
func signalSleep() {
	if sleepWakeCh == nil {
		return
	}
	select {
	case sleepWakeCh <- struct{}{}:
	default:
	}
}

// pmLightSleepConfigured reports whether the application asked pm.Configure
// for automatic light sleep (independent of the NoLightSleep locks).
func pmLightSleepConfigured() bool {
	return pm.GetStats().LightSleepConfigured
}

// syncSleepPoll turns the 4 ms vendor-task parking on only while automatic
// light sleep is actually configured and the CPU is allowed to sleep: with
// PM light sleep off, or while a connection hold keeps the CPU awake, the
// BLE OSI/NPL waits keep yielding (no 4 ms latency, prompt event service).
func syncSleepPoll() {
	on := pmLightSleepConfigured() && sleepCtrlState.stopped.Load() == 0 && sleepCtrlState.hold.Load() == 0
	if on {
		cSetSleepPoll(1)
	} else {
		cSetSleepPoll(0)
	}
}

// SetSleepLockHooks installs the NoLightSleep acquire/release callbacks the
// sleep handshake calls. pkg/esp/ble wires its "ble" lock here.
func SetSleepLockHooks(acquire, release func() error) {
	sleepHooksAcquire = acquire
	sleepHooksRelease = release
}

// SetSleepHold keeps the CPU awake while the controller still sleeps (an
// active BLE connection). The controller's own sleep/wake cycle continues.
func SetSleepHold(on bool) {
	sleepCtrlState.setHold(on)
	syncSleepPoll()
}

// StartSleepTimer resets the sleep handshake, wires its hooks and starts the
// wake-ahead timer goroutine once. Called from ble.Init after the host has
// synced: the handshake takes over the NoLightSleep reference Init held.
func StartSleepTimer() {
	if sleepEpoch.IsZero() {
		sleepEpoch = time.Now()
	}
	if sleepWakeCh == nil {
		sleepWakeCh = make(chan struct{}, 1)
	}
	sleepCtrlState.acquire = sleepHooksAcquire
	sleepCtrlState.release = sleepHooksRelease
	sleepCtrlState.phyDisable = cSleepPhyDisable
	sleepCtrlState.phyEnable = cSleepPhyEnable
	sleepCtrlState.clockSync = cSleepClockSync
	sleepCtrlState.notify = signalSleep
	sleepCtrlState.start()
	if sleepLoopOn.CompareAndSwap(0, 1) {
		go sleepTimerLoop()
	}
	syncSleepPoll()
}

// StopSleepTimer parks the handshake (ble.Deinit): no new wake-ahead deadlines
// are armed and the vendor tasks stop parking. The controller disable path
// wakes a sleeping controller before disabling it; phase3 then restores the
// PHY and the reference for Deinit's final release.
func StopSleepTimer() {
	sleepCtrlState.stop()
	cSetSleepPoll(0)
}

// sleepTimerLoop is the wake-ahead timer goroutine. It sleeps on a Go timer
// until the armed deadline or a wake signal (phase1 moved the deadline,
// start/stop), so it never polls when idle and re-evaluates an earlier
// deadline as soon as phase1 signals.
func sleepTimerLoop() {
	t := time.NewTimer(time.Hour)
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	for {
		syncSleepPoll()
		waitUs := sleepCtrlState.step(monoNowUs())
		if waitUs <= 0 {
			<-sleepWakeCh
			continue
		}
		t.Reset(time.Duration(waitUs) * time.Microsecond)
		select {
		case <-t.C:
		case <-sleepWakeCh:
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
		}
	}
}

//export llgo_nimble_sleep_phase1
func llgo_nimble_sleep_phase1(lpcycles uint32) {
	sleepCtrlState.phase1(lpcycles, monoNowUs())
}

//export llgo_nimble_sleep_phase2
func llgo_nimble_sleep_phase2() {
	sleepCtrlState.phase2()
}

//export llgo_nimble_sleep_phase3
func llgo_nimble_sleep_phase3() {
	sleepCtrlState.phase3()
}

//export llgo_nimble_sleep_phy_on
func llgo_nimble_sleep_phy_on() int32 {
	if sleepCtrlState.phyOn.Load() != 0 {
		return 1
	}
	return 0
}
