//go:build esp32s31

// Host checks for the S31 eFuse register table and decode, driven with a
// fake register map.
package chipinfo

import "testing"

func TestS31EfuseRegisterFacts(t *testing.T) {
	if efuseBase != 0x20715000 {
		t.Errorf("efuseBase = %#x, want 0x20715000", efuseBase)
	}
	if efuseRegMAC0 != 0x50 || efuseRegMAC1 != 0x54 ||
		efuseRegMAC3 != 0x5c || efuseRegMAC4 != 0x60 {
		t.Errorf("eFuse register offsets = %#x/%#x/%#x/%#x, want 50/54/5c/60",
			efuseRegMAC0, efuseRegMAC1, efuseRegMAC3, efuseRegMAC4)
	}
}

type s31FakeRegs struct {
	t    *testing.T
	vals map[uintptr]uint32
}

func (f s31FakeRegs) read(addr uintptr) uint32 {
	v, ok := f.vals[addr]
	if !ok {
		f.t.Errorf("unexpected eFuse register read at %#x", addr)
	}
	return v
}

func TestS31EfuseRead(t *testing.T) {
	regs := s31FakeRegs{t: t, vals: map[uintptr]uint32{
		efuseBase + efuseRegMAC0: 0x7cce387c,
		efuseBase + efuseRegMAC1: 0x2458,
		// WAFER_VERSION_MINOR [21:18] = 13, MAJOR [23:22] = 2
		efuseBase + efuseRegMAC3: uint32(13)<<18 | uint32(2)<<22,
		// PKG_VERSION [7:6] = 3
		efuseBase + efuseRegMAC4: uint32(3) << 6,
	}}
	got := efuseRead(regs.read)
	if got.Model != ModelESP32S31 {
		t.Errorf("Model = %v", got.Model)
	}
	if got.MAC != [6]byte{0x24, 0x58, 0x7c, 0xce, 0x38, 0x7c} {
		t.Errorf("MAC = % x", got.MAC)
	}
	if got.Major != 2 || got.Minor != 13 {
		t.Errorf("version = %d.%d, want 2.13", got.Major, got.Minor)
	}
	if got.Package != 3 {
		t.Errorf("Package = %d, want 3", got.Package)
	}
	if got.Revision() != 213 {
		t.Errorf("Revision = %d, want 213", got.Revision())
	}
}
