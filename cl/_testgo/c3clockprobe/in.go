// c3clockprobe pins the ESP32-C3 clock sources: the SYSTIMER unit-0 counter,
// the performance-counter CSR 0x7e2 the runtime reads (the base cycle CSR is
// an illegal instruction on this core), and the runtime monotonic clock that
// must now advance on the SRAM boot path. The counter values themselves are
// emulator- and boot-dependent, so only their behaviour is asserted.
package main

import (
	"time"
	_ "unsafe"
)

const LLGoFiles = "probe.c"

//go:linkname readPccr C.llgo_probe_pccr
func readPccr() uint32

//go:linkname readSystimer C.llgo_probe_systimer
func readSystimer() uint32

//go:linkname flush C.llgo_probe_flush
func flush()

func main() {
	a := readSystimer()
	b := readSystimer()
	println("SYSTIMER advances:", b != a)
	flush()

	c := readPccr()
	d := readPccr()
	println("PCCR advances:", d != c)
	flush()

	start := time.Now()
	time.Sleep(5 * time.Millisecond)
	elapsed := time.Since(start)
	println("runtime clock advances:", elapsed > 0 && elapsed < time.Hour)
	flush()
	println("DONE")
}
