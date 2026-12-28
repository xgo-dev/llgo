//go:build llgo && baremetal && esp32s31

// The register-level sleep backend for the ESP32-S31: no ESP-IDF, no
// FreeRTOS, no glue template. It keeps the package's public API byte for
// byte (sleep.go) and drives the PMU the way IDF's sleep_modes.c /
// pmu_sleep.c do, so a plain `llgo build -target esp32s31` program can
// sleep and wake on the clock and on the LP GPIO pads.
//
// # What the hardware needs
//
// The S31 PMU is a state machine with a config bank per state
// (HP_ACTIVE / HP_MODEM / HP_SLEEP and LP_ACTIVE / LP_SLEEP). IDF's
// pmu_init programs all of them at boot; the baremetal boot skips it, so
// this backend writes the HP_SLEEP and LP_SLEEP banks before every sleep
// request and re-asserts the HP_ACTIVE bank a light-sleep wake restores
// (power domains, PLL rails, clock gates, modem code and the crystal clock
// source), with the CPU clock tree parked on the crystal across the sleep.
// The state machine latches the HP_SLEEP config when the CPU writes
// PMU_SLP_WAKEUP_CNTL0.sleep_req and returns to HP_ACTIVE on wake.
//
// Two pieces of pmu_init are load-bearing for a deep-sleep wake and are
// done here instead:
//
//   - The power-domain control registers reset with force_pu | force_no_reset
//     | force_no_iso set, pinning every domain on and bypassing the PMU
//     state machine. IDF clears them in pmu_power_domain_force_default
//     (releaseDomainForces); without it the PMU cannot power the HP domains
//     down, and the wake becomes a CPU lockup reset instead of the clean
//     PMU_SYS_PWR_DOWN_RESET.
//   - The RTC_FAST mux resets to the XTAL, and the PMU counts its wake-up
//     waits on RTC_FAST: a deep sleep powers the crystal down, so with the
//     mux still on the XTAL the PMU loses its clock mid-wake. IDF's app
//     startup selects RC_FAST (selectFastClockRC); the boot path here does
//     not, so the backend makes the same switch before any sleep.
//
// Deep sleep powers down the HP core, the top domain, the modem, the
// memories and the crystal; the wake is a core reset, so the program boots
// from the start and WakeCause reads the wakeup cause the LP domain kept in
// PMU_SLP_WAKEUP_STATUS0. Light sleep stalls the CPU and gates the HP
// system clock while leaving every domain and the crystal on, so the
// caller resumes in place with all RAM intact.
//
// # Wakeup sources
//
//   - Timer: comparator 0 of the always-on RTC_TIMER block (0x20800000).
//     The deadline is written to TAR0 and the block raises its SOC_WAKEUP
//     status, which the PMU forwards as wakeup bit 13. The LP counter runs
//     on the RTC slow clock (RC_SLOW, ~136 kHz); the backend measures its
//     real frequency once against the runtime clock so the tick conversion
//     matches silicon.
//   - GPIO: the PMU EXT1 wakeup. The S31 wires it to the 8 LP GPIO pads
//     (GPIO0..GPIO7): the pad is routed to the LP IO MUX, configured as an
//     input with the pull resistor against the wake level, and the level
//     and pin masks go into PMU_EXT_WAKEUP_LV/SEL. EXT1 is sampled by the
//     PMU itself (SOC_PM_EXT1_WAKEUP_BY_PMU), so it works even with the
//     LP peripheral domain powered down, as long as the pad is held.
//   - UART0..UART3: the controller's active-edge threshold comparator
//     (UART_SLEEP_CONF2.wk_mode_sel = 0, active_threshold = threshold-3)
//     watches RX while the PMU keeps the UART pad sleep clock enabled
//     (HP_ALIVE_SYS.HP_PAD_UARTn_CTRL.hp_pad_uartn_slp_clk_en); the PMU
//     wakeup bit is our own CauseUARTn bit (PMU_UARTn_WAKEUP_EN). It is a
//     light-sleep source: the UART must already be configured and stay
//     powered, and the HP_SLEEP syscntl carries uart_wakeup_en.
//   - WiFi / Bluetooth / USB: the PMU wakeup bits (PMU_WIFI_SOC_WAKEUP_EN,
//     PMU_WIFI_BEACON_WAKEUP_EN, PMU_BLE_SOC_WAKEUP_EN, PMU_USB_WAKEUP_EN)
//     are armed in the wakeup mask; the respective driver must keep the
//     modem/link in its sleep state so the hardware raises the trigger.
//     All four are light-sleep only.
//
// # Light sleep and the runtime clock
//
// The runtime's monotonic clock is the HP SYSTIMER, which stops while the
// CPU is stalled, so time.Now does not advance across a light sleep. The
// LP timer counter keeps running; sleep.Ticks reads it.
//
// # Console output
//
// A deep sleep request powers the HP domain, and with it the UART, down;
// the PMU replies to the request on its own clock a few microseconds
// later. Bytes still sitting in the console TX FIFO at that point are
// lost, so a caller that wants its last line on the wire must let the
// console drain before calling DeepSleep (the demo sleeps 30 ms after its
// final print).
package sleep

import (
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

var slCalibHz uint32

// maxWakeupPin is the highest pad with a wakeup path on this chip: the
// PMU EXT1 wakeup covers the 8 LP GPIO pads GPIO0..GPIO7.
const maxWakeupPin = MaxGPIOPin

// rtcTimerNow snapshots and reads the 48-bit LP timer counter (TAR0's
// time base, MAIN_TIMER_BUF0): write the update bit, then read the latched
// low/high halves (rtc_timer_ll_get_cycle_count, rtc_timer_ll.h).
func rtcTimerNow() uint64 {
	mmio.Write32(slRtcTimerBase+slRtcTimerUpdateOff, slRtcTimerUpdateMain)
	lo := mmio.Read32(slRtcTimerBase + slRtcTimerBuf0LowOff)
	hi := mmio.Read32(slRtcTimerBase+slRtcTimerBuf0HighOff) & slRtcTimerBufHighMsk
	return uint64(hi)<<32 | uint64(lo)
}

func hwTicks() uint64 { return rtcTimerNow() }

// hwRetention exposes the LP RAM (0x2E000000..0x2E008000, 32 KiB) as a
// byte slice. It is the RTC data memory (SOC_RTC_DATA_LOW/HIGH, soc.h):
// the LP domain keeps it powered through deep sleep, so a value written
// before DeepSleep is read back after the wake reset.
func hwRetention() []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(slLpRamBase)), slLpRamSize)
}

// hwSlowClockHz calibrates the LP slow clock once and caches it. The
// runtime clock (SYSTIMER, calibrated against the ROM delay at boot)
// measures the wall time while the LP counter advances.
func hwSlowClockHz() uint32 {
	if slCalibHz != 0 {
		return slCalibHz
	}
	t0 := rtcTimerNow()
	start := time.Now()
	for time.Since(start) < 20*time.Millisecond {
	}
	elapsed := time.Since(start)
	t1 := rtcTimerNow()
	hz := uint32(0)
	if elapsed > 0 && t1 > t0 {
		hz = uint32(uint64(t1-t0) * uint64(time.Second) / uint64(elapsed))
	}
	// The only valid slow clock sources on the S31 are RC_SLOW (~136 kHz)
	// and XTAL32K (~32.768 kHz); anything else means the measurement did
	// not work and the nominal value is safer than a wrong deadline.
	if hz < 20_000 || hz > 200_000 {
		hz = slSlowHzNominal
	}
	slCalibHz = hz
	return hz
}

// slowClockIsXtal32k reports whether the RTC slow clock source is the
// external 32 kHz crystal instead of RC_SLOW (LP_AONCLKRST_ROOT_CLK_CONF.
// slow_clk_sel [25:23]: 0 = RC_SLOW, 1 = XTAL32K; clk_tree_ll.h).
func slowClockIsXtal32k() bool {
	v := (mmio.Read32(slLpAonClkBase+slLpAonRootClkOff) & slLpAonSlowClkSelMsk) >> slLpAonSlowClkSelSh
	return v == 1
}

// fastClockHz reports the RTC_FAST source rate: the bootloader leaves
// fast_clk_sel at its reset default (XTAL 40 MHz); the IDF app switches it
// to RC_FAST (17.5 MHz), but the baremetal boot does not run that code.
func fastClockHz() uint32 {
	v := (mmio.Read32(slLpAonClkBase+slLpAonRootClkOff) & slLpAonFastClkSelMsk) >> slLpAonFastClkSelSh
	if v == 0 {
		return slFastHzRC
	}
	return slFastHzXtal
}

// hwResetCause reads the HP core reset cause from the LP AON clock/reset
// block (hpcore0_reset_cause [6:1]).
func hwResetCause() uint32 {
	v := mmio.Read32(slLpAonClkBase + slLpAonResetCauseOff)
	return (v & slLpAonResetCauseMsk) >> slLpAonResetCauseSh
}

// hwWakeupStatus reads the PMU wakeup cause word (opaque bitmask whose
// bit positions are the wakeup-enable mask bits). The PMU clears its
// wakeup cause word when an LP core program requests sleep, so an LP core
// wake falls back to the copy the program saved in LP_SYS LP_STORE9
// (lp_sys_ll_load_wakeup_cause, SOC_LP_CORE_HW_AUTO_CLRWAKEUPCAUSE).
func hwWakeupStatus() uint32 {
	status := mmio.Read32(slPmuBase + slPmuSlpWakeupStatusOff)
	if status != 0 {
		return status
	}
	return mmio.Read32(slLpSysBase + slLpSysStore9Off)
}

// releaseDomainForces clears the six force bits of every PMU power-domain
// control register. Their reset default (force_pu | force_no_reset |
// force_no_iso) pins each domain on and bypasses the PMU state machine;
// IDF clears them once in pmu_init (pmu_power_domain_force_default) and
// the baremetal boot has no pmu_init, so without this a deep-sleep
// request cannot power the domains down or reset them on wake.
func releaseDomainForces() {
	for _, off := range [...]uintptr{
		slPmuPdTopCntlOff,
		slPmuPdHpAliveCntlOff,
		slPmuPdModemPwrCntlOff,
		slPmuPdHpCPUCntlOff,
		slPmuPdHpCnntCntlOff,
		slPmuPdModemTopCntlOff,
		slPmuPdLpPeriCntlOff,
	} {
		mmio.Clear32(slPmuBase+off, slPmuPdForceMask)
	}
	// The memory control register has its own force bits (force_hp_mem_pu
	// [31:28], force_hp_mem_no_iso [27:24]) with the same role; IDF's
	// pmu_power_domain_force_default clears both ("disable memory force
	// pu" / "isolate all memory banks while sleeping").
	mmio.Write32(slPmuBase+slPmuPowerMemCntlOff, 0)
}

// selectFastClockRC switches the RTC_FAST mux to RC_FAST (17.5 MHz). The
// boot path leaves the mux on the XTAL; the PMU counts its wake-up waits
// on RTC_FAST, and a deep sleep powers the crystal down, so with the mux
// still on the XTAL the PMU would lose its wake-up clock. IDF's app startup
// makes the same switch (rtc_clk_fast_src_set(SOC_RTC_FAST_CLK_SRC_RC_FAST)).
func selectFastClockRC() {
	v := mmio.Read32(slLpAonClkBase + slLpAonRootClkOff)
	if v&slLpAonFastClkSelMsk != 0 {
		mmio.Write32(slLpAonClkBase+slLpAonRootClkOff, v&^slLpAonFastClkSelMsk)
	}
}

// assertActiveState writes the HP_ACTIVE state bank the way IDF's pmu_init
// programs it for the active state. The boot path here skips pmu_init, and
// a light-sleep wake restores HP_ACTIVE from this bank:
//   - HP_CK_POWER turns the PLL power rails back on (their reset default
//     is all off); the boot path's MPLL rails stay set.
//   - SYSCLK selects the XTAL (the clock tree is parked on the XTAL across
//     the sleep and restored by restoreCpuClock).
//   - ICG_FUNC/APB are fully enabled, the active ICG modem code keeps the
//     modem domains clocked, and the crystal/bias/current are on.
func assertActiveState() {
	mmio.Write32(slPmuBase+slHpActiveDigPowerOff, 0)
	mmio.Write32(slPmuBase+slHpActiveIcgFuncOff, slHpActiveIcgAllOn)
	mmio.Write32(slPmuBase+slHpActiveIcgApbOff, slHpActiveIcgAllOn)
	mmio.Write32(slPmuBase+slHpActiveIcgFunc1Off, slHpActiveIcgAllOn)
	mmio.Write32(slPmuBase+slHpActiveIcgApb1Off, slHpActiveIcgAllOn)
	mmio.Write32(slPmuBase+slHpActiveIcgModemOff, slIcgModemCodeActive)
	mmio.Write32(slPmuBase+slHpActiveSysCntlOff, slHpSysCntlCChannel)
	// Keep the PLL rails the boot path already enabled (the MSPI clock
	// runs off the MPLL); only make sure the CPLL/BBPLL rails are on.
	mmio.Set32(slPmuBase+slHpActiveClkPowerOff, slHpActiveClkPower)
	mmio.Write32(slPmuBase+slHpActiveBiasOff, slHpBiasXpd)
	mmio.Write32(slPmuBase+slHpActiveSysclkOff, slHpSysclkIcgEn)
	mmio.Write32(slPmuBase+slHpActiveXtalOff, slHpActiveXtalXpd)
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

// programSleepState writes the HP_SLEEP / LP_SLEEP state config banks for
// one sleep: power domains, ICG clocks, analog regulators and the memory
// keep-on mask. deep selects the deep-sleep (everything off) shape; the
// light-sleep shape keeps the crystal, memory and LP domain powered.
// lpCore keeps the LP peripheral domain and its RC_FAST/FOSC clock up so
// an LP core program keeps running during a deep sleep (IDF clears
// PD_LP_PERIPH and PD_RC_FAST in sleep_flags when the LP core wakeup is
// armed).
func programSleepState(deep, lpCore bool) {
	useXtal32k := slowClockIsXtal32k()

	mmio.Write32(slPmuBase+slPmuHpSleepDigPowerOff, pick(deep, slHpSleepDigPowerDeep, slHpSleepDigPowerLight))
	// Gate every HP functional/APB clock in HP_SLEEP (IDF's sleep clock
	// default), and select the HP_SLEEP ICG modem code.
	mmio.Write32(slPmuBase+slPmuHpSleepIcgFuncOff, 0)
	mmio.Write32(slPmuBase+slPmuHpSleepIcgApbOff, 0)
	mmio.Write32(slPmuBase+slPmuHpSleepIcgFunc1Off, 0)
	mmio.Write32(slPmuBase+slPmuHpSleepIcgApb1Off, 0)
	mmio.Write32(slPmuBase+slPmuHpSleepIcgModemOff, 0)
	sysCntl := pick(deep, slHpSleepSysCntlDeep, slHpSleepSysCntlLight)
	if deep && lpCore {
		// PMU_SLEEP_DIGITAL_DSLP_CONFIG_DEFAULT ties lp_pad_hold_all to
		// PD_LP_PERIPH: a powered LP peripheral domain means the LP pads
		// are not held.
		sysCntl &^= slSysCntlLpHoldAll
	}
	mmio.Write32(slPmuBase+slPmuHpSleepSysCntlOff, sysCntl)
	mmio.Write32(slPmuBase+slPmuHpSleepClkPowerOff, pick(deep, slHpSleepClkPower, slHpSleepClkPowerPLL))
	mmio.Write32(slPmuBase+slPmuHpSleepSysclkOff, slHpSleepSysClk)
	mmio.Write32(slPmuBase+slPmuHpSleepBiasOff, pick(deep, slHpSleepBiasDeep, slHpSleepBiasLight))
	mmio.Write32(slPmuBase+slPmuHpSleepReg0Off, pick(deep, slHpSleepReg0Deep, slHpSleepReg0Light))
	mmio.Write32(slPmuBase+slPmuHpSleepReg1Off, 0)
	mmio.Write32(slPmuBase+slPmuHpSleepXtalOff, pick(deep, slHpSleepXtalDeep, slHpSleepXtalLight))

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
	mmio.Write32(slPmuBase+slPmuHpSleepLpDigPowerOff, 0)
	mmio.Write32(slPmuBase+slPmuHpSleepLpClkPowerOff, lpActClk)
	mmio.Write32(slPmuBase+slPmuLpSleepDigPowerOff, lpDig)
	mmio.Write32(slPmuBase+slPmuLpSleepClkPowerOff, lpSlpClk)
	mmio.Write32(slPmuBase+slPmuLpSleepXtalOff, lpXtal)
	mmio.Write32(slPmuBase+slPmuLpSleepBiasOff, pick(deep, slLpSleepBiasDeep, slLpSleepBiasLight))
	mmio.Write32(slPmuBase+slPmuLpSleepReg0Off, pick(deep, slLpSleepReg0Deep, slLpSleepReg0Light))
	mmio.Write32(slPmuBase+slPmuLpSleepReg1Off, 0)

	// HP memory power: keep all banks on in light sleep
	// (pmu_ll_hp_set_memory_power_on_mask(0xf)), power them down in deep
	// sleep (mask 0, which also clears force_hp_mem_pu bit 3).
	v := mmio.Read32(slPmuBase + slPmuPowerMemMaskOff)
	v &^= slMemMaskKeepOn
	if !deep {
		v |= slMemMaskKeepOn
	}
	mmio.Write32(slPmuBase+slPmuPowerMemMaskOff, v)
	v = mmio.Read32(slPmuBase + slPmuPowerMemCntlOff)
	if deep {
		v &^= 1 << 31
	} else {
		v |= 1 << 31
	}
	mmio.Write32(slPmuBase+slPmuPowerMemCntlOff, v)
}

// programSleepParams writes the PMU state-machine wait timers. The values
// mirror pmu_sleep_param_config_default: the fixed microsecond constants
// of pmu_sleep_machine_constant_t converted with the slow/fast clock
// rates, clamped to each field's width.
func programSleepParams(deep bool, hz, fastHz uint32) {
	slow := func(us uint32) uint32 { return usToSlow(hz, us) }
	fast := func(us uint32) uint32 { return usToFast(fastHz, us) }

	// SLP_WAKEUP_CNTL3: minimum sleep protection on both domains plus the
	// HP+LP sleep protect mode (pmu_init programs this).
	minSlp := clampField(slow(slMinSlpTimeUs), 0xFF)
	if minSlp < slMinSlpCycleFloor {
		minSlp = slMinSlpCycleFloor
	}
	mmio.Write32(slPmuBase+slPmuSlpWakeupCntl3Off,
		slSleepProtectHpLp|(minSlp<<8)|minSlp)

	// SLP_WAKEUP_CNTL7: HP analog wait target [31:16].
	ana := clampField(fast(slAnalogWaitTimeUs), 0xFFFF)
	v := mmio.Read32(slPmuBase + slPmuSlpWakeupCntl7Off)
	v = v&^(0xFFFF<<16) | ana<<16
	mmio.Write32(slPmuBase+slPmuSlpWakeupCntl7Off, v)

	// POWER_WAIT_TIMER0 (HP): powerup [22:14], supply wait [31:23].
	sup := clampField(fast(slPowerSupplyUs), 0x1FF)
	up := clampField(fast(slPowerUpUs), 0x1FF)
	v = mmio.Read32(slPmuBase + slPmuPowerWaitTimer0Off)
	v = v&^(0x1FF<<14|0x1FF<<23) | up<<14 | sup<<23
	mmio.Write32(slPmuBase+slPmuPowerWaitTimer0Off, v)

	// POWER_WAIT_TIMER1 (LP): powerup [22:16] (7 bits), wait [31:23].
	lup := clampField(fast(slPowerUpUs), 0x7F)
	lsup := clampField(fast(slPowerSupplyUs), 0x1FF)
	v = mmio.Read32(slPmuBase + slPmuPowerWaitTimer1Off)
	v = v&^(0x7F<<16|0x1FF<<23) | lup<<16 | lsup<<23
	mmio.Write32(slPmuBase+slPmuPowerWaitTimer1Off, v)

	// POWER_WAIT_TIMER2: LP/HP isolate and reset waits (one byte each).
	iso := clampField(fast(slIsolateResetUs), 0xFF)
	rst := clampField(fast(slIsolateResetUs), 0xFF)
	mmio.Write32(slPmuBase+slPmuPowerWaitTimer2Off,
		iso|rst<<8|iso<<16|rst<<24)

	// SLP_WAKEUP_CNTL5: LP analog wait target [31:24] (500 us in deep
	// sleep, the analog wait time in light sleep); modem wait target is
	// left at its default.
	lpAnaUs := uint32(slAnalogWaitTimeUs)
	if deep {
		lpAnaUs = slLpAnalogDslpUs
	}
	lpAna := clampField(slow(lpAnaUs), 0xFF)
	v = mmio.Read32(slPmuBase + slPmuSlpWakeupCntl5Off)
	v = v&^(0xFFFFF|0xFF<<24) | (uint32(slModemWakeupCycles) & 0xFFFFF) | (lpAna << 24)
	mmio.Write32(slPmuBase+slPmuSlpWakeupCntl5Off, v)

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
	mmio.Write32(slPmuBase+slPmuPowerClkWaitOff, xtalWait|pllWait<<16)
}

// armTimer programs RTC_TIMER comparator 0 for now+ticks and clears the
// alarm status left over from an earlier sleep (rtc_timer_ll_set_wakeup_time).
func armTimer(ticks uint64) {
	deadline := (rtcTimerNow() + ticks) & 0xFFFFFFFFFFFF
	mmio.Write32(slRtcTimerBase+slRtcTimerIntClrOff, slRtcTimerWakeupClr)
	// Disable before rewriting the target so a half-written deadline
	// cannot fire.
	mmio.Write32(slRtcTimerBase+slRtcTimerTar0HighOff, 0)
	mmio.Write32(slRtcTimerBase+slRtcTimerTar0LowOff, uint32(deadline))
	mmio.Write32(slRtcTimerBase+slRtcTimerTar0HighOff,
		uint32(deadline>>32)&slRtcTimerBufHighMsk|slRtcTimerTarEn)
}

// disarmTimer stops comparator 0 and clears its alarm status.
func disarmTimer() {
	mmio.Write32(slRtcTimerBase+slRtcTimerTar0HighOff, 0)
	mmio.Write32(slRtcTimerBase+slRtcTimerIntClrOff, slRtcTimerWakeupClr)
}

// armEXT1 configures the selected LP GPIO pads as inputs with the pull
// resistor against the wake level and programs the PMU EXT1 masks.
func armEXT1(mask, level uint32, deep bool) {
	// LP IO clock gates (rtcio_ll_enable_io_clock): the LP IOMUX and the LP
	// GPIO controller must be clocked while their registers are written.
	mmio.Set32(slLpPeriClk+slLpPeriIomuxCtrlOff, slLpPeriIomuxClkEn)
	mmio.Set32(slLpGpioBase+slLpGpioClkGateOff, slLpGpioClkEn)

	for pin := uint(0); pin <= uint(MaxGPIOPin); pin++ {
		bit := uint32(1) << pin
		if mask&bit == 0 {
			continue
		}
		// Hand the pad to the LP IO MUX (LP_SYS.PADCTRL.pad_mux_sel).
		mmio.Set32(slLpSysBase+slLpSysPadctrlOff, bit)
		pad := slLpIOmuxBase + uintptr(pin)*slLpIOmuxStride
		v := mmio.Read32(pad)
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
		mmio.Write32(pad, v)
		// Output signal select = the LP GPIO output index, as
		// rtcio_ll_iomux_func_sel does for a pad routed to LP GPIO.
		mmio.Write32(slLpGpioBase+slLpGpioFuncOutSel+uintptr(pin)*slLpGpioFuncOutStride,
			slLpSigGpioOutIdx)
		if deep {
			// LP_PERIPH powers down in deep sleep: hold the pad so its
			// configuration survives.
			mmio.Set32(slLpSysBase+slLpSysPadctrlOff, 1<<(slLpSysPadHoldBase+pin))
		}
	}

	// Clear the stale EXT1 status with a write-1 pulse, then arm the masks.
	mmio.Set32(slPmuBase+slPmuExtWakeupCntlOff, slExtWakeupStatusClr)
	mmio.Clear32(slPmuBase+slPmuExtWakeupCntlOff, slExtWakeupStatusClr)
	mmio.Write32(slPmuBase+slPmuExtWakeupSelOff, mask)
	mmio.Write32(slPmuBase+slPmuExtWakeupLvOff, level)
}

// disarmEXT1 hands the EXT1 pads back to the HP IO MUX and clears the
// EXT1 masks after a light sleep (deep sleep wakes through a reset).
func disarmEXT1(mask uint32) {
	mmio.Write32(slPmuBase+slPmuExtWakeupSelOff, 0)
	mmio.Write32(slPmuBase+slPmuExtWakeupLvOff, 0)
	for pin := uint(0); pin <= uint(MaxGPIOPin); pin++ {
		bit := uint32(1) << pin
		if mask&bit == 0 {
			continue
		}
		mmio.Clear32(slLpSysBase+slLpSysPadctrlOff, bit|1<<(slLpSysPadHoldBase+pin))
		pad := slLpIOmuxBase + uintptr(pin)*slLpIOmuxStride
		v := mmio.Read32(pad)
		v &^= slLpIomuxSlpSel | slLpIomuxMcuIe | slLpIomuxMcuWpu | slLpIomuxMcuWpd |
			slLpIomuxFunIe | slLpIomuxFunWpu | slLpIomuxFunWpd | slLpIomuxMcuSelMsk
		mmio.Write32(pad, v)
	}
}

// armUART programs the UART controller's wakeup comparator: active-edge
// threshold mode (wk_mode_sel = 0, active_threshold = threshold-3), the
// pad sleep clock that keeps the wakeup detector clocked while HP sleeps
// (uart_ll_enable_pad_sleep_clock), and clears a stale wakeup interrupt.
func armUART(num int, threshold uint32) {
	base := slUartBase + uintptr(num)*slUartStride
	v := mmio.Read32(base + slUartSleepConf2Off)
	v &^= slUartActiveThreshMsk | slUartWkModeMsk
	v |= (uartActiveThresh(threshold) & slUartActiveThreshMsk) << slUartActiveThreshSh
	v |= slUartWkModeActive << slUartWkModeSh
	mmio.Write32(base+slUartSleepConf2Off, v)
	mmio.Write32(base+slUartIntClrOff, slUartIntWakeup)
	mmio.Set32(slHpAliveSysBase+slHpPadUartCtrlOff+uintptr(num)*slHpPadUartStride,
		slHpPadUartSlpClkEn)
}

// armTouch programs the touch sensor sleep channel so the touch sensor
// can wake the chip while the HP domain is down: the sleep pad, the
// sleep-channel thresholds (all three sample configs), the PMU wait
// ticks (max, part of touch_ll_sleep_set_measure_wait_ticks) and a
// benchmark reset plus interrupt clear so a stale state cannot fire the
// wakeup. The active touch configuration (charge times, clock div, the
// sample analog shape) comes from pkg/esp/touch, which must have
// configured the sensor before sleeping.
func armTouch(ch, thresh uint32) {
	// Touch block clock gate: LP_PERICLKRST.TOUCH_CTRL.clk_en b30.
	mmio.Set32(slLpPeriClk+slLpPeriTouchCtrlOff, slTouchClkEn)

	// TOUCH_AON.SLP0: sleep threshold [15:0], channel clear (WT) b16,
	// sleep pad [20:17] (touch_ll_sleep_set_threshold / _set_channel_num /
	// _reset_benchmark).
	v := mmio.Read32(slTouchAonBase + slTouchSlp0Off)
	v &^= slTouchSlpThMsk | slTouchSlpPadMsk
	v |= thresh&slTouchSlpThMsk | (ch<<slTouchSlpPadSh)&slTouchSlpPadMsk | slTouchSlpClr
	mmio.Write32(slTouchAonBase+slTouchSlp0Off, v)

	// TOUCH_AON.SLP1: the sample-config 1 (b31:16) and 2 (b15:0)
	// sleep thresholds.
	mmio.Write32(slTouchAonBase+slTouchSlp1Off, thresh<<16|thresh)

	// PMU.TOUCH_PWR_CTRL.wait_cycles = max: the PMU needs the wait to
	// bring the touch sensor's clock and power up after each wake timer
	// tick (touch_ll_sleep_set_measure_wait_ticks max 0x1FF; a small
	// value makes the touch measurement fail during sleep).
	v = mmio.Read32(slPmuBase + slPmuTouchPwrCtrlOff)
	v &^= slTouchWaitMsk
	v |= slTouchWaitMax << slTouchWaitSh
	mmio.Write32(slPmuBase+slPmuTouchPwrCtrlOff, v)

	// Drop stale touch interrupt flags (touch_hal_prepare_deep_sleep).
	mmio.Write32(slTouchSensBase+slTouchIntClrOff, slTouchIntAllMsk)
}

// saveAndParkCpuClock records the HP_SYS_CLKRST CPU clock state and parks
// the clock tree on the 40 MHz XTAL with all dividers at 1 while the chip
// sleeps. The PMU brings the CPU back on the XTAL after a light sleep, so
// the clock tree must be a valid XTAL configuration both at sleep entry and
// through the first instructions after wake; restoreCpuClock then puts the
// saved source and dividers back.
func saveAndParkCpuClock() (uint32, [4]uint32) {
	sel := mmio.Read32(slHpSysClkrstBase)
	div := [4]uint32{
		mmio.Read32(slHpSysClkrstBase + slHpSysClkrstCPUDivOff),
		mmio.Read32(slHpSysClkrstBase + slHpSysClkrstMemDivOff),
		mmio.Read32(slHpSysClkrstBase + slHpSysClkrstSysDivOff),
		mmio.Read32(slHpSysClkrstBase + slHpSysClkrstAPBDivOff),
	}
	mmio.Write32(slHpSysClkrstBase, sel&^slSocClkSelMask)
	mmio.Write32(slHpSysClkrstBase+slHpSysClkrstCPUDivOff, 0)
	mmio.Write32(slHpSysClkrstBase+slHpSysClkrstMemDivOff, 0)
	mmio.Write32(slHpSysClkrstBase+slHpSysClkrstSysDivOff, 0)
	mmio.Write32(slHpSysClkrstBase+slHpSysClkrstAPBDivOff, 0)
	triggerClkUpdate()
	return sel, div
}

func restoreCpuClock(sel uint32, div [4]uint32) {
	mmio.Write32(slHpSysClkrstBase, sel)
	mmio.Write32(slHpSysClkrstBase+slHpSysClkrstCPUDivOff, div[0])
	mmio.Write32(slHpSysClkrstBase+slHpSysClkrstMemDivOff, div[1])
	mmio.Write32(slHpSysClkrstBase+slHpSysClkrstSysDivOff, div[2])
	mmio.Write32(slHpSysClkrstBase+slHpSysClkrstAPBDivOff, div[3])
	triggerClkUpdate()
}

func triggerClkUpdate() {
	mmio.Write32(slHpSysClkrstBase+slHpSysClkrstUpdateOff, 1)
	for i := 0; i < slClkUpdatePollLimit; i++ {
		if mmio.Read32(slHpSysClkrstBase+slHpSysClkrstUpdateOff)&1 == 0 {
			return
		}
	}
}

// hwEnter runs the full sleep sequence: program the wakeup source
// hardware, latch the sleep state config, set the wakeup and reject
// masks, then request the transition and wait for the PMU to answer.
//
// Return codes: 0 = the sleep completed and the CPU woke up (light sleep
// only; deep sleep resets before reaching here), errSleepRejected = the
// PMU refused the request or a deep-sleep request unexpectedly returned.
func hwEnter(req sleepReq) int32 {
	deep := req.deep
	wakeMask := req.wakeMask
	timerTicks := req.timerTicks
	gpioMask := req.gpioMask
	gpioLevel := req.gpioLevel

	// UART, WiFi, Bluetooth and USB wakeups only exist while the HP domain
	// stays powered; refuse a deep-sleep request that asks for them before
	// touching any hardware.
	if deep && wakeMask&lightOnlyCauseMask != 0 {
		return errUnsupported
	}

	selectFastClockRC()
	hz := hwSlowClockHz()
	fastHz := fastClockHz()
	savedClkSel := uint32(0)
	var savedClkDiv [4]uint32
	if !deep {
		savedClkSel, savedClkDiv = saveAndParkCpuClock()
	}

	releaseDomainForces()
	assertActiveState()

	if wakeMask&uint32(CauseTimer) != 0 && timerTicks > 0 {
		armTimer(timerTicks)
	} else {
		disarmTimer()
	}
	if wakeMask&uint32(CauseGPIO) != 0 {
		armEXT1(gpioMask, gpioLevel, deep)
	}
	if wakeMask&uint32(CauseTouch) != 0 {
		armTouch(req.touchChan, req.touchThresh)
	}
	for num := 0; num < slUartNum; num++ {
		if req.uartMask&(1<<uint(num)) != 0 {
			armUART(num, req.uartThresh[num])
		}
	}

	programSleepState(deep, wakeMask&uint32(CauseLPCore) != 0)
	programSleepParams(deep, hz, fastHz)

	// Tell the ROM which sleep kind this is (LP_SYS STORE8 bit 0, read by
	// the ROM as RTC_SLEEP_MODE_REG; lp_sys_ll_inform_wakeup_type).
	if deep {
		mmio.Set32(slLpSysBase+slLpSysStore8Off, 1)
	} else {
		mmio.Clear32(slLpSysBase+slLpSysStore8Off, 1)
	}

	// Wakeup enable mask, reject mask (a light sleep returns at once if a
	// source is already asserted; a deep sleep is forced through), clear
	// the reject cause and the PMU interrupt status.
	mmio.Write32(slPmuBase+slPmuSlpWakeupCntl2Off, wakeMask)
	var rejectMask uint32
	if !deep {
		rejectMask = wakeMask & validCauseMask
	}
	mmio.Write32(slPmuBase+slPmuSlpWakeupCntl1Off, rejectMask)
	mmio.Write32(slPmuBase+slPmuSlpWakeupCntl4Off, slRejectCauseClr)
	mmio.Write32(slPmuBase+slPmuIntClrOff, slIntSw|slIntReject|slIntWakeup)

	cntl0 := slSleepReq
	if rejectMask != 0 {
		cntl0 |= slSlpRejectEn
	}
	mmio.Write32(slPmuBase+slPmuSlpWakeupCntl0Off, cntl0)

	for {
		raw := mmio.Read32(slPmuBase + slPmuIntRawOff)
		if raw&slIntReject != 0 {
			mmio.Write32(slPmuBase+slPmuIntClrOff, slIntReject)
			mmio.Write32(slPmuBase+slPmuSlpWakeupCntl4Off, slRejectCauseClr)
			return errSleepRejected
		}
		if raw&slIntWakeup != 0 {
			mmio.Write32(slPmuBase+slPmuIntClrOff, slIntWakeup)
			if deep {
				// Deep sleep resets the core; a returning request means
				// the hardware refused it.
				return errSleepRejected
			}
			// Return the EXT1 pads to the HP IO MUX for the caller.
			disarmEXT1(gpioMask)
			restoreCpuClock(savedClkSel, savedClkDiv)
			return 0
		}
	}
}
