//go:build esp32s31

// Host checks for the S31 register table (the file carries only the chip
// tag, so a hosted `go test -tags esp32s31` compiles it). These pin the
// transcribed constants - every value is cross-checked against the IDF
// headers cited in spi_regs_esp32s31.go - so a transcription slip shows up
// here instead of on a board.
package spi

import "testing"

// TestSPI2RegisterBase pins the GPSPI2 window and the register offsets the
// driver touches (spi_reg.h, i=2).
func TestSPI2RegisterBase(t *testing.T) {
	if spi2Base != 0x2038F000 {
		t.Fatalf("spi2Base = %#x, want 0x2038F000 (reg_base.h:36)", spi2Base)
	}
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"CMD", spiRegCmd, 0x00},
		{"CLOCK", spiRegClock, 0x0C},
		{"USER", spiRegUser, 0x10},
		{"USER1", spiRegUser1, 0x14},
		{"MS_DLEN", spiRegMsDlen, 0x1C},
		{"MISC", spiRegMisc, 0x20},
		{"DIN_MODE", spiRegDinMode, 0x24},
		{"DMA_CONF", spiRegDmaConf, 0x30},
		{"DMA_INT_CLR", spiRegIntClr, 0x38},
		{"DMA_INT_RAW", spiRegIntRaw, 0x3C},
		{"W0", spiRegW0, 0x98},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s offset = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
}

// TestSPI2FieldBits pins the field masks the transaction engine writes.
func TestSPI2FieldBits(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  uint32
		want uint32
	}{
		{"cmd.update", spiCmdUpdate, 1 << 23},
		{"cmd.usr", spiCmdUsr, 1 << 24},
		{"user.doutdin", spiUserDoutdin, 1 << 0},
		{"user.cs_hold", spiUserCsHold, 1 << 6},
		{"user.cs_setup", spiUserCsSetup, 1 << 7},
		{"user.ck_out_edge", spiUserCkOutEdge, 1 << 9},
		{"user.sio", spiUserSio, 1 << 17},
		{"user.usr_mosi", spiUserMosi, 1 << 27},
		{"user.usr_miso", spiUserMiso, 1 << 28},
		{"misc.cs_all_dis", spiMiscCsAllDis, 0x3F},
		{"misc.ck_idle_edge", spiMiscCkIdleEdge, 1 << 29},
		{"misc.cs_keep_active", spiMiscCsKeepActive, 1 << 30},
		{"dma_conf.rst_bits", spiDmaConfRxAfiforst | spiDmaConfBufAfiforst, 1<<30 | 1<<31},
		{"int.trans_done", spiIntTransDone, 1 << 12},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
}

// TestSPI2ClockTree pins the HP_SYS_CLKRST control bits (GPSPI2_CTRL0).
func TestSPI2ClockTree(t *testing.T) {
	if hpClkrstBase+hpClkrstGpspi2Ctrl0 != 0x2058706C {
		t.Fatalf("GPSPI2_CTRL0 = %#x, want 0x2058706C (reg_base.h:79 + hp_sys_clkrst_reg.h:1120)", hpClkrstBase+hpClkrstGpspi2Ctrl0)
	}
	if hpGpspi2ClkSrcBBPLL != 2<<4 {
		t.Fatalf("clk_src BBPLL encoding = %#x, want 2<<4", hpGpspi2ClkSrcBBPLL)
	}
	if hpGpspi2HsDivShift != 7 || hpGpspi2MstDivShift != 15 {
		t.Fatalf("div shifts = %d/%d, want 7/15 (hs [14:7], mst [22:15])", hpGpspi2HsDivShift, hpGpspi2MstDivShift)
	}
}

// TestSPI2Routing pins the GPIO matrix arithmetic: signal indices and the
// per-pin selector addresses the route helpers compute.
func TestSPI2Routing(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  uint32
		want uint32
	}{
		{"sig CK", spiSigCK, 53},
		{"sig Q", spiSigQ, 54},
		{"sig D", spiSigD, 55},
		{"sig CS0", spiSigCS, 62},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s = %d, want %d (gpio_sig_map.h:119-138)", tc.name, tc.got, tc.want)
		}
	}
	// pad 11 (the demo's MOSI): OUT_SEL at 0xaf4 + 4*11, IN_SEL for the
	// MISO signal 54 at 0x2f4 + 4*54.
	if got := spiGpioBase + spiGpioOutSel + uintptr(11)*4; got != 0x20583B20 {
		t.Fatalf("OUT_SEL(11) = %#x, want 0x20583B20", got)
	}
	if got := spiGpioBase + spiGpioInSel + uintptr(spiSigQ)*4; got != 0x205833CC {
		t.Fatalf("IN_SEL(54) = %#x, want 0x205833CC", got)
	}
	if spiOutSelMask != 0x1FF || spiInSelMask != 0xFF || spiSigInSelB != 1<<9 {
		t.Fatalf("selector masks drifted: %#x %#x %#x", spiOutSelMask, spiInSelMask, spiSigInSelB)
	}
	if spiFifoBytes != 64 {
		t.Fatalf("spiFifoBytes = %d, want 64 (SOC_SPI_MAXIMUM_BUFFER_SIZE)", spiFifoBytes)
	}
}
