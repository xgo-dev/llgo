// Package pcnt drives the ESP32-S31 pulse counter (PCNT) from llgo-compiled
// Go code.
//
// It follows the pkg/esp package template (see pkg/esp/README.md): a pure-Go
// validation/state layer plus a register-level baremetal backend chosen by
// build tags, with an injectable host stub for tests. No ESP-IDF, no FreeRTOS
// and no C glue are involved on the baremetal target.
//
// # Hardware this API is shaped by
//
// The S31 has two PCNT instances (PCNT0 and PCNT1), four units each, and two
// channels per unit. This package numbers the units 0..7: Unit0..Unit3 belong
// to PCNT0, Unit4..Unit7 to PCNT1. The S3 has one instance (Unit0..Unit3).
// The C3 has no PCNT peripheral at all: its build keeps the honest stub, so
// every call reports ErrUnsupported. A unit has a signed 16-bit counter, a
// high limit (> 0) and a low limit (< 0). Reaching either limit resets the
// counter to zero; the limit comparison takes effect after Clear.
//
// Each unit channel has an edge signal (pulse input) and a level signal
// (control input). The edge action says what a positive or negative edge does
// (EdgeIncrement, EdgeDecrement, EdgeNone); the level action says how the
// control input modifies it while high/low (LevelNoChange, LevelInvert,
// LevelInhibit). A pin of -1 selects a virtual constant input whose level is
// Config's VirtEdgeHigh/VirtLevelHigh.
//
// # Usage
//
//	if err := pcnt.Init(pcnt.Unit0, pcnt.DefaultConfig()); err != nil { ... }
//	err := pcnt.ConfigChannel(pcnt.Unit0, pcnt.Channel0, pcnt.ChannelConfig{
//		EdgePin: 4,
//		PosEdge: pcnt.EdgeIncrement,
//	})
//	if err := pcnt.Start(pcnt.Unit0); err != nil { ... }
//	n, err := pcnt.Count(pcnt.Unit0)
//	if err := pcnt.Deinit(pcnt.Unit0); err != nil { ... }
//
// # Errors
//
// Refusals made in Go carry the package's 0x7411..0x741F segment on
// Error.Code; backend esp_err codes are forwarded as esperr.Coded with their
// esp_err name when known. Both match errors.Is.
package pcnt

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// Package error segment: 0x7411..0x741F.
const (
	errNotInit     = 0x7411
	errBadUnit     = 0x7412
	errBadChannel  = 0x7413
	errBadPin      = 0x7414
	errBadAction   = 0x7415
	errBadConfig   = 0x7416
	errAlreadyInit = 0x7417
)

// Package sentinels, built in initSentinels (llgo does not run package init,
// so every entry point calls it).
var (
	ErrNotInit     *esperr.Error
	ErrBadUnit     *esperr.Error
	ErrBadChannel  *esperr.Error
	ErrBadPin      *esperr.Error
	ErrBadAction   *esperr.Error
	ErrBadConfig   *esperr.Error
	ErrAlreadyInit *esperr.Error
)

func initSentinels() {
	ErrNotInit = esperr.NewSentinel("esp/pcnt: not initialized", errNotInit, "")
	ErrBadUnit = esperr.NewSentinel("esp/pcnt: bad unit", errBadUnit, "")
	ErrBadChannel = esperr.NewSentinel("esp/pcnt: bad channel", errBadChannel, "")
	ErrBadPin = esperr.NewSentinel("esp/pcnt: bad pin", errBadPin, "")
	ErrBadAction = esperr.NewSentinel("esp/pcnt: bad channel action", errBadAction, "")
	ErrBadConfig = esperr.NewSentinel("esp/pcnt: bad configuration", errBadConfig, "")
	ErrAlreadyInit = esperr.NewSentinel("esp/pcnt: already initialized", errAlreadyInit, "")
}

func errOf(code int32) error {
	switch code {
	case 0:
		return nil
	case errNotInit:
		return ErrNotInit
	case errBadUnit:
		return ErrBadUnit
	case errBadChannel:
		return ErrBadChannel
	case errBadPin:
		return ErrBadPin
	case errBadAction:
		return ErrBadAction
	case errBadConfig:
		return ErrBadConfig
	case errAlreadyInit:
		return ErrAlreadyInit
	}
	return esperr.Coded(code, espErrName(code))
}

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

// Unit identifies one PCNT unit: Unit0..Unit3 are PCNT0's units, Unit4..
// Unit7 are PCNT1's.
type Unit uint8

const (
	Unit0 Unit = 0
	Unit1 Unit = 1
	Unit2 Unit = 2
	Unit3 Unit = 3
	Unit4 Unit = 4
	Unit5 Unit = 5
	Unit6 Unit = 6
	Unit7 Unit = 7

	MaxUnits = 8
)

// Channel identifies one of a unit's two channels.
type Channel uint8

const (
	Channel0 Channel = 0
	Channel1 Channel = 1
)

// EdgeAction selects what an edge on the pulse input does to the counter.
type EdgeAction uint8

const (
	EdgeNone      EdgeAction = 0 // no effect
	EdgeIncrement EdgeAction = 1 // increment the counter
	EdgeDecrement EdgeAction = 2 // decrement the counter
)

// LevelAction selects how the control input modifies the edge actions.
type LevelAction uint8

const (
	LevelNoChange LevelAction = 0 // no modification
	LevelInvert   LevelAction = 1 // invert increase/decrease
	LevelInhibit  LevelAction = 2 // inhibit counter modification
)

// Config configures a PCNT unit at Init time. HighLimit must be > 0, LowLimit
// < 0, both within the hardware's signed 16-bit range. FilterCycles enables
// the unit's input glitch filter with that threshold in APB clock cycles
// (0..1023); 0 disables the filter. Use DefaultConfig for the full-range
// counter with the filter disabled.
type Config struct {
	HighLimit    int32
	LowLimit     int32
	FilterCycles uint16
}

// DefaultConfig returns the widest counter range (high 32767, low -32768)
// with the glitch filter disabled.
func DefaultConfig() Config {
	return Config{HighLimit: 32767, LowLimit: -32768}
}

// ChannelConfig configures one unit channel. A pin of -1 (PinNone) selects a
// virtual constant input at VirtEdgeHigh / VirtLevelHigh instead of a GPIO.
type ChannelConfig struct {
	// EdgePin is the pulse input GPIO, or -1 for a virtual constant.
	EdgePin int32
	// LevelPin is the control input GPIO, or -1 for a virtual constant.
	LevelPin int32
	// PosEdge and NegEdge are the counter actions on the pulse input.
	PosEdge EdgeAction
	NegEdge EdgeAction
	// HighLevel and LowLevel are the control actions while the level input
	// is high/low.
	HighLevel LevelAction
	LowLevel  LevelAction
	// InvertEdge / InvertLevel invert the corresponding input in the GPIO
	// matrix.
	InvertEdge  bool
	InvertLevel bool
	// VirtEdgeHigh / VirtLevelHigh give the virtual constant levels used
	// when the corresponding pin is -1.
	VirtEdgeHigh  bool
	VirtLevelHigh bool
}

// PinNone tells ChannelConfig to use a virtual constant input.
const PinNone = -1

var s_unitInit [MaxUnits]bool

func validPin(pin int32) bool { return pin >= 0 && pin < 64 }

// Init brings up a PCNT unit: enables the group's clock and reset, disables
// all events and the glitch filter, programs the high/low limits, pauses and
// clears the counter. A unit already initialized is refused with
// ErrAlreadyInit - Deinit first to re-initialize.
func Init(u Unit, cfg Config) error {
	initSentinels()
	if u >= MaxUnits {
		return ErrBadUnit
	}
	if cfg.HighLimit <= 0 || cfg.HighLimit > 32767 ||
		cfg.LowLimit >= 0 || cfg.LowLimit < -32768 ||
		cfg.FilterCycles > 1023 {
		return ErrBadConfig
	}
	if s_unitInit[u] {
		return ErrAlreadyInit
	}
	if code := init_(int32(u), cfg.HighLimit, cfg.LowLimit, uint32(cfg.FilterCycles)); code != 0 {
		return errOf(code)
	}
	s_unitInit[u] = true
	return nil
}

// ConfigChannel configures one channel of an initialized unit: the pulse and
// control input routing (GPIO or virtual constant) and the edge/level
// counter actions.
func ConfigChannel(u Unit, ch Channel, cfg ChannelConfig) error {
	initSentinels()
	if u >= MaxUnits {
		return ErrBadUnit
	}
	if ch > Channel1 {
		return ErrBadChannel
	}
	if !s_unitInit[u] {
		return ErrNotInit
	}
	if cfg.EdgePin < PinNone || (cfg.EdgePin != PinNone && !validPin(cfg.EdgePin)) {
		return ErrBadPin
	}
	if cfg.LevelPin < PinNone || (cfg.LevelPin != PinNone && !validPin(cfg.LevelPin)) {
		return ErrBadPin
	}
	if cfg.PosEdge > EdgeDecrement || cfg.NegEdge > EdgeDecrement ||
		cfg.HighLevel > LevelInhibit || cfg.LowLevel > LevelInhibit {
		return ErrBadAction
	}
	code := configChannel_(int32(u), int32(ch),
		cfg.EdgePin, cfg.LevelPin,
		int32(cfg.PosEdge), int32(cfg.NegEdge),
		int32(cfg.HighLevel), int32(cfg.LowLevel),
		boolInt(cfg.InvertEdge), boolInt(cfg.InvertLevel),
		boolInt(cfg.VirtEdgeHigh), boolInt(cfg.VirtLevelHigh))
	return errOf(code)
}

func boolInt(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

// Start resumes the unit's counter.
func Start(u Unit) error {
	initSentinels()
	if u >= MaxUnits {
		return ErrBadUnit
	}
	if !s_unitInit[u] {
		return ErrNotInit
	}
	return errOf(start_(int32(u)))
}

// Stop pauses the unit's counter.
func Stop(u Unit) error {
	initSentinels()
	if u >= MaxUnits {
		return ErrBadUnit
	}
	if !s_unitInit[u] {
		return ErrNotInit
	}
	return errOf(stop_(int32(u)))
}

// Clear resets the unit's counter to zero (and applies the configured
// limits).
func Clear(u Unit) error {
	initSentinels()
	if u >= MaxUnits {
		return ErrBadUnit
	}
	if !s_unitInit[u] {
		return ErrNotInit
	}
	return errOf(clear_(int32(u)))
}

// Count reads the unit's signed 16-bit counter.
func Count(u Unit) (int32, error) {
	initSentinels()
	if u >= MaxUnits {
		return 0, ErrBadUnit
	}
	if !s_unitInit[u] {
		return 0, ErrNotInit
	}
	var v int32
	if code := count_(int32(u), &v); code != 0 {
		return 0, errOf(code)
	}
	return v, nil
}

// Deinit tears the unit down: disables the backend state so the unit can be
// initialized again. Calling Deinit before Init reports ErrNotInit.
func Deinit(u Unit) error {
	initSentinels()
	if u >= MaxUnits {
		return ErrBadUnit
	}
	if !s_unitInit[u] {
		return ErrNotInit
	}
	if code := deinit_(int32(u)); code != 0 {
		return errOf(code)
	}
	s_unitInit[u] = false
	return nil
}
