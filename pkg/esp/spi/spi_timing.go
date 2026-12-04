package spi

// The master clock divider, ported from the ESP-IDF driver so the baremetal
// backend produces exactly the four rates the binding accepts (Freq10MHz ..
// Freq80MHz) with the same register values the IDF path programs.
//
// Two stages, matching the S31 clock tree:
//
//  1. a source pre-divider in HP_SYS_CLKRST.GPSPI2_CTRL0 - hs_clk_div_num
//     (spi_ll_clk_source_pre_div, esp_hal_gpspi/esp32s31/include/hal/
//     spi_ll.h:186) divides the 480 MHz BBPLL source (SPI_CLK_SRC_DEFAULT =
//     SOC_MOD_CLK_BBPLL, soc/esp32s31/include/soc/clk_tree_defs.h:408;
//     BBPLL = 480 MHz, clk_tree_defs.h:46) before it enters the peripheral;
//
//  2. the peripheral's own CLOCK register divider - the clkcnt_n / clkcnt_h
//     / clkcnt_l / clkdiv_pre fields spi_ll_master_cal_clock programs
//     (esp_hal_gpspi/esp32s31/include/hal/spi_ll.h:849).
//
// The pre-divider is chosen like the IDF driver's
// s_spi_find_clock_src_pre_div (esp_driver_spi/src/gpspi/spi_master.c:411):
// the smallest divisor that brings the peripheral input to or below the
// 80 MHz hardware ceiling (SPI_PERIPH_SRC_FREQ_MAX, spi_master.c:154) and
// divides the source-to-target ratio exactly, so the periph divider lands
// on the exact rate. For the four accepted rates this always selects
// hs_div 6 (480/6 = 80 MHz into the peripheral, master divider 1).
const (
	spiSourceHz       uint32 = 480_000_000
	spiPeriphSrcMaxHz uint32 = 80_000_000
	spiMaxPreDiv      uint32 = 256 // SPI_LL_SRC_PRE_DIV_MAX = MST_CLK_DIV_NUM+1
	spiDutyCycle      uint32 = 128 // 50 %, the driver's default (spi_master.c:499)

	// spiClkEquSysclk is CLOCK.clk_equ_sysclk (spi_clock_reg_t bit 31,
	// spi_reg.h SPI_CLOCK_REG), the divider bypass.
	spiClkEquSysclk uint32 = 1 << 31

	// spiClkMaxPreDivNum is SPI_LL_MAX_PRE_DIV_NUM = SPI_CLKDIV_PRE+1
	// (spi_ll.h:49), the CLOCK register pre-divider's ceiling. The CLOCK
	// register field shifts themselves (spiClkCntLShift and friends) live
	// in spi_regs_esp32s31.go next to the offsets, so spiActualFreqKHz
	// below uses the field positions by number instead.
	spiClkMaxPreDivNum uint32 = 16

	// periphDivMax is SPI_LL_PERIPH_CLK_DIV_MAX (spi_ll.h:43), the largest
	// total division the CLOCK register can express.
	periphDivMax = 64 * 16
)

// spiPreDiv picks the source pre-divider (1 means "not divided"). The
// mst_div stage stays at 1: without input-delay timing tuning the driver
// never uses it (spi_master.c:421).
func spiPreDiv(targetHz uint32) uint32 {
	total := spiSourceHz / targetHz
	minPre := (spiSourceHz + spiPeriphSrcMaxHz - 1) / spiPeriphSrcMaxHz
	for pre := minPre; pre <= total && pre <= spiMaxPreDiv; pre++ {
		if total%pre == 0 && total/pre <= periphDivMax {
			return pre
		}
	}
	return minPre
}

// spiClockReg is one CLOCK register image: fapb divided down to targetHz by
// the peripheral's integer divider, or the clk_equ_sysclk bypass when the
// target is the full peripheral input rate. The algorithm (and the values it
// produces for the four accepted rates) is spi_ll_master_cal_clock
// (spi_ll.h:849) at the driver's 128/256 duty cycle; "In hw, n, h and l are
// 1-64, pre is 1-8K. Value written to register is one lower than used value."
func spiClockReg(fapb, targetHz uint32) uint32 {
	if targetHz > fapb/4*3 {
		// spi_ll_master_cal_clock: "Using Fapb directly will give us the
		// best result here" - clk_equ_sysclk, all dividers 0.
		return spiClkEquSysclk
	}
	var bestN, bestPre uint32
	bestErr := -1
	for n := uint32(2); n <= 64; n++ {
		// Effectively, this does pre=round((fapb/n)/hz) (the hal's comment).
		pre := (fapb/n + targetHz/2) / targetHz
		if pre == 0 {
			pre = 1
		}
		if pre > spiClkMaxPreDivNum {
			pre = spiClkMaxPreDivNum
		}
		errval := int(fapb/(pre*n)) - int(targetHz)
		if errval < 0 {
			errval = -errval
		}
		if bestN == 0 || errval <= bestErr {
			bestErr = errval
			bestN = n
			bestPre = pre
		}
	}
	// This effectively does round((duty_cycle*n)/256) (the hal's comment);
	// at the 50 % duty both h and l land at n.
	h := (spiDutyCycle*bestN + 127) / 256
	if h == 0 {
		h = 1
	}
	return (bestN-1)<<0 | // clkcnt_l [5:0]
		(h-1)<<6 | // clkcnt_h [11:6]
		(bestN-1)<<12 | // clkcnt_n [17:12]
		(bestPre-1)<<18 // clkdiv_pre [21:18]
}

// spiActualFreqKHz reports the frequency the CLOCK register image actually
// produces, in kHz - the baremetal counterpart of spi_device_get_actual_freq
// (the configured rate is exact for the four accepted values, so this echoes
// the configuration; the call exists to pin the clock math in tests).
func spiActualFreqKHz(hz uint32) int32 {
	fapb := spiSourceHz / spiPreDiv(hz)
	reg := spiClockReg(fapb, hz)
	if reg&spiClkEquSysclk != 0 {
		return int32(fapb / 1000)
	}
	pre := reg>>18&0x0F + 1 // clkdiv_pre [21:18]
	n := reg>>12&0x3F + 1   // clkcnt_n [17:12]
	return int32(fapb / (pre * n) / 1000)
}
