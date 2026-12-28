package sleep

import "testing"

// fakeRegs is a plain word map standing in for the register window. The
// update register models the soc_clk_update handshake: a write of 1 reads
// back 1 until the fake latches it on the first read (or forever when stuck).
type fakeRegs struct {
	words      map[uintptr]uint32
	updateAddr uintptr
	stuck      bool
	updates    int
}

func newFakeRegs(updateAddr uintptr) *fakeRegs {
	return &fakeRegs{words: map[uintptr]uint32{}, updateAddr: updateAddr}
}

func (r *fakeRegs) read(addr uintptr) uint32 {
	if addr == r.updateAddr && r.words[addr]&1 != 0 {
		if !r.stuck {
			r.words[addr] &^= 1
		}
	}
	return r.words[addr]
}

func (r *fakeRegs) write(addr uintptr, v uint32) {
	if addr == r.updateAddr {
		r.updates++
	}
	r.words[addr] = v
}

func testClockTree(updateAddr uintptr) clockTree {
	return clockTree{
		selAddr:    regSel,
		selMask:    0x3,
		divAddr:    [4]uintptr{regCPUDiv, regMemDiv, regSysDiv, regAPBDiv},
		updateAddr: updateAddr,
		pollLimit:  4,
	}
}

const (
	regSel    = uintptr(0x20587000)
	regCPUDiv = regSel + 0x04
	regMemDiv = regSel + 0x08
	regSysDiv = regSel + 0x0c
	regAPBDiv = regSel + 0x10
	regUpdate = regSel + 0x14
)

// load320MHz loads the divider state of a 320 MHz CPLL clock tree
// (div_num = divider-1: cpu 0, mem 1, sys 2, apb 1).
func load320MHz(r *fakeRegs) {
	r.words[regSel] = 1
	r.words[regCPUDiv] = 0
	r.words[regMemDiv] = 1
	r.words[regSysDiv] = 2
	r.words[regAPBDiv] = 1
}

func TestClockTreeParkAndRestore(t *testing.T) {
	r := newFakeRegs(regUpdate)
	load320MHz(r)
	tree := testClockTree(regUpdate)

	sel, div := tree.saveAndPark(r)
	if sel != 1 {
		t.Fatalf("saveAndPark saved sel=%#x, want 1", sel)
	}
	if div != [4]uint32{0, 1, 2, 1} {
		t.Fatalf("saveAndPark saved div=%v, want [0 1 2 1]", div)
	}
	if r.words[regSel]&tree.selMask != 0 {
		t.Fatalf("park left sel=%#x, want XTAL (0)", r.words[regSel])
	}
	for i, addr := range tree.divAddr {
		if r.words[addr] != 0 {
			t.Fatalf("park left divider %d = %#x, want 0 (40 MHz XTAL)", i, r.words[addr])
		}
	}
	if r.updates != 1 || r.words[regUpdate]&1 != 0 {
		t.Fatalf("park update pulse: updates=%d update=%#x", r.updates, r.words[regUpdate])
	}

	tree.restore(r, sel, div)
	if r.words[regSel] != 1 {
		t.Fatalf("restore sel=%#x, want 1", r.words[regSel])
	}
	for i, want := range []uint32{0, 1, 2, 1} {
		if got := r.words[tree.divAddr[i]]; got != want {
			t.Fatalf("restore divider %d = %#x, want %#x", i, got, want)
		}
	}
	if r.updates != 2 || r.words[regUpdate]&1 != 0 {
		t.Fatalf("restore update pulse: updates=%d update=%#x", r.updates, r.words[regUpdate])
	}
}

func TestClockTreeUpdateTimeout(t *testing.T) {
	r := newFakeRegs(regUpdate)
	r.stuck = true
	tree := testClockTree(regUpdate)

	if tree.update(r) {
		t.Fatal("update reported success while soc_clk_update never cleared")
	}
	if r.words[regUpdate]&1 == 0 {
		t.Fatal("stuck update bit cleared")
	}
	if r.updates != 1 {
		t.Fatalf("update pulsed %d times, want 1", r.updates)
	}
}
