// Package wifievent defines the Go-side event payload parsing contract shared
// by the C3/S3 and S31 radio paths. The C headers of both targets use the same
// leading layout for STA_DISCONNECTED (reason at byte 39) and
// AP_STACONNECTED/AP_STADISCONNECTED (mac[6], aid, mesh flag, optional reason);
// target C shims may keep their header-specific adapters, while this package
// fixes the observable fields and nil/short-buffer defaults.
package wifievent

// APSTA is the decoded AP station connect/disconnect event prefix.
type APSTA struct {
	MAC    [6]uint8
	AID    uint16
	Reason uint16
}

// DecodeDisconnectedReason returns the reason byte from a STA_DISCONNECTED
// payload. Nil or short payloads yield 0, matching both target C adapters.
func DecodeDisconnectedReason(raw []byte) uint8 {
	if len(raw) <= 39 {
		return 0
	}
	return raw[39]
}

// DecodeAPSTA decodes the common AP station event prefix. withReason is true
// for AP_STADISCONNECTED (reason at bytes 8..9) and false for
// AP_STACONNECTED (which has no reason field; bytes 0..7 are sufficient).
func DecodeAPSTA(raw []byte, withReason bool) APSTA {
	var ev APSTA
	if len(raw) < 8 {
		return ev
	}
	copy(ev.MAC[:], raw[:6])
	ev.AID = uint16(raw[6])
	if withReason && len(raw) >= 10 {
		ev.Reason = uint16(raw[8]) | uint16(raw[9])<<8
	}
	return ev
}
