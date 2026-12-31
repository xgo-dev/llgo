//go:build esp32s3

// Register facts the baremetal touch backend needs for the ESP32-S3. Every
// value is transcribed from the ESP-IDF v6.1.1 SOC headers (paths relative to
// components/), with the line it comes from. The S3 touch sensor is hardware
// version 2: the FSM/configuration registers live in RTC_CNTL, the thresholds,
// data and status words in SENS, and the pad analog shape in RTCIO.
//
//	register/soc/reg_base.h:14,15,16,18,9  RTCCNTL 0x60008000, RTCIO 0x60008400, SENS 0x60008800, IO_MUX 0x60009000, GPIO 0x60004000
//	register/soc/rtc_cntl_reg.h:2813-3650  TOUCH_CTRL1/2, SCAN_CTRL, SLP_THRES, FILTER_CTRL, TIMEOUT_CTRL, TOUCH_DAC/DAC1
//	register/soc/sens_reg.h:565-1000       TOUCH_CONF, THRES1..14, CHN_ST, STATUS0..14
//	register/soc/rtc_io_reg.h:617-1653     RTC_IO_TOUCH_PAD0..14
//	register/soc/rtc_io_reg.h:55           RTC_GPIO_ENABLE_W1TC
//	register/soc/gpio_reg.h:125            GPIO_ENABLE_W1TC
//	register/soc/io_mux_reg.h:183          GPIO0_U at IO_MUX+0x04
//	esp_hal_touch_sens/esp32s3/include/hal/touch_sensor_ll.h  the LL sequences
//	esp_driver_touch_sens/hw_ver2/touch_version_specific.c + touch_sens_common.c  driver sequence
//	soc/esp32s3/include/soc/clk_tree_defs.h:95,86  RTC_FAST default XTAL_D2 = 20 MHz, RTC_SLOW default RC_SLOW 136 kHz
//	esp_hal_touch_sens/esp32s3/touch_sensor_periph.c  channel -> GPIO map (1..14)
//	include/soc/gpio_pins.h  (not used)
package touch

const (
	touchRtcBase   uintptr = 0x60008000 // DR_REG_RTCCNTL_BASE (reg_base.h:14)
	touchRtcioBase uintptr = 0x60008400 // DR_REG_RTCIO_BASE (reg_base.h:15)
	touchSensBase  uintptr = 0x60008800 // DR_REG_SENS_BASE (reg_base.h:16)
	touchIoMuxBase uintptr = 0x60009000 // DR_REG_IO_MUX_BASE (reg_base.h:18)
	touchGpioBase  uintptr = 0x60004000 // DR_REG_GPIO_BASE (reg_base.h:9)

	// RTCCNTL register offsets (rtc_cntl_reg.h).
	rtcTouchCtrl1      uintptr = 0x108 // TOUCH_CTRL1
	rtcTouchCtrl2      uintptr = 0x10C // TOUCH_CTRL2
	rtcTouchScanCtrl   uintptr = 0x110 // TOUCH_SCAN_CTRL
	rtcTouchSlpThres   uintptr = 0x114 // TOUCH_SLP_THRES
	rtcTouchFilterCtrl uintptr = 0x11C // TOUCH_FILTER_CTRL
	rtcTouchTimeoutCtl uintptr = 0x124 // TOUCH_TIMEOUT_CTRL
	rtcTouchDac        uintptr = 0x14C // TOUCH_DAC (channels 0..9)
	rtcTouchDac1       uintptr = 0x150 // TOUCH_DAC1 (channels 10..14)
	rtcIntClr          uintptr = 0x4C  // RTC_CNTL_INT_CLR

	// Touch interrupt bits in RTC_CNTL_INT_*: scan_done b4, done b6, active
	// b7, inactive b8, timeout b18, prox_done b20 (touch_sensor_ll.h:46-57).
	rtcTouchIntAll uint32 = 1<<4 | 1<<6 | 1<<7 | 1<<8 | 1<<18 | 1<<20

	// TOUCH_CTRL1 (rtc_cntl_reg.h:2813-2826): meas_num [31:16], sleep_cycles
	// [15:0].
	rtcTouchMeasNumMsk     uint32 = 0xFFFF << 16
	rtcTouchMeasNumSh      uint   = 16
	rtcTouchSleepCyclesMsk uint32 = 0xFFFF

	// TOUCH_CTRL2 (rtc_cntl_reg.h:2827-2924): clkgate_en b31, reset b29,
	// timer_force_done [28:27], xpd_wait [24:17], start_force b16,
	// start_en b15, start_fsm_en b14, slp_timer_en b13, dbias b12,
	// drefh [7:6], drefl [5:4], drange [3:2].
	rtcTouchClkGateEn    uint32 = 1 << 31
	rtcTouchReset        uint32 = 1 << 29
	rtcTouchForceDoneMsk uint32 = 0x3 << 27
	rtcTouchForceDoneVal uint32 = 0x3 << 27 // TOUCH_LL_TIMER_FORCE_DONE = 3
	rtcTouchForceDoneClr uint32 = 0         // TOUCH_LL_TIMER_DONE = 0
	rtcTouchXpdWaitMsk   uint32 = 0xFF << 17
	rtcTouchXpdWaitSh    uint   = 17
	rtcTouchStartForce   uint32 = 1 << 16
	rtcTouchStartEn      uint32 = 1 << 15
	rtcTouchStartFsmEn   uint32 = 1 << 14
	rtcTouchSlpTimerEn   uint32 = 1 << 13
	rtcTouchDbias        uint32 = 1 << 12
	rtcTouchDrefhMsk     uint32 = 0x3 << 6
	rtcTouchDrefhSh      uint   = 6
	rtcTouchDreflMsk     uint32 = 0x3 << 4
	rtcTouchDreflSh      uint   = 4
	rtcTouchDrangeMsk    uint32 = 0x3 << 2
	rtcTouchDrangeSh     uint   = 2

	// TOUCH_SCAN_CTRL (rtc_cntl_reg.h:2925-2968): scan_pad_map [24:10],
	// inactive_connection b8.
	rtcTouchScanPadMapMsk uint32 = 0x7FFF << 10
	rtcTouchScanPadMapSh  uint   = 10
	rtcTouchInactiveConn  uint32 = 1 << 8

	// TOUCH_SLP_THRES (rtc_cntl_reg.h:2969-2988): slp_pad [31:27].
	rtcTouchSlpPadMsk uint32 = 0x1F << 27

	// TOUCH_FILTER_CTRL (rtc_cntl_reg.h:3003-3186): filter_en b31,
	// filter_mode [30:28], debounce [27:25], config3 (hysteresis) [24:23],
	// noise_thres [22:21], config2 [20:19], config1 [18:15],
	// jitter_step [14:11], smooth_lvl [10:9], bypass_noise_thres b8,
	// bypass_nn_thres b7.
	rtcTouchFilterEn      uint32 = 1 << 31
	rtcTouchFilterModeMsk uint32 = 0x7 << 28
	rtcTouchFilterModeSh  uint   = 28
	rtcTouchDebounceMsk   uint32 = 0x7 << 25
	rtcTouchDebounceSh    uint   = 25
	rtcTouchHysteresisMsk uint32 = 0x3 << 23
	rtcTouchHysteresisSh  uint   = 23
	rtcTouchNoiseThresMsk uint32 = 0x3 << 21
	rtcTouchNoiseThresSh  uint   = 21
	rtcTouchConfig2Msk    uint32 = 0x3 << 19
	rtcTouchConfig2Sh     uint   = 19
	rtcTouchConfig1Msk    uint32 = 0xF << 15
	rtcTouchConfig1Sh     uint   = 15
	rtcTouchJitterStepMsk uint32 = 0xF << 11
	rtcTouchJitterStepSh  uint   = 11
	rtcTouchSmoothMsk     uint32 = 0x3 << 9
	rtcTouchSmoothSh      uint   = 9
	rtcTouchBypassNoise   uint32 = 1 << 8
	rtcTouchBypassNn      uint32 = 1 << 7

	// TOUCH_TIMEOUT_CTRL (rtc_cntl_reg.h:3187-...): timeout_num [21:0],
	// timeout_en b22.
	rtcTouchTimeoutNumMsk uint32 = 0x3FFFFF
	rtcTouchTimeoutEn     uint32 = 1 << 22

	// SENS register offsets (sens_reg.h).
	sensTouchConf       uintptr = 0x5C // SENS_SAR_TOUCH_CONF
	sensTouchThres1     uintptr = 0x64 // SENS_SAR_TOUCH_THRES1 (channel 1)
	sensTouchThresStep  uintptr = 4
	sensTouchChnSt      uintptr = 0x9C // SENS_SAR_TOUCH_CHN_ST
	sensTouchStatus1    uintptr = 0xA4 // SENS_SAR_TOUCH_STATUS1 (channel 1)
	sensTouchStatusStep uintptr = 4

	// SAR_TOUCH_CONF (sens_reg.h:565-614): data_sel [17:16], status_clr b15,
	// outen [14:0].
	sensTouchDataSelMsk uint32 = 0x3 << 16
	sensTouchDataSelSh  uint   = 16
	sensTouchStatusClr  uint32 = 1 << 15
	sensTouchOutEnMsk   uint32 = 0x7FFF

	// SAR_TOUCH_CHN_ST (sens_reg.h:735-754): meas_done b31, channel_clr
	// [29:15] (WO), pad_active [14:0].
	sensTouchMeasDone     uint32 = 1 << 31
	sensTouchChannelClrSh uint   = 15
	sensTouchChannelClrM  uint32 = 0x7FFF << 15
	sensTouchPadActiveMsk uint32 = 0x7FFF

	// THRESn.thresh and STATUSn.touch_pad_data are 22-bit fields.
	sensTouchThreshMsk  uint32 = 0x3FFFFF
	sensTouchPadDataMsk uint32 = 0x3FFFFF

	// RTCIO touch pad registers (rtc_io_reg.h:617-1726): RTC_IO_TOUCH_PADn
	// at 0x84+4n; pad n serves GPIO n. MUX_SEL b19, XPD b20, TIE_OPT b21,
	// RUE b27, RDE b28, FUN_IE b13.
	rtcioTouchPadBase   uintptr = 0x84
	rtcioTouchPadStep   uintptr = 4
	rtcioTouchPadMuxSel uint32  = 1 << 19
	rtcioTouchPadXpd    uint32  = 1 << 20
	rtcioTouchPadTieOpt uint32  = 1 << 21
	rtcioTouchPadRue    uint32  = 1 << 27
	rtcioTouchPadRde    uint32  = 1 << 28
	rtcioTouchPadFunIE  uint32  = 1 << 13
	rtcioGpioEnableW1TC uintptr = 0x14 // RTC_GPIO_ENABLE_W1TC_REG

	// IO_MUX and GPIO (io_mux_reg.h:183; gpio_reg.h:125).
	touchIoMuxFirstOffset uintptr = 0x04 // GPIO0_U at IO_MUX+0x04
	touchIoMuxStride      uintptr = 4
	touchIoMuxFunIE       uint32  = 1 << 9
	touchIoMuxFunPU       uint32  = 1 << 8
	touchIoMuxFunPD       uint32  = 1 << 7
	touchIoMuxMcuSelMsk   uint32  = 0x7 << 12
	touchIoMuxMcuSelGpio  uint32  = 1 << 12
	touchGpioEnableW1TC   uintptr = 0x28 // GPIO_ENABLE_W1TC_REG

	// Clock rates: RTC_FAST defaults to XTAL_D2 = 20 MHz and RTC_SLOW to
	// RC_SLOW ~136 kHz (clk_tree_defs.h:86,95).
	touchRtcFastHz int32 = 20_000_000
	touchRtcSlowHz int32 = 136_000

	// The IDF S3 defaults (touch_sens_example_config.h V2 defaults):
	// charge speed 7, upper limit 2.2 V (TOUCH_VOLT_LIM_H_2V2 = 11),
	// lower limit 0.5 V (0), idle connection GND, self bias.
	touchChargeSpeed uint32 = 7
	touchVoltLimH    uint32 = 11
	touchVoltLimL    uint32 = 0

	// Package benchmark filter numbering has Jitter at 6 (v3); the v2
	// hardware enum puts IIR_256 at 6 and Jitter at 7
	// (touch_sens_types.h:54-63).
	touchBmJitterPkg uint32 = 6
	touchBmJitterHw  uint32 = 7

	// touchPinBase is GPIO1: package channel n is hardware channel n+1.
	touchPinBase int32 = 1
)
