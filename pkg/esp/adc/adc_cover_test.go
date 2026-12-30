//go:build !(llgo && baremetal && esp32s31) && !esp32s3 && !esp32c3

// Host coverage tests that drive adc.go through a scripted driver: the
// bindings in adc_stub.go are package-level variables, so each test swaps
// in a fake driver, checks the arguments that cross the boundary and the
// error mapping on the way back.
package adc

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func override[T any](t *testing.T, target *T, fake T) {
	t.Helper()
	old := *target
	*target = fake
	t.Cleanup(func() { *target = old })
}

// TestDefaultStubBindings pins the default bodies of the injectable
// bindings: with no fake installed every one reports errUnsupported.
func TestDefaultStubBindings(t *testing.T) {
	var v int32
	if init_(0, 0) != errUnsupported {
		t.Error("init_ default body")
	}
	if config_(0, 0) != errUnsupported {
		t.Error("config_ default body")
	}
	if read_(0, &v) != errUnsupported {
		t.Error("read_ default body")
	}
	if readMillivolts_(0, &v) != errUnsupported {
		t.Error("readMillivolts_ default body")
	}
	if deinit_(0) != errUnsupported {
		t.Error("deinit_ default body")
	}
	if efuseVersion(&v) != errUnsupported {
		t.Error("efuseVersion default body")
	}
}

type fakeADC struct {
	initUnit, initBits int32
	cfgPin, cfgAtten   int32
	readPin, readVal   int32
	readRet            int32
	mvPin, mvVal       int32
	mvRet              int32
	deinitUnit         int32
	verVal             int32
	verRet             int32
}

func installADC(t *testing.T, f *fakeADC) {
	t.Helper()
	override(t, &init_, func(unit int32, bitwidth int32) int32 {
		f.initUnit, f.initBits = unit, bitwidth
		return f.readRet
	})
	override(t, &config_, func(pin int32, atten int32) int32 {
		f.cfgPin, f.cfgAtten = pin, atten
		return 0
	})
	override(t, &read_, func(pin int32, outRaw *int32) int32 {
		f.readPin = pin
		if f.readRet == 0 {
			*outRaw = f.readVal
		}
		return f.readRet
	})
	override(t, &readMillivolts_, func(pin int32, outMV *int32) int32 {
		f.mvPin = pin
		if f.mvRet == 0 {
			*outMV = f.mvVal
		}
		return f.mvRet
	})
	override(t, &deinit_, func(unit int32) int32 {
		f.deinitUnit = unit
		return 0
	})
	override(t, &efuseVersion, func(outVer *int32) int32 {
		if f.verRet == 0 {
			*outVer = f.verVal
		}
		return f.verRet
	})
}

func TestDriverPaths(t *testing.T) {
	f := &fakeADC{readVal: 0x1abcd, mvVal: 1234, verVal: 1}
	installADC(t, f)

	if err := Init(Unit2, Opts{Bitwidth: BitwidthDefault}); err != nil {
		t.Fatalf("Init = %v", err)
	}
	if f.initUnit != 1 || f.initBits != 0 {
		t.Errorf("Init args = %d, %d", f.initUnit, f.initBits)
	}
	if err := Config(50, Atten0dB); err != nil {
		t.Fatalf("Config = %v", err)
	}
	if f.cfgPin != 50 || f.cfgAtten != 0 {
		t.Errorf("Config args = %d, %d", f.cfgPin, f.cfgAtten)
	}
	raw, err := Read(50)
	if err != nil || raw != 0x1abcd || f.readPin != 50 {
		t.Errorf("Read = %#x, %v pin=%d", raw, err, f.readPin)
	}
	mv, err := ReadMillivolts(50)
	if err != nil || mv != 1234 || f.mvPin != 50 {
		t.Errorf("ReadMillivolts = %d, %v pin=%d", mv, err, f.mvPin)
	}
	if err := Deinit(Unit2); err != nil || f.deinitUnit != 1 {
		t.Errorf("Deinit = %v unit=%d", err, f.deinitUnit)
	}
	ver, err := CaliEfuseVersion()
	if err != nil || ver != 1 {
		t.Errorf("CaliEfuseVersion = %d, %v", ver, err)
	}

	// Driver error codes map through errOf.
	f.readRet = 0x107
	if _, err := Read(42); !errors.Is(err, &esperr.Error{Code: 0x107}) {
		t.Errorf("Read error = %v", err)
	}
	f.mvRet = 0x107
	if _, err := ReadMillivolts(42); esperr.Code(err) != 0x107 {
		t.Errorf("ReadMillivolts error = %v", err)
	}
	f.verRet = 0x7F00
	if _, err := CaliEfuseVersion(); !errors.Is(err, &esperr.Error{Code: 0x7F00}) {
		t.Errorf("CaliEfuseVersion error = %v", err)
	}
}

func TestErrOfAllCodes(t *testing.T) {
	initSentinels()
	cases := []struct {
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
	}
	for _, c := range cases {
		if err := errOf(c.code); !errors.Is(err, c.want) {
			t.Errorf("errOf(%#x) = %v, want %v", c.code, err, c.want)
		}
	}
	if err := errOf(0x55); esperr.Code(err) != 0x55 {
		t.Errorf("errOf(0x55) = %v", err)
	}
}

func TestEfuseExtraction(t *testing.T) {
	// adcEfuseWeights: ideal table plus raw*1000 for the 7 efuse fields.
	read := func(addr uintptr, bit, width uint32) uint32 {
		if addr != 0x600c0000 {
			t.Errorf("unexpected efuse word address %#x", addr)
		}
		return 1 << (bit % 7) & ((1 << width) - 1)
	}
	w := adcEfuseWeights(0, read, 0x600c0000)
	for i := 0; i < 7; i++ {
		raw := read(0x600c0000, adcEfuseWeightBits[0][i], adcEfuseWeightLen[i])
		if w[i] != adcIdealWeights[i]+int32(raw)*1000 {
			t.Errorf("weight[%d] = %d, want %d", i, w[i], adcIdealWeights[i]+int32(raw)*1000)
		}
	}
	for i := 7; i < 17; i++ {
		if w[i] != adcIdealWeights[i] {
			t.Errorf("ideal weight[%d] = %d, want %d", i, w[i], adcIdealWeights[i])
		}
	}

	// adcLineFittingParams: unburnt version yields the nominal scale.
	k, b := adcLineFittingParams(0, 0, 0, func(uintptr, uint32, uint32) uint32 { return 0 }, 0)
	if k != adcEfuseCaliScale || b != 0 {
		t.Errorf("nominal params = %d, %d", k, b)
	}
	// Burnt version: k = raw + bias; b is sign-magnitude (bit 9 = sign).
	readP := func(addr uintptr, bit, width uint32) uint32 {
		if bit == adcEfuseLineFittingKBits[1][1] {
			return 100
		}
		if bit == adcEfuseLineFittingBBits[1][1] {
			return (1 << 9) | 42 // negative 42
		}
		return 0
	}
	k, b = adcLineFittingParams(1, 1, 1, readP, 0x600c1000)
	if k != 100+adcKBias || b != -42 {
		t.Errorf("burnt params = %d, %d", k, b)
	}
	// Positive b.
	k, b = adcLineFittingParams(1, 0, 0, func(uintptr, uint32, uint32) uint32 { return 7 }, 0)
	if k != 7+adcKBias || b != 7 {
		t.Errorf("positive b params = %d, %d", k, b)
	}
}
