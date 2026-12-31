//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32s3

package runtime

// CCOUNT ticks at the CPU frequency. llgo's S3 startup brings the CPU up to
// 240 MHz from the 480 MHz BBPLL (see targets/device/esp/esp32s3.c), so 240 MHz
// is the nominal rate used to convert ticks to nanoseconds.
const (
	baremetalCpuMHz     = 240
	BaremetalCycleClock = true
)
