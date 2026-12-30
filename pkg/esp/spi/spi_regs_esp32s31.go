//go:build esp32s31

// Register facts the baremetal SPI backend needs for the ESP32-S31. Every
// value is transcribed from the ESP-IDF SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:36           DR_REG_GPSPI2_BASE 0x2038F000
//	register/soc/spi_reg.h:13            REG_SPI_BASE(i) = DR_REG_GPSPI2_BASE + (i-2)*0x1000
//	register/soc/reg_base.h:79           DR_REG_HP_SYS_CLKRST_BASE = 0x20587000
//	register/soc/hp_sys_clkrst_reg.h:1120  HP_SYS_CLKRST_GPSPI2_CTRL0_REG +0x6c
//	register/soc/reg_base.h:73,74        IO_MUX 0x20582000, GPIO 0x20583000
//	register/soc/gpio_reg.h:6326,15803   FUNC0_IN_SEL_CFG 0x2f4, FUNC0_OUT_SEL_CFG 0xaf4
//	include/soc/gpio_sig_map.h:119-124,137-138  SPI2 CK 53, Q (MISO) 54, D (MOSI) 55, CS 62
package spi

const (
	// spi2Base is the SPI2_HOST (GPSPI2) register window, the one
	// general-purpose master (reg_base.h:36; SPI1_HOST is the flash
	// controller).
	spi2Base uintptr = 0x2038F000

	// Register offsets within the GPSPI2 block (spi_reg.h; the *REG(i)
	// macros with i=2 resolve to DR_REG_GPSPI2_BASE + offset).
	spiRegCmd     uintptr = 0x00 // spi_reg.h:18   SPI_CMD_REG
	spiRegClock   uintptr = 0x0C // spi_reg.h:192  SPI_CLOCK_REG
	spiRegUser    uintptr = 0x10 // spi_reg.h:247  SPI_USER_REG
	spiRegUser1   uintptr = 0x14 // spi_reg.h:418  SPI_USER1_REG
	spiRegMsDlen  uintptr = 0x1C // spi_reg.h:493  SPI_MS_DLEN_REG
	spiRegMisc    uintptr = 0x20 // spi_reg.h:508  SPI_MISC_REG
	spiRegDinMode uintptr = 0x24 // spi_reg.h:649  SPI_DIN_MODE_REG
	spiRegDmaConf uintptr = 0x30 // spi_reg.h:889  SPI_DMA_CONF_REG
	spiRegIntClr  uintptr = 0x38 // spi_reg.h:1133 SPI_DMA_INT_CLR_REG
	spiRegIntRaw  uintptr = 0x3C // spi_reg.h:1285 SPI_DMA_INT_RAW_REG
	spiRegW0      uintptr = 0x98 // spi_reg.h:1763 SPI_W0_REG .. W15, the CPU FIFO

	// CMD fields (spi_reg.h SPI_CMD_REG).
	spiCmdUpdate uint32 = 1 << 23
	spiCmdUsr    uint32 = 1 << 24

	// CLOCK fields (spi_reg.h SPI_CLOCK_REG; spi_struct.h
	// spi_clock_reg_t). clkcnt_l [5:0], clkcnt_h [11:6], clkcnt_n [17:12],
	// clkdiv_pre [21:18], clk_edge_sel bit 22, clk_equ_sysclk bit 31.
	// SPI_LL_MAX_PRE_DIV_NUM = SPI_CLKDIV_PRE+1 = 16 (spi_ll.h:49).
	spiClkCntLShift          = 0
	spiClkCntHShift          = 6
	spiClkCntNShift          = 12
	spiClkDivPreShift        = 18
	spiClkCntLMask    uint32 = 0x3F
	spiClkCntHMask    uint32 = 0x3F
	spiClkCntNMask    uint32 = 0x3F
	spiClkDivPreMask  uint32 = 0x0F

	// USER fields (spi_reg.h SPI_USER_REG; spi_struct.h spi_user_reg_t).
	spiUserDoutdin     uint32 = 1 << 0  // full duplex: MISO sampled while MOSI clocks
	spiUserCsHold      uint32 = 1 << 5  // hold CS after the transaction
	spiUserCsSetup     uint32 = 1 << 6  // setup CS before the first clock
	spiUserCkOutEdge   uint32 = 1 << 9  // CPHA 1 when set (mode 1/2)
	spiUserSio         uint32 = 1 << 15 // three-wire SIO mode
	spiUserMisoHighpar uint32 = 1 << 24
	spiUserMosiHighpar uint32 = 1 << 25
	spiUserMosi        uint32 = 1 << 27
	spiUserMiso        uint32 = 1 << 28

	// USER1 fields (spi_struct.h spi_user1_reg_t).
	spiUser1MstWfullErr uint32 = 1 << 16
	spiUser1CsSetupMsk  uint32 = 0x1F << 17 // cs_setup_time [21:17]
	spiUser1CsHoldMsk   uint32 = 0x1F << 22 // cs_hold_time [26:22]

	// MISC fields (spi_struct.h spi_misc_reg_t).
	spiMiscCsAllDis     uint32 = 0x3F // cs0_dis .. cs5_dis
	spiMiscCkDis        uint32 = 1 << 6
	spiMiscCkIdleEdge   uint32 = 1 << 30 // CPOL 1 when set (mode 2/3)
	spiMiscCsKeepActive uint32 = 1 << 31 // keep CS asserted after the transaction

	// DMA_CONF fields (spi_struct.h spi_dma_conf_reg_t). The CPU-FIFO path
	// keeps both DMA enables clear; the two reset bits pulse the CPU-side
	// buffer FIFOs (spi_ll_cpu_tx/rx_fifo_reset, spi_ll.h:428-441).
	spiDmaConfRxAfiforst  uint32 = 1 << 30
	spiDmaConfBufAfiforst uint32 = 1 << 31
	// The bits cleared in DMA_CONF at init so the CPU-FIFO path owns the
	// controller (the DMA enables and rx EOF mode are off).
	spiDmaConfDisableMask uint32 = 1<<21 | 1<<28 | 1<<29

	// DMA_INT_RAW / DMA_INT_CLR bit 12: trans_done_int_raw / _int_clr
	// (spi_struct.h spi_dma_int_raw_reg_t; the completion flag polled by
	// spi_ll_usr_is_done, spi_ll.h:339).
	spiIntTransDone uint32 = 1 << 12

	// HP_SYS_CLKRST (reg_base.h:79) GPSPI2_CTRL0 (hp_sys_clkrst_reg.h:1120),
	// the clock-tree bits spi_ll.h drives (spi_ll.h:113-246):
	// sys_clk_en b0, apb_clk_en b1 (both reset high), rst_en b2 (pulse),
	// clk_src_sel [5:4] (2 = BBPLL, spi_ll_set_clk_source spi_ll.h:199),
	// hs_clk_en b6, hs_clk_div_num [14:7], mst_clk_div_num [22:15],
	// mst_clk_en b23.
	hpClkrstBase        uintptr = 0x20587000
	hpClkrstGpspi2Ctrl0 uintptr = 0x6C
	hpGpspi2SysClkEn    uint32  = 1 << 0
	hpGpspi2ApbClkEn    uint32  = 1 << 1
	hpGpspi2RstEn       uint32  = 1 << 2
	hpGpspi2ClkSrcBBPLL uint32  = 2 << 4 // reg_gpspi2_clk_src_sel = 2
	hpGpspi2HsClkEn     uint32  = 1 << 6
	hpGpspi2HsDivShift          = 7 // reg_gpspi2_hs_clk_div_num [14:7]
	hpGpspi2HsDivMask   uint32  = 0xFF << 7
	hpGpspi2MstDivShift         = 15 // reg_gpspi2_mst_clk_div_num [22:15]
	hpGpspi2MstDivMask  uint32  = 0xFF << 15
	hpGpspi2MstClkEn    uint32  = 1 << 23

	// GPIO block routing, shared constants with the gpio and i2c backends
	// (reg_base.h:73,74; gpio_reg.h:15803 FUNC0_OUT_SEL_CFG 0xaf4, OUT_SEL
	// [8:0]; gpio_reg.h:6326 FUNC0_IN_SEL_CFG 0x2f4, IN_SEL [7:0],
	// SIG_IN_SEL bit 9; GPIO_ENABLE_W1TS/W1TC gpio_reg.h:201,218;
	// io_mux_reg.h:42-65 FUN_PD b7, FUN_PU b8, FUN_IE b9, MCU_SEL [14:12],
	// PIN_FUNC_GPIO = 1 at io_mux_reg.h:140; IO_MUX pad stride 4 bytes from
	// io_mux_reg.h:148). Only MISO needs the input path; the three output
	// pins also need the pad output enable, which the matrix OUT_SEL alone
	// does not give (GPIO_ENABLE_W1TS does).
	spiGpioBase      uintptr = 0x20583000
	spiIoMuxBase     uintptr = 0x20582000
	spiIoMuxFirstOff uintptr = 0x00
	spiGpioEnW1TS    uintptr = 0x38  // gpio_reg.h:201
	spiGpioEnW1TC    uintptr = 0x3C  // gpio_reg.h:218
	spiGpioEnW1TS1   uintptr = 0x44  // gpio_reg.h:250 GPIO_ENABLE1_W1TS_REG
	spiGpioEnW1TC1   uintptr = 0x48  // gpio_reg.h:267 GPIO_ENABLE1_W1TC_REG
	spiGpioOutSel    uintptr = 0xAF4 // gpio_reg.h:15803
	spiGpioInSel     uintptr = 0x2F4 // gpio_reg.h:6326
	spiOutSelReset   uint32  = 0x100
	spiInSelReset    uint32  = 0x80
	spiOutSelMask    uint32  = 0x1FF
	spiInSelMask     uint32  = 0xFF
	spiSigInSelB     uint32  = 1 << 9
	spiIoMuxFunPD    uint32  = 1 << 7
	spiIoMuxFunPU    uint32  = 1 << 8
	spiIoMuxFunIE    uint32  = 1 << 9
	spiIoMuxMcuSel   uint32  = 0x7 << 12
	spiIoMuxFuncGPIO uint32  = 1

	// SPI2 GPIO-matrix signal indices (gpio_sig_map.h:119-124,137-138):
	// clock 53, Q (MISO in) 54, D (MOSI out) 55, CS0 62.
	spiSigCK uint32 = 53
	spiSigQ  uint32 = 54
	spiSigD  uint32 = 55
	spiSigCS uint32 = 62

	// spiFifoBytes is the CPU-FIFO capacity: SOC_SPI_MAXIMUM_BUFFER_SIZE 64
	// (soc_caps.h:343), i.e. W0..W15 (16 words, SPI_LL_CPU_MAX_BIT_LEN =
	// 16*32, spi_ll.h:47).
	spiFifoBytes = 64
)

// spiReg is the register window the SPI2 clock helpers drive: the baremetal
// backend binds it to pkg/esp/internal/mmio, host tests bind a word map.
type spiReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

// spiClockInit brings the S31 GPSPI2 clock up: BBPLL 480 MHz source with the
// HP_SYS_CLKRST pre-divider, a module reset pulse, and the CLOCK divider.
func spiClockInit(reg spiReg, hz uint32) {
	clk := hpClkrstBase + hpClkrstGpspi2Ctrl0
	pre := spiPreDiv(hz)
	v := reg.read(clk)
	v &^= hpGpspi2HsDivMask | hpGpspi2MstDivMask | 3<<4
	v |= hpGpspi2SysClkEn | hpGpspi2ApbClkEn | hpGpspi2ClkSrcBBPLL |
		hpGpspi2HsClkEn | hpGpspi2MstClkEn |
		((pre-1)&0xFF)<<uint(hpGpspi2HsDivShift) // mst div stays 0
	reg.write(clk, v)
	reg.set(clk, hpGpspi2RstEn)
	reg.clear(clk, hpGpspi2RstEn)
	reg.write(spi2Base+spiRegClock, spiClockReg(spiSourceHz/pre, hz))
}

// spiClockSet reprograms the pre-divider and the CLOCK divider for hz.
func spiClockSet(reg spiReg, hz uint32) {
	clk := hpClkrstBase + hpClkrstGpspi2Ctrl0
	pre := spiPreDiv(hz)
	v := reg.read(clk)
	v &^= hpGpspi2HsDivMask
	v |= ((pre - 1) & 0xFF) << uint(hpGpspi2HsDivShift)
	reg.write(clk, v)
	reg.write(spi2Base+spiRegClock, spiClockReg(spiSourceHz/pre, hz))
}

// spiBusReset pulses the GPSPI2 module reset in HP_SYS_CLKRST.
func spiBusReset(reg spiReg) {
	clk := hpClkrstBase + hpClkrstGpspi2Ctrl0
	reg.set(clk, hpGpspi2RstEn)
	reg.clear(clk, hpGpspi2RstEn)
}

// spiActualFreqKHzChip reports the frequency the CLOCK register image
// produces, in kHz.
func spiActualFreqKHzChip(hz uint32) int32 { return spiActualFreqKHz(hz) }

// spiPinOK reports whether pin can carry an SPI signal on this chip: pads
// 0..61 minus the two holes at 29 and 41.
func spiPinOK(pin int32) bool {
	return pin >= 0 && pin < 62 && pin != 29 && pin != 41
}
