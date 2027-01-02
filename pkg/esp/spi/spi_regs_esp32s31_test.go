//go:build esp32s31

// Host checks for the ESP32-S31 SPI register table and clock sequence. The
// register window is a fake spiReg; expected clock-tree words and CLOCK
// images are derived independently from the IDF field layout cited in
// spi_regs_esp32s31.go and spi_timing.go.
package spi

import "testing"

// fakeSPIRegsS31 records every access so the tests can assert both final
// register contents and the reset-pulse ordering.
type fakeSPIRegsS31 struct {
	words map[uintptr]uint32
	ops   []string
}

func newFakeSPIRegsS31(init map[uintptr]uint32) *fakeSPIRegsS31 {
	f := &fakeSPIRegsS31{words: map[uintptr]uint32{}}
	for k, v := range init {
		f.words[k] = v
	}
	return f
}

func (f *fakeSPIRegsS31) read(addr uintptr) uint32 { return f.words[addr] }
func (f *fakeSPIRegsS31) write(addr uintptr, v uint32) {
	f.ops = append(f.ops, "write")
	f.words[addr] = v
}
func (f *fakeSPIRegsS31) set(addr uintptr, mask uint32) {
	f.ops = append(f.ops, "set")
	f.words[addr] |= mask
}
func (f *fakeSPIRegsS31) clear(addr uintptr, mask uint32) {
	f.ops = append(f.ops, "clear")
	f.words[addr] &^= mask
}

// TestSPIS31RegisterTable pins the GPSPI2 window, HP_SYS_CLKRST control word
// and GPIO-matrix facts (reg_base.h, hp_sys_clkrst_reg.h, gpio_sig_map.h).
func TestSPIS31RegisterTable(t *testing.T) {
	if spi2Base != 0x2038F000 {
		t.Fatalf("spi2Base = %#x, want 0x2038F000 (DR_REG_GPSPI2_BASE)", spi2Base)
	}
	if hpClkrstBase != 0x20587000 || hpClkrstGpspi2Ctrl0 != 0x6C {
		t.Fatalf("GPSPI2 clkrst word drifted: base %#x off %#x", hpClkrstBase, hpClkrstGpspi2Ctrl0)
	}
	if hpGpspi2SysClkEn != 1<<0 || hpGpspi2ApbClkEn != 1<<1 || hpGpspi2RstEn != 1<<2 {
		t.Fatalf("GPSPI2 enable bits drifted: %#x %#x %#x", hpGpspi2SysClkEn, hpGpspi2ApbClkEn, hpGpspi2RstEn)
	}
	if hpGpspi2ClkSrcBBPLL != 2<<4 || hpGpspi2HsClkEn != 1<<6 || hpGpspi2MstClkEn != 1<<23 {
		t.Fatalf("GPSPI2 clock bits drifted: %#x %#x %#x", hpGpspi2ClkSrcBBPLL, hpGpspi2HsClkEn, hpGpspi2MstClkEn)
	}
	if hpGpspi2HsDivShift != 7 || hpGpspi2HsDivMask != 0xFF<<7 ||
		hpGpspi2MstDivShift != 15 || hpGpspi2MstDivMask != 0xFF<<15 {
		t.Fatalf("GPSPI2 divider fields drifted: hs %d/%#x mst %d/%#x",
			hpGpspi2HsDivShift, hpGpspi2HsDivMask, hpGpspi2MstDivShift, hpGpspi2MstDivMask)
	}
	if spiSigCK != 53 || spiSigQ != 54 || spiSigD != 55 || spiSigCS != 62 {
		t.Fatalf("SPI2 signal indices drifted: %d %d %d %d", spiSigCK, spiSigQ, spiSigD, spiSigCS)
	}
	if spiFifoBytes != 64 {
		t.Fatalf("spiFifoBytes = %d, want 64 (SOC_SPI_MAXIMUM_BUFFER_SIZE)", spiFifoBytes)
	}
}

// TestSPIS31PinOK pins the usable pad set: 0..61 minus GPIO29 and GPIO41
// (soc_caps.h:242).
func TestSPIS31PinOK(t *testing.T) {
	for pin := int32(-2); pin <= 64; pin++ {
		want := pin >= 0 && pin < 62 && pin != 29 && pin != 41
		if got := spiPinOK(pin); got != want {
			t.Fatalf("spiPinOK(%d) = %v, want %v", pin, got, want)
		}
	}
}

// TestSPIS31ClockInit drives spiClockInit through the register window at
// 40 MHz (80 MHz peripheral source after the /6 pre-divider): the control
// word must drop the old HS/MST dividers and source select, switch to the
// BBPLL source, enable every clock stage, program HS div = 5, pulse the
// module reset, and load the CLOCK image 0x1001 (l=2, h=1, n=2, pre=1).
func TestSPIS31ClockInit(t *testing.T) {
	const clk = hpClkrstBase + hpClkrstGpspi2Ctrl0
	r := newFakeSPIRegsS31(map[uintptr]uint32{clk: 0x2AD53F})
	spiClockInit(r, 40_000_000)

	if got := r.words[clk]; got != 0x008002EB {
		t.Fatalf("GPSPI2_CTRL0 = %#x, want 0x008002EB", got)
	}
	if got := r.words[spi2Base+spiRegClock]; got != 0x1001 {
		t.Fatalf("SPI_CLOCK = %#x, want 0x1001 (40 MHz from 80 MHz source)", got)
	}
	wantOps := []string{"write", "set", "clear", "write"}
	if len(r.ops) != len(wantOps) {
		t.Fatalf("ops = %v, want %v", r.ops, wantOps)
	}
	for i, op := range wantOps {
		if r.ops[i] != op {
			t.Fatalf("ops = %v, want %v", r.ops, wantOps)
		}
	}
}

// TestSPIS31ClockInit80MHz checks the full-rate case: 80 MHz from the
// 80 MHz source takes the clk_equ_sysclk bypass image.
func TestSPIS31ClockInit80MHz(t *testing.T) {
	const clk = hpClkrstBase + hpClkrstGpspi2Ctrl0
	r := newFakeSPIRegsS31(map[uintptr]uint32{clk: 0})
	spiClockInit(r, 80_000_000)
	if got := r.words[spi2Base+spiRegClock]; got != 0x80000000 {
		t.Fatalf("SPI_CLOCK(80MHz) = %#x, want clk_equ_sysclk 0x80000000", got)
	}
	if got := r.words[clk]; got != 0x008002E3 {
		t.Fatalf("GPSPI2_CTRL0 = %#x, want 0x008002E3", got)
	}
}

// TestSPIS31ClockSet checks the divider reprogramming path: only the HS
// divider field changes, and a target that needs the fallback pre-divider
// (17 for a 480 MHz/17 source) still produces the bypass CLOCK image.
func TestSPIS31ClockSet(t *testing.T) {
	const clk = hpClkrstBase + hpClkrstGpspi2Ctrl0

	r := newFakeSPIRegsS31(map[uintptr]uint32{clk: 0x00FF7F30})
	spiClockSet(r, 40_000_000)
	if got := r.words[clk]; got != 0x00FF02B0 {
		t.Fatalf("GPSPI2_CTRL0 after set = %#x, want 0x00FF02B0", got)
	}
	if got := r.words[spi2Base+spiRegClock]; got != 0x1001 {
		t.Fatalf("SPI_CLOCK after set = %#x, want 0x1001", got)
	}
	if len(r.ops) != 2 || r.ops[0] != "write" || r.ops[1] != "write" {
		t.Fatalf("spiClockSet ops = %v, want two writes (ctrl then CLOCK)", r.ops)
	}

	const hz = 480_000_000 / 17 // spiPreDiv falls back to minPre = 17
	r2 := newFakeSPIRegsS31(map[uintptr]uint32{clk: 0x12345678})
	spiClockSet(r2, hz)
	if got := r2.words[clk]; got != 0x12340878 {
		t.Fatalf("GPSPI2_CTRL0 for pre=17 = %#x, want 0x12340878", got)
	}
	if got := r2.words[spi2Base+spiRegClock]; got != 0x80000000 {
		t.Fatalf("SPI_CLOCK for pre=17 = %#x, want 0x80000000", got)
	}
}

// TestSPIS31BusReset pulses the module reset bit and leaves the rest of the
// control word intact.
func TestSPIS31BusReset(t *testing.T) {
	const clk = hpClkrstBase + hpClkrstGpspi2Ctrl0
	r := newFakeSPIRegsS31(map[uintptr]uint32{clk: 0x800002E0})
	spiBusReset(r)
	if got := r.words[clk]; got != 0x800002E0 {
		t.Fatalf("GPSPI2_CTRL0 after reset = %#x, want 0x800002E0", got)
	}
	if len(r.ops) != 2 || r.ops[0] != "set" || r.ops[1] != "clear" {
		t.Fatalf("spiBusReset ops = %v, want set then clear", r.ops)
	}
}

// TestSPIS31ActualFreq pins the actual-frequency echo at the S31 480 MHz
// source (80 MHz peripheral input after /6).
func TestSPIS31ActualFreq(t *testing.T) {
	for _, tc := range []struct {
		hz  uint32
		khz int32
	}{
		{80_000_000, 80000},
		{40_000_000, 40000},
		{20_000_000, 20000},
		{10_000_000, 10000},
	} {
		if got := spiActualFreqKHzChip(tc.hz); got != tc.khz {
			t.Fatalf("spiActualFreqKHzChip(%d) = %d, want %d", tc.hz, got, tc.khz)
		}
	}
}
