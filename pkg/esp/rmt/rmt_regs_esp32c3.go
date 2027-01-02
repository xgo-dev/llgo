//go:build esp32c3

// Register facts the baremetal RMT backend needs for the ESP32-C3. Every
// value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths relative to
// components/soc/esp32c3/), with the line it comes from.
//
//	register/soc/reg_base.h:32         DR_REG_RMT_BASE 0x60016000
//	ld/esp32c3.peripherals.ld:21       RMTMEM 0x60016400 (base + 0x400)
//	register/soc/reg_base.h:6          DR_REG_SYSTEM_BASE 0x600C0000
//	register/soc/system_reg.h:76,211   SYSTEM_PERIP_CLK_EN0 +0x10, RMT_CLK_EN b9
//	register/soc/system_reg.h:320,455  SYSTEM_PERIP_RST_EN0 +0x18, RMT_RST b9
//	register/soc/rmt_reg.h             channel/conf/status/int offsets
//	register/soc/rmt_struct.h          field positions (cited per field)
//	include/soc/soc_caps.h:237         SOC_RMT_MEM_WORDS_PER_CHANNEL = 48
//	include/soc/gpio_sig_map.h:83-86   RMT_SIG_IN0/1 and OUT0/1 = 51, 52
//	include/soc/gpio_pins.h:13,14      GPIO_MATRIX_CONST_ONE=0x1E, ZERO=0x1F
//	esp_hal_rmt/esp32c3/include/hal/rmt_ll.h  RMT_LL_CHANS_PER_INST = 4,
//	                                    TX candidates 0..1, RX candidates 0..1
package rmt

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

const (
	rmtBase    uintptr = 0x60016000
	rmtMemBase uintptr = 0x60016400

	// Channel register layout (rmt_struct.h rmt_dev_t; the C3 is the legacy
	// 4-channel controller): tx_conf[2] 0x10+4n (n=0..1), rx_conf[2] conf0
	// 0x18+8m / conf1 0x1c+8m (m=0..1 = hardware channels 2,3), tx_status[2]
	// 0x28+4n, rx_status[2] 0x30+4m, INT_RAW 0x38, INT_CLR 0x44, SYS_CONF
	// 0x68, REF_CNT_RST 0x70.
	rmtRegTxConf0Base uintptr = 0x10
	rmtRegRxConf0Base uintptr = 0x18
	rmtRxConfStride   uintptr = 0x08
	rmtRegTxStatus    uintptr = 0x28
	rmtRegRxStatus    uintptr = 0x30
	rmtRegIntRaw      uintptr = 0x38
	rmtRegIntClr      uintptr = 0x44
	rmtRegSysConf     uintptr = 0x68
	rmtRegRefCntRst   uintptr = 0x70

	// TX CONF0 fields (rmt_struct.h tx_conf): tx_start b0, mem_rd_rst b1,
	// mem_rst b2, tx_conti b3, mem_tx_wrap b4, idle_out_lv b5, idle_out_en
	// b6, tx_stop b7, div_cnt [15:8], mem_size [18:16] (3 bits on the C3),
	// carrier_eff_en b19, carrier_en b21, carrier_out_lv b22, afifo_rst b23,
	// conf_update b24.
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
	rmtTxMemSizeMsk uint32 = 0x7 << 16
	rmtTxCarrierEn  uint32 = 1 << 21
	rmtTxConfUpdate uint32 = 1 << 24

	// RX CONF0 fields (rmt_struct.h rx_conf[].conf0): div_cnt [7:0],
	// idle_thres [22:8], mem_size [25:23] (3 bits), carrier_en b28,
	// carrier_out_lv b29.
	rmtRxDivMsk     uint32 = 0xFF
	rmtRxIdleSh     uint   = 8
	rmtRxIdleMsk    uint32 = 0x7FFF << 8
	rmtRxMemSizeSh  uint   = 23
	rmtRxMemSizeMsk uint32 = 0x7 << 23
	rmtRxCarrierEn  uint32 = 1 << 28

	// RX CONF1 fields (rmt_struct.h rx_conf[].conf1): rx_en b0, mem_wr_rst
	// b1, mem_rst b2, mem_owner b3 (1=HW/Receiver), rx_filter_en b4,
	// rx_filter_thres [12:5], mem_rx_wrap_en b13, afifo_rst b14,
	// conf_update b15.
	rmtRxEn         uint32 = 1 << 0
	rmtRxMemWrRst   uint32 = 1 << 1
	rmtRxApbMemRst  uint32 = 1 << 2
	rmtRxMemOwnerHw uint32 = 1 << 3
	rmtRxFilterEn   uint32 = 1 << 4
	rmtRxWrap       uint32 = 1 << 13
	rmtRxConfUpdate uint32 = 1 << 15

	// Interrupt bits (rmt_struct.h int_raw): ch0/ch1 TX_END at b0/b1,
	// ch2/ch3 RX_END at b2/b3.
	rmtIntTxEndBase uint = 0
	rmtIntRxEndBase uint = 2

	// SYS_CONF (+0x68, rmt_struct.h sys_conf): fifo_mask b0,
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

	// SYSTEM clock/reset gate (system_reg.h:76,211,320,455).
	sysBase        uintptr = 0x600C0000
	sysPeripClkEn0 uintptr = 0x10
	sysPeripRstEn0 uintptr = 0x18
	sysRmtClkEn    uint32  = 1 << 9
	sysRmtRst      uint32  = 1 << 9

	// GPIO matrix routing (gpio_reg.h:90,1322,3882; io_mux_reg.h:163;
	// gpio_pins.h:13,14).
	gpioBase            uintptr = 0x60004000
	ioMuxBase           uintptr = 0x60009000
	ioMuxFirstOffset    uintptr = 0x04 // GPIO0_U at IO_MUX+0x04
	ioMuxStride         uintptr = 4
	ioMuxFunIE          uint32  = 1 << 9
	ioMuxMcuSelMsk      uint32  = 0x7 << 12
	ioMuxMcuSelGpio     uint32  = 1 << 12
	gpioFuncOutSelOff   uintptr = 0x554
	gpioFuncInSelOff    uintptr = 0x154
	gpioFuncInSelMsk    uint32  = 0x1F
	gpioFuncInInv       uint32  = 1 << 5
	gpioFuncInMatrixSel uint32  = 1 << 6
	gpioConstHigh       uint32  = 0x1E
	gpioConstLow        uint32  = 0x1F

	// Signal indices (gpio_sig_map.h:83-86): the C3 has two TX and two RX
	// matrix signals, 51 and 52.
	rmtSigIn0  uint32 = 51
	rmtSigOut0 uint32 = 51

	rmtPinCount   = 22
	rmtPinGapMask = 0

	// rmtRxIdleThres is the receiver's idle threshold in ticks (100 us at
	// 10 MHz), short enough for a responsive blocking Receive.
	rmtRxIdleThres uint32 = 1000

	// The C3 has four RMT channels: two TX (0,1) and two RX (2,3)
	// (rmt_ll.h RMT_LL_CHANS_PER_INST = 4, TX/RX candidates 2 each).
	rmtTxChannelCount = 2
	rmtRxChannelCount = 2
)

// bmChipInitGroup brings the C3 RMT group up: bus clock gate on, module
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
// C3 maps RX0/RX1 (4/5) to hardware channels 2/3.
func bmRmtRxMemBase(ch int32) uintptr {
	return rmtMemBase + uintptr(ch-int32(RX0)+2)*MaxSymbols*4
}
