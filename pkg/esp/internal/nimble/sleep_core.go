package nimble

import "sync/atomic"

// sleepCtrl is the host-side state machine of the BTDM controller sleep
// handshake (BTDM sleep mode 1, main XTAL 1 MHz low-power clock).
//
// The controller blob drives it through the OSI sleep callbacks wired in
// btdm_c3.c / btdm_s3.c:
//
//	check_duration -> the controller has a long enough idle window
//	phase1(lp)     -> arm the wake-ahead deadline (lp cycles at 1 MHz = us)
//	phase2         -> BT PHY off, drop the NoLightSleep reference
//	phase3         -> take the reference back, BT PHY on, wait clock sync
//
// The timer goroutine in sleep_llgo.go (bare-metal builds) calls step at the
// armed deadline; host tests drive the same state machine with a fake clock.
//
// The state is only touched with atomics: phase1..phase3 run on the
// controller task (phase1 with CPU interrupts masked by the OSI glue) while
// step runs on the timer goroutine. phase1 is lock-free; phase2/phase3 call
// the PM/PHY hooks (which may take the PM mutex) after updating the state.
type sleepCtrl struct {
	// Platform hooks. A nil hook is a no-op (host tests install fakes).
	acquire    func() error // take the NoLightSleep reference
	release    func() error // drop the NoLightSleep reference
	phyDisable func()       // esp_phy_disable(PHY_MODEM_BT)
	phyEnable  func()       // esp_phy_enable(PHY_MODEM_BT)
	clockSync  func()       // wait for the controller sleep clock to sync
	notify     func()       // wake the timer goroutine (non-blocking)

	deadline atomic.Int64 // monotonic microseconds
	pending  atomic.Uint32
	retry    atomic.Uint32 // acquire retries left after a PM error

	ready    atomic.Uint32 // start() ran: the handshake owns the reference
	stopped  atomic.Uint32 // stop() ran: no new wake-ahead deadlines
	sleeping atomic.Uint32 // controller is between phase2 and phase3
	phyOn    atomic.Uint32 // the handshake enabled the BT PHY
	lockHeld atomic.Uint32 // the handshake holds the NoLightSleep reference
	hold     atomic.Uint32 // keep the CPU awake (active BLE connection)
}

const (
	// sleepMinUncertaintyUs is the minimum wake-ahead margin before the
	// controller's own wake-up: the scheduler wakes the timer goroutine,
	// which takes the NoLightSleep reference; then the controller wakes on
	// its LP timer and its task (parked in 4 ms slices) runs phase3 to power
	// the PHY. 6 ms covers the 4 ms park plus the phase3 work.
	sleepMinUncertaintyUs = 6000
	// sleepRetryUs is the retry interval after a failed NoLightSleep acquire.
	sleepRetryUs = 1000
	// sleepMaxRetries bounds the retries so a broken PM policy cannot spin
	// the timer goroutine forever.
	sleepMaxRetries = 20
)

func (c *sleepCtrl) signal() {
	if c.notify != nil {
		c.notify()
	}
}

func (c *sleepCtrl) acquireLock() bool {
	if c.acquire == nil {
		return true
	}
	return c.acquire() == nil
}

func (c *sleepCtrl) releaseLock() bool {
	if c.release == nil {
		return true
	}
	return c.release() == nil
}

// start resets the handshake for a freshly synced host. The caller holds the
// NoLightSleep reference (Init's bring-up reference) and the BT PHY is on:
// the handshake takes over that reference and releases it when the controller
// enters sleep.
func (c *sleepCtrl) start() {
	c.ready.Store(1)
	c.stopped.Store(0)
	c.sleeping.Store(0)
	c.phyOn.Store(1)
	c.lockHeld.Store(1)
	c.hold.Store(0)
	c.pending.Store(0)
	c.retry.Store(0)
	c.signal()
}

// stop parks the handshake: no new wake-ahead deadlines are armed. The
// controller may still be asleep; the caller wakes it before disabling the
// controller (esp_bt_controller_disable) and phase3 then restores the PHY and
// the reference.
func (c *sleepCtrl) stop() {
	c.stopped.Store(1)
	c.pending.Store(0)
	c.signal()
}

// phase1 arms the wake-ahead deadline for a controller sleep of lpcycles
// 1 MHz low-power-clock cycles (one cycle per microsecond). The deadline is
// the sleep duration minus the uncertainty margin (1/2048 of the sleep,
// floored at sleepMinUncertaintyUs); a sleep shorter than the margin fires
// immediately, keeping the CPU awake for the whole window.
func (c *sleepCtrl) phase1(lpcycles uint32, nowUs int64) {
	if c.ready.Load() == 0 || c.stopped.Load() != 0 || lpcycles == 0 {
		return
	}
	us := int64(lpcycles)
	unc := us >> 11
	if unc < sleepMinUncertaintyUs {
		unc = sleepMinUncertaintyUs
	}
	dl := nowUs + us - unc
	if dl < nowUs {
		dl = nowUs
	}
	c.deadline.Store(dl)
	c.retry.Store(sleepMaxRetries)
	c.pending.Store(1)
	c.signal()
}

// step advances the wake-ahead timer at nowUs (monotonic microseconds) and
// returns how long the timer goroutine should wait before calling step again,
// or 0 when nothing is armed or the deadline already fired.
func (c *sleepCtrl) step(nowUs int64) int64 {
	if c.stopped.Load() != 0 || c.pending.Load() == 0 {
		return 0
	}
	dl := c.deadline.Load()
	if nowUs < dl {
		return dl - nowUs
	}
	if c.wakeAhead(nowUs) {
		return c.deadline.Load() - nowUs
	}
	return 0
}

// wakeAhead runs when the wake-ahead deadline arrives: it takes the
// NoLightSleep reference back so the CPU is awake before the controller's own
// wake-up. It does not wake the controller: the controller wakes itself on
// its LP timer (IDF's timer event only acquires the PM lock too).
//
// It reports true when a failed acquire was rescheduled for a retry.
func (c *sleepCtrl) wakeAhead(nowUs int64) bool {
	if c.sleeping.Load() == 0 || c.lockHeld.Load() != 0 {
		c.pending.Store(0)
		return false
	}
	if c.acquireLock() {
		c.lockHeld.Store(1)
		c.pending.Store(0)
		return false
	}
	// The PM switch failed: retry shortly; the controller's BT wakeup trigger
	// still wakes the CPU if the retries run out.
	if c.retry.Add(^uint32(0)) == 0 {
		c.pending.Store(0)
		return false
	}
	c.deadline.Store(nowUs + sleepRetryUs)
	return true
}

// phase2 runs when the controller enters sleep: the BT PHY is powered down
// and the NoLightSleep reference is dropped so the CPU can light sleep.
// While hold is set (an active BLE connection) the reference stays held and
// only the controller sleeps.
func (c *sleepCtrl) phase2() {
	if c.ready.Load() == 0 {
		return
	}
	c.sleeping.Store(1)
	if c.phyOn.Swap(0) == 1 && c.phyDisable != nil {
		c.phyDisable()
	}
	if c.hold.Load() == 0 && c.lockHeld.Swap(0) == 1 {
		if !c.releaseLock() {
			// The release failed: the lock stays held (pm contract).
			c.lockHeld.Store(1)
		}
	}
}

// phase3 runs when the controller leaves sleep: cancel the wake-ahead timer,
// take the NoLightSleep reference back, power the BT PHY up and wait for the
// controller sleep clock to sync.
func (c *sleepCtrl) phase3() {
	if c.ready.Load() == 0 {
		return
	}
	c.pending.Store(0)
	c.sleeping.Store(0)
	for i := 0; i < 3 && c.lockHeld.Load() == 0; i++ {
		if c.acquireLock() {
			c.lockHeld.Store(1)
		}
	}
	if c.phyOn.Swap(1) == 0 && c.phyEnable != nil {
		c.phyEnable()
	}
	if c.clockSync != nil {
		c.clockSync()
	}
}

// setHold keeps the CPU awake while the controller still sleeps (an active
// BLE connection: missing connection events would drop the link). Turning it
// off hands the reference back to the handshake at the next sleep entry.
func (c *sleepCtrl) setHold(on bool) {
	if on {
		c.hold.Store(1)
		if c.lockHeld.Load() == 0 && c.acquireLock() {
			c.lockHeld.Store(1)
		}
		return
	}
	c.hold.Store(0)
}

// held reports whether the handshake currently holds the NoLightSleep
// reference (the controller is awake or the CPU is held awake).
func (c *sleepCtrl) held() bool { return c.lockHeld.Load() != 0 }

// isSleeping reports whether the controller is between phase2 and phase3.
func (c *sleepCtrl) isSleeping() bool { return c.sleeping.Load() != 0 }
