//go:build llgo && baremetal && esp32s3

// The register-level LP core backend for the ESP32-S3's ULP-RISC-V: no
// ESP-IDF, no FreeRTOS, no glue template. It follows IDF's
// components/ulp/ulp_riscv/ulp_riscv.c (ulp_riscv_load_binary,
// ulp_riscv_config_and_run S3 branch, ulp_riscv_halt) and
// components/ulp/ulp_common/ulp_common.c (ulp_set_wakeup_period).
//
// # Sequence
//
// Load zeroes the RTC slow memory and copies the image to its base; the
// ULP core starts executing at offset 0 (its own address space has the RTC
// slow memory at 0x0 and RTC_CNTL at 0x8000). Run follows
// ulp_riscv_config_and_run: arm the coprocessor's reset-on-shut and force
// its clock, stop the ULP timer, let the RISC-V send the DONE signal and
// gate its clock, program the wakeup source in ULP_CP_TIMER (the ULP timer
// or a GPIO edge), select the RISC-V as the ULP timer's target and clear
// the spurious startup interrupts. Stop follows ulp_riscv_halt.
package lpcore

import (
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// hwLoad zeroes the RTC slow memory and copies the image to its base.
func hwLoad(image []byte) int32 {
	ram := unsafe.Slice((*byte)(unsafe.Pointer(lpRamBase)), lpRamSize)
	for i := range ram {
		ram[i] = 0
	}
	copy(ram, image)
	return 0
}

// hwRun configures the coprocessor and its wakeup source (the S3 branch of
// ulp_riscv_config_and_run).
func hwRun(wakeup uint32) int32 {
	// Reset COCPU when power on, and force its clock on so the trap
	// signal cannot wake the HP core before we are ready.
	mmio.Set32(rtcCntlBase+rtcCntlCoCpuCtrlOff, rtcCoCpuShutResetEn)
	mmio.Set32(rtcCntlBase+rtcCntlCoCpuCtrlOff, rtcCoCpuClkFO)

	// Disable the ULP timer and wait at least one RTC slow clock cycle.
	mmio.Clear32(rtcCntlBase+rtcCntlUlpCpTimerOff, rtcUlpCpSlpTimerEn)
	delayUS(20)

	// Let the ULP-RISC-V send the DONE signal and gate its clock.
	mmio.Set32(rtcCntlBase+rtcCntlCoCpuCtrlOff, rtcCoCpuDoneForce)
	mmio.Set32(rtcCntlBase+rtcCntlCoCpuCtrlOff, rtcCoCpuClkgateEn)

	// Wakeup source: the ULP timer (periodic) or a GPIO edge.
	if wakeup&uint32(WakeupTimer) != 0 {
		mmio.Clear32(rtcCntlBase+rtcCntlUlpCpCtrlOff, rtcUlpCpForceStartTop)
		mmio.Set32(rtcCntlBase+rtcCntlUlpCpTimerOff, rtcUlpCpSlpTimerEn)
	}
	if wakeup&uint32(WakeupGPIO) != 0 {
		mmio.Set32(rtcCntlBase+rtcCntlUlpCpTimerOff, rtcUlpCpGpioWakeupEna)
	}

	// Select the RISC-V as the ULP timer's target last: IDF-4510 records a
	// hang when it is selected before the clock and wakeup programming.
	mmio.Clear32(rtcCntlBase+rtcCntlCoCpuCtrlOff, rtcCoCpuSel)

	// Clear any spurious wakeup trigger interrupts from the startup.
	delayUS(20)
	mmio.Write32(rtcCntlBase+rtcCntlIntClrOff, rtcUlpCpIntClr|rtcCoCpuIntClr|rtcCoCpuTrapIntClr)
	return 0
}

// hwStop stops the ULP timer and suspends/resets the coprocessor
// (ulp_riscv_halt).
func hwStop() {
	mmio.Clear32(rtcCntlBase+rtcCntlUlpCpTimerOff, rtcUlpCpSlpTimerEn|rtcUlpCpGpioWakeupEna)
	mmio.Set32(rtcCntlBase+rtcCntlCoCpuCtrlOff, rtcCoCpuDone)
	mmio.Set32(rtcCntlBase+rtcCntlCoCpuCtrlOff, rtcCoCpuShutResetEn)
}

// hwSetTimerPeriod writes the ULP timer's SLP_CYCLE field
// (ulp_set_wakeup_period on the S3).
func hwSetTimerPeriod(cycles uint32) int32 {
	v := mmio.Read32(rtcCntlBase + rtcCntlUlpCpTimer1Off)
	v = (v &^ rtcUlpCpSlpCycleMsk) | (cycles<<rtcUlpCpSlpCycleSh)&rtcUlpCpSlpCycleMsk
	mmio.Write32(rtcCntlBase+rtcCntlUlpCpTimer1Off, v)
	return 0
}

// delayUS spins for at least us microseconds: CCOUNT ticks at the CPU clock
// (240 MHz after the S3 boot clock setup), so 240 ticks per microsecond is a
// safe bound and only runs longer if the CPU is slower.
func delayUS(us uint32) {
	start := mmio.Cycles()
	for uint32(mmio.Cycles()-start) < us*240 {
	}
}
