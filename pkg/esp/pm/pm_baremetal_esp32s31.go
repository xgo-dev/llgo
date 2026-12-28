//go:build llgo && baremetal && esp32s31

// The ESP32-S31 CPU frequency backend: the bindings that connect the
// register sequences in pm_regs_esp32s31.go and the divider table in
// clock.go to the volatile mmio accessors, the ROM ticks-per-us call, the
// runtime clock and the sleep package.
package pm

import (
	_ "unsafe" // for go:linkname

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
	"github.com/xgo-dev/llgo/pkg/esp/sleep"
)

// LLGoFiles pulls the C helpers: the ROM ets_update_cpu_frequency call and
// the idle light-sleep hook installer.
const LLGoFiles = "_wrap/pm_s31.c"

//go:linkname romUpdateCPUFreq C.llgo_pm_s31_update_cpu_frequency
func romUpdateCPUFreq(mhz uint32)

//go:linkname setIdleLightSleep C.llgo_pm_s31_set_idle_light_sleep
func setIdleLightSleep(enable int32)

//go:linkname clockAddSleepTicks C.llgo_s31_clock_add_ticks
func clockAddSleepTicks(ticks uint32)

//go:linkname runtimeClockTicksPerUs C.llgoTimeTicksPerUs
func runtimeClockTicksPerUs() uint32

// s31Regs binds the register window to the volatile mmio accessors.
type s31Regs struct{}

var s31RegState s31Regs

func (r *s31Regs) read(addr uintptr) uint32     { return mmio.Read32(addr) }
func (r *s31Regs) write(addr uintptr, v uint32) { mmio.Write32(addr, v) }

// hwSetCPUFreq programs the CPLL dividers for mhz and tells the ROM the new
// core rate (programCPUFreq in pm_regs_esp32s31.go).
func hwSetCPUFreq(mhz int) int32 {
	return programCPUFreq(&s31RegState, mhz, romUpdateCPUFreq)
}

// hwSetIdleLightSleep installs or clears the runtime's idle light-sleep hook.
func hwSetIdleLightSleep(enable bool) {
	setS31IdleHook(enable, sleep.SlowClockHz, setIdleLightSleep)
}

// llgo_pm_s31_idle_light_sleep is the runtime idle hook (s31IdleLightSleep in
// pm_regs_esp32s31.go), bound to the real runtime clock, the sleep package
// and the light-sleep counters.
//
//export llgo_pm_s31_idle_light_sleep
func llgo_pm_s31_idle_light_sleep(us uint32) int32 {
	return s31IdleLightSleep(us, idleHookDeps{
		ready:       idleLightSleepReady,
		slowClockHz: sleep.SlowClockHz,
		park:        sleep.IdleLightSleep,
		addClock:    clockAddSleepTicks,
		ticksPerUs:  runtimeClockTicksPerUs,
		account:     s31AccountIdleSleep,
	})
}
