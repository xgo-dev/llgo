//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

// mmioReg binds the chip backends' hwReg interface to the volatile MMIO layer.
package twai

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

type mmioReg struct{}

func (mmioReg) read(addr uintptr) uint32        { return mmio.Read32(addr) }
func (mmioReg) write(addr uintptr, v uint32)    { mmio.Write32(addr, v) }
func (mmioReg) set(addr uintptr, mask uint32)   { mmio.Set32(addr, mask) }
func (mmioReg) clear(addr uintptr, mask uint32) { mmio.Clear32(addr, mask) }
func (mmioReg) cycles() uint32                  { return mmio.Cycles() }
func (mmioReg) cyclesPerUS() uint32             { return mmio.TicksPerUs() }

// delayUS spins for about us microseconds. The iteration cap keeps the wait
// bounded even if the cycle counter is frozen or wraps.
func (mmioReg) delayUS(us uint32) {
	if us == 0 {
		return
	}
	start := mmio.Cycles()
	target := us * mmio.TicksPerUs()
	maxIter := target + 1000
	for i := uint32(0); i < maxIter; i++ {
		if uint32(mmio.Cycles()-start) >= target {
			return
		}
	}
}
