//go:build esp32s31

// Register facts the baremetal sleep backend needs for the ESP32-S31.
// Every value is transcribed from the ESP-IDF v6.1.1 SOC headers with the
// path and line it comes from.
//
//	soc/esp32s31/register/soc/reg_base.h:83,87,97  LP_SYS 0x20700000, LP_AONCLKRST 0x20701000, PMU 0x20704000, RTC_TIMER 0x20800000
//	soc/esp32s31/register/soc/reg_base.h:92-94     LP_PERICLKRST 0x20710000, LP_IO_MUX 0x20712000, LP_GPIO 0x20713000
//	soc/esp32s31/register/soc/pmu_reg.h            PMU register offsets (cited per group)
//	soc/esp32s31/register/soc/pmu_struct.h         PMU field bit positions (cited per constant)
//	soc/esp32s31/register/soc/rtc_timer_reg.h      RTC_TIMER registers and fields
//	soc/esp32s31/register/soc/lp_system_reg.h      LP_SYS padctrl and LP_STORE8
//	soc/esp32s31/register/soc/lp_clkrst_reg.h      LP_AONCLKRST root clock + reset cause
//	soc/esp32s31/register/soc/lp_peri_clkrst_reg.h LP_PERICLKRST iomux clock gate
//	soc/esp32s31/register/soc/lp_iomux_reg.h       LP IO MUX pad config
//	soc/esp32s31/register/soc/lp_gpio_reg.h        LP GPIO clock gate + output select
//	esp_hw_support/port/esp32s31/private_include/pmu_bit_defs.h  PMU wakeup-enable bit positions
//	esp_hw_support/port/esp32s31/private_include/pmu_param.h     sleep power/analog/param defaults
//	esp_hw_support/sleep_modes.c                                 sleep entry order and flag derivation
//	esp_hal_pmu/esp32s31/pmu_ll.h (+ include/hal/pmu_ll.h)       PMU field setters
//	hal/esp32s31/include/hal/rtc_timer_ll.h                      alarm target/clear sequence
//	soc/esp32s31/include/soc/clk_tree_defs.h:51-52,123-129       RC_FAST 17.5 MHz, RC_SLOW 136 kHz, RTC_FAST default XTAL, RTC_SLOW default RC_SLOW
//	soc/esp32s31/register/soc/reg_base.h:31-34,81               UART0..3 0x2038A000..0x2038D000, HP_ALIVE_SYS 0x20589000
//	soc/esp32s31/register/soc/uart_reg.h:1014-1103, UART sleep_conf2 fields
//	esp_hal_uart/esp32s31/include/hal/uart_ll.h:1207-1328       UART wakeup threshold/mode and pad sleep clock
package sleep

// Register block bases.
const (
	slPmuBase      uintptr = 0x20704000 // DR_REG_PMU_BASE
	slLpSysBase    uintptr = 0x20700000 // DR_REG_LP_SYS_BASE
	slLpAonClkBase uintptr = 0x20701000 // DR_REG_LP_AONCLKRST_BASE
	slLpPeriClk    uintptr = 0x20710000 // DR_REG_LP_PERICLKRST_BASE
	slLpIOmuxBase  uintptr = 0x20712000 // DR_REG_LP_IO_MUX_BASE
	slLpGpioBase   uintptr = 0x20713000 // DR_REG_LP_GPIO_BASE
	slRtcTimerBase uintptr = 0x20800000 // DR_REG_RTC_TIMER_BASE
)

// PMU HP_ACTIVE state bank (pmu_reg.h offsets 0x00..0x3c). The boot path
// does not run IDF's pmu_init, so the backend writes the active-state bank
// itself: a light-sleep wake restores HP_ACTIVE from these registers (power
// domains, PLL rails, clock gates, modem ICG code and the XTAL clock
// source), and the CPU clock tree is parked on the XTAL across the sleep.
const (
	slHpActiveDigPowerOff uintptr = 0x00
	slHpActiveIcgFuncOff  uintptr = 0x04
	slHpActiveIcgApbOff   uintptr = 0x08
	slHpActiveIcgFunc1Off uintptr = 0x0c
	slHpActiveIcgApb1Off  uintptr = 0x10
	slHpActiveIcgModemOff uintptr = 0x14
	slHpActiveSysCntlOff  uintptr = 0x18
	slHpActiveClkPowerOff uintptr = 0x1c
	slHpActiveBiasOff     uintptr = 0x20
	slHpActiveSysclkOff   uintptr = 0x30
	slHpActiveXtalOff     uintptr = 0x3c

	slIcgModemCodeMsk    uint32 = 3 << 30 // pmu_hp_icg_modem_reg_t.code [31:30]
	slIcgModemCodeActive uint32 = 2 << 30 // PMU_HP_ICG_MODEM_CODE_ACTIVE
	slHpSysCntlCChannel  uint32 = 1 << 23 // pmu_hp_sys_cntl_reg_t.c_channel
	slHpBiasXpd          uint32 = 1 << 25 // pmu_hp_bias_reg_t.xpd_bias
	slHpSysclkIcgEn      uint32 = 1 << 27 // pmu_hp_sysclk_reg_t.icg_sysclk_en

	// HP_ACTIVE_POWER_CONFIG_DEFAULT: every HP power domain on and the PLL
	// power rails (bb/cpll/bbpll i2c and core) on. The PMU wake leaves the
	// digital clock on the XTAL and the park/restore path re-selects the
	// saved source afterwards.
	slHpActiveClkPower uint32 = (1 << 22) | (1 << 23) | (1 << 24) | (1 << 27) | (1 << 28)
	slHpActiveXtalXpd  uint32 = 1 << 31
	slHpActiveIcgAllOn uint32 = 0xffffffff
)

// HP_SYS_CLKRST clock tree registers (soc/esp32s31/register/soc/
// hp_sys_clkrst_struct.h): the CPU clock source and dividers parked on the
// XTAL for a light sleep and restored on wake.
const (
	slHpSysClkrstBase      uintptr = 0x20587000
	slHpSysClkrstCPUDivOff uintptr = 0x04
	slHpSysClkrstMemDivOff uintptr = 0x08
	slHpSysClkrstSysDivOff uintptr = 0x0c
	slHpSysClkrstAPBDivOff uintptr = 0x10
	slHpSysClkrstUpdateOff uintptr = 0x14
	slClkUpdatePollLimit           = 100000
	slSocClkSelMask        uint32  = 0x3 // soc_clk_sel [1:0]
)

// PMU HP_SLEEP state config bank, pmu_reg.h offsets 0x80..0xbc. These are
// the registers the PMU state machine latches when HP_ACTIVE -> HP_SLEEP
// is requested.
const (
	slPmuHpSleepDigPowerOff   uintptr = 0x80
	slPmuHpSleepIcgFuncOff    uintptr = 0x84
	slPmuHpSleepIcgApbOff     uintptr = 0x88
	slPmuHpSleepIcgFunc1Off   uintptr = 0x8c
	slPmuHpSleepIcgApb1Off    uintptr = 0x90
	slPmuHpSleepIcgModemOff   uintptr = 0x94
	slPmuHpSleepSysCntlOff    uintptr = 0x98
	slPmuHpSleepClkPowerOff   uintptr = 0x9c // HP_SLEEP_HP_CK_POWER
	slPmuHpSleepBiasOff       uintptr = 0xa0
	slPmuHpSleepReg0Off       uintptr = 0xb4 // HP_SLEEP_HP_REGULATOR0
	slPmuHpSleepReg1Off       uintptr = 0xb8 // HP_SLEEP_HP_REGULATOR1
	slPmuHpSleepXtalOff       uintptr = 0xbc
	slPmuHpSleepSysclkOff     uintptr = 0xb0 // HP_SLEEP_SYSCLK
	slPmuHpSleepLpDigPowerOff uintptr = 0xcc // HP_SLEEP_LP_DIG_POWER (LP ACTIVE)
	slPmuHpSleepLpClkPowerOff uintptr = 0xd0 // HP_SLEEP_LP_CK_POWER (LP ACTIVE)
)

// PMU LP_SLEEP state config bank, pmu_reg.h offsets 0xd8..0xec.
const (
	slPmuLpSleepReg0Off     uintptr = 0xd8 // LP_SLEEP_LP_REGULATOR0
	slPmuLpSleepReg1Off     uintptr = 0xdc
	slPmuLpSleepXtalOff     uintptr = 0xe0
	slPmuLpSleepDigPowerOff uintptr = 0xe4
	slPmuLpSleepClkPowerOff uintptr = 0xe8
	slPmuLpSleepBiasOff     uintptr = 0xec
)

// PMU power-domain control registers, pmu_reg.h offsets. Each carries six
// force bits in [5:0] - force_reset(0), force_iso(1), force_pu(2),
// force_no_reset(3), force_no_iso(4), force_pd(5) - whose reset default is
// force_pu|force_no_reset|force_no_iso (0x1C): the domain is held on and
// bypasses the state machine until software clears them. IDF's pmu_init
// clears all six in pmu_power_domain_force_default; the baremetal boot
// skips pmu_init, so the sleep backend has to release them or the PMU
// cannot power down / reset the domains on a deep-sleep wake.
const (
	slPmuPdTopCntlOff      uintptr = 0x120
	slPmuPdHpAliveCntlOff  uintptr = 0x124
	slPmuPdModemPwrCntlOff uintptr = 0x128
	slPmuPdHpCPUCntlOff    uintptr = 0x12c
	slPmuPdHpCnntCntlOff   uintptr = 0x130
	slPmuPdModemTopCntlOff uintptr = 0x134
	slPmuPdLpPeriCntlOff   uintptr = 0x138
	slPmuPdForceMask       uint32  = 0x3F // six force bits [5:0]
)

// PMU wakeup timing and sleep-entry control registers.
const (
	slPmuPowerWaitTimer0Off uintptr = 0x114 // powerdown [13:5], powerup [22:14], wait [31:23]
	slPmuPowerWaitTimer1Off uintptr = 0x118 // powerdown [15:9], powerup [22:16], wait [31:23]
	slPmuPowerWaitTimer2Off uintptr = 0x11c // lp_iso [7:0], lp_rst [15:8], hp_iso [23:16], hp_rst [31:24]
	slPmuPowerMemCntlOff    uintptr = 0x13c // force_hp_mem_* fields
	slPmuPowerMemMaskOff    uintptr = 0x140 // mem{0,1,2}_mask [31:17] (keep-on), mem*_pd_mask [14:0]
	slPmuPowerClkWaitOff    uintptr = 0x14c // wait_xtal_stable [15:0], wait_pll_stable [31:16]
	slPmuSlpWakeupCntl0Off  uintptr = 0x150 // slp_reject_en b30, sleep_req b31
	slPmuSlpWakeupCntl1Off  uintptr = 0x154 // sleep_reject_ena [31:0]
	slPmuSlpWakeupCntl2Off  uintptr = 0x158 // wakeup_ena [31:0]
	slPmuSlpWakeupCntl3Off  uintptr = 0x15c // lp_min_slp_val [7:0], hp_min_slp_val [15:8], sleep_prt_sel [17:16]
	slPmuSlpWakeupCntl4Off  uintptr = 0x160 // slp_reject_cause_clr b31
	slPmuSlpWakeupCntl5Off  uintptr = 0x164 // modem_wait_target [19:0], lp_ana_wait_target [31:24]
	slPmuSlpWakeupCntl7Off  uintptr = 0x16c // ana_wait_target [31:16]
	slPmuSlpWakeupStatusOff uintptr = 0x170 // wakeup_cause [31:0]
	slPmuIntRawOff          uintptr = 0x18c // int_raw: sw b29, reject b30, wakeup b31
	slPmuIntClrOff          uintptr = 0x198 // int_clr: same positions
	slPmuExtWakeupLvOff     uintptr = 0x1f0 // EXT_WAKEUP_LV [20:0] (per-pin level)
	slPmuExtWakeupSelOff    uintptr = 0x1f4 // EXT_WAKEUP_SEL [20:0] (pin mask)
	slPmuExtWakeupStOff     uintptr = 0x1f8 // EXT_WAKEUP_STATUS [20:0]
	slPmuExtWakeupCntlOff   uintptr = 0x1fc // status_clr b30
)

// PMU sleep-entry field bits (pmu_struct.h/pmu_reg.h).
const (
	slSlpRejectEn    uint32 = 1 << 30 // pmu_slp_wakeup_cntl0_reg_t.slp_reject_en
	slSleepReq       uint32 = 1 << 31 // pmu_slp_wakeup_cntl0_reg_t.sleep_req (WT)
	slRejectCauseClr uint32 = 1 << 31 // pmu_slp_wakeup_cntl4_reg_t.slp_reject_cause_clr (WT)

	slIntSw     uint32 = 1 << 29 // PMU_SW_INT_CLR
	slIntReject uint32 = 1 << 30 // PMU_SOC_SLEEP_REJECT_INT_CLR
	slIntWakeup uint32 = 1 << 31 // PMU_SOC_WAKEUP_INT_CLR

	slExtWakeupStatusClr uint32 = 1 << 30 // PMU_EXT_WAKEUP_STATUS_CLR

	slSleepProtectHpLp uint32 = 2 << 16 // PMU_SLEEP_PROTECT_HP_LP_SLEEP (esp_pmu.h)
)

// HP_SLEEP_HP_SYS_CNTL bits (pmu_hp_sys_cntl_reg_t).
const (
	slSysCntlCChannel    uint32 = 1 << 23
	slSysCntlUartWakeup  uint32 = 1 << 24
	slSysCntlLpHoldAll   uint32 = 1 << 25
	slSysCntlHpHoldAll   uint32 = 1 << 26
	slSysCntlPadSlpSel   uint32 = 1 << 27
	slSysCntlPauseWdt    uint32 = 1 << 28
	slSysCntlDigCPUStall uint32 = 1 << 29
)

// The HP_SLEEP/LP_SLEEP state config values, derived from IDF's
// pmu_param.h / pmu_param.c defaults for the two modes this package
// implements:
//
//   - Deep sleep (esp-hal PowerSleepConfig/AnalogSleepConfig/PowerDownFlags
//     duplicated by IDF PMU_SLEEP_*_DSLP_CONFIG_DEFAULT): TOP, VDDSDIO,
//     MODEM, CNNT, CPU, MEM, HP_AON, XTAL, LP_PERIPH, RC_FAST, RC32K are
//     powered down; the LP slow clock source (RC_SLOW by default) stays on.
//   - Light sleep (this backend keeps every domain powered and the XTAL
//     running, i.e. IDF's light sleep with XTAL/VDDSDIO/TOP/RTC_PERIPH on):
//     only the CPU clock is gated; RAM, LP domain and XTAL stay on.
const (
	// HP_SLEEP_DIG_POWER: vdd_spi(20), hp_alive(21), modem_top(27),
	// hp_cnnt(28), hp_cpu(29), modem_pwr(30), top(31) powered down.
	slHpSleepDigPowerDeep  uint32 = (1 << 20) | (1 << 21) | (1 << 27) | (1 << 28) | (1 << 29) | (1 << 30) | (1 << 31)
	slHpSleepDigPowerLight uint32 = 0

	// HP_SLEEP_HP_CK_POWER: i2c_iso_en b20, i2c_retention b21 (both modes;
	// pmu_hp_system_power_param_default's HP_SLEEP entry).
	slHpSleepClkPower uint32 = (1 << 20) | (1 << 21)

	// PLL rails the bare-metal boot keeps up in the active state: CPLL for
	// the CPU, BBPLL and MPLL for the MSPI flash/PSRAM clock. Light sleep
	// keeps them powered so the PLLs stay locked across the sleep (a
	// powered-down MPLL would need its analog calibration redone on wake,
	// the way IDF's pmu_sleep_finish does). Deep sleep powers the crystal
	// down and turns them off.
	slHpSleepClkPowerPLL uint32 = slHpSleepClkPower | (1 << 22) | (1 << 23) | (1 << 24) | (1 << 26) | (1 << 27) | (1 << 28) | (1 << 30)

	// HP_SLEEP_SYSCLK: sysclk_slp_sel b28, icg_slp_sel b29, icg_sysclk_en
	// b27 = 0, dig_sysclk_sel = XTAL (0) - the HP_SLEEP clock default.
	slHpSleepSysClk uint32 = (1 << 28) | (1 << 29)

	// HP_SLEEP_HP_SYS_CNTL: deep = uart wakeup + pad hold all + pause WDT +
	// CPU stall (pmu_param.c PMU_HP_SLEEP_DIGITAL_CONFIG_DEFAULT); light =
	// keep c_channel, uart wakeup, digital pad sleep select, pause WDT, stall.
	slHpSleepSysCntlDeep  uint32 = slSysCntlUartWakeup | slSysCntlLpHoldAll | slSysCntlHpHoldAll | slSysCntlPauseWdt | slSysCntlDigCPUStall
	slHpSleepSysCntlLight uint32 = slSysCntlCChannel | slSysCntlUartWakeup | slSysCntlPadSlpSel | slSysCntlPauseWdt | slSysCntlDigCPUStall

	// HP_SLEEP_BIAS: pd_cur b30, bias_sleep b31. Deep sleeps them; light
	// keeps XTAL on and therefore keeps the current/bias circuits on
	// (PMU_PD_CUR_SLEEP_ON = 0).
	slHpSleepBiasDeep  uint32 = (1 << 30) | (1 << 31)
	slHpSleepBiasLight uint32 = 0

	// HP_SLEEP_HP_REGULATOR0: slp_connect_en b15, slp_mem_xpd b16,
	// slp_logic_xpd b17, xpd b18, slp_mem_dbias [22:19], slp_logic_dbias
	// [26:23], dbias [31:27]. Deep: all off (xpd=0). Light: xpd=1,
	// dbias=HP_CALI_DBIAS_DEFAULT(26).
	slHpSleepReg0Deep  uint32 = 0
	slHpSleepReg0Light uint32 = (1 << 18) | (26 << 27)

	// HP_SLEEP_XTAL: xpd_xtal b31. Deep powers the crystal down.
	slHpSleepXtalDeep  uint32 = 0
	slHpSleepXtalLight uint32 = 1 << 31

	// LP_SLEEP_BIAS: xpd_bias b25, dbg_atten [29:26], pd_cur b30,
	// bias_sleep b31. Deep: pd_cur/bias_sleep on, dbg_atten 12
	// (PMU_DBG_ATTEN_DEEPSLEEP_DEFAULT). Light: all off (XTAL on).
	slLpSleepBiasDeep  uint32 = (1 << 30) | (1 << 31) | (12 << 26)
	slLpSleepBiasLight uint32 = 0

	// LP_SLEEP_LP_REGULATOR0: slp_xpd b21, xpd b22, slp_dbias [26:23],
	// dbias [31:27]. Deep: xpd=1, dbias=23 (PMU_LP_DBIAS_DEEPSLEEP_0V7).
	// Light: xpd=1, dbias=12 (PMU_LP_DBIAS_LIGHTSLEEP_0V7).
	slLpSleepReg0Deep  uint32 = (1 << 22) | (23 << 27)
	slLpSleepReg0Light uint32 = (1 << 22) | (12 << 27)

	// LP_SLEEP_LP_DIG_POWER: peri_pd_en b31. Deep powers LP_PERIPH down;
	// light keeps it.
	slLpSleepDigPowerDeep  uint32 = 1 << 31
	slLpSleepDigPowerLight uint32 = 0

	// LP_SLEEP_XTAL: xpd_xtal b31.
	slLpSleepXtalDeep  uint32 = 0
	slLpSleepXtalLight uint32 = 1 << 31

	// LP clock power bits (LP_SLEEP_LP_CK_POWER / HP_SLEEP_LP_CK_POWER):
	// xpd_xtal32k b28, xpd_rc32k b29, xpd_fosc b30, pd_osc b31.
	slLpClkXtal32k uint32 = 1 << 28
	slLpClkRC32k   uint32 = 1 << 29
	slLpClkFosc    uint32 = 1 << 30
	slLpClkAllOn   uint32 = slLpClkXtal32k | slLpClkRC32k | slLpClkFosc
)

// PMU memory power mask: mem{0,1,2}_mask fields [31:17] (keep-on masks),
// force_hp_mem_pu b31 (pmu_power_memory_mask_reg_t + pmu_ll_hp_set_memory_power_on_mask).
const (
	slMemMaskKeepOn uint32 = 0xFFFFE000 // mem0/1/2_mask = 0x1F (bits 17..31); force_hp_mem_pu is in PMU_POWER_PD_MEM_CNTL
)

// Wakeup-timing parameter defaults (pmu_param.h PMU_HP_/LP_* macros, and
// the pmu_sleep_machine_constant_t us values the IDF converts with the
// RTC slow/fast calibration).
const (
	slMinSlpTimeUs      = 450   // PMU_HP/LP_*_MIN_SLP_TIME_US
	slAnalogWaitTimeUs  = 154   // PMU_HP/LP_ANALOG_WAIT_TIME_US
	slPowerSupplyUs     = 2     // PMU_HP/LP_POWER_SUPPLY_WAIT_TIME_US
	slPowerUpUs         = 2     // PMU_HP/LP_POWER_UP_WAIT_TIME_US
	slIsolateResetUs    = 1     // PMU_HP/LP_ISOLATE/RESET_WAIT_TIME_US
	slXtalStableUs      = 250   // PMU_LP/HP_XTAL_WAIT_STABLE_TIME_US
	slPllStableUs       = 50    // PMU_HP_PLL_WAIT_STABLE_TIME_US
	slLpAnalogDslpUs    = 500   // PMU_LP_ANALOG_WAIT_TARGET_TIME_DSLP_US
	slModemWakeupCycles = 20700 // PMU_HP_MODEM_WAKEUP_WAIT_CYCLES
	slMinSlpCycleFloor  = 10    // PMU_HP/LP_SLEEP_MIN_SLOW_CLK_CYCLES
)

// Touch sleep channel (touch_aon_reg.h / touch_aon_struct.h /
// touch_sensor_ll.h): the touch block is in the LP domain and its sweep
// channel wakes the PMU through wakeup bit 11.
//
//	touch_aon_reg.h:336,362  TOUCH_AON_SLP0 +0x20, TOUCH_AON_SLP1 +0x24
//	touch_aon_struct.h:254-291  slp_th0 [15:0], slp_channel_clr [16],
//	    slp_pad [20:17]; slp_th2 [15:0], slp_th1 [31:16]
//	pmu_reg.h:4188-4212  TOUCH_PWR_CTRL +0x204: wait_cycles [29:21]
//	lp_peri_clkrst_reg.h:245-248  TOUCH_CTRL +0x2c: clk_en b30
//	esp_hal_touch_sens/esp32s31/include/hal/touch_sensor_ll.h:905-960
const (
	slTouchAonBase  uintptr = 0x20705000 // DR_REG_TOUCH_AON_BASE
	slTouchSensBase uintptr = 0x20816000 // DR_REG_TOUCH_SENS_BASE

	slTouchSlp0Off   uintptr = 0x20 // TOUCH_AON_SLP0
	slTouchSlp1Off   uintptr = 0x24 // TOUCH_AON_SLP1
	slTouchSlpThMsk  uint32  = 0xFFFF
	slTouchSlpClr    uint32  = 1 << 16
	slTouchSlpPadSh  uint    = 17
	slTouchSlpPadMsk uint32  = 0xF << 17

	slPmuTouchPwrCtrlOff uintptr = 0x204 // PMU_TOUCH_PWR_CTRL
	slTouchWaitSh        uint    = 21    // wait_cycles [29:21]
	slTouchWaitMsk       uint32  = 0x1FF << 21
	slTouchWaitMax       uint32  = 0x1FF

	slLpPeriTouchCtrlOff uintptr = 0x2C // LP_PERICLKRST.TOUCH_CTRL
	slTouchClkEn         uint32  = 1 << 30

	slTouchIntClrOff uintptr = 0x0C // TOUCH_SENS INT_CLR
	slTouchIntAllMsk uint32  = 0x7F
)

// LP RAM (SOC_RTC_DATA_LOW/HIGH, soc.h:158-159): the retention memory the
// LP domain keeps powered through deep sleep; LP core programs also run
// out of it.
const (
	slLpRamBase uintptr = 0x2E000000
	slLpRamSize uint32  = 0x8000
)

// LP_SYS (LP_SYSTEM_REG_*) registers.
const (
	slLpSysStore8Off   uintptr = 0x4c  // LP_SYSTEM_REG_LP_STORE8_REG; RTC_SLEEP_MODE_REG (rom/rtc.h)
	slLpSysStore9Off   uintptr = 0x50  // LP_SYSTEM_REG_LP_STORE9_REG: LP core saved wakeup cause
	slLpSysPadctrlOff  uintptr = 0x1c4 // LP_SYSTEM_REG_PADCTRL_REG
	slLpSysPadMuxSel   uint32  = 0xFF  // pad_mux_sel [7:0]: 1 = pad controlled by LP iomux
	slLpSysPadHoldBase uint    = 8     // pad_hold [15:8] bit p
)

// LP_AONCLKRST (LP_AONCLKRST_*) registers.
const (
	slLpAonRootClkOff    uintptr = 0x0  // LP_AONCLKRST_ROOT_CLK_CONF_REG
	slLpAonResetCauseOff uintptr = 0x30 // LP_AONCLKRST_HPCORE0_RESET_CAUSE_REG
	slLpAonSlowClkSelSh  uint    = 23   // slow_clk_sel [25:23]: 0 = RC_SLOW, 1 = XTAL32K
	slLpAonSlowClkSelMsk uint32  = 7 << 23
	slLpAonFastClkSelSh  uint    = 26 // fast_clk_sel [27:26]: 0 = RC_FAST, 1 = XTAL
	slLpAonFastClkSelMsk uint32  = 3 << 26
	slLpAonResetCauseSh  uint    = 1 // hpcore0_reset_cause [6:1]
	slLpAonResetCauseMsk uint32  = 0x3F << 1
)

// LP_PERICLKRST IOMUX_CTRL (+0x34): lp_iomux_clk_en b30, rst_en b31.
const (
	slLpPeriIomuxCtrlOff uintptr = 0x34
	slLpPeriIomuxClkEn   uint32  = 1 << 30
)

// LP IO MUX pad registers (LP_IO_MUX_GPIO0 at base, stride 4). Field
// positions from lp_iomux_struct.h lp_io_mux_gpion_reg_t.
const (
	slLpIOmuxStride    uintptr = 4
	slLpIomuxMcuOe     uint32  = 1 << 0
	slLpIomuxSlpSel    uint32  = 1 << 1
	slLpIomuxMcuWpd    uint32  = 1 << 2
	slLpIomuxMcuWpu    uint32  = 1 << 3
	slLpIomuxMcuIe     uint32  = 1 << 4
	slLpIomuxFunWpd    uint32  = 1 << 7
	slLpIomuxFunWpu    uint32  = 1 << 8
	slLpIomuxFunIe     uint32  = 1 << 9
	slLpIomuxMcuSelSh  uint    = 12
	slLpIomuxMcuSelMsk uint32  = 7 << 12
	slLpIomuxMcuSelLP  uint32  = 1 << 12 // RTCIO_LL_PIN_FUNC = 1 (LP GPIO)
)

// LP GPIO (lp_gpio_reg.h).
const (
	slLpGpioClkGateOff    uintptr = 0x3f8 // LP_GPIO_CLOCK_GATE_REG: clk_en b0
	slLpGpioClkEn         uint32  = 1 << 0
	slLpGpioFuncOutSel    uintptr = 0x2b0 // LP_GPIO_FUNC0_OUT_SEL_CFG_REG, stride 4
	slLpGpioFuncOutStride uintptr = 4
	slLpSigGpioOutIdx     uint32  = 32 // LP_SIG_GPIO_OUT_IDX (lp_gpio_sig_map.h:45)
)

// RTC_TIMER (rtc_timer_reg.h).
const (
	slRtcTimerTar0LowOff  uintptr = 0x0  // MAIN_TIMER_TAR_LOW0 [31:0]
	slRtcTimerTar0HighOff uintptr = 0x4  // MAIN_TIMER_TAR_HIGH0 [15:0], enable b31
	slRtcTimerUpdateOff   uintptr = 0x10 // MAIN_TIMER_UPDATE (WT) b27
	slRtcTimerBuf0LowOff  uintptr = 0x14 // MAIN_TIMER_BUF0_LOW (RO)
	slRtcTimerBuf0HighOff uintptr = 0x18 // MAIN_TIMER_BUF0_HIGH (RO) [15:0]
	slRtcTimerIntClrOff   uintptr = 0x34 // SOC_WAKEUP_INT_CLR (WT) b31

	slRtcTimerUpdateMain uint32 = 1 << 27 // RTC_TIMER_MAIN_TIMER_UPDATE
	slRtcTimerTarEn      uint32 = 1 << 31 // RTC_TIMER_MAIN_TIMER_TAR_EN0
	slRtcTimerWakeupClr  uint32 = 1 << 31 // RTC_TIMER_SOC_WAKEUP_INT_CLR
	slRtcTimerBufHighMsk uint32 = 0xFFFF
)

// UART wakeup registers (uart_reg.h / uart_struct.h / hp_alive_sys_reg.h /
// esp_hal_uart/esp32s31/include/hal/uart_ll.h):
//
//	REG_UART_BASE(i) = DR_REG_UART0_BASE + i*0x1000        (soc.h:19)
//	UART_SLEEP_CONF2_REG(i) = base + 0x38                  (uart_reg.h:1062)
//	    active_threshold [9:0], wk_mode_sel [27:26]
//	HP_ALIVE_SYS_HP_PAD_UARTn_CTRL_REG = base + 0x10 + 4n  (hp_alive_sys_reg.h:169-205)
//	    hp_pad_uartn_slp_clk_en b31
//	uart_ll_set_wakeup_edge_thrd: active_threshold = threshold - 3
//	uart_ll_set_wakeup_mode: UART_WK_MODE_ACTIVE_THRESH writes wk_mode_sel 0
//	uart_ll_enable_pad_sleep_clock: set hp_pad_uartn_slp_clk_en
//	UART_WAKEUP_INT_RAW/CLR: bit 19 (uart_reg.h:163,598)
const (
	slUartBase          uintptr = 0x2038A000 // DR_REG_UART0_BASE
	slUartStride        uintptr = 0x1000     // REG_UART_BASE(i)
	slUartIntClrOff     uintptr = 0x10       // UART_INT_CLR_REG
	slUartIntWakeup     uint32  = 1 << 19    // UART_WAKEUP_INT_CLR
	slUartSleepConf2Off uintptr = 0x38       // UART_SLEEP_CONF2_REG

	slUartActiveThreshSh  uint   = 0
	slUartActiveThreshMsk uint32 = 0x3FF
	slUartWkModeSh        uint   = 26
	slUartWkModeMsk       uint32 = 3 << 26
	slUartWkModeActive    uint32 = 0 // UART_WK_MODE_ACTIVE_THRESH

	slHpAliveSysBase    uintptr = 0x20589000 // DR_REG_HP_ALIVE_SYS_BASE
	slHpPadUartCtrlOff  uintptr = 0x10       // HP_PAD_UART0_CTRL_REG
	slHpPadUartStride   uintptr = 4
	slHpPadUartSlpClkEn uint32  = 1 << 31 // hp_pad_uartn_slp_clk_en

	slUartNum = 4 // SOC_UART_HP_NUM
)

// Clock facts (clk_tree_defs.h).
const (
	slSlowHzNominal = 136_000    // SOC_CLK_RC_SLOW_FREQ_APPROX
	slFastHzRC      = 17_500_000 // SOC_CLK_RC_FAST_FREQ_APPROX
	slFastHzXtal    = 40_000_000 // SOC_XTAL_FREQ_40M
)
