//go:build esp32s3

// Register facts the baremetal SPI backend needs for the ESP32-S3. Every
// value is transcribed from the ESP-IDF SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:38           DR_REG_SPI2_BASE 0x60024000
//	include/soc/soc.h:35                 REG_SPI_BASE(i) = DR_REG_SPI2_BASE + (i-2)*0x1000
//	register/soc/reg_base.h:59           DR_REG_SYSTEM_BASE = 0x600c0000
//	register/soc/system_reg.h:105,367    SYSTEM_PERIP_CLK_EN0 0x18, RST_EN0 0x20
//	register/soc/system_reg.h:258,518    SYSTEM_SPI2_CLK_EN / _RST = bit 6
//	register/soc/spi_reg.h:1713          SPI_CLK_GATE_REG 0xe8
//	register/soc/reg_base.h:9,18         IO_MUX 0x60009000, GPIO 0x60004000
//	include/soc/clk_tree_defs.h:362      SPI_CLK_SRC_DEFAULT = APB 80 MHz
//	include/soc/gpio_sig_map.h:185-204   FSPICLK 101, FSPIQ 102, FSPID 103, FSPICS0 110
package spi

const (
	// spi2Base is the SPI2_HOST (GPSPI2) register window, the one
	// general-purpose master (reg_base.h:38; SPI1_HOST is the flash
	// controller).
	spi2Base uintptr = 0x60024000

	// Register offsets within the GPSPI2 block (spi_reg.h; the *REG(i)
	// macros with i=2 resolve to DR_REG_SPI2_BASE + offset).
	spiRegCmd     uintptr = 0x00 // SPI_CMD_REG
	spiRegClock   uintptr = 0x0C // SPI_CLOCK_REG
	spiRegUser    uintptr = 0x10 // SPI_USER_REG
	spiRegUser1   uintptr = 0x14 // SPI_USER1_REG
	spiRegMsDlen  uintptr = 0x1C // SPI_MS_DLEN_REG
	spiRegMisc    uintptr = 0x20 // SPI_MISC_REG
	spiRegDinMode uintptr = 0x24 // SPI_DIN_MODE_REG
	spiRegDmaConf uintptr = 0x30 // SPI_DMA_CONF_REG
	spiRegIntClr  uintptr = 0x38 // SPI_DMA_INT_CLR_REG
	spiRegIntRaw  uintptr = 0x3C // SPI_DMA_INT_RAW_REG
	spiRegW0      uintptr = 0x98 // SPI_W0_REG .. W15, the CPU FIFO
	spiRegClkGate uintptr = 0xE8 // SPI_CLK_GATE_REG (spi_reg.h:1713)

	// CMD fields (spi_reg.h SPI_CMD_REG).
	spiCmdUpdate uint32 = 1 << 23
	spiCmdUsr    uint32 = 1 << 24

	// CLOCK fields (spi_reg.h SPI_CLOCK_REG; spi_struct.h spi_clock_reg_t):
	// clkcnt_l [5:0], clkcnt_h [11:6], clkcnt_n [17:12], clkdiv_pre [21:18],
	// clk_equ_sysclk bit 31.
	spiClkCntLShift          = 0
	spiClkCntHShift          = 6
	spiClkCntNShift          = 12
	spiClkDivPreShift        = 18
	spiClkCntLMask    uint32 = 0x3F
	spiClkCntHMask    uint32 = 0x3F
	spiClkCntNMask    uint32 = 0x3F
	spiClkDivPreMask  uint32 = 0x0F

	// USER fields (spi_reg.h SPI_USER_REG): doutdin b0, cs_hold b6,
	// cs_setup b7, ck_out_edge b9, sio b17, miso/mosi_highpart b24/25,
	// usr_mosi b27, usr_miso b28.
	spiUserDoutdin     uint32 = 1 << 0
	spiUserCsHold      uint32 = 1 << 6
	spiUserCsSetup     uint32 = 1 << 7
	spiUserCkOutEdge   uint32 = 1 << 9
	spiUserSio         uint32 = 1 << 17
	spiUserMisoHighpar uint32 = 1 << 24
	spiUserMosiHighpar uint32 = 1 << 25
	spiUserMosi        uint32 = 1 << 27
	spiUserMiso        uint32 = 1 << 28

	// USER1 fields (spi_struct.h spi_user1_reg_t).
	spiUser1MstWfullErr uint32 = 1 << 16
	spiUser1CsSetupMsk  uint32 = 0x1F << 17 // cs_setup_time [21:17]
	spiUser1CsHoldMsk   uint32 = 0x1F << 22 // cs_hold_time [26:22]

	// MISC fields (spi_struct.h spi_misc_reg_t): cs0..cs5_dis [5:0],
	// ck_dis b6, ck_idle_edge b29, cs_keep_active b30.
	spiMiscCsAllDis     uint32 = 0x3F
	spiMiscCkDis        uint32 = 1 << 6
	spiMiscCkIdleEdge   uint32 = 1 << 29
	spiMiscCsKeepActive uint32 = 1 << 30

	// DMA_CONF fields: the two reset bits pulse the CPU-side buffer FIFOs
	// (spi_reg.h:756-761), and the DMA enables/EOF bit stay clear on the
	// CPU-FIFO path (rx_eof_en b21, dma_rx_ena b27, dma_tx_ena b28).
	spiDmaConfRxAfiforst  uint32 = 1 << 29
	spiDmaConfBufAfiforst uint32 = 1 << 30
	spiDmaConfDisableMask uint32 = 1<<21 | 1<<27 | 1<<28

	// DMA_INT_RAW / DMA_INT_CLR bit 12: trans_done (spi_reg.h:1142).
	spiIntTransDone uint32 = 1 << 12

	// CLK_GATE fields (spi_reg.h:1713-1734): clk_en b0, mst_clk_active b1,
	// mst_clk_sel b2 (1 = PLL_CLK_80M/APB, 0 = XTAL).
	spiClkGateClkEn        uint32 = 1 << 0
	spiClkGateMstClkActive uint32 = 1 << 1
	spiClkGateMstClkSel    uint32 = 1 << 2

	// SYSTEM block: SPI2 bus clock and reset are both bit 6 of
	// SYSTEM_PERIP_CLK_EN0 / RST_EN0 (system_reg.h:105,258,367,518).
	systemBaseSPI     uintptr = 0x600c0000
	systemPeripClkEn0 uintptr = 0x18
	systemPeripRstEn0 uintptr = 0x20
	systemSPI2ClkEn   uint32  = 1 << 6
	systemSPI2RstBit  uint32  = 1 << 6

	// The SPI source clock is APB (SPI_CLK_SRC_DEFAULT = SOC_MOD_CLK_APB,
	// clk_tree_defs.h:362): 80 MHz, no HP_SYS_CLKRST pre-divider.
	spiSourceHzAPB uint32 = 80_000_000

	// GPIO block routing (reg_base.h:9,18; gpio_reg.h:61,69,77,93,
	// gpio_reg.h:2669,7789; soc/gpio_sig_map.h:185-204).
	spiGpioBase      uintptr = 0x60004000
	spiIoMuxBase     uintptr = 0x60009000
	spiIoMuxFirstOff uintptr = 0x04
	spiGpioEnW1TS    uintptr = 0x24  // GPIO_ENABLE_W1TS_REG (gpio_reg.h:117)
	spiGpioEnW1TC    uintptr = 0x28  // GPIO_ENABLE_W1TC_REG (gpio_reg.h:125)
	spiGpioEnW1TS1   uintptr = 0x30  // GPIO_ENABLE1_W1TS_REG (gpio_reg.h:141)
	spiGpioEnW1TC1   uintptr = 0x34  // GPIO_ENABLE1_W1TC_REG (gpio_reg.h:149)
	spiGpioOutSel    uintptr = 0x554 // GPIO_FUNC0_OUT_SEL_CFG_REG (gpio_reg.h:7789)
	spiGpioInSel     uintptr = 0x154 // GPIO_FUNC0_IN_SEL_CFG_REG (gpio_reg.h:2669)
	spiOutSelMask    uint32  = 0x1FF
	spiInSelMask     uint32  = 0x3F
	spiSigInSelB     uint32  = 1 << 7
	spiOutSelReset   uint32  = 0x100
	spiInSelReset    uint32  = 0
	spiIoMuxFunPD    uint32  = 1 << 7
	spiIoMuxFunPU    uint32  = 1 << 8
	spiIoMuxFunIE    uint32  = 1 << 9
	spiIoMuxMcuSel   uint32  = 0x7 << 12
	spiIoMuxFuncGPIO uint32  = 1

	// SPI2 GPIO-matrix signal indices (gpio_sig_map.h:185-204):
	// FSPICLK 101, FSPIQ (MISO in) 102, FSPID (MOSI out) 103, FSPICS0 110.
	spiSigCK uint32 = 101
	spiSigQ  uint32 = 102
	spiSigD  uint32 = 103
	spiSigCS uint32 = 110

	// spiFifoBytes is the CPU-FIFO capacity: SOC_SPI_MAXIMUM_BUFFER_SIZE 64
	// (soc_caps.h:294), i.e. W0..W15.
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

// spiActualFreqKHzChip reports the frequency the S3 CLOCK register image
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

// spiPinOK reports whether pin can carry an SPI signal on this chip: pads
// 0..48 minus the four holes at 22..25.
func spiPinOK(pin int32) bool {
	if pin < 0 || pin >= 49 {
		return false
	}
	switch pin {
	case 22, 23, 24, 25:
		return false
	}
	return true
}
