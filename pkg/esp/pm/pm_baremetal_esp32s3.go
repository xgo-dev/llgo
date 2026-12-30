//go:build llgo && baremetal && esp32s3

// The ESP32-S3 CPU frequency backend: the bindings that connect the
// register sequence in pm_regs_esp32s3.go and the clock table in
// clock_esp32s3.go to the volatile mmio accessors, the ROM ticks-per-us
// call and the runtime clock.
package pm

import (
	_ "unsafe" // for go:linkname

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// LLGoFiles pulls the C helper: the ROM ets_update_cpu_frequency call and
// the runtime tick-rate update.
const LLGoFiles = "_wrap/pm_s3.c"

//go:linkname romUpdateCPUFreq C.llgo_pm_s3_update_cpu_frequency
func romUpdateCPUFreq(mhz uint32)

// s3Regs binds the register window to the volatile mmio accessors.
type s3Regs struct{}

var s3RegState s3Regs

func (r *s3Regs) read(addr uintptr) uint32     { return mmio.Read32(addr) }
func (r *s3Regs) write(addr uintptr, v uint32) { mmio.Write32(addr, v) }

// hwSetCPUFreq programs the CPU clock selector for mhz and tells the ROM and
// the runtime clock the new core rate (programCPUFreq in pm_regs_esp32s3.go).
func hwSetCPUFreq(mhz int) int32 {
	return programCPUFreq(&s3RegState, mhz, romUpdateCPUFreq)
}

// hwSetIdleLightSleep accepts the idle light-sleep request. The S3 runtime's
// idle park has no light-sleep hook, so the policy layer still tracks and
// reports the allowed state (GetStats) but the schedule stays as it is.
func hwSetIdleLightSleep(enable bool) {}
