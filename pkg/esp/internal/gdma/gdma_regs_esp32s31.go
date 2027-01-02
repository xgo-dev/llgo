//go:build esp32s31

// Register facts the baremetal AHB-GDMA driver needs for the ESP32-S31.
// Every value is transcribed from the ESP-IDF SOC headers (paths relative
// to components/), with the line it comes from.
//
//	register/soc/reg_base.h:11,79       DR_REG_AHB_DMA_BASE 0x20343000, HP_SYS_CLKRST 0x20587000
//	register/soc/hp_sys_clkrst_reg.h:1291-1304  AHB_PDMA_CTRL0 +0x7c: sys_clk_en b0 (reset high),
//	                                    rst_en b1 - the bus-clock gate gdma_ll.h:130-141 drives
//	register/soc/ahb_dma_reg.h          the AHB_DMA block (offsets below; ch0 cited, stride 0x100)
//	register/soc/ahb_dma_struct.h       the field positions (cited per field)
package gdma

import (
	"unsafe"
)

const (
	// gdmaBase is the HP AHB-DMA register window (reg_base.h:11).
	gdmaBase uintptr = 0x20343000

	// Register offsets (ahb_dma_reg.h; ch0 addresses).
	gdmaRegMiscConf     uintptr = 0xA4  // ahb_dma_reg.h:2335 MISC_CONF_REG
	gdmaRegIntrMemStart uintptr = 0x600 // ahb_dma_reg.h:6262 INTR_MEM_START_ADDR
	gdmaRegIntrMemEnd   uintptr = 0x604 // ahb_dma_reg.h:6274 INTR_MEM_END_ADDR

	// Per-channel blocks, ch0 addresses (ahb_dma_reg.h:2767+); ch n adds
	// chStride. The interrupt block sits ahead of the channel block (ch n
	// of IN adds intStride*n).
	gdmaRegInIntRaw    uintptr = 0x000 // ahb_dma_reg.h IN_INT_RAW_CH0
	gdmaRegInIntSt     uintptr = 0x004
	gdmaRegInIntEna    uintptr = 0x008
	gdmaRegInIntClr    uintptr = 0x00C
	gdmaRegOutIntRaw   uintptr = 0x050 // ahb_dma_reg.h OUT_INT_RAW_CH0
	gdmaRegOutIntSt    uintptr = 0x054
	gdmaRegOutIntEna   uintptr = 0x058
	gdmaRegOutIntClr   uintptr = 0x05C
	gdmaRegInConf0     uintptr = 0x100 // ahb_dma_reg.h:2377
	gdmaRegInConf1     uintptr = 0x104 // ahb_dma_reg.h:3209 (ch1 cited)
	gdmaRegInFifoSt    uintptr = 0x108 // ahb_dma_reg.h:2449
	gdmaRegInLink      uintptr = 0x110 // ahb_dma_reg.h:2535
	gdmaRegInLinkAddr  uintptr = 0x114 // ahb_dma_reg.h:2586
	gdmaRegInPeriSel   uintptr = 0x138 // ahb_dma_reg.h:2715
	gdmaRegOutConf0    uintptr = 0x180 // ahb_dma_reg.h:2767
	gdmaRegOutFifoSt   uintptr = 0x188 // ahb_dma_reg.h:2853
	gdmaRegOutLink     uintptr = 0x190 // ahb_dma_reg.h:2932
	gdmaRegOutLinkAddr uintptr = 0x194 // ahb_dma_reg.h:2973
	gdmaRegOutPeriSel  uintptr = 0x1B8 // ahb_dma_reg.h:3102

	gdmaChStride  uintptr = 0x100 // IN ch0 0x100 -> ch2 0x300, OUT 0x180 -> 0x380
	gdmaIntStride uintptr = 0x010 // IN_INT_RAW ch1 0x10 (ahb_dma_reg.h:260)

	// IN int bits (ahb_dma_struct.h in_int_raw_chn: in_done b0, in_suc_eof
	// b1, in_err_eof b2, in_dscr_err b3, in_dscr_empty b4, infifo_ovf b5,
	// infifo_udf b6).
	gdmaIntRxDone      uint32 = 1 << 0
	gdmaIntRxSucEOF    uint32 = 1 << 1
	gdmaIntRxErrEOF    uint32 = 1 << 2
	gdmaIntRxDescErr   uint32 = 1 << 3
	gdmaIntRxDescEmpty uint32 = 1 << 4
	gdmaIntRxOvf       uint32 = 1 << 5
	gdmaIntRxUdf       uint32 = 1 << 6

	// OUT int bits (ahb_dma_struct.h out_int_raw_chn: out_done b0, out_eof
	// b1, out_dscr_err b2, out_total_eof b3, outfifo_ovf b4, outfifo_udf b5).
	gdmaIntTxDone     uint32 = 1 << 0
	gdmaIntTxEOF      uint32 = 1 << 1
	gdmaIntTxDescErr  uint32 = 1 << 2
	gdmaIntTxTotalEOF uint32 = 1 << 3
	gdmaIntTxOvf      uint32 = 1 << 4
	gdmaIntTxUdf      uint32 = 1 << 5

	// IN_CONF0 (ahb_dma_struct.h:389-424): in_rst b0, indscr_burst b2,
	// mem_trans_en b4, in_etm b5, in_data_burst_mode [7:6].
	gdmaInRst       uint32 = 1 << 0
	gdmaInDscrBurst uint32 = 1 << 2
	// IN_CONF1: in_check_owner b12 (ahb_dma_struct.h:436).
	gdmaInCheckOwner uint32 = 1 << 12

	// IN_LINK (ahb_dma_struct.h:472-497): auto_ret b0 (reset 1), stop b1,
	// start b2, restart b3 (all write-to-transmit pulses), park b4 RO -
	// confirmed by ahb_dma_ll.h:251-283, which fields the same bits.
	gdmaInLinkStop  uint32 = 1 << 1
	gdmaInLinkStart uint32 = 1 << 2
	gdmaInLinkPark  uint32 = 1 << 4

	// OUT_CONF0 (ahb_dma_struct.h:559-594): out_rst b0, out_eof_mode b3
	// (reset 1), outdscr_burst b4, out_etm b6, out_data_burst_mode [9:8].
	gdmaOutRst        uint32 = 1 << 0
	gdmaOutAutoWrback uint32 = 1 << 2
	gdmaOutEOFMode    uint32 = 1 << 3
	gdmaOutDscrBurst  uint32 = 1 << 4

	// OUT_LINK (ahb_dma_struct.h:649-667): stop b0, start b1, restart b2
	// (pulses), park b3 RO - ahb_dma_ll.h:529-556.
	gdmaOutLinkStop  uint32 = 1 << 0
	gdmaOutLinkStart uint32 = 1 << 1
	gdmaOutLinkPark  uint32 = 1 << 3

	// PERI_SEL (ahb_dma_struct.h:1348,1378): peri_in/out_sel [5:0], reset
	// 63 - the disconnect value.
	gdmaPeriSelMask uint32 = 0x3F

	// INFIFO/OUTFIFO_STATUS: fifo_cnt [14:8] (ahb_dma_struct.h:971,1125).
	gdmaFifoCntMask uint32 = 0x7F << 8

	// MISC_CONF (ahb_dma_struct.h:362,373): ahbm_rst_inter b0 (pulse),
	// clk_en b3 (force the register clock on).
	gdmaMiscAhbmRst uint32 = 1 << 0
	gdmaMiscClkEn   uint32 = 1 << 3

	// HP_SYS_CLKRST AHB_PDMA_CTRL0 (+0x7c): sys_clk_en b0, rst_en b1,
	// force_norst b2 (hp_sys_clkrst_reg.h:1291-1310).
	hpClkrstBase         uintptr = 0x20587000
	hpClkrstAhbPdmaCtrl0 uintptr = 0x7C
	hpAhbPdmaSysClkEn    uint32  = 1 << 0
	hpAhbPdmaRstEn       uint32  = 1 << 1

	// gdmaChanPairs is the AHB-GDMA channel count (gdma_channel.h: the
	// SOC_GDMA_PAIRS_PER_GROUP of the AHB group; I2S0CH0..I2S1CH3 occupy
	// trig ids 1..8 on it).
	gdmaChanPairs = 5

	// Peripheral trigger ids the I2S controllers use on the AHB engine
	// (gdma_channel.h: SOC_GDMA_TRIG_PERIPH_I2S0Ch0 .. I2S1Ch3 = 1..8; the
	// drivers bind channel 0 of each I2S, i2s_common.c:1128-1233).
	gdmaPeriI2S0 uint32 = 1
	gdmaPeriI2S1 uint32 = 5

	// gdmaPeriNone is PERI_SEL's disconnect value (ahb_dma_struct.h:1348).
	gdmaPeriNone uint32 = 0x3F
)

// dw0Encode packs one descriptor control word: size [11:0], length
// [23:12], suc_eof b30, owner b31 (dma_types.h:19-31).
func dw0Encode(size, length int, eof bool, owner uint32) uint32 {
	dw0 := uint32(size)&0xfff | (uint32(length)&0xfff)<<12 | owner<<31
	if eof {
		dw0 |= 1 << 30
	}
	return dw0
}

// inBlk/outBlk compute per-channel register addresses from the ch0 table
// entries (stride 0x100, ahb_dma_reg.h ch0 vs ch2).
func inBlk(ch int, off uintptr) uintptr {
	return gdmaBase + off + uintptr(ch)*gdmaChStride
}

func outBlk(ch int, off uintptr) uintptr {
	return gdmaBase + off + uintptr(ch)*gdmaChStride
}

func inIntBlk(ch int, off uintptr) uintptr {
	return gdmaBase + off + uintptr(ch)*gdmaIntStride
}

func outIntBlk(ch int, off uintptr) uintptr {
	return gdmaBase + off + uintptr(ch)*gdmaIntStride
}

// PeriI2S0/PeriI2S1 report the AHB-GDMA trigger ids the two I2S
// controllers bind (gdma_channel.h: I2S0Ch0 = 1, I2S1Ch0 = 5; the drivers
// bind channel 0 of each port, i2s_common.c:1128-1233).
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

// gdmaChipInit brings the S31 AHB-GDMA controller up: HP_SYS_CLKRST bus
// clock on, register clock forced on, AHB master reset pulsed, and the
// interrupt-memory window preset to the whole address space (the sequence
// gdma_hal_ahb_init runs, ahb_dma_ll.h:66-141).
func gdmaChipInit(reg gdmaReg) {
	clk := uintptr(hpClkrstBase + hpClkrstAhbPdmaCtrl0)
	reg.set(clk, hpAhbPdmaSysClkEn)
	misc := gdmaBase + gdmaRegMiscConf
	reg.set(misc, gdmaMiscClkEn)
	reg.set(misc, gdmaMiscAhbmRst)
	reg.clear(misc, gdmaMiscAhbmRst)
	reg.write(gdmaBase+gdmaRegIntrMemStart, 0x2F000000)
	reg.write(gdmaBase+gdmaRegIntrMemEnd, 0x53FFFFFF)
}

// gdmaChipStartRX hands the head descriptor address to the RX engine and
// starts the descriptor FSM (ahb_dma_ll_rx_set_desc_addr + _rx_start).
func gdmaChipStartRX(reg gdmaReg, ch int, head *Desc) {
	reg.write(inBlk(ch, gdmaRegInLinkAddr), uint32(uintptr(unsafe.Pointer(head))))
	reg.write(inBlk(ch, gdmaRegInLink), gdmaInLinkStart)
}

// gdmaChipStartTX is gdmaChipStartRX for the OUT direction.
func gdmaChipStartTX(reg gdmaReg, ch int, head *Desc) {
	reg.write(outBlk(ch, gdmaRegOutLinkAddr), uint32(uintptr(unsafe.Pointer(head))))
	reg.write(outBlk(ch, gdmaRegOutLink), gdmaOutLinkStart)
}
