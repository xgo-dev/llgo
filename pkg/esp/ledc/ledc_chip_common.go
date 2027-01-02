//go:build esp32c3 || esp32s3

package ledc

// bmChipEnableClock brings the LEDC group up: SYSTEM bus clock gate on,
// module reset pulse, and the global clock mux switched to XTAL (40 MHz).
// The chip LEDC has no per-channel/timer power-up registers and no memory
// block; ledc_ll_enable_clock and the power hooks are no-ops in the IDF.
func bmChipEnableClock(reg ledcReg) {
	reg.set(sysBase+sysPeripClkEn0, sysLedcClkEn)
	reg.set(sysBase+sysPeripRstEn0, sysLedcRst)
	reg.clear(sysBase+sysPeripRstEn0, sysLedcRst)
	// Global clock mux: the core clock must be attached to a real source
	// before any register operation (LEDC_LL_GLOBAL_CLK_NC_BY_DEFAULT).
	v := reg.read(ledcBase + ledcRegConf)
	v &^= ledcClkSelMsk
	v |= ledcClkSelXtal
	reg.write(ledcBase+ledcRegConf, v)
}

// bmChipPowerUpTimer is a no-op on the chip (no timer power control).
func bmChipPowerUpTimer(reg ledcReg, timer int32) { _, _ = reg, timer }

// bmChipPowerUpChannel is a no-op on the chip (no channel power control).
func bmChipPowerUpChannel(reg ledcReg, ch int32) { _, _ = reg, ch }

// bmChipChannelPrep is a no-op on the chip: duty comes straight from the
// channel's duty field, with no gamma engine.
func bmChipChannelPrep(reg ledcReg, base uintptr, ch int32) {
	_, _, _ = reg, base, ch
}

// bmChipSetDuty is a no-op on the chip: no gamma engine to reassert.
func bmChipSetDuty(reg ledcReg, base uintptr, ch int32) {
	_, _, _ = reg, base, ch
}
