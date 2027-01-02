//go:build esp32s31

// Register facts the baremetal RMT backend needs for the ESP32-S31. Every
// value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:18         DR_REG_RMT_BASE 0x20355000
//	ld/esp32s31.peripherals.ld:22      RMTMEM 0x20355800 (base + 0x800)
//	register/soc/reg_base.h:77,79      HP_SYS 0x20586000, HP_SYS_CLKRST 0x20587000
//	register/soc/reg_base.h:73,74      IO_MUX 0x20582000, GPIO 0x20583000
//	register/soc/hp_sys_clkrst_reg.h:2018-2074  RMT_CTRL0 +0xbc
//	register/soc/hp_system_reg.h:1104-1128      RMT_MEM_LP_CTRL +0x204
//	register/soc/rmt_reg.h             channel/conf/status/int offsets
//	register/soc/rmt_struct.h          field positions (cited per field)
//	include/soc/soc_caps.h:289         SOC_RMT_MEM_WORDS_PER_CHANNEL = 48
//	include/soc/gpio_sig_map.h:496-503 RMT_SIG_IN0..3 / OUT0..3 = 246..249
package rmt

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

const (
	rmtBase    uintptr = 0x20355000
	rmtMemBase uintptr = 0x20355800

	// Channel register layout (rmt_reg.h, rmt_struct.h rmt_dev_t):
	// CHnDATA 0x00+4n, CHnCONF0 0x20+4n (n=0..3),
	// CHmCONF0/1 0x30+8m (m=0..3 = channels 4..7),
	// CHnSTATUS 0x50+4n (n=0..7), INT_RAW 0x70, INT_CLR 0x7c,
	// TX_LIM 0xa0+4n, RX_LIM 0xb0+4m, SYS_CONF 0xc0, REF_CNT_RST 0xc8.
	rmtRegTxConf0Base uintptr = 0x20
	rmtRegRxConf0Base uintptr = 0x30
	rmtRxConfStride   uintptr = 0x08
	rmtRegChStatus    uintptr = 0x50
	rmtRegIntRaw      uintptr = 0x70
	rmtRegIntClr      uintptr = 0x7C
	rmtRegSysConf     uintptr = 0xC0
	rmtRegRefCntRst   uintptr = 0xC8

	// TX CHnCONF0 fields (rmt_struct.h:33-116): tx_start b0, mem_rd_rst b1,
	// apb_mem_rst b2, tx_conti b3, mem_tx_wrap b4, idle_out_lv b5,
	// idle_out_en b6, tx_stop b7, div_cnt [15:8], mem_size [19:16],
	// carrier_eff b20, carrier_en b21, carrier_out_lv b22, conf_update b24.
	rmtTxStart      uint32 = 1 << 0
	rmtTxMemRdRst   uint32 = 1 << 1
	rmtTxApbMemRst  uint32 = 1 << 2
	rmtTxConti      uint32 = 1 << 3
	rmtTxWrap       uint32 = 1 << 4
	rmtTxIdleOutLv  uint32 = 1 << 5
	rmtTxIdleOutEn  uint32 = 1 << 6
	rmtTxStop       uint32 = 1 << 7
	rmtTxDivSh      uint   = 8
	rmtTxDivMsk     uint32 = 0xFF << 8
	rmtTxMemSizeSh  uint   = 16
	rmtTxMemSizeMsk uint32 = 0xF << 16
	rmtTxCarrierEn  uint32 = 1 << 21
	rmtTxConfUpdate uint32 = 1 << 24

	// RX CHmCONF0 fields (rmt_struct.h:122-155): div_cnt [7:0],
	// idle_thres [22:8], mem_size [27:24], carrier_en b28,
	// carrier_out_lv b29.
	rmtRxDivMsk     uint32 = 0xFF
	rmtRxIdleSh     uint   = 8
	rmtRxIdleMsk    uint32 = 0x7FFF << 8
	rmtRxMemSizeSh  uint   = 24
	rmtRxMemSizeMsk uint32 = 0xF << 24
	rmtRxCarrierEn  uint32 = 1 << 28

	// RX CHmCONF1 fields (rmt_struct.h:167-198): rx_en b0, mem_wr_rst b1,
	// apb_mem_rst b2, mem_owner b3 (1=HW/Receiver), rx_filter_en b4,
	// rx_filter_thres [12:5], wrap b13, conf_update b15.
	rmtRxEn         uint32 = 1 << 0
	rmtRxMemWrRst   uint32 = 1 << 1
	rmtRxApbMemRst  uint32 = 1 << 2
	rmtRxMemOwnerHw uint32 = 1 << 3
	rmtRxFilterEn   uint32 = 1 << 4
	rmtRxWrap       uint32 = 1 << 13
	rmtRxConfUpdate uint32 = 1 << 15

	// Interrupt bits (rmt_ll.h:41-47): TX_END ch 0..3 at b0..3, RX_END
	// rx0..3 at b16..19.
	rmtIntTxEndBase uint = 0
	rmtIntRxEndBase uint = 16

	// SYS_CONF (+0xc0, rmt_struct.h:225-272): apb_fifo_mask b0,
	// mem_clk_force_on b1, mem_force_pd b2, mem_force_pu b3, clk_en b31.
	rmtSysApbFifoMask   uint32 = 1 << 0
	rmtSysMemClkForceOn uint32 = 1 << 1
	rmtSysMemForcePd    uint32 = 1 << 2
	rmtSysMemForcePu    uint32 = 1 << 3
	rmtSysClkEn         uint32 = 1 << 31

	// HP_SYS_CLKRST RMT_CTRL0 (+0xbc): sys_clk_en b0, rst_en b1,
	// force_norst b2, clk_src_sel [4:3] (0 XTAL), clk_en b5,
	// clk_div_num [13:6], clk_div_numerator [21:14], denominator [29:22].
	hpClkrstBase    uintptr = 0x20587000
	hpClkrstRmtCtrl uintptr = 0xBC
	hpRmtSysClkEn   uint32  = 1 << 0
	hpRmtRstEn      uint32  = 1 << 1
	hpRmtClkSrcMsk  uint32  = 0x3 << 3
	hpRmtClkEn      uint32  = 1 << 5
	hpRmtDivNumSh   uint    = 6
	hpRmtDivNumMsk  uint32  = 0xFF << 6
	hpRmtNumerSh    uint    = 14
	hpRmtNumerMsk   uint32  = 0xFF << 14
	hpRmtDenomSh    uint    = 22
	hpRmtDenomMsk   uint32  = 0xFF << 22

	// HP_SYSTEM RMT_MEM_LP_CTRL (+0x204): lp_mode [1:0], lp_en b2,
	// force_ctrl b3.
	hpSysBase        uintptr = 0x20586000
	hpRmtMemLpCtrl   uintptr = 0x204
	hpRmtMemLpEn     uint32  = 1 << 2
	hpRmtMemForceCtl uint32  = 1 << 3

	// GPIO matrix routing.
	gpioBase            uintptr = 0x20583000
	ioMuxBase           uintptr = 0x20582000
	ioMuxFirstOffset    uintptr = 0x00 // GPIO0_U at IO_MUX+0x00 on the S31
	ioMuxStride         uintptr = 4
	ioMuxFunIE          uint32  = 1 << 9
	ioMuxMcuSelMsk      uint32  = 0x7 << 12
	ioMuxMcuSelGpio     uint32  = 1 << 12
	gpioFuncOutSelOff   uintptr = 0xAF4
	gpioFuncInSelOff    uintptr = 0x2F4
	gpioFuncInSelMsk    uint32  = 0xFF
	gpioFuncInInv       uint32  = 1 << 8
	gpioFuncInMatrixSel uint32  = 1 << 9
	gpioConstHigh       uint32  = 0x80
	gpioConstLow        uint32  = 0xC0

	// Signal indices (gpio_sig_map.h:496-503).
	rmtSigIn0  uint32 = 246
	rmtSigOut0 uint32 = 246

	rmtPinCount   = 62
	rmtPinGapMask = uint64(1)<<29 | uint64(1)<<41

	// rmtRxIdleThres is the receiver's idle threshold in ticks (100 us at
	// 10 MHz), short enough for a responsive blocking Receive.
	rmtRxIdleThres uint32 = 1000
)

// rmtReg is the register window the S31 RMT group bring-up drives: the
// baremetal backend binds it to pkg/esp/internal/mmio, host tests bind a
// word map.
type rmtReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// mmioRmtReg binds rmtReg to the volatile mmio accessors.
type mmioRmtReg struct{}

func (mmioRmtReg) read(addr uintptr) uint32        { return mmio.Read32(addr) }
func (mmioRmtReg) write(addr uintptr, v uint32)    { mmio.Write32(addr, v) }
func (mmioRmtReg) set(addr uintptr, mask uint32)   { mmio.Set32(addr, mask) }
func (mmioRmtReg) clear(addr uintptr, mask uint32) { mmio.Clear32(addr, mask) }

// bmChipInitGroup brings the S31 RMT group up: memory power domain forced
// on, group clock XTAL / 4 = 10 MHz, direct APB memory access and the
// register clock forced on.
func bmChipInitGroup() {
	bmChipInitGroupReg(mmioRmtReg{})
}

// bmChipInitGroupReg is the register-window body of bmChipInitGroup.
func bmChipInitGroupReg(reg rmtReg) {
	// Force the RMT memory power domain on (rmt_ll_mem_force_power_on).
	mem := hpSysBase + hpRmtMemLpCtrl
	reg.set(mem, hpRmtMemForceCtl)
	reg.clear(mem, hpRmtMemLpEn)
	// Group clock: bus clock on, reset pulse, XTAL source, div 4 (num 0 /
	// den 1), functional clock on.
	ctrl := hpClkrstBase + hpClkrstRmtCtrl
	reg.set(ctrl, hpRmtSysClkEn)
	reg.set(ctrl, hpRmtRstEn)
	reg.clear(ctrl, hpRmtRstEn)
	v := reg.read(ctrl)
	v &^= hpRmtClkSrcMsk | hpRmtDivNumMsk | hpRmtNumerMsk | hpRmtDenomMsk
	v |= (uint32(3) << hpRmtDivNumSh) | // divider integral 4 -> field 3
		(uint32(0) << hpRmtNumerSh) |
		(uint32(1) << hpRmtDenomSh) |
		hpRmtClkEn
	reg.write(ctrl, v)
	// SYS_CONF: direct APB memory access, memory clock forced on, memory
	// not forced down, register clock on.
	sc := reg.read(rmtBase + rmtRegSysConf)
	sc |= rmtSysApbFifoMask | rmtSysMemClkForceOn | rmtSysMemForcePu | rmtSysClkEn
	sc &^= rmtSysMemForcePd
	reg.write(rmtBase+rmtRegSysConf, sc)
}

// bmRmtRxMemBase returns the RMT memory window base for a public RX channel.
// S31 maps RX0..RX3 (4..7) to hardware channels 4..7.
func bmRmtRxMemBase(ch int32) uintptr {
	return rmtMemBase + uintptr(ch-int32(RX0)+4)*MaxSymbols*4
}
