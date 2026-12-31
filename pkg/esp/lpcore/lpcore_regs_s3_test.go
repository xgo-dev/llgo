//go:build esp32s3

// Host checks for the S3 ULP-RISC-V register table (the file carries only
// the chip tag, so a hosted `go test -tags esp32s3` compiles it). Every
// expected value is cross-checked against the IDF headers cited in
// lpcore_regs_esp32s3.go.
package lpcore

import "testing"

func TestLPCoreS3RegisterBases(t *testing.T) {
	if lpRamBase != 0x50000000 {
		t.Fatalf("lpRamBase = %#x, want 0x50000000", lpRamBase)
	}
	if lpRamSize != 0x2000 || lpRamBase+uintptr(lpRamSize) != 0x50002000 {
		t.Fatalf("LP RAM range = %#x..%#x", lpRamBase, lpRamBase+uintptr(lpRamSize))
	}
	if rtcCntlBase != 0x60008000 {
		t.Fatalf("rtcCntlBase = %#x, want 0x60008000", rtcCntlBase)
	}
}

func TestLPCoreS3RegisterOffsets(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"RTC_CNTL_INT_CLR", rtcCntlIntClrOff, 0x4C},
		{"RTC_CNTL_ULP_CP_TIMER", rtcCntlUlpCpTimerOff, 0xFC},
		{"RTC_CNTL_ULP_CP_CTRL", rtcCntlUlpCpCtrlOff, 0x100},
		{"RTC_CNTL_COCPU_CTRL", rtcCntlCoCpuCtrlOff, 0x104},
		{"RTC_CNTL_ULP_CP_TIMER_1", rtcCntlUlpCpTimer1Off, 0x134},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s offset = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

func TestLPCoreS3RegisterFields(t *testing.T) {
	checks := []struct {
		name string
		got  uint32
		want uint32
	}{
		{"COCPU_CLK_FO", rtcCoCpuClkFO, 1 << 0},
		{"COCPU_SHUT", rtcCoCpuShut, 1 << 13},
		{"COCPU_SHUT_RESET_EN", rtcCoCpuShutResetEn, 1 << 22},
		{"COCPU_SEL", rtcCoCpuSel, 1 << 23},
		{"COCPU_DONE_FORCE", rtcCoCpuDoneForce, 1 << 24},
		{"COCPU_DONE", rtcCoCpuDone, 1 << 25},
		{"COCPU_CLKGATE_EN", rtcCoCpuClkgateEn, 1 << 27},
		{"ULP_CP_GPIO_WAKEUP_ENA", rtcUlpCpGpioWakeupEna, 1 << 29},
		{"ULP_CP_SLP_TIMER_EN", rtcUlpCpSlpTimerEn, 1 << 31},
		{"ULP_CP_FORCE_START_TOP", rtcUlpCpForceStartTop, 1 << 30},
		{"ULP_CP_INT_CLR", rtcUlpCpIntClr, 1 << 5},
		{"COCPU_INT_CLR", rtcCoCpuIntClr, 1 << 13},
		{"COCPU_TRAP_INT_CLR", rtcCoCpuTrapIntClr, 1 << 17},
		{"SLP_CYCLE shift", rtcUlpCpSlpCycleSh, 8},
		{"SLP_CYCLE mask", rtcUlpCpSlpCycleMsk, 0xFFFFFF << 8},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}
