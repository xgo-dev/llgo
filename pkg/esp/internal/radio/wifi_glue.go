//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package radio

// Bare-metal implementation of the llgo_wifi_* C ABI (ABI version 3) consumed
// by pkg/esp/wifi on the C3 flash and S31 flash targets without FreeRTOS or
// ESP-IDF.

import (
	_ "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/eventpost"
	"github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/wificonfig"
)

const (
	wifiGlueABIVersion = 3

	// Event kinds matching pkg/esp/wifi.Ev*.
	evStaStart          = 1
	evStaConnected      = 2
	evStaDisconnected   = 3
	evScanDone          = 4
	evGotIP             = 5
	evLostIP            = 6
	evAPStart           = 7
	evAPStop            = 8
	evAPStaConnected    = 9
	evAPStaDisconnected = 10
	evAPStaIPAssigned   = 11
	evOverflow          = -1

	// SoftAP default gateway IP: 192.168.4.1 in network byte order (big-endian bytes in little-endian uint32).
	defaultAPIPBE uint32 = 0x0104A8C0
	apMaxConnNum         = 4

	espErrInvalidArg   = 0x102
	espErrNotSupported = 0x106
	espErrWiFiMode     = 0x3005
	espErrWiFiNotStart = 0x3002
)

// glueApInfo matches pkg/esp/wifi.ApInfo layout identically.
type glueApInfo struct {
	Bssid    [6]uint8
	Ssid     [33]uint8
	Channel  uint8
	Rssi     int8
	AuthMode int32
}

type glueEvent = eventpost.Entry

var (
	// glueEvents is the single mailbox drained by llgo_wifi_poll. Its shared
	// eventpost queue copies entries by value, latches overflow once on a
	// full queue, and never invokes a callback from Push.
	glueEvents eventpost.Queue
	evReg      atomic.Uint32

	staIP       atomic.Uint32
	linkSeq     atomic.Uint32
	startTimeUs atomic.Uint64

	netifLinkUpHook   func(mac [6]byte) int32
	netifLinkDownHook func()

	apConfigured      atomic.Uint32
	apRunning         atomic.Uint32
	apSeq             atomic.Uint32
	apLinkUpHook      func(mac [6]byte) int32
	apLinkDownHook    func()
	apLeaseLookupHook func(mac [6]byte) uint32

	defaultSSID string
	defaultPass string
)

// RegisterNetifHooks attaches the upper-layer IP stack (such as pkg/esp/lwip)
// so STA association automatically brings up the netif and starts DHCP.
func RegisterNetifHooks(linkUp func(mac [6]byte) int32, linkDown func()) {
	netifLinkUpHook = linkUp
	netifLinkDownHook = linkDown
}

// RegisterAPNetifHooks attaches the SoftAP lwIP netif and DHCP server hooks.
func RegisterAPNetifHooks(linkUp func(mac [6]byte) int32, linkDown func(), leaseLookup func(mac [6]byte) uint32) {
	apLinkUpHook = linkUp
	apLinkDownHook = linkDown
	apLeaseLookupHook = leaseLookup
}

// RegisterDefaultSTA registers optional default credentials returned by wifi.DefaultSTA().
func RegisterDefaultSTA(ssid, pass string) {
	defaultSSID = ssid
	defaultPass = pass
}

func pushGlueEventFull(kind, aux int32, ip uint32, mac [6]uint8, aid uint16) {
	if evReg.Load() == 0 {
		return
	}
	glueEvents.Push(glueEvent{Kind: kind, Aux: aux, IP: ip, MAC: mac, AID: aid})
}

func pushGlueEvent(kind, aux int32, ip uint32) {
	pushGlueEventFull(kind, aux, ip, [6]uint8{}, 0)
}

//export espradio_on_ap_sta_ip_assigned
func espradio_on_ap_sta_ip_assigned(macPtr *uint8, ipBE uint32) {
	var mac [6]uint8
	if macPtr != nil {
		copy(mac[:], unsafe.Slice(macPtr, 6))
	}
	pushGlueEventFull(evAPStaIPAssigned, 0, ipBE, mac, 0)
}

//export espradio_on_got_ip
func espradio_on_got_ip(ipBE uint32) {
	if ipBE == 0 {
		return
	}
	staIP.Store(ipBE)
	pushGlueEvent(evGotIP, 0, ipBE)
}

//export espradio_on_lost_ip
func espradio_on_lost_ip() {
	if staIP.Swap(0) != 0 {
		pushGlueEvent(evLostIP, 0, 0)
	}
}

func onWifiEventGlue(eventID int32, data unsafe.Pointer) {
	switch eventID {
	case wifiEventScanDone:
		pushGlueEvent(evScanDone, 0, 0)
	case wifiEventSTAStart:
		pushGlueEvent(evStaStart, 0, 0)
	case wifiEventSTAConnected:
		pushGlueEvent(evStaConnected, 0, 0)
		seq := linkSeq.Add(1)
		go bringUpNetifAfterConnect(seq)
	case wifiEventSTADisconnected:
		linkSeq.Add(1)
		reason := int32(parseDisconnectedReason(data))
		hadIP := staIP.Swap(0) != 0
		if netifLinkDownHook != nil {
			go netifLinkDownHook()
		}
		if hadIP {
			pushGlueEvent(evLostIP, 0, 0)
		}
		pushGlueEvent(evStaDisconnected, reason, 0)
	case wifiEventAPStart:
		apRunning.Store(1)
		seq := apSeq.Add(1)
		go bringUpAPNetif(seq)
		pushGlueEvent(evAPStart, 0, 0)
	case wifiEventAPStop:
		apRunning.Store(0)
		apSeq.Add(1)
		if apLinkDownHook != nil {
			go apLinkDownHook()
		}
		pushGlueEvent(evAPStop, 0, 0)
	case wifiEventAPSTAConnected:
		var mac [6]uint8
		var aid uint16
		parseAPSTAEvent(data, &mac[0], &aid, nil)
		pushGlueEventFull(evAPStaConnected, 0, 0, mac, aid)
	case wifiEventAPSTADisconn:
		var mac [6]uint8
		var aid uint16
		var reason int32
		parseAPSTAEvent(data, &mac[0], &aid, &reason)
		pushGlueEventFull(evAPStaDisconnected, reason, 0, mac, aid)
	}
}

func bringUpAPNetif(seq uint32) {
	if apLinkUpHook == nil || apSeq.Load() != seq || apRunning.Load() == 0 {
		return
	}
	var mac [6]byte
	if cNetifGetAPMAC(&mac[0]) == 0 && apSeq.Load() == seq {
		_ = apLinkUpHook(mac)
	}
}

func bringUpNetifAfterConnect(seq uint32) {
	abort := func() bool {
		return linkSeq.Load() != seq || !netifState.Connected()
	}
	for range connectSettleMaxPasses {
		if abort() {
			return
		}
		pumpSched()
		cSaveRomPtrs()
		if cRomPtrsReady() != 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if abort() {
		return
	}
	if cNetifStartRx(0) == 0 {
		netifState.SetRxStarted(false)
	}
	if netifLinkUpHook == nil {
		return
	}
	mac, rc := MAC()
	if rc != 0 || abort() {
		return
	}
	_ = netifLinkUpHook(mac)
}

//export llgo_wifi_glue_abi
func llgo_wifi_glue_abi() int32 { return wifiGlueABIVersion }

//export llgo_wifi_set_light_sleep
func llgo_wifi_set_light_sleep(on int32, wakeAheadUs uint32) {
	cWiFiSetLightSleep(on, wakeAheadUs)
}

//export llgo_wifi_setup
func llgo_wifi_setup() int32 {
	return Enable(0)
}

//export llgo_wifi_events_register
func llgo_wifi_events_register() int32 {
	evReg.Store(1)
	return 0
}

//export llgo_wifi_print_version
func llgo_wifi_print_version() int32 {
	var used, cap uint32
	cArenaStats(&used, &cap)
	println("esp-baremetal idf-v6.1.1 arena=", used, "/", cap)
	return 0
}

//export llgo_wifi_start
func llgo_wifi_start() int32 {
	rc := Start()
	if rc == 0 {
		startTimeUs.Store(timeUsNow())
	}
	return rc
}

//export llgo_wifi_stop
func llgo_wifi_stop() int32 {
	linkSeq.Add(1)
	staIP.Store(0)
	if netifLinkDownHook != nil {
		netifLinkDownHook()
	}
	apSeq.Add(1)
	if apRunning.Swap(0) != 0 && apLinkDownHook != nil {
		apLinkDownHook()
	}
	cNetifSetConnected(0)
	cNetifSetTxEnabled(0)
	netifState.Reset()
	wifiStarted.Store(0)
	wifiScanning.Store(0)
	notifyWiFiState()
	return cWiFiStop()
}

//export llgo_wifi_set_mode
func llgo_wifi_set_mode(mode int32) int32 {
	if rc := wificonfig.ValidateMode(mode); rc != 0 {
		return rc
	}
	if mode != 1 && !targetAllowAP() {
		return espErrNotSupported
	}
	if rc := cSetMode(mode); rc != 0 {
		return rc
	}
	wifiMode.Store(mode)
	wifiModeLock.Store(1)
	return 0
}

//export llgo_wifi_set_sta
func llgo_wifi_set_sta(ssid *uint8, ssidLen int32, pass *uint8, passLen int32) int32 {
	if rc := wificonfig.ValidateSTA(ssidLen, passLen, ssid == nil, pass == nil); rc != 0 {
		return rc
	}
	if wifiModeLock.Load() == 0 {
		if rc := cSetMode(1); rc != 0 {
			return rc
		}
		wifiMode.Store(1)
	}
	return cSTASetConfig((*byte)(unsafe.Pointer(ssid)), ssidLen, (*byte)(unsafe.Pointer(pass)), passLen)
}

//export llgo_wifi_set_ap
func llgo_wifi_set_ap(ssid *uint8, ssidLen int32, pass *uint8, passLen int32,
	channel int32, hidden int32, maxSTA int32, authMode int32) int32 {
	if rc := wificonfig.ValidateAP(ssidLen, passLen, ssid == nil, pass == nil, channel, hidden, maxSTA, authMode); rc != 0 {
		return rc
	}
	if !targetAllowAP() {
		return espErrNotSupported
	}
	if wifiModeLock.Load() == 0 {
		if rc := cSetMode(2); rc != 0 {
			return rc
		}
		wifiMode.Store(2)
	}
	rc := cAPSetConfigExt(ssid, ssidLen, pass, passLen, channel, hidden, maxSTA, authMode)
	if rc == 0 {
		apConfigured.Store(1)
	}
	return rc
}

//export llgo_wifi_get_ap_config
func llgo_wifi_get_ap_config(ssid *uint8, ssidMax int32, ssidLen *int32,
	channel *int32, hidden *int32, maxSTA *int32, authMode *int32) int32 {
	m := wifiMode.Load()
	if m != 2 && m != 3 {
		return espErrWiFiMode
	}
	return cAPGetConfig(ssid, ssidMax, ssidLen, channel, hidden, maxSTA, authMode)
}

//export llgo_wifi_scan
func llgo_wifi_scan(blocking int32) int32 {
	if rc := wificonfig.ValidateScan(wifiStarted.Load() != 0); rc != 0 {
		return rc
	}
	blocking = wificonfig.NormalizeScanBlocking(blocking)
	if t0 := startTimeUs.Load(); t0 != 0 {
		if elapsed := timeUsNow() - t0; elapsed < 250_000 {
			time.Sleep(time.Duration(250_000-elapsed) * time.Microsecond)
		}
	}
	cEnsureOSIPtr()
	cSetCountryEU()
	// Publish the scan state before calling into the blob: a blocking scan
	// (or an emulator/test driver) can deliver SCAN_DONE synchronously, and
	// storing 1 after cScanStart returned would then leave the policy stuck
	// holding NoLightSleep. On failure undo only the state this call added.
	alreadyScanning := wifiScanning.Swap(1) != 0
	if !alreadyScanning {
		notifyWiFiState()
	}
	rc := cScanStart(blocking)
	if rc != 0 {
		if !alreadyScanning {
			wifiScanning.Store(0)
			notifyWiFiState()
		}
		return rc
	}
	if blocking != 0 {
		// A blocking scan has completed when the blob returns; the scan-done
		// event may still be queued for the mailbox, so clear the policy state
		// here rather than waiting for the event consumer.
		if wifiScanning.Swap(0) != 0 {
			notifyWiFiState()
		}
	}
	return 0
}

//export llgo_wifi_scan_stop
func llgo_wifi_scan_stop() int32 {
	rc := cScanStop()
	if wifiScanning.Swap(0) != 0 {
		notifyWiFiState()
	}
	return rc
}

//export llgo_wifi_scan_fetch
func llgo_wifi_scan_fetch(out unsafe.Pointer, max int32, count *int32) int32 {
	if wificonfig.ScanFetchEmpty(max, out == nil) {
		if count != nil {
			*count = 0
		}
		return 0
	}
	tmp := make([]apSummaryC, max)
	var n int32
	rc := cScanFetch(unsafe.Pointer(&tmp[0]), max, &n)
	if rc != 0 {
		return rc
	}
	n = wificonfig.ClampScanCount(n, max)
	dst := unsafe.Slice((*glueApInfo)(out), n)
	for i := range n {
		dst[i] = glueApInfo{
			Bssid:    tmp[i].bssid,
			Ssid:     tmp[i].ssid,
			Channel:  tmp[i].channel,
			Rssi:     tmp[i].rssi,
			AuthMode: int32(tmp[i].authmode),
		}
	}
	if count != nil {
		*count = n
	}
	return 0
}

// psMode is the mode the last successful SetPowerSave selected (0 =
// WIFI_PS_NONE, the mode Start leaves the driver in). The target init forces
// WIFI_PS_NONE for the blob's own reasons, so the driver's copy is not
// authoritative after start; this mirror is what Start re-applies once the
// radio is up.
var psMode atomic.Int32

//export llgo_wifi_set_ps
func llgo_wifi_set_ps(ps int32) int32 {
	if rc := wificonfig.ValidatePowerSave(ps, wifiMode.Load()); rc != 0 {
		return rc
	}
	if rc := cSetPS(ps); rc != 0 {
		return rc
	}
	psMode.Store(ps)
	return 0
}

//export llgo_wifi_get_ps
func llgo_wifi_get_ps(ps *int32) int32 {
	if ps == nil {
		return espErrInvalidArg
	}
	if rc := wificonfig.ValidateStationInterface(wifiMode.Load()); rc != 0 {
		return rc
	}
	*ps = 0
	return cGetPS(ps)
}

// staListenInterval is the station listen_interval (AP beacon intervals)
// written into the config espradio_sta_set_config builds. 0 keeps the
// driver's default of 3 beacons.
var staListenInterval atomic.Uint32

//export llgo_wifi_set_listen_interval
func llgo_wifi_set_listen_interval(n int32) int32 {
	if n < 0 || n > 0xFFFF {
		return espErrInvalidArg
	}
	staListenInterval.Store(uint32(n))
	cSTASetListenInterval(n)
	return 0
}

//export llgo_wifi_get_listen_interval
func llgo_wifi_get_listen_interval() int32 {
	return int32(staListenInterval.Load())
}

// cSetMaxTxPower caps the PA output: qdbm is in 0.25 dBm units (valid
// [8, 84] = 2..20 dBm).
//
//go:linkname cSetMaxTxPower C.espradio_c3_wifi_set_max_tx_power
func cSetMaxTxPower(qdbm int32) int32

//export llgo_wifi_set_max_tx_power
func llgo_wifi_set_max_tx_power(qdbm int32) int32 {
	return cSetMaxTxPower(qdbm)
}

//export llgo_wifi_connect
func llgo_wifi_connect() int32 {
	if wifiStarted.Load() == 0 {
		return espErrWiFiNotStart
	}
	if mode := wifiMode.Load(); mode != 1 && mode != 3 {
		return espErrWiFiMode
	}
	// The C entropy provider stays fail-closed: every esp_random /
	// esp_fill_random / OSI get_random call checks the active RF/SAR source.
	// The vendor connect path enables the PHY before generating its nonce.
	return cWiFiConnectInternal()
}

//export llgo_wifi_disconnect
func llgo_wifi_disconnect() int32 {
	return cWiFiDisconnectInternal()
}

//export llgo_wifi_get_ip
func llgo_wifi_get_ip() uint32 {
	return staIP.Load()
}

// glueStation matches pkg/esp/wifi.Station layout identically.
type glueStation struct {
	MAC  [6]uint8
	RSSI int8
	_    uint8
	IP   uint32
}

//export llgo_wifi_get_ap_ip
func llgo_wifi_get_ap_ip(ip *uint32) int32 {
	if apConfigured.Load() == 0 && wifiMode.Load() != 2 && wifiMode.Load() != 3 {
		return espErrWiFiMode
	}
	if ip != nil {
		*ip = defaultAPIPBE
	}
	return 0
}

//export llgo_wifi_ap_sta_list
func llgo_wifi_ap_sta_list(out unsafe.Pointer, max int32, count *int32) int32 {
	m := wifiMode.Load()
	if m != 2 && m != 3 {
		if count != nil {
			*count = 0
		}
		return espErrWiFiMode
	}
	if max <= 0 || out == nil {
		if count != nil {
			*count = 0
		}
		return 0
	}
	var n int32
	rc := cAPGetSTAList(out, max, &n)
	if rc != 0 {
		if count != nil {
			*count = 0
		}
		return rc
	}
	if apLeaseLookupHook != nil && n > 0 {
		dst := unsafe.Slice((*glueStation)(out), n)
		for i := range n {
			dst[i].IP = apLeaseLookupHook(dst[i].MAC)
		}
	}
	if count != nil {
		*count = n
	}
	return 0
}

//export llgo_wifi_max_sta
func llgo_wifi_max_sta() int32 { return apMaxConnNum }

//export llgo_wifi_deauth_sta
func llgo_wifi_deauth_sta(mac *uint8) int32 {
	m := wifiMode.Load()
	if m != 2 && m != 3 {
		return espErrWiFiMode
	}
	return cAPDeauthSTA(mac)
}

//export llgo_wifi_default_sta
func llgo_wifi_default_sta(ssid *uint8, ssidMax int32, ssidLen *int32,
	pass *uint8, passMax int32, passLen *int32) {
	sl := min(len(defaultSSID), int(ssidMax))
	pl := min(len(defaultPass), int(passMax))
	if sl > 0 && ssid != nil {
		copy(unsafe.Slice(ssid, sl), defaultSSID[:sl])
	}
	if pl > 0 && pass != nil {
		copy(unsafe.Slice(pass, pl), defaultPass[:pl])
	}
	if ssidLen != nil {
		*ssidLen = int32(sl)
	}
	if passLen != nil {
		*passLen = int32(pl)
	}
}

//export llgo_wifi_finish
func llgo_wifi_finish() {
	cFlushStdout()
}

// arenaMinFree is the low-water mark of the WiFi arena free bytes, kept up
// to date on every HeapFree/HeapMin call (matches the esp32s31 backend, where
// HeapMin is the IDF minimum-free-heap watermark).
var arenaMinFree uint32

//export llgo_wifi_heap_free
func llgo_wifi_heap_free() uint32 {
	var used, cap uint32
	cArenaStats(&used, &cap)
	free := uint32(0)
	if cap > used {
		free = cap - used
	}
	if arenaMinFree == 0 || free < arenaMinFree {
		arenaMinFree = free
	}
	return free
}

//export llgo_wifi_heap_min
func llgo_wifi_heap_min() uint32 {
	llgo_wifi_heap_free()
	return arenaMinFree
}

//export llgo_wifi_heap_internal_free
func llgo_wifi_heap_internal_free() uint32 { return llgo_wifi_heap_free() }

//export llgo_wifi_heap_spiram_free
func llgo_wifi_heap_spiram_free() uint32 { return 0 }

var wifiPollN uint32

//export llgo_wifi_poll
func llgo_wifi_poll(kind *int32, aux *int32, ip *uint32, mac *uint8, aid *uint16) int32 {
	// The s31 TXQ pump runs on EVERY poll pass, not only on idle ones:
	// during the connect window the event ring is rarely empty (a
	// disconnect event per failed attempt), and an evCount-gated pump
	// would never run (the assoc frames sat unpulled, dc12).
	if txqPumpHook != nil {
		txqPumpHook()
	}
	wifiPollN++
	if wifiPollN%512 == 0 && radioStatsHook != nil {
		radioStatsHook()
	}
	ev, res := glueEvents.Poll()
	switch res {
	case eventpost.PollOverflow:
		if kind != nil {
			*kind = evOverflow
		}
		return 1
	case eventpost.PollEvent:
		if kind != nil {
			*kind = ev.Kind
		}
		if aux != nil {
			*aux = ev.Aux
		}
		if ip != nil {
			*ip = ev.IP
		}
		if mac != nil {
			copy(unsafe.Slice(mac, 6), ev.MAC[:])
		}
		if aid != nil {
			*aid = ev.AID
		}
		return 1
	default:
		return 0
	}
}

//export llgo_wifi_get_mac
func llgo_wifi_get_mac(out *uint8) int32 {
	return cNetifGetMAC((*byte)(unsafe.Pointer(out)))
}
