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
// # Light sleep, MSPI and the runtime clock
//
// The runtime's monotonic clock is the HP SYSTIMER, which stops while the
// CPU is stalled, so time.Now does not advance across a light sleep. The
// LP timer counter keeps running; sleep.Ticks reads it.
//
// The CPU clock tree is parked on the XTAL across a light sleep. Before the
// switch the MSPI speed-mode sync lowers the PSRAM bus clock if the AXI
// clock constraint (PSRAM <= 4/3 of the CPU clock) requires it, and restore
// puts the configured speed back after the tree is committed:
// sleep_mspi_esp32s31.go owns that half of the IDF
// esp_clk_utils_mspi_speed_mode_sync_before/after_cpu_freq_switching pair.
// The PSRAM bring-up runs the bus at 200 MHz, above the threshold for the
// parked 40 MHz XTAL, so the sync rewrites the two PSRAM controller bus
// clock words through sleep_s31.c, which freezes the external-memory cache
// around the write (IDF mspi_timing_change_speed_mode_cache_safe) and runs
// from SRAM with a scratch stack. The rest of the parked window only
// touches PMU/HP_SYS_CLKRST registers.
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

// maxWakeupPin is the highest pad with a wakeup path on this chip: the PMU
// EXT1 wakeup covers the 8 LP GPIO pads GPIO0..GPIO7.
const maxWakeupPin = MaxGPIOPin

// hwTicks returns the 48-bit LP timer counter (the same counter TAR0 is
// compared against).
func hwTicks() uint64 { return slRtcNow(&s31HwState) }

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
	t0 := slRtcNow(&s31HwState)
	start := time.Now()
	for time.Since(start) < 20*time.Millisecond {
	}
	elapsed := time.Since(start)
	t1 := slRtcNow(&s31HwState)
	var delta uint64
	if t1 > t0 {
		delta = t1 - t0
	}
	hz := slCalibrateSlowClock(delta, elapsed)
	slCalibHz = hz
	return hz
}

// hwResetCause reads the HP core reset cause from the LP AON clock/reset
// block (hpcore0_reset_cause [6:1]).
func hwResetCause() uint32 { return slResetCause(&s31HwState) }

// hwWakeupStatus reads the PMU wakeup cause word (see slWakeupStatus).
func hwWakeupStatus() uint32 { return slWakeupStatus(&s31HwState) }

// fastClockHz reports the RTC_FAST source rate the PMU wait timers count in.
func fastClockHz() uint32 { return slFastClockHz(&s31HwState) }

// s31Hw is the S31 register binding of the sleep flow in sleep_flow.go and
// the register sequences in sleep_seq_esp32s31.go: it implements sleepChip
// directly on top of the volatile mmio accessors. hwEnter passes the one
// shared instance, so the scheduler's idle hook path allocates nothing.
type s31Hw struct{}

var s31HwState s31Hw

func (h *s31Hw) read(addr uintptr) uint32     { return mmio.Read32(addr) }
func (h *s31Hw) write(addr uintptr, v uint32) { mmio.Write32(addr, v) }

func (h *s31Hw) selectFastClockRC() { slSelectFastClockRC(h) }
func (h *s31Hw) slowClockHz() uint32 {
	return hwSlowClockHz()
}
func (h *s31Hw) fastClockHz() uint32                   { return slFastClockHz(h) }
func (h *s31Hw) releaseDomainForces()                  { slReleaseDomainForces(h) }
func (h *s31Hw) assertActiveState()                    { slAssertActiveState(h) }
func (h *s31Hw) armTimer(ticks uint64)                 { slArmTimer(h, ticks) }
func (h *s31Hw) disarmTimer()                          { slDisarmTimer(h) }
func (h *s31Hw) armEXT1(mask, level uint32, deep bool) { slArmEXT1(h, mask, level, deep) }
func (h *s31Hw) disarmEXT1(mask uint32)                { slDisarmEXT1(h, mask) }
func (h *s31Hw) armTouch(ch, thresh uint32)            { slArmTouch(h, ch, thresh) }
func (h *s31Hw) armUART(num int, threshold uint32)     { slArmUART(h, num, threshold) }
func (h *s31Hw) programSleepState(deep, lpCore bool)   { slProgramSleepState(h, deep, lpCore) }
func (h *s31Hw) programSleepParams(deep bool, hz, fastHz uint32) {
	slProgramSleepParams(h, deep, hz, fastHz)
}

// clkTree locates the HP_SYS_CLKRST CPU clock tree registers the park and
// restore use, plus the S31 MSPI speed-mode sync that runs around the switch.
func (h *s31Hw) clkTree() clockTree {
	return clockTree{
		selAddr: slHpSysClkrstBase,
		selMask: slSocClkSelMask,
		divAddr: [4]uintptr{
			slHpSysClkrstBase + slHpSysClkrstCPUDivOff,
			slHpSysClkrstBase + slHpSysClkrstMemDivOff,
			slHpSysClkrstBase + slHpSysClkrstSysDivOff,
			slHpSysClkrstBase + slHpSysClkrstAPBDivOff,
		},
		updateAddr: slHpSysClkrstBase + slHpSysClkrstUpdateOff,
		pollLimit:  slClkUpdatePollLimit,
		mspi:       s31MspiSpeed{},
		parkMHz:    slPsramXtalMHz,
	}
}

//go:linkname s31PsramSetBusClock C.llgo_sleep_s31_psram_set_bus_clock
func s31PsramSetBusClock(mspi0, mspi1 uint32)

// setPsramBusClock rewrites both PSRAM controller bus clock words through
// the cache-safe helper in sleep_s31.c (psramBusClockSetter).
func (h *s31Hw) setPsramBusClock(mspi0, mspi1 uint32) { s31PsramSetBusClock(mspi0, mspi1) }

func (h *s31Hw) parkCpuClock() (uint32, [4]uint32) { return h.clkTree().saveAndPark(h) }

func (h *s31Hw) restoreCpuClock(sel uint32, div [4]uint32) {
	h.clkTree().restore(h, sel, div)
}

// setSleepKind stores the sleep kind marker (LP_SYS STORE8 bit 0).
func (h *s31Hw) setSleepKind(deep bool) { slSetSleepKind(h, deep) }

// requestSleep latches the PMU sleep request.
func (h *s31Hw) requestSleep(deep bool, wakeMask uint32) {
	slRequestSleep(h, deep, wakeMask)
}

func (h *s31Hw) pmuRejected() bool { return slPMURejected(h) }
func (h *s31Hw) pmuWoke() bool     { return slPMUWoke(h) }
func (h *s31Hw) ackReject()        { slAckReject(h) }
func (h *s31Hw) ackWake()          { slAckWake(h) }

// hwEnter runs the full sleep sequence (sleep_flow.go) on the S31 registers.
func hwEnter(req sleepReq) int32 {
	return enterSleep(&s31HwState, req)
}
