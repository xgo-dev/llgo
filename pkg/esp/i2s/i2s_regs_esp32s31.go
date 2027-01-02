//go:build esp32s31

// Register facts the baremetal I2S backend needs for the ESP32-S31. Every
// value is transcribed from the ESP-IDF SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:28,29       DR_REG_I2S0_BASE 0x20387000, I2S1 0x20388000
//	register/soc/reg_base.h:79,81       HP_SYS_CLKRST 0x20587000, HP_ALIVE_SYS 0x20589000
//	register/soc/i2s_reg.h              the I2S block (offsets below; REG_I2S_BASE(i) = base + i*0x1000)
//	register/soc/i2s_struct.h           the field positions (cited per field)
//	register/soc/hp_sys_clkrst_reg.h:2418-2687  the I2S clock tree lives here, not in the I2S block
//	register/soc/hp_alive_sys_reg.h:145,157 + struct:108  pad mclk gates b31
//	include/soc/gpio_sig_map.h:65-85    the I2S GPIO matrix signal ids
//	esp_hal_i2s/esp32s31/i2s_periph.c:13-46  signal table the driver routes with
//	esp_hal_i2s/i2s_hal.c:52-62 + hal_utils.c:70-113  the mclk division search
//	esp_hal_i2s/esp32s31/include/hal/i2s_ll.h  field packing formulas (cited per formula)
package i2s

const (
	// i2sBase is the I2S0 register window; port n sits at i2sBase+n*0x1000
	// (reg_base.h:28, i2s_reg.h:13).
	i2sBase      uintptr = 0x20387000
	i2sStride    uintptr = 0x1000
	i2sClkBase   uintptr = 0x20587000 // HP_SYS_CLKRST
	i2sAliveBase uintptr = 0x20589000 // HP_ALIVE_SYS

	// Register offsets within one port (i2s_reg.h).
	i2sRegIntRaw   uintptr = 0x0C // i2s_reg.h:18
	i2sRegIntSt    uintptr = 0x10 // i2s_reg.h:58
	i2sRegIntEna   uintptr = 0x14 // i2s_reg.h:98
	i2sRegIntClr   uintptr = 0x18 // i2s_reg.h:138
	i2sRegRxConf   uintptr = 0x20 // i2s_reg.h:178
	i2sRegTxConf   uintptr = 0x24 // i2s_reg.h:330
	i2sRegRxConf1  uintptr = 0x28 // i2s_reg.h:506
	i2sRegTxConf1  uintptr = 0x2C // i2s_reg.h:543
	i2sRegRxTdm    uintptr = 0x50 // i2s_reg.h:914
	i2sRegTxTdm    uintptr = 0x54 // i2s_reg.h:1061
	i2sRegRxEofNum uintptr = 0x64 // i2s_reg.h:1367
	i2sRegDest     uintptr = 0xF4 // i2s_reg.h (rx_destination b0 / tx_destination b1)

	// INT bits (i2s_reg.h:18-56): rx_done b0, tx_done b1, rx_hung b2,
	// tx_hung b3, tx_sync b4.
	i2sIntRxDone uint32 = 1 << 0
	i2sIntTxDone uint32 = 1 << 1

	// TX_CONF / RX_CONF fields (i2s_struct.h:141-224 rx, 555-644 tx; the
	// two directions mirror each other).
	i2sConfReset     uint32 = 1 << 0 // WT pulse
	i2sConfFifoRst   uint32 = 1 << 1 // WT pulse
	i2sConfStart     uint32 = 1 << 2 // R/W/SC
	i2sConfSlaveMod  uint32 = 1 << 3
	i2sConfChanEq    uint32 = 1 << 5 // tx only
	i2sConfMono      uint32 = 1 << 6
	i2sConfBigEnd    uint32 = 1 << 7
	i2sConfUpdate    uint32 = 1 << 8  // R/W/SC self-clearing
	i2sConfMonoFst   uint32 = 1 << 9  // reset 1
	i2sConfMsbShift  uint32 = 1 << 13 // reset 1 (Philips bit_shift=1)
	i2sConfLeftAln   uint32 = 1 << 15 // reset 1
	i2sConfWsPol     uint32 = 1 << 17
	i2sConfBitOrder  uint32 = 1 << 18
	i2sConfTdmEn     uint32 = 1 << 19 // the std-mode enable bit
	i2sConfPdmEn     uint32 = 1 << 20
	i2sConfBckDivMsk uint32 = 0x3F << 21 // [26:21], reset 6
	i2sConfSigLoop   uint32 = 1 << 30    // tx_conf.sig_loopback: TX/RX share BCLK/WS (full-duplex)

	// CONF1 fields (i2s_struct.h:238-255 rx, 667-684 tx). The LL packs
	// each as value-1 (i2s_ll.h:784-843).
	i2sConf1WsWidthMsk  uint32 = 0x1FF << 0 // [8:0]
	i2sConf1BitsModMsk  uint32 = 0x1F << 14 // [18:14] data bits
	i2sConf1HalfMsk     uint32 = 0xFF << 19 // [26:19] half sample bits
	i2sConf1ChanBitsMsk uint32 = 0x1F << 27 // [31:27] slot bits

	// TDM_CTRL fields (i2s_struct.h:860-864, tx_tdm_en/skip sit at 19/20).
	i2sTdmChanEnMsk uint32 = 0xFFFF << 0 // chan_en [15:0]
	i2sTdmTotMsk    uint32 = 0xF << 16   // tot_chan_num [19:16]
	i2sTdmSkipMskEn uint32 = 1 << 20

	// HP_SYS_CLKRST clock-tree registers (hp_sys_clkrst_reg.h:2418-2687).
	// Port 0: CTRL0 +0xe4, RX_CTRL0 +0xe8, RX_DIV +0xec, TX_CTRL0 +0xf0,
	// TX_DIV +0xf4; port 1 mirrors at +0x14 (CTRL0 +0xf8 ... TX_DIV
	// +0x108).
	i2sClkCtrl0Off uintptr = 0xE4
	i2sClkRxCtlOff uintptr = 0xE8
	i2sClkRxDivOff uintptr = 0xEC
	i2sClkTxCtlOff uintptr = 0xF0
	i2sClkTxDivOff uintptr = 0xF4
	i2sClkPortStep uintptr = 0x14

	// Clock-tree fields (hp_sys_clkrst_struct.h:1912-2050):
	// apb_clk_en b0 / apb_rst_en b1 (CTRL0); {rx,tx}_clk_en b0,
	// {rx,tx}_clk_src_sel [2:1], {rx,tx}_div_n [10:3], mst_clk_sel b11
	// (RX_CTRL0); div_x [8:0], div_y [17:9], div_z [26:18], div_yn1 b27
	// (the DIV_CTRL0 pair).
	i2sClkApbEn   uint32 = 1 << 0
	i2sClkApbRst  uint32 = 1 << 1
	i2sClkModEn   uint32 = 1 << 0
	i2sClkSrcMsk  uint32 = 0x3 << 1
	i2sClkDivNMsk uint32 = 0xFF << 3
	i2sClkDivNSh  uint   = 3
	i2sClkMstSel  uint32 = 1 << 11
	i2sClkDivXMsk uint32 = 0x1FF << 0
	i2sClkDivYMsk uint32 = 0x1FF << 9
	i2sClkDivZMsk uint32 = 0x1FF << 18
	i2sClkDivYn1  uint32 = 1 << 27

	// HP_ALIVE_SYS pad gates (hp_alive_sys_reg.h:145,157;
	// hp_alive_sys_struct.h:108): HP_PAD_I2S0_CTRL +0x8, I2S1 +0xc,
	// hp_pad_i2sN_mclk_en b31.
	i2sAliveMclkOff  uintptr = 0x8
	i2sAliveMclk1Off uintptr = 0xC
	i2sAliveMclkEn   uint32  = 1 << 31

	// GPIO matrix signal ids (gpio_sig_map.h:65-85 + i2s_periph.c:13-46,
	// master-role signals; the slave-role inputs share the pad numbers on
	// this chip: s_tx_bck = O_BCK_IN etc).
	i2sSigI2S0Mclk uint32 = 26 // I2S0_MCLK_PAD_OUT_IDX
	i2sSigI2S0Bck  uint32 = 25 // I2S0_O_BCK_PAD_OUT_IDX
	i2sSigI2S0Ws   uint32 = 27 // I2S0_O_WS_PAD_OUT_IDX
	i2sSigI2S0Sd   uint32 = 28 // I2S0_O_SD_PAD_OUT_IDX / I_SD_PAD_IN_IDX
	i2sSigI2S1Mclk uint32 = 32
	i2sSigI2S1Bck  uint32 = 31
	i2sSigI2S1Ws   uint32 = 33
	i2sSigI2S1Sd   uint32 = 34

	// GPIO routing registers (reg_base.h:73, gpio_reg.h:201,218,6326,15803;
	// io_mux_reg.h:65,140,148) - the same matrix the gpio/i2c/spi backends
	// drive, duplicated per the pkg/esp dependency-free rule.
	i2sGpioBase      uintptr = 0x20583000
	i2sIoMuxBase     uintptr = 0x20582000
	i2sGpioEnW1TS    uintptr = 0x38
	i2sGpioEnW1TC    uintptr = 0x3C
	i2sGpioOutSel    uintptr = 0xAF4
	i2sGpioInSel     uintptr = 0x2F4
	i2sOutSelMask    uint32  = 0x1FF
	i2sInSelMask     uint32  = 0xFF
	i2sSigInSelB     uint32  = 1 << 9
	i2sIoMuxFunIE    uint32  = 1 << 9
	i2sIoMuxMcuSel   uint32  = 0x7 << 12
	i2sIoMuxFuncGPIO uint32  = 1

	// S31 I2S clock source encodings (clk_src_sel [2:1], hp_sys_clkrst_struct.h).
	// The shared default XTAL source is i2sClkSrcXTALHz in i2s_timing.go.
	i2sClkSrcXTAL   uint32 = 0
	i2sClkSrcAPLL   uint32 = 1
	i2sClkSrcRCFast uint32 = 2
	i2sClkSrcExt    uint32 = 3
)

// i2sCyclesPerMs is the bounded-poll budget scale: the S31 cycle CSR runs
// at 240 MHz (CCOUNT 160 MHz? see runtime), the adc backend's tick.
const (
	i2sCyclesPerMs = 160_000
	i2sCyclesPerUs = 160

	// bmChipFullDuplexShare: the S31 full-duplex master routes the clock
	// pads itself, so only a slave pair flips tx_conf.sig_loopback.
	bmChipFullDuplexShare = false

	// bmChipDuplexSlave: the S31 full-duplex master pair keeps both
	// directions master.
	bmChipDuplexSlave = false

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

func bmClk(port int8, off uintptr) uintptr {
	return i2sClkBase + off + uintptr(port)*i2sClkPortStep
}

// bmChipClockOn turns on the port's bus clock (the register interface), the
// pad mclk gate and the direction's module clock, and selects XTAL. Register
// writes issued before the bus clock is on are dropped.
func bmChipClockOn(reg i2sReg, port int8, tx bool) {
	ctrl0 := bmClk(port, i2sClkCtrl0Off)
	reg.set(ctrl0, i2sClkApbEn)
	alive := i2sAliveMclkOff
	if port == 1 {
		alive = i2sAliveMclk1Off
	}
	reg.set(i2sAliveBase+alive, i2sAliveMclkEn)
	modCtl := bmClk(port, i2sClkTxCtlOff)
	if !tx {
		modCtl = bmClk(port, i2sClkRxCtlOff)
	}
	reg.set(modCtl, i2sClkModEn)
	v := reg.read(modCtl)
	v &^= i2sClkSrcMsk
	reg.write(modCtl, v)
}

// bmChipSetSlotShape programs the Philips slot shape on one direction
// (i2s_std.c set_slot:311-352 + i2s_hal.c:167-186).
func bmChipSetSlotShape(reg i2sReg, port int8, tx, slave, stereo bool, bits int32) {
	var conf, conf1, tdm uintptr
	if tx {
		conf, conf1, tdm = bmChipReg(port, i2sRegTxConf), bmChipReg(port, i2sRegTxConf1), bmChipReg(port, i2sRegTxTdm)
	} else {
		conf, conf1, tdm = bmChipReg(port, i2sRegRxConf), bmChipReg(port, i2sRegRxConf1), bmChipReg(port, i2sRegRxTdm)
	}
	reg.set(conf, i2sConfReset|i2sConfFifoRst)
	v := reg.read(conf)
	v &^= i2sConfStart | i2sConfChanEq | i2sConfMono | i2sConfBigEnd |
		i2sConfWsPol | i2sConfBitOrder | i2sConfPdmEn
	v |= i2sConfMsbShift | i2sConfLeftAln | i2sConfMonoFst | i2sConfTdmEn
	if slave {
		v |= i2sConfSlaveMod
	}
	if !stereo {
		v |= i2sConfMono
		if tx {
			v |= i2sConfChanEq
		}
	}
	v &^= i2sConfBckDivMsk
	reg.write(conf, v)
	b := uint32(bits)
	reg.write(conf1, (b-1)&i2sConf1WsWidthMsk|
		((b-1)<<14)&i2sConf1BitsModMsk|
		((b-1)<<19)&i2sConf1HalfMsk|
		((b-1)<<27)&i2sConf1ChanBitsMsk)
	mask := i2sSlotBoth
	if !stereo {
		mask = i2sSlotLeft
	}
	reg.write(tdm, mask&i2sTdmChanEnMsk|1<<16&i2sTdmTotMsk)
}

// bmChipSetClock programs the S31 clock tree (HP_SYS_CLKRST) for one
// direction: mclk division via the integer search and div_x/y/z/yn1 packing
// (with the IDF's small-division-first sequence) and bck division into CONF.
func bmChipSetClock(reg i2sReg, port int8, tx, slave bool, bits int32, rateHz int32) int32 {
	modCtlOff, modDivOff := i2sClkTxCtlOff, i2sClkTxDivOff
	if !tx {
		modCtlOff, modDivOff = i2sClkRxCtlOff, i2sClkRxDivOff
	}
	modCtl := bmClk(port, modCtlOff)
	modDiv := bmClk(port, modDivOff)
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
	if !slave {
		bmChipBindMclk(reg, port, tx)
	}
	r := reg.read(modCtl)
	r &^= i2sClkDivNMsk
	r |= 2 << i2sClkDivNSh
	reg.write(modCtl, r)
	reg.write(modDiv, 0)
	reg.write(modDiv, yn1<<27|(z<<18)&i2sClkDivZMsk|(y<<9)&i2sClkDivYMsk|x&i2sClkDivXMsk)
	r &^= i2sClkDivNMsk
	r |= (d.integ << i2sClkDivNSh) & i2sClkDivNMsk
	reg.write(modCtl, r)
	bclk := uint32(rateHz) * i2sTotalSlots * uint32(bits)
	div := bckDiv(actualMclkHz(i2sClkSrcXTALHz, d), bclk)
	if div < 2 {
		return erInvalidArg
	}
	conf := bmChipReg(port, i2sRegTxConf)
	if !tx {
		conf = bmChipReg(port, i2sRegRxConf)
	}
	cv := reg.read(conf)
	cv &^= i2sConfBckDivMsk
	cv |= ((div - 1) << 21) & i2sConfBckDivMsk
	reg.write(conf, cv)
	return 0
}

// bmChipBindMclk binds MCLK to the TX (tx=true) or RX module clock. A
// full-duplex slave leaves MCLK on the running master's clock.
func bmChipBindMclk(reg i2sReg, port int8, tx bool) {
	rc := reg.read(bmClk(port, i2sClkRxCtlOff))
	if tx {
		rc |= i2sClkMstSel
	} else {
		rc &^= i2sClkMstSel
	}
	reg.write(bmClk(port, i2sClkRxCtlOff), rc)
}

// bmChipRouteOut connects one pad to one output signal: pad function GPIO,
// input buffer on, matrix OUT selector, pad output enable.
func bmChipRouteOut(reg i2sReg, pin int32, sig uint32) {
	mux := i2sIoMuxBase + uintptr(pin)*4
	reg.clear(mux, i2sIoMuxMcuSel)
	reg.set(mux, i2sIoMuxFuncGPIO<<12|i2sIoMuxFunIE)
	reg.write(i2sGpioBase+i2sGpioOutSel+uintptr(pin)*4, sig&i2sOutSelMask)
	if pin < 32 {
		reg.write(i2sGpioBase+i2sGpioEnW1TS, 1<<uint(pin))
	} else {
		reg.write(i2sGpioBase+0x44, 1<<uint(pin-32))
	}
}

// bmChipRouteIn connects one pad to one input signal: pad function GPIO,
// matrix IN selector on the signal; no output enable.
func bmChipRouteIn(reg i2sReg, pin int32, sig uint32) {
	mux := i2sIoMuxBase + uintptr(pin)*4
	reg.clear(mux, i2sIoMuxMcuSel)
	reg.set(mux, i2sIoMuxFuncGPIO<<12|i2sIoMuxFunIE)
	reg.write(i2sGpioBase+i2sGpioInSel+uintptr(sig)*4,
		uint32(pin)&i2sInSelMask|i2sSigInSelB)
}

// bmChipSigs returns the four matrix signal ids of one port (i2s_periph.c):
// mclk, bclk, ws, sd - on this chip input and output share the id.
func bmChipSigs(port int8) (mclk, bck, ws, sd uint32) {
	if port == 0 {
		return i2sSigI2S0Mclk, i2sSigI2S0Bck, i2sSigI2S0Ws, i2sSigI2S0Sd
	}
	return i2sSigI2S1Mclk, i2sSigI2S1Bck, i2sSigI2S1Ws, i2sSigI2S1Sd
}

// bmChipRxSigs returns the RX direction's I_BCK/I_WS matrix signal ids
// (i2s_periph.c s_rx_bck_sig/s_rx_ws_sig).
func bmChipRxSigs(port int8) (bck, ws uint32) {
	if port == 0 {
		return 29, 30
	}
	return 35, 36
}

// bmChipSetDmaDest selects the GDMA as the direction's data destination
// (S31 DEST register rx_destination b0 / tx_destination b1).
func bmChipSetDmaDest(reg i2sReg, port int8, tx bool) {
	if tx {
		reg.clear(bmChipReg(port, i2sRegDest), 1<<1)
	} else {
		reg.clear(bmChipReg(port, i2sRegDest), 1<<0)
	}
}
