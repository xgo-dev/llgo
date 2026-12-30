//go:build esp32s3

// The ESP32-S3 CPU frequency register sequence, written against an
// injectable register window so host tests (go test -tags esp32s3
// ./pkg/esp/pm) can drive it. pm_baremetal_esp32s3.go binds it to the
// volatile mmio accessors, the ROM ticks-per-us hook and the runtime clock.
//
// The register map and the sequence follow IDF v6.1.1
// soc/esp32s3/register/soc/system_reg.h and
// esp_hw_support/port/esp32s3/rtc_clk.c (rtc_clk_cpu_freq_to_pll_mhz,
// rtc_clk_cpu_freq_to_xtal) plus esp_hal_clock/esp32s3/include/hal/
// clk_tree_ll.h (clk_ll_cpu_set_freq_mhz_from_pll, clk_ll_cpu_set_divider,
// clk_ll_cpu_set_src).
package pm

// SYSTEM (0x600C0000, soc/esp32s3/register/soc/reg_base.h:17):
//
//	+0x10 SYSTEM_CPU_PER_CONF_REG  CPUPERIOD_SEL [1:0] 0=80, 1=160, 2=240 MHz
//	                               PLL_FREQ_SEL b2     0=320 MHz, 1=480 MHz
//	+0x60 SYSTEM_SYSCLK_CONF_REG   SOC_CLK_SEL [11:10]  0=XTAL, 1=PLL, 2=RC_FAST
//	                               PRE_DIV_CNT [9:0]    divider (value-1)
const (
	s3SystemBase uintptr = 0x600C0000 // DR_REG_SYSTEM_BASE

	regS3CpuPerConf = s3SystemBase + 0x10 // SYSTEM_CPU_PER_CONF_REG
	regS3SysClkConf = s3SystemBase + 0x60 // SYSTEM_SYSCLK_CONF_REG

	s3CpuPeriodSelSh  uint   = 0
	s3CpuPeriodSelMsk uint32 = 0x3
	s3PllFreqSelMsk   uint32 = 1 << 2
	s3PllFreqSel480   uint32 = 1 << 2

	s3SocClkSelSh   uint   = 10
	s3SocClkSelMsk  uint32 = 0x3 << 10
	s3SocClkSelPLL  uint32 = 1
	s3PreDivCntMsk  uint32 = 0x3FF
)

// pmReg is the register window the S3 clock sequence drives.
type pmReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
}

// programCPUFreq switches the CPU to mhz and calls romUpdate (when non-nil)
// with the new core rate.
//
// The rows in clock_esp32s3.go are table entries for the 480 MHz BBPLL, so a
// switch is refused with errPLLNot480 while SYSTEM_CPU_PER_CONF.PLL_FREQ_SEL
// selects the 320 MHz PLL. Both register fields are written while the PLL
// stays the selected source (the new period only applies after the source
// write, which also forces PRE_DIV_CNT to its divider-1 reset value 0), so
// the core never observes a mixed clock tree.
func programCPUFreq(reg pmReg, mhz int, romUpdate func(uint32)) int32 {
	divs, ok := dividerFor(mhz)
	if !ok {
		return errInvalidFreq
	}
	if reg.read(regS3CpuPerConf)&s3PllFreqSelMsk != s3PllFreqSel480 {
		return errPLLNot480
	}

	v := reg.read(regS3CpuPerConf)
	v = (v &^ s3CpuPeriodSelMsk<<s3CpuPeriodSelSh) | divs.cpuPeriodSel<<s3CpuPeriodSelSh
	reg.write(regS3CpuPerConf, v)
	s := reg.read(regS3SysClkConf)
	s &^= s3PreDivCntMsk
	s = (s &^ s3SocClkSelMsk) | s3SocClkSelPLL<<s3SocClkSelSh
	reg.write(regS3SysClkConf, s)

	if romUpdate != nil {
		romUpdate(uint32(mhz))
	}
	return 0
}
