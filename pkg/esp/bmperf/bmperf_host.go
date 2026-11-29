//go:build !(llgo && baremetal && !llgo.idf && (esp32c3 || esp32s31))

// Every build without the register window behind it: a hosted go build, an
// ESP-IDF build, or a baremetal target this package has no shim for. The
// benchmark harness is meaningless without a cycle counter, so the reads
// panic instead of inventing numbers.
package bmperf

// Cycles reports that no cycle counter exists in this build.
func Cycles() uint32 { panic("esp/bmperf: no cycle counter in a hosted build") }

// Elapsed reports that no cycle counter exists in this build.
func Elapsed(uint32) uint32 { panic("esp/bmperf: no cycle counter in a hosted build") }

// SpinCycles reports that no cycle counter exists in this build.
func SpinCycles(uint32) { panic("esp/bmperf: no cycle counter in a hosted build") }
