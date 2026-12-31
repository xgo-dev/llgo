//go:build llgo && baremetal && esp32s31

// The ESP32-S31 CPU frequency backend: the bindings that connect the
// register sequences in pm_regs_esp32s31.go and the divider table in
// clock_esp32s31.go to the volatile mmio accessors and the ROM ticks-per-us
// call.
package pm

import (
	_ "unsafe" // for go:linkname

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

//go:linkname romUpdateCPUFreq C.llgo_pm_s31_update_cpu_frequency
func romUpdateCPUFreq(mhz uint32)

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

// hwSetIdleLightSleep is the policy hook that would install or clear the
// runtime's idle light-sleep hook. The dev runtime has no such hook
// (llgo_s31_set_idle_light_sleep_hook / llgo_s31_clock_add_ticks from the
// old branch), so the policy layer still tracks and reports the allowed
// state (GetStats) but the idle park stays on the WFI path.
func hwSetIdleLightSleep(enable bool) {}
