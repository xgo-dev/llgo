// Package dac drives the ESP32-S3 and ESP32-S31 8-bit DACs from
// llgo-compiled Go code.
//
// # Chips
//
// The two supported chips expose the DAC through different blocks:
//
//   - ESP32-S3: two 8-bit RTC DAC channels on GPIO17 (channel 0) and GPIO18
//     (channel 1), controlled by the RTC_IO PAD_DAC registers. The data is a
//     straight 8-bit linear code (0..255), powered through XPD_DAC with
//     DAC_XPD_FORCE.
//   - ESP32-S31: two 12-bit DAC pads in the LP_DAC block at 0x2081a000.
//     Write scales the 8-bit linear code to the top 8 bits of the 12-bit
//     field (value << 4); the pad clock/reset lives in LP_PERICLKRST.
//
// The ESP32-C3 has no DAC. Builds for other targets (including the host)
// keep the same API and report ErrUnsupported.
//
// # Usage
//
//	if err := dac.Init(); err != nil { ... }
//	if err := dac.Enable(dac.Channel0); err != nil { ... }
//	if err := dac.Write(dac.Channel0, 128); err != nil { ... } // mid-scale
//	v, err := dac.Readback(dac.Channel0) // 128
//	if err := dac.Disable(dac.Channel0); err != nil { ... }
//
// Enable must run before Write/Disable; Write refuses a channel that is not
// enabled. Readback returns the last code written to the channel's register,
// which is useful for bring-up checks when a meter or scope is not attached.
package dac

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

const (
	errNotInit     = 0x7431
	errBadChannel  = 0x7432
	errNotEnabled  = 0x7433
	errUnsupported = 0x7F00
)

var (
	ErrNotInit     *esperr.Error
	ErrBadChannel  *esperr.Error
	ErrNotEnabled  *esperr.Error
	ErrUnsupported *esperr.Error
)

func initSentinels() {
	ErrNotInit = esperr.NewSentinel("esp/dac: not initialized", errNotInit, "")
	ErrBadChannel = esperr.NewSentinel("esp/dac: bad channel", errBadChannel, "")
	ErrNotEnabled = esperr.NewSentinel("esp/dac: channel not enabled", errNotEnabled, "")
	ErrUnsupported = esperr.NewSentinel("esp/dac: unsupported", errUnsupported, "")
}

func errOf(code int32) error {
	switch code {
	case 0:
		return nil
	case errNotInit:
		return ErrNotInit
	case errBadChannel:
		return ErrBadChannel
	case errNotEnabled:
		return ErrNotEnabled
	case errUnsupported:
		return ErrUnsupported
	}
	return esperr.Coded(code, "")
}

// Channel identifies one DAC output.
type Channel uint8

const (
	Channel0 Channel = 0
	Channel1 Channel = 1

	NumChannels = 2
)

func validChannel(ch Channel) bool { return ch < NumChannels }

var (
	s_inited  bool
	s_enabled [NumChannels]bool
	s_value   [NumChannels]uint8
)

// Init brings the DAC block up (clock/reset on the S31, a no-op on the S3).
// It is idempotent.
func Init() error {
	initSentinels()
	if s_inited {
		return nil
	}
	if err := errOf(init_()); err != nil {
		return err
	}
	s_inited = true
	return nil
}

// Enable powers up the selected pad and prepares its data path.
func Enable(ch Channel) error {
	initSentinels()
	if !s_inited {
		return ErrNotInit
	}
	if !validChannel(ch) {
		return ErrBadChannel
	}
	if s_enabled[ch] {
		return nil
	}
	if err := errOf(enable_(int32(ch))); err != nil {
		return err
	}
	s_enabled[ch] = true
	s_value[ch] = 0
	return nil
}

// Write sets the channel's 8-bit linear output code (0..255).
func Write(ch Channel, value uint8) error {
	initSentinels()
	if !s_inited {
		return ErrNotInit
	}
	if !validChannel(ch) {
		return ErrBadChannel
	}
	if !s_enabled[ch] {
		return ErrNotEnabled
	}
	if err := errOf(write_(int32(ch), value)); err != nil {
		return err
	}
	s_value[ch] = value
	return nil
}

// Disable powers down the channel. Disabling an already-disabled channel is
// a no-op.
func Disable(ch Channel) error {
	initSentinels()
	if !s_inited {
		return ErrNotInit
	}
	if !validChannel(ch) {
		return ErrBadChannel
	}
	if !s_enabled[ch] {
		return nil
	}
	if err := errOf(disable_(int32(ch))); err != nil {
		return err
	}
	s_enabled[ch] = false
	return nil
}

// Readback reads the 8-bit code currently held in the channel's data
// register. It does not measure the analog voltage.
func Readback(ch Channel) (uint8, error) {
	initSentinels()
	if !s_inited {
		return 0, ErrNotInit
	}
	if !validChannel(ch) {
		return 0, ErrBadChannel
	}
	var v uint8
	if err := errOf(readback_(int32(ch), &v)); err != nil {
		return 0, err
	}
	return v, nil
}
