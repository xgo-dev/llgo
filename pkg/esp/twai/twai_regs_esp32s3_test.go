//go:build esp32s3

package twai

import "testing"

func TestESP32S3TWAI33Constants(t *testing.T) {
	if twaiClockHz != 80_000_000 || twaiCyclesPerUS != 40 || twaiMaxControllers != 1 {
		t.Fatalf("clock/config constants: %d %d %d", twaiClockHz, twaiCyclesPerUS, twaiMaxControllers)
	}
	if twaiBase != 0x6002B000 || twaiSystemBase != 0x600C0000 {
		t.Fatalf("bases: %#x %#x", twaiBase, twaiSystemBase)
	}
	if twaiSysClkEnOff != 0x18 || twaiSysRstOff != 0x20 || twaiSysBit != 1<<19 {
		t.Fatalf("system ctrl: %#x %#x %#x", twaiSysClkEnOff, twaiSysRstOff, twaiSysBit)
	}
	if twaiGpioBase != 0x60004000 || twaiGpioOutSel != 0x554 || twaiGpioInSel != 0x154 {
		t.Fatalf("gpio matrix: %#x %#x %#x", twaiGpioBase, twaiGpioOutSel, twaiGpioInSel)
	}
	if twaiOutMask != 0x1FF || twaiInMask != 0x3F || twaiInMatrix != 1<<7 || twaiConstHigh != 0x38 {
		t.Fatalf("gpio masks: %#x %#x %#x %#x", twaiOutMask, twaiInMask, twaiInMatrix, twaiConstHigh)
	}
	wantGap := uint64(1<<22 | 1<<23 | 1<<24 | 1<<25)
	if twaiOutSig != 116 || twaiInSig != 116 || twaiPinCount != 49 || twaiPinGapMask != wantGap {
		t.Fatalf("signals/pins: %d %d %d %#x", twaiOutSig, twaiInSig, twaiPinCount, twaiPinGapMask)
	}
}
