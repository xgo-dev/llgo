//go:build esp32s3

// Host checks for the S3 eFuse register table and decode. The decoder takes
// an injectable register window, so these run on the host with a fake word
// map; the expected values are what ESP-IDF's efuse_hal.c / esptool decode
// from the same words.
package chipinfo

import "testing"

func TestS3EfuseRegisterFacts(t *testing.T) {
	if efuseBase != 0x60007000 {
		t.Errorf("efuseBase = %#x, want 0x60007000", efuseBase)
	}
	if efuseRegMAC0 != 0x44 || efuseRegMAC1 != 0x48 ||
		efuseRegMAC3 != 0x50 || efuseRegMAC5 != 0x58 || efuseRegBlkVer != 0x6c {
		t.Errorf("eFuse register offsets = %#x/%#x/%#x/%#x/%#x, want 44/48/50/58/6c",
			efuseRegMAC0, efuseRegMAC1, efuseRegMAC3, efuseRegMAC5, efuseRegBlkVer)
	}
}

type fakeRegs struct {
	t    *testing.T
	vals map[uintptr]uint32
}

func (f fakeRegs) read(addr uintptr) uint32 {
	v, ok := f.vals[addr]
	if !ok {
		f.t.Errorf("unexpected eFuse register read at %#x", addr)
	}
	return v
}

func s3Regs(t *testing.T, w0, w1, w3, w5, blk uint32) fakeRegs {
	return fakeRegs{t: t, vals: map[uintptr]uint32{
		efuseBase + efuseRegMAC0:   w0,
		efuseBase + efuseRegMAC1:   w1,
		efuseBase + efuseRegMAC3:   w3,
		efuseBase + efuseRegMAC5:   w5,
		efuseBase + efuseRegBlkVer: blk,
	}}
}

func TestS3EfuseRead(t *testing.T) {
	// MAC 24:58:7c:ce:38:7c, wafer 0.2 (minor = HI<<3 | LO = 2),
	// PKG_VERSION 0 (QFN56), block version major 0.
	regs := s3Regs(t, 0x7cce387c, 0x2458, 2<<18, 0, 0)
	got := efuseRead(regs.read)
	if got.Model != ModelESP32S3 {
		t.Errorf("Model = %v", got.Model)
	}
	if got.MAC != [6]byte{0x24, 0x58, 0x7c, 0xce, 0x38, 0x7c} {
		t.Errorf("MAC = % x", got.MAC)
	}
	if got.Major != 0 || got.Minor != 2 {
		t.Errorf("version = %d.%d, want 0.2", got.Major, got.Minor)
	}
	if got.Package != 0 {
		t.Errorf("Package = %d, want 0", got.Package)
	}
	if got.Revision() != 2 {
		t.Errorf("Revision = %d, want 2", got.Revision())
	}
}

func TestS3EfuseWaferMinorHighBit(t *testing.T) {
	// minor = HI(1)<<3 | LO(2) = 10; package 1 (PICO-1); major 1.
	w3 := uint32(2)<<18 | uint32(1)<<21
	w5 := uint32(1)<<23 | uint32(1)<<24
	got := efuseRead(s3Regs(t, 0, 0, w3, w5, 0).read)
	if got.Major != 1 || got.Minor != 10 {
		t.Errorf("version = %d.%d, want 1.10", got.Major, got.Minor)
	}
	if got.Package != 1 {
		t.Errorf("Package = %d, want 1", got.Package)
	}
	if got.Revision() != 110 {
		t.Errorf("Revision = %d, want 110", got.Revision())
	}
}

func TestS3EfuseEco0Workaround(t *testing.T) {
	// is_eco0 (efuse_hal.c): minor_raw&7 == 0 with block version v1.1
	// (major 1, minor 1) means the wafer fields are not the version yet ->
	// revision 0.0, even when the major field reads 3.
	w3 := uint32(1) << 24 // BLK_VERSION_MINOR = 1
	w5 := uint32(3) << 24 // WAFER_VERSION_MAJOR = 3, minor HI = 0
	got := efuseRead(s3Regs(t, 0, 0, w3, w5, 1 /* BLK_VERSION_MAJOR */).read)
	if got.Major != 0 || got.Minor != 0 {
		t.Errorf("eco0 version = %d.%d, want 0.0", got.Major, got.Minor)
	}

	// Same wafer words, but not the v1.1 block version: decode as real.
	for name, blk := range map[string]uint32{"blkMajor0": 0, "blkMajor2": 2} {
		got := efuseRead(s3Regs(t, 0, 0, w3, w5, blk).read)
		if got.Major != 3 || got.Minor != 0 {
			t.Errorf("%s: version = %d.%d, want 3.0", name, got.Major, got.Minor)
		}
	}
	// Block minor != 1 is not eco0 either.
	got = efuseRead(s3Regs(t, 0, 0, uint32(2)<<24, w5, 1).read)
	if got.Major != 3 || got.Minor != 0 {
		t.Errorf("blkMinor2: version = %d.%d, want 3.0", got.Major, got.Minor)
	}
	// A non-zero minor field is never eco0.
	got = efuseRead(s3Regs(t, 0, 0, uint32(1)<<24|uint32(3)<<18, w5, 1).read)
	if got.Major != 3 || got.Minor != 3 {
		t.Errorf("minor3: version = %d.%d, want 3.3", got.Major, got.Minor)
	}
}
