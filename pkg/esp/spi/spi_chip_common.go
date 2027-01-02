//go:build esp32c3 || esp32s3

package spi

// spiReg is the register window the SPI2 clock helpers drive: the baremetal
// backend binds it to pkg/esp/internal/mmio, host tests bind a word map.
type spiReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// spiClockInit enables the SPI2 bus clock and resets the module through the
// SYSTEM block, powers the SPI clock gate (APB source) and programs the
// CLOCK divider register for hz.
func spiClockInit(reg spiReg, hz uint32) {
	reg.set(systemBaseSPI+systemPeripClkEn0, systemSPI2ClkEn)
	reg.set(systemBaseSPI+systemPeripRstEn0, systemSPI2RstBit)
	reg.clear(systemBaseSPI+systemPeripRstEn0, systemSPI2RstBit)
	reg.set(spi2Base+spiRegClkGate, spiClkGateClkEn|spiClkGateMstClkActive|spiClkGateMstClkSel)
	reg.write(spi2Base+spiRegClock, spiClockReg(spiSourceHzAPB, hz))
}

// spiClockSet reprograms the CLOCK divider for hz.
func spiClockSet(reg spiReg, hz uint32) {
	reg.write(spi2Base+spiRegClock, spiClockReg(spiSourceHzAPB, hz))
}

// spiBusReset pulses the SPI2 module reset in the SYSTEM block.
func spiBusReset(reg spiReg) {
	reg.set(systemBaseSPI+systemPeripRstEn0, systemSPI2RstBit)
	reg.clear(systemBaseSPI+systemPeripRstEn0, systemSPI2RstBit)
}

// spiActualFreqKHzChip reports the frequency the CLOCK register image
// produces at fapb = APB 80 MHz, in kHz.
func spiActualFreqKHzChip(hz uint32) int32 {
	reg := spiClockReg(spiSourceHzAPB, hz)
	if reg&spiClkEquSysclk != 0 {
		return int32(spiSourceHzAPB / 1000)
	}
	pre := reg>>18&0x0F + 1 // clkdiv_pre [21:18]
	n := reg>>12&0x3F + 1   // clkcnt_n [17:12]
	return int32(spiSourceHzAPB / (pre * n) / 1000)
}
