//go:build esp32c3

// Host checks for the C3 sleep register table (the file carries only the
// chip tag, so a hosted `go test -tags esp32c3` compiles it). Every
// expected value is cross-checked against the IDF headers cited in
// sleep_regs_esp32c3.go.
package sleep

import "testing"

func TestC3RegisterBases(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"RTCCNTL", slC3RtcCntlBase, 0x60008000},
		{"IO_MUX", slC3IoMuxBase, 0x60009000},
		{"RTC memory", slC3RtcMemBase, 0x50000000},
		{"REGI2C master", slC3AnaMstCtrl, 0x6000E040},
		{"ANA_CONFIG", slC3AnaConfig, 0x6000E044},
		{"ANA_CONFIG2", slC3AnaConfig2, 0x6000E048},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s base = %#x, want %#x", c.name, c.got, c.want)
		}
	}
	if slC3RtcMemBase+uintptr(slC3RtcMemSize) != 0x50002000 {
		t.Fatalf("RTC memory end = %#x, want 0x50002000", slC3RtcMemBase+uintptr(slC3RtcMemSize))
	}
}

func TestC3RegisterOffsets(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"OPTIONS0", slC3Options0Off, 0x000},
		{"SLP_TIMER0", slC3SlpTimer0Off, 0x004},
		{"SLP_TIMER1", slC3SlpTimer1Off, 0x008},
		{"TIME_UPDATE", slC3TimeUpdateOff, 0x00c},
		{"TIME0", slC3Time0Off, 0x010},
		{"TIME1", slC3Time1Off, 0x014},
		{"STATE0", slC3State0Off, 0x018},
		{"TIMER1", slC3Timer1Off, 0x01c},
		{"ANA_CONF", slC3AnaConfOff, 0x034},
		{"RESET_STATE", slC3ResetStateOff, 0x038},
		{"WAKEUP_STATE", slC3WakeupStateOff, 0x03c},
		{"INT_RAW", slC3IntRawOff, 0x044},
		{"INT_CLR", slC3IntClrOff, 0x04c},
		{"EXT_WAKEUP_CONF", slC3ExtWakeupConfOff, 0x064},
		{"SLP_REJECT_CONF", slC3SlpRejectConfOff, 0x068},
		{"CLK_CONF", slC3ClkConfOff, 0x070},
		{"SDIO_CONF", slC3SdioConfOff, 0x078},
		{"BIAS_CONF", slC3BiasConfOff, 0x07c},
		{"RTC_CNTL", slC3RtcCntlRegOff, 0x080},
		{"DIG_PWC", slC3DigPwcOff, 0x088},
		{"DIG_ISO", slC3DigIsoOff, 0x08c},
		{"WDT_CONFIG0", slC3WdtConfig0Off, 0x090},
		{"WDT_WPROTECT", slC3WdtWprotectOff, 0x0a8},
		{"PAD_HOLD", slC3PadHoldOff, 0x0d0},
		{"SLP_WAKEUP_CAUSE", slC3SlpWakeupCauseOff, 0x0f8},
		{"GPIO_WAKEUP", slC3GpioWakeupOff, 0x110},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s offset = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

func TestC3RegisterFields(t *testing.T) {
	checks := []struct {
		name string
		got  uint32
		want uint32
	}{
		{"XTL_FORCE_PU", slC3Options0XtlForcePu, 1 << 13},
		{"BB_I2C_FORCE_PU", slC3Options0BbI2cForcePu, 1 << 7},
		{"MAIN_TIMER_ALARM_EN", slC3SlpTimerAlarmEn, 1 << 16},
		{"SLP_VAL_HI", slC3SlpTimerValHiMsk, 0xFFFF},
		{"TIME_UPDATE", slC3TimeUpdate, 1 << 31},
		{"SLEEP_EN", slC3State0SleepEn, 1 << 31},
		{"SLP_REJECT_CAUSE_CLR", slC3State0RejectCauseClr, 1 << 1},
		{"INT flags", slC3IntSlpWakeup | slC3IntSlpReject | slC3IntMainTimer, 1<<0 | 1<<1 | 1<<10},
		{"GPIO_WAKEUP_FILTER", slC3ExtWakeupGpioFilter, 1 << 31},
		{"WAKEUP_ENA mask", slC3WakeupEnaMsk, 0xFFFF8000},
		{"SLEEP_REJECT_ENA mask", slC3SleepRejectEnaMsk, 0x3FFFF000},
		{"DEEP_SLP_REJECT_EN", slC3DeepSlpRejectEn, 1 << 31},
		{"LIGHT_SLP_REJECT_EN", slC3LightSlpRejectEn, 1 << 30},
		{"CK8M_FORCE_PU", slC3ClkConfCk8mForcePu, 1 << 26},
		{"CK8M_FORCE_NOGATING", slC3ClkConfCk8mForceNoGating, 1 << 16},
		{"XTAL_GLOBAL_FORCE_NOGATING", slC3ClkConfXtalNoGating, 1 << 28},
		{"SDIO_FORCE", slC3SdioForce, 1 << 22},
		{"SDIO_PD_EN", slC3SdioPdEn, 1 << 21},
		{"DBG_ATTEN_DEEP_SLP mask", slC3DbgAttenDeepMsk, 0xF << 18},
		{"BIAS_SLEEP_DEEP_SLP", slC3BiasSleepDeep, 1 << 16},
		{"PD_CUR_DEEP_SLP", slC3PdCurDeep, 1 << 14},
		{"DBG_ATTEN_MONITOR mask", slC3DbgAttenMonitorMsk, 0xF << 22},
		{"BIAS_SLEEP_MONITOR", slC3BiasSleepMonitor, 1 << 17},
		{"PD_CUR_MONITOR", slC3PdCurMonitor, 1 << 15},
		{"REGULATOR_FORCE_PU", slC3RegulatorForcePu, 1 << 31},
		{"LSLP_MEM_FORCE_PU", slC3LslpMemForcePu, 1 << 4},
		{"BT_FORCE_PU", slC3BtForcePu, 1 << 12},
		{"FASTMEM_FORCE_LPU", slC3FastmemForceLpu, 1 << 16},
		{"WIFI_FORCE_PU", slC3WifiForcePu, 1 << 18},
		{"BT_PD_EN", slC3BtPdEn, 1 << 27},
		{"DG_PERI_PD_EN", slC3DgPeriPdEn, 1 << 28},
		{"CPU_TOP_PD_EN", slC3CpuTopPdEn, 1 << 29},
		{"WIFI_PD_EN", slC3WifiPdEn, 1 << 30},
		{"DG_WRAP_PD_EN", slC3DgWrapPdEn, 1 << 31},
		{"BT_FORCE_NOISO", slC3BtForceNoIso, 1 << 23},
		{"WIFI_FORCE_NOISO", slC3WifiForceNoIso, 1 << 29},
		{"ana I2C pulls", slC3AnaTxrfI2cPu | slC3AnaRfrxPbusPu | slC3AnaCkgenI2cPu | slC3AnaPllI2cPu,
			1<<27 | 1<<28 | 1<<30 | 1<<31},
		{"RESET_CAUSE mask", slC3ResetCauseMsk, 0x3F},
		{"WDT_PAUSE_IN_SLP", slC3WdtPauseInSlp, 1 << 9},
		{"WDT write key", slC3WdtWriteKey, 0x50D83AA1},
		{"TIMER1 wait masks", slC3PllBufWaitMsk | slC3XtlBufWaitMsk | slC3Ck8mWaitMsk,
			0xFF000000 | 0xFFC000 | 0x3FC0},
		{"WAKEUP_CAUSE mask", slC3WakeupCauseMsk, 0x1FFFF},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

func TestC3GpioWakeupFields(t *testing.T) {
	// Per-pin layout (rtc_cntl_reg.h: GPIO_PIN0_WAKEUP_ENABLE_S = 31,
	// GPIO_PIN0_INT_TYPE_S = 23, 3 bits wide).
	if slC3GpioWakeupEnSh != 31 || slC3GpioIntTypeSh != 23 || slC3GpioIntTypeMsk != 7 {
		t.Fatalf("GPIO wakeup field layout drifted: en=%d type=%d msk=%#x",
			slC3GpioWakeupEnSh, slC3GpioIntTypeSh, slC3GpioIntTypeMsk)
	}
	if slC3GpioStatusMsk != 0x3F || slC3GpioStatusClr != 1<<6 || slC3GpioPinClkGate != 1<<7 {
		t.Fatalf("GPIO wakeup status fields drifted")
	}
	if slC3GpioIntLow != 4 || slC3GpioIntHigh != 5 {
		t.Fatalf("GPIO interrupt level values drifted: %d/%d", slC3GpioIntLow, slC3GpioIntHigh)
	}
	// Highest pin: enable bit 31-5 = 26, level type at 23-15 = 8.
	if got := uint32(1) << (slC3GpioWakeupEnSh - 5); got != 1<<26 {
		t.Fatalf("pin5 wakeup enable bit = %#x, want 1<<26", got)
	}
	if got := slC3GpioIntTypeSh - 3*5; got != 8 {
		t.Fatalf("pin5 int type shift = %d, want 8", got)
	}
	if slC3GpioWakeableMask != 0x3F || slC3MaxWakeupPin != 5 {
		t.Fatalf("wakeable mask = %#x / max pin = %d", slC3GpioWakeableMask, slC3MaxWakeupPin)
	}
}

func TestC3IoMuxFields(t *testing.T) {
	if slC3IomuxPin0Off != 0x04 || slC3IomuxStride != 4 {
		t.Fatalf("IO MUX pad layout = %#x/%#x", slC3IomuxPin0Off, slC3IomuxStride)
	}
	// GPIO5 = MTDI at 0x18 (io_mux_reg.h:178).
	if got := slC3IomuxPin0Off + uintptr(slC3MaxWakeupPin)*slC3IomuxStride; got != 0x18 {
		t.Fatalf("GPIO5 pad offset = %#x, want 0x18", got)
	}
	if slC3IomuxFunPd != 1<<7 || slC3IomuxFunPu != 1<<8 || slC3IomuxFunIe != 1<<9 {
		t.Fatalf("IO MUX pull/input bits drifted")
	}
	if slC3IomuxMcuSelMsk != 7<<12 || slC3IomuxGpioFunc != 1<<12 {
		t.Fatalf("IO MUX function field drifted")
	}
	if slC3IomuxSlpSel != 1<<1 || slC3IomuxSlpIe != 1<<4 {
		t.Fatalf("IO MUX sleep bits drifted")
	}
}

func TestC3SleepConfigValues(t *testing.T) {
	checks := []struct {
		name string
		got  uint32
		want uint32
	}{
		{"DBG_ATTEN_DEEPSLEEP_DEFAULT", slC3DbgAttenDeepDefault, 15},
		{"RTC_DBIAS_DEEPSLEEP_0V7", uint32(slC3RtcDbiasDeepSleep), 25},
		{"DIG_DBIAS_DEEPSLEEP", uint32(slC3DigDbiasDeepSleep), 0},
		{"PLL_BUF_WAIT_DEFAULT", slC3PllBufWaitDefault, 20},
		{"XTL_BUF_WAIT_DEFAULT", slC3XtlBufWaitDefault, 100},
		{"CK8M_WAIT_DEFAULT", slC3Ck8mWaitDefault, 20},
		{"RTC_GPIO_TRIG_EN", slC3TrigGPIO, 1 << 2},
		{"RTC_TIMER_TRIG_EN", slC3TrigTimer, 1 << 3},
		{"RC_SLOW nominal", slC3SlowHzNominal, 136_000},
		{"I2C_DIG_REG block", slC3I2cDigReg, 0x6D},
		{"I2C_ULP block", slC3I2cUlp, 0x61},
		{"RTC_DREG_SLEEP reg", uint32(slC3DigRegRtcDregSleep), 5},
		{"DIG_DREG_SLEEP reg", uint32(slC3DigRegDigDregSleep), 7},
		{"IR_FORCE_XPD_CK bit", uint32(slC3UlpIrForceBit), 2},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s = %#x (%d), want %#x (%d)", c.name, c.got, c.got, c.want, c.want)
		}
	}
	// The wakeup-enable word for the timer + GPIO triggers: the field sits
	// at WAKEUP_ENA [31:15], so bit 3 lands at 18 and bit 2 at 17.
	if got := slC3WakeupEnaSh + 3; got != 18 {
		t.Fatalf("timer trigger bit in WAKEUP_ENA = %d, want 18", got)
	}
}

func TestC3WakeupCauseMapping(t *testing.T) {
	if got := c3WakeupCause(slC3TrigTimer); got != uint32(CauseTimer) {
		t.Fatalf("timer cause = %#x, want %#x", got, uint32(CauseTimer))
	}
	if got := c3WakeupCause(slC3TrigGPIO); got != uint32(CauseGPIO) {
		t.Fatalf("gpio cause = %#x, want %#x", got, uint32(CauseGPIO))
	}
	if got := c3WakeupCause(slC3TrigTimer | slC3TrigGPIO); got != uint32(CauseTimer|CauseGPIO) {
		t.Fatalf("both cause = %#x", got)
	}
	// The light-sleep-only triggers map to the canonical S31-style Cause
	// bits and back.
	more := []struct {
		trig uint32
		want Cause
	}{
		{slC3TrigUART0, CauseUART0},
		{slC3TrigUART1, CauseUART1},
		{slC3TrigWiFi, CauseWiFi},
		{slC3TrigBT, CauseBLE},
	}
	for _, c := range more {
		if got := c3WakeupCause(c.trig); got != uint32(c.want) {
			t.Fatalf("cause(%#x) = %#x, want %#x", c.trig, got, uint32(c.want))
		}
		if got := c3WakeupOpt(uint32(c.want)); got != c.trig {
			t.Fatalf("wakeup opt(%#x) = %#x, want %#x", uint32(c.want), got, c.trig)
		}
	}
	allTrig := slC3TrigTimer | slC3TrigGPIO | slC3TrigUART0 | slC3TrigUART1 | slC3TrigWiFi | slC3TrigBT
	allCause := uint32(CauseTimer | CauseGPIO | CauseUART0 | CauseUART1 | CauseWiFi | CauseBLE)
	if got := c3WakeupCause(allTrig); got != allCause {
		t.Fatalf("all cause = %#x, want %#x", got, allCause)
	}
	if got := c3WakeupOpt(allCause); got != allTrig {
		t.Fatalf("all wakeup opt = %#x, want %#x", got, allTrig)
	}
	// Bits outside the C3 trigger set are not reported as a Cause.
	if got := c3WakeupCause(^uint32(allTrig)); got != 0 {
		t.Fatalf("foreign cause bits = %#x, want 0", got)
	}
	// And the reverse: the armed Cause mask becomes the RTC trigger word.
	if got := c3WakeupOpt(uint32(CauseTimer | CauseGPIO)); got != slC3TrigTimer|slC3TrigGPIO {
		t.Fatalf("wakeup opt = %#x", got)
	}
	if got := c3WakeupOpt(uint32(CauseTouch)); got != 0 {
		t.Fatalf("touch wakeup opt = %#x, want 0 (no touch on the C3)", got)
	}
	if got := c3WakeupOpt(uint32(CauseUSB)); got != 0 {
		t.Fatalf("usb wakeup opt = %#x, want 0 (no USB wakeup cap on the C3)", got)
	}
	if got := c3WakeupOpt(uint32(CauseLPCore)); got != 0 {
		t.Fatalf("lp core wakeup opt = %#x, want 0", got)
	}
	// Deep sleep only accepts timer and GPIO; light sleep also accepts the
	// UART/WiFi/BLE triggers and nothing else.
	if c3DeepCauseMask != uint32(CauseTimer|CauseGPIO) {
		t.Fatalf("c3DeepCauseMask = %#x", c3DeepCauseMask)
	}
	if c3LightCauseMask != allCause {
		t.Fatalf("c3LightCauseMask = %#x, want %#x", c3LightCauseMask, allCause)
	}
	if c3DeepCauseMask&^c3LightCauseMask != 0 {
		t.Fatalf("c3DeepCauseMask %#x is not a subset of light", c3DeepCauseMask)
	}
}

func TestC3LightSleepConstants(t *testing.T) {
	if slC3TrigWiFi != 1<<5 || slC3TrigUART0 != 1<<6 || slC3TrigUART1 != 1<<7 || slC3TrigBT != 1<<10 {
		t.Fatalf("C3 trigger bits drifted: %#x %#x %#x %#x",
			slC3TrigWiFi, slC3TrigUART0, slC3TrigUART1, slC3TrigBT)
	}
	// rtc_sleep.c light-sleep defaults for sleep_flags = 0.
	if slC3DbgAttenLightNoDrop != 0 || slC3DbiasLight1V10 != 23 {
		t.Fatalf("light analog trim drifted: atten=%d dbias=%d", slC3DbgAttenLightNoDrop, slC3DbiasLight1V10)
	}
	if slC3BiasConfDgVddDrvBSlpEn != 1<<8 || slC3BiasConfDgVddDrvBSlpMsk != 0xFF || slC3DgVddDrvBSlpDefault != 254 {
		t.Fatalf("DG_VDD_DRV_B_SLP fields drifted")
	}
	if slC3PllBufWaitSlpCycles != 1 || slC3Ck8mWaitSlpCycles != 4 || slC3XtlBufWaitSlpUs != 250 {
		t.Fatalf("light state-machine waits drifted: %d %d %d",
			slC3PllBufWaitSlpCycles, slC3Ck8mWaitSlpCycles, slC3XtlBufWaitSlpUs)
	}
	// 250 us at the 136 kHz RC_SLOW nominal is ~34 slow cycles.
	if got := uint32(slC3XtlBufWaitSlpUs * 136_000 / 1_000_000); got != 34 {
		t.Fatalf("250us slow cycles = %d, want 34", got)
	}
}

func TestC3UARTWakeupRegs(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"UART0 base", slC3UartBase, 0x60000000},
		{"UART1 base", slC3UartBase + slC3UartStride, 0x60010000},
		{"UART INT_CLR", slC3UartIntClrOff, 0x10},
		{"UART SLEEP_CONF", slC3UartSleepConfOff, 0x38},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
	if slC3UartActiveThreshMsk != 0x3FF || slC3UartIntWakeup != 1<<19 || slC3UartNum != 2 {
		t.Fatalf("C3 UART wakeup fields drifted: %#x %#x %d",
			slC3UartActiveThreshMsk, slC3UartIntWakeup, slC3UartNum)
	}
}

func TestC3LightSleepClockParkRestore(t *testing.T) {
	// PLL 160 MHz: PRE_DIV_CNT=0 (divider 1), SOC_CLK_SEL=1, reserved bits kept.
	saved := uint32(0x55)<<24 | 1<<slC3SysClkSelSh | 0
	parked := c3ClockParkRegs(saved)
	if parked&slC3SysClkSelMsk != 0 {
		t.Fatalf("parked SOC_CLK_SEL = %#x, want XTAL", parked&slC3SysClkSelMsk)
	}
	if parked&slC3PreDivCntMsk != 0 {
		t.Fatalf("parked PRE_DIV_CNT = %#x, want 0", parked&slC3PreDivCntMsk)
	}
	if parked&(0x55<<24) != 0x55<<24 {
		t.Fatalf("parked reserved bits = %#x", parked&0xff000000)
	}
	restored := c3ClockRestoreRegs(saved, parked|0x3)
	if restored&(slC3SysClkSelMsk|slC3PreDivCntMsk) != 1<<slC3SysClkSelSh {
		t.Fatalf("restored sysclk fields = %#x, want PLL divider 1", restored)
	}
	if restored&(0x55<<24) != 0x55<<24 {
		t.Fatalf("restored reserved bits = %#x", restored&0xff000000)
	}
}
