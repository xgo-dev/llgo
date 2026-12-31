//go:build esp32s3

package pm

// The ESP32-S3 CPU clock table, copied from ESP-IDF v6.1.1
// components/esp_hw_support/port/esp32s3/rtc_clk.c
// (rtc_clk_cpu_freq_mhz_to_config and rtc_clk_cpu_freq_to_pll_mhz). The
// 480 MHz BBPLL drives the CPU through SYSTEM_SYSCLK_CONF.SOC_CLK_SEL (PLL)
// and SYSTEM_CPU_PER_CONF.CPUPERIOD_SEL:
//
//	CPU MHz  CPUPERIOD_SEL  PLL divider  APB
//	240      2              2            80
//	160      1              3            80
//	80       0              6            80
//
// The APB clock runs at 80 MHz for every row (rtc_clk_cpu_freq_to_pll_mhz
// records it with rtc_clk_apb_freq_update(80 MHz)), and the boot code in
// targets/device/esp/esp32s3.c leaves the core at 240 MHz from that PLL.
const (
	Freq240MHz = 240
	Freq160MHz = 160
	Freq80MHz  = 80
)

// dividerSet is one row of the table: the CPUPERIOD_SEL value the register
// sequence programs into SYSTEM_CPU_PER_CONF.
type dividerSet struct {
	cpuPeriodSel uint32
}

// dividerFor returns the CPUPERIOD_SEL row for mhz; ok is false when mhz is
// not one of the three table frequencies.
func dividerFor(mhz int) (divs dividerSet, ok bool) {
	switch mhz {
	case Freq240MHz:
		return dividerSet{cpuPeriodSel: 2}, true
	case Freq160MHz:
		return dividerSet{cpuPeriodSel: 1}, true
	case Freq80MHz:
		return dividerSet{cpuPeriodSel: 0}, true
	}
	return dividerSet{}, false
}

// apbFreqTenths returns the APB clock in 0.1 MHz units at cpuMHz, or 0 for
// a frequency outside the table. Every S3 row runs APB at 80 MHz.
func apbFreqTenths(cpuMHz int) int {
	switch cpuMHz {
	case Freq240MHz, Freq160MHz, Freq80MHz:
		return 800
	}
	return 0
}

// apbMaxFreq selects the CPU frequency for an APBFreqMax lock: the lowest
// supported frequency in [minMHz, maxMHz] whose APB clock is the highest one
// reachable in that range. All three S3 rows run APB at 80 MHz, so the
// lowest table frequency in range is the answer.
//
// minMHz and maxMHz are validated table frequencies with minMHz <= maxMHz.
func apbMaxFreq(minMHz, maxMHz int) int {
	best := minMHz
	bestAPB := apbFreqTenths(minMHz)
	for _, mhz := range [...]int{Freq240MHz, Freq160MHz, Freq80MHz} {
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
