//go:build esp32s31

// The register sequences of the ESP32-S31 sleep backend, written against the
// regAccess window (sleep_clock.go) so host tests can drive them with a word
// map. sleep_baremetal.go binds them to the volatile mmio accessors and adds
// the calibration spin, the retention slice and the linker entry points.
//
// Every register address and field value comes from sleep_regs_esp32s31.go,
// whose header cites the IDF v6.1.1 header each constant was transcribed
// from. The sequences mirror IDF's sleep_modes.c / pmu_sleep.c order.
package sleep

import "time"

// slSetBits / slClearBits are the read-modify-write pairs the mmio layer
// exposes as Set32/Clear32, expressed over the register window.
func slSetBits(reg regAccess, addr uintptr, mask uint32) {
	reg.write(addr, reg.read(addr)|mask)
}

func slClearBits(reg regAccess, addr uintptr, mask uint32) {
	reg.write(addr, reg.read(addr)&^mask)
}

// slRtcNow snapshots and reads the 48-bit LP timer counter (TAR0's time
// base, MAIN_TIMER_BUF0): write the update bit, then read the latched
// low/high halves (rtc_timer_ll_get_cycle_count, rtc_timer_ll.h).
func slRtcNow(reg regAccess) uint64 {
	reg.write(slRtcTimerBase+slRtcTimerUpdateOff, slRtcTimerUpdateMain)
	lo := reg.read(slRtcTimerBase + slRtcTimerBuf0LowOff)
	hi := reg.read(slRtcTimerBase+slRtcTimerBuf0HighOff) & slRtcTimerBufHighMsk
	return uint64(hi)<<32 | uint64(lo)
}

// slSlowClockIsXtal32k reports whether the RTC slow clock source is the
// external 32 kHz crystal instead of RC_SLOW (LP_AONCLKRST_ROOT_CLK_CONF.
// slow_clk_sel [25:23]: 0 = RC_SLOW, 1 = XTAL32K; clk_tree_ll.h).
func slSlowClockIsXtal32k(reg regAccess) bool {
	v := (reg.read(slLpAonClkBase+slLpAonRootClkOff) & slLpAonSlowClkSelMsk) >> slLpAonSlowClkSelSh
	return v == 1
}

// slFastClockHz reports the RTC_FAST source rate: the bootloader leaves
// fast_clk_sel at its reset default (XTAL 40 MHz); the IDF app switches it
// to RC_FAST (17.5 MHz), but the baremetal boot does not run that code.
func slFastClockHz(reg regAccess) uint32 {
	v := (reg.read(slLpAonClkBase+slLpAonRootClkOff) & slLpAonFastClkSelMsk) >> slLpAonFastClkSelSh
	if v == 0 {
		return slFastHzRC
	}
	return slFastHzXtal
}

// slResetCause reads the HP core reset cause from the LP AON clock/reset
// block (hpcore0_reset_cause [6:1]).
func slResetCause(reg regAccess) uint32 {
	v := reg.read(slLpAonClkBase + slLpAonResetCauseOff)
	return (v & slLpAonResetCauseMsk) >> slLpAonResetCauseSh
}

// slWakeupStatus reads the PMU wakeup cause word (opaque bitmask whose bit
// positions are the wakeup-enable mask bits). The PMU clears its wakeup
// cause word when an LP core program requests sleep, so an LP core wake
// falls back to the copy the program saved in LP_SYS LP_STORE9
// (lp_sys_ll_load_wakeup_cause, SOC_LP_CORE_HW_AUTO_CLRWAKEUPCAUSE).
func slWakeupStatus(reg regAccess) uint32 {
	status := reg.read(slPmuBase + slPmuSlpWakeupStatusOff)
	if status != 0 {
		return status
	}
	return reg.read(slLpSysBase + slLpSysStore9Off)
}

// slReleaseDomainForces clears the six force bits of every PMU power-domain
// control register. Their reset default (force_pu | force_no_reset |
// force_no_iso) pins each domain on and bypasses the PMU state machine;
// IDF clears them once in pmu_init (pmu_power_domain_force_default) and the
// baremetal boot has no pmu_init, so without this a deep-sleep request
// cannot power the domains down or reset them on wake.
func slReleaseDomainForces(reg regAccess) {
	for _, off := range [...]uintptr{
		slPmuPdTopCntlOff,
		slPmuPdHpAliveCntlOff,
		slPmuPdModemPwrCntlOff,
		slPmuPdHpCPUCntlOff,
		slPmuPdHpCnntCntlOff,
		slPmuPdModemTopCntlOff,
		slPmuPdLpPeriCntlOff,
	} {
		slClearBits(reg, slPmuBase+off, slPmuPdForceMask)
	}
	// The memory control register has its own force bits (force_hp_mem_pu
	// [31:28], force_hp_mem_no_iso [27:24]) with the same role; IDF's
	// pmu_power_domain_force_default clears both ("disable memory force
	// pu" / "isolate all memory banks while sleeping").
	reg.write(slPmuBase+slPmuPowerMemCntlOff, 0)
}

// slSelectFastClockRC switches the RTC_FAST mux to RC_FAST (17.5 MHz). The
// boot path leaves the mux on the XTAL; the PMU counts its wake-up waits on
// RTC_FAST, and a deep sleep powers the crystal down, so with the mux still
// on the XTAL the PMU would lose its wake-up clock. IDF's app startup makes
// the same switch (rtc_clk_fast_src_set(SOC_RTC_FAST_CLK_SRC_RC_FAST)).
func slSelectFastClockRC(reg regAccess) {
	v := reg.read(slLpAonClkBase + slLpAonRootClkOff)
	if v&slLpAonFastClkSelMsk != 0 {
		reg.write(slLpAonClkBase+slLpAonRootClkOff, v&^slLpAonFastClkSelMsk)
	}
}

// slAssertActiveState writes the HP_ACTIVE state bank the way IDF's pmu_init
// programs it for the active state. The boot path here skips pmu_init, and a
// light-sleep wake restores HP_ACTIVE from this bank:
//   - HP_CK_POWER turns the PLL power rails back on (their reset default is
//     all off); the boot path's MPLL rails stay set.
//   - SYSCLK selects the XTAL (the clock tree is parked on the XTAL across
//     the sleep and restored by restoreCpuClock).
//   - ICG_FUNC/APB are fully enabled, the active ICG modem code keeps the
//     modem domains clocked, and the crystal/bias/current are on.
func slAssertActiveState(reg regAccess) {
	reg.write(slPmuBase+slHpActiveDigPowerOff, 0)
	reg.write(slPmuBase+slHpActiveIcgFuncOff, slHpActiveIcgAllOn)
	reg.write(slPmuBase+slHpActiveIcgApbOff, slHpActiveIcgAllOn)
	reg.write(slPmuBase+slHpActiveIcgFunc1Off, slHpActiveIcgAllOn)
	reg.write(slPmuBase+slHpActiveIcgApb1Off, slHpActiveIcgAllOn)
	reg.write(slPmuBase+slHpActiveIcgModemOff, slIcgModemCodeActive)
	reg.write(slPmuBase+slHpActiveSysCntlOff, slHpSysCntlCChannel)
	// Keep the PLL rails the boot path already enabled (the MSPI clock
	// runs off the MPLL); only make sure the CPLL/BBPLL rails are on.
	slSetBits(reg, slPmuBase+slHpActiveClkPowerOff, slHpActiveClkPower)
	reg.write(slPmuBase+slHpActiveBiasOff, slHpBiasXpd)
	reg.write(slPmuBase+slHpActiveSysclkOff, slHpSysclkIcgEn)
	reg.write(slPmuBase+slHpActiveXtalOff, slHpActiveXtalXpd)
}

// usToSlow / usToFast convert microseconds to PMU clock cycles (the
// rtc_time_us_to_slowclk / _fastclk conversions in pmu_sleep.c).
func usToSlow(hz, us uint32) uint32 {
	return uint32(uint64(us) * uint64(hz) / 1_000_000)
}

func usToFast(hz, us uint32) uint32 {
	return uint32(uint64(us) * uint64(hz) / 1_000_000)
}

func clampField(v, max uint32) uint32 {
	if v > max {
		return max
	}
	return v
}

func pick(cond bool, a, b uint32) uint32 {
	if cond {
		return a
	}
	return b
}

// slProgramSleepState writes the HP_SLEEP / LP_SLEEP state config banks for
// one sleep: power domains, ICG clocks, analog regulators and the memory
// keep-on mask. deep selects the deep-sleep (everything off) shape; the
// light-sleep shape keeps the crystal, memory and LP domain powered.
// lpCore keeps the LP peripheral domain and its RC_FAST/FOSC clock up so
// an LP core program keeps running during a deep sleep (IDF clears
// PD_LP_PERIPH and PD_RC_FAST in sleep_flags when the LP core wakeup is
// armed).
func slProgramSleepState(reg regAccess, deep, lpCore bool) {
	useXtal32k := slSlowClockIsXtal32k(reg)

	reg.write(slPmuBase+slPmuHpSleepDigPowerOff, pick(deep, slHpSleepDigPowerDeep, slHpSleepDigPowerLight))
	// Gate every HP functional/APB clock in HP_SLEEP (IDF's sleep clock
	// default), and select the HP_SLEEP ICG modem code.
	reg.write(slPmuBase+slPmuHpSleepIcgFuncOff, 0)
	reg.write(slPmuBase+slPmuHpSleepIcgApbOff, 0)
	reg.write(slPmuBase+slPmuHpSleepIcgFunc1Off, 0)
	reg.write(slPmuBase+slPmuHpSleepIcgApb1Off, 0)
	reg.write(slPmuBase+slPmuHpSleepIcgModemOff, 0)
	sysCntl := pick(deep, slHpSleepSysCntlDeep, slHpSleepSysCntlLight)
	if deep && lpCore {
		// PMU_SLEEP_DIGITAL_DSLP_CONFIG_DEFAULT ties lp_pad_hold_all to
		// PD_LP_PERIPH: a powered LP peripheral domain means the LP pads
		// are not held.
		sysCntl &^= slSysCntlLpHoldAll
	}
	reg.write(slPmuBase+slPmuHpSleepSysCntlOff, sysCntl)
	reg.write(slPmuBase+slPmuHpSleepClkPowerOff, pick(deep, slHpSleepClkPower, slHpSleepClkPowerPLL))
	reg.write(slPmuBase+slPmuHpSleepSysclkOff, slHpSleepSysClk)
	reg.write(slPmuBase+slPmuHpSleepBiasOff, pick(deep, slHpSleepBiasDeep, slHpSleepBiasLight))
	reg.write(slPmuBase+slPmuHpSleepReg0Off, pick(deep, slHpSleepReg0Deep, slHpSleepReg0Light))
	reg.write(slPmuBase+slPmuHpSleepReg1Off, 0)
	reg.write(slPmuBase+slPmuHpSleepXtalOff, pick(deep, slHpSleepXtalDeep, slHpSleepXtalLight))

	// LP clocks: LP_ACTIVE during HP_SLEEP keeps FOSC on in the power
	// default (xpd_fosc=1); LP_SLEEP powers down whatever the sleep flags
	// asked for. RC_SLOW (the default RTC slow clock) is always on. Light
	// sleep keeps every LP clock powered.
	lpActClk := slLpClkAllOn
	lpSlpClk := slLpClkAllOn
	lpDig := uint32(0)
	lpXtal := uint32(1 << 31)
	if deep {
		lpActClk = slLpClkFosc
		lpSlpClk = 0
		lpDig = slLpSleepDigPowerDeep
		lpXtal = slLpSleepXtalDeep
		if lpCore {
			// The LP core runs through the deep sleep: the LP peripheral
			// domain (LP_SLEEP peri_pd_en) and the RC_FAST/FOSC clock
			// (LP_SLEEP xpd_fosc) stay powered.
			lpSlpClk = slLpClkFosc
			lpDig = 0
		}
		if useXtal32k {
			lpActClk |= slLpClkXtal32k
			lpSlpClk |= slLpClkXtal32k
		}
	}
	reg.write(slPmuBase+slPmuHpSleepLpDigPowerOff, 0)
	reg.write(slPmuBase+slPmuHpSleepLpClkPowerOff, lpActClk)
	reg.write(slPmuBase+slPmuLpSleepDigPowerOff, lpDig)
	reg.write(slPmuBase+slPmuLpSleepClkPowerOff, lpSlpClk)
	reg.write(slPmuBase+slPmuLpSleepXtalOff, lpXtal)
	reg.write(slPmuBase+slPmuLpSleepBiasOff, pick(deep, slLpSleepBiasDeep, slLpSleepBiasLight))
	reg.write(slPmuBase+slPmuLpSleepReg0Off, pick(deep, slLpSleepReg0Deep, slLpSleepReg0Light))
	reg.write(slPmuBase+slPmuLpSleepReg1Off, 0)

	// HP memory power: keep all banks on in light sleep
	// (pmu_ll_hp_set_memory_power_on_mask(0xf)), power them down in deep
	// sleep (mask 0, which also clears force_hp_mem_pu bit 3).
	v := reg.read(slPmuBase + slPmuPowerMemMaskOff)
	v &^= slMemMaskKeepOn
	if !deep {
		v |= slMemMaskKeepOn
	}
	reg.write(slPmuBase+slPmuPowerMemMaskOff, v)
	v = reg.read(slPmuBase + slPmuPowerMemCntlOff)
	if deep {
		v &^= 1 << 31
	} else {
		v |= 1 << 31
	}
	reg.write(slPmuBase+slPmuPowerMemCntlOff, v)
}

// slProgramSleepParams writes the PMU state-machine wait timers. The values
// mirror pmu_sleep_param_config_default: the fixed microsecond constants
// of pmu_sleep_machine_constant_t converted with the slow/fast clock
// rates, clamped to each field's width.
func slProgramSleepParams(reg regAccess, deep bool, hz, fastHz uint32) {
	slow := func(us uint32) uint32 { return usToSlow(hz, us) }
	fast := func(us uint32) uint32 { return usToFast(fastHz, us) }

	// SLP_WAKEUP_CNTL3: minimum sleep protection on both domains plus the
	// HP+LP sleep protect mode (pmu_init programs this).
	minSlp := clampField(slow(slMinSlpTimeUs), 0xFF)
	if minSlp < slMinSlpCycleFloor {
		minSlp = slMinSlpCycleFloor
	}
	reg.write(slPmuBase+slPmuSlpWakeupCntl3Off,
		slSleepProtectHpLp|(minSlp<<8)|minSlp)

	// SLP_WAKEUP_CNTL7: HP analog wait target [31:16].
	ana := clampField(fast(slAnalogWaitTimeUs), 0xFFFF)
	v := reg.read(slPmuBase + slPmuSlpWakeupCntl7Off)
	v = v&^(0xFFFF<<16) | ana<<16
	reg.write(slPmuBase+slPmuSlpWakeupCntl7Off, v)

	// POWER_WAIT_TIMER0 (HP): powerup [22:14], supply wait [31:23].
	sup := clampField(fast(slPowerSupplyUs), 0x1FF)
	up := clampField(fast(slPowerUpUs), 0x1FF)
	v = reg.read(slPmuBase + slPmuPowerWaitTimer0Off)
	v = v&^(0x1FF<<14|0x1FF<<23) | up<<14 | sup<<23
	reg.write(slPmuBase+slPmuPowerWaitTimer0Off, v)

	// POWER_WAIT_TIMER1 (LP): powerup [22:16] (7 bits), wait [31:23].
	lup := clampField(fast(slPowerUpUs), 0x7F)
	lsup := clampField(fast(slPowerSupplyUs), 0x1FF)
	v = reg.read(slPmuBase + slPmuPowerWaitTimer1Off)
	v = v&^(0x7F<<16|0x1FF<<23) | lup<<16 | lsup<<23
	reg.write(slPmuBase+slPmuPowerWaitTimer1Off, v)

	// POWER_WAIT_TIMER2: LP/HP isolate and reset waits (one byte each).
	iso := clampField(fast(slIsolateResetUs), 0xFF)
	rst := clampField(fast(slIsolateResetUs), 0xFF)
	reg.write(slPmuBase+slPmuPowerWaitTimer2Off,
		iso|rst<<8|iso<<16|rst<<24)

	// SLP_WAKEUP_CNTL5: LP analog wait target [31:24] (500 us in deep
	// sleep, the analog wait time in light sleep); modem wait target is
	// left at its default.
	lpAnaUs := uint32(slAnalogWaitTimeUs)
	if deep {
		lpAnaUs = slLpAnalogDslpUs
	}
	lpAna := clampField(slow(lpAnaUs), 0xFF)
	v = reg.read(slPmuBase + slPmuSlpWakeupCntl5Off)
	v = v&^(0xFFFFF|0xFF<<24) | (uint32(slModemWakeupCycles) & 0xFFFFF) | (lpAna << 24)
	reg.write(slPmuBase+slPmuSlpWakeupCntl5Off, v)

	// POWER_CK_WAIT_CNTL: XTAL stable wait [15:0] and PLL stable wait
	// [31:16]. With the crystal powered down (deep) the wait is counted in
	// RTC_FAST cycles; with the crystal on (light) in RTC_SLOW cycles.
	var xtalWait uint32
	if deep {
		xtalWait = clampField(fast(slXtalStableUs), 0xFFFF)
	} else {
		xtalWait = clampField(slow(slXtalStableUs), 0x1000)
	}
	pllWait := clampField(fast(slPllStableUs), 0xFFFF)
	reg.write(slPmuBase+slPmuPowerClkWaitOff, xtalWait|pllWait<<16)
}

// slArmTimer programs RTC_TIMER comparator 0 for now+ticks and clears the
// alarm status left over from an earlier sleep (rtc_timer_ll_set_wakeup_time).
func slArmTimer(reg regAccess, ticks uint64) {
	deadline := (slRtcNow(reg) + ticks) & 0xFFFFFFFFFFFF
	reg.write(slRtcTimerBase+slRtcTimerIntClrOff, slRtcTimerWakeupClr)
	// Disable before rewriting the target so a half-written deadline
	// cannot fire.
	reg.write(slRtcTimerBase+slRtcTimerTar0HighOff, 0)
	reg.write(slRtcTimerBase+slRtcTimerTar0LowOff, uint32(deadline))
	reg.write(slRtcTimerBase+slRtcTimerTar0HighOff,
		uint32(deadline>>32)&slRtcTimerBufHighMsk|slRtcTimerTarEn)
}

// slDisarmTimer stops comparator 0 and clears its alarm status.
func slDisarmTimer(reg regAccess) {
	reg.write(slRtcTimerBase+slRtcTimerTar0HighOff, 0)
	reg.write(slRtcTimerBase+slRtcTimerIntClrOff, slRtcTimerWakeupClr)
}

// slArmEXT1 configures the selected LP GPIO pads as inputs with the pull
// resistor against the wake level and programs the PMU EXT1 masks.
func slArmEXT1(reg regAccess, mask, level uint32, deep bool) {
	// LP IO clock gates (rtcio_ll_enable_io_clock): the LP IOMUX and the LP
	// GPIO controller must be clocked while their registers are written.
	slSetBits(reg, slLpPeriClk+slLpPeriIomuxCtrlOff, slLpPeriIomuxClkEn)
	slSetBits(reg, slLpGpioBase+slLpGpioClkGateOff, slLpGpioClkEn)

	for pin := uint(0); pin <= uint(MaxGPIOPin); pin++ {
		bit := uint32(1) << pin
		if mask&bit == 0 {
			continue
		}
		// Hand the pad to the LP IO MUX (LP_SYS.PADCTRL.pad_mux_sel).
		slSetBits(reg, slLpSysBase+slLpSysPadctrlOff, bit)
		pad := slLpIOmuxBase + uintptr(pin)*slLpIOmuxStride
		v := reg.read(pad)
		v &^= slLpIomuxSlpSel | slLpIomuxMcuIe | slLpIomuxMcuWpu | slLpIomuxMcuWpd |
			slLpIomuxFunIe | slLpIomuxFunWpu | slLpIomuxFunWpd | slLpIomuxMcuSelMsk
		// LP GPIO function, input enabled in both active and sleep-mux
		// shapes (the wake level is sampled while the HP domain is down).
		v |= slLpIomuxMcuSelLP | slLpIomuxSlpSel | slLpIomuxMcuIe | slLpIomuxFunIe
		if level&bit != 0 {
			// Wake on high: hold the pad low.
			v |= slLpIomuxMcuWpd | slLpIomuxFunWpd
		} else {
			// Wake on low: hold the pad high.
			v |= slLpIomuxMcuWpu | slLpIomuxFunWpu
		}
		reg.write(pad, v)
		// Output signal select = the LP GPIO output index, as
		// rtcio_ll_iomux_func_sel does for a pad routed to LP GPIO.
		reg.write(slLpGpioBase+slLpGpioFuncOutSel+uintptr(pin)*slLpGpioFuncOutStride,
			slLpSigGpioOutIdx)
		if deep {
			// LP_PERIPH powers down in deep sleep: hold the pad so its
			// configuration survives.
			slSetBits(reg, slLpSysBase+slLpSysPadctrlOff, 1<<(slLpSysPadHoldBase+pin))
		}
	}

	// Clear the stale EXT1 status with a write-1 pulse, then arm the masks.
	slSetBits(reg, slPmuBase+slPmuExtWakeupCntlOff, slExtWakeupStatusClr)
	slClearBits(reg, slPmuBase+slPmuExtWakeupCntlOff, slExtWakeupStatusClr)
	reg.write(slPmuBase+slPmuExtWakeupSelOff, mask)
	reg.write(slPmuBase+slPmuExtWakeupLvOff, level)
}

// slDisarmEXT1 hands the EXT1 pads back to the HP IO MUX and clears the
// EXT1 masks after a light sleep (deep sleep wakes through a reset).
func slDisarmEXT1(reg regAccess, mask uint32) {
	reg.write(slPmuBase+slPmuExtWakeupSelOff, 0)
	reg.write(slPmuBase+slPmuExtWakeupLvOff, 0)
	for pin := uint(0); pin <= uint(MaxGPIOPin); pin++ {
		bit := uint32(1) << pin
		if mask&bit == 0 {
			continue
		}
		slClearBits(reg, slLpSysBase+slLpSysPadctrlOff, bit|1<<(slLpSysPadHoldBase+pin))
		pad := slLpIOmuxBase + uintptr(pin)*slLpIOmuxStride
		v := reg.read(pad)
		v &^= slLpIomuxSlpSel | slLpIomuxMcuIe | slLpIomuxMcuWpu | slLpIomuxMcuWpd |
			slLpIomuxFunIe | slLpIomuxFunWpu | slLpIomuxFunWpd | slLpIomuxMcuSelMsk
		reg.write(pad, v)
	}
}

// slArmUART programs the UART controller's wakeup comparator: active-edge
// threshold mode (wk_mode_sel = 0, active_threshold = threshold-3), the
// pad sleep clock that keeps the wakeup detector clocked while HP sleeps
// (uart_ll_enable_pad_sleep_clock), and clears a stale wakeup interrupt.
func slArmUART(reg regAccess, num int, threshold uint32) {
	base := slUartBase + uintptr(num)*slUartStride
	v := reg.read(base + slUartSleepConf2Off)
	v &^= slUartActiveThreshMsk | slUartWkModeMsk
	v |= (uartActiveThresh(threshold) & slUartActiveThreshMsk) << slUartActiveThreshSh
	v |= slUartWkModeActive << slUartWkModeSh
	reg.write(base+slUartSleepConf2Off, v)
	reg.write(base+slUartIntClrOff, slUartIntWakeup)
	slSetBits(reg, slHpAliveSysBase+slHpPadUartCtrlOff+uintptr(num)*slHpPadUartStride,
		slHpPadUartSlpClkEn)
}

// slArmTouch programs the touch sensor sleep channel so the touch sensor
// can wake the chip while the HP domain is down: the sleep pad, the
// sleep-channel thresholds (all three sample configs), the PMU wait
// ticks (max, part of touch_ll_sleep_set_measure_wait_ticks) and a
// benchmark reset plus interrupt clear so a stale state cannot fire the
// wakeup. The active touch configuration (charge times, clock div, the
// sample analog shape) comes from pkg/esp/touch, which must have
// configured the sensor before sleeping.
func slArmTouch(reg regAccess, ch, thresh uint32) {
	// Touch block clock gate: LP_PERICLKRST.TOUCH_CTRL.clk_en b30.
	slSetBits(reg, slLpPeriClk+slLpPeriTouchCtrlOff, slTouchClkEn)

	// TOUCH_AON.SLP0: sleep threshold [15:0], channel clear (WT) b16,
	// sleep pad [20:17] (touch_ll_sleep_set_threshold / _set_channel_num /
	// _reset_benchmark).
	v := reg.read(slTouchAonBase + slTouchSlp0Off)
	v &^= slTouchSlpThMsk | slTouchSlpPadMsk
	v |= thresh&slTouchSlpThMsk | (ch<<slTouchSlpPadSh)&slTouchSlpPadMsk | slTouchSlpClr
	reg.write(slTouchAonBase+slTouchSlp0Off, v)

	// TOUCH_AON.SLP1: the sample-config 1 (b31:16) and 2 (b15:0)
	// sleep thresholds.
	reg.write(slTouchAonBase+slTouchSlp1Off, thresh<<16|thresh)

	// PMU.TOUCH_PWR_CTRL.wait_cycles = max: the PMU needs the wait to
	// bring the touch sensor's clock and power up after each wake timer
	// tick (touch_ll_sleep_set_measure_wait_ticks max 0x1FF; a small
	// value makes the touch measurement fail during sleep).
	v = reg.read(slPmuBase + slPmuTouchPwrCtrlOff)
	v &^= slTouchWaitMsk
	v |= slTouchWaitMax << slTouchWaitSh
	reg.write(slPmuBase+slPmuTouchPwrCtrlOff, v)

	// Drop stale touch interrupt flags (touch_hal_prepare_deep_sleep).
	reg.write(slTouchSensBase+slTouchIntClrOff, slTouchIntAllMsk)
}

// slSetSleepKind stores the sleep kind marker in LP_SYS STORE8 bit 0, which
// the ROM reads as RTC_SLEEP_MODE_REG (lp_sys_ll_inform_wakeup_type).
func slSetSleepKind(reg regAccess, deep bool) {
	if deep {
		slSetBits(reg, slLpSysBase+slLpSysStore8Off, 1)
	} else {
		slClearBits(reg, slLpSysBase+slLpSysStore8Off, 1)
	}
}

// slRequestSleep writes the wakeup-enable and reject masks, clears the
// reject cause and the PMU interrupt status, and latches the sleep request.
func slRequestSleep(reg regAccess, deep bool, wakeMask uint32) {
	reg.write(slPmuBase+slPmuSlpWakeupCntl2Off, wakeMask)
	var rejectMask uint32
	if !deep {
		rejectMask = wakeMask & validCauseMask
	}
	reg.write(slPmuBase+slPmuSlpWakeupCntl1Off, rejectMask)
	reg.write(slPmuBase+slPmuSlpWakeupCntl4Off, slRejectCauseClr)
	reg.write(slPmuBase+slPmuIntClrOff, slIntSw|slIntReject|slIntWakeup)

	cntl0 := slSleepReq
	if rejectMask != 0 {
		cntl0 |= slSlpRejectEn
	}
	reg.write(slPmuBase+slPmuSlpWakeupCntl0Off, cntl0)
}

func slPMURejected(reg regAccess) bool {
	return reg.read(slPmuBase+slPmuIntRawOff)&slIntReject != 0
}

func slPMUWoke(reg regAccess) bool {
	return reg.read(slPmuBase+slPmuIntRawOff)&slIntWakeup != 0
}

func slAckReject(reg regAccess) {
	reg.write(slPmuBase+slPmuIntClrOff, slIntReject)
	reg.write(slPmuBase+slPmuSlpWakeupCntl4Off, slRejectCauseClr)
}

func slAckWake(reg regAccess) {
	reg.write(slPmuBase+slPmuIntClrOff, slIntWakeup)
}

// slCalibrateSlowClock turns a measured LP tick delta over elapsed time into
// the slow clock frequency: 0 when no calibration was possible, the nominal
// value when the result is outside the range the S31's valid slow clock
// sources can produce (RC_SLOW ~136 kHz, XTAL32K ~32.768 kHz).
func slCalibrateSlowClock(delta uint64, elapsed time.Duration) uint32 {
	if elapsed <= 0 || delta == 0 {
		return slSlowHzNominal
	}
	hz := uint32(delta * uint64(time.Second) / uint64(elapsed))
	if hz < 20_000 || hz > 200_000 {
		hz = slSlowHzNominal
	}
	return hz
}
