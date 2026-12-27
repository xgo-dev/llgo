//go:build llgo && baremetal && esp32s31

// The register-level LEDC backend: no ESP-IDF, no FreeRTOS, no C glue. It
// keeps the package's public API byte for byte (ledc.go) and drives the
// S31's LEDPWM controller the way the IDF's esp_hal_ledc/esp_driver_ledc
// pair does, so a plain `llgo build -target esp32s31` program can generate
// PWM on any output pin.
//
// The sequence per timer follows ledc_speed_mode_ctx_create / ledc_timer_config:
// bus clock gate, module reset pulse, group core clock (XTAL, 40 MHz), memory
// power on, timer power-up, divider + duty resolution written in one
// CONF image, para_up handshake and a reset pulse. Per channel it follows
// ledc_channel_config + ledc_update_duty: power up, zero hpoint/duty, the
// single-range direct-duty gamma image the S31's v2 controller requires
// (gamma_entry_num=1, range0 dir=1 cycle=1 scale=0 num=1, remaining ranges
// cleared), the timer binding, GPIO matrix output routing, then the
// sig_out_en + duty_start + para_up update.
//
// # Fixed clock source
//
// The group clock mux is set to XTAL (40 MHz), the source that needs no
// clock-tree arming. timerDivider in ledc.go rounds the fixed-point divider to
// the nearest 1/256.
package ledc

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// s_bmClocked records that the group clock/reset/memory sequence has run;
// it is idempotent, so configuring several timers only pays it once.
var s_bmClocked bool

// bmEnableClock brings the LEDC0 group up: APB clock gate on, reset pulse,
// XTAL clock source, core clock on, and the LEDC0 memory block forced on
// (hp_system_reg.h:1131).
func bmEnableClock() {
	if s_bmClocked {
		return
	}
	ctrl := hpClkrstBase + hpClkrstLedcCtrl0
	mmio.Set32(ctrl, hpLedcApbClkEn)
	mmio.Set32(ctrl, hpLedcRstEn)
	mmio.Clear32(ctrl, hpLedcRstEn)
	mmio.Clear32(ctrl, hpLedcClkSrcMsk)
	mmio.Set32(ctrl, hpLedcClkEn)
	mem := hpSysBase + hpLedcMemLpCtrl
	mmio.Set32(mem, hpLedcMemForceCtl)
	mmio.Clear32(mem, hpLedcMemLpEn)
	s_bmClocked = true
}

// bmValidPin reports whether pin is a real S31 output GPIO: 62 pads with
// holes at 29 and 41 (soc_caps.h:228,242; gpio_regs_esp32s31.go).
func bmValidPin(pin int32) bool {
	if pin < 0 || pin >= ledcPinCount {
		return false
	}
	return ledcPinGapMask&(uint64(1)<<uint(pin)) == 0
}

// bmRouteOut hands the pad to the GPIO function and points its output
// selector at sig, with the peripheral owning the output enable (the
// gpio_ll_set_output_signal_matrix_source + set_output_enable_ctrl sequence
// gpio_hal_matrix_out runs).
func bmRouteOut(pin int32, sig uint32) {
	mux := ioMuxBase + uintptr(pin)*4
	v := mmio.Read32(mux)
	v &^= ioMuxMcuSelMsk
	v |= ioMuxMcuSelGpio
	mmio.Write32(mux, v)
	sel := gpioBase + gpioFuncOutSelOff + uintptr(pin)*4
	mmio.Write32(sel, sig) // out_sel = sig, inv=0, oe_sel=0 (peripheral)
}

// configureTimer_ is the timer-configuration backend.
func configureTimer_(timer int32, clkDiv uint32, dutyRes uint32) int32 {
	if timer < 0 || timer >= MaxTimers {
		return errBadTimer
	}
	bmEnableClock()
	base := ledcBase
	mmio.Set32(base+ledcRegTmrPwrUp, 1<<uint(timer))
	reg := base + ledcTimerBase + uintptr(timer)*ledcTimerStride + ledcRegTmrConf
	v := mmio.Read32(reg)
	v &^= ledcTmrDutyResMsk | ledcTmrClkDivMsk | ledcTmrPause | ledcTmrRst
	v |= dutyRes & ledcTmrDutyResMsk
	v |= (clkDiv << ledcTmrClkDivSh) & ledcTmrClkDivMsk
	mmio.Write32(reg, v)
	mmio.Set32(reg, ledcTmrParaUp)
	// Resume (pause=0) and reset the counter (rst pulsed 1 -> 0).
	mmio.Clear32(reg, ledcTmrPause)
	mmio.Set32(reg, ledcTmrRst)
	mmio.Clear32(reg, ledcTmrRst)
	return 0
}

// configureChannel_ is the channel-configuration backend.
func configureChannel_(ch int32, pin int32, timer int32) int32 {
	if ch < 0 || ch >= ledcChannelCount {
		return errBadChannel
	}
	if timer < 0 || timer >= MaxTimers {
		return errBadTimer
	}
	if !bmValidPin(pin) {
		return errBadPin
	}
	bmEnableClock()
	base := ledcBase
	// Channel power-up and the zero hpoint/duty starting image.
	mmio.Set32(base+ledcRegChPwrUp, 1<<uint(ch))
	c := base + uintptr(ch)*ledcChStride
	mmio.Write32(c+ledcRegChHpnt, 0)
	mmio.Write32(c+ledcRegChDuty, 0)
	// S31 v2 duty comes from the gamma engine: one direct range (no fade)
	// and all remaining ranges cleared (ledc_duty_config's shape).
	gbase := base + ledcGammaRanges + uintptr(ch)*0x40
	mmio.Write32(gbase, ledcGammaDirect)
	for i := uintptr(1); i < 16; i++ {
		mmio.Write32(gbase+i*4, 0)
	}
	mmio.Write32(base+ledcRegGammaConf+uintptr(ch)*4, 1)
	// Bind the timer; output stays disabled until SetDuty.
	v := mmio.Read32(c + ledcRegChConf0)
	v &^= ledcChTimerSelMsk | ledcChSigOutEn | ledcChIdleLv
	v |= uint32(timer) & ledcChTimerSelMsk
	mmio.Write32(c+ledcRegChConf0, v)
	// Route the channel's PWM signal to the pad, then sync the channel
	// configuration with the para_up handshake.
	bmRouteOut(pin, ledcSigOut0+uint32(ch))
	mmio.Set32(c+ledcRegChConf0, ledcChParaUp)
	return 0
}

// setDuty_ is the duty-update backend: write the duty (hardware field is
// duty<<4), reassert the direct gamma range, and arm the output.
func setDuty_(ch int32, duty uint32) int32 {
	if ch < 0 || ch >= ledcChannelCount {
		return errBadChannel
	}
	base := ledcBase
	c := base + uintptr(ch)*ledcChStride
	mmio.Write32(c+ledcRegChDuty, duty<<4)
	mmio.Write32(base+ledcGammaRanges+uintptr(ch)*0x40, ledcGammaDirect)
	mmio.Set32(c+ledcRegChConf0, ledcChSigOutEn)
	mmio.Set32(c+ledcRegChConf1, ledcChDutyStart)
	mmio.Set32(c+ledcRegChConf0, ledcChParaUp)
	return 0
}

// stop_ disables channel ch's output and parks the pin at idleHigh.
func stop_(ch int32, idleHigh int32) int32 {
	if ch < 0 || ch >= ledcChannelCount {
		return errBadChannel
	}
	c := ledcBase + uintptr(ch)*ledcChStride
	v := mmio.Read32(c + ledcRegChConf0)
	v &^= ledcChIdleLv | ledcChSigOutEn
	if idleHigh != 0 {
		v |= ledcChIdleLv
	}
	mmio.Write32(c+ledcRegChConf0, v)
	mmio.Set32(c+ledcRegChConf0, ledcChParaUp)
	return 0
}

// readDuty_ reads the active duty count (LEDC_CHn_DUTY_R, 4 fractional bits
// dropped: ledc_ll_get_duty).
func readDuty_(ch int32, out *uint32) int32 {
	if ch < 0 || ch >= ledcChannelCount {
		return errBadChannel
	}
	if out == nil {
		return errBadChannel
	}
	c := ledcBase + uintptr(ch)*ledcChStride
	*out = mmio.Read32(c+ledcRegChDutyR) >> 4
	return 0
}
