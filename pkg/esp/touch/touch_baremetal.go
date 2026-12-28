//go:build llgo && baremetal && esp32s31

// The register-level touch backend: no ESP-IDF, no FreeRTOS, no glue
// template. It keeps the package's public API byte for byte (touch.go) and
// drives the S31's v3 touch sensor the way the IDF's esp_driver_touch
// component does, so a plain `llgo build -target esp32s31` program can scan
// pads and read channel data.
//
// The backend is chosen by build tags: llgo.idf builds keep the driver path
// (touch_idf.go), every other build keeps the honest stub (touch_stub.go) -
// except a baremetal llgo build of the S31 (the only chip touch.go
// documents), which is this file.
//
// # What one scan does
//
// The v3 sensor lives in two register windows: the AON domain carries the
// configuration (scan group, per-sample analog shape, filters, thresholds,
// the FSM mux) and the SENS block carries the measurement state (interrupt
// flags, the active-channel status, the per-channel data words). The setup
// mirrors touch_sens_hal_configure + touch_sens_start_scanning
// (esp_hal_touch_sens/touch_sens_hal.c and esp_driver_touch/
// touch_sens_common.c): clock gate on, module reset pulse, the data output
// gate on, the tick conversions (power-on wait and measurement timeout in
// RTC_FAST ticks, the sleep interval in RTC_SLOW ticks), the single sample
// configuration (charge count, clock division, the RC/driver/bias analog
// defaults), then per channel: the 16-bit active threshold into PADx_TH0,
// a benchmark reset pulse, and the pad taken to analog (input/output and
// pulls off, GPIO function - the gpio_config_as_analog shape).
//
// Start arms the scan group (SCAN_CTRL1.scan_pad_map + FILTER2.outen, the
// touch_ll_enable_channel_mask pair), clears the interrupt and active
// status, enables the FSM and starts the hardware repeated timer (the PMU
// sleep timer with a force-done pulse first, touch_ll_start_fsm_repeated_
// timer). Stop reverses it. Read muxes the data selector (smooth = data
// type 3, benchmark = 2) and reads the channel's STATUS word.
//
// # Polling instead of interrupts
//
// The IDF backend runs ISR callbacks into a Go-side event ring; baremetal
// has no interrupt machinery in the link, so PollEvent synthesizes the same
// active/inactive transitions by diffing CHN_STATUS.pad_active against the
// previous poll - a poll sees only the state at poll time, which the API
// doc already frames (the events are transitions, not data). Reads,
// thresholds, calibration and the filter configuration are the hardware
// paths the IDF uses.
package touch

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// The glue's slot-table semantics mirrored: the sensor is a singleton
// (Init/Deinit), with per-channel configuration tracked Go-side so the
// scan mask, the benchmark resets and the pad-analog config stay
// consistent.
var (
	bmInited   bool
	bmRunning  bool
	bmChanMask uint16 // channels configured via Config (bit n = channel n)
	bmThresh   [14]uint32
	bmPrevAct  uint16 // the pad_active mask at the last PollEvent
)

// bmErr codes (the esp_err values the glue/driver report for the same
// misuse; the package's own 0x73xx segment lives in touch.go).
const (
	erInvalidArg   = 0x102 // ESP_ERR_INVALID_ARG
	erInvalidState = 0x103 // ESP_ERR_INVALID_STATE
)

func bmAon(off uintptr) uintptr  { return touchAonBase + off }
func bmSens(off uintptr) uintptr { return touchSensBase + off }

// bmDelayUS spins approximately us microseconds (the family's tick).
func bmDelayUS(us uint32) {
	start := mmio.Cycles()
	for uint32(mmio.Cycles()-start) < us*160 {
	}
}

// bmForceDone pulses the PMU force-done bit; the signal must last at
// least one slow-clock tick (touch_ll_force_done_curr_measurement uses a
// 3 us spin).
func bmForceDonePulse() {
	mmio.Set32(touchPmuBase+touchPwrCtrlOff, touchForceDone)
	bmDelayUS(3)
	mmio.Clear32(touchPmuBase+touchPwrCtrlOff, touchForceDone)
}

// bmAnalogPad takes the channel's GPIO to the analog shape
// (gpio_config_as_analog): input buffer off, output off, both pulls off,
// pad function GPIO.
func bmAnalogPad(gpio int32) {
	mux := uintptr(0x20582000) + uintptr(gpio)*4 // IO_MUX (reg_base.h:74)
	v := mmio.Read32(mux)
	v &^= (1 << 9) | (1 << 8) | (1 << 7) // FUN_IE, FUN_PU, FUN_PD
	v &^= 0x7 << 12                      // MCU_SEL
	v |= 1 << 12                         // PIN_FUNC_GPIO = 1
	mmio.Write32(mux, v)
	mmio.Write32(uintptr(0x20583000)+0x3C, 1<<uint(gpio)) // GPIO_ENABLE_W1TC (gpio_reg.h:218)
}

// init_ is the C.llgo_touch_init replacement: clock gate, module reset,
// output gate, the tick conversions and the single sample configuration
// (touch_sens_hal.c:25-58 + touch_version_specific.c's per-sample
// defaults).
func init_(chargeTimes, divNum, powerOnWaitUs, measIntervalUs, maxMeasTimeUs, outMode int32) int32 {
	if bmInited {
		return erInvalidState
	}
	if chargeTimes <= 0 || chargeTimes > 0x3FF || divNum <= 0 || divNum > 8 {
		return erInvalidArg
	}
	// Clock gate + module reset pulse + the data output gate
	// (touch_ll_enable_module_clock / _reset_module; the gate sits
	// reset-high, the reset pulse is the write-one-then-zero dance).
	clk := touchLpClkrst + touchClkCtrlOff
	mmio.Set32(clk, touchClkEn)
	mmio.Set32(clk, touchRstEn)
	mmio.Clear32(clk, touchRstEn)
	w := mmio.Read32(bmAon(aonWork))
	w |= aonOutGate
	mmio.Write32(bmAon(aonWork), w)
	// Tick conversions: power-on wait in RTC_FAST ticks (<= 0x7FFF), the
	// measurement interval in RTC_SLOW ticks, the optional measurement
	// cap in RTC_FAST ticks (the driver's us * freq / 1e6 shapes).
	waitTicks := uint32(powerOnWaitUs) * (touchRtcFastHz / 1_000_000)
	if waitTicks > 0x7FFF {
		waitTicks = 0x7FFF
	}
	w = mmio.Read32(bmAon(aonScanCtrl1))
	w &^= aonXpdWaitMsk
	w |= (waitTicks << aonXpdWaitSh) & aonXpdWaitMsk
	mmio.Write32(bmAon(aonScanCtrl1), w)
	ivTicks := uint32(uint64(measIntervalUs) * uint64(touchRtcSlowHz) / 1_000_000)
	w = mmio.Read32(touchPmuBase + touchPwrCtrlOff)
	w &^= touchSleepCycMsk
	w |= ivTicks & touchSleepCycMsk
	mmio.Write32(touchPmuBase+touchPwrCtrlOff, w)
	w = mmio.Read32(bmAon(aonScanCtrl2))
	w &^= aonTimeoutEn | aonTimeoutMsk
	if maxMeasTimeUs > 0 {
		to := uint32(maxMeasTimeUs) * (touchRtcFastHz / 1_000_000)
		if to > 0xFFFF {
			to = 0xFFFF
		}
		w |= aonTimeoutEn | ((to << aonTimeoutSh) & aonTimeoutMsk)
	}
	mmio.Write32(bmAon(aonScanCtrl2), w)
	// Sample configuration 0: charge count, clock division, out mode, and
	// the analog shape the S31 touch example uses
	// (TOUCH_SENSOR_V3_DEFAULT_SAMPLE_CONFIG2(3, 29, 8, 3): dres 3,
	// dcap 29, drv_ls 3, drv_hs 8, dbias 5). The S31 sensor never
	// completes a measurement with drivers 0/0 and the minimal RC filter
	// (the dcap/dres/drv fields tune the pad oscillator for the board).
	w = mmio.Read32(bmAon(aonWork))
	w &^= aonDivNum0Msk | aonOutSel
	w |= (uint32(divNum-1) << aonDivNum0Sh) & aonDivNum0Msk
	w |= uint32(outMode) << 25 & aonOutSel
	mmio.Write32(bmAon(aonWork), w)
	w = mmio.Read32(bmAon(aonWorkMeasN))
	w &^= aonMeasNum0Msk
	w |= (uint32(chargeTimes) << aonMeasNum0Sh) & aonMeasNum0Msk
	mmio.Write32(bmAon(aonWorkMeasN), w)
	w = mmio.Read32(bmAon(aonFreq0Para))
	w = (w &^ (aonDcapMsk | aonDresMsk | aonDrvLsMsk | aonDrvHsMsk | aonDbiasMsk)) |
		29 | (3 << aonDresSh) | (3<<aonDrvLsSh)&aonDrvLsMsk |
		(8<<aonDrvHsSh)&aonDrvHsMsk | (5<<aonDbiasSh)&aonDbiasMsk
	mmio.Write32(bmAon(aonFreq0Para), w)
	// FSM off until Start; the mux idles on sample config 0.
	w = mmio.Read32(bmAon(aonMux0))
	w &^= aonFsmEn | aonDoneForce | aonStartForce | aonStartEn
	mmio.Write32(bmAon(aonMux0), w)
	bmInited = true
	bmRunning = false
	bmChanMask = 0
	bmPrevAct = 0
	return 0
}

// configFilter is the C.llgo_touch_config_filter replacement: the FILTER1
// shape plus the denoise bypass pair (touch_ll_filter_set_*; denoise 0
// bypasses the noise/nn judgment exactly like always_update does).
func configFilter(bmMode, jitterStep, denoiseLvl, smooth, hysteresis, debounce int32) int32 {
	if !bmInited {
		return erInvalidState
	}
	if bmMode < 0 || bmMode > 6 || jitterStep < 0 || jitterStep > 15 ||
		denoiseLvl < 0 || denoiseLvl > 3 || smooth < 0 || smooth > 3 ||
		hysteresis < 0 || hysteresis > 3 || debounce < 0 || debounce > 7 {
		return erInvalidArg
	}
	w := mmio.Read32(bmAon(aonFilter1))
	w &^= aonHystMsk | aonNnThresMsk | aonNoiseMsk | aonSmoothMsk |
		aonJitterMsk | aonFilterModeMsk | aonFilterEn | aonDebounceMsk
	w |= (uint32(hysteresis) << aonHystSh) & aonHystMsk
	w |= (uint32(smooth) << aonSmoothSh) & aonSmoothMsk
	w |= (uint32(jitterStep) << aonJitterSh) & aonJitterMsk
	w |= (uint32(bmMode) << aonFilterModeSh) & aonFilterModeMsk
	w |= aonFilterEn
	w |= (uint32(debounce) << aonDebounceSh) & aonDebounceMsk
	if denoiseLvl > 0 {
		w |= (uint32(denoiseLvl) << aonNoiseSh) & aonNoiseMsk
		w |= (uint32(denoiseLvl) << aonNnThresSh) & aonNnThresMsk
	}
	mmio.Write32(bmAon(aonFilter1), w)
	w = mmio.Read32(bmAon(aonFilter2))
	w &^= aonBypassNoise | aonBypassNn
	if denoiseLvl == 0 {
		w |= aonBypassNoise | aonBypassNn
	}
	mmio.Write32(bmAon(aonFilter2), w)
	return 0
}

// configChannel is the C.llgo_touch_config_channel replacement: the 16-bit
// active threshold, a benchmark reset pulse, and the pad to analog.
func configChannel(chanID int32, activeThresh int32) int32 {
	if !bmInited {
		return erInvalidState
	}
	if chanID < 0 || chanID > 13 {
		return erInvalidArg
	}
	if activeThresh < 0 {
		return erInvalidArg
	}
	th := uint32(activeThresh)
	if th > 0xFFFF {
		th = 0xFFFF // the threshold field is 16 bits
	}
	bmThresh[chanID] = th
	mmio.Write32(bmAon(aonPadTh0)+uintptr(chanID)*aonThStride, (th<<aonThSh)&aonThMsk)
	// Benchmark reset for the fresh threshold (the driver's
	// touch priv benchmark reset: CLR.channel_clr pulse).
	mmio.Write32(bmAon(aonClr), 1<<uint(chanID)&aonChanClrMsk)
	bmAnalogPad(gpioMap[chanID])
	bmChanMask |= 1 << uint(chanID)
	return 0
}

// start is the C.llgo_touch_start replacement: arm the scan group, clear
// the status, enable the FSM and start the hardware repeated timer.
func start() int32 {
	if !bmInited {
		return erInvalidState
	}
	if bmRunning || bmChanMask == 0 {
		return erInvalidState
	}
	// Scan group + data mux enable mask (touch_ll_enable_channel_mask).
	w := mmio.Read32(bmAon(aonScanCtrl1))
	w &^= aonScanPadMapMsk
	w |= (uint32(bmChanMask) << aonScanPadMapSh) & aonScanPadMapMsk
	mmio.Write32(bmAon(aonScanCtrl1), w)
	w = mmio.Read32(bmAon(aonFilter2))
	w &^= aonOutenMsk
	w |= (uint32(bmChanMask) << aonOutenSh) & aonOutenMsk
	mmio.Write32(bmAon(aonFilter2), w)
	// Fresh status: all interrupt flags off, active status cleared.
	mmio.Write32(bmSens(sensIntClr), sensIntAll)
	mmio.Write32(bmAon(aonClr), aonStatusClr)
	bmPrevAct = 0
	// FSM on (done/start force follow the enable, touch_ll.h:178-182),
	// then the repeated timer: force-done pulse + sleep timer enable.
	w = mmio.Read32(bmAon(aonMux0))
	w &^= aonDoneForce | aonStartForce
	w |= aonFsmEn
	mmio.Write32(bmAon(aonMux0), w)
	bmForceDonePulse()
	mmio.Set32(touchPmuBase+touchPwrCtrlOff, touchTimerEn)
	bmRunning = true
	return 0
}

// stop is the C.llgo_touch_stop replacement: timer off, force-done pulse,
// FSM off.
func stop() int32 {
	if !bmInited || !bmRunning {
		return erInvalidState
	}
	mmio.Clear32(touchPmuBase+touchPwrCtrlOff, touchTimerEn)
	bmForceDonePulse()
	w := mmio.Read32(bmAon(aonMux0))
	w &^= aonFsmEn
	w |= aonDoneForce | aonStartForce
	mmio.Write32(bmAon(aonMux0), w)
	bmRunning = false
	return 0
}

// readChan_ is the C.llgo_touch_read replacement: mux the data selector
// (the glue's 0=smooth/1=benchmark map to the LL's 3/2) and read the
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
	w := mmio.Read32(bmAon(aonMux0))
	w &^= aonDataSelMsk | aonFreqSelMsk
	w |= (0 << aonFreqSelSh) & aonFreqSelMsk
	w |= (llType << aonDataSelSh) & aonDataSelMsk
	mmio.Write32(bmAon(aonMux0), w)
	*out = mmio.Read32(bmSens(sensStatus0)+uintptr(chanID)*4) & sensPadDataMsk
	return 0
}

// calibrate is the C.llgo_touch_recalibrate replacement: the channel's
// benchmark reset pulse (CLR.channel_clr).
func calibrate(chanID int32) int32 {
	if !bmInited {
		return erInvalidState
	}
	if chanID < 0 || chanID > 13 || bmChanMask&(1<<uint(chanID)) == 0 {
		return erInvalidArg
	}
	mmio.Write32(bmAon(aonClr), 1<<uint(chanID)&aonChanClrMsk)
	return 0
}

// setThreshold is the C.llgo_touch_set_threshold replacement: the glue's
// stop -> reconfigure -> restart cycle (the driver only reconfigures a
// channel while disabled; the cycle always ends running).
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

// pollEvent is the C.llgo_touch_poll_event replacement. No ISR machinery
// exists in a baremetal link, so the active/inactive transitions are
// synthesized by diffing the hardware's pad_active mask against the last
// poll: one transition per call, lowest channel first.
func pollEvent(outChan *int32, outActive *int32) bool {
	if outChan == nil || outActive == nil || !bmInited || !bmRunning {
		return false
	}
	cur := uint16(mmio.Read32(bmSens(sensChnStatus)) & sensPadActiveMsk)
	changed := uint16(cur ^ bmPrevAct)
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

// deinit is the C.llgo_touch_deinit replacement: stop, then clock off,
// then the Go-side state resets (the glue frees its table here).
func deinit() int32 {
	if !bmInited {
		return errNotInit // the glue's ErrNotInit for a pre-Init deinit
	}
	if bmRunning {
		if e := stop(); e != 0 {
			return e
		}
	}
	mmio.Clear32(touchLpClkrst+touchClkCtrlOff, touchClkEn)
	bmInited = false
	bmRunning = false
	bmChanMask = 0
	bmPrevAct = 0
	bmThresh = [14]uint32{}
	return 0
}
