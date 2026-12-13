//go:build llgo && baremetal && esp32s31

package wdt

const (
	timg0Base       uintptr = 0x20580000
	wdtClockFlags   uint32  = 0
	wdtPrescaleChip uint32  = wdtPrescale40MHz
)
