// Package twai drives the ESP32 TWAI (CAN) controller from llgo-compiled Go
// code.
//
// It follows the pkg/esp package template (see pkg/esp/README.md): a pure-Go
// validation/configuration layer plus a register-level baremetal backend
// chosen by build tags, with an injectable host stub for tests. No ESP-IDF,
// no FreeRTOS and no C glue are involved on the baremetal target.
//
// # Hardware this API is shaped by
//
// ESP32-C3 and ESP32-S3 have one classic TWAI controller. ESP32-S31 has two
// TWAIFD controllers; this package drives them in classic CAN mode (11-bit
// and 29-bit identifiers, 0..8 data bytes). The register layouts differ
// completely, so each chip has its own register table and the two backends
// implement the same polling API.
//
// The driver is polled: no interrupts are enabled and no ISR surface is
// required. Send waits for the TX buffer to become free and reports the
// result; Receive polls the RX FIFO and returns ErrNoMessage when it is empty
// (ReceiveTimeout waits up to a timeout and returns ErrTimeout instead).
//
// # Modes
//
//   - ModeNormal: participate on a real CAN bus (needs a transceiver).
//   - ModeListenOnly: receive without transmitting or acknowledging frames.
//   - ModeSelfTest: self-test loopback. Every transmitted frame is received
//     by the same controller without an external transceiver or ACK. Classic
//     C3/S3 TWAI uses internal loopback; on S31 route TX and RX to the same
//     GPIO pad (or wire them together) so the pad loops TX back to RX. This is
//     how the baremetal demo exercises standard/extended frames, bitrates and
//     filters on a bare board.
//
// # Filtering
//
// Filter is a semantic ID/mask filter. The zero value accepts every frame.
// Otherwise Extended selects the frame format (standard frames are rejected
// when Extended is true and vice versa) and Mask bit 1 means "this ID bit
// must match" (bit 0 is don't care). The filter is programmed into the
// hardware acceptance filter and checked again in software when a frame is
// read, so malformed hardware acceptance in dual-format corners cannot leak a
// frame through.
//
// # Timeouts
//
// Timeout arguments are in milliseconds (int32), the unit the pkg/esp
// drivers use: the baremetal runtime has no stdlib time package. Zero gives
// a single non-blocking poll for ReceiveTimeout and the default budget for
// SendTimeout/RecoverBusOffTimeout.
//
// # Errors
//
// Refusals made in Go carry the package's 0x6F01..0x6F10 segment on
// Error.Code; other pkg/esp packages claim the 0x70xx..0x7Exx segments. A host
// build reports the conventional tag-stub code 0x7F00, exported as
// ErrUnsupported. All of them match errors.Is.
package twai

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// Package error segment: 0x6F01..0x6F11.
const (
	errNotInit       = 0x6F01
	errInvalidArg    = 0x6F02
	errBadController = 0x6F03
	errBadPin        = 0x6F04
	errBadMode       = 0x6F05
	errBadBitrate    = 0x6F06
	errBadTiming     = 0x6F07
	errBadFilter     = 0x6F08
	errBadFrame      = 0x6F09
	errAlreadyInit   = 0x6F0A
	errClosed        = 0x6F0B
	errTimeout       = 0x6F0C
	errNoMessage     = 0x6F0D
	errBusOff        = 0x6F0E
	errNotBusOff     = 0x6F0F
	errTxFailed      = 0x6F10
	errUnsupported   = 0x7F00
)

// Package sentinels, built in initSentinels. llgo does not run package init,
// so every entry point calls initSentinels before using one.
var (
	ErrNotInit       *esperr.Error
	ErrInvalidArg    *esperr.Error
	ErrBadController *esperr.Error
	ErrBadPin        *esperr.Error
	ErrBadMode       *esperr.Error
	ErrBadBitrate    *esperr.Error
	ErrBadTiming     *esperr.Error
	ErrBadFilter     *esperr.Error
	ErrBadFrame      *esperr.Error
	ErrAlreadyInit   *esperr.Error
	ErrClosed        *esperr.Error
	ErrTimeout       *esperr.Error
	ErrNoMessage     *esperr.Error
	ErrBusOff        *esperr.Error
	ErrNotBusOff     *esperr.Error
	ErrTxFailed      *esperr.Error
	ErrUnsupported   *esperr.Error
)

func initSentinels() {
	if ErrInvalidArg != nil {
		return
	}
	ErrNotInit = esperr.NewSentinel("esp/twai: not initialized", errNotInit, "")
	ErrInvalidArg = esperr.NewSentinel("esp/twai: invalid argument", errInvalidArg, "")
	ErrBadController = esperr.NewSentinel("esp/twai: bad controller", errBadController, "")
	ErrBadPin = esperr.NewSentinel("esp/twai: bad pin", errBadPin, "")
	ErrBadMode = esperr.NewSentinel("esp/twai: bad mode", errBadMode, "")
	ErrBadBitrate = esperr.NewSentinel("esp/twai: bad bitrate", errBadBitrate, "")
	ErrBadTiming = esperr.NewSentinel("esp/twai: bad timing", errBadTiming, "")
	ErrBadFilter = esperr.NewSentinel("esp/twai: bad filter", errBadFilter, "")
	ErrBadFrame = esperr.NewSentinel("esp/twai: bad frame", errBadFrame, "")
	ErrAlreadyInit = esperr.NewSentinel("esp/twai: already initialized", errAlreadyInit, "")
	ErrClosed = esperr.NewSentinel("esp/twai: closed", errClosed, "")
	ErrTimeout = esperr.NewSentinel("esp/twai: timeout", errTimeout, "")
	ErrNoMessage = esperr.NewSentinel("esp/twai: no message", errNoMessage, "")
	ErrBusOff = esperr.NewSentinel("esp/twai: bus-off", errBusOff, "")
	ErrNotBusOff = esperr.NewSentinel("esp/twai: not bus-off", errNotBusOff, "")
	ErrTxFailed = esperr.NewSentinel("esp/twai: transmit failed", errTxFailed, "")
	ErrUnsupported = esperr.NewSentinel("esp/twai: not supported on this build", errUnsupported, "")
}

func errOf(code int32) error {
	if code == 0 {
		return nil
	}
	switch code {
	case errNotInit:
		return ErrNotInit
	case errInvalidArg:
		return ErrInvalidArg
	case errBadController:
		return ErrBadController
	case errBadPin:
		return ErrBadPin
	case errBadMode:
		return ErrBadMode
	case errBadBitrate:
		return ErrBadBitrate
	case errBadTiming:
		return ErrBadTiming
	case errBadFilter:
		return ErrBadFilter
	case errBadFrame:
		return ErrBadFrame
	case errAlreadyInit:
		return ErrAlreadyInit
	case errClosed:
		return ErrClosed
	case errTimeout:
		return ErrTimeout
	case errNoMessage:
		return ErrNoMessage
	case errBusOff:
		return ErrBusOff
	case errNotBusOff:
		return ErrNotBusOff
	case errTxFailed:
		return ErrTxFailed
	case errUnsupported:
		return ErrUnsupported
	}
	return esperr.Coded(code, "")
}

// DefaultTimeout bounds Send and RecoverBusOff when no explicit timeout is
// supplied (milliseconds). A 125 kbit/s CAN frame takes a little over 1 ms,
// so 100 ms leaves ample room for a stalled bus or a short arbitration
// sequence.
const DefaultTimeout int32 = 100

// Controller identifies one TWAI controller. ESP32-C3 and ESP32-S3 have only
// Controller0; ESP32-S31 has Controller0 and Controller1.
type Controller uint8

const (
	Controller0 Controller = 0
	Controller1 Controller = 1
)

// Mode selects how the controller participates on the CAN bus.
type Mode uint8

const (
	// ModeNormal sends, receives and acknowledges frames.
	ModeNormal Mode = iota
	// ModeListenOnly receives without transmitting or acknowledging.
	ModeListenOnly
	// ModeSelfTest loops transmitted frames back without needing an external
	// transceiver or ACK. On S31 TX and RX must share one GPIO pad (or be
	// wired together); C3/S3 use internal loopback.
	ModeSelfTest
)

// Timing is an explicit bit-timing configuration. It overrides Config.Bitrate
// when non-nil. BRP is the bit-rate prescaler (classic TWAI: even 2..16384;
// S31: 1..255), PropSeg/TSEG1/TSEG2/SJW are in time quanta. PropSeg must be 0
// on C3/S3, whose classic TWAI hardware has no separate propagation segment.
// TripleSample is only meaningful on classic TWAI.
type Timing struct {
	BRP          uint16
	PropSeg      uint8
	TSEG1        uint8
	TSEG2        uint8
	SJW          uint8
	TripleSample bool
}

// resolvedTiming is the validated timing written to the hardware registers.
type resolvedTiming struct {
	brp          uint32
	propSeg      uint32
	tseg1        uint32
	tseg2        uint32
	sjw          uint32
	tripleSample bool
}

// timingLimits are the hardware limits of one controller family. The shared
// solver works on both families; only the limits and register encoding differ.
type timingLimits struct {
	brpMin   uint32
	brpMax   uint32
	brpEven  bool
	propMax  uint32
	tseg1Min uint32
	tseg1Max uint32
	tseg2Max uint32
	sjwMax   uint32
	maxTQ    uint32
}

var (
	classicTimingLimits = timingLimits{
		brpMin: 2, brpMax: 16384, brpEven: true,
		propMax: 0, tseg1Min: 1, tseg1Max: 16, tseg2Max: 8, sjwMax: 4, maxTQ: 25,
	}
	s31TimingLimits = timingLimits{
		brpMin: 1, brpMax: 255, brpEven: false,
		propMax: 127, tseg1Min: 0, tseg1Max: 63, tseg2Max: 63, sjwMax: 31, maxTQ: 254,
	}
)

// pollBudget bounds a register polling loop by both the cycle counter and an
// iteration count. The iteration cap keeps a loop bounded even if the cycle
// counter is frozen or wraps.
type pollBudget struct {
	reg    hwReg
	start  uint32
	budget uint32
	left   int
}

func newPollBudget(reg hwReg, timeoutUS uint32, minIter int, cyclesPerUS uint32) *pollBudget {
	b := uint64(timeoutUS) * uint64(cyclesPerUS)
	if b > 0xFFFFFFFF {
		b = 0xFFFFFFFF
	}
	left := int(timeoutUS) + 64
	if left < minIter {
		left = minIter
	}
	if timeoutUS == 0 {
		left = minIter
	}
	return &pollBudget{reg: reg, start: reg.cycles(), budget: uint32(b), left: left}
}

// more reports whether another poll iteration may run. It decrements the
// iteration allowance.
func (p *pollBudget) more() bool {
	if p.left <= 0 {
		return false
	}
	p.left--
	if p.budget == 0 {
		return true
	}
	return uint32(p.reg.cycles()-p.start) < p.budget
}

// resolveTiming validates explicit timing or derives a timing for bitrate
// from clockHz. It returns false when the request cannot be represented.
func resolveTiming(clockHz uint32, bitrate int, explicit *Timing, lim timingLimits) (resolvedTiming, bool) {
	if explicit != nil {
		brp := uint32(explicit.BRP)
		prop, t1, t2, sjw := uint32(explicit.PropSeg), uint32(explicit.TSEG1), uint32(explicit.TSEG2), uint32(explicit.SJW)
		if brp < lim.brpMin || brp > lim.brpMax || (lim.brpEven && brp&1 != 0) {
			return resolvedTiming{}, false
		}
		if prop > lim.propMax || t1 < lim.tseg1Min || t1 > lim.tseg1Max || t2 < 1 || t2 > lim.tseg2Max {
			return resolvedTiming{}, false
		}
		if sjw < 1 || sjw > lim.sjwMax || sjw > t2 || sjw > prop+t1 {
			return resolvedTiming{}, false
		}
		return resolvedTiming{brp: brp, propSeg: prop, tseg1: t1, tseg2: t2, sjw: sjw, tripleSample: explicit.TripleSample}, true
	}
	if bitrate <= 0 || clockHz == 0 {
		return resolvedTiming{}, false
	}
	clock := uint64(clockHz)
	br := uint64(bitrate)
	if clock%br != 0 {
		return resolvedTiming{}, false
	}
	cycles := clock / br
	best := resolvedTiming{}
	bestScore := int(^uint(0) >> 1)
	for tq := uint32(3); tq <= lim.maxTQ; tq++ {
		if cycles%uint64(tq) != 0 {
			continue
		}
		brp64 := cycles / uint64(tq)
		if brp64 < uint64(lim.brpMin) || brp64 > uint64(lim.brpMax) {
			continue
		}
		brp := uint32(brp64)
		if lim.brpEven && brp&1 != 0 {
			continue
		}
		maxT2 := lim.tseg2Max
		if tq-2 < maxT2 {
			maxT2 = tq - 2
		}
		for t2 := uint32(1); t2 <= maxT2; t2++ {
			rem := tq - 1 - t2 // prop + tseg1
			if rem < 1 {
				continue
			}
			var prop, t1 uint32
			if lim.propMax == 0 {
				prop = 0
				t1 = rem
			} else {
				prop = rem / 2
				if prop > lim.propMax {
					prop = lim.propMax
				}
				t1 = rem - prop
				if t1 > lim.tseg1Max {
					t1 = lim.tseg1Max
					if rem-t1 > lim.propMax {
						continue
					}
					prop = rem - t1
				}
			}
			if prop > lim.propMax || t1 < lim.tseg1Min || t1 > lim.tseg1Max {
				continue
			}
			sjw := uint32(4)
			if sjw > lim.sjwMax {
				sjw = lim.sjwMax
			}
			if sjw > t2 {
				sjw = t2
			}
			if sjw > prop+t1 {
				sjw = prop + t1
			}
			if sjw < 1 {
				continue
			}
			sp := (1 + prop + t1) * 1000 / tq
			diff := int(sp) - 800
			if diff < 0 {
				diff = -diff
			}
			pen := int(tq) - 20
			if pen < 0 {
				pen = -pen
			}
			score := diff + pen*2
			if score < bestScore {
				bestScore = score
				best = resolvedTiming{brp: brp, propSeg: prop, tseg1: t1, tseg2: t2, sjw: sjw}
			}
		}
	}
	if bestScore == int(^uint(0)>>1) {
		return resolvedTiming{}, false
	}
	return best, true
}

// Filter selects which received frames are accepted. The zero value accepts
// all frames. With a non-zero value, Extended selects standard (false) or
// extended (true) frames and Mask bits marked 1 must match ID.
type Filter struct {
	ID       uint32
	Mask     uint32
	Extended bool
}

func (f Filter) active() bool { return f.ID != 0 || f.Mask != 0 || f.Extended }

func validateFilter(f Filter) error {
	if f.Extended {
		if f.ID&^uint32(0x1fffffff) != 0 || f.Mask&^uint32(0x1fffffff) != 0 {
			return ErrBadFilter
		}
		return nil
	}
	if f.ID&^uint32(0x7ff) != 0 || f.Mask&^uint32(0x7ff) != 0 {
		return ErrBadFilter
	}
	return nil
}

// filterMatches applies the semantic filter in software. The hardware filter
// does the same match; this second check keeps the API contract exact across
// the classic TWAI and S31 TWAIFD filter layouts.
func filterMatches(f Filter, fr *Frame) bool {
	if !f.active() {
		return true
	}
	if fr.Extended != f.Extended {
		return false
	}
	if f.Extended {
		mask := f.Mask & 0x1fffffff
		return (fr.ID & mask) == (f.ID & mask)
	}
	mask := f.Mask & 0x7ff
	return (fr.ID & mask) == (f.ID & mask)
}

// Frame is one classic CAN frame (11-bit or 29-bit identifier, 0..8 data
// bytes). RTR frames carry no data. A received frame has Data allocated to the
// exact payload length (nil for RTR).
type Frame struct {
	ID       uint32
	Extended bool
	RTR      bool
	Data     []byte
}

func validateFrame(f *Frame) error {
	if f.Extended {
		if f.ID > 0x1fffffff {
			return ErrBadFrame
		}
	} else if f.ID > 0x7ff {
		return ErrBadFrame
	}
	if len(f.Data) > 8 {
		return ErrBadFrame
	}
	if f.RTR && len(f.Data) != 0 {
		return ErrBadFrame
	}
	return nil
}

// State is the controller's error-confinement state.
type State uint8

const (
	StateErrorActive State = iota
	StateErrorPassive
	StateBusOff
)

// Status is a snapshot of the controller state and error counters.
type Status struct {
	State        State
	TEC          uint16 // transmit error counter
	REC          uint16 // receive error counter
	ErrorWarning bool   // TEC or REC reached the error-warning limit
	ErrorPassive bool
	BusOff       bool
	RXOverrun    bool // data overrun since the last clear
	RXMissed     bool // classic TWAI missed-frame flag
	RXCount      int  // frames currently waiting in the RX FIFO
}

// Config configures one controller. Bitrate is used when Timing is nil; when
// Timing is non-nil it overrides Bitrate. TXPin may be -1 in ModeListenOnly
// (and RXPin may be -1 to feed a constant recessive level to the RX input).
type Config struct {
	Controller Controller
	TXPin      int32
	RXPin      int32
	Mode       Mode
	Bitrate    int
	Timing     *Timing
	Filter     Filter
}

// hwConfig is the resolved configuration handed to a chip backend.
type hwConfig struct {
	controller int
	txPin      int32
	rxPin      int32
	mode       Mode
	bitrate    int
	timing     *Timing
	filter     Filter
}

// hwReg is the register window a chip backend drives. Baremetal binds it to
// pkg/esp/internal/mmio; host tests bind a word map. cycles/delayUS give the
// polling loops a bounded, testable clock (the baremetal runtime owns the
// chip's cycle counter; a fake advances it on delayUS).
type hwReg interface {
	read(addr uintptr) uint32
	write(addr uintptr, v uint32)
	set(addr uintptr, mask uint32)
	clear(addr uintptr, mask uint32)
	cycles() uint32
	cyclesPerUS() uint32
	delayUS(us uint32)
}

// Bus is an initialized TWAI controller. Create it with New; the zero value
// is not usable.
type Bus struct {
	controller int
	mode       Mode
	filter     Filter
	closed     bool
}

// New initializes and starts a TWAI controller. It returns a Bus that must
// be closed with Close to release the controller and its clock gate.
func New(cfg Config) (*Bus, error) {
	initSentinels()
	if cfg.Mode > ModeSelfTest {
		return nil, ErrBadMode
	}
	if cfg.Timing == nil && cfg.Bitrate <= 0 {
		return nil, ErrBadBitrate
	}
	if cfg.Timing != nil && cfg.Bitrate < 0 {
		return nil, ErrBadBitrate
	}
	if err := validateFilter(cfg.Filter); err != nil {
		return nil, err
	}
	hc := &hwConfig{
		controller: int(cfg.Controller),
		txPin:      cfg.TXPin,
		rxPin:      cfg.RXPin,
		mode:       cfg.Mode,
		bitrate:    cfg.Bitrate,
		timing:     cfg.Timing,
		filter:     cfg.Filter,
	}
	if code := hwInit(hc); code != 0 {
		return nil, errOf(code)
	}
	return &Bus{controller: int(cfg.Controller), mode: cfg.Mode, filter: cfg.Filter}, nil
}

// timeoutMicros converts a millisecond budget to the backend's microsecond
// budget. Zero means "single non-blocking poll"; very large values are capped
// so the 32-bit cycle arithmetic in the polling loops stays bounded.
func timeoutMicros(timeoutMs int32) uint32 {
	if timeoutMs <= 0 {
		return 0
	}
	us := int64(timeoutMs) * 1000
	const maxUS = 10_000_000 // 10 s
	if us > maxUS {
		us = maxUS
	}
	return uint32(us)
}

// Send transmits f with the default timeout. It blocks until the controller
// accepts the frame and reports the transmission result.
func (b *Bus) Send(f Frame) error { return b.SendTimeout(f, DefaultTimeout) }

// SendTimeout transmits f, waiting at most timeoutMs milliseconds for the TX
// buffer to become free and for the transmission to complete. A zero or
// negative budget falls back to DefaultTimeout.
func (b *Bus) SendTimeout(f Frame, timeoutMs int32) error {
	initSentinels()
	if b == nil {
		return ErrInvalidArg
	}
	if b.closed {
		return ErrClosed
	}
	if err := validateFrame(&f); err != nil {
		return err
	}
	if timeoutMs <= 0 {
		timeoutMs = DefaultTimeout
	}
	code := hwSend(b.controller, &f, b.mode == ModeSelfTest, timeoutMicros(timeoutMs))
	return errOf(code)
}

// Receive polls for one frame without blocking. It returns ErrNoMessage when
// the RX FIFO has no accepted frame.
func (b *Bus) Receive() (Frame, error) { return b.receive(0) }

// ReceiveTimeout polls for one frame for at most timeoutMs milliseconds. It
// returns ErrTimeout when no accepted frame arrived. Zero waits for a single
// non-blocking poll instead.
func (b *Bus) ReceiveTimeout(timeoutMs int32) (Frame, error) {
	if timeoutMs <= 0 {
		return b.Receive()
	}
	return b.receive(timeoutMicros(timeoutMs))
}

func (b *Bus) receive(us uint32) (Frame, error) {
	initSentinels()
	if b == nil {
		return Frame{}, ErrInvalidArg
	}
	if b.closed {
		return Frame{}, ErrClosed
	}
	var f Frame
	code := hwRecv(b.controller, &f, us, b.filter)
	if code != 0 {
		return Frame{}, errOf(code)
	}
	return f, nil
}

// Status returns the controller state and error counters.
func (b *Bus) Status() (Status, error) {
	initSentinels()
	if b == nil {
		return Status{}, ErrInvalidArg
	}
	if b.closed {
		return Status{}, ErrClosed
	}
	var st Status
	code := hwStatus(b.controller, &st)
	if code != 0 {
		return Status{}, errOf(code)
	}
	return st, nil
}

// SetFilter replaces the acceptance filter. The controller briefly enters
// reset mode while the filter registers are written; pending frames are
// dropped and bus participation resumes afterwards.
func (b *Bus) SetFilter(f Filter) error {
	initSentinels()
	if b == nil {
		return ErrInvalidArg
	}
	if b.closed {
		return ErrClosed
	}
	if err := validateFilter(f); err != nil {
		return err
	}
	if code := hwSetFilter(b.controller, f); code != 0 {
		return errOf(code)
	}
	b.filter = f
	return nil
}

// RecoverBusOff initiates recovery from bus-off and waits for the controller
// to return to error-active/error-passive with the default timeout. It returns
// ErrNotBusOff when the controller is not bus-off.
func (b *Bus) RecoverBusOff() error { return b.RecoverBusOffTimeout(DefaultTimeout) }

// RecoverBusOffTimeout is RecoverBusOff with an explicit timeout in
// milliseconds; zero or negative falls back to DefaultTimeout.
func (b *Bus) RecoverBusOffTimeout(timeoutMs int32) error {
	initSentinels()
	if b == nil {
		return ErrInvalidArg
	}
	if b.closed {
		return ErrClosed
	}
	if timeoutMs <= 0 {
		timeoutMs = DefaultTimeout
	}
	code := hwRecover(b.controller, timeoutMicros(timeoutMs))
	return errOf(code)
}

// Close stops the controller and releases its clock gate. Closing an already
// closed Bus is a no-op.
func (b *Bus) Close() error {
	initSentinels()
	if b == nil {
		return ErrInvalidArg
	}
	if b.closed {
		return nil
	}
	if code := hwClose(b.controller); code != 0 {
		return errOf(code)
	}
	b.closed = true
	return nil
}
