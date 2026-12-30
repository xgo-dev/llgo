// Package rmt drives the ESP32-S31 RMT (remote control transceiver) from
// llgo-compiled Go code.
//
// It follows the pkg/esp package template (see pkg/esp/README.md): a pure-Go
// validation/state layer plus a register-level baremetal backend chosen by
// build tags, with an injectable host stub for tests. No ESP-IDF, no FreeRTOS
// and no C glue are involved on the baremetal target.
//
// # Hardware this API is shaped by
//
// The S31's and S3's RMT has eight channels in one group: TX0..TX3
// (channels 0..3) transmit and RX0..RX3 (channels 4..7) receive. The C3 has
// the legacy four-channel controller: only TX0/TX1 and RX0/RX1 exist, and
// TX2+ / RX2+ are refused with ErrBadChannel. Each channel owns 48 words of
// RMT memory; one word is a symbol of two (level, duration) pairs:
//
//	bits [14:0]  duration0, bit 15 level0
//	bits [30:16] duration1, bit 31 level1
//
// This package fixes the RMT tick to 10 MHz (100 ns) by clocking the group
// from the 40 MHz crystal through a divide-by-4 group prescaler. Symbol
// durations are in those ticks: 0..32767, so one symbol covers up to 3.27 ms.
// A channel's memory holds 48 words (MaxSymbols); Send appends the
// zero-duration EOF marker the transmitter needs, so one call carries up to
// MaxSendSymbols (47) payload symbols.
//
// # Polling, no interrupts
//
// The baremetal runtime has no user ISR surface, so the backend polls the
// RMT interrupt raw status: Send waits for the channel's TX_END bit and
// Receive for its RX_END bit (the receiver declares the line idle after its
// idle threshold). Send blocks until the symbols are on the wire; Receive
// returns ErrTimeout if the end bit does not arrive within timeoutMs.
//
// # Usage
//
//	if err := rmt.ConfigureTX(rmt.TX0, 5); err != nil { ... }
//	err := rmt.Send(rmt.TX0, []rmt.Symbol{
//		{Dur0: 10, Level0: true, Dur1: 10, Level1: false}, // 1 us high, 1 us low
//	})
//	if err := rmt.ConfigureRX(rmt.RX0, 5); err != nil { ... }
//	n, err := rmt.Receive(rmt.RX0, buf, 100)
//
// # Errors
//
// Refusals made in Go carry the package's 0x7421..0x742F segment on
// Error.Code; a backend ESP_ERR_TIMEOUT becomes ErrTimeout (code 0x107 with
// its esp_err name); any other esp_err forwards as esperr.Coded with its esp_err
// name when known. Both match errors.Is.
package rmt

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// Package error segment: 0x7421..0x742F.
const (
	errNotConfigured  = 0x7421
	errBadChannel     = 0x7422
	errBadPin         = 0x7423
	errTooManySymbols = 0x7424
	errBadSymbol      = 0x7425
	errBufferTooSmall = 0x7426
	errBadTimeout     = 0x7427
)

var (
	ErrNotConfigured  *esperr.Error
	ErrBadChannel     *esperr.Error
	ErrBadPin         *esperr.Error
	ErrTooManySymbols *esperr.Error
	ErrBadSymbol      *esperr.Error
	ErrBufferTooSmall *esperr.Error
	ErrBadTimeout     *esperr.Error
	ErrTimeout        *esperr.Error
)

func initSentinels() {
	ErrNotConfigured = esperr.NewSentinel("esp/rmt: not configured", errNotConfigured, "")
	ErrBadChannel = esperr.NewSentinel("esp/rmt: bad channel", errBadChannel, "")
	ErrBadPin = esperr.NewSentinel("esp/rmt: bad pin", errBadPin, "")
	ErrTooManySymbols = esperr.NewSentinel("esp/rmt: too many symbols", errTooManySymbols, "")
	ErrBadSymbol = esperr.NewSentinel("esp/rmt: bad symbol", errBadSymbol, "")
	ErrBufferTooSmall = esperr.NewSentinel("esp/rmt: buffer too small", errBufferTooSmall, "")
	ErrBadTimeout = esperr.NewSentinel("esp/rmt: bad timeout", errBadTimeout, "")
	ErrTimeout = esperr.NewSentinel("esp/rmt: timeout", 0x107, "ESP_ERR_TIMEOUT")
}

func errOf(code int32) error {
	switch code {
	case 0:
		return nil
	case errNotConfigured:
		return ErrNotConfigured
	case errBadChannel:
		return ErrBadChannel
	case errBadPin:
		return ErrBadPin
	case errTooManySymbols:
		return ErrTooManySymbols
	case errBadSymbol:
		return ErrBadSymbol
	case errBufferTooSmall:
		return ErrBufferTooSmall
	case errBadTimeout:
		return ErrBadTimeout
	case 0x107:
		return ErrTimeout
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

// ResolutionHz is the fixed tick rate of this package: 10 MHz (100 ns per
// RMT tick), derived from the 40 MHz crystal by the group clock divider.
const ResolutionHz = 10_000_000

// MaxSymbols is the per-channel RMT memory size in symbols
// (SOC_RMT_MEM_WORDS_PER_CHANNEL = 48).
const MaxSymbols = 48

// MaxSendSymbols is the largest number of payload symbols one Send call can
// hold: the channel's 48-word memory also needs the zero-duration EOF marker
// that tells the transmitter where the sequence ends.
const MaxSendSymbols = MaxSymbols - 1

// MaxDuration is the largest duration a single symbol half can encode (the
// 15-bit duration field).
const MaxDuration = 32767

// Channel identifies one RMT channel. TX0..TX3 are transmit channels
// 0..3, RX0..RX3 are receive channels 4..7.
type Channel uint8

const (
	TX0 Channel = 0
	TX1 Channel = 1
	TX2 Channel = 2
	TX3 Channel = 3
	RX0 Channel = 4
	RX1 Channel = 5
	RX2 Channel = 6
	RX3 Channel = 7
)

// Symbol is one RMT symbol: two consecutive (level, duration) halves.
// Durations are in RMT ticks (100 ns) and must be <= MaxDuration.
type Symbol struct {
	Dur0   uint16
	Level0 bool
	Dur1   uint16
	Level1 bool
}

// symbolWord encodes a Symbol into the hardware's 32-bit word layout.
func symbolWord(s Symbol) uint32 {
	w := uint32(s.Dur0&0x7FFF) | uint32(s.Dur1&0x7FFF)<<16
	if s.Level0 {
		w |= 1 << 15
	}
	if s.Level1 {
		w |= 1 << 31
	}
	return w
}

// wordSymbol decodes a hardware word into a Symbol.
func wordSymbol(w uint32) Symbol {
	return Symbol{
		Dur0:   uint16(w & 0x7FFF),
		Level0: w&(1<<15) != 0,
		Dur1:   uint16((w >> 16) & 0x7FFF),
		Level1: w&(1<<31) != 0,
	}
}

var (
	s_txConfigured [4]bool
	s_rxConfigured [4]bool
)

func validPin(pin int32) bool { return pin >= 0 && pin < 64 }

// ConfigureTX configures a transmit channel: its clock divider, one memory
// block (48 symbols), idle-low output, pointer reset and GPIO matrix routing
// to pin. The channel is ready for Send afterwards.
func ConfigureTX(ch Channel, pin int32) error {
	initSentinels()
	if ch > TX3 {
		return ErrBadChannel
	}
	if !validPin(pin) {
		return ErrBadPin
	}
	if code := configTX_(int32(ch), pin); code != 0 {
		return errOf(code)
	}
	s_txConfigured[ch] = true
	return nil
}

// ConfigureRX configures a receive channel: its clock divider, one memory
// block, idle threshold, pointer reset and GPIO matrix input routing from
// pin. The channel is ready for Receive afterwards.
func ConfigureRX(ch Channel, pin int32) error {
	initSentinels()
	if ch < RX0 || ch > RX3 {
		return ErrBadChannel
	}
	if !validPin(pin) {
		return ErrBadPin
	}
	if code := configRX_(int32(ch), pin); code != 0 {
		return errOf(code)
	}
	s_rxConfigured[ch-RX0] = true
	return nil
}

// Send transmits syms on a configured TX channel and blocks until the
// hardware signals end-of-transmission. The list must hold 1..MaxSymbols
// symbols, each half with a duration <= MaxDuration.
func Send(ch Channel, syms []Symbol) error {
	initSentinels()
	if ch > TX3 {
		return ErrBadChannel
	}
	if !s_txConfigured[ch] {
		return ErrNotConfigured
	}
	if len(syms) == 0 {
		return ErrBadSymbol
	}
	if len(syms) > MaxSendSymbols {
		return ErrTooManySymbols
	}
	words := make([]uint32, len(syms))
	for i, s := range syms {
		if s.Dur0 > MaxDuration || s.Dur1 > MaxDuration {
			return ErrBadSymbol
		}
		words[i] = symbolWord(s)
	}
	return errOf(send_(int32(ch), words))
}

// Receive waits up to timeoutMs milliseconds for one reception on a
// configured RX channel and returns the decoded symbols in buf. The receiver
// finishes when the input stays idle for its idle threshold. A timeout with
// nothing finished reports ErrTimeout; a reception larger than buf reports
// ErrBufferTooSmall (no symbols are returned in that case).
func Receive(ch Channel, buf []Symbol, timeoutMs int32) (int, error) {
	initSentinels()
	if ch < RX0 || ch > RX3 {
		return 0, ErrBadChannel
	}
	if !s_rxConfigured[ch-RX0] {
		return 0, ErrNotConfigured
	}
	if timeoutMs < 0 {
		return 0, ErrBadTimeout
	}
	if len(buf) == 0 {
		return 0, ErrBufferTooSmall
	}
	words := make([]uint32, len(buf))
	var n int32
	if code := receive_(int32(ch), words, timeoutMs, &n); code != 0 {
		return 0, errOf(code)
	}
	if n < 0 || int(n) > len(buf) {
		return 0, ErrBufferTooSmall
	}
	for i := 0; i < int(n); i++ {
		buf[i] = wordSymbol(words[i])
	}
	return int(n), nil
}
