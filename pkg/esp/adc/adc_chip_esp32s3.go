//go:build esp32s3

package adc

// The ESP32-S3 side of the public API's chip guards. The S3's analog pads
// are the contiguous run GPIO1..20 (soc/adc_channel.h): Unit1 GPIO1..10
// (channels 0..9), Unit2 GPIO11..20 (channels 0..9).
const (
	minADCPin Pin = 1
	maxADCPin Pin = 20
)

// validPin reports whether p is one of the S3's analog input pads.
func validPin(p Pin) bool { return p >= minADCPin && p <= maxADCPin }

// validAtten reports whether a is one of the S3's four attenuations
// (SOC_ADC_ATTEN_NUM = 4: 0, 2.5, 6, 11/12 dB).
func validAtten(a Atten) bool { return a >= Atten0dB && a <= Atten11dB }

// validBitwidth reports whether w is one of the two widths the S3 accepts:
// BitwidthDefault and the 12-bit oneshot width (the S3's RTC controller
// produces only 12-bit results, ADC_LL_RTC_MIN/MAX_BITWIDTH = 12).
func validBitwidth(w Bitwidth) bool { return w == BitwidthDefault || w == Bitwidth12 }

// DefaultOpts returns the options a sensor-reading program wants on the
// S3: the chip's real conversion width (12 bits), explicitly.
func DefaultOpts() Opts { return Opts{Bitwidth: Bitwidth12} }
