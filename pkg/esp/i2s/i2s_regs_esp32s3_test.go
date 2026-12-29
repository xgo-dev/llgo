//go:build esp32s3

// Host checks for the S3 I2S register table and the shared clock
// arithmetic. The division search is the pure-integer replica of
// hal_utils_calc_clk_div_frac_accurate; every expected value is
// hand-derived from the cited IDF sources.
package i2s

import "testing"

func TestI2SRegisterBaseS3(t *testing.T) {
	if i2sBase != 0x6000F000 || i2sStride != 0x1E000 {
		t.Fatalf("i2s base/stride = %#x/%#x (reg_base.h:21, i2s_reg.h:14)", i2sBase, i2sStride)
	}
	if got := bmChipReg(1, i2sRegTxConf); got != 0x6002D000+0x24 {
		t.Fatalf("bmChipReg(1, TX_CONF) = %#x, want 0x6002D024", got)
	}
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"RX_CONF", i2sRegRxConf, 0x20},
		{"TX_CONF", i2sRegTxConf, 0x24},
		{"RX_CONF1", i2sRegRxConf1, 0x28},
		{"TX_CONF1", i2sRegTxConf1, 0x2C},
		{"RX_CLKM_CONF", i2sRegRxClkm, 0x30},
		{"TX_CLKM_CONF", i2sRegTxClkm, 0x34},
		{"RX_CLKM_DIV_CONF", i2sRegRxDiv, 0x38},
		{"TX_CLKM_DIV_CONF", i2sRegTxDiv, 0x3C},
		{"RX_TDM_CTRL", i2sRegRxTdm, 0x50},
		{"TX_TDM_CTRL", i2sRegTxTdm, 0x54},
		{"RXEOF_NUM", i2sRegRxEofNum, 0x64},
	} {
		if tc.got != tc.want {
			t.Errorf("%s offset = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if sysPeripClkEn0 != 0x18 || sysPeripClkEn1 != 0x1C ||
		sysPeripRstEn0 != 0x20 || sysPeripRstEn1 != 0x24 ||
		sysI2S0Bit != 1<<4 || sysI2S1Bit != 1<<21 {
		t.Fatal("SYSTEM clock/reset gate facts drifted")
	}
}

func TestI2SFieldBitsS3(t *testing.T) {
	// CONF layout (i2s_struct.h rx_conf/tx_conf).
	if i2sConfReset != 1<<0 || i2sConfFifoRst != 1<<1 || i2sConfStart != 1<<2 ||
		i2sConfSlaveMod != 1<<3 || i2sConfMono != 1<<5 || i2sConfChanEq != 1<<6 ||
		i2sConfBigEnd != 1<<7 || i2sConfUpdate != 1<<8 || i2sConfMonoFst != 1<<9 {
		t.Fatal("conf low bits drifted")
	}
	if i2sConfLeftAln != 1<<15 || i2sConfWsPol != 1<<17 || i2sConfBitOrder != 1<<18 ||
		i2sConfTdmEn != 1<<19 || i2sConfPdmEn != 1<<20 || i2sConfSigLoop != 1<<27 {
		t.Fatal("conf high bits drifted")
	}
	// CONF1 masks with value-1 packing (i2s_ll.h:519-620).
	if i2sConf1WsWidthMsk != 0x7F || i2sConf1BckDivMsk != 0x3F<<7 ||
		i2sConf1BitsModMsk != 0x1F<<13 || i2sConf1HalfMsk != 0x3F<<18 ||
		i2sConf1ChanBitsMsk != 0x1F<<24 || i2sConf1MsbShift != 1<<29 {
		t.Fatal("conf1 field masks drifted")
	}
	if i2sTdmChanEnMsk != 0xFFFF || i2sTdmTotMsk != 0xF<<16 {
		t.Fatal("tdm fields drifted")
	}
	// CLKM_CONF / DIV_CONF (i2s_struct.h tx_clkm_conf, tx_clkm_div_conf).
	if i2sClkDivNumMsk != 0xFF || i2sClkActive != 1<<26 || i2sClkSrcMsk != 0x3<<27 ||
		i2sClkCoreEn != 1<<29 || i2sClkMclkSel != 1<<29 {
		t.Fatal("clkm fields drifted")
	}
	if i2sClkDivZMsk != 0x1FF || i2sClkDivYMsk != 0x1FF<<9 ||
		i2sClkDivXMsk != 0x1FF<<18 || i2sClkDivYn1 != 1<<27 {
		t.Fatal("div fields drifted")
	}
	// GPIO matrix and IO_MUX map.
	if i2sGpioBase != 0x60004000 || i2sIoMuxBase != 0x60009000 || i2sIoMuxFirst != 0x04 ||
		i2sGpioEnW1TS != 0x24 || i2sGpioEn1W1TS != 0x30 ||
		i2sGpioOutSel != 0x554 || i2sGpioInSel != 0x154 {
		t.Fatal("gpio matrix map drifted")
	}
	if i2sOutSelMask != 0x1FF || i2sInSelMask != 0x3F || i2sSigInSelB != 1<<7 ||
		i2sIoMuxFunIE != 1<<9 || i2sIoMuxMcuSel != 0x7<<12 || i2sIoMuxFuncGPIO != 1 {
		t.Fatal("gpio/io_mux fields drifted")
	}
	if i2sCyclesPerMs != 40_000 || i2sCyclesPerUs != 40 {
		t.Fatal("cycle scale drifted")
	}
}

func TestI2SSignalsS3(t *testing.T) {
	mclk, bck, ws, sd := bmChipSigs(0)
	if mclk != 23 || bck != 22 || ws != 24 || sd != 25 {
		t.Fatalf("port0 sigs = %d,%d,%d,%d", mclk, bck, ws, sd)
	}
	rxbck, rxws := bmChipRxSigs(0)
	if rxbck != 26 || rxws != 27 {
		t.Fatalf("port0 rx sigs = %d,%d", rxbck, rxws)
	}
	mclk, bck, ws, sd = bmChipSigs(1)
	if mclk != 21 || bck != 28 || ws != 29 || sd != 30 {
		t.Fatalf("port1 sigs = %d,%d,%d,%d", mclk, bck, ws, sd)
	}
	rxbck, rxws = bmChipRxSigs(1)
	if rxbck != 31 || rxws != 32 {
		t.Fatalf("port1 rx sigs = %d,%d", rxbck, rxws)
	}
	// The DEST hook is a no-op on the S3 (no such register).
	bmChipSetDmaDest(0, true)
	bmChipSetDmaDest(1, false)
}

func TestI2STimingS3(t *testing.T) {
	// 16 kHz stereo 16-bit: mclk 4.096 MHz from 40 MHz XTAL = 9 + 0.765625
	d, ok := calcMclkDiv(40_000_000, 16_000*256)
	if !ok || d.integ != 9 || d.numer == 0 || d.denom == 0 {
		t.Fatalf("calcMclkDiv(16k) = %+v ok=%v", d, ok)
	}
	got := actualMclkHz(40_000_000, d)
	if got < 4_095_000 || got > 4_097_000 {
		t.Fatalf("actualMclkHz(16k) = %d", got)
	}
	if bckDiv(got, 16_000*2*16) != 8 {
		t.Fatalf("bckDiv = %d, want 8", bckDiv(got, 16_000*2*16))
	}
	x, y, z, yn1 := packMclkDiv(d)
	if z == 0 || x == 0 {
		t.Fatalf("packMclkDiv = %d,%d,%d,%d", x, y, z, yn1)
	}
	if !mclkDivFeasible(40_000_000, 16_000*256) {
		t.Fatal("16k mclk should be feasible")
	}
	if mclkDivFeasible(40_000_000, 25_000_000) {
		t.Fatal("25M mclk should not be feasible")
	}
	// 48 kHz 32-bit: bck_div = 12.288M / 3.072M = 4, fits the 6-bit field.
	d48, ok := calcMclkDiv(40_000_000, 48_000*256)
	if !ok {
		t.Fatal("48k mclk division should be feasible")
	}
	if bd := bckDiv(actualMclkHz(40_000_000, d48), 48_000*2*32); bd != 4 {
		t.Fatalf("48k bckDiv = %d, want 4", bd)
	}
	if _, ok := calcMclkDiv(40_000_000, 100); ok {
		t.Fatal("absurdly low mclk should be rejected")
	}
}
