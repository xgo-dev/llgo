//go:build esp32c3

package adc

// The ESP32-C3 side of the public API's chip guards. The C3's analog pads
// are GPIO0..5 (soc/adc_channel.h): Unit1 GPIO0..4 (channels 0..4), Unit2
// GPIO5 (channel 0).
const (
	minADCPin Pin = 0
	maxADCPin Pin = 5
)

// validPin reports whether p is one of the C3's analog input pads.
func validPin(p Pin) bool { return p >= minADCPin && p <= maxADCPin }

// validAtten reports whether a is one of the C3's four attenuations
// (SOC_ADC_ATTEN_NUM = 4: 0, 2.5, 6, 11/12 dB).
func validAtten(a Atten) bool { return a >= Atten0dB && a <= Atten11dB }

// validBitwidth reports whether w is one of the two widths the C3 accepts:
// BitwidthDefault and the 12-bit oneshot width (SOC_ADC_RTC_MIN/MAX_BITWIDTH
// = 12).
func validBitwidth(w Bitwidth) bool { return w == BitwidthDefault || w == Bitwidth12 }

// DefaultOpts returns the options a sensor-reading program wants on the C3:
// the chip's real conversion width (12 bits), explicitly.
func DefaultOpts() Opts { return Opts{Bitwidth: Bitwidth12} }
