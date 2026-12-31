//go:build esp32s3

// Register facts the baremetal AHB-GDMA driver needs for the ESP32-S3.
// Every value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths
// relative to components/), with the line it comes from.
//
//	register/soc/reg_base.h:56         DR_REG_GDMA_BASE 0x6003F000
//	register/soc/reg_base.h:59         DR_REG_SYSTEM_BASE 0x600C0000
//	register/soc/system_reg.h:299,326  SYSTEM_PERIP_CLK_EN1 +0x1c, DMA_CLK_EN b6
//	register/soc/system_reg.h:561,588  SYSTEM_PERIP_RST_EN1 +0x24, DMA_RST b6
//	register/soc/gdma_reg.h            the GDMA block (offsets below; ch stride 0xc0)
//	register/soc/gdma_struct.h         the field positions (cited per field)
//	esp_hal_dma/esp32s3/include/hal/gdma_ll.h  clock/reset/start sequences
//	esp_hal_dma/esp32s3/include/hal/gdma_channel.h  SOC_GDMA_TRIG_PERIPH_I2S0/1 = 3/4
package gdma

import (
	"unsafe"
)

const (
	// gdmaBase is the GDMA register window (reg_base.h:56).
	gdmaBase uintptr = 0x6003F000

	// Per-channel blocks: ch n starts at gdmaBase + n*0xc0; the IN block
	// sits at +0x00, the OUT block at +0x60 (gdma_reg.h:15,563,1047).
	gdmaChStride uintptr = 0xC0

	// IN block offsets relative to the IN block base (gdma_reg.h ch0).
	gdmaRegInConf0   uintptr = 0x00 // GDMA_IN_CONF0_CH0_REG
	gdmaRegInIntRaw  uintptr = 0x08 // GDMA_IN_INT_RAW_CH0_REG
	gdmaRegInIntSt   uintptr = 0x0C // GDMA_IN_INT_ST_CH0_REG
	gdmaRegInIntEna  uintptr = 0x10 // GDMA_IN_INT_ENA_CH0_REG
	gdmaRegInIntClr  uintptr = 0x14 // GDMA_IN_INT_CLR_CH0_REG
	gdmaRegInLink    uintptr = 0x20 // GDMA_IN_LINK_CH0_REG (addr + control)
	gdmaRegInPeriSel uintptr = 0x48 // GDMA_IN_PERI_SEL_CH0_REG

	// OUT block offsets relative to the OUT block base (gdma_reg.h ch0).
	gdmaRegOutConf0   uintptr = 0x00 // GDMA_OUT_CONF0_CH0_REG
	gdmaRegOutIntRaw  uintptr = 0x08 // GDMA_OUT_INT_RAW_CH0_REG
	gdmaRegOutIntSt   uintptr = 0x0C // GDMA_OUT_INT_ST_CH0_REG
	gdmaRegOutIntEna  uintptr = 0x10 // GDMA_OUT_INT_ENA_CH0_REG
	gdmaRegOutIntClr  uintptr = 0x14 // GDMA_OUT_INT_CLR_CH0_REG
	gdmaRegOutLink    uintptr = 0x20 // GDMA_OUT_LINK_CH0_REG (addr + control)
	gdmaRegOutPeriSel uintptr = 0x48 // GDMA_OUT_PERI_SEL_CH0_REG

	// IN int bits (gdma_reg.h IN_INT_RAW_CH0): in_done b0, in_suc_eof b1,
	// in_err_eof b2, in_dscr_err b3, in_dscr_empty b4, infifo_ovf b5,
	// infifo_udf b6.
	gdmaIntRxDone      uint32 = 1 << 0
	gdmaIntRxSucEOF    uint32 = 1 << 1
	gdmaIntRxErrEOF    uint32 = 1 << 2
	gdmaIntRxDescErr   uint32 = 1 << 3
	gdmaIntRxDescEmpty uint32 = 1 << 4
	gdmaIntRxOvf       uint32 = 1 << 5
	gdmaIntRxUdf       uint32 = 1 << 6

	// OUT int bits (gdma_reg.h OUT_INT_RAW_CH0): out_done b0, out_eof b1,
	// out_dscr_err b2, out_total_eof b3, outfifo_ovf b4, outfifo_udf b5.
	gdmaIntTxDone     uint32 = 1 << 0
	gdmaIntTxEOF      uint32 = 1 << 1
	gdmaIntTxDescErr  uint32 = 1 << 2
	gdmaIntTxTotalEOF uint32 = 1 << 3
	gdmaIntTxOvf      uint32 = 1 << 4
	gdmaIntTxUdf      uint32 = 1 << 5

	// IN_CONF0 (gdma_reg.h:15-48): in_rst b0.
	gdmaInRst uint32 = 1 << 0

	// IN_LINK (gdma_reg.h:434-474): inlink_stop b21, inlink_start b22,
	// inlink_restart b23, inlink_park b24 RO, inlink_auto_ret b20,
	// inlink_addr [19:0].
	gdmaInLinkStop  uint32 = 1 << 21
	gdmaInLinkStart uint32 = 1 << 22
	gdmaInLinkPark  uint32 = 1 << 24
	gdmaLinkAddrMsk uint32 = 0xFFFFF

	// OUT_CONF0 (gdma_reg.h:563-604): out_rst b0, out_auto_wrback b2,
	// out_eof_mode b3, outdscr_burst_en b4.
	gdmaOutRst        uint32 = 1 << 0
	gdmaOutAutoWrback uint32 = 1 << 2
	gdmaOutEOFMode    uint32 = 1 << 3
	gdmaOutDscrBurst  uint32 = 1 << 4

	// OUT_LINK (gdma_reg.h:924-957): outlink_stop b20, outlink_start b21,
	// outlink_restart b22, outlink_park b23 RO, outlink_addr [19:0].
	gdmaOutLinkStop  uint32 = 1 << 20
	gdmaOutLinkStart uint32 = 1 << 21
	gdmaOutLinkPark  uint32 = 1 << 23

	// PERI_SEL (gdma_reg.h:554,1037): peri_in/out_sel [5:0], reset 63 - the
	// disconnect value.
	gdmaPeriSelMask uint32 = 0x3F

	// MISC_CONF (gdma_reg.h:5214-5260): ahbm_rst_inter b0, ahbm_rst_exter
	// b1, arb_pri_dis b2, clk_en b4.
	gdmaMiscConf  uintptr = 0x3C8
	gdmaMiscClkEn uint32  = 1 << 4

	// SYSTEM clock/reset gate (system_reg.h:299,326,561,588).
	sysBase        uintptr = 0x600C0000
	sysPeripClkEn1 uintptr = 0x1C
	sysPeripRstEn1 uintptr = 0x24
	sysDmaClkEn    uint32  = 1 << 6
	sysDmaRst      uint32  = 1 << 6

	// Five AHB-GDMA channel pairs (gdma_ll.h: GDMA_LL_AHB_PAIRS_PER_GROUP).
	gdmaChanPairs = 5

	// Peripheral trigger ids the I2S controllers use
	// (gdma_channel.h: SOC_GDMA_TRIG_PERIPH_I2S0 = 3, I2S1 = 4).
	gdmaPeriI2S0 uint32 = 3
	gdmaPeriI2S1 uint32 = 4

	// gdmaPeriNone is PERI_SEL's disconnect value.
	gdmaPeriNone uint32 = 0x3F
)

// inBlk/outBlk compute per-channel register addresses: ch n's IN block
// sits at gdmaBase + n*0xc0, its OUT block 0x60 further.
func inBlk(ch int, off uintptr) uintptr {
	return gdmaBase + uintptr(ch)*gdmaChStride + off
}

func outBlk(ch int, off uintptr) uintptr {
	return gdmaBase + uintptr(ch)*gdmaChStride + 0x60 + off
}

func inIntBlk(ch int, off uintptr) uintptr {
	return inBlk(ch, off)
}

func outIntBlk(ch int, off uintptr) uintptr {
	return outBlk(ch, off)
}

// PeriI2S0/PeriI2S1 report the AHB-GDMA trigger ids the two I2S
// controllers bind (gdma_channel.h: I2S0 = 3, I2S1 = 4).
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

// gdmaChipInit brings the S3 GDMA controller up: bus clock gate on, module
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
