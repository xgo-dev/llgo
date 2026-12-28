//go:build llgo && baremetal && esp32c3

// The register-level sleep backend for the ESP32-C3: no ESP-IDF, no
// FreeRTOS, no glue template. It keeps the package's public API byte for
// byte (sleep.go) and drives the RTC_CNTL block the way IDF's
// esp_hw_support/port/esp32c3/rtc_sleep.c and esp_sleep/sleep_modes.c do,
// so a plain `llgo build -target esp32c3-flash` program can deep sleep and
// wake on the RTC timer or on GPIO 0..5.
//
// # What the C3 has instead of the S31 PMU
//
// The C3 predates the S31 PMU state machine: its power-down sequencing is
// the RTC_CNTL block's own hardware state machine, configured by plain
// register fields (DIG_PWC / DIG_ISO / BIAS_CONF / CLK_CONF / SDIO_CONF /
// OPTIONS0) plus two analog trims through the REGI2C bridge. This backend
// writes the same fields rtc_sleep_init does for the default deep-sleep
// flag set (digital top, VDDSDIO, RC 8M, XTAL, wifi, BT, CPU and the
// digital wrapper powered down; RTC "default mode": RTC regulator on with
// 0.7 V dbias and dbg_atten 15 so the RTC memory and the wakeup pads keep
// working), the state-machine waits rtc_sleep_low_init uses for a deep
// sleep, then asserts RTC_CNTL_STATE0.SLEEP_EN and polls the interrupt raw
// bits the way rtc_sleep_start does.
//
// # What is implemented
//
//   - DeepSleep with the RTC timer and GPIO 0..5 wakeups.
//   - WakeCause / ResetCause / Ticks / SlowClockHz / Retention (the 8 KiB
//     RTC slow memory at 0x50000000).
//   - LightSleep, touch wakeup and any other trigger are not implemented
//     and report an error: the C3 has no touch sensor, and light sleep
//     needs the CPU-retention context save this backend does not provide.
//
// # Wakeup sources
//
//   - Timer: the RTC timer's single alarm. The deadline is written to
//     SLP_TIMER0/1 (SLP_VAL_HI is 16 bits, the comparator is 48 bits wide)
//     and armed with MAIN_TIMER_ALARM_EN; the RTC domain raises
//     RTC_TIMER_TRIG_EN as the wakeup cause. The counter is the RTC slow
//     clock (RC_SLOW, ~136 kHz); the backend calibrates it once against
//     the runtime clock.
//   - GPIO: GPIO 0..5 have a wakeup path through an HP-peripheral
//     power-down sleep (SOC_GPIO_SUPPORT_HP_PERIPH_PD_SLEEP_WAKEUP). The
//     pad is configured as a GPIO input with the pull resistor against
//     the wake level and held through the power-down; the RTC domain
//     samples the held pad through RTC_CNTL_GPIO_WAKEUP (per-pin enable at
//     bit 31-n, level type at 23-3n) and raises RTC_GPIO_TRIG_EN.
//
// # Console output
//
// A deep sleep request powers the HP domain, and with it the UART, down;
// bytes still sitting in the console TX FIFO at that point are lost, so a
// caller that wants its last line on the wire must let the console drain
// before calling DeepSleep.
package sleep

import (
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// maxWakeupPin is the highest pad with a wakeup path on this chip:
// SOC_GPIO_HP_PERIPH_PD_SLEEP_WAKEABLE_MASK covers GPIO 0..5.
const maxWakeupPin = slC3MaxWakeupPin

var c3CalibHz uint32

// hwTicks snapshots and reads the RTC slow-clock cycle counter
// (rtc_timer_ll_get_cycle_count: pulse TIME_UPDATE, then read the latched
// low/high halves).
func hwTicks() uint64 {
	mmio.Set32(slC3RtcCntlBase+slC3TimeUpdateOff, slC3TimeUpdate)
	lo := mmio.Read32(slC3RtcCntlBase + slC3Time0Off)
	hi := mmio.Read32(slC3RtcCntlBase + slC3Time1Off)
	return uint64(hi)<<32 | uint64(lo)
}

// hwRetention exposes the RTC slow memory (0x50000000..0x50002000, 8 KiB)
// as a byte slice: the RTC domain keeps it powered through a deep sleep.
func hwRetention() []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(slC3RtcMemBase)), slC3RtcMemSize)
}

// hwSlowClockHz calibrates the RTC slow clock (RC_SLOW) once and caches
// it: the runtime clock measures the wall time while the RTC counter
// advances.
func hwSlowClockHz() uint32 {
	if c3CalibHz != 0 {
		return c3CalibHz
	}
	t0 := hwTicks()
	start := time.Now()
	for time.Since(start) < 20*time.Millisecond {
	}
	elapsed := time.Since(start)
	t1 := hwTicks()
	hz := uint32(0)
	if elapsed > 0 && t1 > t0 {
		hz = uint32(uint64(t1-t0) * uint64(time.Second) / uint64(elapsed))
	}
	// RC_SLOW is the only always-on slow source the C3 sleeps on; a value
	// outside the plausible band means the measurement failed and the
	// nominal frequency is safer than a wrong deadline.
	if hz < 20_000 || hz > 200_000 {
		hz = slC3SlowHzNominal
	}
	c3CalibHz = hz
	return hz
}

// hwResetCause reads the HP core reset cause (RESET_STATE.RESET_CAUSE_PROCPU,
// reset_reasons.h: 0x05 = deep sleep reset).
func hwResetCause() uint32 {
	v := mmio.Read32(slC3RtcCntlBase + slC3ResetStateOff)
	return v & slC3ResetCauseMsk
}

// hwWakeupStatus reads the RTC wakeup-cause word and maps its trigger bits
// onto the package's Cause values.
func hwWakeupStatus() uint32 {
	return c3WakeupCause(mmio.Read32(slC3RtcCntlBase + slC3SlpWakeupCauseOff))
}

// armTimer points the RTC timer alarm at now+ticks and enables the
// comparator (rtc_timer_ll_set_wakeup_time).
func armTimer(ticks uint64) {
	deadline := (hwTicks() + ticks) & maxTimerTicks
	mmio.Clear32(slC3RtcCntlBase+slC3SlpTimer1Off, slC3SlpTimerAlarmEn)
	mmio.Write32(slC3RtcCntlBase+slC3SlpTimer0Off, uint32(deadline))
	mmio.Write32(slC3RtcCntlBase+slC3SlpTimer1Off, uint32(deadline>>32)&slC3SlpTimerValHiMsk)
	mmio.Write32(slC3RtcCntlBase+slC3IntClrOff, slC3IntMainTimer)
	mmio.Set32(slC3RtcCntlBase+slC3SlpTimer1Off, slC3SlpTimerAlarmEn)
}

// disarmTimer stops the alarm and drops its stale interrupt flag
// (rtc_timer_ll_clear_wakeup_time).
func disarmTimer() {
	mmio.Clear32(slC3RtcCntlBase+slC3SlpTimer1Off, slC3SlpTimerAlarmEn)
	mmio.Write32(slC3RtcCntlBase+slC3IntClrOff, slC3IntMainTimer)
}

// armGPIOWakeup configures the selected pads for a deep-sleep wakeup
// (gpio_ll_wakeup_enable_on_hp_periph_powerdown_sleep +
// esp_sleep_gpio_wakeup_prepare_on_hp_periph_powerdown): pad input enabled
// with the pull resistor against the wake level, the pad held through the
// power-down, the per-pin wakeup enable and level type set, the wakeup
// filter on and the stale status cleared.
func armGPIOWakeup(mask, level uint32) {
	// Drop the wakeup status left over from an earlier sleep
	// (rtc_cntl_ll_gpio_clear_wakeup_status: set then clear the WT bit).
	mmio.Set32(slC3RtcCntlBase+slC3GpioWakeupOff, slC3GpioStatusClr)
	mmio.Clear32(slC3RtcCntlBase+slC3GpioWakeupOff, slC3GpioStatusClr)
	// The RTC domain samples the pads with their filter on, and the per-pin
	// clock gate has to be open for the wakeup register to work.
	mmio.Set32(slC3RtcCntlBase+slC3ExtWakeupConfOff, slC3ExtWakeupGpioFilter)
	mmio.Set32(slC3RtcCntlBase+slC3GpioWakeupOff, slC3GpioPinClkGate)

	for pin := uint(0); pin <= uint(maxWakeupPin); pin++ {
		bit := uint32(1) << pin
		if mask&bit == 0 {
			continue
		}
		// Pad: GPIO function, input enabled, pull against the wake level.
		pad := slC3IoMuxBase + slC3IomuxPin0Off + uintptr(pin)*slC3IomuxStride
		v := mmio.Read32(pad)
		v &^= slC3IomuxFunIe | slC3IomuxFunPu | slC3IomuxFunPd | slC3IomuxMcuSelMsk
		v |= slC3IomuxFunIe | slC3IomuxGpioFunc
		if level&bit != 0 {
			// Wake on high: hold the pad low.
			v |= slC3IomuxFunPd
		} else {
			// Wake on low: hold the pad high.
			v |= slC3IomuxFunPu
		}
		mmio.Write32(pad, v)

		// Hold the pad through the HP peripheral power-down.
		mmio.Set32(slC3RtcCntlBase+slC3PadHoldOff, bit)

		// PINn wakeup enable (bit 31-n) and level type (3-bit field at
		// 23-3n).
		w := mmio.Read32(slC3RtcCntlBase + slC3GpioWakeupOff)
		w |= uint32(1) << (slC3GpioWakeupEnSh - pin)
		sh := slC3GpioIntTypeSh - 3*pin
		it := slC3GpioIntLow
		if level&bit != 0 {
			it = slC3GpioIntHigh
		}
		w = w&^(slC3GpioIntTypeMsk<<sh) | it<<sh
		mmio.Write32(slC3RtcCntlBase+slC3GpioWakeupOff, w)
	}
}

// c3Regi2cWriteMask is REGI2C_WRITE_MASK: read-modify-write one field of
// one register on an analog-I2C slave (block, addr, wait idle, issue the
// transaction word).
func c3Regi2cWriteMask(block uint32, regAddr uint8, msb, lsb, data uint8) bool {
	if !c3Regi2cWaitIdle() {
		return false
	}
	mmio.Write32(slC3AnaMstCtrl, block&slC3Regi2cBlkMask|(uint32(regAddr)<<slC3Regi2cAddrSh))
	if !c3Regi2cWaitIdle() {
		return false
	}
	cur := (mmio.Read32(slC3AnaMstCtrl) >> slC3Regi2cDataSh) & 0xFF
	width := msb - lsb + 1
	mask := uint32(1)<<width - 1
	v := (cur &^ (mask << lsb)) | ((uint32(data) & mask) << lsb)
	mmio.Write32(slC3AnaMstCtrl, block&slC3Regi2cBlkMask|
		(uint32(regAddr)<<slC3Regi2cAddrSh)|
		slC3Regi2cWrCtl|
		(v<<slC3Regi2cDataSh))
	return c3Regi2cWaitIdle()
}

// c3Regi2cWaitIdle bounds the busy-wait with an iteration cap.
func c3Regi2cWaitIdle() bool {
	for i := 0; i < 100_000; i++ {
		if mmio.Read32(slC3AnaMstCtrl)&slC3Regi2cBusy == 0 {
			return true
		}
	}
	return false
}

// c3SleepInit writes the deep-sleep power configuration IDF's
// rtc_sleep_init programs for the C3 default deep-sleep flag set.
func c3SleepInit() {
	// Digital power domains: wifi, BT and the CPU top are powered down;
	// the digital wrapper goes down with them (deep_slp branch below);
	// the digital peripheral domain stays on.
	mmio.Clear32(slC3RtcCntlBase+slC3DigIsoOff, slC3WifiForceNoIso)
	mmio.Clear32(slC3RtcCntlBase+slC3DigPwcOff, slC3WifiForcePu)
	mmio.Set32(slC3RtcCntlBase+slC3DigPwcOff, slC3WifiPdEn)
	mmio.Clear32(slC3RtcCntlBase+slC3DigIsoOff, slC3BtForceNoIso)
	mmio.Clear32(slC3RtcCntlBase+slC3DigPwcOff, slC3BtForcePu)
	mmio.Set32(slC3RtcCntlBase+slC3DigPwcOff, slC3BtPdEn)
	mmio.Set32(slC3RtcCntlBase+slC3DigPwcOff, slC3CpuTopPdEn)
	mmio.Clear32(slC3RtcCntlBase+slC3DigPwcOff, slC3DgPeriPdEn)

	// The monitor-side bias fields fall back to their reset defaults (0)
	// and the sleep-side view gets the "default mode" trim: dbg_atten 15,
	// bias_sleep and pd_cur on. The RTC and digital LDO dbias of the sleep
	// state are programmed through the REGI2C bridge (RTC_DREG_SLEEP = 25,
	// DIG_DREG_SLEEP = 0).
	v := mmio.Read32(slC3RtcCntlBase + slC3BiasConfOff)
	v &^= slC3DbgAttenMonitorMsk | slC3BiasSleepMonitor | slC3PdCurMonitor
	mmio.Write32(slC3RtcCntlBase+slC3BiasConfOff, v)
	c3Regi2cWriteMask(slC3I2cDigReg, slC3DigRegRtcDregSleep, 4, 0, slC3RtcDbiasDeepSleep)
	c3Regi2cWriteMask(slC3I2cDigReg, slC3DigRegDigDregSleep, 4, 0, slC3DigDbiasDeepSleep)
	v = mmio.Read32(slC3RtcCntlBase + slC3BiasConfOff)
	v = v&^slC3DbgAttenDeepMsk | slC3DbgAttenDeepDefault<<slC3DbgAttenDeepSh
	mmio.Write32(slC3RtcCntlBase+slC3BiasConfOff, v|slC3BiasSleepDeep|slC3PdCurDeep)

	// deep_slp: the ULP IR clock is forced off, the digital wrapper is
	// powered down and the analog regulators release their I2C pulls.
	c3Regi2cWriteMask(slC3I2cUlp, slC3UlpIrForceXpdCk, slC3UlpIrForceBit, slC3UlpIrForceBit, 0)
	mmio.Set32(slC3RtcCntlBase+slC3DigPwcOff, slC3DgWrapPdEn)
	mmio.Clear32(slC3RtcCntlBase+slC3AnaConfOff,
		slC3AnaCkgenI2cPu|slC3AnaPllI2cPu|slC3AnaRfrxPbusPu|slC3AnaTxrfI2cPu)
	mmio.Clear32(slC3RtcCntlBase+slC3Options0Off, slC3Options0BbI2cForcePu)

	// Keep the LSLP and fast memories on.
	mmio.Set32(slC3RtcCntlBase+slC3DigPwcOff, slC3LslpMemForcePu|slC3FastmemForceLpu)

	// The RTC regulator stays on in sleep.
	mmio.Set32(slC3RtcCntlBase+slC3RtcCntlRegOff, slC3RegulatorForcePu)

	// RC 8M is powered down; the state machine controls it.
	mmio.Clear32(slC3RtcCntlBase+slC3ClkConfOff, slC3ClkConfCk8mForcePu|slC3ClkConfCk8mForceNoGating)

	// The RTC watchdog pauses in sleep (rtc_wdt_en = 0): unlock the write
	// protection, set pause_in_slp, lock again.
	mmio.Write32(slC3RtcCntlBase+slC3WdtWprotectOff, slC3WdtWriteKey)
	mmio.Set32(slC3RtcCntlBase+slC3WdtConfig0Off, slC3WdtPauseInSlp)
	mmio.Write32(slC3RtcCntlBase+slC3WdtWprotectOff, 0)

	// VDDSDIO is controlled by the state machine and powers down.
	mmio.Clear32(slC3RtcCntlBase+slC3SdioConfOff, slC3SdioForce)
	mmio.Set32(slC3RtcCntlBase+slC3SdioConfOff, slC3SdioPdEn)

	// Sleep rejection is enabled for later requests.
	mmio.Set32(slC3RtcCntlBase+slC3SlpRejectConfOff, slC3DeepSlpRejectEn|slC3LightSlpRejectEn)

	// The crystal is powered down and its clock is not forced.
	mmio.Clear32(slC3RtcCntlBase+slC3Options0Off, slC3Options0XtlForcePu)
	mmio.Clear32(slC3RtcCntlBase+slC3ClkConfOff, slC3ClkConfXtalNoGating)
}

// c3SleepLowInit programs the state-machine waits for a deep sleep: the
// fixed cycle defaults rtc_sleep_low_init uses when dslp is true.
func c3SleepLowInit() {
	v := mmio.Read32(slC3RtcCntlBase + slC3Timer1Off)
	v = v&^(slC3PllBufWaitMsk|slC3XtlBufWaitMsk|slC3Ck8mWaitMsk) |
		slC3PllBufWaitDefault<<slC3PllBufWaitSh |
		slC3XtlBufWaitDefault<<slC3XtlBufWaitSh |
		slC3Ck8mWaitDefault<<slC3Ck8mWaitSh
	mmio.Write32(slC3RtcCntlBase+slC3Timer1Off, v)
}

// hwEnter runs the full deep-sleep sequence: configure the armed wakeup
// sources, write the power and state-machine configuration, then request
// the sleep transition and wait for the RTC domain to answer.
//
// Return codes: errSleepRejected = the RTC domain refused the request (a
// real deep sleep resets the core before the poll sees anything), or the
// request used a feature the C3 backend does not implement
// (errUnsupported for light sleep and touch wakeup, errInvalidPin for a
// pad outside GPIO 0..5).
func hwEnter(req sleepReq) int32 {
	if !req.deep {
		return errUnsupported
	}
	if req.wakeMask&uint32(CauseTouch) != 0 {
		return errUnsupported
	}
	if req.gpioMask&^uint32(slC3GpioWakeableMask) != 0 {
		return errInvalidPin
	}

	if req.wakeMask&uint32(CauseTimer) != 0 && req.timerTicks > 0 {
		armTimer(req.timerTicks)
	} else {
		disarmTimer()
	}
	if req.wakeMask&uint32(CauseGPIO) != 0 {
		armGPIOWakeup(req.gpioMask, req.gpioLevel)
	}

	c3SleepInit()
	c3SleepLowInit()

	// The wakeup-enable word is the RTC_*_TRIG_EN bit mask, not the
	// package's Cause values.
	wakeupOpt := c3WakeupOpt(req.wakeMask)

	// rtc_deep_sleep_start's entry: wakeup enable, an empty reject mask
	// (deep sleep is forced through), clear the stale status and the
	// reject cause.
	v := mmio.Read32(slC3RtcCntlBase + slC3WakeupStateOff)
	v = v&^slC3WakeupEnaMsk | wakeupOpt<<slC3WakeupEnaSh
	mmio.Write32(slC3RtcCntlBase+slC3WakeupStateOff, v)

	v = mmio.Read32(slC3RtcCntlBase + slC3SlpRejectConfOff)
	v &^= slC3SleepRejectEnaMsk
	mmio.Write32(slC3RtcCntlBase+slC3SlpRejectConfOff, v)

	mmio.Write32(slC3RtcCntlBase+slC3IntClrOff, slC3IntSlpReject|slC3IntSlpWakeup)
	mmio.Set32(slC3RtcCntlBase+slC3State0Off, slC3State0RejectCauseClr)

	// Request the transition and wait for the RTC domain to answer. A
	// deep sleep that really takes the HP domain down resets the core
	// before the poll sees a bit, so any answer is a refusal.
	mmio.Set32(slC3RtcCntlBase+slC3State0Off, slC3State0SleepEn)
	for {
		raw := mmio.Read32(slC3RtcCntlBase + slC3IntRawOff)
		if raw&(slC3IntSlpReject|slC3IntSlpWakeup) != 0 {
			mmio.Write32(slC3RtcCntlBase+slC3IntClrOff, slC3IntSlpReject|slC3IntSlpWakeup)
			return errSleepRejected
		}
	}
}
