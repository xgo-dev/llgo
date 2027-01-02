//go:build !esp32s3 && !esp32c3

package adc

// The ESP32-S31 side of the public API's chip guards (the host build takes
// this file too: untagged host tests pin the S31 surface). The S31's
// analog pads are the contiguous run GPIO42..57 (soc/adc_channel.h):
// Unit1 GPIO42..49 (channels 0..7), Unit2 GPIO50..57 (channels 0..7).
const (
	minADCPin Pin = 42
	maxADCPin Pin = 57
)

// validPin reports whether p is one of the S31's analog input pads.
func validPin(p Pin) bool { return p >= minADCPin && p <= maxADCPin }

// validAtten reports whether a is the S31's only attenuation (Atten0dB;
// SOC_ADC_ATTEN_NUM = 1).
func validAtten(a Atten) bool { return a == Atten0dB }

// validBitwidth reports whether w is one of the two widths the S31 accepts:
// BitwidthDefault and the 17-bit oneshot width (ADC_LL_RTC_MIN/MAX_BITWIDTH).
func validBitwidth(w Bitwidth) bool { return w == BitwidthDefault || w == Bitwidth17 }

// DefaultOpts returns the options a sensor-reading program wants on the
// S31: the chip's real conversion width (17 bits), explicitly.
func DefaultOpts() Opts { return Opts{Bitwidth: Bitwidth17} }
