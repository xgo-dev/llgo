//go:build esp32s31 && !(llgo && baremetal)

package i2s

import (
	"slices"
	"testing"
)

type s31I2SWrite struct {
	addr uintptr
	val  uint32
}

type s31I2SRegs struct {
	words  map[uintptr]uint32
	writes []s31I2SWrite
}

func (r *s31I2SRegs) read(addr uintptr) uint32 { return r.words[addr] }
func (r *s31I2SRegs) write(addr uintptr, v uint32) {
	r.writes = append(r.writes, s31I2SWrite{addr, v})
	// CONF bits 0/1 are write-triggered reset pulses, not stored state.
	if addr == 0x20387020 || addr == 0x20387024 || addr == 0x20388020 || addr == 0x20388024 {
		v &^= 3
	}
	r.words[addr] = v
}
func (r *s31I2SRegs) set(addr uintptr, bits uint32)   { r.write(addr, r.read(addr)|bits) }
func (r *s31I2SRegs) clear(addr uintptr, bits uint32) { r.write(addr, r.read(addr)&^bits) }
func (r *s31I2SRegs) check(t *testing.T, want ...s31I2SWrite) {
	t.Helper()
	if !slices.Equal(r.writes, want) {
		t.Fatalf("register writes = %#x, want %#x", r.writes, want)
	}
}

func TestS31I2SClock(t *testing.T) {
	prev := ForceIntMclkDiv
	t.Cleanup(func() { ForceIntMclkDiv = prev })

	t.Run("TX0 master fractional", func(t *testing.T) {
		ForceIntMclkDiv = false
		r := s31I2SRegs{words: map[uintptr]uint32{
			0x205870e4: 4, 0x20589008: 8, 0x205870e8: 0x40,
			0x205870f0: 0x806, 0x20387024: 0x47e00000,
		}}
		if rc := bmChipSetClock(&r, 0, true, false, 16, 16_000); rc != 0 {
			t.Fatalf("TX clock: code %#x", rc)
		}
		// 40 MHz / 4.096 MHz = 9 + 49/64. The complemented fraction
		// uses z=15, y=4, x=3; BCLK divides by 8. HP_SYS_CLKRST needs
		// the temporary /2 before updating the fractional register.
		r.check(t, s31I2SWrite{0x205870e4, 5}, s31I2SWrite{0x20589008, 0x80000008},
			s31I2SWrite{0x205870f0, 0x807}, s31I2SWrite{0x205870f0, 0x801},
			s31I2SWrite{0x205870e8, 0x840}, s31I2SWrite{0x205870f0, 0x811},
			s31I2SWrite{0x205870f4, 0}, s31I2SWrite{0x205870f4, 0x83c0803},
			s31I2SWrite{0x205870f0, 0x849}, s31I2SWrite{0x20387024, 0x40e00000})
	})

	for _, tc := range []struct {
		name  string
		slave bool
	}{
		{"RX1 master", false}, {"RX1 slave", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ForceIntMclkDiv = true
			r := s31I2SRegs{words: map[uintptr]uint32{0x205870fc: 0x806}}
			if rc := bmChipSetClock(&r, 1, false, tc.slave, 32, 16_000); rc != 0 {
				t.Fatalf("RX clock: code %#x", rc)
			}
			want := []s31I2SWrite{{0x205870f8, 1}, {0x2058900c, 1 << 31},
				{0x205870fc, 0x807}, {0x205870fc, 0x801}}
			var masterSel uint32 = 0x800
			if !tc.slave {
				want = append(want, s31I2SWrite{0x205870fc, 1})
				masterSel = 0
			}
			// Forced integer /9 puts MCLK at 4.44 MHz; BCLK divider is 4.
			want = append(want, s31I2SWrite{0x205870fc, masterSel | 0x11},
				s31I2SWrite{0x20587100, 0}, s31I2SWrite{0x20587100, 0},
				s31I2SWrite{0x205870fc, masterSel | 0x49}, s31I2SWrite{0x20388020, 0x600000})
			r.check(t, want...)
		})
	}
}

func TestS31I2SClockRefusal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rate, bits int32
		writes     int
	}{
		{"MCLK above source window", 80_000, 16, 4},
		{"MCLK below divider window", 100, 16, 4},
		{"BCLK divider below two", 16_000, 128, 8}, // invalid internal geometry
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := s31I2SRegs{words: map[uintptr]uint32{0x20387024: 0x24680000}}
			if rc := bmChipSetClock(&r, 0, true, true, tc.bits, tc.rate); rc != erInvalidArg {
				t.Fatalf("clock code = %#x, want invalid argument", rc)
			}
			// The helper enables the clock before validating, but must
			// not program BCLK in TX_CONF on any of these refusals.
			if r.words[0x20387024] != 0x24680000 || len(r.writes) != tc.writes {
				t.Fatalf("unexpected writes after refusal: %#x", r.writes)
			}
		})
	}
}

func TestS31I2SSlotsAndDMA(t *testing.T) {
	// Stale START, endian, PDM and divider bits must not survive a new
	// slot shape. TX loopback is unrelated and should be retained.
	const stale = 0x47f60084
	r := s31I2SRegs{words: map[uintptr]uint32{
		0x20387024: stale, 0x20388020: stale &^ (1 << 30), 0x203870f4: 3, 0x203880f4: 3,
	}}
	bmChipSetSlotShape(&r, 0, true, false, false, 16)
	bmChipSetSlotShape(&r, 1, false, true, true, 32)
	bmChipSetSlotShape(&r, 1, false, true, false, 16)
	bmChipSetDmaDest(&r, 0, true)
	bmChipSetDmaDest(&r, 1, false)
	r.check(t,
		s31I2SWrite{0x20387024, stale | 3}, s31I2SWrite{0x20387024, 0x4008a260},
		s31I2SWrite{0x2038702c, 0x787bc00f}, s31I2SWrite{0x20387054, 0x10001},
		s31I2SWrite{0x20388020, (stale &^ (1 << 30)) | 3}, s31I2SWrite{0x20388020, 0x8a208},
		s31I2SWrite{0x20388028, 0xf8ffc01f}, s31I2SWrite{0x20388050, 0x10003},
		s31I2SWrite{0x20388020, 0x8a20b}, s31I2SWrite{0x20388020, 0x8a248},
		s31I2SWrite{0x20388028, 0x787bc00f}, s31I2SWrite{0x20388050, 0x10001},
		s31I2SWrite{0x203870f4, 1}, s31I2SWrite{0x203880f4, 2})
}

func TestS31I2SRoutes(t *testing.T) {
	r := s31I2SRegs{words: map[uintptr]uint32{0x20582014: 0x7001}}
	for port, want := range [][6]uint32{{26, 25, 27, 28, 29, 30}, {32, 31, 33, 34, 35, 36}} {
		mclk, bck, ws, data := bmChipSigs(int8(port))
		rxBck, rxWS := bmChipRxSigs(int8(port))
		if got := [6]uint32{mclk, bck, ws, data, rxBck, rxWS}; got != want {
			t.Fatalf("port %d signals = %v, want %v", port, got, want)
		}
	}
	bmChipRouteOut(&r, 5, 28)
	bmChipRouteOut(&r, 33, 34)
	bmChipRouteIn(&r, 6, 35)
	r.check(t, s31I2SWrite{0x20582014, 1}, s31I2SWrite{0x20582014, 0x1201},
		s31I2SWrite{0x20583b08, 28}, s31I2SWrite{0x20583038, 1 << 5},
		s31I2SWrite{0x20582084, 0}, s31I2SWrite{0x20582084, 0x1200},
		s31I2SWrite{0x20583b78, 34}, s31I2SWrite{0x20583044, 2},
		s31I2SWrite{0x20582018, 0}, s31I2SWrite{0x20582018, 0x1200}, s31I2SWrite{0x20583380, 0x206})
}
