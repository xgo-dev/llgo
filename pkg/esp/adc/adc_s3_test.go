//go:build esp32s3

// Host checks for the S3 ADC surface (the esp32s3-tagged build): the S3
// chip guards, the pin table, the register facts and the honest-stub
// contract on a hosted build.
package adc

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// TestS3AnalogPads pins the S3 analog pad table: the twenty pads GPIO1..20
// in one contiguous run - ADC1 GPIO1..10 (channels 0..9), ADC2 GPIO11..20
// (channels 0..9), read off soc/adc_channel.h.
func TestS3AnalogPads(t *testing.T) {
	if minADCPin != 1 || maxADCPin != 20 {
		t.Fatalf("pad range = [%d, %d], want [1, 20]", minADCPin, maxADCPin)
	}
	for p := Pin(1); p <= 20; p++ {
		if !validPin(p) {
			t.Fatalf("validPin(%d) = false, want true", p)
		}
	}
	for _, bad := range []Pin{-1, 0, 21, 41, 48, 64} {
		if validPin(bad) {
			t.Fatalf("validPin(%d) = true, want false", bad)
		}
	}
}

// TestS3PinChan pins the GPIO -> (unit, channel) map
// (soc/adc_channel.h:12-63).
func TestS3PinChan(t *testing.T) {
	for pin := int32(1); pin <= 20; pin++ {
		unit, ch, ok := pinChan(pin)
		if !ok {
			t.Fatalf("pinChan(%d) not ok", pin)
		}
		if pin <= 10 {
			if unit != 0 || ch != uint32(pin-1) {
				t.Fatalf("pinChan(%d) = (%d, %d), want (0, %d)", pin, unit, ch, pin-1)
			}
		} else {
			if unit != 1 || ch != uint32(pin-11) {
				t.Fatalf("pinChan(%d) = (%d, %d), want (1, %d)", pin, unit, ch, pin-11)
			}
		}
	}
	for _, bad := range []int32{-1, 0, 21, 48} {
		if _, _, ok := pinChan(bad); ok {
			t.Fatalf("pinChan(%d) ok, want false", bad)
		}
	}
}

// TestS3PinValidation pins the client-side pad guard: Config, Read and
// ReadMillivolts reject a pin outside GPIO1..20 with ErrBadPin.
func TestS3PinValidation(t *testing.T) {
	for _, bad := range []Pin{-1, 0, 21, 42, 100} {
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

// TestS3AttenAndOpts pins the S3 guards: all four attenuations are
// accepted, the 12-bit width is the chip's width and the default, and the
// S31's 17-bit width is refused.
func TestS3AttenAndOpts(t *testing.T) {
	if Atten0dB != 0 || Atten2_5dB != 1 || Atten6dB != 2 || Atten11dB != 3 {
		t.Fatalf("atten constants = %d/%d/%d/%d, want 0/1/2/3", Atten0dB, Atten2_5dB, Atten6dB, Atten11dB)
	}
	for _, a := range []Atten{Atten0dB, Atten2_5dB, Atten6dB, Atten11dB} {
		if !validAtten(a) {
			t.Fatalf("validAtten(%d) = false, want true", a)
		}
	}
	for _, bad := range []Atten{-1, 4, 7} {
		if validAtten(bad) {
			t.Fatalf("validAtten(%d) = true, want false", bad)
		}
		if err := Config(1, bad); !errors.Is(err, ErrBadAtten) {
			t.Fatalf("Config(atten=%d) = %v, want ErrBadAtten", bad, err)
		}
	}
	if Bitwidth12 != 12 || BitwidthDefault != 0 {
		t.Fatalf("width constants = %d/%d, want 12/0", Bitwidth12, BitwidthDefault)
	}
	if got := DefaultOpts(); got.Bitwidth != Bitwidth12 {
		t.Fatalf("DefaultOpts().Bitwidth = %d, want Bitwidth12", got.Bitwidth)
	}
	for _, bad := range []Bitwidth{-1, 1, 17, 13} {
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

// TestS3StubReportsUnsupported pins the honest-stub contract on the
// hosted esp32s3 build: valid arguments reach the stub and report
// errUnsupported (0x7F00) instead of faking a converter.
func TestS3StubReportsUnsupported(t *testing.T) {
	unsupported := &esperr.Error{Code: errUnsupported}
	if err := Init(Unit1, DefaultOpts()); !errors.Is(err, unsupported) {
		t.Fatalf("Init = %v, want errUnsupported", err)
	}
	if err := Config(1, Atten11dB); !errors.Is(err, unsupported) {
		t.Fatalf("Config = %v, want errUnsupported", err)
	}
	if _, err := Read(1); !errors.Is(err, unsupported) {
		t.Fatalf("Read = %v, want errUnsupported", err)
	}
	if _, err := ReadMillivolts(1); !errors.Is(err, unsupported) {
		t.Fatalf("ReadMillivolts = %v, want errUnsupported", err)
	}
	if err := Deinit(Unit1); !errors.Is(err, unsupported) {
		t.Fatalf("Deinit = %v, want errUnsupported", err)
	}
	if _, err := CaliEfuseVersion(); !errors.Is(err, unsupported) {
		t.Fatalf("CaliEfuseVersion = %v, want errUnsupported", err)
	}
}

// TestS3ErrOfAllCodes keeps the shared errOf mapping covered under the
// esp32s3 tag too.
func TestS3ErrOfAllCodes(t *testing.T) {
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

// TestS3RegisterBase pins the register windows and offsets the S3 backend
// transcribes from the IDF SOC headers.
func TestS3RegisterBase(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"sensBase", sensBase, 0x60008800},
		{"apbSaradcBase", apbSaradcBase, 0x60040000},
		{"efuseBase", efuseBase, 0x60007000},
		{"ioMuxBase", ioMuxBase, 0x60009000},
		{"gpioBase", gpioBase, 0x60004000},
		{"usbJtagBase", usbJtagBase, 0x60038000},
		{"sensRegReader1Ctrl", sensRegReader1Ctrl, 0x00},
		{"sensRegMeas1Ctrl2", sensRegMeas1Ctrl2, 0x0C},
		{"sensRegMeas1Mux", sensRegMeas1Mux, 0x10},
		{"sensRegAtten1", sensRegAtten1, 0x14},
		{"sensRegReader2Ctrl", sensRegReader2Ctrl, 0x24},
		{"sensRegMeas2Ctrl2", sensRegMeas2Ctrl2, 0x30},
		{"sensRegMeas2Mux", sensRegMeas2Mux, 0x34},
		{"sensRegAtten2", sensRegAtten2, 0x38},
		{"sensRegPowerXpdSar", sensRegPowerXpdSar, 0x3C},
		{"sensRegSlaveAddr1", sensRegSlaveAddr1, 0x40},
		{"sensRegPeriClkGate", sensRegPeriClkGate, 0x104},
		{"sensRegPeriReset", sensRegPeriReset, 0x108},
		{"apbRegArbCtrl", apbRegArbCtrl, 0x38},
		{"efuseBlk1Base", efuseBlk1Base, 0x44},
		{"efuseBlk2Base", efuseBlk2Base, 0x5C},
		{"anaMstCtrl", anaMstCtrl, 0x6000E040},
		{"anaConfigReg", anaConfigReg, 0x6000E044},
		{"anaConfig2Reg", anaConfig2Reg, 0x6000E048},
		{"ioMuxFirstOffset", ioMuxFirstOffset, 0x04},
		{"ioMuxStride", ioMuxStride, 4},
		{"gpioRegEnableW1TC", gpioRegEnableW1TC, 0x28},
		{"gpioRegFuncOutSel", gpioRegFuncOutSel, 0x554},
		{"usbJtagConf0", usbJtagConf0, 0x18},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if regi2cSarBlock != 0x69 {
		t.Errorf("regi2cSarBlock = %#x, want 0x69", regi2cSarBlock)
	}
}

// TestS3FieldPositions pins the register field positions the backend's
// bit manipulations rely on.
func TestS3FieldPositions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		got, want uint32
	}{
		{"sensSar1DataInv", sensSar1DataInv, 1 << 28},
		{"sensSar2DataInv", sensSar2DataInv, 1 << 29},
		{"sensEnPadForce", sensEnPadForce, 1 << 31},
		{"sensStartForce", sensStartForce, 1 << 18},
		{"sensStartSar", sensStartSar, 1 << 17},
		{"sensDoneSar", sensDoneSar, 1 << 16},
		{"sensSar1DigForce", sensSar1DigForce, 1 << 31},
		{"sensForceXpdSarMsk", sensForceXpdSarMsk, 0x3 << 29},
		{"sensForceXpdSarOn", sensForceXpdSarOn, 0x3 << 29},
		{"sensSaradcClkEn", sensSaradcClkEn, 1 << 30},
		{"sensSaradcReset", sensSaradcReset, 1 << 30},
		{"arbFixPriority", arbFixPriority, 1 << 12},
		{"arbGrantForce", arbGrantForce, 1 << 5},
		{"arbWifiForce", arbWifiForce, 1 << 4},
		{"arbRtcForce", arbRtcForce, 1 << 3},
		{"arbApbForce", arbApbForce, 1 << 2},
		{"regi2cBusyB", regi2cBusyB, 1 << 25},
		{"regi2cWrCtlB", regi2cWrCtlB, 1 << 24},
		{"anaI2cSarForcePD", anaI2cSarForcePD, 1 << 18},
		{"anaI2cSarForcePu", anaI2cSarForcePu, 1 << 16},
		{"ioMuxFunPD", ioMuxFunPD, 1 << 7},
		{"ioMuxFunPU", ioMuxFunPU, 1 << 8},
		{"ioMuxFunIE", ioMuxFunIE, 1 << 9},
		{"ioMuxMcuSelMsk", ioMuxMcuSelMsk, 0x7 << 12},
		{"gpioFuncOenSel", gpioFuncOenSel, 1 << 10},
		{"gpioFuncOenInvSel", gpioFuncOenInvSel, 1 << 11},
		{"usbJtagUsbPadEnable", usbJtagUsbPadEnable, 1 << 14},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	if sensEnPadShift != 19 || sensEnPadMsk != 0xFFF || sensDataSarMsk != 0xFFFF {
		t.Error("en_pad/data_sar field mismatch")
	}
	if sensPwdetCctShift != 28 || sensPwdetCctMsk != 0x7 || sensPwdetCctDefault != 4 {
		t.Error("pwdet cct field mismatch")
	}
	if sensMeasStatusShift != 22 || sensMeasStatusMsk != 0xFF {
		t.Error("meas_status field mismatch")
	}
	if sarClkDivDefault != 1 || sensClkDivMsk != 0xFF {
		t.Error("clk_div field mismatch")
	}
	if arbWifiPrioShift != 10 || arbRtcPrioShift != 8 || arbApbPrioShift != 6 || arbPrioMsk != 3 {
		t.Error("arbiter priority field mismatch")
	}
	if ioMuxFuncGpio != 1 || ioMuxMcuSelShift != 12 {
		t.Error("MCU_SEL field mismatch")
	}
}
