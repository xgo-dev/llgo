//go:build esp32s3

// Host checks for the ESP32-S3 SPI register table (the file carries only the
// chip tag, so a hosted `go test -tags esp32s3` compiles it). Every value is
// cross-checked against the IDF headers cited in spi_regs_esp32s3.go.
package spi

import "testing"

// TestSPI2RegisterBaseS3 pins the GPSPI2 window and register offsets
// (spi_reg.h, i=2).
func TestSPI2RegisterBaseS3(t *testing.T) {
	if spi2Base != 0x60024000 {
		t.Fatalf("spi2Base = %#x, want 0x60024000 (reg_base.h:38)", spi2Base)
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
		{"CLK_GATE", spiRegClkGate, 0xE8},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s offset = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
}

// TestSPI2FieldBitsS3 pins the field masks the transaction engine writes.
func TestSPI2FieldBitsS3(t *testing.T) {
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
		{"dma_conf.rst_bits", spiDmaConfRxAfiforst | spiDmaConfBufAfiforst, 1<<29 | 1<<30},
		{"dma_conf.disable", spiDmaConfDisableMask, 1<<21 | 1<<27 | 1<<28},
		{"int.trans_done", spiIntTransDone, 1 << 12},
		{"clk_gate.power", spiClkGateClkEn | spiClkGateMstClkActive | spiClkGateMstClkSel, 0x7},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
}

// TestSPI2ClockTreeS3 pins the SYSTEM block addresses and the APB source
// fact (clk_tree_defs.h:362 SPI_CLK_SRC_DEFAULT = APB 80 MHz).
func TestSPI2ClockTreeS3(t *testing.T) {
	if systemBaseSPI != 0x600c0000 || systemPeripClkEn0 != 0x18 || systemPeripRstEn0 != 0x20 {
		t.Fatalf("SYSTEM block drifted: %#x %#x %#x", systemBaseSPI, systemPeripClkEn0, systemPeripRstEn0)
	}
	if systemSPI2ClkEn != 1<<6 || systemSPI2RstBit != 1<<6 {
		t.Fatalf("SPI2 clock/reset bits drifted: %#x %#x", systemSPI2ClkEn, systemSPI2RstBit)
	}
	if spiSourceHzAPB != 80_000_000 {
		t.Fatalf("spiSourceHzAPB = %d, want 80 MHz", spiSourceHzAPB)
	}
}

// TestSPI2ActualFreqS3 pins the actual-frequency echo for the four accepted
// rates at fapb = APB 80 MHz.
func TestSPI2ActualFreqS3(t *testing.T) {
	for _, tc := range []struct {
		hz  uint32
		khz int32
	}{
		{Freq10MHz, 10000},
		{Freq20MHz, 20000},
		{Freq40MHz, 40000},
		{Freq80MHz, 80000},
	} {
		if got := spiActualFreqKHzChip(tc.hz); got != tc.khz {
			t.Fatalf("spiActualFreqKHzChip(%d) = %d, want %d", tc.hz, got, tc.khz)
		}
	}
}

// TestSPI2RoutingS3 pins the GPIO matrix arithmetic: signal indices and the
// per-pin selector addresses the route helpers compute.
func TestSPI2RoutingS3(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  uint32
		want uint32
	}{
		{"sig CK", spiSigCK, 101},
		{"sig Q", spiSigQ, 102},
		{"sig D", spiSigD, 103},
		{"sig CS0", spiSigCS, 110},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s = %d, want %d (gpio_sig_map.h:185-204)", tc.name, tc.got, tc.want)
		}
	}
	if got := spiGpioBase + spiGpioOutSel + uintptr(11)*4; got != 0x60004580 {
		t.Fatalf("OUT_SEL(11) = %#x, want 0x60004580", got)
	}
	if got := spiGpioBase + spiGpioInSel + uintptr(spiSigQ)*4; got != 0x600042EC {
		t.Fatalf("IN_SEL(102) = %#x, want 0x600042EC", got)
	}
	if spiGpioBase != 0x60004000 || spiIoMuxBase != 0x60009000 || spiIoMuxFirstOff != 0x04 {
		t.Fatalf("GPIO/IO_MUX bases drifted: %#x %#x %#x", spiGpioBase, spiIoMuxBase, spiIoMuxFirstOff)
	}
	if spiGpioEnW1TS != 0x24 || spiGpioEnW1TC != 0x28 ||
		spiGpioEnW1TS1 != 0x30 || spiGpioEnW1TC1 != 0x34 {
		t.Fatalf("ENABLE W1T offsets drifted: %#x %#x %#x %#x",
			spiGpioEnW1TS, spiGpioEnW1TC, spiGpioEnW1TS1, spiGpioEnW1TC1)
	}
	if spiOutSelMask != 0x1FF || spiInSelMask != 0x3F || spiSigInSelB != 1<<7 {
		t.Fatalf("selector masks drifted: %#x %#x %#x", spiOutSelMask, spiInSelMask, spiSigInSelB)
	}
	if spiFifoBytes != 64 {
		t.Fatalf("spiFifoBytes = %d, want 64 (SOC_SPI_MAXIMUM_BUFFER_SIZE)", spiFifoBytes)
	}
}

// TestSPI2PinOKS3 pins the usable pad set: 0..48 minus the four holes at
// 22..25 (soc_caps.h:186,193).
func TestSPI2PinOKS3(t *testing.T) {
	for pin := int32(-1); pin <= 50; pin++ {
		want := pin >= 0 && pin <= 48 && !(pin >= 22 && pin <= 25)
		if got := spiPinOK(pin); got != want {
			t.Fatalf("spiPinOK(%d) = %v, want %v", pin, got, want)
		}
	}
}

// fakeSPIRegs is a plain word map standing in for the register window: set
// and clear are the read-modify-write pairs the mmio accessors perform.
type fakeSPIRegs struct{ words map[uintptr]uint32 }

func newFakeSPIRegs() *fakeSPIRegs { return &fakeSPIRegs{words: map[uintptr]uint32{}} }

func (f *fakeSPIRegs) read(addr uintptr) uint32        { return f.words[addr] }
func (f *fakeSPIRegs) write(addr uintptr, v uint32)    { f.words[addr] = v }
func (f *fakeSPIRegs) set(addr uintptr, mask uint32)   { f.words[addr] |= mask }
func (f *fakeSPIRegs) clear(addr uintptr, mask uint32) { f.words[addr] &^= mask }

// TestSPIClockSeqS3 drives the S3 SPI2 clock bring-up through the register
// window: bus clock gate, reset pulse, clock gate and the CLOCK divider.
func TestSPIClockSeqS3(t *testing.T) {
	r := newFakeSPIRegs()
	spiClockInit(r, 1_000_000)
	if r.words[systemBaseSPI+systemPeripClkEn0]&systemSPI2ClkEn == 0 {
		t.Fatal("spiClockInit did not gate the SPI2 bus clock")
	}
	if r.words[systemBaseSPI+systemPeripRstEn0]&systemSPI2RstBit != 0 {
		t.Fatal("spiClockInit left the SPI2 reset asserted")
	}
	if got := r.words[spi2Base+spiRegClkGate]; got&(spiClkGateClkEn|spiClkGateMstClkActive|spiClkGateMstClkSel) !=
		spiClkGateClkEn|spiClkGateMstClkActive|spiClkGateMstClkSel {
		t.Fatalf("SPI_CLK_GATE = %#x, want clk_en|mst_clk_active|mst_clk_sel", got)
	}
	if got := r.words[spi2Base+spiRegClock]; got != spiClockReg(spiSourceHzAPB, 1_000_000) {
		t.Fatalf("SPI_CLOCK = %#x, want %#x", got, spiClockReg(spiSourceHzAPB, 1_000_000))
	}

	spiClockSet(r, 10_000_000)
	if got := r.words[spi2Base+spiRegClock]; got != spiClockReg(spiSourceHzAPB, 10_000_000) {
		t.Fatalf("SPI_CLOCK after set = %#x, want %#x", got, spiClockReg(spiSourceHzAPB, 10_000_000))
	}

	spiBusReset(r)
	if r.words[systemBaseSPI+systemPeripRstEn0]&systemSPI2RstBit != 0 {
		t.Fatal("spiBusReset left the SPI2 reset asserted")
	}
}
