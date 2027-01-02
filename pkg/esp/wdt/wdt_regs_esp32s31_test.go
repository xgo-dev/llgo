//go:build esp32s31

// Host checks for the ESP32-S31 watchdog clock helper and the shared
// encoding / Enable surface. The MMIO write itself is not reachable on a host
// build; the read-modify-write arithmetic is factored into encodeTimerGrpCtrl
// so it can be pinned here against the IDF field positions.
package wdt

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// TestWDTTableS31 pins the S31 TIMG0 base, the HP_SYS_CLKRST timer-group
// control word and the XTAL clock facts (reg_base.h:71,79;
// hp_sys_clkrst_reg.h:2800).
func TestWDTTableS31(t *testing.T) {
	if timg0Base != 0x20580000 {
		t.Fatalf("timg0Base = %#x, want 0x20580000 (DR_REG_TIMERG0_BASE)", timg0Base)
	}
	if hpClkrstTimerGrp0Ctrl0 != 0x20587114 {
		t.Fatalf("hpClkrstTimerGrp0Ctrl0 = %#x, want 0x20587114", hpClkrstTimerGrp0Ctrl0)
	}
	if wdtSrcSelMask != 3<<9 || wdtClkEnBit != 1<<11 {
		t.Fatalf("TIMERGRP0_CTRL0 fields drifted: src mask %#x clk_en %#x", wdtSrcSelMask, wdtClkEnBit)
	}
	if wdtClockFlags != 0 {
		t.Fatalf("wdtClockFlags = %#x, want 0 (no USE_XTAL bit on the S31 TIMG)", wdtClockFlags)
	}
	if wdtPrescaleChip != 20_000 {
		t.Fatalf("wdtPrescaleChip = %d, want 20000 (40 MHz / 20000 = 2 kHz)", wdtPrescaleChip)
	}
	if wdtPrescale40MHz != 20_000 {
		t.Fatalf("wdtPrescale40MHz = %d, want 20000", wdtPrescale40MHz)
	}
	if wdtTicksPerMs != 2 {
		t.Fatalf("wdtTicksPerMs = %d, want 2 (0.5 ms per tick)", wdtTicksPerMs)
	}
}

// TestEncodeTimerGrpCtrlS31 pins the read-modify-write bit arithmetic:
// clear TIMERGRP0_WDT_SRC_SEL [10:9], set TIMERGRP0_WDT_CLK_EN bit 11, keep
// every other bit untouched.
func TestEncodeTimerGrpCtrlS31(t *testing.T) {
	for _, tc := range []struct {
		in, want uint32
	}{
		{0x0, 0x800},
		{0x600, 0x800},           // source bits already set
		{0xFFFFF7FF, 0xFFFFF9FF}, // clk_en clear, source set
		{0xA5A5A5A5, 0xA5A5A9A5}, // unrelated bits preserved
		{0x00000A05, 0x00000805}, // low bits preserved
	} {
		if got := encodeTimerGrpCtrl(tc.in); got != tc.want {
			t.Fatalf("encodeTimerGrpCtrl(%#x) = %#x, want %#x", tc.in, got, tc.want)
		}
	}
}

// TestWDTEnableSuccessS31 substitutes the host hwEnable binding and checks
// the success path: the timeout is passed through and Enable returns nil at
// both bounds. A non-zero code is surfaced as a coded esperr error.
func TestWDTEnableSuccessS31(t *testing.T) {
	orig := hwEnable
	t.Cleanup(func() { hwEnable = orig })

	var seen uint32
	hwEnable = func(timeoutMs uint32) int32 {
		seen = timeoutMs
		return 0
	}
	for _, ms := range []uint32{MinTimeoutMs, 5000, MaxTimeoutMs} {
		if err := Enable(ms); err != nil {
			t.Fatalf("Enable(%d) with successful backend = %v, want nil", ms, err)
		}
		if seen != ms {
			t.Fatalf("backend saw timeout %d, want %d", seen, ms)
		}
	}

	hwEnable = func(uint32) int32 { return 0x7F01 }
	if err := Enable(5000); esperr.Code(err) != 0x7F01 {
		t.Fatalf("Enable with failing backend = %v (code %#x), want coded 0x7F01", err, esperr.Code(err))
	}
}
