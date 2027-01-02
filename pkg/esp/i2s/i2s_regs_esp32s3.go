//go:build esp32s3

// Register facts and chip hooks the shared baremetal I2S backend needs for
// the ESP32-S3. Every value is transcribed from the ESP-IDF v6.1.1 headers
// (paths relative to components/), with the line it comes from.
//
//	soc/esp32s3/register/soc/reg_base.h:21,18,9  I2S 0x6000F000, SYSTEM, GPIO, IO_MUX
//	soc/esp32s3/register/soc/i2s_reg.h:14        REG_I2S_BASE(i) = base + i*0x1E000
//	soc/esp32s3/register/soc/i2s_reg.h           register offsets (cited per constant)
//	soc/esp32s3/register/soc/i2s_struct.h        the field positions
//	soc/esp32s3/include/soc/gpio_sig_map.h:49-71 the I2S matrix signal ids
//	esp_hal_i2s/esp32s3/i2s_periph.c             which signal each direction uses
//	esp_hal_i2s/esp32s3/include/hal/i2s_ll.h     clock/slot/start sequences
//	soc/esp32s3/register/soc/system_reg.h        the SYSTEM clock/reset gates
package i2s

const (
	// i2sBase/i2sStride: the two controllers sit 0x1E000 apart
	// (reg_base.h:21, i2s_reg.h:14).
	i2sBase   uintptr = 0x6000F000
	i2sStride uintptr = 0x1E000

	// Register offsets (i2s_reg.h).
	i2sRegRxConf   uintptr = 0x20 // I2S_RX_CONF_REG
	i2sRegTxConf   uintptr = 0x24 // I2S_TX_CONF_REG
	i2sRegRxConf1  uintptr = 0x28 // I2S_RX_CONF1_REG
	i2sRegTxConf1  uintptr = 0x2C // I2S_TX_CONF1_REG
	i2sRegRxClkm   uintptr = 0x30 // I2S_RX_CLKM_CONF_REG
	i2sRegTxClkm   uintptr = 0x34 // I2S_TX_CLKM_CONF_REG
	i2sRegRxDiv    uintptr = 0x38 // I2S_RX_CLKM_DIV_CONF_REG
	i2sRegTxDiv    uintptr = 0x3C // I2S_TX_CLKM_DIV_CONF_REG
	i2sRegRxTdm    uintptr = 0x50 // I2S_RX_TDM_CTRL_REG
	i2sRegTxTdm    uintptr = 0x54 // I2S_TX_TDM_CTRL_REG
	i2sRegRxEofNum uintptr = 0x64 // I2S_RXEOF_NUM_REG

	// CONF bits (i2s_reg.h tx_conf/rx_conf): reset b0, fifo_reset b1,
	// start b2, slave_mod b3, mono b5, chan_equal b6 (tx only), big_endian
	// b7, update b8, mono_fst_vld b9, left_align b15, ws_idle_pol b17,
	// bit_order b18, tdm_en b19, pdm_en b20, sig_loopback b27 (tx only).
	i2sConfReset    uint32 = 1 << 0
	i2sConfFifoRst  uint32 = 1 << 1
	i2sConfStart    uint32 = 1 << 2
	i2sConfSlaveMod uint32 = 1 << 3
	i2sConfMono     uint32 = 1 << 5
	i2sConfChanEq   uint32 = 1 << 6
	i2sConfBigEnd   uint32 = 1 << 7
	i2sConfUpdate   uint32 = 1 << 8
	i2sConfMonoFst  uint32 = 1 << 9
	i2sConfLeftAln  uint32 = 1 << 15
	i2sConfWsPol    uint32 = 1 << 17
	i2sConfBitOrder uint32 = 1 << 18
	i2sConfTdmEn    uint32 = 1 << 19
	i2sConfPdmEn    uint32 = 1 << 20
	i2sConfSigLoop  uint32 = 1 << 27 // tx_conf.sig_loopback

	// CONF1 bits (i2s_struct.h tx_conf1 / rx_conf1): ws_width [6:0],
	// bck_div_num [12:7], bits_mod [17:13], half_sample_bits [23:18],
	// tdm_chan_bits [28:24], msb_shift b29.
	i2sConf1WsWidthMsk  uint32 = 0x7F << 0
	i2sConf1BckDivMsk   uint32 = 0x3F << 7
	i2sConf1BitsModMsk  uint32 = 0x1F << 13
	i2sConf1HalfMsk     uint32 = 0x3F << 18
	i2sConf1ChanBitsMsk uint32 = 0x1F << 24
	i2sConf1MsbShift    uint32 = 1 << 29

	// TDM_CTRL (i2s_struct.h tx_tdm_ctrl / rx_tdm_ctrl): chan_en [15:0],
	// tot_chan_num [19:16], tx skip mask b20.
	i2sTdmChanEnMsk uint32 = 0xFFFF << 0
	i2sTdmTotMsk    uint32 = 0xF << 16

	// CLKM_CONF (i2s_struct.h tx_clkm_conf / rx_clkm_conf): div_num [7:0],
	// clk_active b26, clk_sel [28:27], tx clk_en b29, rx mclk_sel b29.
	i2sClkDivNumMsk uint32 = 0xFF
	i2sClkActive    uint32 = 1 << 26
	i2sClkSrcMsk    uint32 = 0x3 << 27
	i2sClkCoreEn    uint32 = 1 << 29 // tx_clkm_conf.clk_en
	i2sClkMclkSel   uint32 = 1 << 29 // rx_clkm_conf.mclk_sel: 0 TX, 1 RX

	// CLKM_DIV_CONF (i2s_struct.h tx_clkm_div_conf): z [8:0], y [17:9],
	// x [26:18], yn1 b27.
	i2sClkDivZMsk uint32 = 0x1FF << 0
	i2sClkDivYMsk uint32 = 0x1FF << 9
	i2sClkDivXMsk uint32 = 0x1FF << 18
	i2sClkDivYn1  uint32 = 1 << 27

	// SYSTEM clock/reset gates (system_reg.h:105,299,367,561): I2S0 sits in
	// PERIP_CLK_EN0/RST_EN0 bit4, I2S1 in PERIP_CLK_EN1/RST_EN1 bit21.
	sysBase        uintptr = 0x600C0000
	sysPeripClkEn0 uintptr = 0x18
	sysPeripClkEn1 uintptr = 0x1C
	sysPeripRstEn0 uintptr = 0x20
	sysPeripRstEn1 uintptr = 0x24
	sysI2S0Bit     uint32  = 1 << 4
	sysI2S1Bit     uint32  = 1 << 21

	// I2S matrix signal ids (gpio_sig_map.h:49-71). On the S3 the input and
	// output of a signal share the same id; RX uses the I_BCK/I_WS ids
	// (i2s_periph.c m_rx_bck_sig/m_rx_ws_sig).
	i2sSigI2S0Mclk  uint32 = 23 // I2S0_MCLK_OUT_IDX / IN_IDX
	i2sSigI2S0Bck   uint32 = 22 // I2S0O_BCK_OUT_IDX
	i2sSigI2S0Ws    uint32 = 24 // I2S0O_WS_OUT_IDX
	i2sSigI2S0Sd    uint32 = 25 // I2S0O_SD_OUT_IDX / I2S0I_SD_IN_IDX
	i2sSigI2S0RxBck uint32 = 26 // I2S0I_BCK_OUT_IDX
	i2sSigI2S0RxWs  uint32 = 27 // I2S0I_WS_OUT_IDX
	i2sSigI2S1Mclk  uint32 = 21 // I2S1_MCLK_OUT_IDX
	i2sSigI2S1Bck   uint32 = 28 // I2S1O_BCK_OUT_IDX
	i2sSigI2S1Ws    uint32 = 29 // I2S1O_WS_OUT_IDX
	i2sSigI2S1Sd    uint32 = 30 // I2S1O_SD_OUT_IDX / I2S1I_SD_IN_IDX
	i2sSigI2S1RxBck uint32 = 31 // I2S1I_BCK_OUT_IDX
	i2sSigI2S1RxWs  uint32 = 32 // I2S1I_WS_OUT_IDX

	// GPIO matrix (gpio_reg.h:117,141,2669,7789) and IO_MUX
	// (reg_base.h:18, io_mux_reg.h:183) register map.
	i2sGpioBase      uintptr = 0x60004000
	i2sIoMuxBase     uintptr = 0x60009000
	i2sIoMuxFirst    uintptr = 0x04 // GPIO0 is at +0x04, stride 4
	i2sGpioEnW1TS    uintptr = 0x24 // GPIO_ENABLE_W1TS_REG
	i2sGpioEn1W1TS   uintptr = 0x30 // GPIO_ENABLE1_W1TS_REG (pins 32+)
	i2sGpioOutSel    uintptr = 0x554
	i2sGpioInSel     uintptr = 0x154
	i2sOutSelMask    uint32  = 0x1FF
	i2sInSelMask     uint32  = 0x3F
	i2sSigInSelB     uint32  = 1 << 7 // GPIO_FUNCn_IN_SEL
	i2sIoMuxFunIE    uint32  = 1 << 9
	i2sIoMuxMcuSel   uint32  = 0x7 << 12
	i2sIoMuxFuncGPIO uint32  = 1

	// The S3 CPU runs at 40 MHz in the baremetal layout: mmio.Cycles counts
	// 40 ticks per microsecond.
	i2sCyclesPerMs = 40_000
	i2sCyclesPerUs = 40

	// bmChipFullDuplexShare: on the S3 a full-duplex pair always shares
	// BCK/WS internally via tx_conf.sig_loopback (i2s_std.c:162-165).
	bmChipFullDuplexShare = true

	// bmChipDuplexSlave: when two master channels share one port on the
	// S3, the second channel enabled while the peer is running becomes the
	// hardware slave (i2s_common.c:197-204). A half-duplex pair keeps the
	// active direction as master because its peer is not running.
	bmChipDuplexSlave = true

	// bmPortCount: the chip has two I2S controllers.
	bmPortCount = 2
)

// bmPortClocked records the ports whose SYSTEM bus clock and module reset
// have been handled: the reset pulse wipes both directions' registers, so
// it must run once per port, before either direction is configured.
var bmPortClocked [2]bool // one flag per I2S port (bmPortCount)

// bmChipClockOn enables the port's bus clock (SYSTEM gate + reset release),
// the block's core clock (tx_clkm_conf.clk_en), the direction's module
// clock (tx/rx_clk_active) and selects XTAL (clk_sel = 0).
func bmChipClockOn(reg i2sReg, port int8, tx bool) {
	clkEn, rstEn, bit := sysPeripClkEn0, sysPeripRstEn0, sysI2S0Bit
	if port == 1 {
		clkEn, rstEn, bit = sysPeripClkEn1, sysPeripRstEn1, sysI2S1Bit
	}
	if !bmPortClocked[port] {
		reg.set(sysBase+clkEn, bit)
		reg.set(sysBase+rstEn, bit)
		reg.clear(sysBase+rstEn, bit)
		bmPortClocked[port] = true
	}
	reg.set(bmChipReg(port, i2sRegTxClkm), i2sClkCoreEn)
	if tx {
		reg.clear(bmChipReg(port, i2sRegTxClkm), i2sClkSrcMsk)
		reg.set(bmChipReg(port, i2sRegTxClkm), i2sClkActive)
	} else {
		reg.clear(bmChipReg(port, i2sRegRxClkm), i2sClkSrcMsk)
		reg.set(bmChipReg(port, i2sRegRxClkm), i2sClkActive)
	}
}

// bmChipSigs returns the four matrix signal ids of one port (i2s_periph.c):
// mclk, bclk, ws, sd.
func bmChipSigs(port int8) (mclk, bck, ws, sd uint32) {
	if port == 0 {
		return i2sSigI2S0Mclk, i2sSigI2S0Bck, i2sSigI2S0Ws, i2sSigI2S0Sd
	}
	return i2sSigI2S1Mclk, i2sSigI2S1Bck, i2sSigI2S1Ws, i2sSigI2S1Sd
}

// bmChipRxSigs returns the RX direction's I_BCK/I_WS matrix signal ids.
func bmChipRxSigs(port int8) (bck, ws uint32) {
	if port == 0 {
		return i2sSigI2S0RxBck, i2sSigI2S0RxWs
	}
	return i2sSigI2S1RxBck, i2sSigI2S1RxWs
}
