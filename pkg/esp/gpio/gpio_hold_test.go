//go:build esp32c3 || esp32s31 || esp32s3

// Host-build tests for the per-chip pad hold addressing: every expected
// register and bit is written as an absolute address from the SOC headers.
package gpio

import "testing"

func TestPadHoldReg(t *testing.T) {
	type want struct {
		pin  int32
		addr uintptr
		bit  uint32
	}
	var cases []want
	switch gpioBaremetalChip {
	case "esp32c3":
		cases = []want{
			{0, 0x600080D0, 1 << 0},   // RTC_CNTL_PAD_HOLD_REG
			{5, 0x600080D0, 1 << 5},   // last RTC-pad hold pin
			{6, 0x600080D4, 1 << 6},   // RTC_CNTL_DIG_PAD_HOLD_REG
			{21, 0x600080D4, 1 << 21}, // GPIO21
		}
	case "esp32s3":
		cases = []want{
			{0, 0x600080D8, 1 << 0},   // RTC_CNTL_PAD_HOLD_REG
			{21, 0x600080D8, 1 << 21}, // last RTC pad
			{26, 0x600080DC, 1 << 5},  // GPIO_HOLD_MASK[26] = BIT(5)
			{48, 0x600080DC, 1 << 27}, // GPIO_HOLD_MASK[48] = BIT(27)
		}
	case "esp32s31":
		cases = []want{
			{0, 0x207001C4, 1 << 8},   // PADCTRL.pad_hold bit 0
			{7, 0x207001C4, 1 << 15},  // PADCTRL.pad_hold bit 7
			{8, 0x20700274, 1 << 0},   // HOLD_CTRL0 bit 0
			{39, 0x20700274, 1 << 31}, // HOLD_CTRL0 bit 31
			{40, 0x20700270, 1 << 0},  // HOLD_CTRL1 bit 0
			{61, 0x20700270, 1 << 21}, // HOLD_CTRL1 bit 21
		}
	default:
		t.Fatalf("unexpected chip %q", gpioBaremetalChip)
	}
	for _, tc := range cases {
		addr, bit := padHoldReg(tc.pin)
		if addr != tc.addr || bit != tc.bit {
			t.Errorf("padHoldReg(%d) = %#x/%#x, want %#x/%#x", tc.pin, addr, bit, tc.addr, tc.bit)
		}
	}
	// setPadHold drives the same bit through the register layer; the host
	// seam records the write instead of touching a register window.
	var gotAddr uintptr
	var gotBit uint32
	var gotSet bool
	calls := 0
	holdAccess = func(addr uintptr, mask uint32, set bool) {
		gotAddr, gotBit, gotSet = addr, mask, set
		calls++
	}
	t.Cleanup(func() { holdAccess = nil })
	for _, tc := range cases {
		setPadHold(tc.pin, true)
		if gotAddr != tc.addr || gotBit != tc.bit || !gotSet {
			t.Fatalf("setPadHold(%d, true) wrote %#x/%#x set=%v", tc.pin, gotAddr, gotBit, gotSet)
		}
		setPadHold(tc.pin, false)
		if gotAddr != tc.addr || gotBit != tc.bit || gotSet {
			t.Fatalf("setPadHold(%d, false) wrote %#x/%#x set=%v", tc.pin, gotAddr, gotBit, gotSet)
		}
	}
	if calls != 2*len(cases) {
		t.Fatalf("setPadHold made %d accesses, want %d", calls, 2*len(cases))
	}
}

func TestPadHoldRejectsGaps(t *testing.T) {
	if gpioBaremetalChip == "esp32c3" {
		return
	}
	var pin int32
	if gpioBaremetalChip == "esp32s3" {
		pin = 22
	} else {
		pin = 29
	}
	if pinOK(pin) {
		t.Fatalf("pinOK(%d) = true, want false for a pad-map hole", pin)
	}
}
