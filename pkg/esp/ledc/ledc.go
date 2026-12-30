// Package ledc drives the ESP32-S31/ESP32-S3/ESP32-C3 LEDPWM controller (LEDC) from
// llgo-compiled Go code.
//
// It follows the pkg/esp package template (see pkg/esp/README.md): a pure-Go
// validation/state layer plus a register-level baremetal backend chosen by
// build tags, with an injectable host stub for tests. No ESP-IDF, no FreeRTOS
// and no C glue are involved on the baremetal target.
//
// # Hardware this API is shaped by
//
// The S31's LEDC (the v2 controller, esp_hal_ledc/esp32s31) has four timers
// and eight channels in one group (LEDC0). A timer sets the PWM frequency and
// the resolution in bits (1..20); a channel selects one timer, a duty count in
// [0, 2^resolution] and an output GPIO. The channel's duty is compared against
// the timer's counter; the output goes high at hpoint (0 here) and low when
// the counter reaches duty.
//
// The timer clock on the S31 comes from a group-wide mux; this package fixes
// it to the 40 MHz crystal (XTAL), which is always on and needs no clock-tree
// setup. The timer divider is the 18-bit fixed-point value with eight
// fractional bits: divider = 40 MHz / (freqHz * 2^resolution), rounded to the
// nearest 1/256 and stored as divider<<8.
//
// Duty values are in timer ticks: 0 is permanently low, 2^resolution is
// permanently high. SetDuty also arms the channel's output (the IDF's
// sig_out_en + duty_start + para_up sequence); Stop disables the output and
// parks the pin at the requested idle level.
//
// # Usage
//
//	if err := ledc.ConfigureTimer(ledc.Timer0, ledc.TimerConfig{FreqHz: 1000, Resolution: 10}); err != nil { ... }
//	if err := ledc.ConfigureChannel(ledc.Channel0, 4, ledc.Timer0); err != nil { ... }
//	if err := ledc.SetDuty(ledc.Channel0, 512); err != nil { ... } // 50%
//	...
//	if err := ledc.Stop(ledc.Channel0, false); err != nil { ... }
//
// # Errors
//
// Refusals made in Go carry the package's 0x74xx segment on Error.Code (the
// 0x7400 block split between ledc/pcnt/rmt; 0x7401..0x740F belong to ledc).
// Backend esp_err codes are forwarded as esperr.Coded with their esp_err name
// when known (e.g. "ESP_ERR_INVALID_ARG (258)"). Both match errors.Is.
package ledc

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// Package error segment: 0x7401..0x740F (the 0x74xx block is split by
// package: ledc 0x7401.., pcnt 0x7411.., rmt 0x7421..).
const (
	errNotConfigured = 0x7401
	errBadTimer      = 0x7402
	errBadChannel    = 0x7403
	errBadPin        = 0x7404
	errBadFrequency  = 0x7405
	errBadResolution = 0x7406
	errBadDuty       = 0x7407
)

// Package sentinels. Built in initSentinels, called by every entry point:
// llgo does not run package init, and a var initializer cannot execute the
// cross-package esperr.NewSentinel call.
var (
	ErrNotConfigured *esperr.Error
	ErrBadTimer      *esperr.Error
	ErrBadChannel    *esperr.Error
	ErrBadPin        *esperr.Error
	ErrBadFrequency  *esperr.Error
	ErrBadResolution *esperr.Error
	ErrBadDuty       *esperr.Error
)

func initSentinels() {
	ErrNotConfigured = esperr.NewSentinel("esp/ledc: not configured", errNotConfigured, "")
	ErrBadTimer = esperr.NewSentinel("esp/ledc: bad timer", errBadTimer, "")
	ErrBadChannel = esperr.NewSentinel("esp/ledc: bad channel", errBadChannel, "")
	ErrBadPin = esperr.NewSentinel("esp/ledc: bad pin", errBadPin, "")
	ErrBadFrequency = esperr.NewSentinel("esp/ledc: frequency out of range", errBadFrequency, "")
	ErrBadResolution = esperr.NewSentinel("esp/ledc: resolution out of range", errBadResolution, "")
	ErrBadDuty = esperr.NewSentinel("esp/ledc: duty out of range", errBadDuty, "")
}

// errOf maps a backend result into the package's error vocabulary: 0 is
// success, the package segment codes become sentinels, and any other esp_err
// is forwarded with its esp_err name as the diagnostic annotation.
func errOf(code int32) error {
	switch code {
	case 0:
		return nil
	case errNotConfigured:
		return ErrNotConfigured
	case errBadTimer:
		return ErrBadTimer
	case errBadChannel:
		return ErrBadChannel
	case errBadPin:
		return ErrBadPin
	case errBadFrequency:
		return ErrBadFrequency
	case errBadResolution:
		return ErrBadResolution
	case errBadDuty:
		return ErrBadDuty
	}
	return esperr.Coded(code, espErrName(code))
}

// espErrName names the common esp_err codes a backend can report.
func espErrName(code int32) string {
	switch code {
	case 0x101:
		return "ESP_ERR_NO_MEM"
	case 0x102:
		return "ESP_ERR_INVALID_ARG"
	case 0x103:
		return "ESP_ERR_INVALID_STATE"
	case 0x104:
		return "ESP_ERR_INVALID_SIZE"
	case 0x105:
		return "ESP_ERR_NOT_FOUND"
	case 0x106:
		return "ESP_ERR_NOT_SUPPORTED"
	case 0x107:
		return "ESP_ERR_TIMEOUT"
	}
	return ""
}

// Timer identifies one of the S31's four PWM timers.
type Timer uint8

const (
	Timer0 Timer = 0
	Timer1 Timer = 1
	Timer2 Timer = 2
	Timer3 Timer = 3

	MaxTimers = 4
)

// Channel identifies one of the S31's eight PWM channels.
type Channel uint8

const (
	Channel0 Channel = 0
	Channel1 Channel = 1
	Channel2 Channel = 2
	Channel3 Channel = 3
	Channel4 Channel = 4
	Channel5 Channel = 5
	Channel6 Channel = 6
	Channel7 Channel = 7

	MaxChannels = 8
)

// MaxResolution is the widest duty counter the S31 LEDC supports
// (SOC_LEDC_TIMER_BIT_WIDTH = 20).
const MaxResolution = 20

// ledcSrcFreqHz is the fixed timer clock source this package uses: the S31's
// 40 MHz crystal (SOC_MOD_CLK_XTAL), selected on the LEDC group clock mux.
const ledcSrcFreqHz = 40_000_000

// TimerConfig describes one PWM timer. Frequency is the output period's
// frequency in Hz; Resolution is the duty counter's bit width (1..20).
type TimerConfig struct {
	FreqHz     uint32
	Resolution uint8
}

// timerDivider computes the LEDC timer divider for freqHz at res bits of duty
// resolution: divider(8 fractional bits) = round(40MHz * 256 / (freqHz *
// 2^res)). The hardware field is 18 bits (integer 1..1024), so the result
// must be in [256, 0x3FFFF]; anything outside is an unachievable setting.
func timerDivider(freqHz uint32, res uint32) (uint32, bool) {
	if freqHz == 0 || res == 0 || res > MaxResolution {
		return 0, false
	}
	den := uint64(freqHz) << res
	div := (uint64(ledcSrcFreqHz)<<8 + den/2) / den
	if div < 256 || div > 0x3FFFF {
		return 0, false
	}
	return uint32(div), true
}

// Per-instance configuration state: which timers have been configured (and at
// what resolution), and which channels have been bound to which timer. The
// state lives in Go so host tests exercise the same checks the baremetal
// build runs.
var (
	s_timerSet  [MaxTimers]bool
	s_timerRes  [MaxTimers]uint32
	s_chanSet   [MaxChannels]bool
	s_chanTimer [MaxChannels]Timer
)

// validPin reports whether pin is inside the S31's GPIO range. The backend
// repeats the exact chip check (62 pads with holes at 29 and 41).
func validPin(pin int32) bool {
	return pin >= 0 && pin < 64
}

// ConfigureTimer configures a timer with cfg: its frequency and duty
// resolution. It enables the LEDC group clock and the timer's power domain on
// the baremetal target and applies the divider and resolution with the
// hardware para_up handshake.
func ConfigureTimer(t Timer, cfg TimerConfig) error {
	initSentinels()
	if t >= MaxTimers {
		return ErrBadTimer
	}
	if cfg.Resolution < 1 || cfg.Resolution > MaxResolution {
		return ErrBadResolution
	}
	div, ok := timerDivider(cfg.FreqHz, uint32(cfg.Resolution))
	if !ok {
		return ErrBadFrequency
	}
	if code := configureTimer_(int32(t), div, uint32(cfg.Resolution)); code != 0 {
		return errOf(code)
	}
	s_timerSet[t] = true
	s_timerRes[t] = uint32(cfg.Resolution)
	return nil
}

// ConfigureChannel binds channel ch to timer t and routes the PWM output to
// pin. The channel starts with the output disabled (idle low); call SetDuty to
// arm it. Configuring the channel before its timer is refused with
// ErrNotConfigured.
func ConfigureChannel(ch Channel, pin int32, t Timer) error {
	initSentinels()
	if ch >= MaxChannels {
		return ErrBadChannel
	}
	if t >= MaxTimers {
		return ErrBadTimer
	}
	if !validPin(pin) {
		return ErrBadPin
	}
	if !s_timerSet[t] {
		return ErrNotConfigured
	}
	if code := configureChannel_(int32(ch), pin, int32(t)); code != 0 {
		return errOf(code)
	}
	s_chanSet[ch] = true
	s_chanTimer[ch] = t
	return nil
}

// SetDuty sets channel ch's duty count and arms its output. Duty ranges from
// 0 (always low) through 2^resolution (always high); a value outside the
// bound is refused with ErrBadDuty before any register is written.
func SetDuty(ch Channel, duty uint32) error {
	initSentinels()
	if ch >= MaxChannels {
		return ErrBadChannel
	}
	if !s_chanSet[ch] {
		return ErrNotConfigured
	}
	max := uint32(1) << s_timerRes[s_chanTimer[ch]]
	if duty > max {
		return ErrBadDuty
	}
	return errOf(setDuty_(int32(ch), duty))
}

// Stop disables channel ch's PWM output and parks its pin at idleHigh
// (false = low, true = high).
func Stop(ch Channel, idleHigh bool) error {
	initSentinels()
	if ch >= MaxChannels {
		return ErrBadChannel
	}
	if !s_chanSet[ch] {
		return ErrNotConfigured
	}
	var lvl int32
	if idleHigh {
		lvl = 1
	}
	return errOf(stop_(int32(ch), lvl))
}

// Duty reads channel ch's current duty count back from the hardware (the
// active duty register, in timer ticks). It requires the channel to be
// configured.
func Duty(ch Channel) (uint32, error) {
	initSentinels()
	if ch >= MaxChannels {
		return 0, ErrBadChannel
	}
	if !s_chanSet[ch] {
		return 0, ErrNotConfigured
	}
	var v uint32
	if code := readDuty_(int32(ch), &v); code != 0 {
		return 0, errOf(code)
	}
	return v, nil
}
