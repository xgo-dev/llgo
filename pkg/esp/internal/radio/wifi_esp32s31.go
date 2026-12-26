//go:build llgo && baremetal && esp32s31

package radio

import (
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
)

const (
	connectSettleMaxPasses   = 20
	wifiEventScanDone        = 1
	wifiEventSTAStart        = 2
	wifiEventSTAStop         = 3
	wifiEventSTAConnected    = 4
	wifiEventSTADisconnected = 5
	wifiEventAPStart         = 12
	wifiEventAPStop          = 13
	wifiEventAPSTAConnected  = 14
	wifiEventAPSTADisconn    = 15
)

func timeUsNow() uint64 {
	return uint64(time.Now().UnixMicro())
}

func pumpSched() {
	runtime.Gosched()
}

type apSummaryC struct {
	ssid     [33]byte
	bssid    [6]byte
	channel  uint8
	rssi     int8
	authmode uint8
}

var (
	wifiEnabled  atomic.Uint32
	wifiStarted  atomic.Uint32
	wifiMode     atomic.Int32 // 0=unset, 1=STA, 2=AP, 3=APSTA
	wifiModeLock atomic.Uint32
)

// Enable brings up the ESP32-S31 WiFi 6 hardware, clocks, shared OSAL, and
// closed-source WiFi driver once.
func Enable(logLevel uint32) int32 {
	_ = logLevel
	if !wifiEnabled.CompareAndSwap(0, 1) {
		return 0
	}
	bluedroid.EnsureBoot()
	bluedroid.RegisterEventPostHook(func(id int32, data uintptr, size uintptr) {
		_ = size
		// Track the station link state for the lwIP netif bring-up gate
		// (bringUpNetifAfterConnect refuses to run while cNetifConnected()
		// reads 0). Same semantics as the esp32c3 event entry.
		switch id {
		case wifiEventSTAConnected:
			cNetifSetConnected(1)
		case wifiEventSTADisconnected, wifiEventSTAStop:
			cNetifSetConnected(0)
		}
		onWifiEventGlue(id, unsafe.Pointer(data))
	})
	if rc := cS31WiFiInit(); rc != 0 {
		wifiEnabled.Store(0)
		return rc
	}
	txqPumpHook = func() int32 {
		v0 := cCnt23()
		rc := cTxqPumpPoll()
		v1 := cCnt23()
		if v0 != lastCnt23 || v1 != lastCnt23 {
			lastCnt23 = v1
			println("[b23] go pre=", v0, " post=", v1)
		}
		return rc
	}
	return 0
}

// Start configures STA mode if unset and starts the WiFi 6 radio.
func Start() int32 {
	if wifiMode.Load() == 0 {
		if rc := cStartSTAMode(); rc != 0 {
			return rc
		}
		wifiMode.Store(1)
	}
	cSetCountryEU()
	if rc := cEspWiFiStart(); rc != 0 {
		return rc
	}
	cSetPSNone()
	wifiStarted.Store(1)
	// Let the blob finish posting its start-phase ROM pointers, then open
	// the lwIP data path: espradio_netif_tx refuses frames until the TX
	// gate is set, which would silently drop the first DHCP DISCOVER.
	for range connectSettleMaxPasses {
		pumpSched()
		time.Sleep(2 * time.Millisecond)
		cSaveRomPtrs()
		if cRomPtrsReady() != 0 {
			break
		}
	}
	cSaveRomPtrs()
	cNetifSetTxEnabled(1)
	return 0
}

// MAC returns the station MAC address.
func MAC() ([6]byte, int32) {
	var mac [6]byte
	rc := cNetifGetMAC(&mac[0])
	return mac, rc
}
