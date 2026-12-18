//go:build llgo && baremetal && esp32c3flash

package radio

import (
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	postStartMaxPasses     = 40
	connectSettleMaxPasses = 20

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

// CheckPrevException prints any trap record preserved across reset in RTC memory.
func CheckPrevException() {
	cCheckRTCExc()
}

// Enable brings up the ESP32-C3 WiFi hardware, clocks, cooperative scheduler pump,
// and closed-source driver stack once.
func Enable(logLevel uint32) int32 {
	if !wifiEnabled.CompareAndSwap(0, 1) {
		return 0
	}

	cISRTablesInit()

	if !schedStarted {
		startSchedTicker()
	}
	time.Sleep(schedTickerMs * time.Millisecond)

	cInitHardware()
	cEnsureOSIPtr()

	cEnableWiFiISR()
	cWiFiIntRaisePriority()
	cPrewireWiFiInterrupts()

	cEventRegisterDefaultCB()
	cSetBlobLogLevel(logLevel)

	mask := cIntDisable()
	cHalInitClocks()
	cIntRestore(mask)

	rc := cWiFiInit()
	if rc != 0 {
		wifiEnabled.Store(0)
		return rc
	}
	cWiFiInitCompleted()
	cWiFiIntToLevel()
	wifiInitDone.Store(1)
	schedOnce()
	cNetifInitNetstackCB()
	return 0
}

// Start configures STA mode if unset, starts the WiFi radio, and settles ROM pointers.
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
	for range postStartMaxPasses {
		pumpSched()
		time.Sleep(2 * time.Millisecond)
		cSaveRomPtrs()
		if cRomPtrsReady() != 0 {
			break
		}
	}
	cSaveRomPtrs()
	wifiStarted.Store(1)
	cNetifSetTxEnabled(1)
	return 0
}

//export espradio_on_wifi_event
func espradio_on_wifi_event(eventID int32, data unsafe.Pointer) {
	switch eventID {
	case wifiEventSTAConnected:
		cNetifSetConnected(1)
	case wifiEventSTADisconnected, wifiEventSTAStop:
		cNetifSetConnected(0)
	}
	onWifiEventGlue(eventID, data)
}

// MAC returns the station interface MAC address.
func MAC() ([6]byte, int32) {
	var mac [6]byte
	rc := cNetifGetMAC(&mac[0])
	return mac, rc
}
