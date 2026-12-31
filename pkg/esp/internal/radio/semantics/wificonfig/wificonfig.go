// Package wificonfig holds the target-neutral validation and request
// normalization contract shared by the ESP32 C3/S3 and S31 radio glue.
// The per-target C shims keep their own strict/clamp defenses, but both
// targets reject malformed Go requests with the same conservative error codes
// before crossing the C ABI.
package wificonfig

// IDF WiFi error codes returned by the shared glue contract.
const (
	ErrInvalidArg   int32 = 0x102
	ErrWiFiSSID     int32 = 0x300A
	ErrWiFiPassword int32 = 0x300B
	ErrWiFiMode     int32 = 0x3005
	ErrWiFiNotStart int32 = 0x3002
)

// ValidateMode checks the glue's 1..3 mode vocabulary (STA, AP, APSTA).
// Mode 0 is not accepted by llgo_wifi_set_mode even though the target C
// shims could pass WIFI_MODE_NULL through.
func ValidateMode(mode int32) int32 {
	if mode < 1 || mode > 3 {
		return ErrInvalidArg
	}
	return 0
}

// ValidateSTA validates station credentials against the station config
// buffers. A zero length may carry a nil pointer (an empty SSID/password is
// allowed to reach the driver); a positive length requires a non-nil buffer.
func ValidateSTA(ssidLen, passLen int32, ssidNil, passNil bool) int32 {
	if ssidLen < 0 || passLen < 0 || ssidLen > 32 || passLen > 64 {
		return ErrInvalidArg
	}
	if (ssidLen > 0 && ssidNil) || (passLen > 0 && passNil) {
		return ErrInvalidArg
	}
	return 0
}

// ValidateAP validates a soft-AP request. The rules match pkg/esp/wifi's
// public APConfig contract: SSID 1..32, passphrase 8..63 for the supported
// encrypted modes, empty for open mode, channel 0..14 (0 maps to 1 in the
// target C shim), and MaxSTA 0..15 (0 maps to 4). Hidden is passed through as
// the C shims treat any non-zero value as hidden.
func ValidateAP(ssidLen, passLen int32, ssidNil, passNil bool, channel, hidden, maxSTA, authMode int32) int32 {
	_ = hidden
	if ssidLen < 0 || ssidLen > 32 || passLen < 0 || passLen > 63 {
		return ErrInvalidArg
	}
	if (ssidLen > 0 && ssidNil) || (passLen > 0 && passNil) {
		return ErrInvalidArg
	}
	if ssidLen == 0 {
		return ErrWiFiSSID
	}
	switch authMode {
	case 0: // AuthOpen
		if passLen != 0 {
			return ErrWiFiPassword
		}
	case 3, 6, 7: // WPA2-PSK, WPA3-PSK, WPA2/WPA3 transition
		if passLen < 8 {
			return ErrWiFiPassword
		}
	default:
		return ErrInvalidArg
	}
	if channel < 0 || channel > 14 {
		return ErrInvalidArg
	}
	if maxSTA < 0 || maxSTA > 15 {
		return ErrInvalidArg
	}
	return 0
}

// ValidatePowerSave validates a SetPowerSave request: the mode must be 0..2
// and the driver must have a station interface (STA or APSTA).
func ValidatePowerSave(ps, wifiMode int32) int32 {
	if ps < 0 || ps > 2 {
		return ErrInvalidArg
	}
	return ValidateStationInterface(wifiMode)
}

// ValidateStationInterface reports whether wifiMode has a station half.
func ValidateStationInterface(wifiMode int32) int32 {
	if wifiMode != 1 && wifiMode != 3 {
		return ErrWiFiMode
	}
	return 0
}

// ValidateScan checks that the radio has been started. Blocking is normalized
// by NormalizeScanBlocking rather than rejected: the existing C shims treat
// any non-zero value as blocking.
func ValidateScan(started bool) int32 {
	if !started {
		return ErrWiFiNotStart
	}
	return 0
}

// NormalizeScanBlocking preserves the existing C contract (blocking != 0).
func NormalizeScanBlocking(blocking int32) int32 {
	if blocking == 0 {
		return 0
	}
	return 1
}

// ScanFetchEmpty mirrors llgo_wifi_scan_fetch's early-out: a non-positive max
// or nil output returns an empty result without calling the driver.
func ScanFetchEmpty(maxOut int32, outNil bool) bool {
	return maxOut <= 0 || outNil
}

// ClampScanCount bounds the count returned by the scan fetch to the caller's
// buffer size.
func ClampScanCount(n, maxOut int32) int32 {
	if n < 0 {
		return 0
	}
	if maxOut > 0 && n > maxOut {
		return maxOut
	}
	return n
}

// ValidatePromChannel checks the 2.4 GHz channel used by the shared
// promiscuous-capture entry point. Zero and values above 14 are rejected
// before the target RF adapter is called.
func ValidatePromChannel(channel int32) int32 {
	if channel < 1 || channel > 14 {
		return ErrInvalidArg
	}
	return 0
}
