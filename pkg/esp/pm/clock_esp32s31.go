//go:build !esp32s3 && !esp32c3

package pm

// The ESP32-S31 CPU clock divider table, copied from IDF v6.1.1
// components/esp_hw_support/port/esp32s31/rtc_clk.c
// (rtc_clk_cpu_freq_to_cpll_mhz). The core runs from the 320 MHz CPLL and
// the HP_SYS_CLKRST block derives every other clock from it:
//
//	CPU MHz  cpu_div  mem_div  sys_div  apb_div   MEM     SYS     APB
//	320      1        2        3        2         160     106.67  53.33
//	160      2        1        2        2         160     80      40
//	80       4        1        1        2         80      80      40
//	53       6        1        1        1         53.33   53.33   53.33
//
// MEM = CPU/mem_div, SYS = CPU/sys_div, APB = SYS/apb_div. The rows also
// keep the CPLL constraints intact: MEM <= 160 MHz, SYS <= 106.67 MHz,
// APB <= 53.33 MHz.
//
// CPU 53 MHz is CPLL/6 = 53.33 MHz; the frequency is named by its integer
// part, matching the IDF table.
const (
	Freq320MHz = 320
	Freq160MHz = 160
	Freq80MHz  = 80
	Freq53MHz  = 53
)

// dividerSet is one row of the table: the four integer HP_SYS_CLKRST
// dividers. The register fields hold divider-1 (see dividerField and
// memDividerField).
type dividerSet struct {
	cpu, mem, sys, apb uint32
}

// dividerFor returns the CPLL divider row for mhz; ok is false when mhz is
// not one of the four table frequencies.
func dividerFor(mhz int) (divs dividerSet, ok bool) {
	switch mhz {
	case Freq320MHz:
		return dividerSet{cpu: 1, mem: 2, sys: 3, apb: 2}, true
	case Freq160MHz:
		return dividerSet{cpu: 2, mem: 1, sys: 2, apb: 2}, true
	case Freq80MHz:
		return dividerSet{cpu: 4, mem: 1, sys: 1, apb: 2}, true
	case Freq53MHz:
		return dividerSet{cpu: 6, mem: 1, sys: 1, apb: 1}, true
	}
	return dividerSet{}, false
}

// dividerField returns the value of the 8-bit div_num field shared by
// cpu_freq_ctrl0, sys_freq_ctrl0 and apb_freq_ctrl0: divider - 1 in bits
// [7:0]. The fractional numerator ([10:8]) and denominator ([13:11]) fields
// above it stay zero because every table row uses integer dividers.
func dividerField(divider uint32) uint32 { return (divider - 1) & 0xff }

// memDividerField returns the value of mem_freq_ctrl0's single div_num bit:
// 0 for divider 1, 1 for divider 2.
func memDividerField(divider uint32) uint32 { return (divider - 1) & 1 }

// apbFreqTenths returns the APB clock in 0.1 MHz units at cpuMHz, or 0 for
// a frequency outside the table. 53.33 MHz is 533 tenths, 40 MHz is 400.
func apbFreqTenths(cpuMHz int) int {
	switch cpuMHz {
	case Freq320MHz:
		return 533 // SYS 320/3, APB /2 = 53.33 MHz
	case Freq160MHz, Freq80MHz:
		return 400 // 160/2/2 and 80/1/2 = 40 MHz
	case Freq53MHz:
		return 533 // 320/6/1 = 53.33 MHz
	}
	return 0
}

// apbMaxFreq selects the CPU frequency for an APBFreqMax lock: the lowest
// supported frequency in [minMHz, maxMHz] whose APB clock is the highest
// one reachable in that range. For the S31 table that is 320 MHz when 320
// is in range (APB 53.33 MHz), 80 MHz in a {160, 80} range (both rows run
// APB at 40 MHz), and 53 MHz when only 53 reaches the 53.33 MHz APB clock.
//
// minMHz and maxMHz are validated table frequencies with minMHz <= maxMHz.
func apbMaxFreq(minMHz, maxMHz int) int {
	best := minMHz
	bestAPB := apbFreqTenths(minMHz)
	for _, mhz := range [...]int{Freq320MHz, Freq160MHz, Freq80MHz, Freq53MHz} {
		if mhz < minMHz || mhz > maxMHz {
			continue
		}
		apb := apbFreqTenths(mhz)
		if apb > bestAPB || (apb == bestAPB && mhz < best) {
			best, bestAPB = mhz, apb
		}
	}
	return best
}

// selectFreq applies the DFS policy: the CPU frequency selected for a
// configuration and the held CPUFreqMax / APBFreqMax locks.
func selectFreq(cfg Config, cpuMaxHeld, apbMaxHeld bool) int {
	if cpuMaxHeld {
		return cfg.MaxFreqMHz
	}
	if apbMaxHeld {
		return apbMaxFreq(cfg.MinFreqMHz, cfg.MaxFreqMHz)
	}
	return cfg.MinFreqMHz
}
