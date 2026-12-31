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

import "time"

// pmReg is the register window the S31 backend drives.
type pmReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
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
	v := reg.read(regCPLLDiv)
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
func programCPUFreq(reg pmReg, mhz int, romUpdate func(uint32)) int32 {
	divs, ok := dividerFor(mhz)
	if !ok {
		return errInvalidFreq
	}
	if reg.read(regSocClkSel)&socClkSelMask != socClkSelCPLL {
		return errNotCPLL
	}
	if cpllMHz(reg) != cpllRequiredMHz {
		return errCPLLNot320
	}

	// Program all four dividers first: the clock tree latches them together
	// on the soc_clk_update write below, so the core never sees a mixture.
	reg.write(regCPUFreqCtrl0,
		(reg.read(regCPUFreqCtrl0)&^freqCtrlDivMask)|dividerField(divs.cpu))
	reg.write(regMemFreqCtrl0,
		(reg.read(regMemFreqCtrl0)&^memCtrlDivMask)|memDividerField(divs.mem))
	reg.write(regSysFreqCtrl0,
		(reg.read(regSysFreqCtrl0)&^freqCtrlDivMask)|dividerField(divs.sys))
	reg.write(regAPBFreqCtrl0,
		(reg.read(regAPBFreqCtrl0)&^freqCtrlDivMask)|dividerField(divs.apb))

	reg.write(regRootClkCtrl0, 1) // reg_soc_clk_update
	for i := 0; i < busUpdatePollLimit; i++ {
		if reg.read(regRootClkCtrl0)&1 == 0 {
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

// idleHookDeps are the runtime services the idle light-sleep hook drives.
type idleHookDeps struct {
	ready       func() bool
	slowClockHz func() uint32
	park        func(time.Duration) (uint64, error)
	addClock    func(uint32)
	ticksPerUs  func() uint32
	account     func(ticks uint64, hz uint32)
}

// s31IdleLightSleep is the runtime idle hook: the scheduler passes the wait
// to the earliest deadline in microseconds, this sleeps on the LP timer and
// steps the runtime clock by the elapsed LP time. It returns 1 after a
// completed sleep and 0 to fall back to the WFI park: a PMU rejection, a
// missing slow clock, or a veto (NoLightSleep, a core-1 job in flight). The
// hook runs on the idle path with interrupts masked, so it must not allocate.
func s31IdleLightSleep(us uint32, d idleHookDeps) int32 {
	if !d.ready() {
		return 0
	}
	hz := d.slowClockHz()
	if hz == 0 {
		return 0
	}
	ticks, err := d.park(time.Duration(us) * time.Microsecond)
	if err != nil {
		return 0
	}
	// Advance the clock before anything that can still fail: the sleep
	// already happened, so its elapsed time must reach the runtime clock.
	d.addClock(sleepTicksToClockTicks(ticks, hz, d.ticksPerUs()))
	d.account(ticks, hz)
	return 1
}

// s31AccountIdleSleep updates the automatic light-sleep counters under pmMu.
func s31AccountIdleSleep(ticks uint64, hz uint32) {
	pmMu.Lock()
	lightSleeps++
	lightSleepMs += ticks * 1000 / uint64(hz)
	pmMu.Unlock()
}
