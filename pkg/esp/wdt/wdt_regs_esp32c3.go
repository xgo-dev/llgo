//go:build llgo && baremetal && esp32c3

package wdt

const (
	timg0Base       uintptr = 0x6001F000
	wdtClockFlags   uint32  = wdtUseXTALBit
	wdtPrescaleChip uint32  = wdtPrescale40MHz
)

func hwInitClock() {}
