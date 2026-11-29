package osal

// Go-facing WiFi API: thin wrappers that (a) install the goroutine-identity
// discipline around every entry into closed-source code and (b) expose the
// results the demo's gates need. The C layer (wifi_api.c) owns every ABI
// detail: the init config (WIFI_INIT_CONFIG_DEFAULT shape), the struct
// layouts the blob expects (scan config, AP records), and the public-API
// shims for symbols that live in IDF source rather than the blob
// (esp_wifi_init/deinit/connect/disconnect).

import "unsafe"

// WiFiMode values from the pinned esp_wifi_types_generic.h.
const (
	ModeNULL  = 0
	ModeSTA   = 1
	ModeAP    = 2
	ModeAPSTA = 3
	ModeNAN   = 4
)

// Storage options (esp_wifi_set_storage).
const (
	StorageFlash = 0
	StorageRAM   = 1
)

// Interface ids.
const (
	IF_STA = 0
	IF_AP  = 1
)

// WifiInit calls esp_wifi_init with the adapter's default config
// (wifi_api.c's g_wifi_default_config, WIFI_INIT_CONFIG_DEFAULT shape).
func WifiInit() int32 {
	rc := apiCall(func() int32 { return cWifiInit() })
	if rc == 0 {
		// IDF's esp_wifi_init wrapper seeds the sleep-timing ic fields
		// before any scan happens; mirror that here (wifi_api.c).
		apiCall(func() int32 { return cSleepDefaults() })
		// And it ends with esp_supplicant_init(): the wpa callback table
		// registration the blob needs before scanning (wifi_api.c).
		apiCall(func() int32 { return cSupplicantInit() })
	}
	return rc
}

//
//go:linkname cWifiInit C.llgo_wifi_init
//go:linkname cSleepDefaults C.llgo_wifi_sleep_defaults
func cSleepDefaults() int32

// ExcSelfTest pins the vector and faults on purpose.
func ExcSelfTest() { cExcSelfTest() }

//
//go:linkname cExcSelfTest C.llgo_wifi_exc_selftest
func cExcSelfTest()

// WdevWinDump prints pp_wdev_funcs 0x400..0x500.
func WdevWinDump() { cWdevWinDump() }

//
//go:linkname cWdevWinDump C.llgo_wifi_wdev_win_dump
func cWdevWinDump()

// WdevProbe prints pp_wdev_funcs + the six g_ic ops slots.
func WdevProbe() { cWdevProbe() }

//
//go:linkname cWdevProbe C.llgo_wifi_wdev_probe
func cWdevProbe()

// GicOpsProbe fills the six ops slots (experiment).
func GicOpsProbe() { cGicOpsProbe() }

//
//go:linkname cGicOpsProbe C.llgo_wifi_gic_ops_probe
func cGicOpsProbe()

// GicDump prints the blob's g_ic window for IDF comparison.
func GicDump() { cGicDump() }

// CnxStateDump prints the connect state-machine fields the ROM scan-done
// continuation consults (s0 state bytes, ic flags, rc record).
func CnxStateDump() { cCnxStateDump() }

//
//go:linkname cGicDump C.llgo_wifi_gic_dump
func cGicDump()

//go:linkname cCnxStateDump C.llgo_wifi_cnx_state_dump
func cCnxStateDump()

// EspTimerUsForProbe exposes the OSAL _esp_timer_get_time for rate checks.
func EspTimerUsForProbe() int64 { return cEspTimerUs() }

//
//go:linkname cEspTimerUs C.llgo_osal_esp_timer_get_time
func cEspTimerUs() int64

//
//go:linkname cSupplicantInit C.llgo_wifi_supplicant_init
func cSupplicantInit() int32

//
//go:linkname cCoexSlotDump C.llgo_wifi_coex_slot_dump
func cCoexSlotDump(tag *byte)

// CoexistFuncsDump prints the ROM coexist_funcs dispatch table window and
// the live schm env (the +0x28/+0x30 slots are the indirect-call sites on
// the scan channel-switch path).
func CoexistFuncsDump() { cCoexistFuncsDump() }

//
//go:linkname cCoexistFuncsDump C.llgo_wifi_coexist_funcs_dump
func cCoexistFuncsDump()

func cWifiInit() int32

func WifiDeinit() int32 { return apiCall(cWifiDeinit) }

//go:linkname cWifiDeinit C.llgo_wifi_deinit
func cWifiDeinit() int32

func WifiSetMode(mode uint32) int32 {
	return apiCall(func() int32 { return wifiSetMode(mode) })
}

func WifiStart() int32 {
	cCoexSlotDump(&preStartTag[0])
	rc := apiCall(wifiStart)
	cCoexSlotDump(&postStartTag[0])
	return rc
}

var preStartTag = [9]byte{'p', 'r', 'e', '-', 's', 't', 'a', 'r', 't'}
var postStartTag = [11]byte{'p', 'o', 's', 't', '-', 's', 't', 'a', 'r', 't', 0}

func WifiStop() int32 { return apiCall(wifiStop) }

func WifiConnect() int32 {
	return apiCall(func() int32 { return cWifiConnect() })
}

//go:linkname cWifiConnect C.llgo_wifi_connect
func cWifiConnect() int32

func WifiDisconnect() int32 {
	return apiCall(cWifiDisconnect)
}

//go:linkname cWifiDisconnect C.llgo_wifi_disconnect
func cWifiDisconnect() int32

func WifiSetStorage(s uint32) int32 {
	return apiCall(func() int32 { return wifiSetStorage(s) })
}

// WifiSetSTAConfig sets the STA config with the given SSID/password (open
// or PSK auth chosen by the C shim when password is empty).
func WifiSetSTAConfig(ssid, password string) int32 {
	return apiCall(func() int32 {
		return cWifiSetSTAConfig(cstr(ssid), cstr(password))
	})
}

//
//go:linkname cWifiSetSTAConfig C.llgo_wifi_set_sta_config
func cWifiSetSTAConfig(ssid, pass uintptr) int32

// WifiScanStart starts a scan on the given channel (0 = all channels per
// the scan config contract). block=false matches the demo's event-driven
// flow (scan done arrives as WIFI_EVENT_SCAN_DONE).
func WifiScanStart(channel uint32, showHidden, block bool) int32 {
	return apiCall(func() int32 {
		return cWifiScanStart(channel, boolToInt32(showHidden), boolToInt32(block))
	})
}

//
//go:linkname cWifiScanStart C.llgo_wifi_scan_start
func cWifiScanStart(channel uint32, showHidden, block int32) int32

func WifiScanGetApNum() (uint16, int32) {
	var n uint16
	rc := apiCall(func() int32 { return wifiScanGetApNum(uintptr(unsafe.Pointer(&n))) })
	return n, rc
}

// APRecord is the simplified per-AP view the C shim writes out
// (llgo_wifi_ap_view_t in wifi_api.c); the full wifi_ap_record_t stays in C
// where the layout is pinned by the header.
type APRecord struct {
	SSID     [33]byte
	RSSI     int8
	Channel  uint8
	Authmode uint8
}

// WifiScanGetApRecords fetches up to max simplified records.
func WifiScanGetApRecords(max uint16) ([]APRecord, int32) {
	aps := make([]APRecord, max)
	rc := apiCall(func() int32 {
		return cWifiScanRecords(uint32(max), uintptr(unsafe.Pointer(&aps[0])))
	})
	n := uint16(rc & 0xffff)
	if int(n) > len(aps) {
		n = uint16(len(aps))
	}
	return aps[:n], rc >> 16
}

//
//go:linkname cWifiScanRecords C.llgo_wifi_scan_records
func cWifiScanRecords(max uint32, out uintptr) int32

// WifiGetMac reads the interface MAC.
func WifiGetMac(ifx uint32) ([6]byte, int32) {
	var mac [6]byte
	rc := apiCall(func() int32 { return wifiGetMac(ifx, uintptr(unsafe.Pointer(&mac[0]))) })
	return mac, rc
}

// apiCall wraps one entry into the library with the task-identity
// discipline: a fresh pseudo-task identity for this call, restored on exit.
func apiCall(f func() int32) int32 {
	t := allocTask("api", true)
	prev := setCurTask(t.id)
	defer setCurTask(prev)
	return f()
}

// ---- event subscription (demo-facing) ----

// Event IDs as actually delivered by the S31 blob (measured on emu via the
// OSI _event_post trace): WIFI_READY = 2 and STA_START = 43. The S31 blob
// offsets the public enum by 41 (esp_wifi_types_generic.h base values are
// WIFI_READY=0 / SCAN_DONE=1 / STA_START=2), so:
//
//	blob id = base id + 41   for id >= 1  (WIFI_READY stays 2 -> maps base 0?)
//
// Measured wifi_event_post ids (the blob posts IDF-style ids directly):
// boot sta_start posts both 43 (api-wrapper path) and 2 (pp path);
// scan_done=1; sta_connected=4 ("Send sta connected event" -> event=4);
// sta_disconnected=5 ("Send disconnect event reason=201" -> event=5).
const (
	EvWiFiReady       = 2
	EvScanDone        = 1  // measured: scan_done posts wifi_event_post(id=1, size=8)
	EvStaStart        = 43 // measured
	EvStaStop         = 44
	EvStaConnected    = 4  // measured: connect posts wifi_event_post(id=4)
	EvStaDisconnected = 5  // measured: disconnect posts wifi_event_post(id=5)
	EvApStart         = 47
	EvApStop          = 48
)

var eventCh = make(chan Event, 32)

// Event is one dispatched WiFi event (data copied out of the C buffer).
type Event struct {
	ID   int32
	Data []byte
}

// Events returns the package's event channel (buffered; drop on overflow).
func Events() <-chan Event { return eventCh }

func init() {
	bootInstall()
}

// cWifiEventBase returns the WIFI_EVENT base pointer value.
//
//go:linkname cWifiEventBase C.llgo_wifi_event_base
func cWifiEventBase() uintptr

// cstr builds a NUL-terminated C string copy (newlib malloc; freed by the
// C shim).
func cstr(s string) uintptr {
	b := append([]byte(s), 0)
	p := cMalloc(uintptr(len(b)))
	if p == 0 {
		return 0
	}
	queueCopy(p, uintptr(unsafe.Pointer(unsafe.SliceData(b))), uintptr(len(b)))
	return p
}

// ---- DHCP data path (wifi_api.c round 9) ----

//
//go:linkname cWifiRxRegister C.llgo_wifi_rx_register
func cWifiRxRegister() int32

//
//go:linkname cWifiRxPoll C.llgo_wifi_rx_poll
func cWifiRxPoll(buf uintptr, cap int32) int32

//
//go:linkname cWifiDataTx C.llgo_wifi_data_tx
func cWifiDataTx(frame uintptr, len int32) int32

//
//go:linkname cWifiRxSeq C.llgo_wifi_rx_seq
func cWifiRxSeq() int32

//
//go:linkname cWifiRomProbe C.llgo_wifi_rom_probe
func cWifiRomProbe(out uintptr)

// RxSeq reports how many frames the pp RX callback captured so far.
func RxSeq() int32 { return cWifiRxSeq() }

// RomProbe returns the ROM export-slot words (see wifi_api.c).
func RomProbe() [4]uint32 {
	var w [4]uint32
	cWifiRomProbe(uintptr(unsafe.Pointer(&w[0])))
	return w
}

//
//go:linkname cWifiTxRegister C.llgo_wifi_tx_register
func cWifiTxRegister() int32

//
//go:linkname cWifiTxHits C.llgo_wifi_tx_hits
func cWifiTxHits(out uintptr) uint32

//
//go:linkname cWifiCbtableProbe C.llgo_wifi_cbtable_probe
func cWifiCbtableProbe(out uintptr)

// TxRegister installs the pp STA tx-callback probe (see wifi_api.c).
func TxRegister() int32 { return apiCall(cWifiTxRegister) }

//
//go:linkname cWifiNetstackRegister C.llgo_wifi_netstack_register
func cWifiNetstackRegister() int32

// NetstackRegister fills the ROM's s_netstack_ref gate (IDF's STA_START
// default handler does this before any data TX; see wifi_api.c).
func NetstackRegister() int32 { return apiCall(cWifiNetstackRegister) }

//
//go:linkname cWifiSetPs C.llgo_wifi_set_ps
func cWifiSetPs(ps int32) int32

// WifiSetPs sets the STA power-save mode (0 = none, esp-radio default).
func WifiSetPs(ps int32) int32 { return apiCall(func() int32 { return cWifiSetPs(ps) }) }

//
//go:linkname cProbeChmWrite C.llgo_probe_chm_write
func cProbeChmWrite(off uint32, v uint32) int32

//
//go:linkname cProbeChmRead C.llgo_probe_chm_read
func cProbeChmRead(off uint32) uint32

// ProbeChmWrite/ProbeChmRead experiment with the chm state bytes (REPORT).
func ProbeChmWrite(off uint32, v uint32) int32 { return cProbeChmWrite(off, v) }
func ProbeChmRead(off uint32) uint32          { return cProbeChmRead(off) }

//
//go:linkname cProbeWdevWrite C.llgo_probe_wdev_write
func cProbeWdevWrite(off uint32, v uint32) int32

//
//go:linkname cProbeWdevRead C.llgo_probe_wdev_read
func cProbeWdevRead(off uint32) uint32

// ProbeWdevWrite/ProbeWdevRead experiment with the wdev header bytes (REPORT).
func ProbeWdevWrite(off uint32, v uint32) int32 { return cProbeWdevWrite(off, v) }
func ProbeWdevRead(off uint32) uint32           { return cProbeWdevRead(off) }

// TxHits reports the tx-callback invocation count (args snapshot via out).
func TxHits() (uint32, [4]uint32) {
	var a [4]uint32
	n := cWifiTxHits(uintptr(unsafe.Pointer(&a[0])))
	return n, a
}

// CbtableProbe reads the pp rx/tx callback table slots for STA.
func CbtableProbe() [3]uint32 {
	var w [3]uint32
	cWifiCbtableProbe(uintptr(unsafe.Pointer(&w[0])))
	return w
}

//
//go:linkname cWifiTxguardProbe C.llgo_wifi_txguard_probe
func cWifiTxguardProbe(out uintptr)

// TxguardProbe reads the ROM tx guard-chain slots (wifi_api.c).
func TxguardProbe() [4]uint32 {
	var w [4]uint32
	cWifiTxguardProbe(uintptr(unsafe.Pointer(&w[0])))
	return w
}

// RxRegister hooks the pp data-plane RX callback (type 0 = STA queue).
func RxRegister() int32 { return apiCall(cWifiRxRegister) }

// RxPollFast polls the RX mailbox directly: the C poll fn never enters
// closed-source code, so the task-identity wrapper (and its per-call task
// allocation) is unnecessary. The DHCP wait loop polls thousands of times
// per second - both the buffer and the call path are allocation-free until
// a frame actually arrives.
func RxPollFast() []byte {
	n := cWifiRxPoll(uintptr(unsafe.Pointer(&rxPollBuf[0])), int32(len(rxPollBuf)))
	if n <= 0 {
		return nil
	}
	out := make([]byte, n)
	copy(out, rxPollBuf[:n])
	return out
}

// DataTx ships one Ethernet frame through the blob's STA data plane
// (ROM esp_wifi_internal_tx; the pp adds the 802.11 data framing itself).
func DataTx(frame []byte) int32 {
	if len(frame) == 0 || len(frame) > 1600 {
		return -1
	}
	return apiCall(func() int32 {
		return cWifiDataTx(uintptr(unsafe.Pointer(&frame[0])), int32(len(frame)))
	})
}

// RxPoll pops one captured data frame, or nil between frames. The C side
// mailbox copy lands in a package-level buffer so polling allocates only
// when a frame actually arrives (the DHCP wait loop polls in a tight spin).
var rxPollBuf [1600]byte

func RxPoll() []byte {
	n := apiCall(func() int32 {
		return cWifiRxPoll(uintptr(unsafe.Pointer(&rxPollBuf[0])), int32(len(rxPollBuf)))
	})
	if n <= 0 {
		return nil
	}
	out := make([]byte, n)
	copy(out, rxPollBuf[:n])
	return out
}
