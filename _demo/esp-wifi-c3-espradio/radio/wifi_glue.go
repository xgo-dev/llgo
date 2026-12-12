package radio

// Bare-metal implementation of the llgo_wifi_* C ABI (ABI version 2) consumed
// by pkg/esp/wifi on esp32c3-flash without FreeRTOS or ESP-IDF.

import (
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	wifiGlueABIVersion = 2

	// Event kinds matching pkg/esp/wifi.Ev*.
	evStaStart        = 1
	evStaConnected    = 2
	evStaDisconnected = 3
	evScanDone        = 4
	evGotIP           = 5
	evLostIP          = 6
	evOverflow        = -1

	wifiEventScanDone = 1

	espErrInvalidArg    = 0x102
	espErrNotSupported  = 0x106
	espErrWiFiMode      = 0x3005
	espErrWiFiNotStart  = 0x3002

	eventQueueCap = 16
)

// glueApInfo matches pkg/esp/wifi.ApInfo layout identically.
type glueApInfo struct {
	Bssid    [6]uint8
	Ssid     [33]uint8
	Channel  uint8
	Rssi     int8
	AuthMode int32
}

type glueEvent struct {
	kind int32
	aux  int32
	ip   uint32
	mac  [6]uint8
	aid  uint16
}

var (
	evMu       sync.Mutex
	evRing     [eventQueueCap]glueEvent
	evHead     int
	evTail     int
	evCount    int
	evOverflowFlag bool
	evReg      atomic.Uint32

	staIP       atomic.Uint32
	dhcpSeq     atomic.Uint32
	startTimeUs atomic.Uint64

	netifUpHook   func(ip, mask, gw, dns uint32, mac [6]byte) int32
	netifDownHook func()

	defaultSSID string
	defaultPass string
)

// RegisterNetifHooks connects the lwIP netif bring-up/tear-down callbacks so
// DHCP completion automatically brings up the TCP/IP interface before EvGotIP.
func RegisterNetifHooks(up func(ip, mask, gw, dns uint32, mac [6]byte) int32, down func()) {
	netifUpHook = up
	netifDownHook = down
}

// RegisterDefaultSTA registers optional default credentials returned by wifi.DefaultSTA().
func RegisterDefaultSTA(ssid, pass string) {
	defaultSSID = ssid
	defaultPass = pass
}

func pushGlueEvent(kind, aux int32, ip uint32) {
	if evReg.Load() == 0 {
		return
	}
	evMu.Lock()
	if evCount >= eventQueueCap {
		evOverflowFlag = true
	} else {
		evRing[evHead] = glueEvent{kind: kind, aux: aux, ip: ip}
		evHead = (evHead + 1) % eventQueueCap
		evCount++
	}
	evMu.Unlock()
}

func onWifiEventGlue(eventID int32, data unsafe.Pointer) {
	switch eventID {
	case wifiEventScanDone:
		pushGlueEvent(evScanDone, 0, 0)
	case wifiEventSTAStart:
		pushGlueEvent(evStaStart, 0, 0)
	case wifiEventSTAConnected:
		pushGlueEvent(evStaConnected, 0, 0)
		seq := dhcpSeq.Add(1)
		go runDHCPForConnection(seq)
	case wifiEventSTADisconnected:
		dhcpSeq.Add(1)
		reason := int32(cParseDisconnectedReason(data))
		if staIP.Swap(0) != 0 {
			if netifDownHook != nil {
				netifDownHook()
			}
			pushGlueEvent(evLostIP, 0, 0)
		}
		pushGlueEvent(evStaDisconnected, reason, 0)
	}
}

func runDHCPForConnection(seq uint32) {
	abort := func() bool {
		return dhcpSeq.Load() != seq || cNetifConnected() == 0
	}
	if netifDownHook != nil {
		netifDownHook()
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
	cNetifStartRx(0)
	mac, rc := MAC()
	if rc != 0 || abort() {
		return
	}
	lease, ok := dhcpRequest(mac, 6, abort)
	if !ok || abort() {
		return
	}
	ipBE := ip4NetOrder(lease.IP)
	maskBE := ip4NetOrder(lease.Mask)
	gwBE := ip4NetOrder(lease.Gateway)
	dnsBE := ip4NetOrder(lease.DNS)
	if maskBE == 0 {
		maskBE = ip4NetOrder([4]byte{255, 255, 255, 0})
	}
	if dnsBE == 0 {
		dnsBE = gwBE
	}
	if netifUpHook != nil {
		if rc := netifUpHook(ipBE, maskBE, gwBE, dnsBE, mac); rc != 0 {
			return
		}
	}
	staIP.Store(ipBE)
	pushGlueEvent(evGotIP, 0, ipBE)
}

//export llgo_wifi_glue_abi
func llgo_wifi_glue_abi() int32 { return wifiGlueABIVersion }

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
	println("esp32c3-baremetal espradio+lwip2.2 arena=", used, "/", cap)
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
	dhcpSeq.Add(1)
	if staIP.Swap(0) != 0 && netifDownHook != nil {
		netifDownHook()
	}
	cNetifSetConnected(0)
	cNetifSetTxEnabled(0)
	wifiStarted.Store(0)
	return cWiFiStop()
}

//export llgo_wifi_set_mode
func llgo_wifi_set_mode(mode int32) int32 {
	if mode != 1 {
		return espErrNotSupported
	}
	return cStartSTAMode()
}

//export llgo_wifi_set_sta
func llgo_wifi_set_sta(ssid *uint8, ssidLen int32, pass *uint8, passLen int32) int32 {
	if rc := cStartSTAMode(); rc != 0 {
		return rc
	}
	return cSTASetConfig((*byte)(unsafe.Pointer(ssid)), ssidLen, (*byte)(unsafe.Pointer(pass)), passLen)
}

//export llgo_wifi_set_ap
func llgo_wifi_set_ap(ssid *uint8, ssidLen int32, pass *uint8, passLen int32,
	channel int32, hidden int32, maxSTA int32, authMode int32) int32 {
	return espErrNotSupported
}

//export llgo_wifi_get_ap_config
func llgo_wifi_get_ap_config(ssid *uint8, ssidMax int32, ssidLen *int32,
	channel *int32, hidden *int32, maxSTA *int32, authMode *int32) int32 {
	return espErrWiFiMode
}

//export llgo_wifi_scan
func llgo_wifi_scan(blocking int32) int32 {
	if wifiStarted.Load() == 0 {
		return espErrWiFiNotStart
	}
	// Ensure radio settled for at least 250 ms after Start() before scanning.
	if t0 := startTimeUs.Load(); t0 != 0 {
		if elapsed := timeUsNow() - t0; elapsed < 250_000 {
			time.Sleep(time.Duration(250_000-elapsed) * time.Microsecond)
		}
	}
	cEnsureOSIPtr()
	cSetPSNone()
	cSetCountryEU()
	return cScanStart(blocking)
}

//export llgo_wifi_scan_fetch
func llgo_wifi_scan_fetch(out *glueApInfo, max int32, count *int32) int32 {
	if max <= 0 || out == nil {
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
	if n > max {
		n = max
	}
	dst := unsafe.Slice(out, n)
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

//export llgo_wifi_set_ps
func llgo_wifi_set_ps(ps int32) int32 {
	if ps < 0 || ps > 2 {
		return espErrInvalidArg
	}
	// Bare-metal C3 keeps WIFI_PS_NONE for stability (pm_tbtt_process).
	return cSetPSNone()
}

//export llgo_wifi_get_ps
func llgo_wifi_get_ps(ps *int32) int32 {
	if ps != nil {
		*ps = 0
	}
	return 0
}

//export llgo_wifi_connect
func llgo_wifi_connect() int32 {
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

//export llgo_wifi_get_ap_ip
func llgo_wifi_get_ap_ip(ip *uint32) int32 {
	return espErrWiFiMode
}

//export llgo_wifi_ap_sta_list
func llgo_wifi_ap_sta_list(out unsafe.Pointer, max int32, count *int32) int32 {
	if count != nil {
		*count = 0
	}
	return espErrWiFiMode
}

//export llgo_wifi_max_sta
func llgo_wifi_max_sta() int32 { return 0 }

//export llgo_wifi_deauth_sta
func llgo_wifi_deauth_sta(mac *uint8) int32 { return espErrWiFiMode }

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

//export llgo_wifi_heap_free
func llgo_wifi_heap_free() uint32 {
	var used, cap uint32
	cArenaStats(&used, &cap)
	if cap > used {
		return cap - used
	}
	return 0
}

//export llgo_wifi_heap_min
func llgo_wifi_heap_min() uint32 { return llgo_wifi_heap_free() }

//export llgo_wifi_heap_internal_free
func llgo_wifi_heap_internal_free() uint32 { return llgo_wifi_heap_free() }

//export llgo_wifi_heap_spiram_free
func llgo_wifi_heap_spiram_free() uint32 { return 0 }

//export llgo_wifi_poll
func llgo_wifi_poll(kind *int32, aux *int32, ip *uint32, mac *uint8, aid *uint16) int32 {
	evMu.Lock()
	defer evMu.Unlock()
	if evOverflowFlag {
		evOverflowFlag = false
		if kind != nil {
			*kind = evOverflow
		}
		return 1
	}
	if evCount == 0 {
		return 0
	}
	ev := evRing[evTail]
	evTail = (evTail + 1) % eventQueueCap
	evCount--
	if kind != nil {
		*kind = ev.kind
	}
	if aux != nil {
		*aux = ev.aux
	}
	if ip != nil {
		*ip = ev.ip
	}
	if mac != nil {
		copy(unsafe.Slice(mac, 6), ev.mac[:])
	}
	if aid != nil {
		*aid = ev.aid
	}
	return 1
}

//export llgo_wifi_get_mac
func llgo_wifi_get_mac(out *uint8) int32 {
	return cNetifGetMAC((*byte)(unsafe.Pointer(out)))
}
