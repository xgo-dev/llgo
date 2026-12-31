//go:build esp32s31

// Host checks for the S31 LP core register table (the file carries only
// the chip tag, so a hosted `go test -tags esp32s31` compiles it). Every
// expected value is cross-checked against the IDF headers cited in
// lpcore_regs_esp32s31.go.
package lpcore

import "testing"

func TestLPCoreRegisterBases(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"LP RAM", lpRamBase, 0x2E000000},
		{"LP_SYS", lpSysBase, 0x20700000},
		{"PMU", pmuBase, 0x20704000},
		{"LP_PERICLKRST", lpPeriBase, 0x20710000},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s base = %#x, want %#x", c.name, c.got, c.want)
		}
	}
	if lpRamSize != 0x8000 || lpRamBase+uintptr(lpRamSize) != 0x2E008000 {
		t.Fatalf("LP RAM range = %#x..%#x", lpRamBase, lpRamBase+uintptr(lpRamSize))
	}
	if lpCoreResetVecOff != 0x80 {
		t.Fatalf("reset vector offset = %#x, want 0x80", lpCoreResetVecOff)
	}
	if got := uint32(lpRamBase + lpCoreResetVecOff); got != 0x2E000080 {
		t.Fatalf("boot address = %#x, want 0x2E000080", got)
	}
}

func TestLPCoreRegisterOffsets(t *testing.T) {
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"LP_CORE_BOOT_ADDR", lpSysBootAddrOff, 0x18},
		{"LP_STORE9", lpSysStore9Off, 0x50},
		{"CPU_CTRL", lpPeriCpuCtrlOff, 0x04},
		{"INTR_CTRL", lpPeriIntrCtrlOff, 0x28},
		{"CPU", lpPeriCpuOff, 0x44},
		{"LP_CPU_PWR0", pmuLpCpuPwr0Off, 0x1ac},
		{"LP_CPU_PWR1", pmuLpCpuPwr1Off, 0x1b0},
		{"LP_CPU_PWR2", pmuLpCpuPwr2Off, 0x1b4},
		{"HP_LP_CPU_COMM", pmuHpLpCpuCommOff, 0x1b8},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s offset = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

func TestLPCoreRegisterFields(t *testing.T) {
	checks := []struct {
		name string
		got  uint32
		want uint32
	}{
		{"lp_core_clk_force_on", lpCoreClkForceOn, 1 << 30},
		{"lp_core_rst_en", lpCoreRstEn, 1 << 31},
		{"lp_intr_clk_en", lpIntrClkEn, 1 << 30},
		{"lp_intr_rst_en", lpIntrRstEn, 1 << 31},
		{"lpcore_dbgm_unavailable", lpCoreDbgmUnavail, 1 << 31},
		{"slp_stall_en", pmuLpSlpStallEn, 1 << 29},
		{"slp_reset_en", pmuLpSlpResetEn, 1 << 30},
		{"sleep_req", pmuLpSleepReq, 1 << 31},
		{"lp_trigger_hp", pmuLpTriggerHp, 1 << 30},
		{"hp_trigger_lp", pmuHpTriggerLp, 1 << 31},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Fatalf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}
