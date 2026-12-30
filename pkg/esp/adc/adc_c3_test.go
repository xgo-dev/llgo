//go:build esp32c3

// Host checks for the C3 ADC surface (the esp32c3-tagged build): the C3
// chip guards, the pin table, the register facts and the honest-stub
// contract on a hosted build.
package adc

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// TestC3AnalogPads pins the C3 analog pad table: GPIO0..4 are ADC1
// channels 0..4 and GPIO5 is ADC2 channel 0 (soc/adc_channel.h:12-31).
func TestC3AnalogPads(t *testing.T) {
	if minADCPin != 0 || maxADCPin != 5 {
		t.Fatalf("pad range = [%d, %d], want [0, 5]", minADCPin, maxADCPin)
	}
	for p := Pin(0); p <= 5; p++ {
		if !validPin(p) {
			t.Fatalf("validPin(%d) = false, want true", p)
		}
	}
	for _, bad := range []Pin{-1, 6, 7, 20, 42, 64} {
		if validPin(bad) {
			t.Fatalf("validPin(%d) = true, want false", bad)
		}
	}
}

// TestC3PinChan pins the GPIO -> (unit, channel) map.
func TestC3PinChan(t *testing.T) {
	for pin := int32(0); pin <= 4; pin++ {
		unit, ch, ok := pinChan(pin)
		if !ok || unit != 0 || ch != uint32(pin) {
			t.Fatalf("pinChan(%d) = (%d, %d, %v), want (0, %d, true)", pin, unit, ch, ok, pin)
		}
	}
	if unit, ch, ok := pinChan(5); !ok || unit != 1 || ch != 0 {
		t.Fatalf("pinChan(5) = (%d, %d, %v), want (1, 0, true)", unit, ch, ok)
	}
	for _, bad := range []int32{-1, 6, 20, 42} {
		if _, _, ok := pinChan(bad); ok {
			t.Fatalf("pinChan(%d) ok, want false", bad)
		}
	}
}

// TestC3PinValidation pins the client-side pad guard: Config, Read and
// ReadMillivolts reject a pin outside GPIO0..5 with ErrBadPin.
func TestC3PinValidation(t *testing.T) {
	for _, bad := range []Pin{-1, 6, 20, 42, 100} {
		if err := Config(bad, Atten0dB); !errors.Is(err, ErrBadPin) {
			t.Fatalf("Config(pin=%d) = %v, want ErrBadPin", bad, err)
		}
		if _, err := Read(bad); !errors.Is(err, ErrBadPin) {
			t.Fatalf("Read(pin=%d) = %v, want ErrBadPin", bad, err)
		}
		if _, err := ReadMillivolts(bad); !errors.Is(err, ErrBadPin) {
			t.Fatalf("ReadMillivolts(pin=%d) = %v, want ErrBadPin", bad, err)
		}
	}
}

// TestC3AttenAndOpts pins the C3 guards: all four attenuations are
// accepted, the 12-bit width is the chip's width and the default, and the
// S31's 17-bit width is refused.
func TestC3AttenAndOpts(t *testing.T) {
	for _, a := range []Atten{Atten0dB, Atten2_5dB, Atten6dB, Atten11dB} {
		if !validAtten(a) {
			t.Fatalf("validAtten(%d) = false, want true", a)
		}
	}
	for _, bad := range []Atten{-1, 4, 7} {
		if validAtten(bad) {
			t.Fatalf("validAtten(%d) = true, want false", bad)
		}
		if err := Config(0, bad); !errors.Is(err, ErrBadAtten) {
			t.Fatalf("Config(atten=%d) = %v, want ErrBadAtten", bad, err)
		}
	}
	if got := DefaultOpts(); got.Bitwidth != Bitwidth12 {
		t.Fatalf("DefaultOpts().Bitwidth = %d, want Bitwidth12", got.Bitwidth)
	}
	for _, bad := range []Bitwidth{-1, 1, 13, 17} {
		if err := Init(Unit1, Opts{Bitwidth: bad}); !errors.Is(err, ErrBadBitwidth) {
			t.Fatalf("Init(bitwidth=%d) = %v, want ErrBadBitwidth", bad, err)
		}
	}
	if err := Init(Unit(2), DefaultOpts()); !errors.Is(err, ErrBadUnit) {
		t.Fatalf("Init(unit=2) = %v, want ErrBadUnit", err)
	}
	if err := Deinit(Unit(5)); !errors.Is(err, ErrBadUnit) {
		t.Fatalf("Deinit(unit=5) = %v, want ErrBadUnit", err)
	}
}

// TestC3StubReportsUnsupported pins the honest-stub contract on the
// hosted esp32c3 build: valid arguments reach the stub and report
// errUnsupported (0x7F00) instead of faking a converter.
func TestC3StubReportsUnsupported(t *testing.T) {
	unsupported := &esperr.Error{Code: errUnsupported}
	if err := Init(Unit1, DefaultOpts()); !errors.Is(err, unsupported) {
		t.Fatalf("Init = %v, want errUnsupported", err)
	}
	if err := Config(0, Atten11dB); !errors.Is(err, unsupported) {
		t.Fatalf("Config = %v, want errUnsupported", err)
	}
	if _, err := Read(0); !errors.Is(err, unsupported) {
		t.Fatalf("Read = %v, want errUnsupported", err)
	}
	if _, err := ReadMillivolts(0); !errors.Is(err, unsupported) {
		t.Fatalf("ReadMillivolts = %v, want errUnsupported", err)
	}
	if err := Deinit(Unit1); !errors.Is(err, unsupported) {
		t.Fatalf("Deinit = %v, want errUnsupported", err)
	}
	if _, err := CaliEfuseVersion(); !errors.Is(err, unsupported) {
		t.Fatalf("CaliEfuseVersion = %v, want errUnsupported", err)
	}
}

// TestC3ErrOfAllCodes keeps the shared errOf mapping covered under the
// esp32c3 tag too.
func TestC3ErrOfAllCodes(t *testing.T) {
	initSentinels()
	for _, c := range []struct {
		code int32
		want error
	}{
		{0, nil},
		{errNotInit, ErrNotInit},
		{errBadUnit, ErrBadUnit},
		{errBadPin, ErrBadPin},
		{errBadAtten, ErrBadAtten},
		{errBadBitwidth, ErrBadBitwidth},
		{errCaliUnavailable, ErrCaliUnavailable},
	} {
		if err := errOf(c.code); !errors.Is(err, c.want) {
			t.Errorf("errOf(%#x) = %v, want %v", c.code, err, c.want)
		}
	}
	if err := errOf(0x55); esperr.Code(err) != 0x55 {
		t.Errorf("errOf(0x55) = %v", err)
	}
}

// TestC3RegisterBase pins the register windows and offsets the C3 backend
// transcribes from the IDF SOC headers.
func TestC3RegisterBase(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"apbSaradcBase", apbSaradcBase, 0x60040000},
		{"efuseBase", efuseBase, 0x60008800},
		{"ioMuxBase", ioMuxBase, 0x60009000},
		{"gpioBase", gpioBase, 0x60004000},
		{"sarRegCtrl", sarRegCtrl, 0x00},
		{"sarRegCtrl2", sarRegCtrl2, 0x04},
		{"sarRegOnetime", sarRegOnetime, 0x20},
		{"sarRegArbCtrl", sarRegArbCtrl, 0x24},
		{"sarRegData1", sarRegData1, 0x2C},
		{"sarRegData2", sarRegData2, 0x30},
		{"sarRegIntRaw", sarRegIntRaw, 0x44},
		{"sarRegIntClr", sarRegIntClr, 0x4C},
		{"sarRegClkmConf", sarRegClkmConf, 0x54},
		{"sarRegTsensCtrl", sarRegTsensCtrl, 0x58},
		{"sarRegTsensCtrl2", sarRegTsensCtrl2, 0x5C},
		{"efuseBlk2Base", efuseBlk2Base, 0x5C},
		{"anaMstCtrl", anaMstCtrl, 0x6000E040},
		{"anaConfigReg", anaConfigReg, 0x6000E044},
		{"anaConfig2Reg", anaConfig2Reg, 0x6000E048},
		{"sysBase", sysBase, 0x600C0000},
		{"sysPeripClkEn0", sysPeripClkEn0, 0x10},
		{"sysPeripRstEn0", sysPeripRstEn0, 0x18},
		{"ioMuxFirstOffset", ioMuxFirstOffset, 0x04},
		{"ioMuxStride", ioMuxStride, 4},
		{"gpioRegEnableW1TC", gpioRegEnableW1TC, 0x28},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if regi2cSarBlock != 0x69 {
		t.Errorf("regi2cSarBlock = %#x, want 0x69", regi2cSarBlock)
	}
}

// TestC3FieldPositions pins the register field positions the backend's
// bit manipulations rely on.
func TestC3FieldPositions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		got, want uint32
	}{
		{"sarCtrlSarClkGated", sarCtrlSarClkGated, 1 << 6},
		{"sarCtrlSarClkDivSh", uint32(sarCtrlSarClkDivSh), 7},
		{"sarCtrlSarClkDivMsk", sarCtrlSarClkDivMsk, 0xFF},
		{"sarCtrlXpdSarForceSh", uint32(sarCtrlXpdSarForceSh), 27},
		{"sarCtrlXpdSarForceMsk", sarCtrlXpdSarForceMsk, 0x3},
		{"sarCtrlXpdSarForceOn", sarCtrlXpdSarForceOn, 3},
		{"sarOneAttenSh", uint32(sarOneAttenSh), 23},
		{"sarOneAttenMsk", sarOneAttenMsk, 0x3},
		{"sarOneChanSh", uint32(sarOneChanSh), 25},
		{"sarOneChanMsk", sarOneChanMsk, 0xF},
		{"sarOneStart", sarOneStart, 1 << 29},
		{"sarOneAdc2", sarOneAdc2, 1 << 30},
		{"sarOneAdc1", sarOneAdc1, 1 << 31},
		{"arbFixPriority", arbFixPriority, 1 << 12},
		{"arbGrantForce", arbGrantForce, 1 << 5},
		{"arbWifiForce", arbWifiForce, 1 << 4},
		{"arbRtcForce", arbRtcForce, 1 << 3},
		{"arbApbForce", arbApbForce, 1 << 2},
		{"arbWifiPrioShift", uint32(arbWifiPrioShift), 10},
		{"arbRtcPrioShift", uint32(arbRtcPrioShift), 8},
		{"arbApbPrioShift", uint32(arbApbPrioShift), 6},
		{"arbPrioMsk", arbPrioMsk, 0x3},
		{"sarClkmDivNumMsk", sarClkmDivNumMsk, 0xFF},
		{"sarClkmDivBSh", uint32(sarClkmDivBSh), 8},
		{"sarClkmDivBMsk", sarClkmDivBMsk, 0x3F},
		{"sarClkmDivASh", uint32(sarClkmDivASh), 14},
		{"sarClkmDivAMsk", sarClkmDivAMsk, 0x3F},
		{"sarClkmClkEn", sarClkmClkEn, 1 << 20},
		{"sarClkmClkSelSh", uint32(sarClkmClkSelSh), 21},
		{"sarClkmClkSelMsk", sarClkmClkSelMsk, 0x3},
		{"sarIntAdc1Done", sarIntAdc1Done, 1 << 31},
		{"sarIntAdc2Done", sarIntAdc2Done, 1 << 30},
		{"regi2cBusyB", regi2cBusyB, 1 << 25},
		{"regi2cWrCtlB", regi2cWrCtlB, 1 << 24},
		{"anaI2cSarForcePD", anaI2cSarForcePD, 1 << 18},
		{"anaI2cSarForcePu", anaI2cSarForcePu, 1 << 16},
		{"sysSaradcClkEn", sysSaradcClkEn, 1 << 28},
		{"sysSaradcRst", sysSaradcRst, 1 << 28},
		{"ioMuxFunPD", ioMuxFunPD, 1 << 7},
		{"ioMuxFunPU", ioMuxFunPU, 1 << 8},
		{"ioMuxFunIE", ioMuxFunIE, 1 << 9},
		{"ioMuxMcuSelMsk", ioMuxMcuSelMsk, 0x7 << 12},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if sarClkDivDefault != 1 || sarClkmDivNumDefault != 15 ||
		sarClkmDivBDefault != 1 || sarClkmDivADefault != 0 || sarClkSrcAPB != 2 {
		t.Error("digital-controller clock defaults mismatch")
	}
	if ioMuxFuncGpio != 1 || ioMuxMcuSelShift != 12 {
		t.Error("MCU_SEL field mismatch")
	}
	if regi2cSar1DrefAddr != 0x2 || regi2cSar2DrefAddr != 0x5 ||
		regi2cDrefMsb != 6 || regi2cDrefLsb != 4 || sarDrefVal != 1 {
		t.Error("regi2c DREF fields mismatch")
	}
	if regi2cSar1InitHighAddr != 0x1 || regi2cSar1InitLowAddr != 0x0 ||
		regi2cSar2InitHighAddr != 0x4 || regi2cSar2InitLowAddr != 0x3 ||
		regi2cInitHighMsb != 3 || regi2cInitHighLsb != 0 ||
		regi2cInitLowMsb != 7 || regi2cInitLowLsb != 0 {
		t.Error("regi2c init code fields mismatch")
	}
}
