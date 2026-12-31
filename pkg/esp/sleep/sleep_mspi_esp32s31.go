//go:build esp32s31

// The S31 MSPI speed-mode sync the CPU clock park runs around the light-sleep
// XTAL switch (mspiSpeedSync in sleep_clock.go), mirroring IDF's
// esp_clk_utils_mspi_speed_mode_sync_{before,after}_cpu_freq_switching
// (components/esp_hw_support/clk_utils.c) for the bare-metal PSRAM setup.
//
// On the S31 the PSRAM bus clock is constrained by the AXI clock: IDF's
// BELOW_FREQ_THRESHOLD for the target is freq*4 < CONFIG_SPIRAM_SPEED*3, so a
// PSRAM bus clock above 4/3 of the CPU clock has to be lowered to the 20 MHz
// low-speed value before the CPU switches to the 40 MHz XTAL and restored
// after the CPU clock tree is back. The bare-metal PSRAM bring-up
// (targets/device/esp/esp32s31-psram.c) runs the bus at 20 MHz, below the
// 53.3 MHz threshold for the parked XTAL, so on this board the sync finds
// nothing to change; it still runs the check and rewrite so raising the
// PSRAM speed cannot silently break light sleep. Like esp-hal's
// psram::low_speed, only the bus clock divider of the two PSRAM controllers
// changes: the latency/dummy settings count cycles and stay valid. IDF and
// esp-hal rewrite the bus clock registers with the cache frozen and the code
// in RAM; this backend writes them with the cache live, because the only
// configuration in use (20 MHz) never passes the threshold and the rewrite
// path is a guard for a future higher-speed PSRAM setup, not a path the
// board exercises today.
//
// Register facts (IDF v6.1.1):
//
//	soc/esp32s31/register/soc/hp_sys_clkrst_struct.h  PSRAM_CTRL0 +0x68:
//	    psram_clk_src_sel [6:5] (0 XTAL, 1 MPLL, 2 CPLL),
//	    reg_psram_core_clk_en b8, reg_psram_core_clk_div_num [16:9] (divider-1)
//	targets/device/esp/esp32s31-psram.c / psram_ctrlr_ll.h  bus clock words:
//	    PSRAM_MSPI0 SRAM_CLK 0x20502050, PSRAM_MSPI1 CLOCK 0x20503014;
//	    CLK_EQU_SYSCLK b31 (div 1), else [7:0] = [23:16] = div-1 and
//	    [15:8] = div/2-1 (psram_ctrlr_ll_set_bus_clock)
//	esp_hal_clock/esp32s31/include/hal/clk_tree_ll.h  PLL dividers:
//	    MPLL = XTAL*(mspi_fb_div+1)/2, LP_AONCLKRST MSPI_DIV +0x54 [7:3]
//	    CPLL = XTAL*cpll_fb_div/cpll_ref_div, LP_AONCLKRST CPLL_DIV +0x4c
package sleep

const (
	slPsramCtrl0Off   uintptr = 0x68
	slPsramClkSrcMsk  uint32  = 0x3
	slPsramClkSrcSh           = 5
	slPsramCoreClkEn  uint32  = 1 << 8
	slPsramCoreDivMsk uint32  = 0xff
	slPsramCoreDivSh          = 9

	slPsramMspi0ClkAddr uintptr = 0x20502000 + 0x50
	slPsramMspi1ClkAddr uintptr = 0x20503000 + 0x14
	slMspiClkEquSysclk  uint32  = 1 << 31

	slMpllDivOff    uintptr = 0x54
	slMpllFbDivSh           = 3
	slMpllFbDivMsk  uint32  = 0x1f
	slCpllDivOff    uintptr = 0x4c
	slCpllRefDivMsk uint32  = 0xf
	slCpllFbDivSh           = 4
	slCpllFbDivMsk  uint32  = 0xff

	slPsramXtalMHz     = 40 /* SOC_XTAL_FREQ_40M */
	slPsramLowSpeedMHz = 20 /* mspi_timing_get_psram_low_speed_freq_mhz */

	slMspiBitDivMask uint32 = 0xff // the low count field [7:0] holds divider-1
)

// psramSourceMHz returns the PSRAM source clock in MHz for a psram_clk_src_sel
// value: the XTAL, the MPLL or the CPLL rate read back from the PLL divider
// registers. It returns 0 when the selector is not a source the sync knows or
// a PLL divider reads 0.
func psramSourceMHz(reg regAccess, sel uint32) uint32 {
	switch sel {
	case 0: // XTAL
		return slPsramXtalMHz
	case 1: // MPLL: XTAL * (fb+1) / 2 (clk_ll_mpll_get_freq_mhz)
		fb := (reg.read(slLpAonClkBase+slMpllDivOff) >> slMpllFbDivSh) & slMpllFbDivMsk
		return slPsramXtalMHz * (fb + 1) / 2
	case 2: // CPLL: XTAL * fb / ref (clk_ll_cpll_get_freq_mhz)
		v := reg.read(slLpAonClkBase + slCpllDivOff)
		ref := v & slCpllRefDivMsk
		if ref == 0 {
			return 0
		}
		fb := (v >> slCpllFbDivSh) & slCpllFbDivMsk
		return slPsramXtalMHz * fb / ref
	}
	return 0
}

// psramBusDiv decodes the bus divider from a PSRAM controller clock word:
// CLK_EQU_SYSCLK means the source runs undivided, otherwise the count field
// holds divider-1.
func psramBusDiv(bits uint32) uint32 {
	if bits&slMspiClkEquSysclk != 0 {
		return 1
	}
	return bits&slMspiBitDivMask + 1
}

// psramBusClockBits encodes a bus divider the way
// psram_ctrlr_ll_set_bus_clock does: CLK_EQU_SYSCLK for divider 1, otherwise
// n = divider-1 in the low and high count fields and h = divider/2-1 in the
// middle field.
func psramBusClockBits(div uint32) uint32 {
	if div <= 1 {
		return slMspiClkEquSysclk
	}
	n := div - 1
	h := div/2 - 1
	return n<<16 | h<<8 | n
}

// psramBusMHz is the running PSRAM bus clock: the source divided by the core
// clock divider in PSRAM_CTRL0 and by the controller bus divider. 0 means the
// dividers are unusable.
func psramBusMHz(srcMHz, coreDiv, busDiv uint32) uint32 {
	if coreDiv == 0 || busDiv == 0 {
		return 0
	}
	return srcMHz / (coreDiv * busDiv)
}

// psramBelowFreqThreshold is IDF's BELOW_FREQ_THRESHOLD for the S31: the CPU
// frequency is low enough that the PSRAM clock has to drop to the low-speed
// value (cpuMHz*4 < psramMHz*3).
func psramBelowFreqThreshold(cpuMHz, psramMHz uint32) bool {
	return cpuMHz*4 < psramMHz*3
}

// s31MspiSpeed is the S31 register binding of mspiSpeedSync. It keeps the two
// bus clock words it replaced so exitLowSpeed puts the configured speed back.
type s31MspiSpeed struct {
	saved  [2]uint32
	slowed bool
}

// enterLowSpeed lowers the PSRAM bus clock to 20 MHz when the configured
// speed is above the threshold for the parked XTAL CPU clock.
func (m *s31MspiSpeed) enterLowSpeed(reg regAccess) {
	m.slowed = false
	ctrl := reg.read(slHpSysClkrstBase + slPsramCtrl0Off)
	if ctrl&slPsramCoreClkEn == 0 {
		// The PSRAM clock is gated: there is no bus clock to slow down.
		return
	}
	sel := (ctrl >> slPsramClkSrcSh) & slPsramClkSrcMsk
	srcMHz := psramSourceMHz(reg, sel)
	if srcMHz == 0 {
		return
	}
	coreDiv := ((ctrl >> slPsramCoreDivSh) & slPsramCoreDivMsk) + 1
	bus0 := reg.read(slPsramMspi0ClkAddr)
	bus1 := reg.read(slPsramMspi1ClkAddr)
	if !psramBelowFreqThreshold(slPsramXtalMHz, psramBusMHz(srcMHz, coreDiv, psramBusDiv(bus0))) {
		return
	}
	// The threshold check guarantees srcMHz/coreDiv > 53 MHz, so the
	// 20 MHz divider is always >= 2.
	lowDiv := srcMHz / coreDiv / slPsramLowSpeedMHz
	m.saved = [2]uint32{bus0, bus1}
	bits := psramBusClockBits(lowDiv)
	reg.write(slPsramMspi0ClkAddr, bits)
	reg.write(slPsramMspi1ClkAddr, bits)
	m.slowed = true
}

// exitLowSpeed restores the bus clock words enterLowSpeed replaced.
func (m *s31MspiSpeed) exitLowSpeed(reg regAccess) {
	if !m.slowed {
		return
	}
	reg.write(slPsramMspi0ClkAddr, m.saved[0])
	reg.write(slPsramMspi1ClkAddr, m.saved[1])
	m.slowed = false
}
