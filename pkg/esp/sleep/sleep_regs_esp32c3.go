//go:build esp32c3

// Register facts the baremetal sleep backend needs for the ESP32-C3.
// Every value is transcribed from the ESP-IDF v6.1.1 SOC headers with the
// path and line it comes from.
//
//	soc/esp32c3/register/soc/reg_base.h:23,26,27   GPIO 0x60004000, RTCCNTL 0x60008000, IO_MUX 0x60009000
//	soc/esp32c3/register/soc/rtc_cntl_reg.h        RTC_CNTL register offsets (cited per group)
//	soc/esp32c3/register/soc/rtc_cntl_struct.h     RTC_CNTL field bit positions (cited per constant)
//	soc/esp32c3/include/soc/soc.h:157-158          RTC slow memory 0x50000000..0x50002000 (8 KiB)
//	soc/esp32c3/include/soc/regi2c_defs.h:12-14 I2C_MST_ANA_CONF0 (0x6000E040) is BBPLL calibration control; ANA_CONFIG 0x6000E044
//	esp_hal_regi2c/esp32c3/rom.regi2c.ld:8-9 ROM _regi2c_impl_write/_write_mask (0x4000195c/0x40001960)
//	soc/esp32c3/include/soc/regi2c_dig_reg.h:15-44 I2C_DIG_REG block 0x6D, host 0
//	soc/esp32c3/include/soc/regi2c_lp_bias.h:18-27 I2C_ULP block 0x61, host 0
//	esp_hw_support/port/esp32c3/rtc_sleep.c        default-config derivation and write order
//	esp_hw_support/port/esp32c3/include/soc/rtc.h  trigger bits, sleep flags, timing defaults
//	esp_hal_rtc_timer/esp32c3/include/hal/rtc_timer_ll.h  alarm target and cycle count
//	esp_hal_gpio/esp32c3/include/hal/gpio_ll.h     GPIO wakeup on HP-periph power-down sleep
//	soc/esp32c3/register/soc/io_mux_reg.h:163-178  pad register offsets and fields
//	esp_hal_pmu/esp32c3/include/hal/rtc_cntl_ll.h  wakeup cause and GPIO wakeup status
//	soc/esp32c3/include/soc/reset_reasons.h:34     RESET_REASON_CORE_DEEP_SLEEP 0x05
//	soc/esp32c3/include/soc/clk_tree_defs.h:44     RC_SLOW ~136 kHz
//	soc/esp32c3/register/soc/reg_base.h:20,29      UART0 0x60000000, UART1 0x60010000
//	soc/esp32c3/register/soc/uart_reg.h:421,897   UART_INT_CLR +0x10 (wakeup b19), UART_SLEEP_CONF +0x38
//	esp_hal_uart/esp32c3/include/hal/uart_ll.h:784-796 uart_ll_set_wakeup_edge_thrd: active_threshold = threshold - 3
//	esp_hw_support/port/esp32c3/include/soc/rtc.h:657-664 RTC_*_TRIG_EN trigger bits
//	esp_hw_support/port/esp32c3/include/soc/rtc.h:100-119 light-sleep analog/state-machine defaults
package sleep

// Register block bases.
const (
	slC3RtcCntlBase uintptr = 0x60008000 // DR_REG_RTCCNTL_BASE
	slC3IoMuxBase   uintptr = 0x60009000 // DR_REG_IO_MUX_BASE
	slC3RtcMemBase  uintptr = 0x50000000 // SOC_RTC_DATA_LOW
	slC3RtcMemSize  uint32  = 0x2000     // SOC_RTC_DATA_HIGH - SOC_RTC_DATA_LOW
)

// Analog-side control registers (soc/esp32c3/include/soc/regi2c_defs.h):
// 0x6000E040 is I2C_MST_ANA_CONF0 (BBPLL calibration start/stop, not a
// memory-mapped transaction register), 0x6000E044 is ANA_CONFIG (bit 17
// gates the BBPLL analog-I2C link), 0x6000E048 is ANA_CONFIG2. Analog trims
// use the ROM _regi2c_impl_write_mask entry point, as IDF does.
const (
	slC3AnaMstCtrl uintptr = 0x6000E040
	slC3AnaConfig  uintptr = 0x6000E044
	slC3AnaConfig2 uintptr = 0x6000E048

	slC3Regi2cHostID uint8 = 0

	// I2C_DIG_REG (0x6D, host 0): the digital/RTC LDO dbias trim registers.
	slC3I2cDigReg          uint32 = 0x6D
	slC3DigRegRtcDregSleep uint8  = 5 // I2C_DIG_REG_EXT_RTC_DREG_SLEEP [4:0]
	slC3DigRegDigDregSleep uint8  = 7 // I2C_DIG_REG_EXT_DIG_DREG_SLEEP [4:0]

	// I2C_ULP (0x61, host 0): reg 0 bit 2 = IR_FORCE_XPD_CK.
	slC3I2cUlp          uint32 = 0x61
	slC3UlpIrForceXpdCk uint8  = 0
	slC3UlpIrForceBit   uint8  = 2
)

// RTC_CNTL register offsets (rtc_cntl_reg.h).
const (
	slC3Options0Off       uintptr = 0x000 // RTC_CNTL_OPTIONS0_REG
	slC3SlpTimer0Off      uintptr = 0x004 // RTC_CNTL_SLP_TIMER0_REG (SLP_VAL_LO)
	slC3SlpTimer1Off      uintptr = 0x008 // RTC_CNTL_SLP_TIMER1_REG (SLP_VAL_HI | alarm enable)
	slC3TimeUpdateOff     uintptr = 0x00c // RTC_CNTL_TIME_UPDATE_REG
	slC3Time0Off          uintptr = 0x010 // RTC_CNTL_TIME_LOW0_REG
	slC3Time1Off          uintptr = 0x014 // RTC_CNTL_TIME_HIGH0_REG
	slC3State0Off         uintptr = 0x018 // RTC_CNTL_STATE0_REG
	slC3Timer1Off         uintptr = 0x01c // RTC_CNTL_TIMER1_REG (PLL/XTAL/CK8M waits)
	slC3AnaConfOff        uintptr = 0x034 // RTC_CNTL_ANA_CONF_REG
	slC3ResetStateOff     uintptr = 0x038 // RTC_CNTL_RESET_STATE_REG
	slC3WakeupStateOff    uintptr = 0x03c // RTC_CNTL_WAKEUP_STATE_REG
	slC3IntRawOff         uintptr = 0x044 // RTC_CNTL_INT_RAW_REG
	slC3IntClrOff         uintptr = 0x04c // RTC_CNTL_INT_CLR_REG
	slC3ExtWakeupConfOff  uintptr = 0x064 // RTC_CNTL_EXT_WAKEUP_CONF_REG
	slC3SlpRejectConfOff  uintptr = 0x068 // RTC_CNTL_SLP_REJECT_CONF_REG
	slC3ClkConfOff        uintptr = 0x070 // RTC_CNTL_CLK_CONF_REG
	slC3SdioConfOff       uintptr = 0x078 // RTC_CNTL_SDIO_CONF_REG
	slC3BiasConfOff       uintptr = 0x07c // RTC_CNTL_BIAS_CONF_REG
	slC3RtcCntlRegOff     uintptr = 0x080 // RTC_CNTL_REG (regulator force)
	slC3DigPwcOff         uintptr = 0x088 // RTC_CNTL_DIG_PWC_REG
	slC3DigIsoOff         uintptr = 0x08c // RTC_CNTL_DIG_ISO_REG
	slC3WdtConfig0Off     uintptr = 0x090 // RTC_CNTL_WDTCONFIG0_REG
	slC3WdtWprotectOff    uintptr = 0x0a8 // RTC_CNTL_WDTWPROTECT_REG
	slC3PadHoldOff        uintptr = 0x0d0 // RTC_CNTL_PAD_HOLD_REG (pads 0..5)
	slC3SlpWakeupCauseOff uintptr = 0x0f8 // RTC_CNTL_SLP_WAKEUP_CAUSE_REG
	slC3GpioWakeupOff     uintptr = 0x110 // RTC_CNTL_GPIO_WAKEUP_REG
)

// RTC_CNTL field bits and shifts (rtc_cntl_reg.h: field defines).
const (
	slC3Options0XtlForcePu   uint32 = 1 << 13 // RTC_CNTL_XTL_FORCE_PU
	slC3Options0BbI2cForcePu uint32 = 1 << 7  // RTC_CNTL_BB_I2C_FORCE_PU

	slC3SlpTimerAlarmEn  uint32 = 1 << 16 // RTC_CNTL_MAIN_TIMER_ALARM_EN
	slC3SlpTimerValHiMsk uint32 = 0xFFFF  // RTC_CNTL_SLP_VAL_HI [15:0]

	slC3TimeUpdate uint32 = 1 << 31 // RTC_CNTL_TIME_UPDATE

	slC3State0SleepEn        uint32 = 1 << 31 // RTC_CNTL_SLEEP_EN
	slC3State0RejectCauseClr uint32 = 1 << 1  // RTC_CNTL_SLP_REJECT_CAUSE_CLR

	slC3IntSlpWakeup uint32 = 1 << 0  // RTC_CNTL_SLP_WAKEUP_INT
	slC3IntSlpReject uint32 = 1 << 1  // RTC_CNTL_SLP_REJECT_INT
	slC3IntMainTimer uint32 = 1 << 10 // RTC_CNTL_MAIN_TIMER_INT

	slC3ExtWakeupGpioFilter uint32 = 1 << 31 // RTC_CNTL_GPIO_WAKEUP_FILTER

	slC3WakeupEnaSh  uint   = 15 // RTC_CNTL_WAKEUP_ENA [31:15]
	slC3WakeupEnaMsk uint32 = 0x1FFFF << 15

	slC3DeepSlpRejectEn   uint32 = 1 << 31 // RTC_CNTL_DEEP_SLP_REJECT_EN
	slC3LightSlpRejectEn  uint32 = 1 << 30 // RTC_CNTL_LIGHT_SLP_REJECT_EN
	slC3SleepRejectEnaSh  uint   = 12      // RTC_CNTL_SLEEP_REJECT_ENA [29:12]
	slC3SleepRejectEnaMsk uint32 = 0x3FFFF << 12
	slC3RejectOptMsk      uint32 = 0x3FFFF // 18-bit SLEEP_REJECT_ENA field

	slC3ClkConfCk8mForcePu       uint32 = 1 << 26 // RTC_CNTL_CK8M_FORCE_PU
	slC3ClkConfCk8mForceNoGating uint32 = 1 << 16 // RTC_CNTL_CK8M_FORCE_NOGATING
	slC3ClkConfXtalNoGating      uint32 = 1 << 28 // RTC_CNTL_XTAL_GLOBAL_FORCE_NOGATING

	slC3SdioForce uint32 = 1 << 22 // RTC_CNTL_SDIO_FORCE
	slC3SdioPdEn  uint32 = 1 << 21 // RTC_CNTL_SDIO_PD_EN

	// RTC_CNTL_BIAS_CONF fields: the sleep-view atten/bias/current bits
	// and the monitor-side defaults rtc_sleep_init resets.
	slC3DbgAttenDeepSh     uint   = 18 // RTC_CNTL_DBG_ATTEN_DEEP_SLP [21:18]
	slC3DbgAttenDeepMsk    uint32 = 0xF << 18
	slC3BiasSleepDeep      uint32 = 1 << 16   // RTC_CNTL_BIAS_SLEEP_DEEP_SLP
	slC3PdCurDeep          uint32 = 1 << 14   // RTC_CNTL_PD_CUR_DEEP_SLP
	slC3DbgAttenMonitorMsk uint32 = 0xF << 22 // RTC_CNTL_DBG_ATTEN_MONITOR [25:22]
	slC3BiasSleepMonitor   uint32 = 1 << 17   // RTC_CNTL_BIAS_SLEEP_MONITOR
	slC3PdCurMonitor       uint32 = 1 << 15   // RTC_CNTL_PD_CUR_MONITOR

	slC3RegulatorForcePu uint32 = 1 << 31 // RTC_CNTL_REGULATOR_FORCE_PU (RTC_CNTL_REG b31)

	// RTC_CNTL_DIG_PWC fields.
	slC3LslpMemForcePu  uint32 = 1 << 4  // RTC_CNTL_LSLP_MEM_FORCE_PU
	slC3BtForcePu       uint32 = 1 << 12 // RTC_CNTL_BT_FORCE_PU
	slC3FastmemForceLpu uint32 = 1 << 16 // RTC_CNTL_FASTMEM_FORCE_LPU
	slC3WifiForcePu     uint32 = 1 << 18 // RTC_CNTL_WIFI_FORCE_PU
	slC3BtPdEn          uint32 = 1 << 27 // RTC_CNTL_BT_PD_EN
	slC3DgPeriPdEn      uint32 = 1 << 28 // RTC_CNTL_DG_PERI_PD_EN
	slC3CpuTopPdEn      uint32 = 1 << 29 // RTC_CNTL_CPU_TOP_PD_EN
	slC3WifiPdEn        uint32 = 1 << 30 // RTC_CNTL_WIFI_PD_EN
	slC3DgWrapPdEn      uint32 = 1 << 31 // RTC_CNTL_DG_WRAP_PD_EN

	// RTC_CNTL_DIG_ISO fields.
	slC3BtForceNoIso   uint32 = 1 << 23 // RTC_CNTL_BT_FORCE_NOISO
	slC3WifiForceNoIso uint32 = 1 << 29 // RTC_CNTL_WIFI_FORCE_NOISO

	// RTC_CNTL_ANA_CONF fields rtc_sleep_init clears for a deep sleep.
	slC3AnaTxrfI2cPu  uint32 = 1 << 27 // RTC_CNTL_TXRF_I2C_PU
	slC3AnaRfrxPbusPu uint32 = 1 << 28 // RTC_CNTL_RFRX_PBUS_PU
	slC3AnaCkgenI2cPu uint32 = 1 << 30 // RTC_CNTL_CKGEN_I2C_PU
	slC3AnaPllI2cPu   uint32 = 1 << 31 // RTC_CNTL_PLL_I2C_PU

	slC3ResetCauseMsk uint32 = 0x3F // RTC_CNTL_RESET_CAUSE_PROCPU [5:0]

	// RTC_CNTL_GPIO_WAKEUP fields: pin n wakes at bit 31-n, its level type
	// is the 3-bit field at 23-3n.
	slC3GpioStatusMsk  uint32 = 0x3F   // RTC_CNTL_GPIO_WAKEUP_STATUS [5:0]
	slC3GpioStatusClr  uint32 = 1 << 6 // RTC_CNTL_GPIO_WAKEUP_STATUS_CLR
	slC3GpioPinClkGate uint32 = 1 << 7 // RTC_CNTL_GPIO_PIN_CLK_GATE
	slC3GpioIntTypeSh  uint   = 23     // RTC_CNTL_GPIO_PIN0_INT_TYPE_S
	slC3GpioWakeupEnSh uint   = 31     // RTC_CNTL_GPIO_PIN0_WAKEUP_ENABLE_S
	slC3GpioIntTypeMsk uint32 = 7
	slC3GpioIntLow     uint32 = 4 // GPIO_INTR_LOW_LEVEL
	slC3GpioIntHigh    uint32 = 5 // GPIO_INTR_HIGH_LEVEL

	slC3WdtPauseInSlp uint32 = 1 << 9     // RTC_CNTL_WDT_PAUSE_IN_SLP
	slC3WdtWriteKey   uint32 = 0x50D83AA1 // RTC_CNTL_WDT_WKEY_VALUE (rwdt_ll.h:24)

	// RTC_CNTL_TIMER1 state-machine waits: PLL_BUF_WAIT [31:24],
	// XTL_BUF_WAIT [23:14], CK8M_WAIT [13:6].
	slC3PllBufWaitSh  uint   = 24
	slC3PllBufWaitMsk uint32 = 0xFF << 24
	slC3XtlBufWaitSh  uint   = 14
	slC3XtlBufWaitMsk uint32 = 0x3FF << 14
	slC3Ck8mWaitSh    uint   = 6
	slC3Ck8mWaitMsk   uint32 = 0xFF << 6

	slC3WakeupCauseMsk uint32 = 0x1FFFF // RTC_CNTL_WAKEUP_CAUSE [16:0]
)

// RTC_CNTL_TIMER1 wait defaults (soc/rtc.h:91-93), used as-is for a deep
// sleep (rtc_sleep_low_init(dslp = true)).
const (
	slC3PllBufWaitDefault uint32 = 20  // RTC_CNTL_PLL_BUF_WAIT_DEFAULT
	slC3XtlBufWaitDefault uint32 = 100 // RTC_CNTL_XTL_BUF_WAIT_DEFAULT
	slC3Ck8mWaitDefault   uint32 = 20  // RTC_CNTL_CK8M_WAIT_DEFAULT
)

// Deep-sleep analog configuration: the "Default mode" branch of
// rtc_sleep_get_default_config for the C3 default deep-sleep flags
// (RTC_SLEEP_PD_DIG | PD_VDDSDIO | PD_INT_8M | PD_XTAL | PD_WIFI | PD_BT
// | PD_CPU | NO_ULTRA_LOW): RTC regulator on, dbg_atten 15,
// rtc_dbias 25 (0.7 V), bias_sleep and pd_cur on (soc/rtc.h:113-128).
const (
	slC3DbgAttenDeepDefault uint32 = 15 // RTC_CNTL_DBG_ATTEN_DEEPSLEEP_DEFAULT
	slC3RtcDbiasDeepSleep   uint8  = 25 // RTC_CNTL_RTC_DBIAS_DEEPSLEEP_0V7
	slC3DigDbiasDeepSleep   uint8  = 0
)

// Wakeup trigger bits the C3 RTC domain uses for its wakeup-enable and
// wakeup-cause words (soc/rtc.h:657-664): the sleep backend translates
// them to and from the package's Cause values.
const (
	slC3TrigGPIO  uint32 = 1 << 2  // RTC_GPIO_TRIG_EN
	slC3TrigTimer uint32 = 1 << 3  // RTC_TIMER_TRIG_EN
	slC3TrigWiFi  uint32 = 1 << 5  // RTC_WIFI_TRIG_EN
	slC3TrigUART0 uint32 = 1 << 6  // RTC_UART0_TRIG_EN
	slC3TrigUART1 uint32 = 1 << 7  // RTC_UART1_TRIG_EN
	slC3TrigBT    uint32 = 1 << 10 // RTC_BT_TRIG_EN
)

// c3DeepCauseMask and c3LightCauseMask are the package Cause sets the C3
// backend can arm in each sleep mode. Deep sleep keeps the RTC domain
// only (timer and GPIO0..5); light sleep also has the HP UARTs and the
// modem/radio triggers.
const (
	c3DeepCauseMask  = uint32(CauseTimer | CauseGPIO)
	c3LightCauseMask = uint32(CauseTimer | CauseGPIO | CauseUART0 | CauseUART1 | CauseWiFi | CauseBLE)
)

// C3 UART wakeup registers (uart_reg.h / esp_hal_uart/esp32c3 uart_ll.h):
// each HP UART has a sleep_conf register at +0x38 whose active_threshold
// field [9:0] fires at field+3 RX rising edges; the wakeup interrupt raw
// bit is UART_WAKEUP_INT at bit 19, cleared through INT_CLR +0x10.
const (
	slC3UartBase            uintptr = 0x60000000 // DR_REG_UART_BASE
	slC3UartStride          uintptr = 0x10000    // REG_UART_BASE(i) stride
	slC3UartIntClrOff       uintptr = 0x10       // UART_INT_CLR_REG
	slC3UartSleepConfOff    uintptr = 0x38       // UART_SLEEP_CONF_REG
	slC3UartActiveThreshMsk uint32  = 0x3FF      // UART_ACTIVE_THRESHOLD [9:0]
	slC3UartIntWakeup       uint32  = 1 << 19    // UART_WAKEUP_INT_CLR
	slC3UartNum                     = 2          // SOC_UART_HP_NUM
)

// Light-sleep configuration values (rtc_sleep.c rtc_sleep_init /
// rtc_sleep_low_init with sleep_flags = 0: every domain and the XTAL stay
// on, the CPU is clock-gated by the state machine and resumes in place):
//
//	RTC_SLEEP_PD_XTAL clear -> rtc_regulator_fpu = 1, dbg_atten_slp =
//	    RTC_CNTL_DBG_ATTEN_LIGHTSLEEP_NODROP (0), dig/rtc_dbias_slp =
//	    RTC_CNTL_DBIAS_1V10 (23), bias_sleep_slp/pd_cur_slp = ON (0).
//	rtc_sleep_init(!deep_slp) sets DG_VDD_DRV_B_SLP_EN + DG_VDD_DRV_B_SLP
//	    (254), mem force-PU, RTC regulator, RC8M force-PU/no-gating,
//	    XTAL force-PU/no-gating and the light-sleep reject enables.
//	rtc_sleep_low_init(slowclk, false): PLL_BUF_WAIT = 1 slow cycle,
//	    XTL_BUF_WAIT = 250 us converted to slow clocks, CK8M_WAIT = 4.
const (
	slC3BiasConfDgVddDrvBSlpEn  uint32 = 1 << 8
	slC3BiasConfDgVddDrvBSlpMsk uint32 = 0xFF
	slC3DgVddDrvBSlpDefault     uint32 = 254
	slC3DbgAttenLightNoDrop     uint32 = 0   // RTC_CNTL_DBG_ATTEN_LIGHTSLEEP_NODROP
	slC3DbiasLight1V10          uint8  = 23  // RTC_CNTL_DBIAS_1V10
	slC3PllBufWaitSlpCycles     uint32 = 1   // RTC_CNTL_PLL_BUF_WAIT_SLP_CYCLES
	slC3Ck8mWaitSlpCycles       uint32 = 4   // RTC_CNTL_CK8M_WAIT_SLP_CYCLES
	slC3XtlBufWaitSlpUs         uint64 = 250 // RTC_CNTL_XTL_BUF_WAIT_SLP_US
)

// GPIO wakeup on HP-peripheral power-down sleep (soc_caps.h:172): the RTC
// domain keeps GPIO 0..5 input-capable while the HP peripheral domain is
// down (gpio_ll_wakeup_enable_on_hp_periph_powerdown_sleep asserts the pin
// is <= 5).
const (
	slC3GpioWakeableMask uint32 = 0x3F // SOC_GPIO_HP_PERIPH_PD_SLEEP_WAKEABLE_MASK
	slC3MaxWakeupPin     int    = 5    // highest bit in the mask
)

// IO_MUX pad registers: GPIO 0..5 sit at 0x04 + 4*n (io_mux_reg.h:163-178:
// XTAL_32K_P 0x04, XTAL_32K_N 0x08, GPIO2 0x0c, GPIO3 0x10, MTMS 0x14,
// MTDI 0x18).
const (
	slC3IomuxPin0Off   uintptr = 0x04
	slC3IomuxStride    uintptr = 4
	slC3IomuxSlpSel    uint32  = 1 << 1 // SLP_SEL
	slC3IomuxSlpIe     uint32  = 1 << 4 // SLP_IE
	slC3IomuxFunPd     uint32  = 1 << 7 // FUN_PD
	slC3IomuxFunPu     uint32  = 1 << 8 // FUN_PU
	slC3IomuxFunIe     uint32  = 1 << 9 // FUN_IE
	slC3IomuxMcuSelSh  uint    = 12     // MCU_SEL [14:12]
	slC3IomuxMcuSelMsk uint32  = 7 << 12
	slC3IomuxGpioFunc  uint32  = 1 << 12 // FUNC_GPIOx_GPIO = 1
)

// Clock facts (clk_tree_defs.h:44).
const (
	slC3SlowHzNominal uint32 = 136_000 // SOC_CLK_RC_SLOW_FREQ_APPROX
)

// C3 SYSTEM clock mux registers (soc/esp32c3/register/soc/system_reg.h:
// SYSTEM_CPU_PER_CONF_REG +0x08, SYSTEM_SYSCLK_CONF_REG +0x58). The IDF
// light-sleep path parks the CPU on the 40 MHz XTAL before entering sleep
// and restores the PLL configuration on wake; the C3 bootloader boots with
// the PLL selected, so leaving the source untouched wedges the state machine.
const (
	slC3SystemBase    uintptr = 0x600C0000
	slC3CpuPerConfOff uintptr = 0x08
	slC3SysClkConfOff uintptr = 0x58

	slC3CpuPeriodSelMsk uint32 = 0x3
	slC3SysClkSelSh     uint   = 10
	slC3SysClkSelMsk    uint32 = 0x3 << slC3SysClkSelSh
	slC3SysClkXtal      uint32 = 0
	slC3PreDivCntMsk    uint32 = 0x3FF
)

// c3ClockParkRegs computes the SYSTEM_SYSCLK_CONF value that selects XTAL
// (divider 1) while preserving the read-only/reserved bits. The CPU_PER_CONF
// PLL source selection is left untouched so restoring the saved pair puts the
// core back on the same PLL row.
func c3ClockParkRegs(sysClk uint32) uint32 {
	v := sysClk &^ slC3PreDivCntMsk
	v &^= slC3SysClkSelMsk
	v |= slC3SysClkXtal << slC3SysClkSelSh
	return v
}

// c3ClockRestoreRegs restores the divider and source fields saved before
// parking; CPU_PER_CONF is written separately with the saved PLL row.
func c3ClockRestoreRegs(saved, current uint32) uint32 {
	const fields = slC3PreDivCntMsk | slC3SysClkSelMsk
	return (current &^ fields) | (saved & fields)
}

// c3WakeupCause maps the raw SLP_WAKEUP_CAUSE trigger bits onto the
// package's Cause values. The C3 reports the RTC_*_TRIG_EN bits the
// wakeup was armed with, not the S31 PMU bit layout.
func c3WakeupCause(raw uint32) uint32 {
	raw &= slC3WakeupCauseMsk
	var c uint32
	if raw&slC3TrigTimer != 0 {
		c |= uint32(CauseTimer)
	}
	if raw&slC3TrigGPIO != 0 {
		c |= uint32(CauseGPIO)
	}
	if raw&slC3TrigUART0 != 0 {
		c |= uint32(CauseUART0)
	}
	if raw&slC3TrigUART1 != 0 {
		c |= uint32(CauseUART1)
	}
	if raw&slC3TrigWiFi != 0 {
		c |= uint32(CauseWiFi)
	}
	if raw&slC3TrigBT != 0 {
		c |= uint32(CauseBLE)
	}
	return c
}

// c3WakeupOpt is the reverse direction: the wakeup-enable word the armed
// Cause mask programs (RTC_TIMER_TRIG_EN / RTC_GPIO_TRIG_EN).
func c3WakeupOpt(wakeMask uint32) uint32 {
	var opt uint32
	if wakeMask&uint32(CauseTimer) != 0 {
		opt |= slC3TrigTimer
	}
	if wakeMask&uint32(CauseGPIO) != 0 {
		opt |= slC3TrigGPIO
	}
	if wakeMask&uint32(CauseUART0) != 0 {
		opt |= slC3TrigUART0
	}
	if wakeMask&uint32(CauseUART1) != 0 {
		opt |= slC3TrigUART1
	}
	if wakeMask&uint32(CauseWiFi) != 0 {
		opt |= slC3TrigWiFi
	}
	if wakeMask&uint32(CauseBLE) != 0 {
		opt |= slC3TrigBT
	}
	return opt
}
