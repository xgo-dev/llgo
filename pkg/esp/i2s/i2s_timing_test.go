//go:build esp32s31

// Host checks for the S31 I2S register table and clock arithmetic (the
// file carries only the chip tag, so a hosted `go test -tags esp32s31`
// compiles it). The division search is the pure-integer replica of
// hal_utils_calc_clk_div_frac_accurate, so every expected value here is
// hand-derived from the cited IDF sources and pins the scheduler-free
// math the baremetal backend programs.
package i2s

import "testing"

// TestI2SRegisterBase pins the windows and offsets the backend touches.
func TestI2SRegisterBase(t *testing.T) {
	if i2sBase != 0x20387000 || i2sStride != 0x1000 {
		t.Fatalf("i2s base/stride = %#x/%#x (reg_base.h:28, i2s_reg.h:13)", i2sBase, i2sStride)
	}
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"INT_RAW", i2sRegIntRaw, 0x0C},
		{"RX_CONF", i2sRegRxConf, 0x20},
		{"TX_CONF", i2sRegTxConf, 0x24},
		{"RX_CONF1", i2sRegRxConf1, 0x28},
		{"TX_CONF1", i2sRegTxConf1, 0x2C},
		{"RX_TDM", i2sRegRxTdm, 0x50},
		{"TX_TDM", i2sRegTxTdm, 0x54},
		{"RXEOF_NUM", i2sRegRxEofNum, 0x64},
		{"DESTINATION", i2sRegDest, 0xF4},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s offset = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	// The clock tree lives in HP_SYS_CLKRST, not the I2S block
	// (hp_sys_clkrst_reg.h:2418-2687): port 0 at +0xe4, port 1 at +0xf8.
	if i2sClkCtrl0Off != 0xE4 || i2sClkPortStep != 0x14 {
		t.Fatalf("clock ctrl0/step = %#x/%#x", i2sClkCtrl0Off, i2sClkPortStep)
	}
	if i2sClkRxCtlOff != 0xE8 || i2sClkRxDivOff != 0xEC ||
		i2sClkTxCtlOff != 0xF0 || i2sClkTxDivOff != 0xF4 {
		t.Fatal("per-direction clock register offsets drifted")
	}
	if i2sAliveMclkOff != 0x8 || i2sAliveMclk1Off != 0xC || i2sAliveMclkEn != 1<<31 {
		t.Fatal("HP_ALIVE pad mclk gate drifted (hp_alive_sys_reg.h:145,157)")
	}
}

// TestI2SFieldBits pins the field masks the backend drives.
func TestI2SFieldBits(t *testing.T) {
	// CONF layout mirrors TX/RX (i2s_struct.h:141-224,555-644).
	if i2sConfStart != 1<<2 || i2sConfSlaveMod != 1<<3 || i2sConfMono != 1<<6 {
		t.Fatal("conf start/slave/mono bits drifted")
	}
	if i2sConfUpdate != 1<<8 || i2sConfMsbShift != 1<<13 || i2sConfTdmEn != 1<<19 {
		t.Fatal("conf update/msb_shift/tdm_en bits drifted")
	}
	if i2sConfBckDivMsk != 0x3F<<21 {
		t.Fatal("bck_div field drifted ([26:21])")
	}
	// CONF1 masks (i2s_struct.h:238-255,667-684) with the value-1 packing
	// (i2s_ll.h:784-843).
	if i2sConf1WsWidthMsk != 0x1FF || i2sConf1BitsModMsk != 0x1F<<14 ||
		i2sConf1HalfMsk != 0xFF<<19 || i2sConf1ChanBitsMsk != 0x1F<<27 {
		t.Fatal("conf1 field masks drifted")
	}
	// Clock-tree fields (hp_sys_clkrst_struct.h:1912-2050).
	if i2sClkApbEn != 1<<0 || i2sClkApbRst != 1<<1 || i2sClkModEn != 1<<0 {
		t.Fatal("clock enable bits drifted")
	}
	if i2sClkSrcMsk != 0x3<<1 || i2sClkDivNMsk != 0xFF<<3 || i2sClkMstSel != 1<<11 {
		t.Fatal("src_sel/div_n/mst_clk_sel drifted")
	}
	if i2sClkDivXMsk != 0x1FF || i2sClkDivYMsk != 0x1FF<<9 ||
		i2sClkDivZMsk != 0x1FF<<18 || i2sClkDivYn1 != 1<<27 {
		t.Fatal("div x/y/z/yn1 fields drifted")
	}
	if i2sSigI2S0Mclk != 26 || i2sSigI2S0Bck != 25 || i2sSigI2S0Ws != 27 || i2sSigI2S0Sd != 28 {
		t.Fatal("I2S0 signal ids drifted (gpio_sig_map.h:65-71)")
	}
	if i2sSigI2S1Mclk != 32 || i2sSigI2S1Bck != 31 || i2sSigI2S1Ws != 33 || i2sSigI2S1Sd != 34 {
		t.Fatal("I2S1 signal ids drifted (gpio_sig_map.h:78-83)")
	}
	if i2sClkSrcXTALHz != 40_000_000 || i2sClkSrcXTAL != 0 {
		t.Fatal("default clock source drifted (clk_tree_defs.h:604)")
	}
}

// TestI2SMclkDiv16k pins the ES8311 target shape: 16 kHz / 16-bit / mono
// (or stereo) wants mclk = 256 * 16 kHz = 4.096 MHz off the 40 MHz XTAL.
// 40e6 / 4.096e6 = 9 + 49/64 exactly, so the search must land there.
func TestI2SMclkDiv16k(t *testing.T) {
	mclk := uint32(16_000) * i2sMclkMultiple
	d, ok := calcMclkDiv(i2sClkSrcXTALHz, mclk)
	if !ok {
		t.Fatal("16 kHz mclk division out of range")
	}
	if d.integ != 9 || d.numer != 49 || d.denom != 64 {
		t.Fatalf("mclk div = %d + %d/%d, want 9 + 49/64", d.integ, d.numer, d.denom)
	}
	if got := actualMclkHz(i2sClkSrcXTALHz, d); got != 4_096_000 {
		t.Fatalf("actual mclk = %d, want 4096000", got)
	}
	x, y, z, yn1 := packMclkDiv(d)
	// yn1 = 2*49>64, so z = 64-49 = 15, x = 64/15-1 = 3, y = 64%15 = 4.
	if x != 3 || y != 4 || z != 15 || yn1 != 1 {
		t.Fatalf("packed div = x=%d y=%d z=%d yn1=%d, want 3/4/15/1", x, y, z, yn1)
	}
	// bclk = 16k * 2 slots * 16 bits = 512 kHz; bck_div = 4.096M / 512k = 8.
	bclk := uint32(16_000) * i2sTotalSlots * 16
	if div := bckDiv(4_096_000, bclk); div != 8 {
		t.Fatalf("16-bit bck_div = %d, want 8", div)
	}
	// 32-bit slots double the bclk: bck_div 4.
	bclk32 := uint32(16_000) * i2sTotalSlots * 32
	if div := bckDiv(4_096_000, bclk32); div != 4 {
		t.Fatalf("32-bit bck_div = %d, want 4", div)
	}
}

// TestI2SMclkDiv44k1 pins a rate that has no exact fractional solution
// (44.1 kHz: mclk 11.2896 MHz, 40e6/11.2896e6 = 3.543...): the search
// must return the best-fit fraction below the 512 denominator bound and
// keep the achieved frequency within one percent.
func TestI2SMclkDiv44k1(t *testing.T) {
	mclk := uint32(44_100) * i2sMclkMultiple
	d, ok := calcMclkDiv(i2sClkSrcXTALHz, mclk)
	if !ok {
		t.Fatal("44.1 kHz mclk division out of range")
	}
	got := actualMclkHz(i2sClkSrcXTALHz, d)
	want := uint64(mclk)
	diff := subAbs(uint64(got), want)
	if diff*100 > want { // >1%
		t.Fatalf("44.1 kHz mclk = %d (div %d+%d/%d), >1%% off %d", got, d.integ, d.numer, d.denom, want)
	}
	// Brute-force the same error surface the C search walks and confirm
	// the Go search found the minimiser: for every denominator a<512, no
	// numerator reaches a smaller |exp*numer - err*denom| error.
	err := uint64(i2sClkSrcXTALHz % mclk)
	best := subAbs(uint64(mclk)*uint64(d.numer), err*uint64(d.denom))
	for a := uint32(2); a < i2sDivFract; a++ {
		b := (uint64(a)*err + uint64(mclk)/2) / uint64(mclk)
		if sub := subAbs(uint64(mclk)*b, err*uint64(a)); sub < best {
			t.Fatalf("search missed: den %d/num %d gives error %d < %d", a, b, sub, best)
		}
	}
}

// TestI2SMclkDivExact pins the exact-division and boundary shapes: 48 kHz
// mclk 12.288 MHz divides 40 MHz with an error too small for the carry
// branch... it actually needs the fraction; 8 kHz (2.048 MHz) divides
// exactly. Out-of-range rates must fail the way the driver reports
// ESP_ERR_INVALID_ARG.
func TestI2SMclkDivExact(t *testing.T) {
	// 8 kHz: 40e6 / 2.048e6 = 19.53125 -> fraction 17/32.
	d, ok := calcMclkDiv(i2sClkSrcXTALHz, uint32(8_000)*i2sMclkMultiple)
	if !ok || d.integ != 19 || d.numer != 17 || d.denom != 32 {
		t.Fatalf("8 kHz div = %+v ok=%v, want 19+17/32", d, ok)
	}
	// Exact division: mclk 5 MHz = 40e6/8 (rate 19531.25 Hz is not
	// integral, so exercise with a synthetic exact pair instead).
	d, ok = calcMclkDiv(40_000_000, 5_000_000)
	if !ok || d.integ != 8 || d.numer != 0 || d.denom != 2 {
		t.Fatalf("exact div = %+v ok=%v, want 8 + 0/2", d, ok)
	}
	// Too small a division (sclk <= 2*mclk): 40e6/25e6 would be integ 1.
	// hal_utils itself admits it; the driver's feasibility check is what
	// rejects it (i2s_std.c:76-78).
	if _, ok := calcMclkDiv(40_000_000, 25_000_000); !ok {
		t.Fatal("hal_utils shape lost: 1.6 division must compute")
	}
	if mclkDivFeasible(40_000_000, 25_000_000) {
		t.Fatal("division 1.6 accepted; driver rejects sclk < 2*mclk")
	}
	// The driver's too-large rate: mclk above sclk/2 fails.
	if mclkDivFeasible(40_000_000, 39_000_000) {
		t.Fatal("division < 2 accepted; driver rejects sample rate too large")
	}
	// A 40 MHz source cannot reach div_n >= 256 at any mclk below
	// ~157 kHz (i2s_ll.h:44); the check must catch it.
	if mclkDivFeasible(40_000_000, 150_000) {
		t.Fatal("division >= 256 accepted; sample rate too small")
	}
}

// TestI2SPacking pins the field packing algebra on synthetic divisions.
func TestI2SPacking(t *testing.T) {
	// Zero fraction collapses to all-zero coefficients.
	if x, y, z, yn1 := packMclkDiv(clkDiv{integ: 8}); x != 0 || y != 0 || z != 0 || yn1 != 0 {
		t.Fatal("zero fraction must pack to zero coefficients")
	}
	// num/den = 1/3: yn1 0, z 1, x = 3/1-1 = 2, y 0.
	if x, y, z, yn1 := packMclkDiv(clkDiv{integ: 5, numer: 1, denom: 3}); x != 2 || y != 0 || z != 1 || yn1 != 0 {
		t.Fatalf("1/3 pack = x=%d y=%d z=%d yn1=%d", x, y, z, yn1)
	}
}
