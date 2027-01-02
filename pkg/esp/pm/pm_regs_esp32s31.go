//go:build esp32s31

// The ESP32-S31 CPU frequency register sequences and the idle light-sleep
// hook logic, written against an injectable register window so host tests
// (go test -tags esp32s31 ./pkg/esp/pm) can drive them. pm_baremetal_esp32s31.go
// binds them to the volatile mmio accessors, the ROM ticks-per-us hook, the
// runtime clock and the sleep package.
//
// The register map and the sequence follow IDF v6.1.1 rtc_clk.c
// (rtc_clk_cpu_freq_to_cpll_mhz) and clk_tree_ll.h (clk_ll_*_set_divider,
// clk_ll_bus_update). The divider table lives in clock.go.
package pm

import "github.com/xgo-dev/llgo/pkg/esp/sleep"

// pmReg is the register window the S31 backend drives. The exported methods
// match sleep.MspiReg so the same window can be handed to the PSRAM
// speed-mode sync around the CPU frequency switch.
type pmReg interface {
	Read32(addr uintptr) uint32
	Write32(addr uintptr, v uint32)
	SetPsramBusClock(mspi0, mspi1 uint32)
}

// HP_SYS_CLKRST (soc/esp32s31/register/soc/hp_sys_clkrst_struct.h):
//
//	+0x00 soc_clk_sel     [1:0]  0 = XTAL, 1 = CPLL, 2 = RC_FAST, 3 = PLL_F240M
//	+0x04 cpu_freq_ctrl0  [7:0]  div_num (divider-1), [13:8] fractional num/den
//	+0x08 mem_freq_ctrl0  [0]    div_num (divider-1, 1 bit)
//	+0x0c sys_freq_ctrl0  [7:0]  div_num (divider-1), [13:8] fractional num/den
//	+0x10 apb_freq_ctrl0  [7:0]  div_num (divider-1), [13:8] fractional num/den
//	+0x14 root_clk_ctrl0  [0]    soc_clk_update: write 1, reads back 0 once the
//	                               new dividers are latched (clk_ll_bus_update)
const (
	hpSysClkrstBase uintptr = 0x20587000

	regSocClkSel    = hpSysClkrstBase + 0x00
	regCPUFreqCtrl0 = hpSysClkrstBase + 0x04
	regMemFreqCtrl0 = hpSysClkrstBase + 0x08
	regSysFreqCtrl0 = hpSysClkrstBase + 0x0c
	regAPBFreqCtrl0 = hpSysClkrstBase + 0x10
	regRootClkCtrl0 = hpSysClkrstBase + 0x14

	socClkSelMask = uint32(0x3)
	socClkSelCPLL = uint32(1)

	// freqCtrlDivMask covers the integer div field [7:0] and the fractional
	// numerator [10:8] / denominator [13:11] of cpu/sys/apb_freq_ctrl0. The
	// table uses integer dividers only, so a write zeroes the fraction.
	freqCtrlDivMask = uint32(0x3fff)
	memCtrlDivMask  = uint32(0x1)

	// LP_AONCLKRST (0x20701000) CPLL config at +0x4c: cpll_ref_div [3:0],
	// cpll_fb_div [11:4]. CPLL = XTAL * fb / ref; with the 40 MHz XTAL the
	// 320 MHz CPLL is fb=8, ref=1 (clk_ll_cpll_set_freq_mhz).
	regCPLLDiv      = uintptr(0x20701000) + 0x4c
	cpllRefDivShift = 0
	cpllRefDivMask  = uint32(0xf)
	cpllFbDivShift  = 4
	cpllFbDivMask   = uint32(0xff)
	pmXtalMHz       = 40
	cpllRequiredMHz = 320

	// busUpdatePollLimit bounds the soc_clk_update handshake wait. The bit
	// clears within a few cycles on silicon; the cap keeps a stuck clock
	// tree from hanging the core.
	busUpdatePollLimit = 100000
)

// cpllMHz reads the CPLL frequency in MHz back from LP_AONCLKRST. It returns
// 0 when the ref divider reads 0, which fails the 320 MHz precondition.
func cpllMHz(reg pmReg) int {
	v := reg.Read32(regCPLLDiv)
	ref := (v >> cpllRefDivShift) & cpllRefDivMask
	if ref == 0 {
		return 0
	}
	fb := (v >> cpllFbDivShift) & cpllFbDivMask
	return pmXtalMHz * int(fb) / int(ref)
}

// programCPUFreq programs the CPLL dividers for mhz, commits them through
// soc_clk_update and calls romUpdate (when non-nil) with the new core rate.
// It returns 0 on success or one of the package's hardware codes.
//
// The PSRAM speed-mode sync runs around the switch the way IDF's pm_impl.c
// do_switch does: before the CPU clock changes the sync lowers the PSRAM bus
// clock when the target frequency is below the AXI constraint threshold, and
// after the new dividers latched it restores the configured speed when the
// target allows it. A request refused before any register write leaves the
// PSRAM alone; a soc_clk_update timeout leaves it at the safe speed the
// sync chose for the target, since the CPU stayed at the old frequency.
func programCPUFreq(reg pmReg, mhz int, romUpdate func(uint32)) int32 {
	divs, ok := dividerFor(mhz)
	if !ok {
		return errInvalidFreq
	}
	if reg.Read32(regSocClkSel)&socClkSelMask != socClkSelCPLL {
		return errNotCPLL
	}
	if cpllMHz(reg) != cpllRequiredMHz {
		return errCPLLNot320
	}

	sleep.MspiSpeedBeforeCPUFreq(reg, mhz)

	// Program all four dividers first: the clock tree latches them together
	// on the soc_clk_update write below, so the core never sees a mixture.
	reg.Write32(regCPUFreqCtrl0,
		(reg.Read32(regCPUFreqCtrl0)&^freqCtrlDivMask)|dividerField(divs.cpu))
	reg.Write32(regMemFreqCtrl0,
		(reg.Read32(regMemFreqCtrl0)&^memCtrlDivMask)|memDividerField(divs.mem))
	reg.Write32(regSysFreqCtrl0,
		(reg.Read32(regSysFreqCtrl0)&^freqCtrlDivMask)|dividerField(divs.sys))
	reg.Write32(regAPBFreqCtrl0,
		(reg.Read32(regAPBFreqCtrl0)&^freqCtrlDivMask)|dividerField(divs.apb))

	reg.Write32(regRootClkCtrl0, 1) // reg_soc_clk_update
	for i := 0; i < busUpdatePollLimit; i++ {
		if reg.Read32(regRootClkCtrl0)&1 == 0 {
			// IDF do_switch: restore the PSRAM speed mode after the CPU
			// clock switch completed, then tell the ROM and the runtime the
			// new core rate.
			sleep.MspiSpeedAfterCPUFreq(reg)
			// Keep the ROM ticks-per-us variable behind ets_delay_us in step
			// with the core (the boot clock switch calls the same entry).
			if romUpdate != nil {
				romUpdate(uint32(mhz))
			}
			return 0
		}
	}
	return errBusUpdateTimeout
}

// setS31IdleHook installs or clears the runtime's idle light-sleep hook. On
// enable it also measures the LP slow clock the idle sleep is timed with:
// the calibration spin runs while the runtime clock still ticks, so it is
// paid once up front instead of inside the first idle park.
func setS31IdleHook(enable bool, slowClockHz func() uint32, setHook func(int32)) {
	if enable {
		slowClockHz()
		setHook(1)
		return
	}
	setHook(0)
}
