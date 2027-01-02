//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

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
		parkMHz:    40,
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

// orderedRegs records every register write in order in front of fakeRegs so
// tests can pin the sequence of accesses, not just the final word values.
type orderedRegs struct {
	*fakeRegs
	writes []uintptr
}

func (r *orderedRegs) write(addr uintptr, v uint32) {
	r.writes = append(r.writes, addr)
	r.fakeRegs.write(addr, v)
}

// fakeMspi is a scripted mspiSpeedSync: it records when the CPU clock switch
// asked it to enter and leave the low speed mode.
type fakeMspi struct {
	log    *[]string
	slowed bool
	cpuMHz uint32
}

func (m *fakeMspi) enterLowSpeed(reg regAccess, cpuMHz uint32) {
	*m.log = append(*m.log, "mspi-enter")
	m.slowed = true
	m.cpuMHz = cpuMHz
}

func (m *fakeMspi) exitLowSpeed(reg regAccess) {
	*m.log = append(*m.log, "mspi-exit")
	m.slowed = false
}

// logRegs appends a marker for every access so a test can interleave register
// accesses and mspiSpeedSync calls in one ordered log.
type logRegs struct {
	regAccess
	log *[]string
}

func (r logRegs) write(addr uintptr, v uint32) {
	*r.log = append(*r.log, "write")
	r.regAccess.write(addr, v)
}

// TestClockTreeMspiSyncOrder pins the MSPI speed-mode sync around the CPU
// clock park: the sync lowers the PSRAM speed before the tree is switched to
// the XTAL, and restores it only after the saved tree is committed (the IDF
// esp_clk_utils_mspi_speed_mode_sync_{before,after}_cpu_freq_switching order).
func TestClockTreeMspiSyncOrder(t *testing.T) {
	r := newFakeRegs(regUpdate)
	load320MHz(r)
	tree := testClockTree(regUpdate)
	var log []string
	m := &fakeMspi{log: &log}
	tree.mspi = m
	reg := logRegs{regAccess: r, log: &log}

	sel, div := tree.saveAndPark(reg)
	if !m.slowed {
		t.Fatal("saveAndPark did not run the MSPI low-speed sync")
	}
	if m.cpuMHz != tree.parkMHz {
		t.Fatalf("sync target CPU = %d MHz, want the park frequency %d", m.cpuMHz, tree.parkMHz)
	}
	// The sync entry is the first event, followed by the park's five tree
	// writes (select + four dividers) and its update pulse.
	if len(log) != 7 || log[0] != "mspi-enter" {
		t.Fatalf("park events = %v, want mspi-enter before the 5 tree writes and the update pulse", log)
	}
	for i := 1; i < len(log); i++ {
		if log[i] != "write" {
			t.Fatalf("park event %d = %q, want a register write", i, log[i])
		}
	}

	log = log[:0]
	tree.restore(reg, sel, div)
	if m.slowed {
		t.Fatal("restore did not undo the MSPI low-speed sync")
	}
	// The restore writes the select and four dividers (5) plus the update
	// pulse (1), then asks the sync to raise the speed again.
	if len(log) != 7 || log[len(log)-1] != "mspi-exit" {
		t.Fatalf("restore events = %v, want 6 writes then mspi-exit", log)
	}
	for i := 0; i < len(log)-1; i++ {
		if log[i] != "write" {
			t.Fatalf("restore event %d = %q, want a register write", i, log[i])
		}
	}
	if r.words[regSel] != 1 || r.words[regMemDiv] != 1 {
		t.Fatalf("restore lost the saved tree after the sync: sel=%d mem=%d",
			r.words[regSel], r.words[regMemDiv])
	}
}

// TestClockTreeRestoreTimeoutSkipsMspiExit pins the failure path: if the
// saved clock tree does not latch, the CPU may still be on the parked XTAL,
// so the PSRAM bus must stay at the safe low speed instead of being raised.
func TestClockTreeRestoreTimeoutSkipsMspiExit(t *testing.T) {
	r := newFakeRegs(regUpdate)
	load320MHz(r)
	tree := testClockTree(regUpdate)
	var log []string
	m := &fakeMspi{log: &log}
	tree.mspi = m
	sel, div := tree.saveAndPark(r)
	r.stuck = true
	log = log[:0]
	tree.restore(r, sel, div)
	if !m.slowed {
		t.Fatal("restore timeout raised the PSRAM speed while the CPU tree did not latch")
	}
	for _, ev := range log {
		if ev == "mspi-exit" {
			t.Fatalf("restore timeout events = %v, want no mspi-exit", log)
		}
	}
}

// TestClockTreeNoMspiSync keeps the nil-sync path: a tree without an MSPI
// speed mode still parks and restores exactly as before.
func TestClockTreeNoMspiSync(t *testing.T) {
	r := newFakeRegs(regUpdate)
	load320MHz(r)
	tree := testClockTree(regUpdate)
	sel, div := tree.saveAndPark(r)
	if r.words[regSel]&tree.selMask != 0 || sel != 1 || div != [4]uint32{0, 1, 2, 1} {
		t.Fatalf("nil-sync park changed the tree: sel=%#x div=%v", r.words[regSel], div)
	}
	tree.restore(r, sel, div)
	if r.words[regSel] != 1 || r.words[regSysDiv] != 2 {
		t.Fatalf("nil-sync restore = sel %d sys %d", r.words[regSel], r.words[regSysDiv])
	}
}
