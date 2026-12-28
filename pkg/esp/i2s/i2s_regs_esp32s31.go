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

	// Clock division search bounds (i2s_hal.c:52-62): max_integ = the
	// 8-bit div_n field + 1 (i2s_ll.h:44), min_integ 1, fraction searched
	// over denominators below max_fract (i2s_ll.h:45).
	i2sDivNMax  = 256
	i2sDivFract = 512

	// Default clock source: XTAL 40 MHz (clk_tree_defs.h:604
	// I2S_CLK_SRC_DEFAULT = SOC_MOD_CLK_XTAL; clk_src_sel = 0).
	i2sClkSrcXTALHz uint32 = 40_000_000
	i2sClkSrcXTAL   uint32 = 0
	i2sClkSrcAPLL   uint32 = 1
	i2sClkSrcRCFast uint32 = 2
	i2sClkSrcExt    uint32 = 3

	// The Philips slot defaults route through these shapes (i2s_std.h:31-42
	// I2S_STD_PHILIPS_SLOT_DEFAULT_CONFIG): slot mask BOTH (stereo) or LEFT
	// (mono), ws_width = slot bits, ws_pol 0, bit_shift on, left align on.
	i2sSlotBoth uint32 = 0x3
	i2sSlotLeft uint32 = 0x1

	// The API's slot geometry: two slots (total_slot=2), the default
	// mclk_multiple of 256.
	i2sTotalSlots   = 2
	i2sMclkMultiple = 256
)

// clkDiv is one mclk division: integer part plus num/den fraction - the
// hal_utils_clk_div_t shape (hal/include/hal/hal_utils.h).
type clkDiv struct {
	integ uint32
	numer uint32
	denom uint32
}

// subAbs is |a-b| on 64-bit values (hal_utils.c's _sub_abs).
func subAbs(a, b uint64) uint64 {
	if a > b {
		return a - b
	}
	return b - a
}

// calcMclkDiv searches the closest fractional division srcHz/expHz, the
// hal_utils_calc_clk_div_frac_accurate algorithm (hal_utils.c:70-113) with
// the I2S bounds (i2s_hal.c:52-62: max_integ 256, min_integ 1, max_fract
// 512). ok is false when the division falls outside [min, max) - the
// driver's "sample rate too large/small" ESP_ERR_INVALID_ARG cases.
func calcMclkDiv(srcHz, expHz uint32) (d clkDiv, ok bool) {
	d.denom = 2
	d.integ = srcHz / expHz
	freqErr := srcHz % expHz
	if freqErr != 0 {
		// Carry when the decimal is above 1 - 2/(max_fract-1).
		if freqErr < expHz-expHz/(i2sDivFract-1)*2 {
			var min uint64 = 1<<64 - 1
			for a := uint32(2); min != 0 && a < i2sDivFract; a++ {
				b := (uint64(a)*uint64(freqErr) + uint64(expHz)/2) / uint64(expHz)
				sub := subAbs(uint64(expHz)*b, uint64(freqErr)*uint64(a))
				if sub < min {
					d.denom, d.numer, min = a, uint32(b), sub
				}
			}
		} else {
			d.integ++
		}
	}
	if d.integ < 1 || d.integ >= i2sDivNMax || d.integ == 0 {
		return d, false
	}
	return d, true
}

// packMclkDiv folds a division into the div_x/y/z/yn1 register fields, the
// i2s_ll_tx_set_mclk packing (i2s_ll.h:620-637): with the denominator 0 or
// the numerator 0 every coefficient is 0; otherwise the fractional stage
// encodes num/den as (yn1 ? den-num : num) over den, so mclk =
// sclk / (integ + num/den) either way.
func packMclkDiv(d clkDiv) (x, y, z, yn1 uint32) {
	if d.denom == 0 || d.numer == 0 {
		return 0, 0, 0, 0
	}
	yn1 = 0
	if d.numer*2 > d.denom {
		yn1 = 1
	}
	if yn1 != 0 {
		z = d.denom - d.numer
	} else {
		z = d.numer
	}
	x = d.denom/z - 1
	y = d.denom % z
	return x, y, z, yn1
}

// actualMclkHz reports the achieved mclk frequency, hal_utils.c:113-119.
func actualMclkHz(srcHz uint32, d clkDiv) uint32 {
	if d.numer == 0 {
		return srcHz / d.integ
	}
	temp := uint64(d.integ)*uint64(d.denom) + uint64(d.numer)
	return uint32((uint64(srcHz)*uint64(d.denom) + temp/2) / temp)
}

// bckDiv returns the mclk/bclk division (integer; i2s_std.c:40-41).
func bckDiv(mclkHz, bclkHz uint32) uint32 {
	return mclkHz / bclkHz
}

// mclkDivFeasible mirrors the driver's division-window check
// (i2s_std.c:76-78): the source clock must exceed twice the mclk for an
// internal source (min_mclk_div 1.99), and sclk/mclk must stay below the
// 256-count div_n bound (ESP_ERR_INVALID_ARG otherwise).
func mclkDivFeasible(sclkHz, mclkHz uint32) bool {
	return sclkHz > mclkHz*2 && uint64(sclkHz)/uint64(mclkHz) < i2sDivNMax
}
