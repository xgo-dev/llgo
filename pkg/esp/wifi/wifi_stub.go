//go:build !(llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3))

// Host build (go build / go vet / gopls), and the bare-metal esp32c3-flash
// ROM-direct target (no esp32c3flash tag): the C glue only exists in the
// IDF/bootloader link environment, so every binding is a package-level
// function value whose default returns errUnsupported (or a zero value) and
// vTaskDelay is a no-op. Host tests replace the values to drive the
// wrapper/state-machine paths. For a Wi-Fi-capable C3 image use
// esp32c3-flash-basic, not esp32c3-flash.
package wifi

// errUnsupported is what every stub below returns: it lies between the real
// esp_err ranges so it can never be mistaken for one.
const errUnsupported = 0x7F00

// glueABI reports the contract version of the host stub. There is no C glue in
// a host build, and this stub compiles from the same source as the package it
// stands in for, so it always speaks the current version: the version check
// exists to catch stale copies of the C template, which a host build has none
// of, and Setup must keep reporting errUnsupported rather than a fake mismatch.
var glueABI = func() int32 { return glueABIVersion }

var setup = func() int32 { return errUnsupported }
var eventsRegister = func() int32 { return errUnsupported }
var printVersion = func() int32 { return errUnsupported }
var start = func() int32 { return errUnsupported }
var stop = func() int32 { return errUnsupported }
var setMode = func(mode int32) int32 {
	_ = mode
	return errUnsupported
}
var setSTA = func(ssid *uint8, ssidLen int32, pass *uint8, passLen int32) int32 {
	_, _, _, _ = ssid, ssidLen, pass, passLen
	return errUnsupported
}
var setAP = func(ssid *uint8, ssidLen int32, pass *uint8, passLen int32,
	channel int32, hidden int32, maxSTA int32, authMode int32) int32 {
	_, _, _, _, _, _, _, _ = ssid, ssidLen, pass, passLen, channel, hidden, maxSTA, authMode
	return errUnsupported
}
var getAPConfig = func(ssid *uint8, ssidMax int32, ssidLen *int32,
	channel *int32, hidden *int32, maxSTA *int32, authMode *int32) int32 {
	_, _, _, _, _, _, _ = ssid, ssidMax, ssidLen, channel, hidden, maxSTA, authMode
	return errUnsupported
}
var scanStart = func(blocking int32) int32 { _ = blocking; return errUnsupported }

// ScratchMark is a no-op on the stub build (no SRAM scratch pool).
func ScratchMark() uint32 { return 0 }

// SramProbe is a no-op on the stub build (no SRAM scratch pool).
func SramProbe(size, rounds uint32) uint32 { return 0 }

var scanStop = func() int32 { return errUnsupported }
var scanFetch = func(out *ApInfo, max int32, count *int32) int32 {
	_, _, _ = out, max, count
	return errUnsupported
}
var setPowerSave = func(ps int32) int32 {
	_ = ps
	return errUnsupported
}
var getPowerSave = func(ps *int32) int32 {
	_ = ps
	return errUnsupported
}
var setListenInterval = func(n int32) int32 {
	_ = n
	return errUnsupported
}
var getListenInterval = func() int32 { return 0 }

// staConnected and wifiScanning report the radio glue's association and scan
// state; the host stub has no radio, so they report the idle values and the
// tests replace them to drive the power policy.
var staConnected = func() bool { return false }
var wifiScanning = func() bool { return false }

// setWiFiStateHook registers the power-policy callback with the radio glue;
// the host stub has no radio to call it back.
var setWiFiStateHook = func(func()) {}

// setLightSleep tells the radio glue whether the WiFi stack should expect
// automatic light sleep and how much out-of-sleep overhead to assume when it
// schedules its beacon wake-up. The host stub has no stack to inform.
var setLightSleep = func(on int32, wakeAheadUs uint32) {}

var setMaxTxPower = func(qdbm int32) int32 {
	_ = qdbm
	return errUnsupported
}
var connect = func() int32 { return errUnsupported }
var disconnect = func() int32 { return errUnsupported }
var getIP = func() uint32 { return 0 }
var getAPIP = func(ip *uint32) int32 {
	_ = ip
	return errUnsupported
}
var apStaList = func(out *Station, max int32, count *int32) int32 {
	_, _, _ = out, max, count
	return errUnsupported
}
var maxSTA = func() int32 { return MaxAPStations }
var deauthSta = func(mac *uint8) int32 {
	_ = mac
	return errUnsupported
}
var defaultSTA = func(ssid *uint8, ssidMax int32, ssidLen *int32,
	pass *uint8, passMax int32, passLen *int32) {
	_, _, _, _, _, _ = ssid, ssidMax, ssidLen, pass, passMax, passLen
}
var finish = func() {}
var heapFree = func() uint32 { return 0 }

var heapInternalFree = func() uint32 { return 0 }

var heapSpiramFree = func() uint32 { return 0 }
var heapMin = func() uint32 { return 0 }
var poll = func(kind *int32, aux *int32, ip *uint32, mac *uint8, aid *uint16) int32 {
	_, _, _, _, _ = kind, aux, ip, mac, aid
	return 0
}

var vTaskDelay = func(ticks uint32) { _ = ticks }

// promProbe has no host counterpart: promiscuous taps only exist in the C
// glue on the device. PromProbe keeps its type-checking home here.
var promProbe = func(en int32) int32 { return errUnsupported }

func PromProbe(en bool) {}

var promBegin = func(channel int32) int32 {
	_ = channel
	return errUnsupported
}
var promEnd = func() int32 { return errUnsupported }
var promToggle = func() int32 { return errUnsupported }
var promCount = func() uint32 { return 0 }

var txProbe = func() int32 { return errUnsupported }

func TxProbe() {}

var lockBSSID = func(bssid *uint8, channel int32) int32 { return errUnsupported }

var setMgmtRate = func(rate int32) int32 { return errUnsupported }

func SetMgmtRate(rate int) error { return errOf(errUnsupported) }

func TxDoneCounts() int { return 0 }

func RateCbInstall() {}

func TxDoneInstall() {}

func LockBSSID(bssid [6]uint8, channel int) {}

func BlockStats() {}
func TaskStats()  {}

// setRadioDebug has no host counterpart: the radio debug probes only exist
// in the bare-metal glue. The stub keeps SetDebug type-checking.
var setRadioDebug = func(bool) {}

// gosched is a no-op on the host: the stub build never runs the subscriber
// poller, and the host scheduler has no fibers to hand off to.
var gosched = func() {}

var getMAC = func(out *uint8) int32 { return errUnsupported }
