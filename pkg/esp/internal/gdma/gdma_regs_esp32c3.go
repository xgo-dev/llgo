//go:build esp32c3

// Register facts the baremetal AHB-GDMA driver needs for the ESP32-C3.
// Every value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths
// relative to components/), with the line it comes from.
//
//	register/soc/reg_base.h:16         DR_REG_GDMA_BASE 0x6003F000
//	register/soc/reg_base.h:6          DR_REG_SYSTEM_BASE 0x600C0000
//	register/soc/system_reg.h:264,285  SYSTEM_PERIP_CLK_EN1 +0x14, DMA_CLK_EN b6
//	register/soc/system_reg.h:508,529  SYSTEM_PERIP_RST_EN1 +0x1C, DMA_RST b6
//	register/soc/gdma_reg.h:16         INT_RAW/ST/ENA/CLR_CHn 0x0/0x4/0x8/0xc (stride 0x10)
//	register/soc/gdma_reg.h:1264,1568  IN_CONF0_CH0 0x70, OUT_CONF0_CH0 0xd0 (stride 0xc0)
//	register/soc/gdma_reg.h:1400,1701  IN_LINK_CH0 0x80, OUT_LINK_CH0 0xe0
//	register/soc/gdma_reg.h:1555,1848  IN_PERI_SEL_CH0 0xa0, OUT_PERI_SEL_CH0 0x100
//	register/soc/gdma_reg.h:1225       GDMA_MISC_CONF_REG 0x44
//	esp_hal_dma/esp32c3/include/hal/gdma_ll.h  GDMA_LL_AHB_PAIRS_PER_GROUP = 3,
//	                                    RX/TX event masks, init sequences
//	esp_hal_dma/esp32c3/include/hal/gdma_channel.h  SOC_GDMA_TRIG_PERIPH_I2S0 = 3
package gdma

import (
	"unsafe"
)

const (
	// gdmaBase is the GDMA register window (reg_base.h:16).
	gdmaBase uintptr = 0x6003F000

	// Per-channel blocks: ch n's IN block sits at gdmaBase + 0x70 + n*0xc0,
	// its OUT block 0x60 further (gdma_reg.h:1264,1568,1864,2168).
	gdmaChStride   uintptr = 0xC0
	gdmaInBaseOff  uintptr = 0x70
	gdmaOutBaseOff uintptr = 0xD0

	// IN block offsets relative to the IN block base (gdma_reg.h ch0).
	gdmaRegInConf0   uintptr = 0x00 // GDMA_IN_CONF0_CH0_REG (0x70)
	gdmaRegInLink    uintptr = 0x10 // GDMA_IN_LINK_CH0_REG (0x80)
	gdmaRegInPeriSel uintptr = 0x30 // GDMA_IN_PERI_SEL_CH0_REG (0xa0)

	// OUT block offsets relative to the OUT block base (gdma_reg.h ch0).
	gdmaRegOutConf0   uintptr = 0x00 // GDMA_OUT_CONF0_CH0_REG (0xd0)
	gdmaRegOutLink    uintptr = 0x10 // GDMA_OUT_LINK_CH0_REG (0xe0)
	gdmaRegOutPeriSel uintptr = 0x30 // GDMA_OUT_PERI_SEL_CH0_REG (0x100)

	// The C3 has one combined interrupt register block per channel
	// (gdma_reg.h:16-323): INT_RAW_CHn 0x0 + n*0x10, then ST +0x4, ENA +0x8,
	// CLR +0xc. inIntBlk/outIntBlk add the per-channel base; the offsets
	// below are relative to it.
	gdmaRegInIntRaw  uintptr = 0x00
	gdmaRegInIntSt   uintptr = 0x04
	gdmaRegInIntEna  uintptr = 0x08
	gdmaRegInIntClr  uintptr = 0x0C
	gdmaRegOutIntRaw         = gdmaRegInIntRaw
	gdmaRegOutIntSt          = gdmaRegInIntSt
	gdmaRegOutIntEna         = gdmaRegInIntEna
	gdmaRegOutIntClr         = gdmaRegInIntClr

	// Combined channel interrupt bits (gdma_reg.h INT_RAW_CH0, gdma_ll.h
	// RX_EVENT_MASK 0x06A7 / TX_EVENT_MASK 0x1958).
	gdmaIntRxDone      uint32 = 1 << 0
	gdmaIntRxSucEOF    uint32 = 1 << 1
	gdmaIntRxErrEOF    uint32 = 1 << 2
	gdmaIntTxDone      uint32 = 1 << 3
	gdmaIntTxEOF       uint32 = 1 << 4
	gdmaIntRxDescErr   uint32 = 1 << 5
	gdmaIntTxDescErr   uint32 = 1 << 6
	gdmaIntRxDescEmpty uint32 = 1 << 7
	gdmaIntTxTotalEOF  uint32 = 1 << 8
	gdmaIntRxOvf       uint32 = 1 << 9
	gdmaIntRxUdf       uint32 = 1 << 10
	gdmaIntTxOvf       uint32 = 1 << 11
	gdmaIntTxUdf       uint32 = 1 << 12

	// IN_CONF0 (gdma_reg.h:1264-1300): in_rst b0.
	gdmaInRst uint32 = 1 << 0

	// IN_LINK (gdma_reg.h:1400-1450): inlink_addr [19:0], inlink_auto_ret
	// b20, inlink_stop b21, inlink_start b22, inlink_restart b23,
	// inlink_park b24 RO.
	gdmaInLinkStop  uint32 = 1 << 21
	gdmaInLinkStart uint32 = 1 << 22
	gdmaInLinkPark  uint32 = 1 << 24
	gdmaLinkAddrMsk uint32 = 0xFFFFF

	// OUT_CONF0 (gdma_reg.h:1568-1620): out_rst b0, out_auto_wrback b2,
	// out_eof_mode b3, outdscr_burst_en b4.
	gdmaOutRst        uint32 = 1 << 0
	gdmaOutAutoWrback uint32 = 1 << 2
	gdmaOutEOFMode    uint32 = 1 << 3
	gdmaOutDscrBurst  uint32 = 1 << 4

	// OUT_LINK (gdma_reg.h:1701-1750): outlink_addr [19:0], outlink_stop
	// b20, outlink_start b21, outlink_restart b22, outlink_park b23 RO.
	gdmaOutLinkStop  uint32 = 1 << 20
	gdmaOutLinkStart uint32 = 1 << 21
	gdmaOutLinkPark  uint32 = 1 << 23

	// PERI_SEL (gdma_reg.h:1555,1848): peri_in/out_sel [5:0], reset 63 - the
	// disconnect value.
	gdmaPeriSelMask uint32 = 0x3F

	// MISC_CONF (gdma_reg.h:1225-1260): ahbm_rst_inter b0, arb_pri_dis b2,
	// clk_en b3.
	gdmaMiscConf  uintptr = 0x44
	gdmaMiscClkEn uint32  = 1 << 3

	// SYSTEM clock/reset gate (system_reg.h:264,285,508,529).
	sysBase        uintptr = 0x600C0000
	sysPeripClkEn1 uintptr = 0x14
	sysPeripRstEn1 uintptr = 0x1C
	sysDmaClkEn    uint32  = 1 << 6
	sysDmaRst      uint32  = 1 << 6

	// Three AHB-GDMA channel pairs (gdma_ll.h GDMA_LL_AHB_PAIRS_PER_GROUP).
	gdmaChanPairs = 3

	// Peripheral trigger ids (gdma_channel.h: SOC_GDMA_TRIG_PERIPH_I2S0 = 3).
	// The C3 has no I2S1; gdmaPeriI2S1 is never selected (the I2S backend
	// has bmPortCount = 1) and exists only so the shared code compiles.
	gdmaPeriI2S0 uint32 = 3
	gdmaPeriI2S1 uint32 = 0

	// gdmaPeriNone is PERI_SEL's disconnect value.
	gdmaPeriNone uint32 = 0x3F
)

// inBlk/outBlk compute per-channel register addresses: ch n's IN block
// sits at gdmaBase + 0x70 + n*0xc0, its OUT block at gdmaBase + 0xd0 + n*0xc0.
func inBlk(ch int, off uintptr) uintptr {
	return gdmaBase + gdmaInBaseOff + uintptr(ch)*gdmaChStride + off
}

func outBlk(ch int, off uintptr) uintptr {
	return gdmaBase + gdmaOutBaseOff + uintptr(ch)*gdmaChStride + off
}

// inIntBlk/outIntBlk address the combined per-channel interrupt block:
// INT_RAW_CHn at gdmaBase + n*0x10 (both directions share it).
func inIntBlk(ch int, off uintptr) uintptr {
	return gdmaBase + uintptr(ch)*0x10 + off
}

func outIntBlk(ch int, off uintptr) uintptr {
	return inIntBlk(ch, off)
}

// PeriI2S0/PeriI2S1 report the AHB-GDMA trigger ids the I2S controllers
// bind (gdma_channel.h: I2S0 = 3; the C3 has no I2S1).
func PeriI2S0() uint32 { return gdmaPeriI2S0 }
func PeriI2S1() uint32 { return gdmaPeriI2S1 }

var (
	initDone bool
	chInUse  [gdmaChanPairs]bool
)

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

// gdmaReg is the register window the GDMA start helpers drive: the baremetal
// backend binds it to pkg/esp/internal/mmio, host tests bind a word map.
type gdmaReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// gdmaChipInit brings the C3 GDMA controller up: bus clock gate on, module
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
