//go:build esp32s31

// Host checks for the ESP32-S31 LEDC register table and chip helpers. The
// helpers take an injectable ledcReg window, bound here to a fake word map;
// expected words come from the IDF v6.1.1 register/field definitions cited
// in ledc_regs_esp32s31.go.
package ledc

import (
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// fakeLedcRegsS31 records access order as well as contents so reset pulses
// and write sequences can be checked.
type fakeLedcRegsS31 struct {
	words map[uintptr]uint32
	ops   []string
}

func newFakeLedcRegsS31(init map[uintptr]uint32) *fakeLedcRegsS31 {
	f := &fakeLedcRegsS31{words: map[uintptr]uint32{}}
	for k, v := range init {
		f.words[k] = v
	}
	return f
}

func (f *fakeLedcRegsS31) read(addr uintptr) uint32 { return f.words[addr] }
func (f *fakeLedcRegsS31) write(addr uintptr, v uint32) {
	f.ops = append(f.ops, "write")
	f.words[addr] = v
}
func (f *fakeLedcRegsS31) set(addr uintptr, mask uint32) {
	f.ops = append(f.ops, "set")
	f.words[addr] |= mask
}
func (f *fakeLedcRegsS31) clear(addr uintptr, mask uint32) {
	f.ops = append(f.ops, "clear")
	f.words[addr] &= ^mask
}

// TestLEDCS31Table pins the LEDC0 window, timer/channel layout, gamma
// register offsets and the HP clock/memory control facts.
func TestLEDCS31Table(t *testing.T) {
	if ledcBase != 0x20392000 {
		t.Fatalf("ledcBase = %#x, want 0x20392000", ledcBase)
	}
	if ledcChStride != 0x14 || ledcTimerBase != 0xA0 || ledcTimerStride != 0x08 {
		t.Fatalf("strides drifted: ch %#x timer base %#x stride %#x", ledcChStride, ledcTimerBase, ledcTimerStride)
	}
	if ledcRegChConf0 != 0x00 || ledcRegChHpnt != 0x04 || ledcRegChDuty != 0x08 ||
		ledcRegChConf1 != 0x0C || ledcRegChDutyR != 0x10 {
		t.Fatal("channel register offsets drifted")
	}
	if ledcRegGammaConf != 0x100 || ledcRegConf != 0x170 ||
		ledcRegChPwrUp != 0x174 || ledcRegTmrPwrUp != 0x178 || ledcGammaRanges != 0x400 {
		t.Fatal("common/gamma register offsets drifted")
	}
	if hpClkrstBase != 0x20587000 || hpClkrstLedcCtrl0 != 0x148 {
		t.Fatalf("LEDC clkrst word drifted: %#x+%#x", hpClkrstBase, hpClkrstLedcCtrl0)
	}
	if hpSysBase != 0x20586000 || hpLedcMemLpCtrl != 0x208 {
		t.Fatalf("LEDC LP memory word drifted: %#x+%#x", hpSysBase, hpLedcMemLpCtrl)
	}
	if ledcChannelCount != 8 || ledcPinCount != 62 || ledcMaxResolution != 20 {
		t.Fatalf("LEDC caps drifted: ch %d pins %d res %d (soc_caps.h:273-277)",
			ledcChannelCount, ledcPinCount, ledcMaxResolution)
	}
	if ledcSigOut0 != 126 {
		t.Fatalf("ledcSigOut0 = %d, want 126 (gpio_sig_map.h:263)", ledcSigOut0)
	}
}

// TestLEDCS31Clock fills both control words with stale bits and checks the
// bring-up sequence: APB gate, reset pulse (set then clear), XTAL source
// select (bits 4:3 cleared), core clock on, then the LP.memory force-on and
// lp_en clear in HP_SYSTEM.
func TestLEDCS31Clock(t *testing.T) {
	ctrl := hpClkrstBase + hpClkrstLedcCtrl0
	mem := hpSysBase + hpLedcMemLpCtrl
	r := newFakeLedcRegsS31(map[uintptr]uint32{ctrl: 0x18, mem: 0x17})
	bmChipEnableClock(r)
	if got := r.words[ctrl]; got != 0x21 {
		t.Fatalf("LEDC_CTRL0 = %#x, want 0x21 (apb on, rst low, src=XTAL, clk_en)", got)
	}
	if got := r.words[mem]; got != 0x1B {
		t.Fatalf("LEDC0_MEM_LP_CTRL = %#x, want 0x1B (force_ctrl set, lp_en clear, other bits kept)", got)
	}
	wantOps := []string{"set", "set", "clear", "clear", "set", "set", "clear"}
	if len(r.ops) != len(wantOps) {
		t.Fatalf("ops = %v, want %v", r.ops, wantOps)
	}
	for i, op := range wantOps {
		if r.ops[i] != op {
			t.Fatalf("ops = %v, want %v", r.ops, wantOps)
		}
	}
}

// TestLEDCS31PowerUp pins the per-timer and per-channel power-up bits: each
// helper sets only bit index and each channel/timer uses the right word.
func TestLEDCS31PowerUp(t *testing.T) {
	tm := ledcBase + ledcRegTmrPwrUp
	ch := ledcBase + ledcRegChPwrUp
	for idx := int32(0); idx < 8; idx++ {
		r := newFakeLedcRegsS31(nil)
		bmChipPowerUpTimer(r, idx)
		if got := r.words[tm]; got != 1<<uint(idx) {
			t.Fatalf("PowerUpTimer(%d) wrote %#x to TIMER_POWER_UP, want %#x", idx, got, uint32(1)<<uint(idx))
		}
		if len(r.words) != 1 {
			t.Fatalf("PowerUpTimer(%d) touched %d registers, want 1", idx, len(r.words))
		}
		r = newFakeLedcRegsS31(nil)
		bmChipPowerUpChannel(r, idx)
		if got := r.words[ch]; got != 1<<uint(idx) {
			t.Fatalf("PowerUpChannel(%d) wrote %#x to CH_POWER_UP, want %#x", idx, got, uint32(1)<<uint(idx))
		}
		if len(r.words) != 1 {
			t.Fatalf("PowerUpChannel(%d) touched %d registers, want 1", idx, len(r.words))
		}
	}

	// The helpers set bits on top of the shared word, leaving other channels
	// powered up.
	r := newFakeLedcRegsS31(map[uintptr]uint32{ch: 0x01, tm: 0x02})
	bmChipPowerUpTimer(r, 3)
	bmChipPowerUpChannel(r, 2)
	if got := r.words[ch]; got != 0x05 {
		t.Fatalf("CH_POWER_UP = %#x, want 0x05", got)
	}
	if got := r.words[tm]; got != 0x0A {
		t.Fatalf("TIMER_POWER_UP = %#x, want 0x0A", got)
	}
}

// TestLEDCS31ChannelPrep checks the direct-gamma duty image: range word 0
// is written with direct-gamma encoding (dir=1, cycle=1, scale=0, num=1),
// ranges 1..15 are zeroed, and GAMMA_CONF for the channel is set to 1.
func TestLEDCS31ChannelPrep(t *testing.T) {
	const ch = int32(2)
	gbase := ledcBase + ledcGammaRanges + uintptr(ch)*0x40
	r := newFakeLedcRegsS31(map[uintptr]uint32{
		gbase + 4:  0xDEADBEEF, // stale range 1
		gbase + 60: 0xDEADBEEF, // stale range 15
		gbase + 64: 0xCAFEBABE, // next channel's range 0 must stay untouched
		gbase - 4:  0x12345678, // previous channel's last range must stay untouched
		ledcBase + ledcRegGammaConf + uintptr(ch)*4: 0xFF,
	})
	bmChipChannelPrep(r, ledcBase, ch)

	if got := r.words[gbase]; got != ledcGammaDirect {
		t.Fatalf("range0 = %#x, want direct gamma %#x", got, ledcGammaDirect)
	}
	if ledcGammaDirect != 1|(1<<1)|(1<<21) {
		t.Fatalf("ledcGammaDirect = %#x, want dir=1 cycle=1 scale=0 num=1", ledcGammaDirect)
	}
	for i := uintptr(1); i < 16; i++ {
		if got := r.words[gbase+i*4]; got != 0 {
			t.Fatalf("range %d = %#x, want 0", i, got)
		}
	}
	if got := r.words[gbase+64]; got != 0xCAFEBABE {
		t.Fatalf("next channel's range0 = %#x, want untouched", got)
	}
	if got := r.words[gbase-4]; got != 0x12345678 {
		t.Fatalf("previous channel's range15 = %#x, want untouched", got)
	}
	if got := r.words[ledcBase+ledcRegGammaConf+uintptr(ch)*4]; got != 1 {
		t.Fatalf("GAMMA_CONF = %#x, want entry_num 1", got)
	}
	if len(r.ops) != 17 {
		t.Fatalf("ChannelPrep issued %d ops, want 17 (range0 + 15 zeros + conf)", len(r.ops))
	}
}

// TestLEDCS31SetDuty checks a duty update reasserts range 0 only.
func TestLEDCS31SetDuty(t *testing.T) {
	const ch = int32(5)
	gbase := ledcBase + ledcGammaRanges + uintptr(ch)*0x40
	r := newFakeLedcRegsS31(map[uintptr]uint32{gbase: 0, gbase + 4: 0x77})
	bmChipSetDuty(r, ledcBase, ch)
	if got := r.words[gbase]; got != ledcGammaDirect {
		t.Fatalf("range0 = %#x, want direct gamma %#x", got, ledcGammaDirect)
	}
	if got := r.words[gbase+4]; got != 0x77 {
		t.Fatalf("range1 = %#x, want untouched", got)
	}
	if len(r.ops) != 1 || r.ops[0] != "write" {
		t.Fatalf("SetDuty ops = %v, want one write", r.ops)
	}
}

// TestLEDCDutyBackendError checks the Duty error mapping when the backend's
// readDuty binding fails: the coded error is surfaced and no value returned.
func TestLEDCDutyBackendError(t *testing.T) {
	initSentinels()
	s_chanSet[3] = true
	orig := readDuty_
	readDuty_ = func(ch int32, out *uint32) int32 {
		_ = ch
		*out = 0
		return errUnsupported
	}
	t.Cleanup(func() {
		readDuty_ = orig
		s_chanSet[3] = false
	})
	v, err := Duty(3)
	if v != 0 || esperr.Code(err) != errUnsupported {
		t.Fatalf("Duty(3) = (%d,%v), want (0,errUnsupported)", v, err)
	}
}
