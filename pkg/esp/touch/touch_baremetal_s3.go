//go:build llgo && baremetal && esp32s3

// The register-level touch backend for the ESP32-S3: no ESP-IDF, no FreeRTOS,
// no glue template. It keeps the package's public API byte for byte
// (touch.go) and drives the S3's v2 touch sensor the way the IDF's
// esp_driver_touch_sens (hw_ver2 + touch_sens_common) does, so a plain
// `llgo build -target esp32s3` program can scan pads and read channel data.
//
// The S3 is touch hardware version 2: the FSM and configuration registers
// live in RTC_CNTL (TOUCH_CTRL1/2, TOUCH_SCAN_CTRL, TOUCH_FILTER_CTRL,
// TOUCH_TIMEOUT_CTRL, TOUCH_DAC/DAC1), the per-channel thresholds and data
// words in SENS (TOUCH_CONF, THRES1..14, CHN_ST, STATUS1..14), and the pad
// analog shape in RTCIO (RTC_IO_TOUCH_PADn). Hardware channels are 1..14 and
// map to GPIO1..14; the package numbers them 0..13 (hardware = package + 1).
//
// # What one scan does
//
// Init follows touch_sensor_new_controller: clock gate on, module reset
// pulse, benchmark clear for all channels, then the controller configuration
// (TOUCH_CTRL1 meas_num/sleep cycles, TOUCH_CTRL2 xpd_wait/voltage limits/
// self bias, TOUCH_TIMEOUT_CTRL, idle connection GND, sleep pad cleared).
// ConfigFilter follows touch_sensor_config_filter: filter enable, benchmark
// filter mode + jitter step, denoise level mapping (noise_thres/config2/
// config1 + bypass bits), smooth mode, hysteresis (config3), debounce.
// Config mirrors touch_priv_config_channel + touch_channel_pin_init: the
// 22-bit active threshold into THRESn, charge speed 7 into TOUCH_DAC/DAC1,
// initial charge voltage float (XPD off), benchmark reset pulse, and the pad
// taken to analog (IO_MUX input/pulls off, GPIO output off, RTCIO mux_sel/
// fun_ie/rue/rde off).
//
// Start arms the scan mask (TOUCH_SCAN_CTRL.scan_pad_map + TOUCH_CONF.outen),
// clears the interrupts and active status, enables the FSM timer and starts
// the hardware repeated timer (force-done pulse + slp_timer_en). Stop reverses
// it. Read muxes TOUCH_CONF.data_sel (smooth = 3, benchmark = 2) and reads
// STATUSn.touch_pad_data.
//
// # Polling instead of interrupts
//
// Baremetal has no interrupt machinery in the link, so PollEvent synthesizes
// the active/inactive transitions by diffing CHN_ST.pad_active against the
// previous poll, one transition per call, lowest channel first.
package touch

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

const (
	erInvalidArg   = 0x102 // ESP_ERR_INVALID_ARG
	erInvalidState = 0x103 // ESP_ERR_INVALID_STATE
)

var (
	bmInited   bool
	bmRunning  bool
	bmChanMask uint16 // bit n = package channel n (0..13)
	bmThresh   [14]uint32
	bmPrevAct  uint16
)

// bmDelayUS spins approximately us microseconds: the S3 runs on the 40 MHz
// XTAL at boot, so CCOUNT ticks 40 times per microsecond.
func bmDelayUS(us uint32) {
	start := mmio.Cycles()
	for uint32(mmio.Cycles()-start) < us*40 {
	}
}

// bmForceDone pulses the touch timer force-done field: the signal must last
// at least one slow clock tick (touch_ll_force_done_curr_measurement uses a
// short spin).
func bmForceDonePulse() {
	mmio.Set32(touchRtcBase+rtcTouchCtrl2, rtcTouchForceDoneVal)
	bmDelayUS(3)
	mmio.Clear32(touchRtcBase+rtcTouchCtrl2, rtcTouchForceDoneMsk)
}

// bmBenchmarkReset pulses the benchmark clear for the given hardware channel
// mask (CHN_ST.touch_channel_clr is a write-only 15-bit field).
func bmBenchmarkReset(hwMask uint32) {
	mmio.Write32(touchSensBase+sensTouchChnSt, (hwMask<<sensTouchChannelClrSh)&sensTouchChannelClrM)
}

// bmAnalogPad takes GPIO gpio (a touch pad) to the analog shape
// (gpio_config_as_analog): IO_MUX input/pulls off with the GPIO function,
// GPIO output off, RTCIO mux_sel/fun_ie/rue/rde off and RTC GPIO output off.
func bmAnalogPad(gpio int32) {
	mux := touchIoMuxBase + touchIoMuxFirstOffset + uintptr(gpio)*touchIoMuxStride
	v := mmio.Read32(mux)
	v &^= touchIoMuxFunIE | touchIoMuxFunPU | touchIoMuxFunPD | touchIoMuxMcuSelMsk
	v |= touchIoMuxMcuSelGpio
	mmio.Write32(mux, v)
	mmio.Write32(touchGpioBase+touchGpioEnableW1TC, 1<<uint(gpio))
	pad := touchRtcioBase + rtcioTouchPadBase + uintptr(gpio)*rtcioTouchPadStep
	v = mmio.Read32(pad)
	v &^= rtcioTouchPadMuxSel | rtcioTouchPadFunIE | rtcioTouchPadRue | rtcioTouchPadRde
	mmio.Write32(pad, v)
	mmio.Write32(touchRtcioBase+rtcioGpioEnableW1TC, 1<<uint(gpio))
}

// bmSetChargeSpeed programs the 3-bit charge speed field of hardware channel
// hw (1..14): channels 0..9 live in TOUCH_DAC at bits 29-3n, channels 10..14
// in TOUCH_DAC1 at bits 29-3(n-10) (touch_ll_set_charge_speed).
func bmSetChargeSpeed(hw uint32, speed uint32) {
	reg := touchRtcBase + rtcTouchDac
	num := hw
	if hw >= 10 {
		reg = touchRtcBase + rtcTouchDac1
		num = hw - 10
	}
	sh := uint(29 - num*3)
	v := mmio.Read32(reg)
	v &^= uint32(0x7) << sh
	v |= (speed & 0x7) << sh
	mmio.Write32(reg, v)
}

// init_ is the C.llgo_touch_init replacement: clock gate, module reset, the
// controller configuration (touch_hal_config_controller v2 branch) and the
// IDF v2 sample defaults.
func init_(chargeTimes, divNum, powerOnWaitUs, measIntervalUs, maxMeasTimeUs, outMode int32) int32 {
	if bmInited {
		return erInvalidState
	}
	if chargeTimes <= 0 || chargeTimes > 0xFFFF || powerOnWaitUs < 0 ||
		measIntervalUs < 0 || maxMeasTimeUs < 0 {
		return erInvalidArg
	}
	// The S3 v2 sensor has no output-mode or clock-divider knob; the sample
	// configuration carries charge times and the analog shape only.
	_, _ = divNum, outMode
	// Clock gate on, module reset pulse (touch_ll_enable_clock_gate +
	// touch_ll_reset_module).
	mmio.Set32(touchRtcBase+rtcTouchCtrl2, rtcTouchClkGateEn)
	mmio.Set32(touchRtcBase+rtcTouchCtrl2, rtcTouchReset)
	mmio.Clear32(touchRtcBase+rtcTouchCtrl2, rtcTouchReset)
	// Clear every channel's benchmark (touch_priv_enable_module).
	bmBenchmarkReset(0x7FFF)
	// TOUCH_CTRL1: charge times (meas_num) and the measurement interval in
	// RTC_SLOW ticks.
	w := mmio.Read32(touchRtcBase + rtcTouchCtrl1)
	w &^= rtcTouchMeasNumMsk | rtcTouchSleepCyclesMsk
	w |= (uint32(chargeTimes) << rtcTouchMeasNumSh) & rtcTouchMeasNumMsk
	iv := uint32(uint64(measIntervalUs) * uint64(touchRtcSlowHz) / 1_000_000)
	w |= iv & rtcTouchSleepCyclesMsk
	mmio.Write32(touchRtcBase+rtcTouchCtrl1, w)
	// TOUCH_CTRL2: power-on wait in RTC_FAST ticks, voltage limits, self bias.
	waitTicks := uint32(powerOnWaitUs) * (uint32(touchRtcFastHz) / 1_000_000)
	if waitTicks > 0xFF {
		waitTicks = 0xFF
	}
	w = mmio.Read32(touchRtcBase + rtcTouchCtrl2)
	w &^= rtcTouchXpdWaitMsk | rtcTouchDrefhMsk | rtcTouchDreflMsk |
		rtcTouchDrangeMsk | rtcTouchDbias
	w |= (waitTicks << rtcTouchXpdWaitSh) & rtcTouchXpdWaitMsk
	w |= (touchVoltLimH & 0x3) << rtcTouchDrefhSh
	w |= ((touchVoltLimH >> 2) & 0x3) << rtcTouchDrangeSh
	w |= (touchVoltLimL & 0x3) << rtcTouchDreflSh
	w |= rtcTouchDbias // TOUCH_BIAS_TYPE_SELF
	mmio.Write32(touchRtcBase+rtcTouchCtrl2, w)
	// Measurement timeout cap (0 disables it).
	if maxMeasTimeUs > 0 {
		to := uint32(maxMeasTimeUs) * (uint32(touchRtcFastHz) / 1_000_000)
		if to > rtcTouchTimeoutNumMsk {
			to = rtcTouchTimeoutNumMsk
		}
		mmio.Write32(touchRtcBase+rtcTouchTimeoutCtl, rtcTouchTimeoutEn|(to&rtcTouchTimeoutNumMsk))
	} else {
		mmio.Clear32(touchRtcBase+rtcTouchTimeoutCtl, rtcTouchTimeoutEn)
	}
	// Idle channels connected to GND (TOUCH_IDLE_CONN_GND).
	mmio.Set32(touchRtcBase+rtcTouchScanCtrl, rtcTouchInactiveConn)
	// Sleep pad = 0 (TOUCH_LL_NULL_CHANNEL).
	w = mmio.Read32(touchRtcBase + rtcTouchSlpThres)
	w &^= rtcTouchSlpPadMsk
	mmio.Write32(touchRtcBase+rtcTouchSlpThres, w)
	bmInited = true
	bmRunning = false
	bmChanMask = 0
	bmPrevAct = 0
	return 0
}

// configFilter is the C.llgo_touch_config_filter replacement
// (touch_sensor_config_filter + touch_ll_filter_*): filter enable, benchmark
// filter mode, jitter step, denoise level mapping, smooth mode, hysteresis
// and debounce.
func configFilter(bmMode, jitterStep, denoiseLvl, smooth, hysteresis, debounce int32) int32 {
	if !bmInited {
		return erInvalidState
	}
	if bmMode < 0 || bmMode > 6 || jitterStep < 0 || jitterStep > 15 ||
		denoiseLvl < 0 || denoiseLvl > 4 || smooth < 0 || smooth > 3 ||
		hysteresis < 0 || hysteresis > 3 || debounce < 0 || debounce > 7 {
		return erInvalidArg
	}
	hwMode := uint32(bmMode)
	if hwMode == touchBmJitterPkg {
		hwMode = touchBmJitterHw // v2: IIR_256 is 6, Jitter is 7
	}
	alwaysUpdate := denoiseLvl == 0
	var noiseThres uint32
	if !alwaysUpdate {
		if denoiseLvl == 4 {
			noiseThres = 3
		} else {
			noiseThres = uint32(3 - denoiseLvl)
		}
	}
	w := mmio.Read32(touchRtcBase + rtcTouchFilterCtrl)
	w &^= rtcTouchFilterModeMsk | rtcTouchDebounceMsk | rtcTouchHysteresisMsk |
		rtcTouchNoiseThresMsk | rtcTouchConfig2Msk | rtcTouchConfig1Msk |
		rtcTouchJitterStepMsk | rtcTouchSmoothMsk | rtcTouchBypassNoise |
		rtcTouchBypassNn
	w |= rtcTouchFilterEn
	w |= (hwMode << rtcTouchFilterModeSh) & rtcTouchFilterModeMsk
	w |= (uint32(jitterStep) << rtcTouchJitterStepSh) & rtcTouchJitterStepMsk
	w |= (noiseThres << rtcTouchNoiseThresSh) & rtcTouchNoiseThresMsk
	w |= (noiseThres << rtcTouchConfig2Sh) & rtcTouchConfig2Msk
	w |= (uint32(0xF) << rtcTouchConfig1Sh) & rtcTouchConfig1Msk
	w |= (uint32(smooth) << rtcTouchSmoothSh) & rtcTouchSmoothMsk
	w |= (uint32(hysteresis) << rtcTouchHysteresisSh) & rtcTouchHysteresisMsk
	w |= (uint32(debounce) << rtcTouchDebounceSh) & rtcTouchDebounceMsk
	if alwaysUpdate {
		w |= rtcTouchBypassNoise | rtcTouchBypassNn
	}
	mmio.Write32(touchRtcBase+rtcTouchFilterCtrl, w)
	return 0
}

// configChannel is the C.llgo_touch_config_channel replacement: the 22-bit
// active threshold, charge speed, float initial charge voltage, benchmark
// reset pulse and the pad analog configuration.
func configChannel(chanID int32, activeThresh int32) int32 {
	if !bmInited {
		return erInvalidState
	}
	if chanID < 0 || chanID > 13 {
		return erInvalidArg
	}
	if activeThresh < 0 || uint32(activeThresh) > sensTouchThreshMsk {
		return erInvalidArg
	}
	hw := uint32(chanID) + 1
	th := uint32(activeThresh)
	bmThresh[chanID] = th
	mmio.Write32(touchSensBase+sensTouchThres1+uintptr(chanID)*sensTouchThresStep, th&sensTouchThreshMsk)
	bmSetChargeSpeed(hw, touchChargeSpeed)
	// Initial charge voltage float: pad XPD off (touch_ll_set_init_charge_voltage).
	gpio := touchPinBase + chanID
	pad := touchRtcioBase + rtcioTouchPadBase + uintptr(gpio)*rtcioTouchPadStep
	mmio.Clear32(pad, rtcioTouchPadXpd)
	// Benchmark reset for the fresh threshold.
	bmBenchmarkReset(1 << hw)
	bmAnalogPad(gpio)
	bmChanMask |= 1 << uint(chanID)
	return 0
}

// start is the C.llgo_touch_start replacement: arm the scan mask, clear the
// interrupts and active status, enable the FSM timer and start the hardware
// repeated timer.
func start() int32 {
	if !bmInited {
		return erInvalidState
	}
	if bmRunning || bmChanMask == 0 {
		return erInvalidState
	}
	hwMask := (uint32(bmChanMask) << 1) & sensTouchOutEnMsk
	// touch_ll_enable_channel_mask: scan group + data output enable mask.
	w := mmio.Read32(touchRtcBase + rtcTouchScanCtrl)
	w &^= rtcTouchScanPadMapMsk
	w |= (hwMask << rtcTouchScanPadMapSh) & rtcTouchScanPadMapMsk
	mmio.Write32(touchRtcBase+rtcTouchScanCtrl, w)
	w = mmio.Read32(touchSensBase + sensTouchConf)
	w &^= sensTouchOutEnMsk
	w |= hwMask
	mmio.Write32(touchSensBase+sensTouchConf, w)
	// Fresh status: clear pending touch interrupts and the active status.
	mmio.Write32(touchRtcBase+rtcIntClr, rtcTouchIntAll)
	mmio.Set32(touchSensBase+sensTouchConf, sensTouchStatusClr)
	bmPrevAct = 0
	// touch_ll_enable_fsm_timer(true): force-done pulse, start_force = 0.
	bmForceDonePulse()
	mmio.Clear32(touchRtcBase+rtcTouchCtrl2, rtcTouchStartForce)
	// touch_ll_start_fsm_repeated_timer: force-done pulse, slp_timer_en = 1.
	bmForceDonePulse()
	mmio.Set32(touchRtcBase+rtcTouchCtrl2, rtcTouchSlpTimerEn)
	bmRunning = true
	return 0
}

// stop is the C.llgo_touch_stop replacement: timer off, force-done pulse,
// FSM timer trigger switched back to software.
func stop() int32 {
	if !bmInited || !bmRunning {
		return erInvalidState
	}
	mmio.Clear32(touchRtcBase+rtcTouchCtrl2, rtcTouchSlpTimerEn)
	bmForceDonePulse()
	mmio.Set32(touchRtcBase+rtcTouchCtrl2, rtcTouchStartForce)
	bmRunning = false
	return 0
}

// readChan_ is the C.llgo_touch_read replacement: mux the data selector
// (package 0 = smooth / 1 = benchmark map to the LL's 3 / 2) and read the
// channel's STATUS word.
func readChan_(chanID int32, dataType int32, out *uint32) int32 {
	if out == nil {
		return erInvalidArg
	}
	if !bmInited {
		return erInvalidState
	}
	if chanID < 0 || chanID > 13 {
		return erInvalidArg
	}
	if bmChanMask&(1<<uint(chanID)) == 0 {
		return erInvalidState // the driver's "channel not found" refusal
	}
	llType := uint32(3) // TOUCH_LL_READ_SMOOTH
	if dataType == 1 {
		llType = 2 // TOUCH_LL_READ_BENCHMARK
	}
	w := mmio.Read32(touchSensBase + sensTouchConf)
	w &^= sensTouchDataSelMsk
	w |= (llType << sensTouchDataSelSh) & sensTouchDataSelMsk
	mmio.Write32(touchSensBase+sensTouchConf, w)
	*out = mmio.Read32(touchSensBase+sensTouchStatus1+uintptr(chanID)*sensTouchStatusStep) & sensTouchPadDataMsk
	return 0
}

// calibrate is the C.llgo_touch_recalibrate replacement: the channel's
// benchmark reset pulse.
func calibrate(chanID int32) int32 {
	if !bmInited {
		return erInvalidState
	}
	if chanID < 0 || chanID > 13 || bmChanMask&(1<<uint(chanID)) == 0 {
		return erInvalidArg
	}
	bmBenchmarkReset(1 << (uint32(chanID) + 1))
	return 0
}

// setThreshold is the C.llgo_touch_set_threshold replacement: the driver's
// stop -> reconfigure -> restart cycle (channels only reconfigure while
// disabled; the cycle always ends running).
func setThreshold(chanID int32, thresh int32) int32 {
	if !bmInited {
		return erInvalidState
	}
	if chanID < 0 || chanID > 13 || bmChanMask&(1<<uint(chanID)) == 0 {
		return erInvalidArg
	}
	wasRunning := bmRunning
	if wasRunning {
		if e := stop(); e != 0 {
			return e
		}
	}
	if e := configChannel(chanID, thresh); e != 0 {
		return e
	}
	if wasRunning {
		return start()
	}
	return 0
}

// pollEvent is the C.llgo_touch_poll_event replacement: diff the hardware's
// pad_active mask against the previous poll, one transition per call.
func pollEvent(outChan *int32, outActive *int32) bool {
	if outChan == nil || outActive == nil || !bmInited || !bmRunning {
		return false
	}
	// pad_active bit n is hardware channel n (1..14); shift down to the
	// package's 0..13 numbering.
	cur := uint16((mmio.Read32(touchSensBase+sensTouchChnSt) & sensTouchPadActiveMsk) >> 1)
	changed := cur ^ bmPrevAct
	if changed == 0 {
		return false
	}
	for ch := uint16(0); ch < 14; ch++ {
		bit := uint16(1) << ch
		if changed&bit == 0 {
			continue
		}
		*outChan = int32(ch)
		if cur&bit != 0 {
			*outActive = 1
		} else {
			*outActive = 0
		}
		bmPrevAct ^= bit
		return true
	}
	return false
}

// deinit is the C.llgo_touch_deinit replacement: stop, clock off, reset the
// Go-side state.
func deinit() int32 {
	if !bmInited {
		return errNotInit
	}
	if bmRunning {
		if e := stop(); e != 0 {
			return e
		}
	}
	mmio.Clear32(touchRtcBase+rtcTouchCtrl2, rtcTouchClkGateEn)
	bmInited = false
	bmRunning = false
	bmChanMask = 0
	bmPrevAct = 0
	bmThresh = [14]uint32{}
	return 0
}
