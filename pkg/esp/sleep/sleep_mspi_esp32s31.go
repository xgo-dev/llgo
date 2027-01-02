//go:build esp32s31

// The S31 MSPI speed-mode sync the CPU clock switch runs on both sides of
// the switch (mspiSpeedSync in sleep_clock.go), mirroring IDF's
// esp_clk_utils_mspi_speed_mode_sync_{before,after}_cpu_freq_switching
// (components/esp_hw_support/clk_utils.c).
//
// On the S31 the PSRAM bus clock is constrained by the AXI clock: IDF's
// BELOW_FREQ_THRESHOLD for the target is cpuMHz*4 < psramMHz*3, so a PSRAM
// bus clock above 4/3 of the CPU clock has to be lowered to the 20 MHz
// low-speed value before the CPU switches down (the 40 MHz XTAL light-sleep
// park, or a DFS step to 80/53 MHz) and restored once the CPU clock tree is
// back on a frequency that supports it.
//
// The configured speed is the bring-up's PSRAM_BUS_MHZ in
// targets/device/esp/esp32s31-psram.c (200 MHz on the MPLL 400 MHz source).
// Like IDF's mspi_timing_config_set_psram_clock, the sync derives the bus
// dividers from the PSRAM source clock and this configured rate, and reads
// the running divider back from the controller clock word, so it keeps no
// state between the switch down and up: the light-sleep park and the CPU
// frequency switch can interleave freely. Only the bus clock divider of the
// two PSRAM controllers changes: the latency/dummy settings count cycles and
// stay valid at the low-speed rate.
//
// The two bus clock words are rewritten as one step through
// psramBusClockSetter: the bare-metal binding runs the write with the
// external-memory cache frozen (sleep_s31.c, IDF
// mspi_timing_change_speed_mode_cache_safe), host fakes just write both
// words. Writing the pair in one frozen window keeps the cache from issuing
// a transaction while the two controllers disagree about the speed.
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
//	soc/esp32s31/register/soc/hp_sys_clkrst_struct.h  CPU clock tree:
//	    soc_clk_sel +0x00 [1:0] (0 XTAL, 1 CPLL), cpu_freq_ctrl0 +0x04
//	    div_num [7:0] (divider-1), fractional fields [13:8]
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

	// slPsramConfiguredMHz is the PSRAM bus clock the bring-up programs:
	// PSRAM_BUS_MHZ in targets/device/esp/esp32s31-psram.c. The sync
	// restores this rate once the CPU clock is back above the threshold.
	slPsramConfiguredMHz = 200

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

// s31CpuClockMHz reads the CPU frequency the HP_SYS_CLKRST tree is running
// at: the root source rate (XTAL 40 MHz or the CPLL read back from its
// dividers) divided by the integer CPU divider in cpu_freq_ctrl0. It returns
// 0 when the tree selects a source the sync does not decode or the divider
// register carries a fractional part.
func s31CpuClockMHz(reg regAccess) uint32 {
	var srcMHz uint32
	switch reg.read(slHpSysClkrstBase) & slSocClkSelMask {
	case 0:
		srcMHz = slPsramXtalMHz
	case 1:
		srcMHz = psramSourceMHz(reg, 2) // CPLL
	default:
		return 0
	}
	if srcMHz == 0 {
		return 0
	}
	div := reg.read(slHpSysClkrstBase + slHpSysClkrstCPUDivOff)
	if div&^0xff != 0 {
		return 0 // fractional divider fields: not a table rate
	}
	return srcMHz / ((div & 0xff) + 1)
}

// psramBusClockSetter is implemented by register windows that rewrite both
// PSRAM controller bus clock words as one cache-safe operation: the
// bare-metal binding freezes the external-memory cache around the write
// (sleep_s31.c). Windows without it get two plain writes.
type psramBusClockSetter interface {
	setPsramBusClock(mspi0, mspi1 uint32)
}

// writePsramBusClock writes the two PSRAM controller bus clock words.
func writePsramBusClock(reg regAccess, mspi0, mspi1 uint32) {
	if w, ok := reg.(psramBusClockSetter); ok {
		w.setPsramBusClock(mspi0, mspi1)
		return
	}
	reg.write(slPsramMspi0ClkAddr, mspi0)
	reg.write(slPsramMspi1ClkAddr, mspi1)
}

// psramBusClockState decodes the PSRAM clock state from PSRAM_CTRL0 and the
// running bus clock word: the source rate, the core clock divider and the
// current bus clock in MHz. ok is false when the PSRAM clock is gated or the
// source/divider cannot be decoded.
func psramBusClockState(reg regAccess) (srcMHz, coreDiv, curMHz uint32, ok bool) {
	ctrl := reg.read(slHpSysClkrstBase + slPsramCtrl0Off)
	if ctrl&slPsramCoreClkEn == 0 {
		return 0, 0, 0, false
	}
	sel := (ctrl >> slPsramClkSrcSh) & slPsramClkSrcMsk
	srcMHz = psramSourceMHz(reg, sel)
	if srcMHz == 0 {
		return 0, 0, 0, false
	}
	coreDiv = ((ctrl >> slPsramCoreDivSh) & slPsramCoreDivMsk) + 1
	curMHz = psramBusMHz(srcMHz, coreDiv, psramBusDiv(reg.read(slPsramMspi0ClkAddr)))
	if curMHz == 0 {
		return 0, 0, 0, false
	}
	return srcMHz, coreDiv, curMHz, true
}

// s31MspiSpeed is the S31 binding of mspiSpeedSync: enterLowSpeed lowers the
// PSRAM bus clock before the CPU switches to cpuMHz when the target is below
// the AXI constraint threshold; exitLowSpeed restores the configured speed
// once the CPU clock tree is back on a frequency that supports it.
type s31MspiSpeed struct{}

func (s31MspiSpeed) enterLowSpeed(reg regAccess, cpuMHz uint32) {
	srcMHz, coreDiv, curMHz, ok := psramBusClockState(reg)
	if !ok || !psramBelowFreqThreshold(cpuMHz, curMHz) {
		return
	}
	lowDiv := srcMHz / coreDiv / slPsramLowSpeedMHz
	if lowDiv == 0 {
		return
	}
	bits := psramBusClockBits(lowDiv)
	writePsramBusClock(reg, bits, bits)
}

func (s31MspiSpeed) exitLowSpeed(reg regAccess) {
	srcMHz, coreDiv, curMHz, ok := psramBusClockState(reg)
	if !ok {
		return
	}
	cpuMHz := s31CpuClockMHz(reg)
	if cpuMHz == 0 || psramBelowFreqThreshold(cpuMHz, slPsramConfiguredMHz) {
		return
	}
	if curMHz == slPsramConfiguredMHz {
		return // already at the configured speed
	}
	highDiv := srcMHz / coreDiv / slPsramConfiguredMHz
	if highDiv == 0 {
		return
	}
	if srcMHz != highDiv*coreDiv*slPsramConfiguredMHz {
		return // non-integral source/divider pair: keep the safe low speed
	}
	bits := psramBusClockBits(highDiv)
	writePsramBusClock(reg, bits, bits)
}

// MspiReg is the register window the S31 PSRAM speed-mode sync drives from
// pkg/esp/pm's CPU frequency switch: the same HP_SYS_CLKRST, PSRAM_CTRL0 and
// LP_AONCLKRST registers the sleep backend reads, plus the paired bus clock
// write the bare-metal binding runs with the caches frozen.
type MspiReg interface {
	Read32(addr uintptr) uint32
	Write32(addr uintptr, v uint32)
	SetPsramBusClock(mspi0, mspi1 uint32)
}

// mspiRegAdapter binds an exported MspiReg to the package's regAccess.
type mspiRegAdapter struct{ r MspiReg }

func (a mspiRegAdapter) read(addr uintptr) uint32       { return a.r.Read32(addr) }
func (a mspiRegAdapter) write(addr uintptr, v uint32)   { a.r.Write32(addr, v) }
func (a mspiRegAdapter) setPsramBusClock(b0, b1 uint32) { a.r.SetPsramBusClock(b0, b1) }

// MspiSpeedBeforeCPUFreq lowers the PSRAM bus clock before the CPU switches
// to targetMHz when the target is below the AXI constraint threshold (IDF
// esp_clk_utils_mspi_speed_mode_sync_before_cpu_freq_switching).
func MspiSpeedBeforeCPUFreq(reg MspiReg, targetMHz int) {
	s31MspiSpeed{}.enterLowSpeed(mspiRegAdapter{reg}, uint32(targetMHz))
}

// MspiSpeedAfterCPUFreq restores the configured PSRAM bus clock after the
// CPU clock tree has switched, when the running CPU frequency allows it
// (IDF esp_clk_utils_mspi_speed_mode_sync_after_cpu_freq_switching).
func MspiSpeedAfterCPUFreq(reg MspiReg) {
	s31MspiSpeed{}.exitLowSpeed(mspiRegAdapter{reg})
}
