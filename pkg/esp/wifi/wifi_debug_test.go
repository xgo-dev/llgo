package wifi

import "testing"

func TestSetDebugForwards(t *testing.T) {
	var got []bool
	override(t, &setRadioDebug, func(on bool) { got = append(got, on) })
	SetDebug(true)
	SetDebug(false)
	if len(got) != 2 || !got[0] || got[1] {
		t.Fatalf("setRadioDebug calls = %v, want [true false]", got)
	}
}

func TestSetDebugDefaultIsNoop(t *testing.T) {
	// The host stub must be callable without any fake installed.
	SetDebug(true)
	SetDebug(false)
}
