package sleep

// sleepChip is the hardware surface the sleep enter/exit sequence drives.
// The S31 backend binds it to the register window (sleep_baremetal.go); host
// tests bind a scripted fake to check the sequence - in particular that every
// non-deep exit, a wake or a PMU rejection alike, restores the parked CPU
// clock tree and disarms the wake hardware the request armed.
type sleepChip interface {
	regAccess

	// Wake-source and PMU state programming.
	selectFastClockRC()
	slowClockHz() uint32
	fastClockHz() uint32
	parkCpuClock() (sel uint32, div [4]uint32)
	restoreCpuClock(sel uint32, div [4]uint32)
	releaseDomainForces()
	assertActiveState()
	armTimer(ticks uint64)
	disarmTimer()
	armEXT1(mask, level uint32, deep bool)
	disarmEXT1(mask uint32)
	armTouch(ch, thresh uint32)
	armUART(num int, threshold uint32)
	programSleepState(deep, lpCore bool)
	programSleepParams(deep bool, hz, fastHz uint32)

	// PMU request handshake.
	setSleepKind(deep bool)
	requestSleep(deep bool, wakeMask uint32)
	pmuRejected() bool
	pmuWoke() bool
	ackReject()
	ackWake()
}

// enterSleep runs the full sleep sequence: program the wakeup sources and
// PMU state banks, latch the sleep request, wait for the PMU to answer and
// clean up.
//
// Return codes: 0 = a light sleep completed and the CPU woke up (deep sleep
// resets before reaching here), errSleepRejected = the PMU refused the
// request or a deep-sleep request unexpectedly returned.
func enterSleep(chip sleepChip, req sleepReq) int32 {
	deep := req.deep
	wakeMask := req.wakeMask

	// UART, WiFi, Bluetooth and USB wakeups only exist while the HP domain
	// stays powered; refuse a deep-sleep request that asks for them before
	// touching any hardware.
	if deep && wakeMask&lightOnlyCauseMask != 0 {
		return errUnsupported
	}

	chip.selectFastClockRC()
	hz := chip.slowClockHz()
	fastHz := chip.fastClockHz()
	var savedSel uint32
	var savedDiv [4]uint32
	if !deep {
		savedSel, savedDiv = chip.parkCpuClock()
	}

	chip.releaseDomainForces()
	chip.assertActiveState()

	if wakeMask&uint32(CauseTimer) != 0 && req.timerTicks > 0 {
		chip.armTimer(req.timerTicks)
	} else {
		chip.disarmTimer()
	}
	if wakeMask&uint32(CauseGPIO) != 0 {
		chip.armEXT1(req.gpioMask, req.gpioLevel, deep)
	}
	if wakeMask&uint32(CauseTouch) != 0 {
		chip.armTouch(req.touchChan, req.touchThresh)
	}
	for num := 0; num < maxUARTPorts; num++ {
		if req.uartMask&(1<<uint(num)) != 0 {
			chip.armUART(num, req.uartThresh[num])
		}
	}

	chip.programSleepState(deep, wakeMask&uint32(CauseLPCore) != 0)
	chip.programSleepParams(deep, hz, fastHz)

	// Tell the ROM which sleep kind this is (LP_SYS STORE8 bit 0).
	chip.setSleepKind(deep)

	// Wakeup enable mask, reject mask (a light sleep returns at once if a
	// source is already asserted; a deep sleep is forced through), clear the
	// reject cause and the PMU interrupt status, latch the request.
	chip.requestSleep(deep, wakeMask)

	var code int32
	for {
		if chip.pmuRejected() {
			chip.ackReject()
			code = errSleepRejected
			break
		}
		if chip.pmuWoke() {
			chip.ackWake()
			if deep {
				// Deep sleep resets the core; a returning request means
				// the hardware refused it.
				code = errSleepRejected
			}
			break
		}
	}

	if !deep {
		// Every light-sleep exit - a wake or a rejection - undoes what
		// the request armed and puts the parked clock tree back: the PMU
		// restores HP_ACTIVE only on a wake, never on a rejection.
		chip.disarmTimer()
		if !req.keepWake {
			chip.disarmEXT1(req.gpioMask)
		}
		chip.restoreCpuClock(savedSel, savedDiv)
	}
	return code
}
