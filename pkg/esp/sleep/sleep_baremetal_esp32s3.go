//go:build llgo && baremetal && esp32s3

// The register-level sleep backend for the ESP32-S3: no ESP-IDF, no
// FreeRTOS, no glue template. It keeps the package's public API byte for
// byte (sleep.go) and drives the RTC_CNTL block the way IDF's
// esp_hw_support/port/esp32s3/rtc_sleep.c and esp_sleep/sleep_modes.c do,
// so a plain `llgo build -target esp32s3` program can deep sleep on the
// RTC timer or GPIO 0..21, and light sleep on the RTC timer, GPIO 0..21,
// UART0/UART1, WiFi or Bluetooth.
//
// # What the S3 has
//
// The S3 is a classic RTC_CNTL chip (like the C3): its power-down
// sequencing is the RTC_CNTL block's hardware state machine, configured by
// plain register fields (DIG_PWC / DIG_ISO / BIAS_CONF / CLK_CONF /
// SDIO_CONF / PWC / OPTIONS0 / REGULATOR_DRV_CTRL) plus two analog trims
// through the REGI2C bridge. This backend writes the same fields
// rtc_sleep_init does for the default deep-sleep flag set (digital top,
// VDDSDIO, RC 8M, XTAL, modem, CPU and the digital wrapper powered down;
// RTC "default mode": RTC regulator on with 0.7 V dbias and dbg_atten 14),
// the state-machine waits rtc_sleep_low_init uses for a deep sleep, then
// asserts RTC_CNTL_STATE0.SLEEP_EN and polls the interrupt raw bits the way
// rtc_sleep_start does.
//
// # What is implemented
//
//   - DeepSleep with the RTC timer and GPIO 0..21 wakeups (the RTC domain
//     state machine, rtc_sleep_init with the default deep-sleep flags).
//   - LightSleep with the RTC timer, GPIO 0..21, UART0/UART1, WiFi and
//     Bluetooth triggers. rtc_sleep_init is called with the default
//     light-sleep flags (RTC_SLEEP_PD_XTAL | PD_INT_8M; RTC_PERIPH stays
//     powered because IDF enables ESP_SLEEP_RTC_BUS_ISO_WORKAROUND on the
//     S3): the crystal and RC 8M are powered down by the RTC_CNTL state
//     machine and the HP domains stay on, so no CPU context save is
//     needed. The CPU is moved to the crystal clock and the BBPLL is
//     powered down before the sleep, then both are restored on wake (IDF
//     rtc_clk_cpu_freq_set_xtal_for_sleep / set_config).
//   - WakeCause / ResetCause / Ticks / SlowClockHz / Retention (the 8 KiB
//     RTC slow memory at 0x50000000).
//   - Touch, LP core and USB wakeups are refused with errUnsupported: the
//     S3 has no LP core and no USB sleep wakeup capability
//     (SOC_PM_SUPPORT_USB_WAKEUP is undefined), and the touch sleep
//     channel belongs to the touch driver's sleep configuration.
//
// # Wakeup sources
//
//   - Timer: the RTC timer's single alarm. The deadline is written to
//     SLP_TIMER0/1 (SLP_VAL_HI is 16 bits, the comparator is 48 bits wide)
//     and armed with MAIN_TIMER_ALARM_EN; the RTC domain raises
//     RTC_TIMER_TRIG_EN as the wakeup cause. The counter is the RTC slow
//     clock (RC_SLOW, ~136 kHz); the backend calibrates it once against
//     the runtime clock.
//   - GPIO: GPIO 0..21 have a wakeup path through an HP-peripheral
//     power-down sleep (SOC_GPIO_HP_PERIPH_PD_SLEEP_WAKEABLE_MASK). The
//     pad is routed to the RTC domain (RTCIO pad MUX_SEL=1, FUN_SEL=0,
//     FUN_IE=1, pull resistor against the wake level), held through the
//     power-down (RTC_CNTL_PAD_HOLD), and its RTCIO pin wakeup enable and
//     level type are set; the RTC domain raises RTC_GPIO_TRIG_EN. Light
//     sleep releases the hold, the wakeup enable and the pad mux when it
//     returns.
//   - UART0/UART1: the controller's UART_SLEEP_CONF.active_threshold
//     comparator counts RX rising edges (active_threshold = threshold-3)
//     and raises RTC_UART0_TRIG_EN / RTC_UART1_TRIG_EN. Light sleep only;
//     the UART must already be configured (pkg/esp/uart) and stays
//     powered. UART2 has no wakeup path on the S3.
//   - WiFi / Bluetooth: the RTC_WIFI_TRIG_EN / RTC_BT_TRIG_EN trigger
//     bits; the WiFi/BT stack must keep its modem in modem-sleep mode for
//     the hardware to raise them. Light sleep only.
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
	_ "unsafe" // for go:linkname

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

//go:linkname sleepS3Regi2cWriteMask C.llgo_sleep_s3_regi2c_write_mask
func sleepS3Regi2cWriteMask(block, hostID, regAddr, msb, lsb, data uint8)

//go:linkname sleepS3ClkDown C.llgo_sleep_s3_clk_down
func sleepS3ClkDown()

//go:linkname sleepS3ClkUp C.llgo_sleep_s3_clk_up
func sleepS3ClkUp()

// maxWakeupPin is the highest pad with a wakeup path on this chip:
// SOC_GPIO_HP_PERIPH_PD_SLEEP_WAKEABLE_MASK covers GPIO 0..21.
const maxWakeupPin = slS3MaxWakeupPin

var s3CalibHz uint32

// hwTicks snapshots and reads the RTC slow-clock cycle counter
// (rtc_timer_ll_get_cycle_count: pulse TIME_UPDATE, then read the latched
// low/high halves).
func hwTicks() uint64 {
	mmio.Set32(slS3RtcCntlBase+slS3TimeUpdateOff, slS3TimeUpdate)
	lo := mmio.Read32(slS3RtcCntlBase + slS3TimeLow0Off)
	hi := mmio.Read32(slS3RtcCntlBase + slS3TimeHigh0Off)
	return uint64(hi)<<32 | uint64(lo)
}

// hwRetention exposes the RTC slow memory (0x50000000..0x50002000, 8 KiB)
// as a byte slice: the RTC domain keeps it powered through a deep sleep.
func hwRetention() []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(slS3RtcMemBase)), slS3RtcMemSize)
}

// hwSlowClockHz calibrates the RTC slow clock (RC_SLOW) once and caches
// it: the runtime clock measures the wall time while the RTC counter
// advances.
func hwSlowClockHz() uint32 {
	if s3CalibHz != 0 {
		return s3CalibHz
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
	// RC_SLOW is the only always-on slow source the S3 sleeps on; a value
	// outside the plausible band means the measurement failed and the
	// nominal frequency is safer than a wrong deadline.
	if hz < 20_000 || hz > 200_000 {
		hz = slS3SlowHzNominal
	}
	s3CalibHz = hz
	return hz
}

// hwResetCause reads the HP core reset cause (RESET_STATE.RESET_CAUSE_PROCPU,
// reset_reasons.h: 0x05 = deep sleep reset).
func hwResetCause() uint32 {
	v := mmio.Read32(slS3RtcCntlBase + slS3ResetStateOff)
	return v & slS3ResetCauseMsk
}

// hwWakeupStatus reads the RTC wakeup-cause word and maps its trigger bits
// onto the package's Cause values.
func hwWakeupStatus() uint32 {
	return s3WakeupCause(mmio.Read32(slS3RtcCntlBase + slS3SlpWakeupCauseOff))
}

// armTimer points the RTC timer alarm at now+ticks and enables the
// comparator (rtc_timer_ll_set_wakeup_time).
func armTimer(ticks uint64) {
	deadline := (hwTicks() + ticks) & maxTimerTicks
	mmio.Clear32(slS3RtcCntlBase+slS3SlpTimer1Off, slS3SlpTimerAlarmEn)
	mmio.Write32(slS3RtcCntlBase+slS3SlpTimer0Off, uint32(deadline))
	mmio.Write32(slS3RtcCntlBase+slS3SlpTimer1Off, uint32(deadline>>32)&slS3SlpTimerValHiMsk)
	mmio.Write32(slS3RtcCntlBase+slS3IntClrOff, slS3IntMainTimer)
	mmio.Set32(slS3RtcCntlBase+slS3SlpTimer1Off, slS3SlpTimerAlarmEn)
}

// disarmTimer stops the alarm and drops its stale interrupt flag
// (rtc_timer_ll_clear_wakeup_time).
func disarmTimer() {
	mmio.Clear32(slS3RtcCntlBase+slS3SlpTimer1Off, slS3SlpTimerAlarmEn)
	mmio.Write32(slS3RtcCntlBase+slS3IntClrOff, slS3IntMainTimer)
}

// armUART programs the controller's active-edge threshold comparator and
// clears a stale wakeup interrupt (uart_ll_set_wakeup_edge_thrd: the
// hardware fires at field+3 rising edges; the S3 has no wakeup mode
// selector, only mode 0).
func armUART(num int, threshold uint32) {
	base := s3UartBase(num)
	off := base + slS3UartSleepConfOff
	v := mmio.Read32(off)
	v &^= slS3UartActiveThreshMsk
	v |= uartActiveThresh(threshold) & slS3UartActiveThreshMsk
	mmio.Write32(off, v)
	mmio.Write32(base+slS3UartIntClrOff, slS3UartIntWakeup)
}

// armGPIOWakeup configures the selected RTCIO pads for a level wakeup
// through the HP-peripheral power-down sleep path
// (gpio_ll_wakeup_enable_on_hp_periph_powerdown_sleep +
// rtcio_ll_wakeup_enable): the pad is routed to the RTC domain with its
// pull resistor against the wake level, held through the power-down, and
// its RTCIO pin wakeup enable and level type are set.
func armGPIOWakeup(mask, level uint32) {
	// Drop the wakeup status left over from an earlier sleep.
	mmio.Write32(slS3RtcioBase+slS3RtcioStatusW1tcOff, slS3RtcioStatusMsk<<slS3RtcioStatusShift)
	for pin := uint(0); pin <= uint(maxWakeupPin); pin++ {
		bit := uint32(1) << pin
		if mask&bit == 0 {
			continue
		}
		// Pad: RTC function, input enabled, pull against the wake level.
		pad := slS3RtcioBase + slS3RtcioPad0Off + uintptr(pin)*slS3RtcioPadStride
		v := mmio.Read32(pad)
		v &^= slS3PadFunSelMsk | slS3PadRue | slS3PadRde
		v |= slS3PadMuxSel | slS3PadFunIe
		if level&bit != 0 {
			// Wake on high: hold the pad low.
			v |= slS3PadRde
		} else {
			// Wake on low: hold the pad high.
			v |= slS3PadRue
		}
		mmio.Write32(pad, v)

		// Hold the pad through the HP peripheral power-down.
		mmio.Set32(slS3RtcCntlBase+slS3PadHoldOff, bit)

		// RTCIO pin wakeup enable and level type.
		wp := slS3RtcioBase + slS3RtcioPin0Off + uintptr(pin)*4
		w := mmio.Read32(wp)
		w &^= slS3RtcioIntTypeMsk << slS3RtcioIntTypeSh
		it := slS3RtcioIntLow
		if level&bit != 0 {
			it = slS3RtcioIntHigh
		}
		w |= slS3RtcioWakeupEn | it<<slS3RtcioIntTypeSh
		mmio.Write32(wp, w)
	}
}

// disarmGPIOWakeup undoes armGPIOWakeup after a light sleep returns: the
// pad hold is released, the RTCIO pin wakeup enable and level type are
// cleared, the pad goes back to the digital GPIO mux and the stale wakeup
// status is dropped.
func disarmGPIOWakeup(mask uint32) {
	mmio.Write32(slS3RtcioBase+slS3RtcioStatusW1tcOff, slS3RtcioStatusMsk<<slS3RtcioStatusShift)
	for pin := uint(0); pin <= uint(maxWakeupPin); pin++ {
		bit := uint32(1) << pin
		if mask&bit == 0 {
			continue
		}
		mmio.Clear32(slS3RtcCntlBase+slS3PadHoldOff, bit)
		wp := slS3RtcioBase + slS3RtcioPin0Off + uintptr(pin)*4
		w := mmio.Read32(wp)
		w &^= slS3RtcioWakeupEn | (slS3RtcioIntTypeMsk << slS3RtcioIntTypeSh)
		mmio.Write32(wp, w)
		pad := slS3RtcioBase + slS3RtcioPad0Off + uintptr(pin)*slS3RtcioPadStride
		mmio.Clear32(pad, slS3PadMuxSel)
	}
}

// s3Regi2cWriteMask is REGI2C_WRITE_MASK: read-modify-write one field of
// one register on an analog-I2C slave. The S3's analog i2c master is only
// reachable through the ROM entry points, so this goes through
// llgo_sleep_s3_regi2c_write_mask.
func s3Regi2cWriteMask(block, hostID uint32, regAddr uint8, msb, lsb, data uint8) {
	sleepS3Regi2cWriteMask(uint8(block), uint8(hostID), regAddr, msb, lsb, data)
}

// s3SleepInitDeep writes the deep-sleep power configuration IDF's
// rtc_sleep_init programs for the S3 default deep-sleep flag set
// (RTC_SLEEP_PD_DIG | PD_VDDSDIO | PD_INT_8M | PD_XTAL | PD_MODEM |
// PD_CPU | NO_ULTRA_LOW).
func s3SleepInitDeep() {
	// Modem (WiFi) domain powered down.
	mmio.Clear32(slS3RtcCntlBase+slS3DigIsoOff, slS3WifiForceNoIso)
	mmio.Clear32(slS3RtcCntlBase+slS3DigPwcOff, slS3WifiForcePu)
	mmio.Set32(slS3RtcCntlBase+slS3DigPwcOff, slS3WifiPdEn)

	// CPU top powered down.
	mmio.Clear32(slS3RtcCntlBase+slS3DigIsoOff, slS3CpuTopForceNoIso|slS3CpuTopForceIso)
	mmio.Clear32(slS3RtcCntlBase+slS3DigPwcOff, slS3CpuTopForcePu)
	mmio.Set32(slS3RtcCntlBase+slS3DigPwcOff, slS3CpuTopPdEn)

	// DIG peripheral domain stays on; the RTC peripheral domain stays on.
	mmio.Clear32(slS3RtcCntlBase+slS3DigPwcOff, slS3DgPeriPdEn)
	mmio.Clear32(slS3RtcCntlBase+slS3PwcOff, slS3PwcPdEn)

	// LDO dbias trims through the REGI2C bridge: rtc 1.10 V, dig 0
	// (not used in deep sleep).
	s3Regi2cWriteMask(slS3I2cDigReg, slS3DigRegHostID, slS3DigRegRtcDregSleep, 4, 0, slS3RtcDbiasDeepSleep)
	s3Regi2cWriteMask(slS3I2cDigReg, slS3DigRegHostID, slS3DigRegDigDregSleep, 4, 0, slS3DigDbiasDeepSleep)

	// Sleep-view bias fields: dbg_atten 14, bias_sleep and pd_cur on; the
	// monitor-side fields keep their defaults (atten 0, bias_sleep and
	// pd_cur on).
	v := mmio.Read32(slS3RtcCntlBase + slS3BiasConfOff)
	v &^= slS3DbgAttenDeepMsk | slS3BiasSleepDeep | slS3PdCurDeep |
		slS3DbgAttenMonitorMsk | slS3BiasSleepMonitor | slS3PdCurMonitor
	v |= slS3DbgAttenDeepDefault<<slS3DbgAttenDeepSh | slS3BiasSleepDeep | slS3PdCurDeep |
		slS3BiasSleepMonitor | slS3PdCurMonitor
	mmio.Write32(slS3RtcCntlBase+slS3BiasConfOff, v)

	// deep_slp: the digital wrapper is powered down and the analog
	// regulators release their I2C pulls.
	mmio.Set32(slS3RtcCntlBase+slS3DigPwcOff, slS3DgWrapPdEn)
	mmio.Clear32(slS3RtcCntlBase+slS3AnaConfOff,
		slS3AnaCkgenI2cPu|slS3AnaPllI2cPu|slS3AnaRfrxPbusPu|slS3AnaTxrfI2cPu)
	mmio.Clear32(slS3RtcCntlBase+slS3Options0Off, slS3Options0BbI2cForcePu)

	// Keep the LSLP and fast memories on.
	mmio.Set32(slS3RtcCntlBase+slS3DigPwcOff, slS3LslpMemForcePu)
	mmio.Set32(slS3RtcCntlBase+slS3PwcOff, slS3FastmemForceLpu|slS3SlowmemForceLpu)

	// The RTC regulator stays on in sleep.
	mmio.Set32(slS3RtcCntlBase+slS3RegOff, slS3RegulatorForcePu)

	// RC 8M is powered down; the state machine controls it.
	mmio.Clear32(slS3RtcCntlBase+slS3ClkConfOff, slS3ClkConfCk8mForcePu)

	// The RTC watchdog pauses in sleep: unlock the write protection, set
	// pause_in_slp, lock again.
	mmio.Write32(slS3RtcCntlBase+slS3WdtWprotectOff, slS3WdtWriteKey)
	mmio.Set32(slS3RtcCntlBase+slS3WdtConfig0Off, slS3WdtPauseInSlp)
	mmio.Write32(slS3RtcCntlBase+slS3WdtWprotectOff, 0)

	// VDDSDIO is controlled by the state machine and powers down.
	mmio.Clear32(slS3RtcCntlBase+slS3SdioConfOff, slS3SdioForce)
	mmio.Set32(slS3RtcCntlBase+slS3SdioConfOff, slS3SdioPdEn)

	// Deep and light sleep reject are enabled for later requests.
	mmio.Set32(slS3RtcCntlBase+slS3SlpRejectConfOff, slS3DeepSlpRejectEn|slS3LightSlpRejectEn)

	// Touch/ULP wait cycle in sleep.
	s3SetField(slS3RtcCntlBase+slS3Timer2Off, slS3UlpcpTouchStartWaitSh, slS3UlpcpTouchStartWaitMsk>>slS3UlpcpTouchStartWaitSh, 0xFF)

	// The crystal is powered down and its clock is not forced.
	mmio.Clear32(slS3RtcCntlBase+slS3Options0Off, slS3Options0XtlForcePu)
	mmio.Clear32(slS3RtcCntlBase+slS3ClkConfOff, slS3ClkConfXtalNoGating)
}

// s3SleepInitLight writes the light-sleep power configuration IDF's
// rtc_sleep_init programs for the S3 default light-sleep flag set
// (RTC_SLEEP_PD_XTAL | PD_INT_8M, with RTC_PERIPH kept on by the
// ESP_SLEEP_RTC_BUS_ISO_WORKAROUND default):
//
//	xtal_fpu = 0 -> XTL_FORCE_PU and XTAL_GLOBAL_FORCE_NOGATING clear;
//	int_8m_pd_en = 1 -> CK8M_FORCE_PU clear;
//	dbg_atten_slp = 5 (LIGHTSLEEP_DEFAULT), dig_dbias_slp = 5 (DBIAS_SLP),
//	rtc_dbias_slp = 23 (1V10); bias_sleep / pd_cur keep their defaults (1)
//	in the sleep and monitor views.
func s3SleepInitLight() {
	// modem_pd_en = cpu_pd_en = dig_peri_pd_en = 0: no HP domain is powered
	// down, the digital wrapper stays on for a light sleep.
	mmio.Clear32(slS3RtcCntlBase+slS3DigPwcOff,
		slS3WifiPdEn|slS3CpuTopPdEn|slS3DgPeriPdEn|slS3DgWrapPdEn)

	// rtc_peri_pd_en stays 0: IDF enables ESP_SLEEP_RTC_BUS_ISO_WORKAROUND
	// on the S3, which drops RTC_SLEEP_PD_RTC_PERIPH from every light
	// sleep; powering the domain down leaves the RTC state machine unable
	// to wake the HP domain.
	mmio.Clear32(slS3RtcCntlBase+slS3PwcOff, slS3PwcPdEn)

	// Sleep-view LDO trims: rtc 1.10 V, dig 0.6 V.
	s3Regi2cWriteMask(slS3I2cDigReg, slS3DigRegHostID, slS3DigRegRtcDregSleep, 4, 0, slS3DbiasLight1V10)
	s3Regi2cWriteMask(slS3I2cDigReg, slS3DigRegHostID, slS3DigRegDigDregSleep, 4, 0, slS3DigDbiasLightSlp)

	// Sleep view: dbg_atten 5, bias_sleep and pd_cur default (1); monitor
	// view: atten 0 and the defaults (1).
	v := mmio.Read32(slS3RtcCntlBase + slS3BiasConfOff)
	v &^= slS3DbgAttenDeepMsk | slS3BiasSleepDeep | slS3PdCurDeep |
		slS3DbgAttenMonitorMsk | slS3BiasSleepMonitor | slS3PdCurMonitor
	v |= slS3DbgAttenLightDefault<<slS3DbgAttenDeepSh | slS3BiasSleepDeep | slS3PdCurDeep |
		slS3BiasSleepMonitor | slS3PdCurMonitor
	mmio.Write32(slS3RtcCntlBase+slS3BiasConfOff, v)

	// !deep_slp: DG_VDD_DRV_B_SLP_EN + its 254 default; wrapper stays on.
	s3SetField(slS3RtcCntlBase+slS3RegulatorDrvCtrlOff, slS3DgVddDrvBSlpSh,
		slS3DgVddDrvBSlpMsk>>slS3DgVddDrvBSlpSh, slS3DgVddDrvBSlpDefault)

	// Keep the LSLP and fast memories on.
	mmio.Set32(slS3RtcCntlBase+slS3DigPwcOff, slS3LslpMemForcePu)
	mmio.Set32(slS3RtcCntlBase+slS3PwcOff, slS3FastmemForceLpu|slS3SlowmemForceLpu)

	// The RTC regulator stays on.
	mmio.Set32(slS3RtcCntlBase+slS3RegOff, slS3RegulatorForcePu)

	// int_8m_pd_en = 1: the state machine powers RC 8M down in sleep.
	mmio.Clear32(slS3RtcCntlBase+slS3ClkConfOff, slS3ClkConfCk8mForcePu)

	// The RTC watchdog pauses in sleep.
	mmio.Write32(slS3RtcCntlBase+slS3WdtWprotectOff, slS3WdtWriteKey)
	mmio.Set32(slS3RtcCntlBase+slS3WdtConfig0Off, slS3WdtPauseInSlp)
	mmio.Write32(slS3RtcCntlBase+slS3WdtWprotectOff, 0)

	// VDDSDIO is controlled by the state machine and stays on.
	mmio.Clear32(slS3RtcCntlBase+slS3SdioConfOff, slS3SdioForce|slS3SdioPdEn)

	// Deep and light sleep reject are enabled for later requests.
	mmio.Set32(slS3RtcCntlBase+slS3SlpRejectConfOff, slS3DeepSlpRejectEn|slS3LightSlpRejectEn)

	// Touch/ULP wait cycle in sleep.
	s3SetField(slS3RtcCntlBase+slS3Timer2Off, slS3UlpcpTouchStartWaitSh,
		slS3UlpcpTouchStartWaitMsk>>slS3UlpcpTouchStartWaitSh, slS3UlpcpTouchStartWaitInSleep)

	// The crystal is powered down by the state machine and its clock gated,
	// unless the BLE controller's main-XTAL sleep clock is in use: then the
	// crystal must keep running through the light sleep.
	if s3LightKeepXtal(bleArmed) {
		mmio.Set32(slS3RtcCntlBase+slS3Options0Off, slS3Options0XtlForcePu)
		mmio.Set32(slS3RtcCntlBase+slS3ClkConfOff, slS3ClkConfXtalNoGating)
	} else {
		mmio.Clear32(slS3RtcCntlBase+slS3Options0Off, slS3Options0XtlForcePu)
		mmio.Clear32(slS3RtcCntlBase+slS3ClkConfOff, slS3ClkConfXtalNoGating)
	}
}

// s3SleepLowInitDeep programs the state-machine waits for a deep sleep:
// the fixed cycle defaults rtc_sleep_low_init uses when dslp is true.
func s3SleepLowInitDeep() {
	s3SetField(slS3RtcCntlBase+slS3Timer1Off, slS3PllBufWaitSh, slS3PllBufWaitMsk>>slS3PllBufWaitSh, slS3PllBufWaitDefault)
	s3SetField(slS3RtcCntlBase+slS3Timer1Off, slS3XtlBufWaitSh, slS3XtlBufWaitMsk>>slS3XtlBufWaitSh, slS3XtlBufWaitDefault)
	s3SetField(slS3RtcCntlBase+slS3Timer1Off, slS3Ck8mWaitSh, slS3Ck8mWaitMsk>>slS3Ck8mWaitSh, slS3Ck8mWaitDefault)
}

// s3SleepLowInitLight programs the state-machine waits for a light sleep:
// rtc_sleep_low_init(slowclk_period, dslp = false) uses the 1-cycle PLL
// wait, 4-cycle 8M wait and the 250 us crystal wait converted to slow
// clock cycles.
func s3SleepLowInitLight(hz uint32) {
	if hz == 0 {
		hz = slS3SlowHzNominal
	}
	xtl := uint32(slS3XtlBufWaitSlpUs * uint64(hz) / 1_000_000)
	if xtl > 0x3FF {
		xtl = 0x3FF
	}
	s3SetField(slS3RtcCntlBase+slS3Timer1Off, slS3PllBufWaitSh, slS3PllBufWaitMsk>>slS3PllBufWaitSh, slS3PllBufWaitSlpCycles)
	s3SetField(slS3RtcCntlBase+slS3Timer1Off, slS3XtlBufWaitSh, slS3XtlBufWaitMsk>>slS3XtlBufWaitSh, xtl)
	s3SetField(slS3RtcCntlBase+slS3Timer1Off, slS3Ck8mWaitSh, slS3Ck8mWaitMsk>>slS3Ck8mWaitSh, slS3Ck8mWaitSlpCycles)
}

// s3SetField replaces one bit field of a register.
func s3SetField(addr uintptr, shift uint, mask, v uint32) {
	cur := mmio.Read32(addr)
	mmio.Write32(addr, (cur&^(mask<<shift))|((v&mask)<<shift))
}

// s3SleepStart writes the wakeup-enable word and the reject mask, clears
// the stale status and reject cause, then asserts STATE0.SLEEP_EN and
// polls for the RTC domain's answer (rtc_sleep_start). It returns 0 when
// SLP_WAKEUP fires and errSleepRejected when SLP_REJECT fires.
func s3SleepStart(wakeupOpt, rejectOpt uint32) int32 {
	// The wakeup-enable and reject words are the RTC_*_TRIG_EN bit masks,
	// not the package's Cause values.
	v := mmio.Read32(slS3RtcCntlBase + slS3WakeupStateOff)
	v = v&^slS3WakeupEnaMsk | (wakeupOpt<<slS3WakeupEnaSh)&slS3WakeupEnaMsk
	mmio.Write32(slS3RtcCntlBase+slS3WakeupStateOff, v)

	v = mmio.Read32(slS3RtcCntlBase + slS3SlpRejectConfOff)
	v = v&^slS3SleepRejectEnaMsk | (rejectOpt<<slS3SleepRejectEnaSh)&slS3SleepRejectEnaMsk
	mmio.Write32(slS3RtcCntlBase+slS3SlpRejectConfOff, v)

	mmio.Write32(slS3RtcCntlBase+slS3IntClrOff, slS3IntSlpReject|slS3IntSlpWakeup)
	mmio.Set32(slS3RtcCntlBase+slS3State0Off, slS3State0RejectCauseClr)
	mmio.Set32(slS3RtcCntlBase+slS3State0Off, slS3State0SleepEn)
	for {
		raw := mmio.Read32(slS3RtcCntlBase + slS3IntRawOff)
		if raw&slS3IntSlpReject != 0 {
			mmio.Write32(slS3RtcCntlBase+slS3IntClrOff, slS3IntSlpReject|slS3IntSlpWakeup)
			return errSleepRejected
		}
		if raw&slS3IntSlpWakeup != 0 {
			mmio.Write32(slS3RtcCntlBase+slS3IntClrOff, slS3IntSlpReject|slS3IntSlpWakeup)
			return 0
		}
	}
}

// hwEnter runs the full sleep sequence: validate the armed sources for the
// requested mode, configure them, write the power and state-machine
// configuration, then request the transition and wait for the RTC domain
// to answer.
//
// Return codes: 0 = a light sleep completed and the CPU resumed;
// errSleepRejected = the RTC domain refused the request (or a deep-sleep
// request unexpectedly returned); errUnsupported = the request used a
// source or mode this S3 backend cannot drive (touch, LP core, USB, or
// UART/WiFi/BT in deep sleep); errInvalidPin = a pad outside GPIO 0..21.
func hwEnter(req sleepReq) int32 {
	if req.gpioMask&^uint32(slS3GpioWakeableMask) != 0 {
		return errInvalidPin
	}
	if req.deep {
		if req.wakeMask&^s3DeepCauseMask != 0 {
			return errUnsupported
		}
	} else if req.wakeMask&^s3LightCauseMask != 0 {
		return errUnsupported
	}

	if req.wakeMask&uint32(CauseTimer) != 0 && req.timerTicks > 0 {
		armTimer(req.timerTicks)
	} else {
		disarmTimer()
	}
	if req.wakeMask&uint32(CauseGPIO) != 0 {
		armGPIOWakeup(req.gpioMask, req.gpioLevel)
	}
	for num := 0; num < slS3UartNum; num++ {
		if req.uartMask&(1<<uint(num)) != 0 {
			armUART(num, req.uartThresh[num])
		}
	}

	wakeupOpt := s3WakeupOpt(req.wakeMask)

	if req.deep {
		s3SleepInitDeep()
		s3SleepLowInitDeep()

		// Deep sleep is forced through with an empty reject mask, and a
		// real deep sleep resets the core before the poll sees an answer,
		// so any answer from the RTC domain is a refusal.
		s3SleepStart(wakeupOpt, 0)
		return errSleepRejected
	}

	// The crystal and RC 8M are powered down during the sleep, so the CPU
	// runs from the crystal (40 MHz) and the BBPLL is off; restore both
	// after the state machine returns, even when the sleep was rejected.
	// The clock switch comes first: IDF's rtc_clk_cpu_freq_set_xtal_for_sleep
	// runs before rtc_sleep_init.
	sleepS3ClkDown()
	s3SleepInitLight()
	s3SleepLowInitLight(hwSlowClockHz())
	// Light sleep rejects an already asserted wakeup source instead of
	// losing it (IDF passes wakeup_triggers & RTC_SLEEP_REJECT_MASK).
	code := s3SleepStart(wakeupOpt, wakeupOpt&slS3RejectOptMsk)
	sleepS3ClkUp()
	if code != 0 {
		return code
	}
	if req.wakeMask&uint32(CauseGPIO) != 0 && !req.keepWake {
		disarmGPIOWakeup(req.gpioMask)
	}
	return 0
}
