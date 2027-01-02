//go:build esp32c3

package twai

import "testing"

func TestESP32C3TWAI33Constants(t *testing.T) {
	if twaiClockHz != 80_000_000 || twaiCyclesPerUS != 160 || twaiMaxControllers != 1 {
		t.Fatalf("clock/config constants: %d %d %d", twaiClockHz, twaiCyclesPerUS, twaiMaxControllers)
	}
	if twaiBase != 0x6002B000 || twaiSystemBase != 0x600C0000 {
		t.Fatalf("bases: %#x %#x", twaiBase, twaiSystemBase)
	}
	if twaiSysClkEnOff != 0x10 || twaiSysRstOff != 0x18 || twaiSysBit != 1<<19 {
		t.Fatalf("system ctrl: %#x %#x %#x", twaiSysClkEnOff, twaiSysRstOff, twaiSysBit)
	}
	if twaiGpioBase != 0x60004000 || twaiGpioOutSel != 0x554 || twaiGpioInSel != 0x154 {
		t.Fatalf("gpio matrix: %#x %#x %#x", twaiGpioBase, twaiGpioOutSel, twaiGpioInSel)
	}
	if twaiOutMask != 0xFF || twaiInMask != 0x1F || twaiInMatrix != 1<<6 || twaiConstHigh != 0x1E {
		t.Fatalf("gpio masks: %#x %#x %#x %#x", twaiOutMask, twaiInMask, twaiInMatrix, twaiConstHigh)
	}
	if twaiOutSig != 74 || twaiInSig != 74 || twaiPinCount != 22 || twaiPinGapMask != 0 {
		t.Fatalf("signals/pins: %d %d %d %#x", twaiOutSig, twaiInSig, twaiPinCount, twaiPinGapMask)
	}
}
