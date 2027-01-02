//go:build llgo && baremetal && esp32c3

// The ESP32-C3 CPU frequency backend. The C3 has no PMU/idle light-sleep
// hook (sleep.LightSleep is explicit), so hwSetIdleLightSleep stays a no-op;
// SetCPUFreq programs the 80/160 MHz PLL rows and updates the ROM ticks.
package pm

import (
	_ "unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

//go:linkname romUpdateCPUFreq C.llgo_pm_c3_update_cpu_frequency
func romUpdateCPUFreq(mhz uint32)

type c3Regs struct{}

var c3RegState c3Regs

func (r *c3Regs) read(addr uintptr) uint32     { return mmio.Read32(addr) }
func (r *c3Regs) write(addr uintptr, v uint32) { mmio.Write32(addr, v) }

func hwSetCPUFreq(mhz int) int32 {
	return programCPUFreq(&c3RegState, mhz, romUpdateCPUFreq)
}

func hwSetIdleLightSleep(enable bool) { _ = enable }
