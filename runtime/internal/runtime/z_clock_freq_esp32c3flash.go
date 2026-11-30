//go:build llgo && baremetal && tinygo.riscv32 && !nogc && esp32c3flash

package runtime

// Nominal counter rate for the esp32c3-flash (XIP) target. The emu's C3
// core has no cycle CSR; the clock reads the SYSTIMER unit 0 counter (the
// esp32c3-flash.c device file override), which ticks at the fixed 16 MHz -
// so the ns conversion and the sleep deadlines use 16, not the 160 of the
// SRAM-embanked esp32c3 emulation profile.
const (
	baremetalCpuMHz     = 16
	BaremetalCycleClock = false
)
