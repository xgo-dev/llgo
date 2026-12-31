package wifievent

import "testing"

func TestDecodeDisconnectedReason(t *testing.T) {
	if got := DecodeDisconnectedReason(nil); got != 0 {
		t.Fatalf("nil reason = %d", got)
	}
	raw := make([]byte, 41)
	raw[39] = 201
	if got := DecodeDisconnectedReason(raw); got != 201 {
		t.Fatalf("reason = %d, want 201", got)
	}
	if got := DecodeDisconnectedReason(raw[:39]); got != 0 {
		t.Fatalf("short reason = %d, want 0", got)
	}
	raw[39] = 0
	if got := DecodeDisconnectedReason(raw); got != 0 {
		t.Fatalf("zero reason = %d", got)
	}
}

func TestDecodeAPSTA(t *testing.T) {
	raw := []byte{1, 2, 3, 4, 5, 6, 9, 1, 0x2c, 0x01}
	got := DecodeAPSTA(raw, true)
	if got.MAC != [6]uint8{1, 2, 3, 4, 5, 6} {
		t.Fatalf("MAC = %v", got.MAC)
	}
	if got.AID != 9 || got.Reason != 300 {
		t.Fatalf("AID=%d Reason=%d, want 9,300", got.AID, got.Reason)
	}
	// AP_STACONNECTED has only 8 bytes; reading it without a reason must not
	// require bytes 8..9.
	conn := DecodeAPSTA(raw[:8], false)
	if conn.AID != 9 || conn.Reason != 0 || conn.MAC != got.MAC {
		t.Fatalf("connected decode = %+v", conn)
	}
	// A disconnect payload shorter than the reason field still yields MAC/AID
	// and a zero reason.
	short := DecodeAPSTA(raw[:8], true)
	if short.AID != 9 || short.Reason != 0 {
		t.Fatalf("short disconnect decode = %+v", short)
	}
	if z := DecodeAPSTA(raw[:7], true); z != (APSTA{}) {
		t.Fatalf("short prefix decode = %+v, want zero", z)
	}
	if z := DecodeAPSTA(nil, true); z != (APSTA{}) {
		t.Fatalf("nil decode = %+v, want zero", z)
	}
}
