//go:build esp32c3

// Host checks for the C3 eFuse register table and decode, driven with a
// fake register map (the same shape as the S3 decoder, without the ECO0
// workaround: hal/esp32c3/efuse_hal.c reads the wafer fields directly).
package chipinfo

import "testing"

func TestC3EfuseRegisterFacts(t *testing.T) {
	if efuseBase != 0x60008800 {
		t.Errorf("efuseBase = %#x, want 0x60008800", efuseBase)
	}
	if efuseRegMAC0 != 0x44 || efuseRegMAC1 != 0x48 ||
		efuseRegMAC3 != 0x50 || efuseRegMAC5 != 0x58 {
		t.Errorf("eFuse register offsets = %#x/%#x/%#x/%#x, want 44/48/50/58",
			efuseRegMAC0, efuseRegMAC1, efuseRegMAC3, efuseRegMAC5)
	}
}

type c3FakeRegs struct {
	t    *testing.T
	vals map[uintptr]uint32
}

func (f c3FakeRegs) read(addr uintptr) uint32 {
	v, ok := f.vals[addr]
	if !ok {
		f.t.Errorf("unexpected eFuse register read at %#x", addr)
	}
	return v
}

func TestC3EfuseRead(t *testing.T) {
	regs := c3FakeRegs{t: t, vals: map[uintptr]uint32{
		efuseBase + efuseRegMAC0: 0x7cce387c,
		efuseBase + efuseRegMAC1: 0x2458,
		// minor LO = 1, PKG_VERSION = 2
		efuseBase + efuseRegMAC3: uint32(1)<<18 | uint32(2)<<21,
		// minor HI = 1, major = 1 -> minor = 8+1 = 9
		efuseBase + efuseRegMAC5: uint32(1)<<23 | uint32(1)<<24,
	}}
	got := efuseRead(regs.read)
	if got.Model != ModelESP32C3 {
		t.Errorf("Model = %v", got.Model)
	}
	if got.MAC != [6]byte{0x24, 0x58, 0x7c, 0xce, 0x38, 0x7c} {
		t.Errorf("MAC = % x", got.MAC)
	}
	if got.Major != 1 || got.Minor != 9 {
		t.Errorf("version = %d.%d, want 1.9", got.Major, got.Minor)
	}
	if got.Package != 2 {
		t.Errorf("Package = %d, want 2", got.Package)
	}
	if got.Revision() != 109 {
		t.Errorf("Revision = %d, want 109", got.Revision())
	}
}
