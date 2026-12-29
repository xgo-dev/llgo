//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32c3flash

package runtime

// Clock profile for the esp32c3-flash (XIP) target. The emu's C3 core has
// no cycle CSR; the clock reads the SYSTIMER unit 0 counter (the
// esp32c3-flash.c device file override), which ticks at the fixed 16 MHz -
// so the ns conversion and the sleep deadlines use 16, not the 160 of the
// SRAM-based esp32c3 emulation profile. CycleClock is true: the SYSTIMER
// read is real and monotonic on this target, and leaving it false would
// hold runtimeNano at zero, which stops every time.Now / time.After from
// advancing (timers then never fire and the scheduler dies in its
// all-goroutines-asleep path). The flag stays false on the SRAM esp32c3
// profile, whose emu still has no modeled clock.
const (
	baremetalCpuMHz     = 16
	BaremetalCycleClock = true
)
