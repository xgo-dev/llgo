//go:build esp32c3

package pm

// The ESP32-C3 CPU clock table, from ESP-IDF v6.1.1
// components/esp_hw_support/port/esp32c3/rtc_clk.c
// (rtc_clk_cpu_freq_mhz_to_config / rtc_clk_cpu_freq_to_pll_mhz). The
// 480 MHz BBPLL drives the CPU through SYSTEM_SYSCLK_CONF.SOC_CLK_SEL (PLL)
// and SYSTEM_CPU_PER_CONF.CPUPERIOD_SEL:
//
//	CPU MHz  CPUPERIOD_SEL  PLL divider  APB
//	160      1              3            80
//	80       0              6            80
//
// Both rows keep APB at 80 MHz; the C3 flash target's boot constructor leaves
// the core at 80 MHz from the same PLL.
const (
	Freq160MHz = 160
	Freq80MHz  = 80
)

type dividerSet struct {
	cpuPeriodSel uint32
}

func dividerFor(mhz int) (divs dividerSet, ok bool) {
	switch mhz {
	case Freq160MHz:
		return dividerSet{cpuPeriodSel: 1}, true
	case Freq80MHz:
		return dividerSet{cpuPeriodSel: 0}, true
	}
	return dividerSet{}, false
}

func apbFreqTenths(cpuMHz int) int {
	switch cpuMHz {
	case Freq160MHz, Freq80MHz:
		return 800
	}
	return 0
}

func apbMaxFreq(minMHz, maxMHz int) int {
	best := minMHz
	bestAPB := apbFreqTenths(minMHz)
	for _, mhz := range [...]int{Freq160MHz, Freq80MHz} {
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

func selectFreq(cfg Config, cpuMaxHeld, apbMaxHeld bool) int {
	if cpuMaxHeld {
		return cfg.MaxFreqMHz
	}
	if apbMaxHeld {
		return apbMaxFreq(cfg.MinFreqMHz, cfg.MaxFreqMHz)
	}
	return cfg.MinFreqMHz
}
