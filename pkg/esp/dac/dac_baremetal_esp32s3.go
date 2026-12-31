//go:build llgo && baremetal && esp32s3

// The register-level ESP32-S3 DAC backend. The S3 exposes the DAC through the
// RTC_IO PAD_DAC1/2 registers at GPIO17/18 (8-bit linear code).
package dac

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

type hwRegs struct{}

var hwReg hwRegs

func (hwRegs) read(addr uintptr) uint32        { return mmio.Read32(addr) }
func (hwRegs) write(addr uintptr, v uint32)    { mmio.Write32(addr, v) }
func (hwRegs) set(addr uintptr, mask uint32)   { mmio.Set32(addr, mask) }
func (hwRegs) clear(addr uintptr, mask uint32) { mmio.Clear32(addr, mask) }

func init_() int32 { return 0 }

func enable_(ch int32) int32  { return s3Enable(hwReg, ch) }
func disable_(ch int32) int32 { return s3Disable(hwReg, ch) }
func write_(ch int32, value uint8) int32 {
	return s3Write(hwReg, ch, value)
}
func readback_(ch int32, out *uint8) int32 {
	*out = s3Readback(hwReg, ch)
	return 0
}
