//go:build llgo && baremetal && esp32s31

// The ESP32-S31 CPU frequency backend: the bindings that connect the
// register sequences in pm_regs_esp32s31.go and the divider table in
// clock_esp32s31.go to the volatile mmio accessors, the ROM ticks-per-us
// call, the runtime clock and the sleep package.
package pm

import (
	_ "unsafe" // for go:linkname / export

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
	"github.com/xgo-dev/llgo/pkg/esp/sleep"
)

//go:linkname romUpdateCPUFreq C.llgo_pm_s31_update_cpu_frequency
func romUpdateCPUFreq(mhz uint32)

//go:linkname clockAddSleepTicks runtime.AddBaremetalClockTicks
func clockAddSleepTicks(ticks uint32)

//go:linkname runtimeClockTicksPerUs C.llgoTimeTicksPerUs
func runtimeClockTicksPerUs() uint32

// idleLightSleepEnabled is written by the pm policy hook and read by the
// scheduler's idle hook. It is a plain scalar on the single-hart scheduler.
var idleLightSleepEnabled bool

// s31Regs binds the register window to the volatile mmio accessors.
type s31Regs struct{}

var s31RegState s31Regs

func (r *s31Regs) Read32(addr uintptr) uint32     { return mmio.Read32(addr) }
func (r *s31Regs) Write32(addr uintptr, v uint32) { mmio.Write32(addr, v) }

// psramSetBusClock is the cache-safe paired PSRAM bus clock write shared
// with the sleep backend (pkg/esp/sleep/sleep_s31.c): it freezes the
// external-memory cache around the two controller clock words.
//
//go:linkname psramSetBusClock C.llgo_sleep_s31_psram_set_bus_clock
func psramSetBusClock(mspi0, mspi1 uint32)

func (r *s31Regs) SetPsramBusClock(mspi0, mspi1 uint32) { psramSetBusClock(mspi0, mspi1) }

// hwSetCPUFreq programs the CPLL dividers for mhz and tells the ROM and the
// runtime clock the new core rate (programCPUFreq in pm_regs_esp32s31.go;
// pm_s31.c also updates llgoTimeTicksPerUs through llgoS31SetTicksPerUs).
func hwSetCPUFreq(mhz int) int32 {
	return programCPUFreq(&s31RegState, mhz, romUpdateCPUFreq)
}

// hwSetIdleLightSleep enables or clears the runtime's idle light-sleep hook.
func hwSetIdleLightSleep(enable bool) {
	setS31IdleHook(enable, sleep.SlowClockHz, func(on int32) {
		idleLightSleepEnabled = on != 0
	})
}

// llgo_baremetal_idle_light_sleep is the runtime idle hook. It returns 1
// after a completed light sleep and 0 to let the scheduler keep its normal
// idle wait. The clock is stepped before returning so the next timer poll
// sees the slept interval as monotonic time.
//
//export llgo_baremetal_idle_light_sleep
func llgo_baremetal_idle_light_sleep(us uint32) int32 {
	if !idleLightSleepEnabled {
		return 0
	}
	return s31IdleLightSleep(us, idleHookDeps{
		ready:       idleLightSleepReady,
		slowClockHz: sleep.SlowClockHz,
		park:        sleep.IdleLightSleep,
		addClock:    clockAddSleepTicks,
		ticksPerUs:  runtimeClockTicksPerUs,
		account:     s31AccountIdleSleep,
	})
}
