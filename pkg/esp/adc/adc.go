// Package adc drives the ESP32-S31, ESP32-S3 and ESP32-C3 on-chip ADC
// (analog converter, the esp_hal_ana_conv peripheral) from llgo-compiled Go
// code, in the IDF's oneshot mode (esp_adc/adc_oneshot.h, the esp_adc
// component).
//
// # The chips
//
// The public API is the same on every chip; the guards (pad range,
// attenuations, conversion width, default options) and the millivolt
// calibration are per chip, in adc_chip_esp32*.go and the matching
// calibration files:
//
//   - S31: analog pads GPIO42..57 (ADC1 GPIO42..49 ch0..7, ADC2
//     GPIO50..57 ch0..7), one attenuation (0 dB), 17-bit raw comparator
//     vectors, line-fitting calibration.
//   - S3: analog pads GPIO1..20 (ADC1 GPIO1..10 ch0..9, ADC2 GPIO11..20
//     ch0..9), four attenuations (0 / 2.5 / 6 / 11 dB), 12-bit raw codes,
//     curve-fitting calibration from the calibration eFuse (version 1).
//   - C3: analog pads GPIO0..5 (ADC1 GPIO0..4 ch0..4, ADC2 GPIO5 ch0), four
//     attenuations, 12-bit raw codes, curve-fitting calibration from the
//     calibration eFuse (version 1, ADC1 reference data shared with ADC2).
//     The oneshot path runs through the APB_SARADC digital controller (the
//     C3 has no RTC SAR controller).
//
// The S31's converter is documented first, then the S3's.
//
// It follows the pkg/esp package template (see pkg/esp/README.md): a
// three-file Go split plus a thin C glue template. The driver is
// handle-based (one handle per ADC unit, plus one calibration handle per
// unit), so the C glue owns every handle in a static two-slot table (the
// Go side stays handle-free; static storage only, the family rule) and
// every binding here is a plain package-level function whose esp_err
// result is wrapped as the family's shared error value (nil = ESP_OK, the
// code stays inspectable on the error).
//
// # The S31's ADC, as the silicon defines it
//
// The S31's converter is not the classic SAR ADC of the ESP32/S2/S3
// generation, and several properties a classic-ADC binding would assume
// simply do not hold here. Everything below is read off the IDF headers
// (components/soc/esp32s31/include/soc/adc_channel.h,
// components/esp_hal_ana_conv, components/esp_adc) of the toolchain this
// family builds against (espressif/idf:latest = v6.3-dev):
//
//   - The analog pads are GPIO42..57, sixteen pads in one contiguous run:
//     ADC1 owns GPIO42..49 (channels 0..7), ADC2 owns GPIO50..57
//     (channels 0..7). The binding pins that set as its Go-side pin guard;
//     a pin outside it is refused with ErrBadPin before anything crosses
//     into C. (The driver's own adc_io_to_channel would report
//     ESP_ERR_INVALID_ARG for a non-pad GPIO; the guard just makes the
//     refusal earlier and named.)
//   - The converter supports exactly ONE attenuation, ADC_ATTEN_DB_0
//     (SOC_ADC_ATTEN_NUM = 1). There is no 2.5/6/11 dB tap to select, and
//     the classic "11 dB full-scale ~3.1 V" recipe does not apply. Atten
//     exposes that single value; a different atten is refused with
//     ErrBadAtten.
//   - The oneshot conversion width is fixed: the hardware produces a
//     17-bit result (ADC_LL_RTC_MIN/MAX_BITWIDTH = 17) and the driver
//     accepts only that or the DEFAULT placeholder (0), which it expands
//     to 17. There is no 12-bit mode. Opts{Bitwidth} accepts exactly
//     Bitwidth17 and BitwidthDefault; DefaultOpts() picks Bitwidth17.
//   - The raw value is a 17-bit comparator vector, not a conventional
//     magnitude code: even-numbered channels are the N side and
//     odd-numbered channels the P side of the converter's differential
//     pairs (the calibration scheme converts each side with its own
//     characteristics). Read returns that vector as-is; the millivolt
//     reading is what carries physical meaning.
//   - Calibration is the LINE-FITTING scheme — the only scheme this chip
//     compiles with (ADC_CALI_SCHEME_LINE_FITTING_SUPPORTED). The
//     classic adc_cali_raw_to_voltage is channel-blind and the IDF marks
//     it not supported on the S31; the conversion goes through the
//     channel-aware adc_cali_chan_raw_to_voltage, which ReadMillivolts
//     uses. One calibration handle per unit, created lazily by the glue on
//     the first ReadMillivolts and released by Deinit.
//   - The scheme's characteristics come from the chip's calibration eFuse
//     block when it is burnt (block version >= 2 minor); when it is not,
//     the IDF falls back to the nominal scale factors and the scheme still
//     succeeds — the driver never fails "missing eFuse" on this chip. The
//     honest exposure of that fact is CaliEfuseVersion: 0 means the
//     readings come from the nominal model, >= 1 means they are
//     eFuse-corrected. ReadMillivolts reports whichever the driver
//     produces; it never invents a number the driver did not.
//
// # ADC2 and WiFi
//
// ADC2 shares the analog front end with the radio's power detector, and
// the S31 has no arbiter to negotiate: while WiFi is active (scanning,
// associated, any RF duty), ADC2 conversion results are not guaranteed.
// ADC1 (GPIO42..49) is unaffected. Read a sensor through ADC1 when the
// radio is up; treat any ADC2 reading taken during WiFi activity as
// undefined. Contentions the driver does detect surface as
// ESP_ERR_TIMEOUT (0x107) — the driver's adc_lock_try_acquire and its
// validity check both end there.
//
// # The S3's ADC, as the silicon defines it
//
// The S3 has the classic ESP32-generation SAR ADC: two units behind the
// RTC controller in SENS (oneshot), with the APB digital controller left
// to continuous mode (not bound):
//
//   - The analog pads are GPIO1..20: ADC1 owns GPIO1..10 (channels 0..9),
//     ADC2 owns GPIO11..20 (channels 0..9). A pin outside that run is
//     refused with ErrBadPin.
//   - Four attenuations: Atten0dB (0 dB, ~950 mV full scale), Atten2_5dB,
//     Atten6dB and Atten11dB (ADC_ATTEN_DB_12, ~3.1 V full scale).
//   - The conversion width is fixed at 12 bits
//     (ADC_LL_RTC_MIN/MAX_BITWIDTH = 12); Opts{Bitwidth} accepts Bitwidth12
//     and BitwidthDefault (expanded to 12). DefaultOpts() picks Bitwidth12.
//   - Read returns the raw 12-bit code the controller produces.
//   - Calibration is the CURVE-FITTING scheme: the calibration eFuse
//     (BLK_VERSION_MAJOR == 1) supplies the reference point (850 mV at the
//     recorded digi code) for the linear first step, and per-unit /
//     per-attenuation error-polynomial coefficients for the second step.
//     An unburnt block has no scheme: ReadMillivolts reports
//     ESP_ERR_NOT_SUPPORTED (0x106) exactly like the IDF scheme creation
//     step. CaliEfuseVersion reports 1 when the block is burnt, 0 otherwise.
//   - ADC2 shares the analog front end with the radio's power detector.
//     The arbiter (fixed priority: PWDET 2 > RTC 1 > DIG 0) lets the radio
//     win; a conversion stolen that way carries a non-zero flag in the
//     result and Read/ReadMillivolts report ESP_ERR_TIMEOUT (0x107). ADC1
//     is unaffected. Read ADC1 when the radio is active.
//
// # Lifecycle
//
//	Init(Unit1, DefaultOpts())  // claim the unit, fix the width
//	Config(42, Atten0dB)        // map the pad to its channel, set atten
//	v, err := Read(42)          // raw 17-bit vector
//	mv, err := ReadMillivolts(42) // calibrated millivolts
//	Deinit(Unit1)               // release unit + calibration
//
// Read and ReadMillivolts require the pin's channel to have been
// configured (Config) on its unit first; a read of a configured-lifecycle
// unit on a channel nobody configured reports the driver-domain
// ESP_ERR_INVALID_STATE (0x103) from the glue. A second Init of a unit the
// driver still reports the driver's ESP_ERR_NOT_FOUND (0x105, "the ADC
// peripheral to be claimed is already in use"); after a successful Deinit
// the package is back at the pre-Init state and every call on that unit
// reports ErrNotInit from the glue.
//
// # Concurrency
//
// llgo runs goroutines cooperatively on one FreeRTOS task, so every glue
// call here is exclusive by construction. A oneshot conversion takes
// microseconds; the driver spins inside adc_oneshot_hal_convert until the
// done event fires — synchronous, no callback, no mailbox, no ISR.
//
// # Continuous/DMA mode
//
// Not bound. The oneshot path covers the sensor-reading scenario end to
// end (single conversions on demand); the continuous/DMA controller
// (adc_continuous.h) is a separate driver with its own event machinery and
// is left as future work.
//
// # Glue integration
//
// Copy glue/adc_glue.c into your project's main component (WHOLE_ARCHIVE
// required; add esp_adc and esp_hal_ana_conv to the component REQUIRES);
// see pkg/esp/README.md for the two integration recipes.
package adc

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// The package's internal error segment: 0x70xx, reserved for the adc
// binding's refusals (pkg/esp/README.md's segment table; 0x71 is spi, 0x72
// temp, 0x73 touch, 0x74 espnow, 0x75 nvs, 0x76-0x78 bt/uart, 0x79 opus,
// 0x7A wakenet, 0x7B ble, 0x7C+ the shared/meta segments). esp_err codes
// from the IDF driver pass through unchanged; these values are outside
// every real esp_err range so a refusal made here can never be mistaken
// for one made there.
//
// The not-init reporting is the glue's job: the unit handles live in the
// glue's static table and every glue entry checks the slot it needs, so a
// caller can tell "the unit was never brought up" (0x7001) apart from the
// driver's own ESP_ERR_INVALID_STATE (0x103). ErrBadUnit, ErrBadPin,
// ErrBadAtten and ErrBadBitwidth are refused on both sides: the Go guards
// below catch the misuse before anything crosses into C, and the glue
// repeats the same segment values defensively. ErrCaliUnavailable is
// glue-only: it reports the one failure a lazy calibration-handle creation
// can hit (the driver's ESP_ERR_NO_MEM), mapped to a named condition.
const (
	errNotInit         = 0x7001
	errBadUnit         = 0x7002
	errBadPin          = 0x7003
	errBadAtten        = 0x7004
	errBadBitwidth     = 0x7005
	errCaliUnavailable = 0x7006
)

// ErrNotInit reports an adc call on a unit that Init has not brought up
// (or that Deinit already tore down). It is the package's semantic
// sentinel - match it with errors.Is - and it keeps the glue's 0x7001
// segment code on Error.Code as the diagnostic annotation, so errors.As
// and esperr.Code still expose the number the C pipeline reported.
var ErrNotInit *esperr.Error

// ErrBadUnit reports a Unit outside the chip's two units (Unit1/Unit2).
// The Go guard rejects the call before anything crosses into C; the glue
// repeats the same segment value defensively.
var ErrBadUnit *esperr.Error

// ErrBadPin reports a pin that is not one of the chip's analog input pads
// (S31 GPIO42..57, S3 GPIO1..20; see the package doc). The Go guard
// rejects the call before anything crosses into C; the glue repeats the
// same segment value defensively.
var ErrBadPin *esperr.Error

// ErrBadAtten reports an attenuation the chip does not have: the S31
// supports only Atten0dB, the S3 all four (Atten0dB .. Atten11dB). Anything
// else is refused by the Go guard, and the glue repeats the same segment
// value defensively.
var ErrBadAtten *esperr.Error

// ErrBadBitwidth reports a conversion width the chip does not support: the
// S31 produces 17-bit results (Bitwidth17), the S3 12-bit (Bitwidth12).
// Opts{Bitwidth} accepts that width and BitwidthDefault (0, expanded to
// the chip's width); the rest is refused Go-side with the glue repeating
// the same segment value.
var ErrBadBitwidth *esperr.Error

// ErrCaliUnavailable reports that ReadMillivolts could not obtain the
// calibration handle the millivolt conversion needs (the line-fitting
// scheme creation failed - in practice the driver's ESP_ERR_NO_MEM). The
// binding never substitutes a nominal number for a failed calibration
// read: the call fails instead.
var ErrCaliUnavailable *esperr.Error

// newSentinel declares a semantic sentinel that keeps its historical
// segment code on Error.Code as the annotation (esperr.New is text-only;
// the glue still reports the code, and the README segment table pins it).
// initSentinels builds the sentinel block. It runs from Init, not from
// package init: llgo never invokes this package's init, and the llgo
// var-initializer context does not execute the cross-package call that
// constructs an esperr value (both leave every sentinel nil, and Init's own guard
// is the first consumer).
func initSentinels() {
	ErrNotInit = newSentinel("esp/adc: not initialized", errNotInit)
	ErrBadUnit = newSentinel("esp/adc: bad unit", errBadUnit)
	ErrBadPin = newSentinel("esp/adc: not an adc pin", errBadPin)
	ErrBadAtten = newSentinel("esp/adc: bad attenuation", errBadAtten)
	ErrBadBitwidth = newSentinel("esp/adc: bad bitwidth", errBadBitwidth)
	ErrCaliUnavailable = newSentinel("esp/adc: calibration unavailable", errCaliUnavailable)
}

func newSentinel(text string, code int32) *esperr.Error {
	return esperr.NewSentinel(text, code, "")
}

// errOf turns one glue result into the error this package returns (nil for
// ESP_OK): the glue's segment-value refusals become the package's
// sentinels, every other code forwards as a bare esperr.Coded value - the
// driver's esp_err is the diagnostic, and the esp_err naming table lives
// in the wifi package.
func errOf(code int32) error {
	switch code {
	case 0:
		return nil
	case errNotInit:
		return ErrNotInit
	case errBadUnit:
		return ErrBadUnit
	case errBadPin:
		return ErrBadPin
	case errBadAtten:
		return ErrBadAtten
	case errBadBitwidth:
		return ErrBadBitwidth
	case errCaliUnavailable:
		return ErrCaliUnavailable
	}
	return esperr.Coded(code, "")
}

// Unit identifies an ADC unit, numbered as the IDF numbers them
// (ADC_UNIT_1 = 0, ADC_UNIT_2 = 1). Unit1 owns the first half of the
// chip's analog pads (S31 GPIO42..49, S3 GPIO1..10), Unit2 the second (S31
// GPIO50..57, S3 GPIO11..20). Each pkg/esp package is kept
// dependency-free, so this is a separate type from the other packages'
// pin/unit types.
type Unit int32

const (
	// Unit1 is ADC_UNIT_1. On the S31 it is the eight analog pads
	// GPIO42..49; on the S3 GPIO1..10. Reads on Unit1 are unaffected by
	// WiFi activity.
	Unit1 Unit = 0
	// Unit2 is ADC_UNIT_2. On the S31 it is GPIO50..57 (no arbiter:
	// while WiFi is active its results are not guaranteed); on the S3
	// GPIO11..20, where the arbiter arbitrates ADC2 between the RTC
	// oneshot controller and the radio's power detector (a stolen
	// conversion returns the invalid flag and the read reports
	// ESP_ERR_TIMEOUT).
	Unit2 Unit = 1
)

// Pin identifies a GPIO by number (same numbering as the gpio package;
// each pkg/esp package is kept dependency-free, so this is a separate
// type). The analog pads are the chip's contiguous pad run: on the S31
// GPIO42..57 (Unit1 GPIO42..49 ch0..7, Unit2 GPIO50..57 ch0..7), on the
// S3 GPIO1..20 (Unit1 GPIO1..10 ch0..9, Unit2 GPIO11..20 ch0..9).
type Pin int32

// Atten selects an ADC attenuation. The S31's converter has exactly one
// attenuation stage (Atten0dB); the S3 has the classic four-tap selector
// (Atten0dB .. Atten11dB).
type Atten int32

// The S3's attenuations, the IDF's ADC_ATTEN_DB_* values (adc_types.h:
// 0 = 0 dB, 1 = 2.5 dB, 2 = 6 dB, 3 = 11/12 dB). The S31 accepts only
// Atten0dB.
const (
	// Atten0dB is ADC_ATTEN_DB_0: no input attenuation, the narrowest
	// full-scale range (about 950 mV on the S3).
	Atten0dB Atten = 0
	// Atten2_5dB is ADC_ATTEN_DB_2_5 (S3 only).
	Atten2_5dB Atten = 1
	// Atten6dB is ADC_ATTEN_DB_6 (S3 only).
	Atten6dB Atten = 2
	// Atten11dB is ADC_ATTEN_DB_12, the IDF v6 name for the classic
	// 11 dB tap (S3 only; full scale about 3.1 V).
	Atten11dB Atten = 3
)

// Bitwidth selects the oneshot conversion width. The S31 produces 17-bit
// conversion results, the S3 12-bit; each chip accepts its own width or
// the DEFAULT placeholder, which it expands to that width itself.
type Bitwidth int32

const (
	// BitwidthDefault is ADC_BITWIDTH_DEFAULT: the driver picks its
	// maximum width (17 on the S31, 12 on the S3).
	BitwidthDefault Bitwidth = 0
	// Bitwidth17 is the S31's oneshot conversion width
	// (ADC_LL_RTC_MIN_BITWIDTH = ADC_LL_RTC_MAX_BITWIDTH = 17).
	Bitwidth17 Bitwidth = 17
	// Bitwidth12 is the S3's oneshot conversion width
	// (ADC_LL_RTC_MIN_BITWIDTH = ADC_LL_RTC_MAX_BITWIDTH = 12).
	Bitwidth12 Bitwidth = 12
)

// Opts carries the per-unit options Init accepts. Neither chip has a
// width selector beyond its fixed conversion width, so Bitwidth is the
// whole surface; the struct exists so a future chip with real options
// needs no signature change.
type Opts struct {
	// Bitwidth is the unit's oneshot conversion width (BitwidthDefault or
	// the chip's width - Bitwidth17 on the S31, Bitwidth12 on the S3;
	// anything else is refused with ErrBadBitwidth).
	Bitwidth Bitwidth
}

// Init brings one ADC unit up: creates the driver's oneshot unit handle
// (default clock source, ULP disabled) and records the unit's conversion
// width for the channel configs Config makes. Units are independent:
// Unit1 and Unit2 can be brought up separately and torn down separately.
//
// A second Init of a unit still up reports the driver's ESP_ERR_NOT_FOUND
// (0x105, "the ADC peripheral to be claimed is already in use"). The
// driver can also report ESP_ERR_NO_MEM (0x101) for its handle
// allocation.
func Init(u Unit, opts Opts) error {
	initSentinels()
	if u != Unit1 && u != Unit2 {
		return errOf(errBadUnit)
	}
	if !validBitwidth(opts.Bitwidth) {
		return errOf(errBadBitwidth)
	}
	return errOf(init_(int32(u), int32(opts.Bitwidth)))
}

// Config maps an analog pad to its ADC channel and applies the per-channel
// configuration: atten as given, the unit's conversion width from Init.
// The pin must be one of the S31's analog pads (ErrBadPin otherwise) and
// its unit must be up (ErrNotInit otherwise). Re-Config of a configured
// pin just re-applies the values.
func Config(pin Pin, atten Atten) error {
	if !validPin(pin) {
		return errOf(errBadPin)
	}
	if !validAtten(atten) {
		return errOf(errBadAtten)
	}
	return errOf(config_(int32(pin), int32(atten)))
}

// Read runs one oneshot conversion on the pin's channel and returns the
// raw result: the S31's 17-bit comparator vector (even channels N side,
// odd channels P side - see the package doc), not a conventional
// magnitude code. The pin's channel must have been Config'd on its unit
// (ESP_ERR_INVALID_STATE, 0x103, otherwise).
//
// The driver reports ESP_ERR_TIMEOUT (0x107) when the conversion could not
// be completed or validated - reachable on ADC2 while the radio holds the
// analog front end (no arbiter on this chip), and the one honest failure
// the read path has.
func Read(pin Pin) (uint32, error) {
	if !validPin(pin) {
		return 0, errOf(errBadPin)
	}
	var raw int32
	if e := read_(int32(pin), &raw); e != 0 {
		return 0, errOf(e)
	}
	return uint32(raw), nil
}

// ReadMillivolts runs one oneshot conversion on the pin's channel and
// converts it through the chip's calibration. On the S31 that is the
// LINE-FITTING scheme (applied channel-aware: separate characteristics for
// the N and P sides), which falls back to the nominal scale when the eFuse
// block is unburnt. On the S3 it is the CURVE-FITTING scheme: the
// calibration eFuse (version 1) supplies the reference point and the
// error-polynomial coefficients; the conversion reports ESP_ERR_NOT_SUPPORTED
// (0x106) when the eFuse calibration block is not burnt, exactly like the
// IDF scheme's creation step. CaliEfuseVersion tells the two regimes apart,
// and the binding never invents a number the driver did not produce (a
// failed calibration-handle creation on the S31 fails the call with
// ErrCaliUnavailable).
//
// The same Config-first and timeout semantics as Read apply.
func ReadMillivolts(pin Pin) (int32, error) {
	if !validPin(pin) {
		return 0, errOf(errBadPin)
	}
	var mv int32
	if e := readMillivolts_(int32(pin), &mv); e != 0 {
		return 0, errOf(e)
	}
	return mv, nil
}

// Deinit tears a unit down: deletes the unit's calibration handle (if
// ReadMillivolts created one) and the oneshot unit handle, releasing the
// unit back to the driver. After a successful Deinit the unit is back at
// the pre-Init state and Init can run again; calls on it report ErrNotInit
// (0x7001) from the glue.
func Deinit(u Unit) error {
	if u != Unit1 && u != Unit2 {
		return errOf(errBadUnit)
	}
	return errOf(deinit_(int32(u)))
}

// CaliEfuseVersion reports the version of the chip's ADC calibration
// eFuse block: 0 means the block is not burnt and >= 1 means the burnt
// characteristics are in use. On the S31 the line-fitting scheme falls back
// to the nominal scale for 0; on the S3 the curve-fitting scheme requires
// version 1 (the burnt calibration block). It is a chip-level query,
// independent of Init; on a host build it reports the stub's errUnsupported
// like every other entry.
func CaliEfuseVersion() (int32, error) {
	var ver int32
	if e := efuseVersion(&ver); e != 0 {
		return 0, errOf(e)
	}
	return ver, nil
}
