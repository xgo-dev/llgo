//go:build esp32s3

// Register facts the baremetal RMT backend needs for the ESP32-S3. Every
// value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:27         DR_REG_RMT_BASE 0x60016000
//	ld/esp32s3.peripherals.ld:24       RMTMEM 0x60016800 (base + 0x800)
//	register/soc/reg_base.h:59         DR_REG_SYSTEM_BASE 0x600C0000
//	register/soc/system_reg.h:105,240  SYSTEM_PERIP_CLK_EN0 +0x18, RMT_CLK_EN b9
//	register/soc/system_reg.h:367,502  SYSTEM_PERIP_RST_EN0 +0x20, RMT_RST b9
//	register/soc/rmt_reg.h             channel/conf/status/int offsets
//	register/soc/rmt_struct.h          field positions (cited per field)
//	include/soc/soc_caps.h:259         SOC_RMT_MEM_WORDS_PER_CHANNEL = 48
//	include/soc/gpio_sig_map.h:157-164 RMT_SIG_IN0..3 / OUT0..3 = 81..84
//	include/soc/gpio_pins.h:13,14      GPIO_MATRIX_CONST_ONE=0x38, ZERO=0x3C
package rmt

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

const (
	rmtBase    uintptr = 0x60016000
	rmtMemBase uintptr = 0x60016800

	// Channel register layout (rmt_reg.h, rmt_struct.h rmt_dev_t):
	// CHnCONF0 0x20+4n (n=0..3 TX), CHmCONF0/1 0x30+8m (m=0..3 = channels
	// 4..7 RX), CHnSTATUS 0x50+4n (n=0..7), INT_RAW 0x70, INT_CLR 0x7c,
	// SYS_CONF 0xc0, REF_CNT_RST 0xc8.
	rmtRegTxConf0Base uintptr = 0x20
	rmtRegRxConf0Base uintptr = 0x30
	rmtRxConfStride   uintptr = 0x08
	rmtRegChStatus    uintptr = 0x50
	rmtRegIntRaw      uintptr = 0x70
	rmtRegIntClr      uintptr = 0x7C
	rmtRegSysConf     uintptr = 0xC0
	rmtRegRefCntRst   uintptr = 0xC8

	// TX CHnCONF0 fields (rmt_struct.h chnconf0): tx_start b0, mem_rd_rst
	// b1, apb_mem_rst b2, tx_conti b3, mem_tx_wrap b4, idle_out_lv b5,
	// idle_out_en b6, tx_stop b7, div_cnt [15:8], mem_size [19:16],
	// carrier_en b21, conf_update b24.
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

	// RX CHmCONF0 fields (rmt_struct.h chmconf0): div_cnt [7:0],
	// idle_thres [22:8], mem_size [27:24], carrier_en b28.
	rmtRxDivMsk     uint32 = 0xFF
	rmtRxIdleSh     uint   = 8
	rmtRxIdleMsk    uint32 = 0x7FFF << 8
	rmtRxMemSizeSh  uint   = 24
	rmtRxMemSizeMsk uint32 = 0xF << 24
	rmtRxCarrierEn  uint32 = 1 << 28

	// RX CHmCONF1 fields (rmt_struct.h chmconf1): rx_en b0, mem_wr_rst b1,
	// apb_mem_rst b2, mem_owner b3 (1=HW/Receiver), rx_filter_en b4,
	// rx_filter_thres [12:5], wrap b13, conf_update b15.
	rmtRxEn         uint32 = 1 << 0
	rmtRxMemWrRst   uint32 = 1 << 1
	rmtRxApbMemRst  uint32 = 1 << 2
	rmtRxMemOwnerHw uint32 = 1 << 3
	rmtRxFilterEn   uint32 = 1 << 4
	rmtRxWrap       uint32 = 1 << 13
	rmtRxConfUpdate uint32 = 1 << 15

	// Interrupt bits (rmt_reg.h INT_RAW): TX_END ch 0..3 at b0..3, RX_END
	// rx0..3 at b16..19.
	rmtIntTxEndBase uint = 0
	rmtIntRxEndBase uint = 16

	// SYS_CONF (+0xc0, rmt_struct.h sys_conf): apb_fifo_mask b0,
	// mem_clk_force_on b1, mem_force_pd b2, mem_force_pu b3, sclk_div_num
	// [11:4], sclk_div_a [17:12], sclk_div_b [23:18], sclk_sel [25:24],
	// sclk_active b26, clk_en b31.
	rmtSysApbFifoMask   uint32 = 1 << 0
	rmtSysMemClkForceOn uint32 = 1 << 1
	rmtSysMemForcePd    uint32 = 1 << 2
	rmtSysMemForcePu    uint32 = 1 << 3
	rmtSysSclkDivNumSh  uint   = 4
	rmtSysSclkDivNumMsk uint32 = 0xFF << 4
	rmtSysSclkDivASh    uint   = 12
	rmtSysSclkDivAMsk   uint32 = 0x3F << 12
	rmtSysSclkDivBSh    uint   = 18
	rmtSysSclkDivBMsk   uint32 = 0x3F << 18
	rmtSysSclkSelSh     uint   = 24
	rmtSysSclkSelMsk    uint32 = 0x3 << 24
	rmtSysSclkSelXtal   uint32 = 3 // RMT_CLK_SRC_XTAL
	rmtSysSclkActive    uint32 = 1 << 26
	rmtSysClkEn         uint32 = 1 << 31

	// SYSTEM clock/reset gate (system_reg.h:105,228,367,502).
	sysBase        uintptr = 0x600C0000
	sysPeripClkEn0 uintptr = 0x18
	sysPeripRstEn0 uintptr = 0x20
	sysRmtClkEn    uint32  = 1 << 9
	sysRmtRst      uint32  = 1 << 9

	// GPIO matrix routing (gpio_reg.h; io_mux_reg.h; gpio_pins.h).
	gpioBase            uintptr = 0x60004000
	ioMuxBase           uintptr = 0x60009000
	ioMuxFirstOffset    uintptr = 0x04 // GPIO0_U at IO_MUX+0x04 on the S3
	ioMuxStride         uintptr = 4
	ioMuxFunIE          uint32  = 1 << 9
	ioMuxMcuSelMsk      uint32  = 0x7 << 12
	ioMuxMcuSelGpio     uint32  = 1 << 12
	gpioFuncOutSelOff   uintptr = 0x554
	gpioFuncInSelOff    uintptr = 0x154
	gpioFuncInSelMsk    uint32  = 0x3F
	gpioFuncInInv       uint32  = 1 << 6
	gpioFuncInMatrixSel uint32  = 1 << 7
	gpioConstHigh       uint32  = 0x38
	gpioConstLow        uint32  = 0x3C

	// Signal indices (gpio_sig_map.h:157-164).
	rmtSigIn0  uint32 = 81
	rmtSigOut0 uint32 = 81

	rmtPinCount   = 49
	rmtPinGapMask = uint64(1)<<22 | uint64(1)<<23 | uint64(1)<<24 | uint64(1)<<25

	// rmtRxIdleThres is the receiver's idle threshold in ticks (100 us at
	// 10 MHz), short enough for a responsive blocking Receive.
	rmtRxIdleThres uint32 = 1000
)

// bmChipInitGroup brings the S3 RMT group up: bus clock gate on, module
// reset pulse, memory power domain forced on, group clock XTAL / 4 = 10 MHz,
// direct APB memory access and the register clock forced on.
func bmChipInitGroup() {
	mmio.Set32(sysBase+sysPeripClkEn0, sysRmtClkEn)
	mmio.Set32(sysBase+sysPeripRstEn0, sysRmtRst)
	mmio.Clear32(sysBase+sysPeripRstEn0, sysRmtRst)
	// SYS_CONF: memory forced on, direct APB memory access, group clock
	// XTAL / 4 (div_num field = 4-1 = 3, a=0, b=1), clock active, core on.
	sc := mmio.Read32(rmtBase + rmtRegSysConf)
	sc &^= rmtSysSclkDivNumMsk | rmtSysSclkDivAMsk | rmtSysSclkDivBMsk | rmtSysSclkSelMsk
	sc |= rmtSysApbFifoMask | rmtSysMemClkForceOn | rmtSysMemForcePu | rmtSysClkEn |
		rmtSysSclkActive | (rmtSysSclkSelXtal << rmtSysSclkSelSh) |
		(uint32(3) << rmtSysSclkDivNumSh) |
		(uint32(0) << rmtSysSclkDivASh) |
		(uint32(1) << rmtSysSclkDivBSh)
	sc &^= rmtSysMemForcePd
	mmio.Write32(rmtBase+rmtRegSysConf, sc)
}

// bmRmtRxMemBase returns the RMT memory window base for a public RX channel.
// S3 maps RX0..RX3 (4..7) to hardware channels 4..7.
func bmRmtRxMemBase(ch int32) uintptr {
	return rmtMemBase + uintptr(ch-int32(RX0)+4)*MaxSymbols*4
}
