//go:build llgo && baremetal && esp32s3

// The ESP32-S3 CPU frequency backend: the bindings that connect the
// register sequence in pm_regs_esp32s3.go and the clock table in
// clock_esp32s3.go to the volatile mmio accessors, the ROM ticks-per-us
// call, the runtime clock and the sleep package.
package pm

import (
	_ "unsafe" // for go:linkname / export

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
	"github.com/xgo-dev/llgo/pkg/esp/sleep"
)

//go:linkname romUpdateCPUFreq C.llgo_pm_s3_update_cpu_frequency
func romUpdateCPUFreq(mhz uint32)

//go:linkname clockAddSleepTicks runtime.AddBaremetalClockTicks
func clockAddSleepTicks(ticks uint32)

//go:linkname runtimeClockTicksPerUs C.llgoTimeTicksPerUs
func runtimeClockTicksPerUs() uint32

var idleLightSleepEnabled bool

// s3Regs binds the register window to the volatile mmio accessors.
type s3Regs struct{}

var s3RegState s3Regs

func (r *s3Regs) read(addr uintptr) uint32     { return mmio.Read32(addr) }
func (r *s3Regs) write(addr uintptr, v uint32) { mmio.Write32(addr, v) }

// hwSetCPUFreq programs the CPU clock selector for mhz and tells the ROM
// and the runtime clock the new core rate (pm_s3.c calls
// llgoS3SetTicksPerUs).
func hwSetCPUFreq(mhz int) int32 {
	return programCPUFreq(&s3RegState, mhz, romUpdateCPUFreq)
}

// hwSetIdleLightSleep enables or clears the runtime's idle light-sleep hook.
func hwSetIdleLightSleep(enable bool) {
	setS3IdleHook(enable, sleep.SlowClockHz, func(on int32) {
		idleLightSleepEnabled = on != 0
	})
}

func setS3IdleHook(enable bool, slowClockHz func() uint32, setHook func(int32)) {
	if enable {
		slowClockHz()
		setHook(1)
		return
	}
	setHook(0)
}

// llgo_baremetal_idle_light_sleep is the runtime idle hook for the S3. It
// returns 1 after a completed light sleep and 0 to keep the normal idle wait.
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
