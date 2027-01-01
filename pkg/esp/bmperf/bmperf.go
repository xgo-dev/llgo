//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

// Package bmperf is the baremetal benchmark harness for the pkg/esp
// register-level backends: a cycle-counter read and a coarse busy-wait,
// exactly what the esp-baremetal-periph demo's bench sections (and any
// downstream board bring-up) need to measure driver paths.
//
// The counter comes from the shared MMIO shim. Its rate depends on the
// target: some C3 builds use SYSTIMER rather than the CPU cycle counter.
// Treat emulator readings as instruction-cost estimates, not hardware time.
package bmperf

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// Cycles returns the low 32 bits of the cycle counter.
func Cycles() uint32 { return mmio.Cycles() }

// Elapsed returns the cycles between start and now, wrap-safe (the counter
// is the low 32 bits, so the measurement must be shorter than one wrap).
func Elapsed(start uint32) uint32 { return mmio.Cycles() - start }

// SpinCycles busy-waits for roughly the given number of cycle ticks. The
// wait is a deadline spin, not a sleep; it holds the single baremetal
// thread for the whole duration. Do not call it if the counter is frozen.
func SpinCycles(n uint32) {
	start := mmio.Cycles()
	for mmio.Cycles()-start < n {
	}
}
