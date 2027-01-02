//go:build esp32c3

// The ESP32-C3 CPU frequency register sequence, driven through an injectable
// register window for host tests (-tags esp32c3). Register facts come from
// IDF v6.1.1 soc/esp32c3/register/soc/system_reg.h and
// esp_hal_clock/esp32c3/include/hal/clk_tree_ll.h.
package pm

const (
	c3SystemBase uintptr = 0x600C0000 // DR_REG_SYSTEM_BASE

	regC3CpuPerConf = c3SystemBase + 0x08 // SYSTEM_CPU_PER_CONF_REG
	regC3SysClkConf = c3SystemBase + 0x58 // SYSTEM_SYSCLK_CONF_REG

	c3CpuPeriodSelMsk uint32 = 0x3
	c3PllFreqSelMsk   uint32 = 1 << 2
	c3PllFreqSel480   uint32 = 1 << 2

	c3SysClkSelSh  uint   = 10
	c3SysClkSelMsk uint32 = 0x3 << c3SysClkSelSh
	c3SysClkPLL    uint32 = 1
	c3PreDivCntMsk uint32 = 0x3FF
)

type pmReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
}

// programCPUFreq switches the C3 core between the 80 and 160 MHz PLL rows.
// The table assumes the 480 MHz BBPLL, so refuse when PLL_FREQ_SEL selects
// 320 MHz. The PLL stays the selected source; CPUPERIOD_SEL changes only
// while the clock tree is otherwise consistent.
func programCPUFreq(reg pmReg, mhz int, romUpdate func(uint32)) int32 {
	divs, ok := dividerFor(mhz)
	if !ok {
		return errInvalidFreq
	}
	if reg.read(regC3CpuPerConf)&c3PllFreqSelMsk != c3PllFreqSel480 {
		return errPLLNot480
	}
	v := reg.read(regC3CpuPerConf)
	v = (v &^ c3CpuPeriodSelMsk) | divs.cpuPeriodSel
	reg.write(regC3CpuPerConf, v)
	s := reg.read(regC3SysClkConf)
	s &^= c3PreDivCntMsk | c3SysClkSelMsk
	s |= c3SysClkPLL << c3SysClkSelSh
	reg.write(regC3SysClkConf, s)
	if romUpdate != nil {
		romUpdate(uint32(mhz))
	}
	return 0
}
