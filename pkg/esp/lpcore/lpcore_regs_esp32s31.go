//go:build esp32s31

// Register facts the baremetal LP core backend needs for the ESP32-S31.
// Every value is transcribed from the ESP-IDF v6.1.1 SOC headers with the
// path and line it comes from.
//
//	soc/esp32s31/register/soc/reg_base.h          LP_SYS 0x20700000, PMU 0x20704000, LP_PERICLKRST 0x20710000
//	soc/esp32s31/include/soc/soc.h:158-159        LP RAM (SOC_RTC_DATA_LOW/HIGH) 0x2E000000..0x2E008000
//	soc/esp32s31/register/soc/lp_system_reg.h:142 LP_SYSTEM_REG_LP_CORE_BOOT_ADDR_REG +0x18
//	soc/esp32s31/register/soc/lp_system_reg.h:324 LP_SYSTEM_REG_LP_STORE9_REG +0x50
//	soc/esp32s31/register/soc/lp_peri_clkrst_reg.h:16,229,383
//	    CPU_CTRL +0x4 (clk_force_on b30, rst_en b31), INTR_CTRL +0x28
//	    (clk_en b30, rst_en b31), CPU +0x44 (dbgm_unavailable b31)
//	soc/esp32s31/register/soc/pmu_reg.h:3658,3726,3738,3750
//	    LP_CPU_PWR0 +0x1ac (slp_stall_en b29, slp_reset_en b30),
//	    LP_CPU_PWR1 +0x1b0 (sleep_req b31), LP_CPU_PWR2 +0x1b4 (wakeup_en),
//	    HP_LP_CPU_COMM +0x1b8 (lp_trigger_hp b30, hp_trigger_lp b31)
//	hal/esp32s31/include/hal/lp_core_ll.h         the LP core LL sequence this backend follows
//	esp_sleep/port/esp32s31/pmu_sleep.c + esp_hw_support/port/esp32s31/private_include/pmu_param.h
//	    LP_PERIPH / RC_FAST kept on when the LP core can wake the HP core
package lpcore

// Register block bases.
const (
	lpRamBase  uintptr = 0x2E000000 // SOC_RTC_DATA_LOW
	lpSysBase  uintptr = 0x20700000 // DR_REG_LP_SYS_BASE
	pmuBase    uintptr = 0x20704000 // DR_REG_PMU_BASE
	lpPeriBase uintptr = 0x20710000 // DR_REG_LP_PERICLKRST_BASE
)

const (
	lpRamSize uint32 = 0x8000 // SOC_RTC_DATA_HIGH - SOC_RTC_DATA_LOW
	// lpCoreResetVecOff is the reset vector offset inside the LP RAM: the
	// 0x80-byte vector table comes first (SOC_LP_CORE_CONFIGURABLE_BOOT_ADDR
	// comment: LP_RAM_BASE + 0x80).
	lpCoreResetVecOff uintptr = 0x80
)

// LP_SYS registers.
const (
	lpSysBootAddrOff uintptr = 0x18 // LP_CORE_BOOT_ADDR: lp_cpu_boot_addr [31:0]
	lpSysStore9Off   uintptr = 0x50 // LP_STORE9: the LP core's saved wakeup cause
)

// LP_PERICLKRST registers: the LP core's clock gate and reset pulse.
const (
	lpPeriCpuCtrlOff  uintptr = 0x04 // CPU_CTRL
	lpPeriIntrCtrlOff uintptr = 0x28 // INTR_CTRL
	lpPeriCpuOff      uintptr = 0x44 // CPU

	lpCoreClkForceOn  uint32 = 1 << 30 // CPU_CTRL.lp_core_clk_force_on
	lpCoreRstEn       uint32 = 1 << 31 // CPU_CTRL.lp_core_rst_en (WT)
	lpIntrClkEn       uint32 = 1 << 30 // INTR_CTRL.lp_intr_clk_en
	lpIntrRstEn       uint32 = 1 << 31 // INTR_CTRL.lp_intr_rst_en
	lpCoreDbgmUnavail uint32 = 1 << 31 // CPU.lpcore_dbgm_unavailable (reset 1)
)

// PMU LP-core registers (pmu_reg.h).
const (
	pmuLpCpuPwr0Off   uintptr = 0x1ac // LP_CPU_PWR0
	pmuLpCpuPwr1Off   uintptr = 0x1b0 // LP_CPU_PWR1
	pmuLpCpuPwr2Off   uintptr = 0x1b4 // LP_CPU_PWR2
	pmuHpLpCpuCommOff uintptr = 0x1b8 // HP_LP_CPU_COMM

	pmuLpSlpStallEn uint32 = 1 << 29 // LP_CPU_PWR0.slp_stall_en
	pmuLpSlpResetEn uint32 = 1 << 30 // LP_CPU_PWR0.slp_reset_en
	pmuLpSleepReq   uint32 = 1 << 31 // LP_CPU_PWR1.sleep_req
	pmuLpTriggerHp  uint32 = 1 << 30 // HP_LP_CPU_COMM.lp_trigger_hp (WT)
	pmuHpTriggerLp  uint32 = 1 << 31 // HP_LP_CPU_COMM.hp_trigger_lp (WT)
)
