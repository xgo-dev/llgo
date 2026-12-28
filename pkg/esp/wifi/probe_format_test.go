package wifi

import "testing"

func TestDecodeRxCensus(t *testing.T) {
	checks := []struct {
		name                   string
		v                      uint32
		target, other, ssidLen int
	}{
		{"zero", 0, 0, 0, 0},
		{"fields", 0xabc | 0x123<<12 | 0x45<<24, 0xabc, 0x123, 0x45},
		{"max", 0xffffffff, 0xfff, 0xfff, 0xff},
		{"only-ssid", 0x07 << 24, 0, 0, 7},
	}
	for _, c := range checks {
		target, other, ssidLen := decodeRxCensus(c.v)
		if target != c.target || other != c.other || ssidLen != c.ssidLen {
			t.Errorf("%s: decodeRxCensus(%#x) = %d, %d, %d; want %d, %d, %d",
				c.name, c.v, target, other, ssidLen, c.target, c.other, c.ssidLen)
		}
	}
}

func TestFormatTxqLive(t *testing.T) {
	v := [12]uint32{
		0x12345678, 0x9abcdef0, 0x00000000, 0xffffffff, 0x0000000a, 0xdeadbeef,
		0x1, 0x2, 0x3, 0x4, 0x5, 0xff, // only 0..10 are rendered
	}
	// The six frame words print as 8 hex digits each; the status nibbles
	// print as their low nibble and a space.
	want := "[txq] f:12345678 9abcdef0 00000000 ffffffff 0000000a deadbeef t:1 2 3 4 5 "
	if got := formatTxqLive(v); got != want {
		t.Fatalf("formatTxqLive = %q, want %q", got, want)
	}

	// All zero words keep the shape and the two labels.
	var zero [12]uint32
	wantZero := "[txq] f:00000000 00000000 00000000 00000000 00000000 00000000 t:0 0 0 0 0 "
	if got := formatTxqLive(zero); got != wantZero {
		t.Fatalf("formatTxqLive(zero) = %q, want %q", got, wantZero)
	}
}
