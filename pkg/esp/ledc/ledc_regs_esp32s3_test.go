//go:build esp32s3

// Host checks for the S3 LEDC register table. The file carries only the
// chip tag, so a hosted `go test -tags esp32s3` compiles it.
package ledc

import "testing"

func TestRegisters(t *testing.T) {
	if ledcBase != 0x60019000 {
		t.Fatalf("ledcBase = 0x%X", ledcBase)
	}
	if ledcChStride != 0x14 || ledcTimerBase != 0xA0 || ledcTimerStride != 0x08 {
		t.Fatalf("strides drifted: ch=%d timerBase=0x%X timerStride=%d", ledcChStride, ledcTimerBase, ledcTimerStride)
	}
	if ledcRegChConf0 != 0 || ledcRegChHpnt != 4 || ledcRegChDuty != 8 || ledcRegChConf1 != 0xC || ledcRegChDutyR != 0x10 {
		t.Fatal("channel register offsets drifted")
	}
	if ledcRegConf != 0xD0 {
		t.Fatalf("LEDC_CONF = 0x%X, want 0xD0", ledcRegConf)
	}
	if sysPeripClkEn0 != 0x18 || sysPeripRstEn0 != 0x20 || sysLedcClkEn != 1<<11 || sysLedcRst != 1<<11 {
		t.Fatal("SYSTEM LEDC clock/reset facts drifted")
	}
	if ledcClkSelXtal != 3 || ledcClkSelMsk != 3 {
		t.Fatal("LEDC_CONF clock select encoding drifted")
	}
	if ledcTmrClkDivSh != 4 || ledcTmrClkDivMsk != 0x3FFFF<<4 || ledcTmrDutyResMsk != 0xF {
		t.Fatal("timer CONF field positions drifted")
	}
	if ledcTmrPause != 1<<22 || ledcTmrRst != 1<<23 || ledcTmrParaUp != 1<<25 {
		t.Fatal("timer CONF control bits drifted")
	}
	if ledcChParaUp != 1<<4 || ledcChDutyStart != 1<<31 {
		t.Fatal("channel CONF update bits drifted")
	}
	if ledcSigOut0 != 73 {
		t.Fatalf("LEDC sig out base = %d, want 73", ledcSigOut0)
	}
	if gpioFuncOutSelOff != 0x554 || ioMuxFirstOffset != 0x04 || ioMuxMcuSelGpio != 1<<12 {
		t.Fatal("gpio matrix facts drifted")
	}
	if ledcMaxResolution != 14 {
		t.Fatalf("ledcMaxResolution = %d, want 14", ledcMaxResolution)
	}
	if ledcPinCount != 49 || ledcPinGapMask != uint64(1)<<22|uint64(1)<<23|uint64(1)<<24|uint64(1)<<25 {
		t.Fatal("pin range drifted")
	}
}
