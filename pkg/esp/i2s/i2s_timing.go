//go:build esp32c3 || esp32s31 || esp32s3

// The chip-independent I2S clock arithmetic: the integer/fractional mclk
// division search and the slot/clock geometry constants. Shared by the
// per-chip register tables and host-tested.
package i2s

const (
	// Clock division search bounds (i2s_hal.c:52-62): max_integ = the
	// 8-bit div_n field + 1 (i2s_ll.h:44), min_integ 1, fraction searched
	// over denominators below max_fract (i2s_ll.h:45).
	i2sDivNMax  = 256
	i2sDivFract = 512

	// Default clock source: XTAL 40 MHz (clk_tree_defs.h:604
	// I2S_CLK_SRC_DEFAULT = SOC_MOD_CLK_XTAL; clk_src_sel = 0).
	i2sClkSrcXTALHz uint32 = 40_000_000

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
