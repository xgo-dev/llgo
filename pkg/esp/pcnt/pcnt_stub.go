//go:build !(llgo && baremetal && (esp32s31 || esp32s3))

// Host build: no PCNT register window exists, so every binding reports
// errUnsupported. The bindings are package-level variables so host tests can
// substitute a scripted backend and exercise the state machine in pcnt.go.
package pcnt

const errUnsupported = 0x7F00

var (
	init_ = func(unit int32, highLimit int32, lowLimit int32, filter uint32) int32 {
		_, _, _, _ = unit, highLimit, lowLimit, filter
		return errUnsupported
	}
	configChannel_ = func(unit int32, ch int32,
		edgePin int32, levelPin int32,
		pos, neg, high, low int32,
		invEdge, invLevel int32,
		virtEdge, virtLevel int32) int32 {
		_, _, _ = unit, ch, edgePin
		_, _, _, _ = levelPin, pos, neg, high
		_, _, _, _ = low, invEdge, invLevel, virtEdge
		_ = virtLevel
		return errUnsupported
	}
	start_ = func(unit int32) int32 { _ = unit; return errUnsupported }
	stop_  = func(unit int32) int32 { _ = unit; return errUnsupported }
	clear_ = func(unit int32) int32 { _ = unit; return errUnsupported }
	count_ = func(unit int32, out *int32) int32 {
		_ = unit
		*out = 0
		return errUnsupported
	}
	deinit_ = func(unit int32) int32 { _ = unit; return errUnsupported }
)
