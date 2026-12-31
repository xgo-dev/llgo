//go:build esp32s31

// Register facts the baremetal touch backend needs for the ESP32-S31. Every
// value is transcribed from the ESP-IDF SOC headers (paths relative to
// components/), with the line it comes from.
//
//	register/soc/reg_base.h:87,88,92,109  PMU 0x20704000, TOUCH_AON 0x20705000, LP_PERICLKRST 0x20710000, TOUCH_SENS 0x20816000
//	register/soc/lp_peri_clkrst_reg.h:245-248 + struct:218-234  TOUCH_CTRL +0x2c: clk_en b30 (reset high), rst_en b31
//	register/soc/pmu_reg.h:4188-4212     TOUCH_PWR_CTRL +0x204: sleep_cycles [15:0], wait_cycles [29:21], sleep_timer_en b30, force_done b31
//	register/soc/touch_aon_reg.h         the TOUCH_AON block (offsets below)
//	register/soc/touch_aon_struct.h      the field positions (cited per field)
//	register/soc/touch_reg.h             the TOUCH_SENS block
//	esp_hal_touch_sens/esp32s31/include/hal/touch_sensor_ll.h  the setter semantics (cited per step)
//	soc/esp32s31/include/soc/clk_tree_defs.h:55-56,123-127  RC_FAST ~17.5 MHz, RC_SLOW ~136 kHz, RTC_FAST default = XTAL 40 MHz
package touch

const (
	// touchAonBase is the AON-domain touch block; touchSensBase the
	// measurement/data block (reg_base.h:88,109).
	touchAonBase  uintptr = 0x20705000
	touchSensBase uintptr = 0x20816000
	touchPmuBase  uintptr = 0x20704000
	touchLpClkrst uintptr = 0x20710000

	// LP_PERICLKRST.TOUCH_CTRL (+0x2c, lp_peri_clkrst_reg.h:245-248): the
	// clock gate sits reset-high (b30) and the reset pulse at b31.
	touchClkCtrlOff uintptr = 0x2C
	touchClkEn      uint32  = 1 << 30
	touchRstEn      uint32  = 1 << 31

	// PMU.TOUCH_PWR_CTRL (+0x204, pmu_reg.h:4188-4212): the measurement
	// sleep interval, the FSM timer enable and the force-done pulse.
	touchPwrCtrlOff  uintptr = 0x204
	touchSleepCycMsk uint32  = 0xFFFF << 0 // sleep_cycles [15:0]
	touchTimerEn     uint32  = 1 << 30     // sleep_timer_en
	touchForceDone   uint32  = 1 << 31     // force_done

	// TOUCH_AON register offsets (touch_aon_reg.h).
	aonScanCtrl1 uintptr = 0x04 // :42   scan group + xpd wait
	aonScanCtrl2 uintptr = 0x08 // :75   timeout + freq scan
	aonWork      uintptr = 0x0C // :122  div/out mode/gate
	aonWorkMeasN uintptr = 0x10 // :169  charge times (meas_num)
	aonFilter1   uintptr = 0x14 // :195  the data/benchmark filter shape
	aonFilter2   uintptr = 0x18 // :277  outen mask + denoise bypass
	aonFilter3   uintptr = 0x1C // :303  benchmark sw update
	aonClr       uintptr = 0x28 // :381  benchmark + status clears (WT)
	aonFreq0Para uintptr = 0x30 // :433  the sample config's analog shape
	aonAnaPara   uintptr = 0x3C // :574  buffer drive
	aonMux0      uintptr = 0x40 // :614  data mux + FSM control
	aonMux1      uintptr = 0x44 // :675  software start/xpd masks
	aonPadTh0    uintptr = 0x48 // :694  PADx_THy base, stride 0xc

	// SCAN_CTRL1 fields (touch_aon_struct.h): scan_pad_map [16:2] is the
	// scan group, touch_xpd_wait [31:17] the power-on wait in RTC_FAST
	// ticks; WORK: div_num0 [24:22] holds div-1, out_sel b25 the counting
	// mode, out_gate b27 the data output gate; WORK_MEAS_NUM: meas_num0
	// [29:20] is the charge/discharge count (touch_ll_set_charge_times,
	// touch_sensor_ll.h:103-114).
	aonScanPadMapMsk uint32 = 0x7FFF << 2
	aonScanPadMapSh  uint   = 2
	aonXpdWaitMsk    uint32 = 0x7FFF << 17
	aonXpdWaitSh     uint   = 17
	aonDivNum0Msk    uint32 = 0x7 << 22
	aonDivNum0Sh     uint   = 22
	aonOutSel        uint32 = 1 << 25
	aonOutGate       uint32 = 1 << 27
	aonMeasNum0Msk   uint32 = 0x3FF << 20
	aonMeasNum0Sh    uint   = 20

	// SCAN_CTRL2: timeout_num [21:6] + timeout_en b22.
	aonTimeoutMsk uint32 = 0xFFFF << 6
	aonTimeoutSh  uint   = 6
	aonTimeoutEn  uint32 = 1 << 22

	// FILTER1 (touch_aon_reg.h:195-276): hysteresis [2:1], nn_thres [4:3],
	// noise_thres [6:5], smooth_lvl [8:7], jitter_step [12:9], filter_mode
	// [15:13] (the benchmark filter), filter_en b16, nn_limit [20:17]
	// (reset 5), approach_limit [28:21] (reset 80), debounce_limit [31:29].
	aonHystMsk       uint32 = 0x3 << 1
	aonHystSh        uint   = 1
	aonNnThresMsk    uint32 = 0x3 << 3
	aonNnThresSh     uint   = 3
	aonNoiseMsk      uint32 = 0x3 << 5
	aonNoiseSh       uint   = 5
	aonSmoothMsk     uint32 = 0x3 << 7
	aonSmoothSh      uint   = 7
	aonJitterMsk     uint32 = 0xF << 9
	aonJitterSh      uint   = 9
	aonFilterModeMsk uint32 = 0x7 << 13
	aonFilterModeSh  uint   = 13
	aonFilterEn      uint32 = 1 << 16
	aonNnLimitMsk    uint32 = 0xF << 17
	aonNnLimitSh     uint   = 17
	aonDebounceMsk   uint32 = 0x7 << 29
	aonDebounceSh    uint   = 29

	// FILTER2: outen [29:15] is the enabled-channel mask the data mux
	// drives, the bypass flags at 30/31 (touch_ll_enable_channel_mask,
	// touch_sensor_ll.h:332-337).
	aonOutenMsk    uint32 = 0x7FFF << 15
	aonOutenSh     uint   = 15
	aonBypassNoise uint32 = 1 << 30
	aonBypassNn    uint32 = 1 << 31

	// FILTER3: update_benchmark_sw b16 (WT) re-seats the benchmark.
	aonUpdateBm uint32 = 1 << 16

	// CLR (touch_aon_reg.h:381-399): channel_clr [14:0] (WT) resets a
	// channel's benchmark, status_clr b15 (WT) clears the active status.
	aonChanClrMsk uint32 = 0x7FFF << 0
	aonStatusClr  uint32 = 1 << 15

	// FREQ0_SCAN_PARA (touch_aon_reg.h:433-479): the sample config's
	// analog shape - dcap_lpf [6:0], dres_lpf [8:7], drv_ls [12:9],
	// drv_hs [17:13], dbias [22:18].
	aonDcapMsk  uint32 = 0x7F << 0
	aonDresMsk  uint32 = 0x3 << 7
	aonDresSh   uint   = 7
	aonDrvLsMsk uint32 = 0xF << 9
	aonDrvLsSh  uint   = 9
	aonDrvHsMsk uint32 = 0x1F << 13
	aonDrvHsSh  uint   = 13
	aonDbiasMsk uint32 = 0x1F << 18
	aonDbiasSh  uint   = 18

	// MUX0 (touch_aon_reg.h:614-674): data_sel [9:8] (2 = benchmark,
	// 3 = smooth, touch_ll_read_chan_data:396-404), freq_sel [11:10]
	// (the sample config id), fsm_en b29, done_force b28, start_force
	// b31, start_en b30 (WT oneshot). MUX1: touch_start [14:0] and
	// touch_xpd [29:15] software masks.
	aonDataSelMsk   uint32 = 0x3 << 8
	aonDataSelSh    uint   = 8
	aonFreqSelMsk   uint32 = 0x3 << 10
	aonFreqSelSh    uint   = 10
	aonDoneForce    uint32 = 1 << 28
	aonFsmEn        uint32 = 1 << 29
	aonStartEn      uint32 = 1 << 30
	aonStartForce   uint32 = 1 << 31
	aonMux1StartMsk uint32 = 0x7FFF << 0
	aonMux1XpdMsk   uint32 = 0x7FFF << 15
	aonMux1XpdSh    uint   = 15

	// PADx_THy: threshold [31:16] (touch_ll_set_chan_active_threshold:280).
	aonThMsk    uint32  = 0xFFFF << 16
	aonThSh     uint    = 16
	aonThStride uintptr = 0x0C // PADx base stride (PAD1_TH0 0x54 - PAD0_TH0 0x48)

	// TOUCH_SENS register offsets (touch_reg.h): the interrupt block
	// (baremetal polls instead of enabling), CHN_STATUS (pad_active
	// [14:0], meas_done b15) and the per-channel STATUS_n data words
	// (pad_data [15:0], touch_ll_read_chan_data).
	sensIntRaw    uintptr = 0x00 // :16
	sensIntSt     uintptr = 0x04 // :70
	sensIntEna    uintptr = 0x08 // :124
	sensIntClr    uintptr = 0x0C // :178
	sensChnStatus uintptr = 0x10 // :232
	sensStatus0   uintptr = 0x14 // :258, STATUS_n stride 4

	sensIntAll       uint32 = 0x7F
	sensPadActiveMsk uint32 = 0x7FFF << 0
	sensPadDataMsk   uint32 = 0xFFFF << 0

	// The interrupt bits (touch_reg.h:16-63): scan_done b0, done b1,
	// active b2, inactive b3, timeout b4, approach_loop_done b5,
	// baseline_update b6.
	sensIntScanDone uint32 = 1 << 0
	sensIntDone     uint32 = 1 << 1
	sensIntActive   uint32 = 1 << 2
	sensIntInactive uint32 = 1 << 3

	// Nominal clock ticks the tick conversions use. The driver resolves
	// both through esp_clk_tree at runtime; the baremetal backend takes
	// the defaults' nominal values (RTC_FAST default source is the 40 MHz
	// XTAL, RTC_SLOW the ~136 kHz RC - clk_tree_defs.h:55-56,123-127).
	touchRtcFastHz uint32 = 40_000_000
	touchRtcSlowHz uint32 = 136_000
)
