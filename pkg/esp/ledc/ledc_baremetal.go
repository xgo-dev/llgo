//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

// The register-level LEDC backend: no ESP-IDF, no FreeRTOS, no C glue. It
// keeps the package's public API byte for byte (ledc.go) and drives the
// chip's LEDPWM controller the way the IDF's esp_hal_ledc/esp_driver_ledc
// pair does, so a plain `llgo build -target esp32s31|esp32s3` program can
// generate PWM on any output pin.
//
// The sequence per timer follows ledc_speed_mode_ctx_create / ledc_timer_config:
// chip clock bring-up (per-chip hook), timer power-up (per-chip hook), divider
// + duty resolution written in one CONF image, para_up handshake and a reset
// pulse. Per channel it follows ledc_channel_config + ledc_update_duty:
// power up, zero hpoint/duty, the per-chip duty-engine setup, the timer
// binding, GPIO matrix output routing, then the sig_out_en + duty_start +
// para_up update.
//
// # Fixed clock source
//
// Both chips' LEDC group clock mux is set to XTAL (40 MHz), the source that
// needs no clock-tree arming. timerDivider in ledc.go rounds the fixed-point
// divider to the nearest 1/256.
package ledc

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// hwRegs binds the register window to the volatile mmio accessors: the
// chip helpers in ledc_regs_esp32s3.go / ledc_regs_esp32s31.go take the
// window as an argument so host tests can drive them with a word map.
type hwRegs struct{}

var hwReg hwRegs

func (hwRegs) read(addr uintptr) uint32        { return mmio.Read32(addr) }
func (hwRegs) write(addr uintptr, v uint32)    { mmio.Write32(addr, v) }
func (hwRegs) set(addr uintptr, mask uint32)   { mmio.Set32(addr, mask) }
func (hwRegs) clear(addr uintptr, mask uint32) { mmio.Clear32(addr, mask) }

// s_bmClocked records that the group clock/reset sequence has run;
// it is idempotent, so configuring several timers only pays it once.
var s_bmClocked bool

// bmEnableClock runs the chip's clock/reset bring-up once.
func bmEnableClock() {
	if s_bmClocked {
		return
	}
	bmChipEnableClock(hwReg)
	s_bmClocked = true
}

// bmValidPin reports whether pin is a real output GPIO on this chip: the
// per-chip pad count and the pads missing from the package (ledcPinCount /
// ledcPinGapMask in the register table).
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
	mux := ioMuxBase + ioMuxFirstOffset + uintptr(pin)*ioMuxStride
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
	if dutyRes == 0 || dutyRes > ledcMaxResolution {
		return errBadResolution
	}
	bmEnableClock()
	base := ledcBase
	bmChipPowerUpTimer(hwReg, timer)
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
	bmChipPowerUpChannel(hwReg, ch)
	c := base + uintptr(ch)*ledcChStride
	mmio.Write32(c+ledcRegChHpnt, 0)
	mmio.Write32(c+ledcRegChDuty, 0)
	// Per-chip duty-engine setup (the S31's gamma engine direct range).
	bmChipChannelPrep(hwReg, base, ch)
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
// duty<<4), reassert the chip's direct-duty image, and arm the output.
func setDuty_(ch int32, duty uint32) int32 {
	if ch < 0 || ch >= ledcChannelCount {
		return errBadChannel
	}
	base := ledcBase
	c := base + uintptr(ch)*ledcChStride
	mmio.Write32(c+ledcRegChDuty, duty<<4)
	bmChipSetDuty(hwReg, base, ch)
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
