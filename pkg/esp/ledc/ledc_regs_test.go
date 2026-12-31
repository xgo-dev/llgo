//go:build esp32s31

// Host checks for the S31 LEDC register table. The file carries only the
// chip tag, so a hosted `go test -tags esp32s31` compiles it.
package ledc

import "testing"

func TestRegisters(t *testing.T) {
	if ledcBase != 0x20392000 {
		t.Fatalf("ledcBase = 0x%X", ledcBase)
	}
	if ledcChStride != 0x14 || ledcTimerBase != 0xA0 || ledcTimerStride != 0x08 {
		t.Fatalf("strides drifted: ch=%d timerBase=0x%X timerStride=%d", ledcChStride, ledcTimerBase, ledcTimerStride)
	}
	if ledcRegChConf0 != 0 || ledcRegChHpnt != 4 || ledcRegChDuty != 8 || ledcRegChConf1 != 0xC || ledcRegChDutyR != 0x10 {
		t.Fatal("channel register offsets drifted")
	}
	if ledcRegConf != 0x170 || ledcRegChPwrUp != 0x174 || ledcRegTmrPwrUp != 0x178 {
		t.Fatal("power-up register offsets drifted")
	}
	if hpClkrstLedcCtrl0 != 0x148 || hpLedcMemLpCtrl != 0x208 {
		t.Fatal("clock/memory control offsets drifted")
	}
	if ledcSigOut0 != 126 {
		t.Fatalf("LEDC0 sig out base = %d, want 126", ledcSigOut0)
	}
	if gpioFuncOutSelOff != 0xAF4 || ioMuxMcuSelGpio != 1<<12 {
		t.Fatal("gpio matrix facts drifted")
	}
	if ledcGammaDirect != 1|(1<<1)|(1<<21) {
		t.Fatalf("gamma direct image = 0x%X", ledcGammaDirect)
	}
}
