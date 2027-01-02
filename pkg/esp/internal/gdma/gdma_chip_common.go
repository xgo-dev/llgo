//go:build esp32c3 || esp32s3

package gdma

import "unsafe"

// PeriI2S0/PeriI2S1 report the AHB-GDMA trigger ids the I2S controllers
// bind (gdma_channel.h: I2S0 = 3; the chip has no I2S1).
func PeriI2S0() uint32 { return gdmaPeriI2S0 }

func PeriI2S1() uint32 { return gdmaPeriI2S1 }

// Alloc reserves a free AHB channel (one OUT+IN pair); ok is false when
// all gdmaChanPairs are in use - the same exhaustion the IDF reports as
// ESP_ERR_NOT_FOUND. Call Init once before connecting channels.
func Alloc() (ch int, ok bool) {
	for i := range chInUse {
		if !chInUse[i] {
			chInUse[i] = true
			return i, true
		}
	}
	return -1, false
}

// Free returns a reserved channel to the pool.
func Free(ch int) {
	if ch >= 0 && ch < gdmaChanPairs {
		chInUse[ch] = false
	}
}

// gdmaChipInit brings the chip GDMA controller up: bus clock gate on, module
// reset pulse, and the register clock forced on (gdma_ll.h:82-118).
func gdmaChipInit(reg gdmaReg) {
	reg.set(sysBase+sysPeripClkEn1, sysDmaClkEn)
	reg.set(sysBase+sysPeripRstEn1, sysDmaRst)
	reg.clear(sysBase+sysPeripRstEn1, sysDmaRst)
	reg.set(gdmaBase+gdmaMiscConf, gdmaMiscClkEn)
}

// gdmaChipStartRX hands the head descriptor address to the RX engine and
// starts the descriptor FSM (gdma_ll_rx_set_desc_addr + _rx_start): the
// address lives in IN_LINK's low 20 bits next to the control bits.
func gdmaChipStartRX(reg gdmaReg, ch int, head *Desc) {
	link := inBlk(ch, gdmaRegInLink)
	v := reg.read(link)
	v &^= gdmaLinkAddrMsk
	v |= uint32(uintptr(unsafe.Pointer(head))) & gdmaLinkAddrMsk
	reg.write(link, v)
	reg.set(link, gdmaInLinkStart)
}

// gdmaChipStartTX is gdmaChipStartRX for the OUT direction.
func gdmaChipStartTX(reg gdmaReg, ch int, head *Desc) {
	link := outBlk(ch, gdmaRegOutLink)
	v := reg.read(link)
	v &^= gdmaLinkAddrMsk
	v |= uint32(uintptr(unsafe.Pointer(head))) & gdmaLinkAddrMsk
	reg.write(link, v)
	reg.set(link, gdmaOutLinkStart)
}
