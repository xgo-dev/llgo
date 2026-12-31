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

	// bmChipDuplexSlave: on the S3 the second master channel of a
	// full-duplex pair becomes the hardware slave (i2s_common.c:197-204).
	bmChipDuplexSlave = true

	// bmPortCount: the chip has two I2S controllers.
	bmPortCount = 2
)

// i2sReg is the register window the I2S chip helpers drive: the baremetal
// backend binds it to pkg/esp/internal/mmio, host tests bind a word map.
type i2sReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
}

func bmChipReg(port int8, off uintptr) uintptr {
	return i2sBase + uintptr(port)*i2sStride + off
}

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

// bmChipSetSlotShape programs the Philips slot shape on one direction
// (i2s_hal.c:167-186 + i2s_ll.h:519-700).
func bmChipSetSlotShape(reg i2sReg, port int8, tx, slave, stereo bool, bits int32) {
	var conf, conf1, tdm uintptr
	if tx {
		conf, conf1, tdm = bmChipReg(port, i2sRegTxConf), bmChipReg(port, i2sRegTxConf1), bmChipReg(port, i2sRegTxTdm)
	} else {
		conf, conf1, tdm = bmChipReg(port, i2sRegRxConf), bmChipReg(port, i2sRegRxConf1), bmChipReg(port, i2sRegRxTdm)
	}
	reg.set(conf, i2sConfReset|i2sConfFifoRst)
	v := reg.read(conf)
	v &^= i2sConfStart | i2sConfSlaveMod | i2sConfChanEq | i2sConfMono |
		i2sConfBigEnd | i2sConfWsPol | i2sConfBitOrder | i2sConfPdmEn
	v |= i2sConfLeftAln | i2sConfMonoFst | i2sConfTdmEn
	if slave {
		v |= i2sConfSlaveMod
	}
	if !stereo {
		v |= i2sConfMono
		if tx {
			v |= i2sConfChanEq
		}
	}
	reg.write(conf, v)
	b := uint32(bits)
	reg.write(conf1, (b-1)&i2sConf1WsWidthMsk|
		((b-1)<<13)&i2sConf1BitsModMsk|
		((b-1)<<18)&i2sConf1HalfMsk|
		((b-1)<<24)&i2sConf1ChanBitsMsk|
		i2sConf1MsbShift)
	mask := i2sSlotBoth
	if !stereo {
		mask = i2sSlotLeft
	}
	reg.write(tdm, mask&i2sTdmChanEnMsk|1<<16&i2sTdmTotMsk)
}

// bmChipSetClock programs the S3 clock tree: source XTAL, the fractional
// mclk divider in tx/rx_clkm_conf + tx/rx_clkm_div_conf (small-division-
// first sequence, i2s_ll.h:345-395) and the bck divider in CONF1 [12:7].
func bmChipSetClock(reg i2sReg, port int8, tx, slave bool, bits int32, rateHz int32) int32 {
	clkmOff, divOff := i2sRegTxClkm, i2sRegTxDiv
	conf1Off := i2sRegTxConf1
	if !tx {
		clkmOff, divOff, conf1Off = i2sRegRxClkm, i2sRegRxDiv, i2sRegRxConf1
	}
	clkm := bmChipReg(port, clkmOff)
	div := bmChipReg(port, divOff)
	bmChipClockOn(reg, port, tx)
	mclkHz := uint32(rateHz) * i2sMclkMultiple
	if !mclkDivFeasible(i2sClkSrcXTALHz, mclkHz) {
		return erInvalidArg
	}
	d, ok := calcMclkDiv(i2sClkSrcXTALHz, mclkHz)
	if !ok {
		return erInvalidArg
	}
	if ForceIntMclkDiv {
		d.numer, d.denom = 0, 0
	}
	x, y, z, yn1 := packMclkDiv(d)
	// mclk_sel (rx_clkm_conf b29): 0 TX clock, 1 RX clock; a master binds
	// the mclk output to its own module clock (i2s_ll.h:155-166).
	if !slave {
		rxclk := bmChipReg(port, i2sRegRxClkm)
		if tx {
			reg.clear(rxclk, i2sClkMclkSel)
		} else {
			reg.set(rxclk, i2sClkMclkSel)
		}
	}
	// Small division first (2), zero the fraction, then target.
	v := reg.read(clkm)
	v &^= i2sClkDivNumMsk
	v |= 2 & i2sClkDivNumMsk
	reg.write(clkm, v)
	reg.write(div, 0)
	reg.write(div, yn1<<27|(z<<0)&i2sClkDivZMsk|(y<<9)&i2sClkDivYMsk|x<<18&i2sClkDivXMsk)
	v &^= i2sClkDivNumMsk
	v |= d.integ & i2sClkDivNumMsk
	reg.write(clkm, v)
	bclk := uint32(rateHz) * i2sTotalSlots * uint32(bits)
	bckd := bckDiv(actualMclkHz(i2sClkSrcXTALHz, d), bclk)
	if bckd < 2 || bckd > 64 {
		return erInvalidArg
	}
	conf1 := bmChipReg(port, conf1Off)
	cv := reg.read(conf1)
	cv &^= i2sConf1BckDivMsk
	cv |= ((bckd - 1) << 7) & i2sConf1BckDivMsk
	reg.write(conf1, cv)
	return 0
}

// bmChipRouteOut connects one pad to one output signal.
func bmChipRouteOut(reg i2sReg, pin int32, sig uint32) {
	mux := i2sIoMuxBase + i2sIoMuxFirst + uintptr(pin)*4
	reg.clear(mux, i2sIoMuxMcuSel)
	reg.set(mux, i2sIoMuxFuncGPIO<<12|i2sIoMuxFunIE)
	reg.write(i2sGpioBase+i2sGpioOutSel+uintptr(pin)*4, sig&i2sOutSelMask)
	if pin < 32 {
		reg.write(i2sGpioBase+i2sGpioEnW1TS, 1<<uint(pin))
	} else {
		reg.write(i2sGpioBase+i2sGpioEn1W1TS, 1<<uint(pin-32))
	}
}

// bmChipRouteIn connects one pad to one input signal.
func bmChipRouteIn(reg i2sReg, pin int32, sig uint32) {
	mux := i2sIoMuxBase + i2sIoMuxFirst + uintptr(pin)*4
	reg.clear(mux, i2sIoMuxMcuSel)
	reg.set(mux, i2sIoMuxFuncGPIO<<12|i2sIoMuxFunIE)
	reg.write(i2sGpioBase+i2sGpioInSel+uintptr(sig)*4,
		uint32(pin)&i2sInSelMask|i2sSigInSelB)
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

// bmChipSetDmaDest is a no-op on the S3: the controllers always feed the
// GDMA (there is no DEST select register in the S3 I2S block).
func bmChipSetDmaDest(reg i2sReg, port int8, tx bool) { _, _, _ = reg, port, tx }
