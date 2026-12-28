package sleep

// regAccess is the register window the S31 sleep flow drives. The baremetal
// backend binds it to the volatile mmio accessors; host tests bind a plain
// word map.
type regAccess interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
}

// clockTree locates the HP_SYS_CLKRST CPU clock tree registers: the root
// clock select, the four dividers and the bus-update handshake.
type clockTree struct {
	selAddr    uintptr
	selMask    uint32
	divAddr    [4]uintptr // cpu, mem, sys, apb
	updateAddr uintptr
	pollLimit  int
}

// saveAndPark records the tree state and parks the tree on the XTAL source
// with all four dividers at 1 (40 MHz) while the chip sleeps. The PMU brings
// the CPU back on the XTAL after a light sleep, so the tree must be a valid
// XTAL configuration both at sleep entry and through the first instructions
// after wake; restore puts the saved source and dividers back.
func (t clockTree) saveAndPark(reg regAccess) (sel uint32, div [4]uint32) {
	sel = reg.read(t.selAddr)
	for i := range t.divAddr {
		div[i] = reg.read(t.divAddr[i])
	}
	reg.write(t.selAddr, sel&^t.selMask)
	for _, addr := range t.divAddr {
		reg.write(addr, 0)
	}
	t.update(reg)
	return sel, div
}

// restore puts the source and dividers saveAndPark recorded back into the
// clock tree and commits them.
func (t clockTree) restore(reg regAccess, sel uint32, div [4]uint32) {
	reg.write(t.selAddr, sel)
	for i, addr := range t.divAddr {
		reg.write(addr, div[i])
	}
	t.update(reg)
}

// update pulses soc_clk_update and polls until the tree latches the new
// state. It reports false when the bit did not clear within the poll
// budget; the core keeps running on whatever the tree selected.
func (t clockTree) update(reg regAccess) bool {
	reg.write(t.updateAddr, 1)
	for i := 0; i < t.pollLimit; i++ {
		if reg.read(t.updateAddr)&1 == 0 {
			return true
		}
	}
	return false
}
