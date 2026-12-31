//go:build esp32s31

// Host checks for the S31 sleep register table (the file carries only the
// chip tag, so a hosted `go test -tags esp32s31` compiles it). Every
// expected value is cross-checked against the IDF headers cited in
// sleep_regs_esp32s31.go.
package sleep

import "testing"

func TestSleepRegisterBases(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"PMU", slPmuBase, 0x20704000},
		{"LP_SYS", slLpSysBase, 0x20700000},
		{"LP_AONCLKRST", slLpAonClkBase, 0x20701000},
		{"LP_PERICLKRST", slLpPeriClk, 0x20710000},
		{"LP_IO_MUX", slLpIOmuxBase, 0x20712000},
		{"LP_GPIO", slLpGpioBase, 0x20713000},
		{"RTC_TIMER", slRtcTimerBase, 0x20800000},
		{"LP_RAM", slLpRamBase, 0x2E000000},
		{"TOUCH_AON", slTouchAonBase, 0x20705000},
		{"TOUCH_SENS", slTouchSensBase, 0x20816000},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s base = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

func TestSleepPmuOffsets(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"HP_ACTIVE_DIG_POWER", slHpActiveDigPowerOff, 0x0},
		{"HP_ACTIVE_ICG_HP_FUNC", slHpActiveIcgFuncOff, 0x4},
		{"HP_ACTIVE_ICG_HP_APB", slHpActiveIcgApbOff, 0x8},
		{"HP_ACTIVE_ICG_HP_FUNC1", slHpActiveIcgFunc1Off, 0xc},
		{"HP_ACTIVE_ICG_HP_APB1", slHpActiveIcgApb1Off, 0x10},
		{"HP_ACTIVE_ICG_MODEM", slHpActiveIcgModemOff, 0x14},
		{"HP_ACTIVE_HP_SYS_CNTL", slHpActiveSysCntlOff, 0x18},
		{"HP_ACTIVE_HP_CK_POWER", slHpActiveClkPowerOff, 0x1c},
		{"HP_ACTIVE_BIAS", slHpActiveBiasOff, 0x20},
		{"HP_ACTIVE_SYSCLK", slHpActiveSysclkOff, 0x30},
		{"HP_ACTIVE_XTAL", slHpActiveXtalOff, 0x3c},
		{"HP_SYS_CLKRST_SOC_CLK_SEL", slHpSysClkrstBase, 0x20587000},
		{"HP_SYS_CLKRST_CPU_FREQ_CTRL0", slHpSysClkrstCPUDivOff, 0x04},
		{"HP_SYS_CLKRST_MEM_FREQ_CTRL0", slHpSysClkrstMemDivOff, 0x08},
		{"HP_SYS_CLKRST_SYS_FREQ_CTRL0", slHpSysClkrstSysDivOff, 0x0c},
		{"HP_SYS_CLKRST_APB_FREQ_CTRL0", slHpSysClkrstAPBDivOff, 0x10},
		{"HP_SYS_CLKRST_ROOT_CLK_CTRL0", slHpSysClkrstUpdateOff, 0x14},
		{"HP_SLEEP_DIG_POWER", slPmuHpSleepDigPowerOff, 0x80},
		{"HP_SLEEP_ICG_HP_FUNC", slPmuHpSleepIcgFuncOff, 0x84},
		{"HP_SLEEP_ICG_HP_APB", slPmuHpSleepIcgApbOff, 0x88},
		{"HP_SLEEP_ICG_HP_FUNC1", slPmuHpSleepIcgFunc1Off, 0x8c},
		{"HP_SLEEP_ICG_HP_APB1", slPmuHpSleepIcgApb1Off, 0x90},
		{"HP_SLEEP_ICG_MODEM", slPmuHpSleepIcgModemOff, 0x94},
		{"HP_SLEEP_HP_SYS_CNTL", slPmuHpSleepSysCntlOff, 0x98},
		{"HP_SLEEP_HP_CK_POWER", slPmuHpSleepClkPowerOff, 0x9c},
		{"HP_SLEEP_BIAS", slPmuHpSleepBiasOff, 0xa0},
		{"HP_SLEEP_SYSCLK", slPmuHpSleepSysclkOff, 0xb0},
		{"HP_SLEEP_HP_REGULATOR0", slPmuHpSleepReg0Off, 0xb4},
		{"HP_SLEEP_HP_REGULATOR1", slPmuHpSleepReg1Off, 0xb8},
		{"HP_SLEEP_XTAL", slPmuHpSleepXtalOff, 0xbc},
		{"HP_SLEEP_LP_DIG_POWER", slPmuHpSleepLpDigPowerOff, 0xcc},
		{"HP_SLEEP_LP_CK_POWER", slPmuHpSleepLpClkPowerOff, 0xd0},
		{"LP_SLEEP_LP_REGULATOR0", slPmuLpSleepReg0Off, 0xd8},
		{"LP_SLEEP_LP_REGULATOR1", slPmuLpSleepReg1Off, 0xdc},
		{"LP_SLEEP_XTAL", slPmuLpSleepXtalOff, 0xe0},
		{"LP_SLEEP_LP_DIG_POWER", slPmuLpSleepDigPowerOff, 0xe4},
		{"LP_SLEEP_LP_CK_POWER", slPmuLpSleepClkPowerOff, 0xe8},
		{"LP_SLEEP_BIAS", slPmuLpSleepBiasOff, 0xec},
		{"POWER_WAIT_TIMER0", slPmuPowerWaitTimer0Off, 0x114},
		{"POWER_WAIT_TIMER1", slPmuPowerWaitTimer1Off, 0x118},
		{"POWER_WAIT_TIMER2", slPmuPowerWaitTimer2Off, 0x11c},
		{"POWER_PD_MEM_CNTL", slPmuPowerMemCntlOff, 0x13c},
		{"POWER_PD_MEM_MASK", slPmuPowerMemMaskOff, 0x140},
		{"POWER_CK_WAIT_CNTL", slPmuPowerClkWaitOff, 0x14c},
		{"SLP_WAKEUP_CNTL0", slPmuSlpWakeupCntl0Off, 0x150},
		{"SLP_WAKEUP_CNTL1", slPmuSlpWakeupCntl1Off, 0x154},
		{"SLP_WAKEUP_CNTL2", slPmuSlpWakeupCntl2Off, 0x158},
		{"SLP_WAKEUP_CNTL3", slPmuSlpWakeupCntl3Off, 0x15c},
		{"SLP_WAKEUP_CNTL4", slPmuSlpWakeupCntl4Off, 0x160},
		{"SLP_WAKEUP_CNTL5", slPmuSlpWakeupCntl5Off, 0x164},
		{"SLP_WAKEUP_CNTL7", slPmuSlpWakeupCntl7Off, 0x16c},
		{"SLP_WAKEUP_STATUS0", slPmuSlpWakeupStatusOff, 0x170},
		{"INT_RAW", slPmuIntRawOff, 0x18c},
		{"INT_CLR", slPmuIntClrOff, 0x198},
		{"EXT_WAKEUP_LV", slPmuExtWakeupLvOff, 0x1f0},
		{"EXT_WAKEUP_SEL", slPmuExtWakeupSelOff, 0x1f4},
		{"EXT_WAKEUP_ST", slPmuExtWakeupStOff, 0x1f8},
		{"EXT_WAKEUP_CNTL", slPmuExtWakeupCntlOff, 0x1fc},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s offset = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

func TestSleepPmuFieldsAndValues(t *testing.T) {
	checks := []struct {
		name string
		got  uint32
		want uint32
	}{
		{"HP_SLEEP_DIG_POWER deep", slHpSleepDigPowerDeep, 0xF8300000},
		{"HP_ACTIVE_CK_POWER", slHpActiveClkPower, 0x19C00000},
		{"HP_ACTIVE_SYSCLK", slHpSysclkIcgEn, 0x08000000},
		{"soc_clk_sel mask", slSocClkSelMask, 0x3},
		{"HP_ACTIVE_XTAL", slHpActiveXtalXpd, 0x80000000},
		{"HP_SLEEP_HP_CK_POWER", slHpSleepClkPower, 0x00300000},
		{"HP_SLEEP_HP_CK_POWER light", slHpSleepClkPowerPLL, 0x5DF00000},
		{"HP_SLEEP_SYSCLK", slHpSleepSysClk, 0x30000000},
		{"HP_SLEEP_HP_SYS_CNTL deep", slHpSleepSysCntlDeep, 0x37000000},
		{"HP_SLEEP_HP_SYS_CNTL light", slHpSleepSysCntlLight, 0x39800000},
		{"HP_SLEEP_BIAS deep", slHpSleepBiasDeep, 0xC0000000},
		{"HP_SLEEP_HP_REGULATOR0 light", slHpSleepReg0Light, 0xD0040000},
		{"HP_SLEEP_XTAL light", slHpSleepXtalLight, 0x80000000},
		{"LP_SLEEP_BIAS deep", slLpSleepBiasDeep, 0xF0000000},
		{"LP_SLEEP_LP_REGULATOR0 deep", slLpSleepReg0Deep, 0xB8400000},
		{"LP_SLEEP_LP_REGULATOR0 light", slLpSleepReg0Light, 0x60400000},
		{"LP_SLEEP_LP_DIG_POWER deep", slLpSleepDigPowerDeep, 0x80000000},
		{"LP clock all on", slLpClkAllOn, 0x70000000},
		{"memory keep-on mask", slMemMaskKeepOn, 0xFFFFE000},
		{"wakeup interrupt bits", slIntWakeup | slIntReject | slIntSw, 0xE0000000},
		{"sleep request bits", slSleepReq | slSlpRejectEn, 0xC0000000},
		{"sleep protect mode", slSleepProtectHpLp, 0x00020000},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

func TestSleepWakeSourceBits(t *testing.T) {
	// The cause values are the PMU wakeup-enable bits
	// (pmu_bit_defs.h: PMU_EXT1_WAKEUP_EN BIT(12),
	// PMU_RTC_TIMER_WAKEUP_EN BIT(13)).
	if CauseGPIO != 1<<12 {
		t.Fatalf("CauseGPIO = %#x, want BIT(12)", CauseGPIO)
	}
	if CauseTimer != 1<<13 {
		t.Fatalf("CauseTimer = %#x, want BIT(13)", CauseTimer)
	}
	if CauseTouch != 1<<11 { // PMU_TOUCH_WAKEUP_EN BIT(11)
		t.Fatalf("CauseTouch = %#x, want BIT(11)", CauseTouch)
	}
	if CauseLPCore != 1<<0 { // PMU_LP_CORE_WAKEUP_HP_EN BIT(0)
		t.Fatalf("CauseLPCore = %#x, want BIT(0)", CauseLPCore)
	}
	// UART/USB/WiFi/beacon/BLE bits from pmu_bit_defs.h.
	checks := []struct {
		name string
		got  Cause
		want Cause
	}{
		{"USB", CauseUSB, 1 << 3},
		{"UART3", CauseUART3, 1 << 5},
		{"UART2", CauseUART2, 1 << 6},
		{"UART1", CauseUART1, 1 << 7},
		{"UART0", CauseUART0, 1 << 8},
		{"WiFi", CauseWiFi, 1 << 22},
		{"WiFiBeacon", CauseWiFiBeacon, 1 << 23},
		{"BLE", CauseBLE, 1 << 25},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("Cause%s = %#x, want BIT(%d)", c.name, c.got, c.want)
		}
		if validCauseMask&uint32(c.got) == 0 {
			t.Fatalf("validCauseMask %#x lacks Cause%s", validCauseMask, c.name)
		}
	}
	wantMask := uint32(1<<0 | 1<<3 | 1<<5 | 1<<6 | 1<<7 | 1<<8 | 1<<11 | 1<<12 | 1<<13 | 1<<22 | 1<<23 | 1<<25)
	if validCauseMask != wantMask {
		t.Fatalf("validCauseMask = %#x, want %#x", validCauseMask, wantMask)
	}
	// The UART wakeup bit sits in HP_SLEEP_HP_SYS_CNTL.uart_wakeup_en b24
	// (pmu_param.c HP_SLEEP digital default).
	if slSysCntlUartWakeup != 1<<24 {
		t.Fatalf("slSysCntlUartWakeup = %#x, want BIT(24)", slSysCntlUartWakeup)
	}
}

func TestSleepLowPowerRegisters(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"LP_STORE8", slLpSysStore8Off, 0x4c},
		{"LP_SYS PADCTRL", slLpSysPadctrlOff, 0x1c4},
		{"LP_AONCLKRST reset cause", slLpAonResetCauseOff, 0x30},
		{"LP_PERICLKRST IOMUX_CTRL", slLpPeriIomuxCtrlOff, 0x34},
		{"LP_GPIO CLOCK_GATE", slLpGpioClkGateOff, 0x3f8},
		{"LP_GPIO FUNC0_OUT_SEL", slLpGpioFuncOutSel, 0x2b0},
		{"RTC_TIMER TAR0_LOW", slRtcTimerTar0LowOff, 0x0},
		{"RTC_TIMER TAR0_HIGH", slRtcTimerTar0HighOff, 0x4},
		{"RTC_TIMER UPDATE", slRtcTimerUpdateOff, 0x10},
		{"RTC_TIMER BUF0_LOW", slRtcTimerBuf0LowOff, 0x14},
		{"RTC_TIMER BUF0_HIGH", slRtcTimerBuf0HighOff, 0x18},
		{"RTC_TIMER INT_CLR", slRtcTimerIntClrOff, 0x34},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s offset = %#x, want %#x", c.name, c.got, c.want)
		}
	}
	if slLpIomuxMcuWpu != 1<<3 || slLpIomuxMcuIe != 1<<4 || slLpIomuxSlpSel != 1<<1 {
		t.Fatalf("LP IO MUX pad bits drifted")
	}
	if slLpIomuxMcuSelLP != 1<<12 || slLpIomuxMcuSelMsk != 7<<12 || slLpIomuxFunIe != 1<<9 {
		t.Fatalf("LP IO MUX function bits drifted")
	}
	if slLpSysPadMuxSel != 0xFF || slLpSysPadHoldBase != 8 {
		t.Fatalf("LP_SYS PADCTRL fields drifted")
	}
	if slRtcTimerTarEn != 1<<31 || slRtcTimerWakeupClr != 1<<31 || slRtcTimerUpdateMain != 1<<27 {
		t.Fatalf("RTC_TIMER field bits drifted")
	}
	if slSlowHzNominal != 136000 || slFastHzXtal != 40_000_000 || slFastHzRC != 17_500_000 {
		t.Fatalf("clock constants drifted")
	}
	if slLpAonResetCauseSh != 1 || slLpAonResetCauseMsk != 0x3F<<1 {
		t.Fatalf("reset cause field drifted")
	}
}

func TestLpRamSize(t *testing.T) {
	// SOC_RTC_DATA_LOW/HIGH (soc.h): 0x2E000000..0x2E008000.
	if got := slLpRamBase + uintptr(slLpRamSize); got != 0x2E008000 {
		t.Fatalf("LP RAM end = %#x, want 0x2E008000", got)
	}
}

func TestTouchSleepRegs(t *testing.T) {
	if slTouchSlp0Off != 0x20 || slTouchSlp1Off != 0x24 {
		t.Fatalf("TOUCH_AON slp offsets = %#x/%#x, want 0x20/0x24", slTouchSlp0Off, slTouchSlp1Off)
	}
	if slTouchSlpThMsk != 0xFFFF || slTouchSlpClr != 1<<16 || slTouchSlpPadSh != 17 || slTouchSlpPadMsk != 0xF<<17 {
		t.Fatalf("TOUCH_AON slp0 fields = %#x/%#x/%d/%#x",
			slTouchSlpThMsk, slTouchSlpClr, slTouchSlpPadSh, slTouchSlpPadMsk)
	}
	if slPmuTouchPwrCtrlOff != 0x204 || slTouchWaitSh != 21 || slTouchWaitMsk != 0x1FF<<21 || slTouchWaitMax != 0x1FF {
		t.Fatalf("PMU TOUCH_PWR_CTRL fields = %#x/%d/%#x/%#x",
			slPmuTouchPwrCtrlOff, slTouchWaitSh, slTouchWaitMsk, slTouchWaitMax)
	}
	if slLpPeriTouchCtrlOff != 0x2C || slTouchClkEn != 1<<30 {
		t.Fatalf("LP_PERICLKRST TOUCH_CTRL = %#x/%#x", slLpPeriTouchCtrlOff, slTouchClkEn)
	}
	if slTouchIntClrOff != 0x0C || slTouchIntAllMsk != 0x7F {
		t.Fatalf("TOUCH_SENS INT_CLR = %#x/%#x", slTouchIntClrOff, slTouchIntAllMsk)
	}
}

func TestUARTWakeupRegs(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"UART0 base", slUartBase, 0x2038A000},
		{"UART1 base", slUartBase + slUartStride, 0x2038B000},
		{"UART3 base", slUartBase + 3*slUartStride, 0x2038D000},
		{"UART INT_CLR", slUartIntClrOff, 0x10},
		{"UART SLEEP_CONF2", slUartSleepConf2Off, 0x38},
		{"HP_ALIVE_SYS", slHpAliveSysBase, 0x20589000},
		{"HP_PAD_UART0_CTRL", slHpPadUartCtrlOff, 0x10},
		{"HP_PAD_UART3_CTRL", slHpPadUartCtrlOff + 3*slHpPadUartStride, 0x1c},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
	if slUartIntWakeup != 1<<19 {
		t.Fatalf("slUartIntWakeup = %#x, want BIT(19)", slUartIntWakeup)
	}
	if slUartActiveThreshSh != 0 || slUartActiveThreshMsk != 0x3FF {
		t.Fatalf("UART active_threshold field = %d/%#x", slUartActiveThreshSh, slUartActiveThreshMsk)
	}
	if slUartWkModeSh != 26 || slUartWkModeMsk != 3<<26 || slUartWkModeActive != 0 {
		t.Fatalf("UART wk_mode_sel field = %d/%#x/%#x", slUartWkModeSh, slUartWkModeMsk, slUartWkModeActive)
	}
	if slHpPadUartSlpClkEn != 1<<31 {
		t.Fatalf("hp_pad_uart_slp_clk_en = %#x, want BIT(31)", slHpPadUartSlpClkEn)
	}
	if slUartNum != 4 {
		t.Fatalf("slUartNum = %d, want 4 (SOC_UART_HP_NUM)", slUartNum)
	}
	if maxUARTPorts != slUartNum {
		t.Fatalf("maxUARTPorts = %d, want %d (the sleep flow loops over all UART ports)", maxUARTPorts, slUartNum)
	}
}
