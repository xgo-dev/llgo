package xatom

import (
	"errors"
	"testing"

	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
)

func TestPinMap(t *testing.T) {
	if I2CSDA != 3 || I2CSCL != 2 || ES8311Addr != 0x18 || AXP2101Addr != 0x35 || QMI8658Addr != 0x6B {
		t.Fatal("I2C constants")
	}
	if I2SMCLK != 6 || I2SBCLK != 7 || I2SWS != 9 || I2SDOUT != 10 || I2SDIN != 8 || PAAmp != 41 {
		t.Fatal("audio pins")
	}
	if ButtonPin != 5 || LEDPin != 40 || LEDCount != 4 || IMUIntPin != 42 {
		t.Fatal("gpio pins")
	}
	if ModemTX != 43 || ModemRX != 44 || ModemDTR != 21 || ModemPower != 45 {
		t.Fatal("modem pins")
	}
	if RadarTX != 17 || RadarRX != 18 || RadarDetect != 16 {
		t.Fatal("radar pins")
	}
	if PowerHold != 39 || NativeUSBDM != 19 || NativeUSBDP != 20 {
		t.Fatal("power/usb pins")
	}
}

func TestHostStubPaths(t *testing.T) {
	if err := HoldPower(); err == nil {
		t.Fatal("HoldPower expected stub error")
	}
	if err := ReleasePower(); err == nil {
		t.Fatal("ReleasePower expected stub error")
	}
	if err := InitAmp(); err == nil {
		t.Fatal("InitAmp expected stub error")
	}
	if err := SetAmp(true); err == nil {
		t.Fatal("SetAmp expected stub error")
	}
	if err := InitButton(); err == nil {
		t.Fatal("InitButton expected stub error")
	}
	_ = ButtonPressed()
	if _, err := OpenI2C(); err == nil {
		t.Fatal("OpenI2C expected stub error")
	}
}

func TestHelpersSuccessAndErrors(t *testing.T) {
	origDir, origLevel, origGet, origBus := pinSetDir, pinSetLevel, pinGetLevel, newI2CBus
	defer func() { pinSetDir, pinSetLevel, pinGetLevel, newI2CBus = origDir, origLevel, origGet, origBus }()

	var dirPins []gpio.Pin
	var levels []bool
	pinSetDir = func(p gpio.Pin, m gpio.Mode, pull gpio.Pull) error {
		dirPins = append(dirPins, p)
		return nil
	}
	pinSetLevel = func(p gpio.Pin, high bool) error {
		levels = append(levels, high)
		return nil
	}
	pinGetLevel = func(p gpio.Pin) bool { return true }
	if err := HoldPower(); err != nil {
		t.Fatal(err)
	}
	if err := ReleasePower(); err != nil {
		t.Fatal(err)
	}
	if err := InitAmp(); err != nil {
		t.Fatal(err)
	}
	if err := SetAmp(true); err != nil {
		t.Fatal(err)
	}
	if err := InitButton(); err != nil {
		t.Fatal(err)
	}
	if ButtonPressed() {
		t.Fatal("high level should be not pressed")
	}
	pinGetLevel = func(p gpio.Pin) bool { return false }
	if !ButtonPressed() {
		t.Fatal("low level should be pressed")
	}
	if len(dirPins) != 3 || dirPins[0] != gpio.Pin(PowerHold) || dirPins[1] != gpio.Pin(PAAmp) || dirPins[2] != gpio.Pin(ButtonPin) {
		t.Fatalf("dirPins = %v", dirPins)
	}
	if len(levels) != 4 || !levels[0] || levels[1] || levels[2] || !levels[3] {
		t.Fatalf("levels = %v", levels)
	}

	boom := errors.New("gpio")
	pinSetDir = func(p gpio.Pin, m gpio.Mode, pull gpio.Pull) error { return boom }
	if err := HoldPower(); !errors.Is(err, boom) {
		t.Fatalf("HoldPower err = %v", err)
	}
	if err := InitAmp(); !errors.Is(err, boom) {
		t.Fatalf("InitAmp err = %v", err)
	}
	if err := InitButton(); !errors.Is(err, boom) {
		t.Fatalf("InitButton err = %v", err)
	}
	pinSetDir = func(p gpio.Pin, m gpio.Mode, pull gpio.Pull) error { return nil }
	pinSetLevel = func(p gpio.Pin, high bool) error { return boom }
	if err := HoldPower(); !errors.Is(err, boom) {
		t.Fatalf("HoldPower level err = %v", err)
	}
	if err := InitAmp(); !errors.Is(err, boom) {
		t.Fatalf("InitAmp level err = %v", err)
	}
	if err := ReleasePower(); !errors.Is(err, boom) {
		t.Fatalf("ReleasePower err = %v", err)
	}
	if err := SetAmp(false); !errors.Is(err, boom) {
		t.Fatalf("SetAmp err = %v", err)
	}

	newI2CBus = func(sda, scl i2c.Pin) (*i2c.Bus, error) { return nil, boom }
	if _, err := OpenI2C(); !errors.Is(err, boom) {
		t.Fatalf("OpenI2C err = %v", err)
	}
	newI2CBus = func(sda, scl i2c.Pin) (*i2c.Bus, error) {
		if sda != I2CSDA || scl != I2CSCL {
			t.Fatalf("pins = %v %v", sda, scl)
		}
		return nil, nil
	}
	if b, err := OpenI2C(); err != nil || b != nil {
		t.Fatalf("OpenI2C ok = %v %v", b, err)
	}
}
