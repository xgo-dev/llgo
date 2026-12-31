package spi

import "testing"

// TestSpiPreDiv pins the source pre-divider the IDF driver picks
// (s_spi_find_clock_src_pre_div, esp_driver_spi/src/gpspi/spi_master.c:411):
// the 480 MHz BBPLL source over the 80 MHz peripheral ceiling means all four
// accepted rates divide by six into the peripheral (480/6 = 80 MHz), with
// the master divider stage unused.
func TestSpiPreDiv(t *testing.T) {
	for _, tc := range []struct {
		hz  uint32
		pre uint32
	}{
		{Freq80MHz, 6},
		{Freq40MHz, 6},
		{Freq20MHz, 6},
		{Freq10MHz, 6},
		{Freq400KHz, 6},
	} {
		if got := spiPreDiv(tc.hz); got != tc.pre {
			t.Fatalf("spiPreDiv(%d) = %d, want %d", tc.hz, got, tc.pre)
		}
	}
}

// TestSpiClockReg pins the CLOCK register images spi_ll_master_cal_clock
// produces for the four accepted rates at fapb = 80 MHz: 80 MHz is the
// clk_equ_sysclk bypass, the others are /2, /4 and /8 with pre = 1 and the
// full-period counter (h == l == n, the 50 % duty the driver's 128/256
// gives).
func TestSpiClockReg(t *testing.T) {
	const fapb = 80_000_000
	for _, tc := range []struct {
		hz  uint32
		reg uint32
	}{
		{Freq80MHz, spiClkEquSysclk},
		{Freq40MHz, 1<<0 | 0<<6 | 1<<12}, // l=2,h=1,n=2, pre=1
		{Freq20MHz, 3<<0 | 1<<6 | 3<<12}, // l=4,h=2,n=4, pre=1
		{Freq10MHz, 7<<0 | 3<<6 | 7<<12}, // l=8,h=4,n=8, pre=1
		{Freq400KHz, 49<<0 | 24<<6 | 49<<12 | 3<<18}, // l=50,h=25,n=50, pre=4
	} {
		if got := spiClockReg(fapb, tc.hz); got != tc.reg {
			t.Fatalf("spiClockReg(80MHz, %d) = 0x%08X, want 0x%08X", tc.hz, got, tc.reg)
		}
	}
}

// TestSpiActualFreqKHz pins the actual-frequency echo: the four accepted
// rates reproduce exactly, so the diagnostic reports the configuration.
func TestSpiActualFreqKHz(t *testing.T) {
	for _, tc := range []struct {
		hz  uint32
		khz int32
	}{
		{Freq80MHz, 80000},
		{Freq40MHz, 40000},
		{Freq20MHz, 20000},
		{Freq10MHz, 10000},
		{Freq400KHz, 400},
	} {
		if got := spiActualFreqKHz(tc.hz); got != tc.khz {
			t.Fatalf("spiActualFreqKHz(%d) = %d, want %d", tc.hz, got, tc.khz)
		}
	}
}
