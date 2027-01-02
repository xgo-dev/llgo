//go:build esp32s3

// Host checks for the S3 sleep register table (the file carries only the
// chip tag, so a hosted `go test -tags esp32s3` compiles it). Every
// expected value is cross-checked against the IDF headers cited in
// sleep_regs_esp32s3.go.
package sleep

import "testing"

func TestS3RegisterBases(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"RTCCNTL", slS3RtcCntlBase, 0x60008000},
		{"RTCIO", slS3RtcioBase, 0x60008400},
		{"RTC memory", slS3RtcMemBase, 0x50000000},
		{"ANA CONF0", slS3AnaConf0, 0x6000E040},
		{"ANA CONFIG", slS3AnaConfig, 0x6000E044},
		{"UART0", slS3Uart0Base, 0x60000000},
		{"UART1", slS3Uart1Base, 0x60010000},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
	if slS3RtcMemSize != 0x2000 {
		t.Errorf("RTC memory size = %#x, want 0x2000", slS3RtcMemSize)
	}
	if slS3RtcMemBase+uintptr(slS3RtcMemSize) != 0x50002000 {
		t.Errorf("RTC memory end = %#x, want 0x50002000", slS3RtcMemBase+uintptr(slS3RtcMemSize))
	}
}

func TestS3RtcCntlOffsets(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"OPTIONS0", slS3Options0Off, 0x000},
		{"SLP_TIMER0", slS3SlpTimer0Off, 0x004},
		{"SLP_TIMER1", slS3SlpTimer1Off, 0x008},
		{"TIME_UPDATE", slS3TimeUpdateOff, 0x00C},
		{"TIME_LOW0", slS3TimeLow0Off, 0x010},
		{"TIME_HIGH0", slS3TimeHigh0Off, 0x014},
		{"STATE0", slS3State0Off, 0x018},
		{"TIMER1", slS3Timer1Off, 0x01C},
		{"TIMER2", slS3Timer2Off, 0x020},
		{"ANA_CONF", slS3AnaConfOff, 0x034},
		{"RESET_STATE", slS3ResetStateOff, 0x038},
		{"WAKEUP_STATE", slS3WakeupStateOff, 0x03C},
		{"INT_RAW", slS3IntRawOff, 0x044},
		{"INT_CLR", slS3IntClrOff, 0x04C},
		{"EXT_WAKEUP_CONF", slS3ExtWakeupConfOff, 0x064},
		{"SLP_REJECT_CONF", slS3SlpRejectConfOff, 0x068},
		{"CLK_CONF", slS3ClkConfOff, 0x074},
		{"SDIO_CONF", slS3SdioConfOff, 0x07C},
		{"BIAS_CONF", slS3BiasConfOff, 0x080},
		{"RTC_CNTL_REG", slS3RegOff, 0x084},
		{"PWC", slS3PwcOff, 0x088},
		{"REGULATOR_DRV_CTRL", slS3RegulatorDrvCtrlOff, 0x08C},
		{"DIG_PWC", slS3DigPwcOff, 0x090},
		{"DIG_ISO", slS3DigIsoOff, 0x094},
		{"WDT_CONFIG0", slS3WdtConfig0Off, 0x098},
		{"WDT_WPROTECT", slS3WdtWprotectOff, 0x0B0},
		{"PAD_HOLD", slS3PadHoldOff, 0x0D8},
		{"EXT_WAKEUP1", slS3ExtWakeup1Off, 0x0E0},
		{"EXT_WAKEUP1_STATUS", slS3ExtWakeup1StatusOff, 0x0E4},
		{"SLP_WAKEUP_CAUSE", slS3SlpWakeupCauseOff, 0x130},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

func TestS3RtcCntlFields(t *testing.T) {
	if slS3State0SleepEn != 1<<31 {
		t.Errorf("STATE0.SLEEP_EN = %#x", slS3State0SleepEn)
	}
	if slS3SlpTimerAlarmEn != 1<<16 {
		t.Errorf("MAIN_TIMER_ALARM_EN = %#x", slS3SlpTimerAlarmEn)
	}
	if slS3WakeupEnaSh != 15 || slS3WakeupEnaMsk != 0x1FFFF<<15 {
		t.Errorf("WAKEUP_ENA field = shift %d mask %#x", slS3WakeupEnaSh, slS3WakeupEnaMsk)
	}
	if slS3SleepRejectEnaSh != 12 || slS3SleepRejectEnaMsk != 0x3FFFF<<12 {
		t.Errorf("SLEEP_REJECT_ENA field = shift %d mask %#x", slS3SleepRejectEnaSh, slS3SleepRejectEnaMsk)
	}
	if slS3IntSlpWakeup != 1<<0 || slS3IntSlpReject != 1<<1 || slS3IntMainTimer != 1<<10 {
		t.Errorf("INT bits = %#x %#x %#x", slS3IntSlpWakeup, slS3IntSlpReject, slS3IntMainTimer)
	}
	if slS3PllBufWaitSh != 24 || slS3PllBufWaitMsk != 0xFF<<24 ||
		slS3XtlBufWaitSh != 14 || slS3XtlBufWaitMsk != 0x3FF<<14 ||
		slS3Ck8mWaitSh != 6 || slS3Ck8mWaitMsk != 0xFF<<6 {
		t.Errorf("TIMER1 waits: pll %d/%#x xtl %d/%#x ck8m %d/%#x",
			slS3PllBufWaitSh, slS3PllBufWaitMsk, slS3XtlBufWaitSh, slS3XtlBufWaitMsk,
			slS3Ck8mWaitSh, slS3Ck8mWaitMsk)
	}
	if slS3UlpcpTouchStartWaitSh != 15 || slS3UlpcpTouchStartWaitMsk != 0x1FF<<15 {
		t.Errorf("ULPCP_TOUCH_START_WAIT = shift %d mask %#x", slS3UlpcpTouchStartWaitSh, slS3UlpcpTouchStartWaitMsk)
	}
	if slS3DbgAttenDeepSh != 18 || slS3DbgAttenDeepMsk != 0xF<<18 {
		t.Errorf("DBG_ATTEN_DEEP_SLP = shift %d mask %#x", slS3DbgAttenDeepSh, slS3DbgAttenDeepMsk)
	}
	if slS3DgVddDrvBSlpSh != 12 || slS3DgVddDrvBSlpMsk != 0xFF<<12 {
		t.Errorf("DG_VDD_DRV_B_SLP = shift %d mask %#x", slS3DgVddDrvBSlpSh, slS3DgVddDrvBSlpMsk)
	}
	if slS3WdtWriteKey != 0x50D83AA1 || slS3WdtPauseInSlp != 1<<9 {
		t.Errorf("WDT key/pause = %#x/%#x", slS3WdtWriteKey, slS3WdtPauseInSlp)
	}
	if slS3ResetCauseMsk != 0x3F {
		t.Errorf("RESET_CAUSE mask = %#x", slS3ResetCauseMsk)
	}
	if slS3WifiPdEn != 1<<30 || slS3CpuTopPdEn != 1<<29 || slS3DgPeriPdEn != 1<<28 ||
		slS3DgWrapPdEn != 1<<31 {
		t.Errorf("DIG_PWC pd enables = %#x %#x %#x %#x",
			slS3WifiPdEn, slS3CpuTopPdEn, slS3DgPeriPdEn, slS3DgWrapPdEn)
	}
	if slS3RegulatorForcePu != 1<<31 {
		t.Errorf("REGULATOR_FORCE_PU = %#x", slS3RegulatorForcePu)
	}
	if slS3PwcPdEn != 1<<20 {
		t.Errorf("PWC.PD_EN = %#x", slS3PwcPdEn)
	}
	if slS3SdioPdEn != 1<<21 || slS3SdioForce != 1<<22 {
		t.Errorf("SDIO_CONF bits = %#x/%#x", slS3SdioForce, slS3SdioPdEn)
	}
	if slS3ClkConfCk8mForcePu != 1<<26 || slS3ClkConfXtalNoGating != 1<<28 {
		t.Errorf("CLK_CONF bits = %#x/%#x", slS3ClkConfCk8mForcePu, slS3ClkConfXtalNoGating)
	}
	if slS3Options0XtlForcePu != 1<<13 {
		t.Errorf("OPTIONS0.XTL_FORCE_PU = %#x", slS3Options0XtlForcePu)
	}
}

func TestS3Defaults(t *testing.T) {
	if slS3PllBufWaitDefault != 20 || slS3XtlBufWaitDefault != 100 || slS3Ck8mWaitDefault != 20 {
		t.Errorf("deep waits = %d/%d/%d", slS3PllBufWaitDefault, slS3XtlBufWaitDefault, slS3Ck8mWaitDefault)
	}
	if slS3DbgAttenDeepDefault != 14 {
		t.Errorf("deep dbg_atten = %d, want 14", slS3DbgAttenDeepDefault)
	}
	if slS3RtcDbiasDeepSleep != 23 || slS3DigDbiasDeepSleep != 0 {
		t.Errorf("deep dbias = rtc %d dig %d", slS3RtcDbiasDeepSleep, slS3DigDbiasDeepSleep)
	}
	if slS3DbgAttenLightDefault != 5 || slS3DigDbiasLightSlp != 5 || slS3DbiasLight1V10 != 23 {
		t.Errorf("light atten/dbias = %d/%d/%d", slS3DbgAttenLightDefault, slS3DigDbiasLightSlp, slS3DbiasLight1V10)
	}
	if slS3UlpcpTouchStartWaitInSleep != 0xFF {
		t.Errorf("ULPCP_TOUCH_START_WAIT_IN_SLEEP = %#x, want 0xFF", slS3UlpcpTouchStartWaitInSleep)
	}
	if slS3PllBufWaitSlpCycles != 1 || slS3Ck8mWaitSlpCycles != 4 || slS3XtlBufWaitSlpUs != 250 {
		t.Errorf("light waits = %d/%d/%d", slS3PllBufWaitSlpCycles, slS3Ck8mWaitSlpCycles, slS3XtlBufWaitSlpUs)
	}
	if slS3DgVddDrvBSlpDefault != 254 {
		t.Errorf("DG_VDD_DRV_B_SLP default = %d, want 254", slS3DgVddDrvBSlpDefault)
	}
	if slS3SlowHzNominal != 136000 {
		t.Errorf("RC_SLOW nominal = %d, want 136000", slS3SlowHzNominal)
	}
}

func TestS3Triggers(t *testing.T) {
	if slS3TrigGPIO != 1<<2 || slS3TrigTimer != 1<<3 || slS3TrigWiFi != 1<<5 ||
		slS3TrigUART0 != 1<<6 || slS3TrigUART1 != 1<<7 || slS3TrigTouch != 1<<8 ||
		slS3TrigBT != 1<<10 {
		t.Errorf("trigger bits: gpio %#x timer %#x wifi %#x uart0 %#x uart1 %#x touch %#x bt %#x",
			slS3TrigGPIO, slS3TrigTimer, slS3TrigWiFi, slS3TrigUART0, slS3TrigUART1,
			slS3TrigTouch, slS3TrigBT)
	}
	if slS3WakeupCauseMsk != 0x1FFFF {
		t.Errorf("WAKEUP_CAUSE mask = %#x", slS3WakeupCauseMsk)
	}
	wantDeep := uint32(CauseTimer | CauseGPIO)
	if s3DeepCauseMask != wantDeep {
		t.Errorf("deep cause mask = %#x, want %#x", s3DeepCauseMask, wantDeep)
	}
	wantLight := uint32(CauseTimer | CauseGPIO | CauseUART0 | CauseUART1 | CauseWiFi | CauseBLE)
	if s3LightCauseMask != wantLight {
		t.Errorf("light cause mask = %#x, want %#x", s3LightCauseMask, wantLight)
	}
	if s3DeepCauseMask&^s3LightCauseMask != 0 {
		t.Errorf("deep mask %#x not a subset of light mask %#x", s3DeepCauseMask, s3LightCauseMask)
	}
}

func TestS3WakeupCause(t *testing.T) {
	cases := []struct {
		raw  uint32
		want uint32
	}{
		{0, 0},
		{slS3TrigTimer, uint32(CauseTimer)},
		{slS3TrigGPIO, uint32(CauseGPIO)},
		{slS3TrigUART0, uint32(CauseUART0)},
		{slS3TrigUART1, uint32(CauseUART1)},
		{slS3TrigWiFi, uint32(CauseWiFi)},
		{slS3TrigBT, uint32(CauseBLE)},
		{slS3TrigTouch, uint32(CauseTouch)},
		{slS3TrigTimer | slS3TrigGPIO, uint32(CauseTimer | CauseGPIO)},
		{slS3TrigUART0 | slS3TrigUART1, uint32(CauseUART0 | CauseUART1)},
		{0xFFFF, uint32(CauseTimer | CauseGPIO | CauseUART0 | CauseUART1 | CauseWiFi | CauseBLE | CauseTouch)},
		{0xFFFFFFFF, uint32(CauseTimer | CauseGPIO | CauseUART0 | CauseUART1 | CauseWiFi | CauseBLE | CauseTouch)},
	}
	for _, c := range cases {
		if got := s3WakeupCause(c.raw); got != c.want {
			t.Errorf("s3WakeupCause(%#x) = %#x, want %#x", c.raw, got, c.want)
		}
	}
}

func TestS3WakeupOpt(t *testing.T) {
	cases := []struct {
		mask uint32
		want uint32
	}{
		{0, 0},
		{uint32(CauseTimer), slS3TrigTimer},
		{uint32(CauseGPIO), slS3TrigGPIO},
		{uint32(CauseUART0), slS3TrigUART0},
		{uint32(CauseUART1), slS3TrigUART1},
		{uint32(CauseWiFi), slS3TrigWiFi},
		{uint32(CauseBLE), slS3TrigBT},
		{uint32(CauseTouch), 0},
		{uint32(CauseUSB), 0},
		{uint32(CauseLPCore), 0},
		{uint32(CauseTimer | CauseGPIO), slS3TrigTimer | slS3TrigGPIO},
		{s3LightCauseMask, slS3TrigTimer | slS3TrigGPIO | slS3TrigUART0 | slS3TrigUART1 | slS3TrigWiFi | slS3TrigBT},
	}
	for _, c := range cases {
		if got := s3WakeupOpt(c.mask); got != c.want {
			t.Errorf("s3WakeupOpt(%#x) = %#x, want %#x", c.mask, got, c.want)
		}
	}
	for _, c := range []Cause{CauseTimer, CauseGPIO, CauseUART0, CauseUART1, CauseWiFi, CauseBLE} {
		if got := s3WakeupCause(s3WakeupOpt(uint32(c))); got != uint32(c) {
			t.Errorf("round trip %#x: got %#x", uint32(c), got)
		}
	}
}

func TestS3UartRegs(t *testing.T) {
	if slS3UartIntClrOff != 0x10 || slS3UartSleepConfOff != 0x38 {
		t.Errorf("UART offsets = %#x/%#x", slS3UartIntClrOff, slS3UartSleepConfOff)
	}
	if slS3UartActiveThreshMsk != 0x3FF || slS3UartIntWakeup != 1<<19 {
		t.Errorf("UART fields = %#x/%#x", slS3UartActiveThreshMsk, slS3UartIntWakeup)
	}
	if slS3UartNum != 2 {
		t.Errorf("slS3UartNum = %d, want 2", slS3UartNum)
	}
	if got := s3UartBase(0); got != slS3Uart0Base {
		t.Errorf("s3UartBase(0) = %#x", got)
	}
	if got := s3UartBase(1); got != slS3Uart1Base {
		t.Errorf("s3UartBase(1) = %#x", got)
	}
	if got := s3UartBase(7); got != slS3Uart0Base {
		t.Errorf("s3UartBase(7) = %#x, want UART0 base", got)
	}
	if got := uartActiveThresh(3); got != 0 {
		t.Errorf("uartActiveThresh(3) = %d, want 0", got)
	}
	if got := uartActiveThresh(0x3FF); got != 0x3FF-MinUARTThreshold {
		t.Errorf("uartActiveThresh(0x3FF) = %d", got)
	}
}

func TestS3RtcioRegs(t *testing.T) {
	if slS3RtcioStatusW1tcOff != 0x20 || slS3RtcioPin0Off != 0x28 || slS3RtcioPad0Off != 0x84 {
		t.Errorf("RTCIO offsets = %#x/%#x/%#x", slS3RtcioStatusW1tcOff, slS3RtcioPin0Off, slS3RtcioPad0Off)
	}
	if slS3RtcioStatusShift != 10 || slS3RtcioStatusMsk != 0x3FFFFF {
		t.Errorf("RTCIO status = shift %d mask %#x", slS3RtcioStatusShift, slS3RtcioStatusMsk)
	}
	if slS3RtcioStatusMsk<<slS3RtcioStatusShift != 0xFFFFFC00 {
		t.Errorf("RTCIO status bits = %#x, want 0xFFFFFC00", slS3RtcioStatusMsk<<slS3RtcioStatusShift)
	}
	if slS3RtcioWakeupEn != 1<<10 || slS3RtcioIntTypeSh != 7 || slS3RtcioIntTypeMsk != 7 {
		t.Errorf("RTCIO pin fields = %#x/%d/%#x", slS3RtcioWakeupEn, slS3RtcioIntTypeSh, slS3RtcioIntTypeMsk)
	}
	if slS3RtcioIntLow != 4 || slS3RtcioIntHigh != 5 {
		t.Errorf("RTCIO level types = %d/%d, want 4/5", slS3RtcioIntLow, slS3RtcioIntHigh)
	}
	if slS3RtcioPadStride != 4 {
		t.Errorf("pad stride = %d, want 4", slS3RtcioPadStride)
	}
	if slS3PadMuxSel != 1<<19 || slS3PadFunSelSh != 17 || slS3PadFunSelMsk != 3<<17 ||
		slS3PadFunIe != 1<<13 || slS3PadRue != 1<<27 || slS3PadRde != 1<<28 {
		t.Errorf("pad fields = %#x/%d/%#x/%#x/%#x/%#x",
			slS3PadMuxSel, slS3PadFunSelSh, slS3PadFunSelMsk, slS3PadFunIe, slS3PadRue, slS3PadRde)
	}
	if got := slS3RtcioPad0Off + uintptr(slS3MaxWakeupPin)*slS3RtcioPadStride; got != 0xD8 {
		t.Errorf("pad 21 offset = %#x, want 0xD8", got)
	}
	if got := slS3RtcioPin0Off + uintptr(slS3MaxWakeupPin)*4; got != 0x7C {
		t.Errorf("pin 21 offset = %#x, want 0x7C", got)
	}
	if slS3GpioWakeableMask != 0x3FFFFF || slS3MaxWakeupPin != 21 {
		t.Errorf("wakeable mask/max pin = %#x/%d", slS3GpioWakeableMask, slS3MaxWakeupPin)
	}
	if slS3PadHoldOff != 0xD8 {
		t.Errorf("PAD_HOLD offset = %#x, want 0xD8", slS3PadHoldOff)
	}
	if slS3ExtWakeup1SelMsk != 0x3FFFFF || slS3ExtWakeup1StatusClr != 1<<22 {
		t.Errorf("EXT_WAKEUP1 fields = %#x/%#x", slS3ExtWakeup1SelMsk, slS3ExtWakeup1StatusClr)
	}
}

func TestS3Regi2cConsts(t *testing.T) {
	if slS3BbpllStopForceHigh != 1<<2 || slS3BbpllStopForceLow != 1<<3 || slS3BbpllCalDone != 1<<24 {
		t.Errorf("BBPLL cal bits = %#x/%#x/%#x", slS3BbpllStopForceHigh, slS3BbpllStopForceLow, slS3BbpllCalDone)
	}
	if slS3AnaConfigBbpll != 1<<17 {
		t.Errorf("ANA_CONFIG.I2C_BBPLL_M = %#x, want 1<<17", slS3AnaConfigBbpll)
	}
	if slS3I2cDigReg != 0x6D || slS3DigRegHostID != 1 ||
		slS3DigRegRtcDregSleep != 5 || slS3DigRegDigDregSleep != 7 {
		t.Errorf("I2C_DIG_REG = %#x host %d/%d/%d",
			slS3I2cDigReg, slS3DigRegHostID, slS3DigRegRtcDregSleep, slS3DigRegDigDregSleep)
	}
	if slS3Options0BbI2cForcePd != 1<<6 || slS3Options0BbpllI2cForcePd != 1<<8 || slS3Options0BbpllForcePd != 1<<10 {
		t.Errorf("OPTIONS0 BBPLL PD bits = %#x/%#x/%#x",
			slS3Options0BbI2cForcePd, slS3Options0BbpllI2cForcePd, slS3Options0BbpllForcePd)
	}
	if slS3PwcForceNoIso != 1<<5 || slS3PwcForceIso != 1<<4 || slS3PwcForcePd != 1<<18 {
		t.Errorf("PWC force bits = %#x/%#x/%#x", slS3PwcForceNoIso, slS3PwcForceIso, slS3PwcForcePd)
	}
}

func TestS3LightKeepXtal(t *testing.T) {
	if s3LightKeepXtal(false) {
		t.Error("s3LightKeepXtal(false) = true, want false")
	}
	if !s3LightKeepXtal(true) {
		t.Error("s3LightKeepXtal(true) = false, want true")
	}
}
