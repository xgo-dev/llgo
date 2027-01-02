//go:build esp32s31

// Host checks for the ESP32-S31 RMT register table and group bring-up. The
// bring-up body takes an injectable rmtReg window, bound here to a fake word
// map; expected words follow the IDF v6.1.1 field definitions cited in
// rmt_regs_esp32s31.go.
package rmt

import "testing"

// fakeRmtRegS31 records access order as well as contents so reset pulses and
// write sequences can be checked.
type fakeRmtRegS31 struct {
	words map[uintptr]uint32
	ops   []string
}

func newFakeRmtRegS31(init map[uintptr]uint32) *fakeRmtRegS31 {
	f := &fakeRmtRegS31{words: map[uintptr]uint32{}}
	for k, v := range init {
		f.words[k] = v
	}
	return f
}

func (f *fakeRmtRegS31) read(addr uintptr) uint32 { return f.words[addr] }
func (f *fakeRmtRegS31) write(addr uintptr, v uint32) {
	f.ops = append(f.ops, "write")
	f.words[addr] = v
}
func (f *fakeRmtRegS31) set(addr uintptr, mask uint32) {
	f.ops = append(f.ops, "set")
	f.words[addr] |= mask
}
func (f *fakeRmtRegS31) clear(addr uintptr, mask uint32) {
	f.ops = append(f.ops, "clear")
	f.words[addr] &= ^mask
}

// TestRMTTableS31 pins the RMT base, memory base, register offsets and the
// HP clock/memory control words (reg_base.h, rmt_reg.h, hp_sys_clkrst_reg.h,
// hp_system_reg.h).
func TestRMTTableS31(t *testing.T) {
	if rmtBase != 0x20355000 || rmtMemBase != 0x20355800 {
		t.Fatalf("RMT bases drifted: %#x %#x", rmtBase, rmtMemBase)
	}
	if rmtRegTxConf0Base != 0x20 || rmtRegRxConf0Base != 0x30 || rmtRxConfStride != 0x08 {
		t.Fatalf("RMT channel layout drifted: %#x %#x %#x", rmtRegTxConf0Base, rmtRegRxConf0Base, rmtRxConfStride)
	}
	if rmtRegChStatus != 0x50 || rmtRegIntRaw != 0x70 || rmtRegIntClr != 0x7C ||
		rmtRegSysConf != 0xC0 || rmtRegRefCntRst != 0xC8 {
		t.Fatalf("RMT common offsets drifted: %#x %#x %#x %#x %#x",
			rmtRegChStatus, rmtRegIntRaw, rmtRegIntClr, rmtRegSysConf, rmtRegRefCntRst)
	}
	if hpClkrstBase != 0x20587000 || hpClkrstRmtCtrl != 0xBC {
		t.Fatalf("RMT clkrst word drifted: %#x+%#x", hpClkrstBase, hpClkrstRmtCtrl)
	}
	if hpSysBase != 0x20586000 || hpRmtMemLpCtrl != 0x204 {
		t.Fatalf("RMT mem LP word drifted: %#x+%#x", hpSysBase, hpRmtMemLpCtrl)
	}
	if rmtPinCount != 62 || rmtPinGapMask != (uint64(1)<<29|uint64(1)<<41) {
		t.Fatalf("pin map drifted: count %d gaps %#x", rmtPinCount, rmtPinGapMask)
	}
	if rmtRxIdleThres != 1000 || rmtSigIn0 != 246 || rmtSigOut0 != 246 {
		t.Fatalf("RMT signal/idle facts drifted: idle %d in %d out %d", rmtRxIdleThres, rmtSigIn0, rmtSigOut0)
	}
}

// TestRMTClkFieldsS31 pins the RMT_CTRL0 field positions
// (hp_sys_clkrst_reg.h:2018-2074): sys_clk_en b0, rst_en b1, clk_src_sel
// [4:3], clk_en b5, div_num [13:6], numerator [21:14], denominator [29:22].
func TestRMTClkFieldsS31(t *testing.T) {
	if hpRmtSysClkEn != 1<<0 || hpRmtRstEn != 1<<1 || hpRmtClkSrcMsk != 0x3<<3 || hpRmtClkEn != 1<<5 {
		t.Fatalf("RMT clkrst bits drifted: %#x %#x %#x %#x",
			hpRmtSysClkEn, hpRmtRstEn, hpRmtClkSrcMsk, hpRmtClkEn)
	}
	if hpRmtDivNumSh != 6 || hpRmtDivNumMsk != 0xFF<<6 ||
		hpRmtNumerSh != 14 || hpRmtNumerMsk != 0xFF<<14 ||
		hpRmtDenomSh != 22 || hpRmtDenomMsk != 0xFF<<22 {
		t.Fatal("RMT clkrst divider fields drifted")
	}
	if rmtSysApbFifoMask != 1<<0 || rmtSysMemClkForceOn != 1<<1 ||
		rmtSysMemForcePd != 1<<2 || rmtSysMemForcePu != 1<<3 || rmtSysClkEn != 1<<31 {
		t.Fatal("RMT SYS_CONF bits drifted")
	}
	if hpRmtMemLpEn != 1<<2 || hpRmtMemForceCtl != 1<<3 {
		t.Fatalf("RMT mem LP bits drifted: %#x %#x", hpRmtMemLpEn, hpRmtMemForceCtl)
	}
}

// TestRMTGroupInitS31 drives bmChipInitGroupReg through a fake window and
// checks the full sequence: memory LP control force-on / lp_en clear, group
// clock enable / reset pulse / divider programming (XTAL, /4 = 10 MHz), and
// SYS_CONF APB FIFO access with forced clocks. The stale-input case proves
// the program clears the source select, integral divider, numerator and
// denominator fields while keeping unrelated bits.
func TestRMTGroupInitS31(t *testing.T) {
	mem := hpSysBase + hpRmtMemLpCtrl
	ctrl := hpClkrstBase + hpClkrstRmtCtrl
	sys := rmtBase + rmtRegSysConf

	r := newFakeRmtRegS31(map[uintptr]uint32{
		mem:  0x17,       // lp_en b2 + unrelated bits 0,1,4
		ctrl: 0xFFFFFFFF, // stale fields everywhere
		sys:  0x104,      // mem_force_pd b2 + unrelated bit 8
	})
	bmChipInitGroupReg(r)

	if got := r.words[mem]; got != 0x1B {
		t.Fatalf("RMT_MEM_LP_CTRL = %#x, want 0x1B (force_ctrl set, lp_en clear, other bits kept)", got)
	}
	// ctrl: clk_src_sel [4:3] cleared (XTAL), div_num [13:6] = 3 (/4),
	// numerator [21:14] = 0, denominator [29:22] = 1, clk_en b5 set,
	// sys_clk_en b0 left set, rst_en b1 cleared by the reset pulse; all
	// bits outside those fields stay 1.
	if got := r.words[ctrl]; got != 0xC04000E5 {
		t.Fatalf("RMT_CTRL0 = %#x, want 0xC04000E5", got)
	}
	if got := r.words[sys]; got != 0x8000010B {
		t.Fatalf("RMT_SYS_CONF = %#x, want 0x8000010B (apb fifo, mem clk force, pu, clk_en; pd clear, bit 8 kept)", got)
	}
	wantOps := []string{"set", "clear", "set", "set", "clear", "write", "write"}
	if len(r.ops) != len(wantOps) {
		t.Fatalf("ops = %v, want %v", r.ops, wantOps)
	}
	for i, op := range wantOps {
		if r.ops[i] != op {
			t.Fatalf("ops = %v, want %v", r.ops, wantOps)
		}
	}
}

// TestRMTGroupInitS31Clean checks the exact final control words when every
// register starts cleared.
func TestRMTGroupInitS31Clean(t *testing.T) {
	mem := hpSysBase + hpRmtMemLpCtrl
	ctrl := hpClkrstBase + hpClkrstRmtCtrl
	sys := rmtBase + rmtRegSysConf
	r := newFakeRmtRegS31(nil)
	bmChipInitGroupReg(r)

	if got := r.words[mem]; got != 0x08 {
		t.Fatalf("RMT_MEM_LP_CTRL = %#x, want 0x08 (force_ctrl only)", got)
	}
	// sys_clk_en b0 stays set, reset pulse leaves rst_en b1 clear,
	// clk_en b5 | div_num 3<<6 | denominator 1<<22.
	if got := r.words[ctrl]; got != 0x004000E1 {
		t.Fatalf("RMT_CTRL0 = %#x, want 0x004000E1", got)
	}
	if got := r.words[sys]; got != 0x8000000B {
		t.Fatalf("RMT_SYS_CONF = %#x, want 0x8000000B", got)
	}
}

func TestRXMemoryWindow(t *testing.T) {
	if got, want := bmRmtRxMemBase(int32(RX0)), rmtMemBase+4*MaxSymbols*4; got != want {
		t.Fatalf("RX0 memory base = %#x, want %#x (hardware channel 4)", got, want)
	}
	if got, want := bmRmtRxMemBase(int32(RX3)), rmtMemBase+7*MaxSymbols*4; got != want {
		t.Fatalf("RX3 memory base = %#x, want %#x (hardware channel 7)", got, want)
	}
}
