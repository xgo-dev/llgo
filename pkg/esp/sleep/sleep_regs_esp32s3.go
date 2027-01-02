//go:build esp32s3

// Register facts the baremetal sleep backend needs for the ESP32-S3.
// Every value is transcribed from the ESP-IDF v6.1.1 headers with the
// path and line it comes from.
//
//	soc/esp32s3/register/soc/reg_base.h:14,15,18,37  RTCCNTL 0x60008000, RTCIO 0x60008400, IO_MUX 0x60009000, SYSTIMER 0x60023000
//	soc/esp32s3/register/soc/rtc_cntl_reg.h        RTC_CNTL register offsets and fields (cited per group)
//	soc/esp32s3/register/soc/rtc_io_reg.h, rtc_io_struct.h  RTCIO pad and pin registers
//	soc/esp32s3/include/soc/soc.h:170-171          RTC slow memory 0x50000000..0x50002000 (8 KiB)
//	soc/esp32s3/include/soc/regi2c_defs.h:12,17    analog-I2C master I2C_MST_ANA_CONF0 0x6000E040
//	soc/esp32s3/include/soc/regi2c_dig_reg.h       I2C_DIG_REG block 0x6D, EXT_RTC_DREG_SLEEP 5, EXT_DIG_DREG_SLEEP 7
//	esp_hw_support/port/esp32s3/rtc_sleep.c        default-config derivation and write order
//	esp_hw_support/port/esp32s3/include/soc/rtc.h  trigger bits, sleep flags, timing defaults
//	esp_hal_rtc_timer/esp32s3/include/hal/rtc_timer_ll.h  alarm target and cycle count
//	esp_hal_pmu/esp32s3/include/hal/rtc_cntl_ll.h  wakeup cause and sleep enable
//	esp_hal_gpio/esp32s3/include/hal/rtc_io_ll.h   RTCIO wakeup enable, hold, function select
//	soc/esp32s3/include/soc/reset_reasons.h        RESET_REASON_CORE_DEEP_SLEEP 0x05
//	soc/esp32s3/include/soc/clk_tree_defs.h:40     RC_SLOW ~136 kHz
//	soc/esp32s3/register/soc/uart_reg.h:488,625,1068  UART_INT_CLR +0x10 (wakeup b19), UART_SLEEP_CONF +0x38
//	soc/esp32s3/register/soc/reg_base.h:6,22,48    UART0 0x60000000, UART1 0x60010000, UART2 0x6002E000
//	soc/esp32s3/include/soc/soc_caps.h:208-210     GPIO 0..21 wakeable on HP-periph power-down sleep
//	soc/esp32s3/include/soc/soc_caps.h:404         SOC_PM_RTC_NOT_SUPPORT_UART2_WAKEUP
package sleep

// Register block bases.
const (
	slS3RtcCntlBase uintptr = 0x60008000 // DR_REG_RTCCNTL_BASE
	slS3RtcioBase   uintptr = 0x60008400 // DR_REG_RTCIO_BASE
	slS3RtcMemBase  uintptr = 0x50000000 // SOC_RTC_DATA_LOW
	slS3RtcMemSize  uint32  = 0x2000     // SOC_RTC_DATA_HIGH - SOC_RTC_DATA_LOW
)

// Analog side control (soc/esp32s3/include/soc/regi2c_defs.h:12-15,
// 17-19): 0x6000E040 is the BBPLL calibration register (start, stop and
// done bits), 0x6000E044 gates the analog i2c links. The S3's analog i2c
// master is only reachable through the ROM regi2c entry points, so the
// trim writes go through C (sleep_s3.c), not a memory-mapped transaction
// register.
const (
	slS3AnaConf0  uintptr = 0x6000E040 // I2C_MST_ANA_CONF0_REG
	slS3AnaConfig uintptr = 0x6000E044 // ANA_CONFIG_REG

	slS3BbpllStopForceHigh uint32 = 1 << 2  // I2C_MST_BBPLL_STOP_FORCE_HIGH
	slS3BbpllStopForceLow  uint32 = 1 << 3  // I2C_MST_BBPLL_STOP_FORCE_LOW
	slS3BbpllCalDone       uint32 = 1 << 24 // I2C_MST_BBPLL_CAL_DONE
	slS3AnaConfigBbpll     uint32 = 1 << 17 // ANA_CONFIG.I2C_BBPLL_M: clear to enable BBPLL

	// I2C_DIG_REG (0x6D, host 1): the digital/RTC LDO dbias trim registers
	// (regi2c_dig_reg.h): EXT_RTC_DREG_SLEEP reg 5 [4:0], EXT_DIG_DREG_SLEEP
	// reg 7 [4:0].
	slS3I2cDigReg          uint32 = 0x6D
	slS3DigRegHostID       uint32 = 1
	slS3DigRegRtcDregSleep uint8  = 5
	slS3DigRegDigDregSleep uint8  = 7
)

// RTC_CNTL register offsets (rtc_cntl_reg.h).
const (
	slS3Options0Off         uintptr = 0x000 // RTC_CNTL_OPTIONS0_REG
	slS3SlpTimer0Off        uintptr = 0x004 // RTC_CNTL_SLP_TIMER0_REG (SLP_VAL_LO)
	slS3SlpTimer1Off        uintptr = 0x008 // RTC_CNTL_SLP_TIMER1_REG (SLP_VAL_HI | alarm enable)
	slS3TimeUpdateOff       uintptr = 0x00C // RTC_CNTL_TIME_UPDATE_REG
	slS3TimeLow0Off         uintptr = 0x010 // RTC_CNTL_TIME_LOW0_REG
	slS3TimeHigh0Off        uintptr = 0x014 // RTC_CNTL_TIME_HIGH0_REG
	slS3State0Off           uintptr = 0x018 // RTC_CNTL_STATE0_REG
	slS3Timer1Off           uintptr = 0x01C // RTC_CNTL_TIMER1_REG (PLL/XTAL/CK8M waits)
	slS3Timer2Off           uintptr = 0x020 // RTC_CNTL_TIMER2_REG (ULPCP_TOUCH_START_WAIT)
	slS3AnaConfOff          uintptr = 0x034 // RTC_CNTL_ANA_CONF_REG
	slS3ResetStateOff       uintptr = 0x038 // RTC_CNTL_RESET_STATE_REG
	slS3WakeupStateOff      uintptr = 0x03C // RTC_CNTL_WAKEUP_STATE_REG
	slS3IntRawOff           uintptr = 0x044 // RTC_CNTL_INT_RAW_REG
	slS3IntClrOff           uintptr = 0x04C // RTC_CNTL_INT_CLR_REG
	slS3ExtWakeupConfOff    uintptr = 0x064 // RTC_CNTL_EXT_WAKEUP_CONF_REG
	slS3SlpRejectConfOff    uintptr = 0x068 // RTC_CNTL_SLP_REJECT_CONF_REG
	slS3ClkConfOff          uintptr = 0x074 // RTC_CNTL_CLK_CONF_REG
	slS3SdioConfOff         uintptr = 0x07C // RTC_CNTL_SDIO_CONF_REG
	slS3BiasConfOff         uintptr = 0x080 // RTC_CNTL_BIAS_CONF_REG
	slS3RegOff              uintptr = 0x084 // RTC_CNTL_REG (regulator force)
	slS3PwcOff              uintptr = 0x088 // RTC_CNTL_PWC_REG
	slS3RegulatorDrvCtrlOff uintptr = 0x08C // RTC_CNTL_REGULATOR_DRV_CTRL_REG
	slS3DigPwcOff           uintptr = 0x090 // RTC_CNTL_DIG_PWC_REG
	slS3DigIsoOff           uintptr = 0x094 // RTC_CNTL_DIG_ISO_REG
	slS3WdtConfig0Off       uintptr = 0x098 // RTC_CNTL_WDTCONFIG0_REG
	slS3WdtWprotectOff      uintptr = 0x0B0 // RTC_CNTL_WDTWPROTECT_REG
	slS3PadHoldOff          uintptr = 0x0D8 // RTC_CNTL_PAD_HOLD_REG (pads 0..21)
	slS3ExtWakeup1Off       uintptr = 0x0E0 // RTC_CNTL_EXT_WAKEUP1_REG
	slS3ExtWakeup1StatusOff uintptr = 0x0E4 // RTC_CNTL_EXT_WAKEUP1_STATUS_REG
	slS3SlpWakeupCauseOff   uintptr = 0x130 // RTC_CNTL_SLP_WAKEUP_CAUSE_REG
)

// RTC_CNTL field bits and shifts (rtc_cntl_reg.h field defines).
const (
	slS3Options0XtlForcePu   uint32 = 1 << 13 // RTC_CNTL_XTL_FORCE_PU
	slS3Options0BbI2cForcePu uint32 = 1 << 7  // RTC_CNTL_BB_I2C_FORCE_PU
	// The three analog blocks the BBPLL power-down (clk_ll_bbpll_disable)
	// forces off while a light sleep runs from the crystal.
	slS3Options0BbI2cForcePd    uint32 = 1 << 6  // RTC_CNTL_BB_I2C_FORCE_PD
	slS3Options0BbpllI2cForcePd uint32 = 1 << 8  // RTC_CNTL_BBPLL_I2C_FORCE_PD
	slS3Options0BbpllForcePd    uint32 = 1 << 10 // RTC_CNTL_BBPLL_FORCE_PD

	slS3SlpTimerAlarmEn  uint32 = 1 << 16 // RTC_CNTL_MAIN_TIMER_ALARM_EN
	slS3SlpTimerValHiMsk uint32 = 0xFFFF  // RTC_CNTL_SLP_VAL_HI [15:0]

	slS3TimeUpdate uint32 = 1 << 31 // RTC_CNTL_TIME_UPDATE

	slS3State0SleepEn        uint32 = 1 << 31 // RTC_CNTL_SLEEP_EN
	slS3State0RejectCauseClr uint32 = 1 << 1  // RTC_CNTL_SLP_REJECT_CAUSE_CLR

	slS3IntSlpWakeup uint32 = 1 << 0  // RTC_CNTL_SLP_WAKEUP_INT
	slS3IntSlpReject uint32 = 1 << 1  // RTC_CNTL_SLP_REJECT_INT
	slS3IntMainTimer uint32 = 1 << 10 // RTC_CNTL_MAIN_TIMER_INT

	slS3ExtWakeupGpioFilter uint32 = 1 << 29 // RTC_CNTL_GPIO_WAKEUP_FILTER

	slS3WakeupEnaSh  uint   = 15 // RTC_CNTL_WAKEUP_ENA [31:15]
	slS3WakeupEnaMsk uint32 = 0x1FFFF << 15

	slS3DeepSlpRejectEn   uint32 = 1 << 31 // RTC_CNTL_DEEP_SLP_REJECT_EN
	slS3LightSlpRejectEn  uint32 = 1 << 30 // RTC_CNTL_LIGHT_SLP_REJECT_EN
	slS3SleepRejectEnaSh  uint   = 12      // RTC_CNTL_SLEEP_REJECT_ENA [29:12]
	slS3SleepRejectEnaMsk uint32 = 0x3FFFF << 12
	slS3RejectOptMsk      uint32 = 0x3FFFF // 18-bit SLEEP_REJECT_ENA field

	slS3ClkConfCk8mForcePu       uint32 = 1 << 26 // RTC_CNTL_CK8M_FORCE_PU
	slS3ClkConfCk8mForceNoGating uint32 = 1 << 16 // RTC_CNTL_CK8M_FORCE_NOGATING
	slS3ClkConfXtalNoGating      uint32 = 1 << 28 // RTC_CNTL_XTAL_GLOBAL_FORCE_NOGATING

	slS3SdioForce uint32 = 1 << 22 // RTC_CNTL_SDIO_FORCE
	slS3SdioPdEn  uint32 = 1 << 21 // RTC_CNTL_SDIO_PD_EN

	// RTC_CNTL_BIAS_CONF fields.
	slS3DbgAttenDeepSh     uint   = 18 // RTC_CNTL_DBG_ATTEN_DEEP_SLP [21:18]
	slS3DbgAttenDeepMsk    uint32 = 0xF << 18
	slS3BiasSleepDeep      uint32 = 1 << 16   // RTC_CNTL_BIAS_SLEEP_DEEP_SLP
	slS3PdCurDeep          uint32 = 1 << 14   // RTC_CNTL_PD_CUR_DEEP_SLP
	slS3DbgAttenMonitorMsk uint32 = 0xF << 22 // RTC_CNTL_DBG_ATTEN_MONITOR [25:22]
	slS3BiasSleepMonitor   uint32 = 1 << 17   // RTC_CNTL_BIAS_SLEEP_MONITOR
	slS3PdCurMonitor       uint32 = 1 << 15   // RTC_CNTL_PD_CUR_MONITOR

	slS3RegulatorForcePu uint32 = 1 << 31 // RTC_CNTL_REGULATOR_FORCE_PU (RTC_CNTL_REG b31)

	// RTC_CNTL_PWC fields.
	slS3PwcPadForceHold uint32 = 1 << 21 // RTC_CNTL_PAD_FORCE_HOLD
	slS3PwcPdEn         uint32 = 1 << 20 // RTC_CNTL_PD_EN
	slS3PwcForcePu      uint32 = 1 << 19 // RTC_CNTL_FORCE_PU
	slS3PwcForcePd      uint32 = 1 << 18 // RTC_CNTL_FORCE_PD
	slS3PwcForceNoIso   uint32 = 1 << 5  // RTC_CNTL_FORCE_NOISO
	slS3PwcForceIso     uint32 = 1 << 4  // RTC_CNTL_FORCE_ISO
	slS3SlowmemForceLpu uint32 = 1 << 11 // RTC_CNTL_SLOWMEM_FORCE_LPU
	slS3FastmemForceLpu uint32 = 1 << 8  // RTC_CNTL_FASTMEM_FORCE_LPU

	// RTC_CNTL_REGULATOR_DRV_CTRL fields.
	slS3DgVddDrvBSlpSh      uint   = 12 // RTC_CNTL_DG_VDD_DRV_B_SLP [19:12]
	slS3DgVddDrvBSlpMsk     uint32 = 0xFF << 12
	slS3DgVddDrvBSlpDefault uint32 = 254

	// RTC_CNTL_DIG_PWC fields.
	slS3DgWrapPdEn     uint32 = 1 << 31 // RTC_CNTL_DG_WRAP_PD_EN
	slS3WifiPdEn       uint32 = 1 << 30 // RTC_CNTL_WIFI_PD_EN
	slS3CpuTopPdEn     uint32 = 1 << 29 // RTC_CNTL_CPU_TOP_PD_EN
	slS3DgPeriPdEn     uint32 = 1 << 28 // RTC_CNTL_DG_PERI_PD_EN
	slS3CpuTopForcePu  uint32 = 1 << 22 // RTC_CNTL_CPU_TOP_FORCE_PU
	slS3DgWrapForcePu  uint32 = 1 << 20 // RTC_CNTL_DG_WRAP_FORCE_PU
	slS3WifiForcePu    uint32 = 1 << 18 // RTC_CNTL_WIFI_FORCE_PU
	slS3DgPeriForcePu  uint32 = 1 << 14 // RTC_CNTL_DG_PERI_FORCE_PU
	slS3LslpMemForcePu uint32 = 1 << 4  // RTC_CNTL_LSLP_MEM_FORCE_PU

	// RTC_CNTL_DIG_ISO fields.
	slS3DgWrapForceNoIso uint32 = 1 << 31 // RTC_CNTL_DG_WRAP_FORCE_NOISO
	slS3WifiForceNoIso   uint32 = 1 << 29 // RTC_CNTL_WIFI_FORCE_NOISO
	slS3CpuTopForceNoIso uint32 = 1 << 27 // RTC_CNTL_CPU_TOP_FORCE_NOISO
	slS3CpuTopForceIso   uint32 = 1 << 26 // RTC_CNTL_CPU_TOP_FORCE_ISO
	slS3DgPeriForceNoIso uint32 = 1 << 25 // RTC_CNTL_DG_PERI_FORCE_NOISO
	slS3DgPeriForceIso   uint32 = 1 << 24 // RTC_CNTL_DG_PERI_FORCE_ISO

	// RTC_CNTL_ANA_CONF fields rtc_sleep_init clears for a deep sleep.
	slS3AnaTxrfI2cPu  uint32 = 1 << 27 // RTC_CNTL_TXRF_I2C_PU
	slS3AnaRfrxPbusPu uint32 = 1 << 28 // RTC_CNTL_RFRX_PBUS_PU
	slS3AnaCkgenI2cPu uint32 = 1 << 30 // RTC_CNTL_CKGEN_I2C_PU
	slS3AnaPllI2cPu   uint32 = 1 << 31 // RTC_CNTL_PLL_I2C_PU

	slS3ResetCauseMsk uint32 = 0x3F // RTC_CNTL_RESET_CAUSE_PROCPU [5:0]

	slS3WdtPauseInSlp uint32 = 1 << 9     // RTC_CNTL_WDT_PAUSE_IN_SLP
	slS3WdtWriteKey   uint32 = 0x50D83AA1 // RTC_CNTL_WDT_WKEY_VALUE

	// RTC_CNTL_TIMER1 state-machine waits: PLL_BUF_WAIT [31:24],
	// XTL_BUF_WAIT [23:14], CK8M_WAIT [13:6].
	slS3PllBufWaitSh  uint   = 24
	slS3PllBufWaitMsk uint32 = 0xFF << 24
	slS3XtlBufWaitSh  uint   = 14
	slS3XtlBufWaitMsk uint32 = 0x3FF << 14
	slS3Ck8mWaitSh    uint   = 6
	slS3Ck8mWaitMsk   uint32 = 0xFF << 6

	// RTC_CNTL_TIMER2: ULPCP_TOUCH_START_WAIT [23:15].
	slS3UlpcpTouchStartWaitSh  uint   = 15
	slS3UlpcpTouchStartWaitMsk uint32 = 0x1FF << 15

	slS3WakeupCauseMsk uint32 = 0x1FFFF // RTC_CNTL_WAKEUP_CAUSE [16:0]

	// RTC_CNTL_EXT_WAKEUP1 fields: SEL [21:0], STATUS_CLR b22.
	slS3ExtWakeup1SelMsk    uint32 = 0x3FFFFF
	slS3ExtWakeup1StatusClr uint32 = 1 << 22
)

// RTC_CNTL_TIMER1 wait defaults (soc/rtc.h:97-105), used as-is for a deep
// sleep (rtc_sleep_low_init(dslp = true)).
const (
	slS3PllBufWaitDefault uint32 = 20  // RTC_CNTL_PLL_BUF_WAIT_DEFAULT
	slS3XtlBufWaitDefault uint32 = 100 // RTC_CNTL_XTL_BUF_WAIT_DEFAULT
	slS3Ck8mWaitDefault   uint32 = 20  // RTC_CNTL_CK8M_WAIT_DEFAULT
)

// Deep-sleep analog configuration for the S3 default deep-sleep flag set
// (RTC_SLEEP_PD_DIG | PD_VDDSDIO | PD_INT_8M | PD_XTAL | PD_MODEM | PD_CPU
// | NO_ULTRA_LOW): RTC regulator on, dbg_atten 14, rtc_dbias 23 (1.10 V),
// bias_sleep and pd_cur on (soc/rtc.h:62-133).
const (
	slS3DbgAttenDeepDefault uint32 = 14 // RTC_CNTL_DBG_ATTEN_DEEPSLEEP_DEFAULT
	slS3RtcDbiasDeepSleep   uint8  = 23 // RTC_CNTL_DBIAS_1V10
	slS3DigDbiasDeepSleep   uint8  = 0
)

// Wakeup trigger bits the S3 RTC domain uses for its wakeup-enable and
// wakeup-cause words (soc/rtc.h:671-685).
const (
	slS3TrigGPIO  uint32 = 1 << 2  // RTC_GPIO_TRIG_EN
	slS3TrigTimer uint32 = 1 << 3  // RTC_TIMER_TRIG_EN
	slS3TrigWiFi  uint32 = 1 << 5  // RTC_WIFI_TRIG_EN
	slS3TrigUART0 uint32 = 1 << 6  // RTC_UART0_TRIG_EN
	slS3TrigUART1 uint32 = 1 << 7  // RTC_UART1_TRIG_EN
	slS3TrigTouch uint32 = 1 << 8  // RTC_TOUCH_TRIG_EN
	slS3TrigBT    uint32 = 1 << 10 // RTC_BT_TRIG_EN
)

// s3DeepCauseMask and s3LightCauseMask are the package Cause sets the S3
// backend can arm in each sleep mode. Deep sleep keeps the RTC domain only
// (timer and GPIO); light sleep also has the HP UARTs and the modem/radio
// triggers. Touch and the LP core are not armed by this backend.
const (
	s3DeepCauseMask  = uint32(CauseTimer | CauseGPIO)
	s3LightCauseMask = uint32(CauseTimer | CauseGPIO | CauseUART0 | CauseUART1 | CauseWiFi | CauseBLE)
)

// UART wakeup registers: each HP UART has a sleep_conf register at +0x38
// whose active_threshold field [9:0] fires at field+3 RX rising edges; the
// wakeup interrupt raw bit is UART_WAKEUP_INT at bit 19, cleared through
// INT_CLR +0x10. UART0/1 have a wakeup path; UART2 does not
// (SOC_PM_RTC_NOT_SUPPORT_UART2_WAKEUP).
const (
	slS3Uart0Base           uintptr = 0x60000000 // DR_REG_UART_BASE
	slS3Uart1Base           uintptr = 0x60010000 // DR_REG_UART1_BASE
	slS3UartIntClrOff       uintptr = 0x10       // UART_INT_CLR_REG
	slS3UartSleepConfOff    uintptr = 0x38       // UART_SLEEP_CONF_REG
	slS3UartActiveThreshMsk uint32  = 0x3FF      // UART_ACTIVE_THRESHOLD [9:0]
	slS3UartIntWakeup       uint32  = 1 << 19    // UART_WAKEUP_INT_CLR
	slS3UartNum                     = 2          // UART0 and UART1 wake up
)

// Light-sleep configuration values (rtc_sleep.c rtc_sleep_init with the
// default S3 light-sleep flag set: RTC_SLEEP_PD_XTAL | PD_INT_8M, with
// RTC_PERIPH kept on by the ESP_SLEEP_RTC_BUS_ISO_WORKAROUND default):
//
//	RTC_SLEEP_PD_XTAL and PD_INT_8M set -> rtc_regulator_fpu = 1,
//	    dbg_atten_slp = RTC_CNTL_DBG_ATTEN_LIGHTSLEEP_DEFAULT (5),
//	    dig_dbias_slp = RTC_CNTL_DBIAS_SLP (5), rtc_dbias_slp =
//	    RTC_CNTL_DBIAS_1V10 (23), bias_sleep_slp/pd_cur_slp = DEFAULT (1).
//	rtc_sleep_init(!deep_slp) sets DG_VDD_DRV_B_SLP (254), mem force-PU,
//	RTC regulator, and clears CK8M_FORCE_PU and the crystal force bits.
//	rtc_sleep_low_init(slowclk, false): PLL_BUF_WAIT = 1 slow cycle,
//	    XTL_BUF_WAIT = 250 us converted to slow clocks, CK8M_WAIT = 4.
const (
	slS3DbgAttenLightDefault uint32 = 5   // RTC_CNTL_DBG_ATTEN_LIGHTSLEEP_DEFAULT
	slS3DigDbiasLightSlp     uint8  = 5   // RTC_CNTL_DBIAS_SLP
	slS3DbiasLight1V10       uint8  = 23  // RTC_CNTL_DBIAS_1V10
	slS3PllBufWaitSlpCycles  uint32 = 1   // RTC_CNTL_PLL_BUF_WAIT_SLP_CYCLES
	slS3Ck8mWaitSlpCycles    uint32 = 4   // RTC_CNTL_CK8M_WAIT_SLP_CYCLES
	slS3XtlBufWaitSlpUs      uint64 = 250 // RTC_CNTL_XTL_BUF_WAIT_SLP_US

	slS3UlpcpTouchStartWaitInSleep uint32 = 0xFF // RTC_CNTL_ULPCP_TOUCH_START_WAIT_IN_SLEEP
)

// RTCIO pad and pin registers (rtc_io_reg.h, rtc_io_struct.h).
const (
	// RTC_GPIO_STATUS_W1TC +0x20 clears the per-pad wakeup status: bits
	// [31:10] correspond to pads 0..21.
	slS3RtcioStatusW1tcOff uintptr = 0x20
	slS3RtcioStatusShift   uint    = 10
	slS3RtcioStatusMsk     uint32  = 0x3FFFFF
	// RTC_GPIO_PIN0 +0x28, stride 4: wakeup_enable b10, int_type [9:7].
	slS3RtcioPin0Off    uintptr = 0x28
	slS3RtcioWakeupEn   uint32  = 1 << 10
	slS3RtcioIntTypeSh  uint    = 7
	slS3RtcioIntTypeMsk uint32  = 7
	slS3RtcioIntLow     uint32  = 4 // GPIO_INTR_LOW_LEVEL
	slS3RtcioIntHigh    uint32  = 5 // GPIO_INTR_HIGH_LEVEL

	// RTCIO pad registers: pads 0..14 are RTC_IO_TOUCH_PAD0 +0x84 stride 4;
	// pads 15..21 follow contiguously (X32P 0xC0, X32N 0xC4, PDAC1 0xC8,
	// PDAC2 0xCC, PAD19 0xD0, PAD20 0xD4, PAD21 0xD8).
	slS3RtcioPad0Off   uintptr = 0x84
	slS3RtcioPadStride uintptr = 4
	// Pad fields shared by all 22 pads (rtc_io_reg.h): MUX_SEL b19,
	// FUN_SEL [18:17], FUN_IE b13, RUE b27, RDE b28.
	slS3PadMuxSel    uint32 = 1 << 19
	slS3PadFunSelSh  uint   = 17
	slS3PadFunSelMsk uint32 = 3 << 17
	slS3PadFunIe     uint32 = 1 << 13
	slS3PadRue       uint32 = 1 << 27
	slS3PadRde       uint32 = 1 << 28
)

// GPIO wakeup on HP-peripheral power-down sleep (soc_caps.h:208-210): the
// RTC domain keeps GPIO 0..21 input-capable while the HP peripheral domain
// is down.
const (
	slS3GpioWakeableMask uint32 = 0x3FFFFF // SOC_GPIO_HP_PERIPH_PD_SLEEP_WAKEABLE_MASK
	slS3MaxWakeupPin     int    = 21       // highest bit in the mask
)

// Clock facts (clk_tree_defs.h:40).
const (
	slS3SlowHzNominal uint32 = 136_000 // SOC_CLK_RC_SLOW_FREQ_APPROX
)

// s3LightKeepXtal reports whether a light sleep must keep the main crystal
// powered (XTL_FORCE_PU + XTAL_GLOBAL_FORCE_NOGATING): the BLE controller's
// sleep clock is the main XTAL divided to 1 MHz, so gating the crystal in
// light sleep stops the controller's low-power timer. IDF keeps the XTAL
// powered for this case via CONFIG_BT_CTRL_MAIN_XTAL_PU_DURING_LIGHT_SLEEP.
func s3LightKeepXtal(bleArmed bool) bool { return bleArmed }

// s3WakeupCause maps the raw SLP_WAKEUP_CAUSE trigger bits onto the
// package's Cause values. The S3 reports the RTC_*_TRIG_EN bits the wakeup
// was armed with.
func s3WakeupCause(raw uint32) uint32 {
	raw &= slS3WakeupCauseMsk
	var c uint32
	if raw&slS3TrigTimer != 0 {
		c |= uint32(CauseTimer)
	}
	if raw&slS3TrigGPIO != 0 {
		c |= uint32(CauseGPIO)
	}
	if raw&slS3TrigUART0 != 0 {
		c |= uint32(CauseUART0)
	}
	if raw&slS3TrigUART1 != 0 {
		c |= uint32(CauseUART1)
	}
	if raw&slS3TrigWiFi != 0 {
		c |= uint32(CauseWiFi)
	}
	if raw&slS3TrigBT != 0 {
		c |= uint32(CauseBLE)
	}
	if raw&slS3TrigTouch != 0 {
		c |= uint32(CauseTouch)
	}
	return c
}

// s3WakeupOpt is the reverse direction: the wakeup-enable word the armed
// Cause mask programs (RTC_TIMER_TRIG_EN / RTC_GPIO_TRIG_EN).
func s3WakeupOpt(wakeMask uint32) uint32 {
	var opt uint32
	if wakeMask&uint32(CauseTimer) != 0 {
		opt |= slS3TrigTimer
	}
	if wakeMask&uint32(CauseGPIO) != 0 {
		opt |= slS3TrigGPIO
	}
	if wakeMask&uint32(CauseUART0) != 0 {
		opt |= slS3TrigUART0
	}
	if wakeMask&uint32(CauseUART1) != 0 {
		opt |= slS3TrigUART1
	}
	if wakeMask&uint32(CauseWiFi) != 0 {
		opt |= slS3TrigWiFi
	}
	if wakeMask&uint32(CauseBLE) != 0 {
		opt |= slS3TrigBT
	}
	return opt
}

// s3UartBase returns the controller base for UART0/UART1.
func s3UartBase(num int) uintptr {
	if num == 1 {
		return slS3Uart1Base
	}
	return slS3Uart0Base
}
