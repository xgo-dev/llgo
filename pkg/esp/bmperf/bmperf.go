//go:build llgo && baremetal && !llgo.idf && (esp32c3 || esp32s31)

// Package bmperf is the baremetal benchmark harness for the pkg/esp
// register-level backends: a cycle-counter read and a coarse busy-wait,
// exactly what the esp-baremetal-periph demo's bench sections (and any
// downstream board bring-up) need to measure driver paths.
//
// The counter is the RISC-V cycle CSR via the shared mmio volatile shim -
// the same tick source the drivers bound their waits with (160 MHz on both
// supported SoCs, 6.25 ns per tick). On the esp-emu emulator a tick
// corresponds to roughly one retired instruction, so cycle-per-byte numbers
// are directional instruction-cost metrics; on hardware they are wall
// time. A board with a frozen counter makes the deltas read zero - the
// caller decides what that means (the demo reports it).
package bmperf

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// Cycles returns the low 32 bits of the cycle counter.
func Cycles() uint32 { return mmio.Cycles() }

// Elapsed returns the cycles between start and now, wrap-safe (the counter
// is the low 32 bits, so a measurement shorter than one wrap - about 26.8
// seconds at 160 MHz - subtracts correctly in unsigned arithmetic).
func Elapsed(start uint32) uint32 { return mmio.Cycles() - start }

// SpinCycles busy-waits for roughly the given number of cycle ticks. The
// wait is a deadline spin, not a sleep; it holds the single baremetal
// thread for the whole duration.
func SpinCycles(n uint32) {
	start := mmio.Cycles()
	for mmio.Cycles()-start < n {
	}
}
