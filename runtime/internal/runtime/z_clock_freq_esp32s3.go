//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32s3

package runtime

// CCOUNT ticks at the CPU frequency. The ROM boot loader leaves the ESP32-S3
// CPU on the 40 MHz XTAL clock and llgo's startup code does not raise it, so
// 40 MHz is the nominal rate used to convert ticks to nanoseconds.
const (
	baremetalCpuMHz     = 40
	BaremetalCycleClock = true
)
