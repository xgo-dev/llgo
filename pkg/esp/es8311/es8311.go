// Package es8311 drives the Everest ES8311 mono audio codec over I2C.
//
// The ES8311 is the codec on the ESP32-S31 Function-CoreBoard-1 (I2C address
// 0x18, MCLK 4.096 MHz for 16 kHz audio, standard I2S 16-bit).  The driver
// is transport-only: callers bind an I2C device (pkg/esp/i2c) and pass it as
// a Transport, which keeps the register layer host-testable without a board.
//
// # Usage
//
//	bus, _ := i2c.NewBus(51, 50)
//	dev, _ := bus.Device(es8311.Addr, 100000)
//	codec, _ := es8311.New(dev)
//	_ = codec.Init(es8311.Config{SampleRate: 16000, MCLKHz: 4096000})
//	_ = codec.SetVolume(80)
//
// The init sequence is the audited 16 kHz configuration used by the board's
// audiocheck firmware: MCLK from the MCLK pin, 256x MCLK, standard I2S,
// 16-bit samples, mic PGA path enabled, DAC unmuted.  ConfigureSampleRate
// can switch rates using the ES8311 divider table; Init already applies the
// requested rate after the base sequence.
package es8311

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

const (
	// Addr is the 7-bit I2C address of the ES8311 on the official board.
	Addr uint8 = 0x18
	// ChipID is the value of register 0xFD on a live ES8311.
	ChipID uint8 = 0x83

	// DefaultSampleRate and DefaultMCLKHz are the audited 16 kHz setup.
	DefaultSampleRate = 16000
	DefaultMCLKHz     = 4096000
)

// Register addresses from the ES8311 register map.
const (
	RegReset    uint8 = 0x00
	RegClkMgr1  uint8 = 0x01
	RegClkMgr2  uint8 = 0x02
	RegClkMgr3  uint8 = 0x03
	RegClkMgr4  uint8 = 0x04
	RegClkMgr5  uint8 = 0x05
	RegClkMgr6  uint8 = 0x06
	RegClkMgr7  uint8 = 0x07
	RegClkMgr8  uint8 = 0x08
	RegSDPIn    uint8 = 0x09
	RegSDPOut   uint8 = 0x0A
	RegSystem0D uint8 = 0x0D
	RegSystem0E uint8 = 0x0E
	RegSystem12 uint8 = 0x12
	RegSystem13 uint8 = 0x13
	RegSystem14 uint8 = 0x14
	RegAdc15    uint8 = 0x15
	RegAdc16    uint8 = 0x16
	RegAdc17    uint8 = 0x17
	RegAdc1C    uint8 = 0x1C
	RegDac31    uint8 = 0x31
	RegDac32    uint8 = 0x32
	RegDac37    uint8 = 0x37
	RegChipID1  uint8 = 0xFD
)

// Error sentinels.  Transport failures are wrapped from the I2C transport so
// errors.Is can still match the underlying i2c sentinel.
var (
	ErrInvalidArg      = esperr.New("esp/es8311: invalid argument")
	ErrBadChip         = esperr.New("esp/es8311: unexpected chip id")
	ErrUnsupportedRate = esperr.New("esp/es8311: unsupported sample rate")
)

// Transport is the two-byte I2C register interface the codec needs.  A
// *i2c.Device satisfies it directly.
type Transport interface {
	Write(data []byte) error
	WriteRead(write, read []byte) error
}

// Config selects the codec clocking.  Zero values choose the 16 kHz board
// configuration (MCLK = 256 * sample rate).
type Config struct {
	// SampleRate is the I2S sample rate in Hz.  Zero means 16000.
	SampleRate int
	// MCLKHz is the codec MCLK frequency in Hz.  Zero means 256*SampleRate.
	MCLKHz int
}

// MicGain is the ES8311 ADC PGA gain setting written to register 0x16.
type MicGain uint8

const (
	MicGain0dB  MicGain = 0
	MicGain6dB  MicGain = 1
	MicGain12dB MicGain = 2
	MicGain18dB MicGain = 3
	MicGain24dB MicGain = 4
	MicGain30dB MicGain = 5
	MicGain36dB MicGain = 6
	MicGain42dB MicGain = 7
)

// Codec is an ES8311 register client bound to a transport.
type Codec struct {
	dev Transport
}

// New wraps dev in a codec client.  A nil transport is rejected; the codec
// does not take ownership of the transport, so the caller closes the I2C
// device and bus after the codec is no longer used.
func New(dev Transport) (*Codec, error) {
	if dev == nil {
		return nil, esperr.Wrap("es8311: new", ErrInvalidArg)
	}
	return &Codec{dev: dev}, nil
}

type regValue struct {
	reg, val uint8
}

// initSeq is the audited 16 kHz board configuration (MCLK = 4.096 MHz,
// standard I2S, 16-bit, mic path and DAC enabled).
var initSeq = [...]regValue{
	{RegReset, 0x1F}, {RegReset, 0x00},
	{RegClkMgr1, 0x3F}, {RegClkMgr2, 0x00},
	{RegClkMgr3, 0x10}, {RegClkMgr4, 0x20}, {RegClkMgr5, 0x00},
	{RegClkMgr6, 0x03}, {RegClkMgr7, 0x00}, {RegClkMgr8, 0xFF},
	{RegSDPIn, 0x0C}, {RegSDPOut, 0x0C},
	{RegSystem14, 0x1A}, {RegAdc15, 0x40}, {RegAdc16, 0x04}, {RegAdc17, 0xC8},
	{RegDac32, 0xBF},
	{RegSystem0D, 0x01}, {RegSystem0E, 0x02},
	{RegSystem12, 0x00}, {RegSystem13, 0x10},
	{RegAdc1C, 0x6A}, {RegDac37, 0x08},
	{RegReset, 0x80}, {RegDac31, 0x00},
}

// Probe reads the chip ID register and verifies it is an ES8311.
func (c *Codec) Probe() (uint8, error) {
	id, err := c.ReadReg(RegChipID1)
	if err != nil {
		return 0, err
	}
	if id != ChipID {
		return id, esperr.Wrap("es8311: probe", ErrBadChip)
	}
	return id, nil
}

// Init probes the codec, writes the board init sequence, and configures the
// requested sample rate/MCLK.  The sample rate and MCLK must have an entry
// in the ES8311 divider table; otherwise ErrUnsupportedRate is returned
// before any register is touched.
func (c *Codec) Init(cfg Config) error {
	if c == nil || c.dev == nil {
		return esperr.Wrap("es8311: init", ErrInvalidArg)
	}
	rate := cfg.SampleRate
	if rate == 0 {
		rate = DefaultSampleRate
	}
	mclk := cfg.MCLKHz
	if mclk == 0 {
		mclk = 256 * rate
	}
	if rate <= 0 || mclk <= 0 {
		return esperr.Wrap("es8311: init", ErrInvalidArg)
	}
	if _, ok := lookupCoeff(mclk, rate); !ok {
		return esperr.Wrap("es8311: init", ErrUnsupportedRate)
	}
	if _, err := c.Probe(); err != nil {
		return err
	}
	for _, w := range initSeq {
		if err := c.WriteReg(w.reg, w.val); err != nil {
			return err
		}
	}
	return c.ConfigureSampleRate(mclk, rate)
}

// ConfigureSampleRate programs the clock manager divider registers for an
// MCLK/sample-rate pair from the ES8311 coefficient table.
func (c *Codec) ConfigureSampleRate(mclkHz, sampleRate int) error {
	if c == nil || c.dev == nil {
		return esperr.Wrap("es8311: configure sample rate", ErrInvalidArg)
	}
	if mclkHz <= 0 || sampleRate <= 0 {
		return esperr.Wrap("es8311: configure sample rate", ErrInvalidArg)
	}
	co, ok := lookupCoeff(mclkHz, sampleRate)
	if !ok {
		return esperr.Wrap("es8311: configure sample rate", ErrUnsupportedRate)
	}
	// Register 0x02: preserve the low divider bits, set pre-divider and
	// pre-multiplier.
	if err := c.updateReg(RegClkMgr2, 0x07,
		uint8((co.preDiv-1)<<5)|(co.preMulti<<3)); err != nil {
		return err
	}
	// Register 0x03: ADC OSR and single/double speed mode.
	if err := c.updateReg(RegClkMgr3, 0x80,
		(co.fsMode<<6)|co.adcOsr); err != nil {
		return err
	}
	// Register 0x04: DAC OSR.
	if err := c.updateReg(RegClkMgr4, 0x80, co.dacOsr); err != nil {
		return err
	}
	// Register 0x05: ADC and DAC clock dividers.
	if err := c.WriteReg(RegClkMgr5,
		((co.adcDiv-1)<<4)|(co.dacDiv-1)); err != nil {
		return err
	}
	// Register 0x06: BCLK divider (0 means divide by 1).
	bclk := co.bclkDiv
	if bclk < 19 {
		bclk--
	}
	if err := c.updateReg(RegClkMgr6, 0xE0, bclk); err != nil {
		return err
	}
	// Registers 0x07/0x08: LRCK divider high and low bytes.
	if err := c.updateReg(RegClkMgr7, 0xC0, co.lrckH); err != nil {
		return err
	}
	return c.WriteReg(RegClkMgr8, co.lrckL)
}

// updateReg reads a register, preserves keepMask bits and writes value in the
// remaining bits.
func (c *Codec) updateReg(reg, keepMask, value uint8) error {
	old, err := c.ReadReg(reg)
	if err != nil {
		return err
	}
	return c.WriteReg(reg, (old&keepMask)|value)
}

// ReadReg reads one 8-bit register.
func (c *Codec) ReadReg(reg uint8) (uint8, error) {
	if c == nil || c.dev == nil {
		return 0, esperr.Wrap("es8311: read register", ErrInvalidArg)
	}
	var buf [1]byte
	if err := c.dev.WriteRead([]byte{reg}, buf[:]); err != nil {
		return 0, esperr.Wrap("es8311: read register", err)
	}
	return buf[0], nil
}

// WriteReg writes one 8-bit register.
func (c *Codec) WriteReg(reg, val uint8) error {
	if c == nil || c.dev == nil {
		return esperr.Wrap("es8311: write register", ErrInvalidArg)
	}
	if err := c.dev.Write([]byte{reg, val}); err != nil {
		return esperr.Wrap("es8311: write register", err)
	}
	return nil
}

// volumeToReg maps a 0..100 percentage to the ES8311 DAC volume register
// (0x32): 0 -> -40 dB, 50 -> -20 dB, 100 -> 0 dB (0xBF), 0.5 dB/step.
func volumeToReg(percent int) uint8 {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	return uint8(0xBF + (-80 + percent*4/5))
}

// SetVolume sets the DAC output volume as a percentage (0..100), clamped to
// the valid range.
func (c *Codec) SetVolume(percent int) error {
	if c == nil || c.dev == nil {
		return esperr.Wrap("es8311: set volume", ErrInvalidArg)
	}
	return c.WriteReg(RegDac32, volumeToReg(percent))
}

// SetMute mutes or unmutes the DAC output (register 0x31 bits 6:5).
func (c *Codec) SetMute(mute bool) error {
	if c == nil || c.dev == nil {
		return esperr.Wrap("es8311: set mute", ErrInvalidArg)
	}
	old, err := c.ReadReg(RegDac31)
	if err != nil {
		return err
	}
	v := old & 0x9F
	if mute {
		v |= 0x60
	}
	return c.WriteReg(RegDac31, v)
}

// SetMicGain selects the ADC PGA gain (register 0x16).
func (c *Codec) SetMicGain(gain MicGain) error {
	if c == nil || c.dev == nil {
		return esperr.Wrap("es8311: set mic gain", ErrInvalidArg)
	}
	if gain > MicGain42dB {
		return esperr.Wrap("es8311: set mic gain", ErrInvalidArg)
	}
	return c.WriteReg(RegAdc16, uint8(gain))
}
