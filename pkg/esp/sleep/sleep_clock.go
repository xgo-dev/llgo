package sleep

// regAccess is the register window the S31 sleep flow drives. The baremetal
// backend binds it to the volatile mmio accessors; host tests bind a plain
// word map.
type regAccess interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
}

// mspiSpeedSync is the MSPI speed-mode sync the S31 CPU clock switch has to
// run on both sides of the switch (IDF's
// esp_clk_utils_mspi_speed_mode_sync_before_cpu_freq_switching and its
// ..._after counterpart). The PSRAM bus clock is constrained by the AXI
// clock, so a PSRAM clock that is too fast for the target CPU clock is
// lowered before the CPU moves there and restored once the saved tree is
// committed again. A nil sync leaves the MSPI timing alone.
type mspiSpeedSync interface {
	// enterLowSpeed lowers the PSRAM bus clock when the CPU is about to
	// switch to cpuMHz and the AXI clock constraint requires it.
	enterLowSpeed(reg regAccess, cpuMHz uint32)
	// exitLowSpeed restores the configured PSRAM bus clock when the CPU
	// clock the tree now runs at allows it.
	exitLowSpeed(reg regAccess)
}

// clockTree locates the HP_SYS_CLKRST CPU clock tree registers: the root
// clock select, the four dividers and the bus-update handshake.
type clockTree struct {
	selAddr    uintptr
	selMask    uint32
	divAddr    [4]uintptr // cpu, mem, sys, apb
	updateAddr uintptr
	pollLimit  int
	// mspi is the MSPI speed-mode sync run around the switch; nil on
	// targets whose sleep backend has no PSRAM speed mode to sync.
	mspi mspiSpeedSync
	// parkMHz is the CPU frequency the park switches the tree to (the XTAL
	// rate): the MSPI sync lowers the PSRAM bus clock relative to it.
	parkMHz uint32
}

// saveAndPark records the tree state and parks the tree on the XTAL source
// with all four dividers at 1 (40 MHz) while the chip sleeps. The PMU brings
// the CPU back on the XTAL after a light sleep, so the tree must be a valid
// XTAL configuration both at sleep entry and through the first instructions
// after wake; restore puts the saved source and dividers back. The MSPI
// speed-mode sync runs before the switch (IDF syncs before the CPU frequency
// changes) and is undone by restore after the tree is back.
func (t clockTree) saveAndPark(reg regAccess) (sel uint32, div [4]uint32) {
	if t.mspi != nil {
		t.mspi.enterLowSpeed(reg, t.parkMHz)
	}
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
// clock tree and commits them, then restores the MSPI speed mode the park
// lowered (IDF syncs after the CPU frequency switch completed).
func (t clockTree) restore(reg regAccess, sel uint32, div [4]uint32) {
	reg.write(t.selAddr, sel)
	for i, addr := range t.divAddr {
		reg.write(addr, div[i])
	}
	if t.update(reg) && t.mspi != nil {
		t.mspi.exitLowSpeed(reg)
	}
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
