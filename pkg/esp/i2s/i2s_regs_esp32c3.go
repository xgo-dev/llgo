//go:build esp32c3

// Register facts and chip hooks the shared baremetal I2S backend needs for
// the ESP32-C3. Every value is transcribed from the ESP-IDF v6.1.1 headers
// (paths relative to components/), with the line it comes from.
//
//	soc/esp32c3/register/soc/reg_base.h:44,6,23,27  I2S 0x6002D000, SYSTEM, GPIO, IO_MUX
//	soc/esp32c3/register/soc/i2s_reg.h:14        REG_I2S_BASE(i) = DR_REG_I2S_BASE (one instance)
//	soc/esp32c3/register/soc/i2s_reg.h           register offsets (cited per constant)
//	soc/esp32c3/register/soc/i2s_struct.h        the field positions
//	soc/esp32c3/include/soc/gpio_sig_map.h:32-43 the I2S matrix signal ids
//	esp_hal_i2s/esp32c3/i2s_periph.c             which signal each direction uses
//	esp_hal_i2s/esp32c3/include/hal/i2s_ll.h     I2S_LL_INST_NUM = 1, clock/slot sequences
//	soc/esp32c3/register/soc/system_reg.h        the SYSTEM clock/reset gates
package i2s

const (
	// i2sBase: the C3 has one I2S controller (I2S_LL_INST_NUM = 1) and
	// REG_I2S_BASE ignores the port index, so the stride is zero
	// (reg_base.h:44, i2s_reg.h:14).
	i2sBase   uintptr = 0x6002D000
	i2sStride uintptr = 0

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

	// SYSTEM clock/reset gates (system_reg.h:76,139,320,383): I2S0 sits in
	// PERIP_CLK_EN0/RST_EN0 bit21; the C3 has a single I2S instance.
	sysBase        uintptr = 0x600C0000
	sysPeripClkEn0 uintptr = 0x10
	sysPeripRstEn0 uintptr = 0x18
	sysI2S0Bit     uint32  = 1 << 21

	// I2S matrix signal ids (gpio_sig_map.h:32-43). The input and output of
	// a signal share the same id; RX uses the I_BCK/I_WS ids (i2s_periph.c
	// m_rx_bck_sig/m_rx_ws_sig).
	i2sSigI2S0Mclk  uint32 = 12 // I2S_MCLK_OUT_IDX / IN_IDX
	i2sSigI2S0Bck   uint32 = 13 // I2SO_BCK_OUT_IDX
	i2sSigI2S0Ws    uint32 = 14 // I2SO_WS_OUT_IDX
	i2sSigI2S0Sd    uint32 = 15 // I2SO_SD_OUT_IDX / I2SI_SD_IN_IDX
	i2sSigI2S0RxBck uint32 = 16 // I2SI_BCK_IN_IDX
	i2sSigI2S0RxWs  uint32 = 17 // I2SI_WS_IN_IDX

	// GPIO matrix (gpio_reg.h:90,3882,1322) and IO_MUX (reg_base.h:23,27;
	// io_mux_reg.h:163) register map.
	i2sGpioBase      uintptr = 0x60004000
	i2sIoMuxBase     uintptr = 0x60009000
	i2sIoMuxFirst    uintptr = 0x04 // GPIO0 is at +0x04, stride 4
	i2sGpioEnW1TS    uintptr = 0x24 // GPIO_ENABLE_W1TS_REG
	i2sGpioEn1W1TS   uintptr = 0    // no GPIO_ENABLE1 on the C3 (22 pins)
	i2sGpioOutSel    uintptr = 0x554
	i2sGpioInSel     uintptr = 0x154
	i2sOutSelMask    uint32  = 0xFF   // OUT_SEL [7:0] (gpio_reg.h:3901)
	i2sInSelMask     uint32  = 0x1F   // FUNC_IN_SEL [4:0] (gpio_reg.h:1335)
	i2sSigInSelB     uint32  = 1 << 6 // GPIO_SIGn_IN_SEL (gpio_reg.h:1323)
	i2sIoMuxFunIE    uint32  = 1 << 9
	i2sIoMuxMcuSel   uint32  = 0x7 << 12
	i2sIoMuxFuncGPIO uint32  = 1

	// Nominal C3 XIP tick rate: the SYSTIMER runs at 16 MHz (XTAL 40 MHz
	// divided by 2.5). The backend reads mmio.TicksPerUs() so the SRAM
	// target's 160 MHz cycle CSR also uses the right scale.
	i2sCyclesPerMs = 16_000
	i2sCyclesPerUs = 16

	// bmChipFullDuplexShare: on the C3 (I2S HW v2) a full-duplex pair
	// shares BCK/WS internally via tx_conf.sig_loopback (i2s_std.c:162-165).
	bmChipFullDuplexShare = true

	// bmChipDuplexSlave: the second master channel of a full-duplex pair
	// becomes the hardware slave (i2s_common.c:197-204).
	bmChipDuplexSlave = true

	// bmPortCount: the C3 has a single I2S controller (I2S_LL_INST_NUM = 1).
	bmPortCount = 1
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

// bmPortClocked records the port whose SYSTEM bus clock and module reset
// have been handled: the reset pulse wipes both directions' registers, so
// it must run once per port, before either direction is configured.
var bmPortClocked [bmPortCount]bool

// bmChipClockOn enables the port's bus clock (SYSTEM gate + reset release),
// the block's core clock (tx_clkm_conf.clk_en), the direction's module
// clock (tx/rx_clk_active) and selects XTAL (clk_sel = 0).
func bmChipClockOn(reg i2sReg, port int8, tx bool) {
	_ = port
	if !bmPortClocked[0] {
		reg.set(sysBase+sysPeripClkEn0, sysI2S0Bit)
		reg.set(sysBase+sysPeripRstEn0, sysI2S0Bit)
		reg.clear(sysBase+sysPeripRstEn0, sysI2S0Bit)
		bmPortClocked[0] = true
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

// bmChipSetClock programs the C3 clock tree: source XTAL, the fractional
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

// bmChipSigs returns the four matrix signal ids of the port (i2s_periph.c):
// mclk, bclk, ws, sd. The C3 has one port.
func bmChipSigs(port int8) (mclk, bck, ws, sd uint32) {
	_ = port
	return i2sSigI2S0Mclk, i2sSigI2S0Bck, i2sSigI2S0Ws, i2sSigI2S0Sd
}

// bmChipRxSigs returns the RX direction's I_BCK/I_WS matrix signal ids.
func bmChipRxSigs(port int8) (bck, ws uint32) {
	_ = port
	return i2sSigI2S0RxBck, i2sSigI2S0RxWs
}

// bmChipSetDmaDest is a no-op on the C3: the controller always feeds the
// GDMA (there is no DEST select register in the C3 I2S block).
func bmChipSetDmaDest(reg i2sReg, port int8, tx bool) { _, _, _ = reg, port, tx }
