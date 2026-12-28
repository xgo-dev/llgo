// Package sleep puts the ESP32-S31 or the ESP32-C3 into a low-power state
// (deep and light sleep on the S31, deep and light sleep on the C3) and
// reports which wakeup source ended the sleep.
//
// # What the two modes keep
//
//   - DeepSleep powers down the HP core, the digital top domain, the
//     memories, the modem and the 40 MHz crystal. The LP domain (the PMU
//     state machine, the LP timer and the LP GPIO pads) stays powered so a
//     wakeup source can restart the chip. Waking from deep sleep resets
//     the HP core: the program boots from the start again, and WakeCause
//     reads the cause out of the PMU wakeup status register that survived
//     the power cycle.
//   - LightSleep stops the CPU and gates its clock while every power
//     domain and the crystal stay up. RAM, the Go heap and the peripheral
//     state are retained and execution resumes at the call site. The
//     runtime's monotonic clock (SYSTIMER) is frozen while the CPU sleeps,
//     so time spent in light sleep does not advance time.Now; the LP timer
//     Ticks counter keeps running and tells the caller how long the sleep
//     actually lasted.
//
// # Wakeup sources
//
//   - EnableTimer arms the LP timer's comparator 0 (RTC_TIMER) for a
//     duration. It is a one-shot deadline re-armed by every sleep call, and
//     it works in both modes.
//   - EnableGPIO arms the PMU EXT1 wakeup on one or more LP GPIO pads
//     (GPIO0..GPIO7, the RTC IO pads). Each pad wakes the chip when it
//     reaches the requested level; the pad's pull resistor is configured
//     against that level (wake-low gets a pull-up, wake-high a pull-down).
//     It works in both modes.
//   - EnableTouch arms the PMU touch wakeup on one touch channel
//     (channel 0..13, the touch sensor pads). The sleep channel and its
//     threshold are programmed into the touch block; the touch source
//     needs the touch sensor to have been configured first with
//     pkg/esp/touch (Init + Config). The PMU samples it through the LP
//     domain in both sleep modes.
//   - EnableLPCore arms the LP core wakeup (PMU_LP_CORE_WAKEUP_HP_EN): the
//     LP peripheral domain and its fast clock stay powered during a deep
//     sleep so an LP core program (pkg/esp/lpcore) can keep running and
//     wake the HP core through PMU_HP_LP_CPU_COMM.lp_trigger_hp. It is a
//     deep-sleep source.
//   - EnableUART arms the UART wakeup on one controller (UART0..UART3 on
//     the S31, UART0/UART1 on the C3): the controller's active-edge
//     threshold comparator watches the RX line while the CPU is stalled
//     and fires once the configured number of rising edges arrives. The
//     threshold fills the 10-bit comparator (3..1023). It is a light-sleep
//     source; the UART must already be configured with pkg/esp/uart and
//     its controller kept powered.
//   - EnableWiFi and EnableWiFiBeacon arm the two WiFi wakeup triggers
//     (PMU_WIFI_SOC_WAKEUP_EN / PMU_WIFI_BEACON_WAKEUP_EN): a WiFi MAC
//     event or a received beacon wakes the chip from light sleep. The
//     package arms the PMU trigger bits; the WiFi stack must keep the
//     modem in modem-sleep mode with the association alive
//     (wifi.SetPowerSave) for the MAC to raise them.
//   - EnableBLE arms the Bluetooth wakeup trigger (PMU_BLE_SOC_WAKEUP_EN):
//     a BT/BLE baseband event wakes the chip from light sleep while the
//     controller keeps its connection in modem-sleep mode.
//   - EnableUSB arms the USB wakeup trigger (PMU_USB_WAKEUP_EN) on the
//     S31: USB activity wakes the chip from light sleep while the OTG
//     link is suspended with its wakeup path enabled.
//
// The UART, WiFi, Bluetooth and USB sources only exist while the HP
// domain stays powered, so the backends refuse them for a deep sleep
// request. Arm the WiFi/Bluetooth driver's own modem sleep before using
// their wakeup triggers: the PMU bit is necessary but not sufficient
// without the MAC/baseband configured to raise it.
//
// # Retention memory
//
// Retention returns the chip's retention memory as a byte slice: the LP
// RAM on the S31 (32 KiB) or the RTC slow memory on the C3 (8 KiB), kept
// powered while the HP domain is down. Its contents survive a deep sleep
// (and any other reset); the caller stores its own validity marker because
// a cold boot leaves the bytes undefined.
//
//	s := sleep.Retention() // nil on a host build
//	if len(s) >= 8 && binary.LittleEndian.Uint32(s) == magic { ... }
//
// # Usage
//
//	if err := sleep.EnableTimer(5 * time.Second); err != nil { ... }
//	cause := sleep.WakeCause() // after a deep-sleep wake, on the next boot
//	if cause.Has(sleep.CauseTimer) { ... }
//	sleep.DeepSleep() // does not return; waking resets the chip
//
//	sleep.EnableTimer(500 * time.Millisecond)
//	if err := sleep.LightSleep(); err != nil { ... } // returns after wake
//
// # Targets
//
// Each baremetal target has its own register backend behind the same API.
// The S31 drives the PMU (deep sleep, light sleep, timer, LP GPIO0..7,
// touch, LP core, UART0..3, WiFi, Bluetooth and USB wakeups); the C3
// drives the RTC_CNTL block (deep sleep with timer and GPIO0..5 wakeups,
// light sleep with timer, GPIO0..5, UART0/1, WiFi and Bluetooth wakeups,
// and reports an unsupported error for touch, LP core and USB). A host
// build keeps the honest stub: every hardware entry reports an
// unsupported error.
package sleep

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// The package's internal error segment: 0x7501..0x750F, reserved for the
// sleep binding's refusals. Refusals made in Go carry these codes on
// Error.Code (the pkg/esp 0x75xx block is not shared with any other
// package); codes forwarded from the hardware path are bare esp_err style
// values.
const (
	errInvalidDuration = 0x7501
	errInvalidPin      = 0x7502
	errInvalidLevel    = 0x7503
	errSleepRejected   = 0x7504
	errInvalidTouchCh  = 0x7505
	errInvalidThresh   = 0x7506
	errInvalidUARTPort = 0x7507
	errInvalidUARTTh   = 0x7508

	// errUnsupported is the honest-stub answer on builds without an S31
	// register backend (see sleep_stub.go).
	errUnsupported = 0x7F00
)

// The refusals this package makes itself. Init lazily builds them from a
// package entry point rather than package init: llgo never invokes a
// package's init, and the llgo var-initializer context does not execute
// the cross-package call that constructs an esperr value.
var (
	// ErrInvalidDuration reports a timer duration outside
	// [MinSleepDuration, MaxSleepDuration].
	ErrInvalidDuration error
	// ErrInvalidPin reports a GPIO wakeup pin outside [MinGPIOPin, MaxGPIOPin]
	// or above the built target's wakeup pad limit (GPIO5 on the C3).
	ErrInvalidPin error
	// ErrInvalidLevel reports a wakeup level other than LevelLow/LevelHigh.
	ErrInvalidLevel error
	// ErrSleepRejected reports that the PMU refused the sleep request (a
	// wakeup source was already asserted when a light sleep started).
	ErrSleepRejected error
	// ErrInvalidTouchChannel reports a touch channel outside
	// [MinTouchChannel, MaxTouchChannel].
	ErrInvalidTouchChannel error
	// ErrInvalidTouchThreshold reports a sleep-channel threshold of zero
	// or one that does not fit the 16-bit comparator field.
	ErrInvalidTouchThreshold error
	// ErrInvalidUARTPort reports a UART wakeup controller outside
	// [MinUART, MaxUART].
	ErrInvalidUARTPort error
	// ErrInvalidUARTThreshold reports a UART wakeup edge threshold outside
	// [MinUARTThreshold, MaxUARTThreshold].
	ErrInvalidUARTThreshold error
)

func initSentinels() {
	if ErrInvalidDuration != nil {
		return
	}
	ErrInvalidDuration = esperr.NewSentinel("esp/sleep: invalid timer duration", errInvalidDuration, "")
	ErrInvalidPin = esperr.NewSentinel("esp/sleep: invalid wakeup pin", errInvalidPin, "")
	ErrInvalidLevel = esperr.NewSentinel("esp/sleep: invalid wakeup level", errInvalidLevel, "")
	ErrSleepRejected = esperr.NewSentinel("esp/sleep: sleep request rejected", errSleepRejected, "")
	ErrInvalidTouchChannel = esperr.NewSentinel("esp/sleep: invalid touch channel", errInvalidTouchCh, "")
	ErrInvalidTouchThreshold = esperr.NewSentinel("esp/sleep: invalid touch threshold", errInvalidThresh, "")
	ErrInvalidUARTPort = esperr.NewSentinel("esp/sleep: invalid UART controller", errInvalidUARTPort, "")
	ErrInvalidUARTThreshold = esperr.NewSentinel("esp/sleep: invalid UART wakeup threshold", errInvalidUARTTh, "")
}

// errOf maps a backend result code to the package's error value (nil for
// 0). The package's own refusal codes become the sentinels above; every
// other code forwards as a bare esperr.Coded value so the raw code stays
// inspectable.
func errOf(code int32) error {
	if code == 0 {
		return nil
	}
	switch code {
	case errInvalidDuration:
		return ErrInvalidDuration
	case errInvalidPin:
		return ErrInvalidPin
	case errInvalidLevel:
		return ErrInvalidLevel
	case errSleepRejected:
		return ErrSleepRejected
	case errInvalidTouchCh:
		return ErrInvalidTouchChannel
	case errInvalidThresh:
		return ErrInvalidTouchThreshold
	case errInvalidUARTPort:
		return ErrInvalidUARTPort
	case errInvalidUARTTh:
		return ErrInvalidUARTThreshold
	}
	return esperr.Coded(code, "")
}

// Sleep duration bounds. MinSleepDuration is the shortest deadline the
// wakeup timer is armed for; MaxSleepDuration keeps the 48-bit LP timer
// deadline and the tick conversion inside their ranges.
const (
	MinSleepDuration = time.Millisecond
	MaxSleepDuration = 365 * 24 * time.Hour
)

// GPIO wakeup pin bounds. On the S31 only GPIO0..GPIO7 (the LP GPIO pads)
// have a low-power wakeup path; the C3 backend drives the pads
// GPIO0..GPIO5 and refuses anything above that with ErrInvalidPin.
const (
	MinGPIOPin = 0
	MaxGPIOPin = 7
)

// maxWakeupPin is the highest pad with a wakeup path on the built target.
// Each backend declares it: the S31 accepts the full MaxGPIOPin range, the
// C3 stops at GPIO5 (SOC_GPIO_HP_PERIPH_PD_SLEEP_WAKEABLE_MASK), and the
// host stub mirrors MaxGPIOPin.

// Touch wakeup channel bounds: the S31 touch sensor has 14 channels
// (SOC_TOUCH_MIN_CHAN_ID..SOC_TOUCH_MAX_CHAN_ID).
const (
	MinTouchChannel = 0
	MaxTouchChannel = 13
)

// UART wakeup bounds: UART0..UART3 (SOC_UART_HP_NUM = 4 on the S31; the
// C3 backend accepts UART0/UART1 and refuses the rest). The threshold is
// the number of RX rising edges the wakeup comparator counts before it
// fires (UART_LL_WAKEUP_EDGE_THRED_MIN = 3,
// UART_ACTIVE_THRESHOLD_V = 0x3FF).
const (
	MinUART          = 0
	MaxUART          = 3
	MinUARTThreshold = 3
	MaxUARTThreshold = 0x3FF

	maxUARTPorts = MaxUART - MinUART + 1
)

// Level selects the pad level that triggers a GPIO wakeup.
type Level uint8

const (
	LevelLow  Level = 0
	LevelHigh Level = 1
)

// Cause is the set of wakeup sources reported by the PMU for the most
// recent sleep. Its values are the PMU wakeup-enable bit positions
// (pmu_bit_defs.h), so a Cause is both the hardware mask and the report.
type Cause uint32

const (
	CauseNone       Cause = 0
	CauseLPCore     Cause = 1 << 0  // PMU_LP_CORE_WAKEUP_HP_EN
	CauseUSB        Cause = 1 << 3  // PMU_USB_WAKEUP_EN
	CauseUART3      Cause = 1 << 5  // PMU_UART3_WAKEUP_EN
	CauseUART2      Cause = 1 << 6  // PMU_UART2_WAKEUP_EN
	CauseUART1      Cause = 1 << 7  // PMU_UART1_WAKEUP_EN
	CauseUART0      Cause = 1 << 8  // PMU_UART0_WAKEUP_EN
	CauseTouch      Cause = 1 << 11 // PMU_TOUCH_WAKEUP_EN
	CauseGPIO       Cause = 1 << 12 // PMU_EXT1_WAKEUP_EN
	CauseTimer      Cause = 1 << 13 // PMU_RTC_TIMER_WAKEUP_EN
	CauseWiFi       Cause = 1 << 22 // PMU_WIFI_SOC_WAKEUP_EN
	CauseWiFiBeacon Cause = 1 << 23 // PMU_WIFI_BEACON_WAKEUP_EN
	CauseBLE        Cause = 1 << 25 // PMU_BLE_SOC_WAKEUP_EN
)

// CauseUART is the set of all UART controller wakeup causes.
const CauseUART = CauseUART0 | CauseUART1 | CauseUART2 | CauseUART3

// validCauseMask is the set of sources this package can arm and report.
const validCauseMask = uint32(CauseLPCore | CauseUSB | CauseUART0 | CauseUART1 | CauseUART2 |
	CauseUART3 | CauseTouch | CauseGPIO | CauseTimer | CauseWiFi | CauseWiFiBeacon | CauseBLE)

// lightOnlyCauseMask is the set of wakeup sources the hardware only
// supports while the HP domain stays powered. Backends refuse a deep-sleep
// request carrying any of them.
const lightOnlyCauseMask = uint32(CauseUSB | CauseUART | CauseWiFi | CauseWiFiBeacon | CauseBLE)

// Has reports whether the wakeup set contains s.
func (c Cause) Has(s Cause) bool { return c&s != 0 }

// resetCauseDeepSleep is the HP core reset cause the S31 reports after a
// deep-sleep wake (RESET_REASON_CORE_DEEP_SLEEP, reset_reasons.h:32).
const resetCauseDeepSleep = 0x05

// maxTimerTicks is the 48-bit LP timer comparator width.
const maxTimerTicks = uint64(1)<<48 - 1

// The configured wakeup sources and the state of the last sleep. The
// source configuration stays armed until the caller disables it, so the
// package can be called again without re-describing the same request.
var (
	timerArmed  bool
	timerDur    time.Duration
	gpioMask    uint32
	gpioLevel   uint32
	touchArmed  bool
	touchChan   uint32
	touchThresh uint32
	lpCoreArmed bool // the LP core may wake the HP core
	uartMask    uint32
	uartThresh  [maxUARTPorts]uint32
	wifiArmed   bool
	beaconArmed bool
	bleArmed    bool
	usbArmed    bool
	lightSlept  bool // the most recent sleep that ran was a light sleep
)

// uartCause maps a UART controller number onto its PMU wakeup bit:
// UART0 is BIT(8) and the bits descend to UART3 at BIT(5).
func uartCause(num int) Cause { return CauseUART0 >> uint(num) }

// uartActiveThresh converts the public edge threshold into the 10-bit
// active_threshold field: the hardware fires at field+3 rising edges
// (uart_ll_set_wakeup_edge_thrd subtracts UART_LL_WAKEUP_EDGE_THRED_MIN).
func uartActiveThresh(threshold uint32) uint32 { return threshold - MinUARTThreshold }

// EnableTimer arms the LP timer comparator 0 to end the next sleep after
// d. The deadline is relative to the moment DeepSleep/LightSleep is
// called, so the same duration can be reused for a loop of sleeps.
// A second call replaces the previous duration.
func EnableTimer(d time.Duration) error {
	initSentinels()
	if d < MinSleepDuration || d > MaxSleepDuration {
		return errOf(errInvalidDuration)
	}
	timerArmed = true
	timerDur = d
	return nil
}

// DisableTimer disarms the timer wakeup source.
func DisableTimer() {
	timerArmed = false
	timerDur = 0
}

// EnableGPIO arms the EXT1 wakeup on pin, waking when the pad reaches
// level. Several pins can be armed at once (EnableGPIO per pin): the wake
// condition is the OR of the armed pads, each against its own level. The
// pad must be a low-power pad (GPIO0..GPIO7); the package configures its
// pull resistor against the wake level, so an idle pad sits at the
// opposite level and cannot wake the chip while awake.
func EnableGPIO(pin int, level Level) error {
	initSentinels()
	if pin < MinGPIOPin || pin > maxWakeupPin {
		return errOf(errInvalidPin)
	}
	if level != LevelLow && level != LevelHigh {
		return errOf(errInvalidLevel)
	}
	bit := uint32(1) << uint(pin)
	gpioMask |= bit
	if level == LevelHigh {
		gpioLevel |= bit
	} else {
		gpioLevel &^= bit
	}
	return nil
}

// DisableGPIO disarms every GPIO wakeup pad.
func DisableGPIO() {
	gpioMask = 0
	gpioLevel = 0
}

// EnableTouch arms the touch sensor sleep-channel wakeup on channel ch
// (0..13) with threshold, the delta over the sleep-channel benchmark
// that wakes the chip. The threshold is in channel-data units and fills
// the 16-bit sleep comparator (1..0xFFFF). The touch sensor itself must
// already be configured (pkg/esp/touch Init + Config, and Start so the
// touch FSM and its measurement timer are running); this call only
// programs the sleep channel and enables the PMU touch wakeup bit.
func EnableTouch(ch int, threshold uint32) error {
	initSentinels()
	if ch < MinTouchChannel || ch > MaxTouchChannel {
		return errOf(errInvalidTouchCh)
	}
	if threshold == 0 || threshold > 0xFFFF {
		return errOf(errInvalidThresh)
	}
	touchArmed = true
	touchChan = uint32(ch)
	touchThresh = threshold
	return nil
}

// DisableTouch disarms the touch wakeup source.
func DisableTouch() {
	touchArmed = false
	touchChan = 0
	touchThresh = 0
}

// EnableLPCore arms the LP core wakeup: the LP peripheral domain and its
// fast clock stay powered while the HP core sleeps, so the LP core keeps
// running and its PMU_HP_LP_CPU_COMM.lp_trigger_hp pulse wakes the HP
// core. The LP core program itself is loaded and started with
// pkg/esp/lpcore. Only the S31 has an LP core; the C3 backend reports an
// unsupported error.
func EnableLPCore() {
	lpCoreArmed = true
}

// DisableLPCore disarms the LP core wakeup source.
func DisableLPCore() {
	lpCoreArmed = false
}

// EnableUART arms the UART wakeup on controller num (0..3 on the S31,
// 0..1 on the C3) with threshold rising edges on RX (3..1023). The
// backend programs the controller's active-edge threshold comparator
// (and on the S31 enables its sleep pad clock); the UART itself must
// already be configured (pkg/esp/uart) and stay powered during the sleep.
// It is a light-sleep source.
func EnableUART(num int, threshold uint32) error {
	initSentinels()
	if num < MinUART || num > MaxUART {
		return errOf(errInvalidUARTPort)
	}
	if threshold < MinUARTThreshold || threshold > MaxUARTThreshold {
		return errOf(errInvalidUARTTh)
	}
	uartMask |= 1 << uint(num)
	uartThresh[num] = threshold
	return nil
}

// DisableUART disarms every UART wakeup controller.
func DisableUART() {
	uartMask = 0
	for i := range uartThresh {
		uartThresh[i] = 0
	}
}

// EnableWiFi arms the WiFi wakeup trigger (PMU_WIFI_SOC_WAKEUP_EN): a
// WiFi MAC interrupt wakes the chip from light sleep. The PMU bit alone
// is not enough: the WiFi stack must keep the modem in modem-sleep mode
// with the station associated (wifi.SetPowerSave) so the MAC receives a
// buffered frame and raises the interrupt.
func EnableWiFi() {
	wifiArmed = true
}

// DisableWiFi disarms the WiFi wakeup trigger.
func DisableWiFi() {
	wifiArmed = false
}

// EnableWiFiBeacon arms the WiFi beacon wakeup trigger
// (PMU_WIFI_BEACON_WAKEUP_EN): the WiFi hardware wakes the chip at the
// next beacon (DTIM) while in modem state. As with EnableWiFi, the modem
// sleep state and association belong to the WiFi stack.
func EnableWiFiBeacon() {
	beaconArmed = true
}

// DisableWiFiBeacon disarms the WiFi beacon wakeup trigger.
func DisableWiFiBeacon() {
	beaconArmed = false
}

// EnableBLE arms the Bluetooth wakeup trigger (PMU_BLE_SOC_WAKEUP_EN): a
// BT/BLE baseband event wakes the chip from light sleep. The controller
// must keep its connection in modem-sleep mode for the baseband to raise
// the trigger.
func EnableBLE() {
	bleArmed = true
}

// DisableBLE disarms the Bluetooth wakeup trigger.
func DisableBLE() {
	bleArmed = false
}

// EnableUSB arms the USB wakeup trigger (PMU_USB_WAKEUP_EN) on the S31: a
// USB event wakes the chip from light sleep. The OTG/PHY driver must have
// suspended the link and enabled its wakeup path; this arms the PMU bit.
func EnableUSB() {
	usbArmed = true
}

// DisableUSB disarms the USB wakeup trigger.
func DisableUSB() {
	usbArmed = false
}

// DisableAll disarms every wakeup source.
func DisableAll() {
	DisableTimer()
	DisableGPIO()
	DisableTouch()
	DisableLPCore()
	DisableUART()
	DisableWiFi()
	DisableWiFiBeacon()
	DisableBLE()
	DisableUSB()
}

// wakeMask is the hardware wakeup-enable mask for the armed sources.
func wakeMask() uint32 {
	var m uint32
	if timerArmed {
		m |= uint32(CauseTimer)
	}
	if gpioMask != 0 {
		m |= uint32(CauseGPIO)
	}
	if touchArmed {
		m |= uint32(CauseTouch)
	}
	if lpCoreArmed {
		m |= uint32(CauseLPCore)
	}
	for num := 0; num < maxUARTPorts; num++ {
		if uartMask&(1<<uint(num)) != 0 {
			m |= uint32(uartCause(num))
		}
	}
	if wifiArmed {
		m |= uint32(CauseWiFi)
	}
	if beaconArmed {
		m |= uint32(CauseWiFiBeacon)
	}
	if bleArmed {
		m |= uint32(CauseBLE)
	}
	if usbArmed {
		m |= uint32(CauseUSB)
	}
	return m
}

// timerTicks converts the armed duration to LP slow-clock ticks. It is
// kept exact for the ranges the package accepts by splitting the
// microsecond count so the hz multiply cannot overflow uint64.
func timerTicks(hz uint32) uint64 {
	if !timerArmed || hz == 0 {
		return 0
	}
	us := uint64(timerDur / time.Microsecond)
	sec := us / 1_000_000
	rem := us % 1_000_000
	ticks := sec*uint64(hz) + rem*uint64(hz)/1_000_000
	if ticks == 0 {
		ticks = 1
	}
	if ticks > maxTimerTicks {
		ticks = maxTimerTicks
	}
	return ticks
}

// sleepReq is one sleep request handed to the backend: the mode, the
// wakeup-enable mask and the per-source configuration the armed sources
// carry.
type sleepReq struct {
	deep        bool
	wakeMask    uint32
	timerTicks  uint64
	gpioMask    uint32
	gpioLevel   uint32
	touchChan   uint32
	touchThresh uint32
	uartMask    uint32
	uartThresh  [maxUARTPorts]uint32
	// keepWake leaves the armed GPIO pads in place on a light-sleep exit
	// instead of returning them to the HP IO MUX. An idle sleep reuses the
	// caller's persistent wakeup configuration, so that configuration must
	// survive the sleep.
	keepWake bool
}

// DeepSleep enters deep sleep with the armed wakeup sources. On success
// the chip powers down and the call never returns: waking resets the HP
// core and the program boots again. It returns only when the hardware
// refuses the request, mapped to ErrSleepRejected.
func DeepSleep() error {
	initSentinels()
	hz := hwSlowClockHz()
	code := hwEnter(sleepReq{deep: true, wakeMask: wakeMask(), timerTicks: timerTicks(hz),
		gpioMask: gpioMask, gpioLevel: gpioLevel, touchChan: touchChan, touchThresh: touchThresh,
		uartMask: uartMask, uartThresh: uartThresh})
	if code == 0 {
		// A deep sleep that returned without a reset cannot happen on
		// hardware; treat it as a refusal so callers do not continue
		// believing the chip slept.
		return ErrSleepRejected
	}
	return errOf(code)
}

// LightSleep enters light sleep with the armed wakeup sources and returns
// after the wakeup source fires. RAM and peripheral state survive. A
// wakeup source that is already asserted when the request is made rejects
// the sleep instead: the call returns ErrSleepRejected without sleeping.
func LightSleep() error {
	initSentinels()
	hz := hwSlowClockHz()
	code := hwEnter(sleepReq{deep: false, wakeMask: wakeMask(), timerTicks: timerTicks(hz),
		gpioMask: gpioMask, gpioLevel: gpioLevel, touchChan: touchChan, touchThresh: touchThresh,
		uartMask: uartMask, uartThresh: uartThresh})
	if code == 0 {
		lightSlept = true
		return nil
	}
	return errOf(code)
}

// IdleLightSleep is the scheduler's automatic light-sleep entry: it sleeps
// for at most d on the LP timer and returns the LP slow-clock ticks that
// elapsed, leaving the caller's wakeup-source configuration exactly as it
// was (its own timer arming is restored, other armed sources stay armed).
// A caller-armed timer shorter than d bounds the sleep just like d does.
// The runtime clock's SYSTIMER is frozen while the CPU sleeps, so the caller
// steps its clock by the returned delta; the LP timer keeps running and
// provides that measurement.
//
// An idle sleep is an internal scheduler park, not a sleep the caller asked
// for: it does not change what WakeCause reports.
//
// A PMU rejection (a wakeup source already asserted) or a backend without a
// slow clock returns the error and no ticks, so the scheduler falls back to
// its normal idle wait.
func IdleLightSleep(d time.Duration) (uint64, error) {
	initSentinels()
	if d < MinSleepDuration || d > MaxSleepDuration {
		return 0, errOf(errInvalidDuration)
	}
	hz := hwSlowClockHz()
	if hz == 0 {
		return 0, errOf(errUnsupported)
	}
	savedArmed, savedDur := timerArmed, timerDur
	idleDur := d
	if timerArmed && timerDur < idleDur {
		idleDur = timerDur
	}
	timerArmed, timerDur = true, idleDur
	t0 := hwTicks()
	code := hwEnter(sleepReq{deep: false, wakeMask: wakeMask(), timerTicks: timerTicks(hz),
		gpioMask: gpioMask, gpioLevel: gpioLevel, touchChan: touchChan, touchThresh: touchThresh,
		uartMask: uartMask, uartThresh: uartThresh, keepWake: true})
	t1 := hwTicks()
	timerArmed, timerDur = savedArmed, savedDur
	if code != 0 {
		return 0, errOf(code)
	}
	return t1 - t0, nil
}

// WakeCause returns the wakeup sources of the most recent sleep. On a
// normal cold boot (not a deep-sleep wake) it returns CauseNone. After a
// deep-sleep wake it reads the PMU wakeup status register, which the LP
// domain kept across the reset.
func WakeCause() Cause {
	return wakeCause(hwResetCause(), hwWakeupStatus(), lightSlept)
}

// wakeCause is the pure decision: only a deep-sleep reset (or a completed
// light sleep in this run) makes the wakeup status meaningful; on any
// other reset the PMU status is stale data and reports CauseNone.
func wakeCause(resetCause, status uint32, light bool) Cause {
	if resetCause != resetCauseDeepSleep && !light {
		return CauseNone
	}
	return Cause(status) & Cause(validCauseMask)
}

// ResetCause returns the raw HP core reset cause code from the LP AON
// clock/reset block (reset_reasons.h; 0x01 = power on, 0x05 = deep sleep).
// It is a board-bring-up aid that the demo prints alongside WakeCause.
func ResetCause() uint32 {
	return hwResetCause()
}

// Ticks returns the current LP timer counter value (48-bit, LP slow clock
// ticks). The counter keeps running through both sleep modes, so the
// difference across a LightSleep measures the real sleep time even though
// the CPU's monotonic clock is frozen.
func Ticks() uint64 {
	return hwTicks()
}

// SlowClockHz returns the calibrated LP slow clock frequency the sleep
// deadlines are converted with. The S31's slow clock is the internal
// RC_SLOW oscillator (nominal ~136 kHz); the backend measures it once
// against the runtime clock so a timer deadline is as accurate as the RC
// allows.
//
// It also builds the package's sentinel block: the idle light-sleep hook
// calls it before the hook is installed, so the scheduler's idle path never
// allocates one.
func SlowClockHz() uint32 {
	initSentinels()
	return hwSlowClockHz()
}

// Retention returns the chip's retention memory, a byte slice whose
// contents survive a deep sleep: the LP RAM on the S31 (32 KiB). The
// first bytes of a cold boot are undefined, so a caller that keeps state
// there stores a validity marker of its own. On a host build (no
// retention memory behind the binding) it returns nil.
func Retention() []byte {
	return hwRetention()
}
