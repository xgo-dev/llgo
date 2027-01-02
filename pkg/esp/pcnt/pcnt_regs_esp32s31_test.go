//go:build esp32s31

// Host checks for the ESP32-S31 PCNT register table and signal arithmetic.
// Every value is cross-checked against the IDF v6.1.1 headers cited in
// pcnt_regs_esp32s31.go.
package pcnt

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// TestPCNTTableS31 pins the two PCNT instance bases, the per-unit register
// strides and the HP_SYS_CLKRST clock-gate word.
func TestPCNTTableS31(t *testing.T) {
	if pcntBase0 != 0x20389000 || pcntBase1 != 0x2039D000 {
		t.Fatalf("PCNT bases drifted: %#x %#x", pcntBase0, pcntBase1)
	}
	if pcntUnitStride != 0x10 || pcntRegConf0 != 0x00 || pcntRegConf1 != 0x04 ||
		pcntRegConf2 != 0x08 || pcntRegConf3 != 0x0C {
		t.Fatalf("unit register layout drifted: stride %#x conf %#x/%#x/%#x/%#x",
			pcntUnitStride, pcntRegConf0, pcntRegConf1, pcntRegConf2, pcntRegConf3)
	}
	if pcntRegCntBase != 0x40 || pcntRegIntRaw != 0x50 || pcntRegIntClr != 0x5C ||
		pcntRegStatus != 0x60 || pcntRegCtrl != 0x70 {
		t.Fatalf("PCNT block offsets drifted: %#x %#x %#x %#x %#x",
			pcntRegCntBase, pcntRegIntRaw, pcntRegIntClr, pcntRegStatus, pcntRegCtrl)
	}
	if pcntUnitCount != 8 {
		t.Fatalf("pcntUnitCount = %d, want 8 (two instances of four units)", pcntUnitCount)
	}
	if hpClkrstBase != 0x20587000 || hpClkrstPcntCtrl != 0x138 {
		t.Fatalf("PCNT clkrst word drifted: base %#x off %#x", hpClkrstBase, hpClkrstPcntCtrl)
	}
	if hpPcntApbClkEn != 1<<0 || hpPcntRstEn != 1<<1 {
		t.Fatalf("PCNT clkrst bits drifted: %#x %#x", hpPcntApbClkEn, hpPcntRstEn)
	}
	if pcntCtrlClkEn != 1<<16 {
		t.Fatalf("pcntCtrlClkEn = %#x, want 1<<16", pcntCtrlClkEn)
	}
}

// TestPCNTSignalTableS31 pins the GPIO-matrix signal bases
// (gpio_sig_map.h): PCNT0 pulse/ctrl 141/149, PCNT1 204/72.
func TestPCNTSignalTableS31(t *testing.T) {
	if pcntSigPulseBase0 != 141 || pcntSigCtrlBase0 != 149 {
		t.Fatalf("PCNT0 signal bases drifted: %d %d", pcntSigPulseBase0, pcntSigCtrlBase0)
	}
	if pcntSigPulseBase1 != 204 || pcntSigCtrlBase1 != 72 {
		t.Fatalf("PCNT1 signal bases drifted: %d %d", pcntSigPulseBase1, pcntSigCtrlBase1)
	}
	if pcntPinCount != 62 || pcntPinGapMask != (uint64(1)<<29|uint64(1)<<41) {
		t.Fatalf("pad map drifted: count %d gaps %#x", pcntPinCount, pcntPinGapMask)
	}
}

// TestPCNTUnitBaseS31 maps units 0..3 to PCNT0 and 4..7 to PCNT1.
func TestPCNTUnitBaseS31(t *testing.T) {
	for unit := int32(0); unit < 8; unit++ {
		want := pcntBase0
		if unit >= 4 {
			want = pcntBase1
		}
		if got := bmChipUnitBase(unit); got != want {
			t.Fatalf("bmChipUnitBase(%d) = %#x, want %#x", unit, got, want)
		}
	}
}

// TestPCNTSigArithmeticS31 checks the signal indexing
// base + ch*4 + unit_in_group for all eight units and the first four
// channels, including the PCNT1 bases.
func TestPCNTSigArithmeticS31(t *testing.T) {
	for unit := int32(0); unit < 8; unit++ {
		group := unit / 4
		inGroup := uint32(unit % 4)
		pulseBase := uint32(141)
		ctrlBase := uint32(149)
		if group == 1 {
			pulseBase = 204
			ctrlBase = 72
		}
		for ch := int32(0); ch < 4; ch++ {
			wantPulse := pulseBase + uint32(ch)*4 + inGroup
			if got := bmPulseSig(unit, ch); got != wantPulse {
				t.Fatalf("bmPulseSig(%d,%d) = %d, want %d", unit, ch, got, wantPulse)
			}
			wantCtrl := ctrlBase + uint32(ch)*4 + inGroup
			if got := bmCtrlSig(unit, ch); got != wantCtrl {
				t.Fatalf("bmCtrlSig(%d,%d) = %d, want %d", unit, ch, got, wantCtrl)
			}
		}
	}
}

// TestPCNTDeinitBackendError checks the Deinit error propagation when the
// backend's teardown binding fails: the unit stays marked initialized and
// the driver code is surfaced as a coded esperr error.
func TestPCNTDeinitBackendError(t *testing.T) {
	initSentinels()
	s_unitInit[0] = true
	t.Cleanup(func() { s_unitInit[0] = false })
	if err := Deinit(0); esperr.Code(err) != errUnsupported {
		t.Fatalf("Deinit(0) = %v, want errUnsupported", err)
	}
	if !s_unitInit[0] {
		t.Fatal("failed Deinit must leave the unit marked initialized")
	}
}
