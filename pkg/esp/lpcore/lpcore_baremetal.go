//go:build llgo && baremetal && esp32s31

// The register-level LP core backend for the ESP32-S31: no ESP-IDF, no
// FreeRTOS, no glue template. It follows IDF's components/ulp/lp_core
// (ulp_lp_core_run / ulp_lp_core_load_binary) and the S31
// hal/lp_core_ll.h field setters.
//
// # Sequence
//
// Load zeroes the LP RAM and copies the image to its base. Run writes the
// boot address (LP RAM + 0x80, the reset vector after the vector table),
// pulses the core and interrupt-block resets, opens their clocks, arms the
// PMU to stall and reset the core on a sleep request, enables the debug
// module and programs the wakeup sources. With WakeupHPTrigger set it then
// starts the core with PMU_HP_LP_CPU_COMM.hp_trigger_lp.
//
// # Sleeping and waking
//
// The LP program puts itself to sleep by writing PMU_LP_CPU_PWR1.sleep_req;
// the PMU stalls the core and resets it, so the next wakeup restarts the
// program at the boot address. The wakeup sources live in
// PMU_LP_CPU_PWR2.wakeup_en. Waking the HP core is a separate path: the LP
// program writes PMU_HP_LP_CPU_COMM.lp_trigger_hp (see sleep.EnableLPCore
// and the package doc).
package lpcore

import (
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// hwLoad zeroes the LP RAM and copies the image to its base.
func hwLoad(image []byte) int32 {
	ram := unsafe.Slice((*byte)(unsafe.Pointer(lpRamBase)), lpRamSize)
	for i := range ram {
		ram[i] = 0
	}
	copy(ram, image)
	return 0
}

// hwRun resets and configures the LP core, then starts it when the
// WakeupHPTrigger source is armed.
func hwRun(wakeup uint32) int32 {
	// Boot address: LP RAM + 0x80, the reset vector right after the
	// 0x80-byte vector table.
	mmio.Write32(lpSysBase+lpSysBootAddrOff, uint32(lpRamBase+lpCoreResetVecOff))

	// Pulse the core and interrupt-block resets, then open their clocks
	// (lp_core_ll_reset_register + lp_core_ll_enable_bus_clock).
	mmio.Set32(lpPeriBase+lpPeriCpuCtrlOff, lpCoreRstEn)
	mmio.Set32(lpPeriBase+lpPeriIntrCtrlOff, lpIntrRstEn)
	mmio.Clear32(lpPeriBase+lpPeriCpuCtrlOff, lpCoreRstEn)
	mmio.Clear32(lpPeriBase+lpPeriIntrCtrlOff, lpIntrRstEn)
	mmio.Set32(lpPeriBase+lpPeriCpuCtrlOff, lpCoreClkForceOn)
	mmio.Set32(lpPeriBase+lpPeriIntrCtrlOff, lpIntrClkEn)

	// The PMU stalls and resets the core on a sleep request
	// (lp_core_ll_stall_at_sleep_request + lp_core_ll_rst_at_sleep_enable).
	mmio.Set32(pmuBase+pmuLpCpuPwr0Off, pmuLpSlpStallEn|pmuLpSlpResetEn)

	// The debug module resets unavailable; clear the bit so the core can
	// run (lp_core_ll_debug_module_enable).
	mmio.Clear32(lpPeriBase+lpPeriCpuOff, lpCoreDbgmUnavail)

	// Wakeup sources, then start the core with an HP trigger when asked
	// (lp_core_ll_set_wakeup_source + lp_core_ll_hp_wake_lp).
	mmio.Write32(pmuBase+pmuLpCpuPwr2Off, wakeup)
	if wakeup&uint32(WakeupHPTrigger) != 0 {
		mmio.Write32(pmuBase+pmuHpLpCpuCommOff, pmuHpTriggerLp)
	}
	return 0
}

// hwStop disarms the wakeup sources and requests LP core sleep: the PMU
// stalls and resets the core, so it stays stopped until the next trigger
// (ulp_lp_core_stop).
func hwStop() {
	mmio.Write32(pmuBase+pmuLpCpuPwr2Off, 0)
	mmio.Write32(pmuBase+pmuLpCpuPwr1Off, pmuLpSleepReq)
}

// hwSetTimerPeriod has no S31 counterpart: the S31 LP core's timers are the
// PMU LP timer comparators, which the wakeup programming covers, not a ULP
// timer period register.
func hwSetTimerPeriod(cycles uint32) int32 {
	_ = cycles
	return errUnsupported
}
