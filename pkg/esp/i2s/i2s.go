// Package i2s drives ESP-IDF's new I2S driver in standard (Philips) mode
// from llgo-compiled Go code.
//
// It follows the pkg/esp package template (see the package wifi docs and
// pkg/esp/README.md). Scope: i2s_std.h only, 16/32-bit samples, mono or
// stereo. Every driver call here is synchronous and bounded by a transfer
// timeout, so there is no mailbox: each method maps to one glue call whose
// esp_err result is wrapped as the family's shared error value (nil =
// ESP_OK, the code stays inspectable on the error).
//
// # Usage
//
//	ch, e := i2s.NewChannel(true)                      // TX; false = RX
//	e = ch.ConfigureStd(i2s.StdConfig{
//		MCLK: -1, BCLK: 4, WS: 5, DOUT: 6, DIN: -1,
//		Bits: i2s.Bits16, Stereo: true, SampleRate: 44100,
//	})
//	  // pins mclk,bclk,ws,dout,din (-1 = unused), 16-bit stereo, 44.1 kHz
//	e = ch.Enable()
//	n, e := ch.Write(samples)                          // len(samples) bytes
//	e = ch.Disable()
//	e = ch.Close()
//
// Buffers are byte slices; the sample format is the C driver's native
// little-endian, slot-interleaved for stereo. Handles are opaque C pointers
// carried in Go as uintptr integers, so the GC never scans them.
//
// # Glue integration
//
// Copy glue/i2s_glue.c into your project's main component (WHOLE_ARCHIVE
// required); see pkg/esp/README.md for the two integration recipes.
package i2s

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// DefaultTimeoutMs bounds Write/Read transfers: the glue passes it to the
// driver, whose timeout_ms aborts with ESP_ERR_TIMEOUT instead of hanging
// the llgo scheduler forever.
const DefaultTimeoutMs = 1000

// ESP_ERR_INVALID_ARG: the code errOf wraps for Go-side misuse (nil or
// zero-value channel) before anything crosses into C; it stays a plain
// constant so the value remains comparable.
const ErrInvalidArg = 0x102

// errOf wraps a raw esp_err code as the error value this package returns
// (nil for ESP_OK). The Name stays empty - the esp_err naming table lives
// in the wifi package - but the code itself is the stable, inspectable
// identifier.
func errOf(code int32) error {
	if code == 0 {
		return nil
	}
	return &esperr.Error{Code: code}
}

// Bits selects the sample width (i2s_data_bit_width_t on the C side).
const (
	Bits16 uint32 = 16
	Bits32 uint32 = 32
)

// Pin identifies a GPIO by number (same numbering as the gpio package;
// each pkg/esp package is kept dependency-free, so this is a separate type).
type Pin int32

// Channel is one I2S TX or RX channel handle. Create it with NewChannel;
// the zero-value type is not usable.
type Channel struct {
	handle uintptr // opaque C i2s_chan_handle_t
}

// NewChannel allocates one channel on any free I2S port (DMA descriptor
// counts and the rest of the channel config stay in the C glue's
// I2S_CHANNEL_DEFAULT_CONFIG). tx = true allocates a transmit channel,
// false a receive channel. On error the Channel is nil and the error
// carries the esp_err code.
func NewChannel(tx bool) (*Channel, error) {
	return NewChannelRole(tx, RoleMaster)
}

// Role selects the clock role at channel creation. A master drives BCLK/WS
// (the normal case: the codec is a slave). A slave takes BCLK/WS as inputs
// and rides somebody else's clock - the shape playback needs when the wake
// engine already owns the codec's single I2S port as master: a second
// controller in slave mode reads the same pins and shares the 16 kHz frame
// clock without a second master fighting for them. On C3/S3, a second
// RoleMaster channel on the same port is demoted to hardware slave only
// when the peer is already running; a half-duplex pair that enables one
// direction at a time keeps the active direction as master.
type Role int32

const (
	RoleMaster Role = 0
	RoleSlave  Role = 1
)

// NewChannelRole is NewChannel with an explicit clock role.
func NewChannelRole(tx bool, role Role) (*Channel, error) {
	var c Channel
	if e := newChannel(&c.handle, txBool(tx), int32(role)); e != 0 {
		return nil, errOf(e)
	}
	return &c, nil
}

func txBool(tx bool) int32 {
	if tx {
		return 1
	}
	return 0
}

// StdConfig describes a standard (Philips) format setup for ConfigureStd.
type StdConfig struct {
	// MCLK is the master clock pin; -1 when the DAC/codec needs no master
	// clock.
	MCLK Pin
	// BCLK is the bit clock pin.
	BCLK Pin
	// WS is the word-select (left/right clock) pin.
	WS Pin
	// DOUT is the serial data out pin (TX); pass -1 for RX-only setups.
	DOUT Pin
	// DIN is the serial data in pin (RX); pass -1 for TX-only setups.
	DIN Pin
	// Bits is the sample width: Bits16 or Bits32.
	Bits uint32
	// Stereo selects two interleaved slots over one (mono).
	Stereo bool
	// SampleRate is the sample rate per slot, in Hz.
	SampleRate int32
}

// ConfigureStd configures the channel for standard (Philips) format: the
// Philips slot defaults (I2S_STD_PHILIPS_SLOT_DEFAULT_CONFIG), the 256x
// MCLK multiple and the clock source stay in the C glue. Pins: MCLK may be
// -1 when the DAC/codec needs no master clock; DOUT is TX-only, DIN
// RX-only - pass -1 for the one that is unused. Bits is Bits16 or Bits32,
// Stereo selects two interleaved slots over one (mono), SampleRate is the
// sample rate per slot.
func (c *Channel) ConfigureStd(cfg StdConfig) error {
	if c == nil || c.handle == 0 {
		return errOf(ErrInvalidArg)
	}
	slots := int32(0)
	if cfg.Stereo {
		slots = 1
	}
	return errOf(initStd(c.handle, int32(cfg.MCLK), int32(cfg.BCLK), int32(cfg.WS),
		int32(cfg.DOUT), int32(cfg.DIN), int32(cfg.Bits), slots, cfg.SampleRate))
}

// InitStd is the positional-argument form of ConfigureStd, kept so
// existing callers keep compiling.
//
// Deprecated: use ConfigureStd with a StdConfig.
func (c *Channel) InitStd(mclk, bclk, ws, dout, din Pin, bits uint32, stereo bool, sampleRateHz int32) error {
	return c.ConfigureStd(StdConfig{
		MCLK: mclk, BCLK: bclk, WS: ws, DOUT: dout, DIN: din,
		Bits: bits, Stereo: stereo, SampleRate: sampleRateHz,
	})
}

// TXRing reports how many of the TX DMA ring's descriptors are owned by the
// DMA (queued, not yet transmitted), the queued byte count and the fill
// cursor. Read-only diagnostic; (-1, -1, -1) on a host build or a non-TX /
// unused channel.
func (c *Channel) TXRing() (busy, bytes, fill int) {
	if c == nil || c.handle == 0 {
		return -1, -1, -1
	}
	b, n, f := txRing(c.handle)
	return int(b), int(n), int(f)
}

// Enable starts the channel's DMA and clocks (i2s_channel_enable).
func (c *Channel) Enable() error {
	if c == nil || c.handle == 0 {
		return errOf(ErrInvalidArg)
	}
	return errOf(enable(c.handle))
}

// Disable stops the channel (i2s_channel_disable).
func (c *Channel) Disable() error {
	if c == nil || c.handle == 0 {
		return errOf(ErrInvalidArg)
	}
	return errOf(disable(c.handle))
}

// Write blocks until the samples are queued into the DMA ring or the
// DefaultTimeoutMs budget runs out; n reports how many bytes were accepted.
func (c *Channel) Write(p []byte) (int, error) {
	if c == nil || c.handle == 0 {
		return 0, errOf(ErrInvalidArg)
	}
	if len(p) == 0 {
		return 0, nil
	}
	var n int32
	e := write(c.handle, &p[0], int32(len(p)), &n, DefaultTimeoutMs)
	return int(n), errOf(e)
}

// Read blocks until len(p) bytes of samples arrived or the DefaultTimeoutMs
// budget runs out; n reports how many bytes were filled.
func (c *Channel) Read(p []byte) (int, error) {
	if c == nil || c.handle == 0 {
		return 0, errOf(ErrInvalidArg)
	}
	if len(p) == 0 {
		return 0, nil
	}
	var n int32
	e := read(c.handle, &p[0], int32(len(p)), &n, DefaultTimeoutMs)
	return int(n), errOf(e)
}

// Close frees the channel (i2s_del_channel). The channel must be disabled
// first, or the driver reports an error. Idempotent, like the net
// package's conn Close: the first call performs the delete and consumes
// the channel (the handle is zeroed whether or not the driver reports an
// error); any later call on the same Channel - and a Close on a nil or
// zero-value Channel - reports ErrClosed (esperr.ErrClosed).
func (c *Channel) Close() error {
	if c == nil || c.handle == 0 {
		return esperr.ErrClosed
	}
	e := del(c.handle)
	c.handle = 0
	return errOf(e)
}
