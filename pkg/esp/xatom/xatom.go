// Package xatom holds the board-level pin map and bring-up helpers for the
// xatom ESP32-S3 board (8 MB octal PSRAM, 16 MB quad flash, AXP2101 PMIC,
// QMI8658 IMU, ES8311 codec, WS2812 x4, ML307Y 4G and CEM5861G-M11 radar).
//
// The pin assignments follow the board's verified hardware notes.  Only the
// GPIO helpers live here; the device drivers are the sibling pkg/esp packages
// (axp2101, qmi8658, es8311, ml307, radar) and the generic bus drivers
// (i2c, i2s, uart, rmt).
//
// HoldPower must be called very early in main: GPIO39 is the power
// self-hold line and releasing it removes board power.  GPIO45 (modem
// supply) is an ESP32-S3 VDD_SPI strapping pin and is only driven after boot
// by ml307.Open/PowerOn.
package xatom

import (
	"github.com/xgo-dev/llgo/pkg/esp/gpio"
	"github.com/xgo-dev/llgo/pkg/esp/i2c"
)

// Shared I2C1 bus (SDA3 / SCL2, 400 kHz on the board).
const (
	I2CSDA = 3
	I2CSCL = 2
)

// Device addresses on the shared I2C bus.
const (
	ES8311Addr  = 0x18
	AXP2101Addr = 0x35
	QMI8658Addr = 0x6B
)

// ES8311 / I2S audio pins (standard Philips I2S, 16-bit).
const (
	I2SMCLK = 6
	I2SBCLK = 7
	I2SWS   = 9
	I2SDOUT = 10 // ESP -> codec (playback)
	I2SDIN  = 8  // codec -> ESP (microphone)
	PAAmp   = 41 // speaker amplifier enable, active high
)

// User button, status LEDs and IMU interrupt.
const (
	ButtonPin = 5  // active low, internal pull-up
	LEDPin    = 40 // WS2812 data, RMT 10 MHz, GRB, up to 4 pixels
	LEDCount  = 4
	IMUIntPin = 42
)

// ML307Y 4G module wiring.
const (
	ModemTX    = 43
	ModemRX    = 44
	ModemDTR   = 21 // low keeps the module awake
	ModemPower = 45 // supply enable, VDD_SPI strapping pin
)

// CEM5861G-M11 radar wiring.
const (
	RadarTX     = 17
	RadarRX     = 18
	RadarDetect = 16
)

// Power hold and native USB pins.
const (
	PowerHold   = 39 // high keeps board power; release to power off
	NativeUSBDM = 19
	NativeUSBDP = 20
)

// HoldPower asserts the GPIO39 power self-hold line.  Call it as early as
// possible after reset; on failure the board may lose power shortly after.
var (
	pinSetDir   = func(p gpio.Pin, m gpio.Mode, pull gpio.Pull) error { return p.SetDirection(m, pull) }
	pinSetLevel = func(p gpio.Pin, high bool) error { return p.SetLevel(high) }
	pinGetLevel = func(p gpio.Pin) bool { return p.GetLevel() }
	newI2CBus   = i2c.NewBus
)

func HoldPower() error {
	if err := pinSetDir(gpio.Pin(PowerHold), gpio.Output, gpio.PullNone); err != nil {
		return err
	}
	return pinSetLevel(gpio.Pin(PowerHold), true)
}

// ReleasePower drops the power self-hold line, removing board power.  It
// does not return on a battery-powered board.
func ReleasePower() error {
	return pinSetLevel(gpio.Pin(PowerHold), false)
}

// InitAmp configures the PA enable pin (GPIO41) low.  The amplifier is only
// raised while audio is actually playing to avoid idle hiss.
func InitAmp() error {
	p := gpio.Pin(PAAmp)
	if err := pinSetDir(p, gpio.Output, gpio.PullNone); err != nil {
		return err
	}
	return pinSetLevel(p, false)
}

// SetAmp enables or disables the speaker amplifier.
func SetAmp(on bool) error { return pinSetLevel(gpio.Pin(PAAmp), on) }

// InitButton configures the user key (GPIO5) as a pulled-up input.
func InitButton() error {
	return pinSetDir(gpio.Pin(ButtonPin), gpio.Input, gpio.PullUp)
}

// ButtonPressed reports whether the active-low user key is down.
func ButtonPressed() bool { return !pinGetLevel(gpio.Pin(ButtonPin)) }

// OpenI2C creates the board's shared I2C1 master bus on SDA3/SCL2.  Bind
// devices with Bus.Device(address, 400000).
func OpenI2C() (*i2c.Bus, error) {
	return newI2CBus(I2CSDA, I2CSCL)
}
